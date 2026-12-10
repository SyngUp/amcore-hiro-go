package amcore

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

const (
	// LeaseActionStart starts a subscription playback lease via subPlaybackDispatch.
	LeaseActionStart = "lease-start"
	// LeaseActionRenew renews an active subscription playback lease.
	LeaseActionRenew = "lease-renew"
	// LeaseActionDownload requests a download-scoped subscription lease.
	LeaseActionDownload = "lease-download"
	// DefaultLeaseRenewBuffer is the default lead time before lease expiry to renew.
	DefaultLeaseRenewBuffer = 60 * time.Second
)

// LeaseState tracks an active or locally stopped Apple Music subscription lease
// obtained via the JSON form of subPlaybackDispatch (sync_type=308).
type LeaseState struct {
	GUID                 string         `json:"guid"`
	Active               bool           `json:"active"`
	StartedAt            time.Time      `json:"started_at,omitempty"`
	RenewedAt            time.Time      `json:"renewed_at,omitempty"`
	Duration             time.Duration  `json:"duration"`
	ExpiresAt            time.Time      `json:"expires_at,omitempty"`
	OfflineSlotAvailable *bool          `json:"offline_slot_available,omitempty"`
	RenewCount           int            `json:"renew_count"`
	StoppedAt            time.Time      `json:"stopped_at,omitempty"`
	StopMode             string         `json:"stop_mode,omitempty"`
	SubKeyBag            []byte         `json:"-"`
	Raw                  map[string]any `json:"-"`
}

// IsExpired reports whether the lease is inactive or past its expiration time.
func (l *LeaseState) IsExpired(now time.Time) bool {
	if l == nil || !l.Active || l.ExpiresAt.IsZero() {
		return true
	}
	if now.IsZero() {
		now = time.Now()
	}
	return !now.Before(l.ExpiresAt)
}

