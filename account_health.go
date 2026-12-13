package amcore

import (
	"errors"
	"strings"
	"sync"
	"time"
)

// IsAccountFailure reports errors for which another eligible account may
// help. Network errors and a song being unavailable do not condemn a login.
func IsAccountFailure(err error) bool {
	return errors.Is(err, ErrSessionExpired) || errors.Is(err, ErrDeviceLimitReached) ||
		errors.Is(err, ErrSubscriptionInactive)
}

// AccountHealth lets a host share session and device failures between its
// own calls and the Manager's pool. The zero value is ready for use. Keep one
// per account store, keyed by canonical account IDs, not storefronts.
type AccountHealth struct {
	mu   sync.RWMutex
	byID map[string]AccountState
}

// AccountState is a snapshot of the host's observations for one login.
type AccountState struct {
	SessionExpired   bool
	DeviceLimitUntil time.Time
}

// Degraded reports whether another ready login should be preferred.
func (s AccountState) Degraded(now time.Time) bool {
	return s.SessionExpired || now.Before(s.DeviceLimitUntil)
}

// State returns the latest snapshot. A nil tracker imposes no preference.
func (h *AccountHealth) State(id string) AccountState {
	if h == nil {
		return AccountState{}
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.byID[id]
}

// Observe records a session rejection or a device limit and returns both
// snapshots for change notifications. A successful operation or a new login
// (err == nil) clears the record. Other errors leave it unchanged.
func (h *AccountHealth) Observe(id string, err error, now time.Time, deviceCooldown time.Duration) (before, after AccountState) {
	if id == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	before = h.byID[id]
	if err == nil {
		delete(h.byID, id)
		return before, AccountState{}
	}
	after = before
	if errors.Is(err, ErrSessionExpired) {
		after.SessionExpired = true
	}
	if until := now.Add(deviceCooldown); deviceCooldown > 0 && errors.Is(err, ErrDeviceLimitReached) && until.After(after.DeviceLimitUntil) {
		after.DeviceLimitUntil = until
	}
	if after != before {
		if h.byID == nil {
			h.byID = make(map[string]AccountState)
		}
		h.byID[id] = after
	}
	return
}

// Candidates selects ordered IDs for host-managed same-region fallback.
// Put the default account first. Explicit logins are never substituted,
// even if unhealthy. An ambiguous alias returns no IDs and explicit=true:
// do not substitute a regional or remote login. An all-degraded region may
// still probe its own logins.
func (h *AccountHealth) Candidates(ordered []AccountInfo, selector string, now time.Time) (ids []string, explicit bool) {
	if len(ordered) == 0 {
		return nil, false
	}
	region := strings.TrimSpace(selector)
	if region == "" {
		region = ordered[0].Region
		if region == "" {
			return []string{ordered[0].ID}, false
		}
	} else {
		for _, a := range ordered {
			if strings.EqualFold(a.ID, region) {
				return []string{a.ID}, true
			}
		}
		for _, a := range ordered {
			if matchesAccountSelector(a.ID, a.Name, a.DSID, region) {
				if len(ids) != 0 {
					return nil, true
				}
				ids = []string{a.ID}
			}
		}
		if len(ids) != 0 {
			return ids, true
		}
	}
	return h.regionCandidates(ordered, region, now), false
}

// RegionCandidates selects ordered IDs in region for pooled storefront routing,
// never matching account IDs, Apple IDs, or DSIDs that happen to collide with a
// two-letter storefront code. When region is empty, the first ordered account's
// region is used. An all-degraded region still returns its degraded logins.
func (h *AccountHealth) RegionCandidates(ordered []AccountInfo, region string, now time.Time) []string {
	if len(ordered) == 0 {
		return nil
	}
	reg := strings.TrimSpace(region)
	if reg == "" {
		reg = ordered[0].Region
		if reg == "" {
			return []string{ordered[0].ID}
		}
	}
	return h.regionCandidates(ordered, reg, now)
}

func (h *AccountHealth) regionCandidates(ordered []AccountInfo, region string, now time.Time) []string {
	var ids, degraded []string
	for _, a := range ordered {
		if !strings.EqualFold(a.Region, region) {
			continue
		}
		if a.Ready && !h.State(a.ID).Degraded(now) {
			ids = append(ids, a.ID)
		} else {
			degraded = append(degraded, a.ID)
		}
	}
	if len(ids) == 0 {
		return degraded
	}
	return ids
}
