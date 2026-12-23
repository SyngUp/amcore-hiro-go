package cloudlibrary

import (
	"context"
	"fmt"
	"net/http"
	"strings"
)

func (s *scope) daapRequest(ctx context.Context, path, root string, body []byte) (fields, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Cold sessions need SAP for reads as well as edits.
	if _, err := s.store.EnsureSAP(ctx); err != nil {
		return nil, err
	}
	headers := map[string]string{
		"Client-Cloud-DAAP-Version":     DefaultDAAPCloudVersion,
		"Client-DAAP-Version":           DefaultDAAPVersion,
		"Client-iTunes-Sharing-Version": DefaultSharingVersion,
		"X-DAAP-Supported-Features":     DefaultDAAPFeatures,
		"X-Apple-itre":                  "0",
		"Accept-Encoding":               "gzip",
		"Content-Type":                  "application/x-www-form-urlencoded",
	}
	if s.id.CUID != "" {
		headers["X-Apple-Cuid"] = s.id.CUID
	}
	if root == "mebp" {
		headers["Content-Type"] = "application/x-dmap-tagged"
	}
	target := strings.TrimRight(s.cfg.endpoints.DAAPBase, "/") + "/WebObjects/MZDaap.woa/daap/" + path
	status, hdr, raw, err := s.store.Request(ctx, s.session, http.MethodPost, target, headers, body)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, &ProtocolError{Op: path, HTTPStatus: status, Err: ErrDAAPError}
	}
	decoded, err := maybeGunzip(hdr, raw)
	if err != nil {
		return nil, daapError(path, err.Error(), 0)
	}
	return parseResponse(path, root, decoded)
}