// NeedsRenew reports whether an active lease is within buffer of expiring.
func (l *LeaseState) NeedsRenew(now time.Time, buffer time.Duration) bool {
	if l == nil || !l.Active || l.Duration <= 0 || l.ExpiresAt.IsZero() {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	if buffer < 0 {
		buffer = 0
	}
	if half := l.Duration / 2; buffer > half {
		buffer = half
	}
	return !now.Before(l.ExpiresAt.Add(-buffer))
}

// Stop releases local subscription lease state and drops cached keybag material.
// subPlaybackDispatch has no server-side lease-stop action; matching Apple's
// native client endLease() lifecycle, stopping is purely local with zero HTTP calls.
func (l *LeaseState) Stop(now time.Time) {
	if l == nil {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	if l.Active || l.StoppedAt.IsZero() {
		l.StoppedAt = now
	}
	l.Active = false
	l.ExpiresAt = time.Time{}
	l.StopMode = "local"
	l.SubKeyBag = nil
	l.Raw = nil
}

// Clone returns an isolated snapshot copy of l so callers cannot race with
// concurrent renewals or local stops on shared slice/pointer/map fields.
func (l *LeaseState) Clone() *LeaseState {
	if l == nil {
		return nil
	}
	cp := *l
	if l.OfflineSlotAvailable != nil {
		v := *l.OfflineSlotAvailable
		cp.OfflineSlotAvailable = &v
	}
	if l.SubKeyBag != nil {
		cp.SubKeyBag = bytes.Clone(l.SubKeyBag)
	}
	if l.Raw != nil {
		cp.Raw = maps.Clone(l.Raw)
	}
	return &cp
}

// StartLease starts a subscription playback lease via subPlaybackDispatch
// using sync_type=308 JSON dispatch.
func (c *Client) StartLease(ctx context.Context) (*LeaseState, error) {
	guid := c.EffectiveGUID()
	doc, err := c.requestLease(ctx, LeaseActionStart, guid, "")
	if err != nil {
		return nil, err
	}
	dur, offlineSlot, bag, err := validateLeaseDoc(doc, LeaseActionStart)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	return &LeaseState{
		GUID:                 guid,
		Active:               true,
		StartedAt:            now,
		RenewedAt:            now,
		Duration:             dur,
		ExpiresAt:            now.Add(dur),
		OfflineSlotAvailable: offlineSlot,
		RenewCount:           0,
		SubKeyBag:            bag,
		Raw:                  doc,
	}, nil
}

// RenewLease renews an active subscription playback lease (updating lease in
// place when non-nil, or returning a new LeaseState otherwise). adamID is optional.
func (c *Client) RenewLease(ctx context.Context, lease *LeaseState, adamID string) (*LeaseState, error) {
	guid := c.EffectiveGUID()
	if lease != nil && lease.GUID != "" {
		guid = lease.GUID
	}
	doc, err := c.requestLease(ctx, LeaseActionRenew, guid, adamID)
	if err != nil {
		return nil, err
	}
	dur, offlineSlot, bag, err := validateLeaseDoc(doc, LeaseActionRenew)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if lease == nil {
		return &LeaseState{
			GUID:                 guid,
			Active:               true,
			StartedAt:            now,
			RenewedAt:            now,
			Duration:             dur,
			ExpiresAt:            now.Add(dur),
			OfflineSlotAvailable: offlineSlot,
			RenewCount:           1,
			SubKeyBag:            bag,
			Raw:                  doc,
		}, nil
	}
	lease.Active = true
	lease.RenewedAt = now
	lease.Duration = dur
	lease.ExpiresAt = now.Add(dur)
	if offlineSlot != nil {
		lease.OfflineSlotAvailable = offlineSlot
	}
	lease.RenewCount++
	lease.StoppedAt = time.Time{}
	lease.StopMode = ""
	if len(bag) > 0 {
		lease.SubKeyBag = bag
	}
	lease.Raw = doc
	return lease, nil
}

// DownloadLease requests a download-scoped subscription lease for adamID.
func (c *Client) DownloadLease(ctx context.Context, adamID string) (*LeaseState, error) {
	guid := c.EffectiveGUID()
	doc, err := c.requestLease(ctx, LeaseActionDownload, guid, adamID)
	if err != nil {
		return nil, err
	}
	dur, offlineSlot, bag, err := validateLeaseDoc(doc, LeaseActionDownload)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	return &LeaseState{
		GUID:                 guid,
		Active:               true,
		StartedAt:            now,
		RenewedAt:            now,
		Duration:             dur,
		ExpiresAt:            now.Add(dur),
		OfflineSlotAvailable: offlineSlot,
		RenewCount:           0,
		SubKeyBag:            bag,
		Raw:                  doc,
	}, nil
}

func (c *Client) requestLease(ctx context.Context, action, guid, adamID string) (map[string]any, error) {
	action = strings.TrimSpace(action)
	if action == "" {
		return nil, errors.New("amcore: empty lease action")
	}
	dsid, err := strconv.ParseUint(strings.TrimSpace(c.session.DSID), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("amcore: invalid session dsid %q: %w", c.session.DSID, err)
	}
	mid18, err := fairplay.MachineID18FromGUID(guid)
	if err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		pkt, err := fairplay.GenerateSBSync(dsid, fairplay.SyncTypeLease, c.store.Profile().State.ProfileData, mid18, nil)
		if err != nil {
			return nil, err
		}
		payload := map[string]any{
			"guid":   guid,
			"action": action,
			"sbsync": base64.StdEncoding.EncodeToString(pkt),
		}
		if trimmed := strings.TrimSpace(adamID); trimmed != "" {
			if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
				payload["salableAdamId"] = n
			} else {
				payload["salableAdamId"] = trimmed
			}
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		status, _, respBody, err := c.doStoreRequest(ctx, http.MethodPost, DispatchURL, map[string]string{
			"Content-Type": "application/json",
			"Accept":       "*/*",
		}, body, account.RequestOptions{})
		if err != nil {
			return nil, fmt.Errorf("amcore: subPlaybackDispatch %s request: %w", action, err)
		}
		if status != http.StatusOK {
			if sf := account.ClassifySessionFailure(status, nil); sf != nil {
				return nil, fmt.Errorf("%w: subPlaybackDispatch %s %s", ErrSessionExpired, action, sf.Reason)
			}
			return nil, fmt.Errorf("amcore: subPlaybackDispatch %s HTTP %d", action, status)
		}
		doc, err := decodeLeaseBody(respBody)
		if err != nil {
			return nil, fmt.Errorf("amcore: decode subPlaybackDispatch %s reply: %w", action, err)
		}
		if attempt == 0 && fairplay.IsAMDClockRetryable(doc) {
			continue
		}
		return doc, nil
	}
	return nil, fmt.Errorf("amcore: subPlaybackDispatch %s exhausted retries", action)
}

func decodeLeaseBody(raw []byte) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("empty response body")
	}
	if trimmed[0] == '{' {
		var doc map[string]any
		if err := json.Unmarshal(trimmed, &doc); err != nil {
			return nil, err
		}
		if doc == nil {
			return nil, errors.New("unexpected null JSON document")
		}
		return doc, nil
	}
	return plist.UnmarshalXMLDict(trimmed)
}

