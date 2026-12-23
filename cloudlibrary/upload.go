package cloudlibrary

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

type upload struct {
	*scope
	req       UploadRequest
	result    UploadResult
	audio     []byte
	governor  string
	checkURL  string
	completed bool
}

// Upload uploads one track and optional artwork, then reads back the server's
// final track identity. Only DAAP phases share a lock with other operations.
// Failures after committing metadata return a *PartialUploadError. Upload
// attempts to remove the entry only if SGCourier has not reported completion.
func (c *Client) Upload(ctx context.Context, req UploadRequest) (*UploadResult, error) {
	if err := c.normalize(&req); err != nil {
		return nil, err
	}
	if _, err := c.Bootstrap(ctx); err != nil {
		return nil, err
	}
	u := &upload{scope: c.scope(), req: req, audio: req.Audio}
	u.result.PersistentID = req.Metadata.PersistentID
	initial, err := u.refresh(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := c.store.EnsureSAP(ctx); err != nil {
		return nil, err
	}
	job, err := u.declare(ctx)
	if err != nil {
		return nil, err
	}
	if _, err = u.set(ctx, u.metadataItems(), []uint32{u.result.CloudID}); err != nil {
		return nil, err
	}
	if err = u.courier(ctx, job); err == nil {
		err = u.readBack(ctx, initial.Revision)
	}
	if err != nil {
		partial := &PartialUploadError{CloudID: u.result.CloudID, AudioUploaded: u.completed, Err: err}
		if !u.completed {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			_, partial.CleanupErr = u.deleteTracks(cleanupCtx, []uint32{u.result.CloudID}, DeleteEverywhere)
			partial.CleanedUp = partial.CleanupErr == nil
		}
		return nil, partial
	}
	return &u.result, nil
}

func (u *upload) readBack(ctx context.Context, sinceRevision uint32) error {
	for {
		list, err := u.listTracksDelta(ctx, sinceRevision)
		if err != nil {
			return err
		}
		for _, item := range list.Tracks {
			if item.CloudID == u.result.CloudID {
				u.result.UniversalID = item.UniversalID
				u.result.MatchStatus = item.MatchStatus
				u.result.Available = item.Available
				u.result.DAAPRevision = list.Revision
				return nil
			}
		}
		// Only a missed delta warrants one full fetch.
		if sinceRevision == 0 || !list.IsDelta {
			return protocolError("items", "uploaded track missing from refreshed library")
		}
		sinceRevision = 0
	}
}

// Service-provided URLs receive Store credentials. Limit those to Apple's
// iTunes hosts, the selected governor's origin, or the exact bag polling URL.
func (u *upload) trusted(target string) bool {
	t, err := url.Parse(target)
	if err != nil || t.Host == "" || t.User != nil {
		return false
	}
	if target == u.checkURL || (t.Scheme == "https" && strings.HasSuffix(strings.ToLower(t.Hostname()), ".itunes.apple.com")) {
		return true
	}
	g, err := url.Parse(u.governor)
	return err == nil && g.Scheme == t.Scheme && g.Host == t.Host
}

func (u *upload) post(ctx context.Context, op, target string, doc dict) (dict, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !u.trusted(target) {
		return nil, protocolError(op, "missing or untrusted endpoint")
	}
	xml, err := plist.MarshalXML(doc)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	if _, err = z.Write(xml); err != nil {
		return nil, err
	}
	if err = z.Close(); err != nil {
		return nil, err
	}
	session := *u.session
	region, _, _ := strings.Cut(session.Storefront, ",")
	session.Storefront = region + ",42 t:musicstore1"
	headers := map[string]string{
		"Content-Type": plistType, "Content-Encoding": "gzip", "User-Agent": DefaultDesktopUserAgent,
		"Accept-Encoding": "gzip",
		"X-Apple-Cuid":    u.id.CUID, "Date": u.cfg.clock().UTC().Format(http.TimeFormat),
	}
	// Sign the exact compressed wire bytes. The additional-fields request is unsigned.
	opts := account.RequestOptions{NoSign: op == "getLibraryUpdateResponse"}
	status, hdr, raw, err := u.store.RequestWithOptions(ctx, &session, http.MethodPost, target, headers, buf.Bytes(), opts)
	if err != nil {
		return nil, err
	}
	return decodePlist(op, status, hdr, raw, true)
}

func (u *upload) common() dict {
	return dict{
		"auto-update": true, "cloud-incremental-update": true, "cloud-manual-update": false,
		"cuid": u.id.CUID, "troveid": u.id.TroveID, "incremental": false,
		"itunes-match-protocol-version": 16, "itunes-platform": DefaultDesktopPlatform,
		"itunes-version": DefaultDesktopVersion, "library-name": u.cfg.libraryName, "machine-name": u.cfg.machineName,
		"min-compatible-version": 1, "min-itunes-match-compatible-version": 4, "protocol-version": 1,
		"signature-generation-capable": true, "sims-are-optional": true,
	}
}

func (u *upload) declare(ctx context.Context) (dict, error) {
	const path = "/WebObjects/UCGovernor.woa/wa/"
	const check = "checkCloudUpdateStatus"
	base := strings.TrimRight(cmp.Or(u.cfg.endpoints.UCGovernorBase, DefaultUCGovernorBase), "/") + path
	u.governor = base + "requestCloudLibraryUpdate"
	u.checkURL = base + check
	if u.cfg.endpoints.UCGovernorBase == "" {
		var err error
		u.governor, err = u.bagURL(ctx, "cloud-library-update-request", u.governor)
		if err != nil {
			return nil, err
		}
		u.checkURL, err = u.bagURL(ctx, "cloud-library-update-check", u.checkURL)
		if err != nil {
			return nil, err
		}
	}
	request := u.common()
	request["num-tracks"] = 1
	start, err := u.post(ctx, "requestCloudLibraryUpdate", u.governor, request)
	if err != nil {
		return nil, err
	}
	updateID := str(start, "update-id")
	if updateID == "" || str(start, "url") == "" {
		return nil, protocolError("requestCloudLibraryUpdate", "missing update-id or url")
	}
	u.id.CUID = cmp.Or(str(start, "cuid"), u.id.CUID)
	u.id.TroveID = cmp.Or(str(start, "troveid"), u.id.TroveID)
	update := u.common()
	update["itre"] = 0
	update["persistent-library-id"] = u.cfg.persistentLibraryID
	update["tracks"] = []any{u.track()}
	status, err := u.post(ctx, "updateLibrary", str(start, "url"), update)
	if err != nil {
		return nil, err
	}
	query := u.common()
	query["update-id"] = updateID
	for range u.cfg.maxPollAttempts {
		if err := u.wait(ctx, check, status); err != nil {
			return nil, err
		}
		status, err = u.post(ctx, check, u.checkURL, query)
		if err != nil {
			return nil, err
		}
		if str(status, "download-requests-url") == "" {
			continue
		}
		const response = "getLibraryUpdateResponse"
		fields, err := u.post(ctx, response, str(status, "additional-fields-url"), u.common())
		if err != nil {
			return nil, err
		}
		tracks := array(fields, "tracks")
		if len(tracks) == 0 {
			return nil, protocolError(response, "missing track")
		}
		track, _ := tracks[0].(dict)
		id, _ := track["cloud-id"].(int64)
		if id <= 0 || id > math.MaxUint32 {
			return nil, protocolError(response, "invalid cloud-id")
		}
		u.result.CloudID = uint32(id)
		return status, nil
	}
	return nil, protocolError(check, "poll limit exceeded")
}

func (u *upload) wait(ctx context.Context, op string, doc dict) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if raw, exists := doc["retry-in-ms"]; exists {
		ms, ok := raw.(int64)
		if !ok || ms < 0 || ms > math.MaxInt64/int64(time.Millisecond) {
			return protocolError(op, "invalid retry-in-ms")
		}
		if ms > 0 {
			return u.cfg.sleepFunc(ctx, time.Duration(ms)*time.Millisecond)
		}
	}
	return nil
}