// Serialize access to the login/revision pair. The cleanup deadline must
// include time spent waiting for another DAAP request to finish.
func (c *Client) lockDAAP(ctx context.Context) error {
	select {
	case c.daapGate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) unlockDAAP() { <-c.daapGate }

func (s *scope) refreshLocked(ctx context.Context) error {
	if s.daap.SessionID == 0 {
		f, err := s.daapRequest(ctx, "login", "mlog", []byte("login-reason=1"))
		if err != nil {
			return err
		}
		s.daap.SessionID = f.u32("mlid")
		if s.daap.SessionID == 0 {
			return daapError("login", "missing session id", 0)
		}
	}
	body := fmt.Appendf(nil, "session-id=%d&revision-number=1", s.daap.SessionID)
	f, err := s.daapRequest(ctx, "update", "mupd", body)
	if err != nil {
		return err
	}
	rev := f.u32("musr")
	if rev == 0 {
		return daapError("update", "missing revision", 0)
	}
	s.daap.Revision = max(rev, s.daap.Revision)
	return nil
}

// DAAPSession ensures a login and refreshes the server revision.
func (c *Client) DAAPSession(ctx context.Context) (DAAPSessionInfo, error) {
	return c.scope().refresh(ctx)
}

func (s *scope) refresh(ctx context.Context) (DAAPSessionInfo, error) {
	if err := s.lockDAAP(ctx); err != nil {
		return DAAPSessionInfo{}, err
	}
	defer s.unlockDAAP()
	if err := s.refreshLocked(ctx); err != nil {
		return DAAPSessionInfo{}, err
	}
	return s.daap, nil
}

// ListTracks fetches all music items at the latest MZDaap revision.
func (c *Client) ListTracks(ctx context.Context) ([]TrackItem, uint32, error) {
	f, rev, err := c.scope().fetchItems(ctx, 0)
	if err != nil {
		return nil, 0, err
	}
	tracks, err := f.tracks()
	if err != nil {
		return nil, 0, err
	}
	return tracks, rev, nil
}

// ListTracksDelta requests changes after sinceRevision, or a full list for zero.
// Check IsDelta before merging: the server can return a full list either way.
func (c *Client) ListTracksDelta(ctx context.Context, sinceRevision uint32) (TrackDelta, error) {
	return c.scope().listTracksDelta(ctx, sinceRevision)
}

func (s *scope) listTracksDelta(ctx context.Context, sinceRevision uint32) (TrackDelta, error) {
	f, rev, err := s.fetchItems(ctx, sinceRevision)
	if err != nil {
		return TrackDelta{}, err
	}
	tracks, err := f.tracks()
	if err != nil {
		return TrackDelta{}, err
	}
	deleted, err := f.deletedIDs()
	if err != nil {
		return TrackDelta{}, err
	}
	return TrackDelta{Tracks: tracks, DeletedIDs: deleted, Revision: rev, IsDelta: f.u8("muty") == 1}, nil
}

func (s *scope) fetchItems(ctx context.Context, sinceRevision uint32) (fields, uint32, error) {
	if err := s.lockDAAP(ctx); err != nil {
		return nil, 0, err
	}
	defer s.unlockDAAP()
	if err := s.refreshLocked(ctx); err != nil {
		return nil, 0, err
	}
	body := fmt.Appendf(nil, "session-id=%d&revision-number=%d&type=music&meta=all", s.daap.SessionID, s.daap.Revision)
	if sinceRevision != 0 {
		body = fmt.Appendf(body, "&delta=%d", sinceRevision)
	}
	f, err := s.daapRequest(ctx, "databases/1/items", "adbs", body)
	if err != nil {
		return nil, 0, err
	}
	return f, s.daap.Revision, nil
}

// EditTracks applies bulk partial metadata updates. Nil fields are not sent.
func (c *Client) EditTracks(ctx context.Context, edits []TrackEdit) (uint32, error) {
	if len(edits) == 0 {
		return 0, ErrInvalidRequest
	}
	var items dmap
	ids := make([]uint32, 0, len(edits))
	for _, e := range edits {
		if e.CloudID == 0 {
			return 0, ErrInvalidRequest
		}
		var item dmap
		item.metadata(e)
		items.tag("mlit", item)
		ids = append(ids, e.CloudID)
	}
	return c.scope().set(ctx, items, ids)
}

func (s *scope) set(ctx context.Context, items dmap, ids []uint32) (uint32, error) {
	var payload dmap
	payload.tag("mlcl", items)
	return s.write(ctx, "mebs", payload, ids)
}

// DeleteTracks removes tracks using the explicitly selected cloud delete mode.
func (c *Client) DeleteTracks(ctx context.Context, cloudIDs []uint32, mode DeleteMode) (uint32, error) {
	return c.scope().deleteTracks(ctx, cloudIDs, mode)
}

func (s *scope) deleteTracks(ctx context.Context, cloudIDs []uint32, mode DeleteMode) (uint32, error) {
	wire, ok := mode.WireValue()
	if !ok || len(cloudIDs) == 0 {
		return 0, ErrInvalidRequest
	}
	var ids, payload dmap
	for _, id := range cloudIDs {
		if id == 0 {
			return 0, ErrInvalidRequest
		}
		ids.u32("miid", id)
	}
	payload.u32("ajDM", wire)
	payload.tag("mida", ids)
	payload.u32("aeMk", 1)
	return s.write(ctx, "mebr", payload, cloudIDs)
}

func (s *scope) write(ctx context.Context, command string, payload dmap, ids []uint32) (uint32, error) {
	if err := s.lockDAAP(ctx); err != nil {
		return 0, err
	}
	defer s.unlockDAAP()
	if s.daap.Revision == 0 {
		if err := s.refreshLocked(ctx); err != nil {
			return 0, err
		}
	}
	var body, root dmap
	body.u32("mstc", uint32(s.cfg.clock().Unix()))
	body.u32("mlid", s.daap.SessionID)
	body.u32("musr", s.daap.Revision)
	body.u8("mikd", 2)
	root.tag(command, append(body, payload...))
	f, err := s.daapRequest(ctx, "databases/1/edit", "mebp", root)
	if err != nil {
		return 0, err
	}
	rev := f.u32("musr")
	prior := s.daap.Revision
	// A partially successful bulk edit can still advance the server revision.
	s.daap.Revision = max(prior, rev)
	pending := make(map[uint32]int, len(ids))
	for _, id := range ids {
		pending[id]++
	}
	err = f.items("edit", func(item fields) error {
		id := item.u32("miid")
		if code := item.u32("mstt"); code != 200 {
			return daapError("edit", fmt.Sprintf("item %d", id), code)
		}
		if pending[id] == 0 {
			return daapError("edit", "unexpected item acknowledgement", 0)
		}
		pending[id]--
		if pending[id] == 0 {
			delete(pending, id)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if len(pending) != 0 {
		return 0, daapError("edit", "missing item acknowledgement", 0)
	}
	// An acknowledged no-op can retain the current revision.
	if rev == 0 || rev < prior {
		return 0, daapError("edit", "missing or stale revision", 0)
	}
	return rev, nil
}