func validateLeaseDoc(doc map[string]any, action string) (time.Duration, *bool, []byte, error) {
	if account.IsDeviceLimitDoc(doc) {
		return 0, nil, nil, fmt.Errorf("%w: subPlaybackDispatch %s", ErrDeviceLimitReached, action)
	}
	if sf := account.ClassifySessionFailure(http.StatusOK, doc); sf != nil {
		return 0, nil, nil, fmt.Errorf("%w: subPlaybackDispatch %s %s", ErrSessionExpired, action, sf.Reason)
	}
	mAllowed, hasAllowed := doc["m-allowed"].(bool)
	failureType := strings.TrimSpace(anyString(doc["failureType"]))
	if failureType != "" || (hasAllowed && !mAllowed) {
		return 0, nil, nil, fmt.Errorf("amcore: %s (%s)", action, fairplay.FormatDispatchFailure(doc, fmt.Sprintf("subPlaybackDispatch %s rejected", action)))
	}
	secs := positiveInt64(doc["leaseDurationInSeconds"])
	if secs <= 0 {
		return 0, nil, nil, fmt.Errorf("amcore: subPlaybackDispatch %s returned no valid leaseDurationInSeconds", action)
	}
	var offlineSlot *bool
	if v, ok := doc["offlineSlotAvailable"].(bool); ok {
		b := v
		offlineSlot = &b
	}
	return time.Duration(secs) * time.Second, offlineSlot, extractSubKeyBag(doc), nil
}

func extractSubKeyBag(doc map[string]any) []byte {
	candidates := []map[string]any{doc}
	if list, ok := doc["songList"].([]any); ok && len(list) > 0 {
		if first, ok := list[0].(map[string]any); ok {
			candidates = append(candidates, first)
		}
	}
	for _, src := range candidates {
		for _, k := range []string{"subKeyBag", "sub-key-bag", "subscription-key-bag"} {
			switch v := src[k].(type) {
			case []byte:
				if len(v) > 0 {
					return append([]byte(nil), v...)
				}
			case string:
				s := strings.TrimSpace(v)
				if s == "" {
					continue
				}
				if dec, err := base64.StdEncoding.DecodeString(s); err == nil && len(dec) > 0 {
					return dec
				}
			}
		}
	}
	return nil
}

func anyString(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatInt(int64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	default:
		return fmt.Sprint(x)
	}
}

func positiveInt64(v any) int64 {
	switch x := v.(type) {
	case float64:
		if x > 0 {
			return int64(x)
		}
	case int64:
		if x > 0 {
			return x
		}
	case int:
		if x > 0 {
			return int64(x)
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// StartLease starts a subscription playback lease for the selected account.
func (m *Manager) StartLease(ctx context.Context, selector string) (*LeaseState, error) {
	cl, _, err := m.Account(selector)
	if err != nil {
		return nil, err
	}
	return cl.StartLease(ctx)
}

// RenewLease renews a subscription playback lease for the selected account.
func (m *Manager) RenewLease(ctx context.Context, selector string, lease *LeaseState, adamID string) (*LeaseState, error) {
	cl, _, err := m.Account(selector)
	if err != nil {
		return nil, err
	}
	return cl.RenewLease(ctx, lease, adamID)
}

// DownloadLease requests a download-scoped subscription lease for the selected account.
func (m *Manager) DownloadLease(ctx context.Context, selector, adamID string) (*LeaseState, error) {
	cl, _, err := m.Account(selector)
	if err != nil {
		return nil, err
	}
	return cl.DownloadLease(ctx, adamID)
}
