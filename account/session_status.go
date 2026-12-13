package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

var (
	// ErrSessionExpired indicates Apple rejected the stored Store session and re-login is required.
	ErrSessionExpired = errors.New("account: store session expired")
	// ErrDeviceLimitReached indicates Apple returned 3058 (10-device slot limit reached).
	ErrDeviceLimitReached = errors.New("account: device slot limit reached (3058)")
	// ErrSubscriptionInactive indicates the Apple ID has no active Apple Music subscription.
	ErrSubscriptionInactive = errors.New("account: Apple Music subscription inactive")
	// ErrReauthRequired indicates a sensitive endpoint (e.g. device slot management) requires fresh auth (5008/401).
	ErrReauthRequired = errors.New("account: fresh authentication required")
)

const (
	subscriptionStatusEndpoint = "getSubscriptionStatusSrv"
	accountFlagsEndpoint       = "account-flags"
)

var sessionExpiredCodes = map[string]bool{
	"2002":  true,
	"2019":  true,
	"2034":  true,
	"2042":  true,
	"2059":  true,
	"5000":  true,
	"5002":  true,
	"9006":  true,
	"9610":  true,
	"-5000": true,
	"401":   true,
}

var nonExpiredServiceCodes = map[string]bool{
	"3046":   true, // item playback not permitted in current storefront/region
	"3058":   true, // 10-device slot limit reached
	"3076":   true, // song currently unavailable in current storefront/region
	"3077":   true, // playback asset unavailable for storefront/account
	"5113":   true, // FairPlay subscription keybag/sbsync refresh refused
	"-1002":  true, // /music/fps key or adamId unavailable for storefront/track
	"-29004": true,
	"-22947": true,
}

var (
	subActiveStates = map[string]bool{
		"enabled": true, "active": true, "subscribed": true,
		"trial": true, "in_trial": true, "grace_period": true,
	}
	subExpiredStates = map[string]bool{
		"expired": true, "lapsed": true, "billing_retry_expired": true,
	}
	subInactiveStates = map[string]bool{
		"disabled": true, "inactive": true, "none": true,
		"not_subscribed": true, "notsubscribed": true, "unsubscribed": true,
		"canceled": true, "cancelled": true, "revoked": true, "suspended": true,
	}
	safeAccountFlagKeys = []string{
		"isDisabledAccount",
		"isRestrictedAccount",
		"isInBadCredit",
		"isInRestrictedRegion",
		"isManagedAccount",
		"underThirteen",
		"hasAgreedToTerms",
		"isInFamily",
		"hasSubscriptionFamilySharingEnabled",
	}
	safeMusicSubKeys = []string{
		"status",
		"reason",
		"expirationDate",
		"isAutoRenewEnabled",
		"isInFreeTrial",
		"isInFreePeriod",
		"isFamilySubscription",
		"isPurchaser",
		"isActive",
		"isSubscribed",
		"active",
		"subscribed",
	}
)

var serviceErrorHints = map[string][2]string{
	"-22947": {
		"Two-factor authentication (2FA) code required",
		"check your trusted device for the 6-digit code and submit it to complete sign-in",
	},
	"-29004": {
		"Invalid device state",
		"verify or reprovision the store device profile",
	},
	"3058": {
		"Authorized device slot limit reached",
		"remove an unused device slot to free capacity or reuse an already-enrolled device profile",
	},
	"AMD-Action:subPlaybackDispatch:SM": {
		"AMD device/OTP verification rejected on subPlaybackDispatch",
		"check system clock synchronization, verify the store device profile, or re-authenticate",
	},
	"AMD-Action::SM": {
		"AMD device/clock sync rejected during sign-in",
		"check system clock synchronization and retry provisioning",
	},
	"AMD-Action::RP": {
		"AMD device profile mismatch",
		"re-provision the device profile and sign in again",
	},
	"5113": {
		"FairPlay subscription keybag/sbsync refresh refused",
		"verify the store device profile User-Agent carries (dt:66) and the account has an active subscription, then re-authenticate",
	},
	"3076": {
		"Track is currently unavailable in this account's storefront or region",
		"verify storefront availability for this track",
	},
	"3077": {
		"Playback asset unavailable for this account or storefront",
		"verify storefront availability for this track",
	},
	"3046": {
		"Item playback not permitted in the current storefront or region",
		"verify that your account storefront matches the track region",
	},
	"3006": {
		"Account authorization refused for playback",
		"re-authenticate to refresh account credentials and verify subscription eligibility",
	},
}

// ServiceErrorHint returns an actionable human-readable diagnosis for known
// Apple Store service error codes, failure types, statuses, or customer messages.
func ServiceErrorHint(codes ...any) string {
	for _, raw := range codes {
		key := cleanCode(raw)
		if key == "" {
			continue
		}
		if entry, ok := serviceErrorHints[key]; ok {
			return fmt.Sprintf("[%s] %s. Next: %s", key, entry[0], entry[1])
		}
		if strings.HasPrefix(key, "AMD-Action:subPlaybackDispatch") {
			entry := serviceErrorHints["AMD-Action:subPlaybackDispatch:SM"]
			return fmt.Sprintf("[%s] %s. Next: %s", key, entry[0], entry[1])
		}
		if strings.HasPrefix(key, "AMD-Action::SM") {
			entry := serviceErrorHints["AMD-Action::SM"]
			return fmt.Sprintf("[%s] %s. Next: %s", key, entry[0], entry[1])
		}
		if strings.HasPrefix(key, "AMD-Action::RP") {
			entry := serviceErrorHints["AMD-Action::RP"]
			return fmt.Sprintf("[%s] %s. Next: %s", key, entry[0], entry[1])
		}
	}
	return ""
}

func sanitizeAccountFlags(raw any) map[string]bool {
	m, ok := raw.(map[string]any)
	if !ok {
		if bm, ok := raw.(map[string]bool); ok {
			out := make(map[string]bool, len(bm))
			for _, k := range safeAccountFlagKeys {
				if v, exists := bm[k]; exists {
					out[k] = v
				}
			}
			return out
		}
		return nil
	}
	out := map[string]bool{}
	for _, k := range safeAccountFlagKeys {
		if b, ok := m[k].(bool); ok {
			out[k] = b
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sanitizeSubscriptionStatus(raw any) map[string]any {
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	out := map[string]any{}
	switch v := m["status"].(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			out["status"] = v
		}
	case int, int64, float64:
		out["status"] = v
	}
	for _, key := range []string{
		"isSubscribed",
		"isActive",
		"active",
		"subscribed",
		"isFamilySubscription",
		"isPurchaser",
	} {
		if b, ok := m[key].(bool); ok {
			out[key] = b
		}
	}
	if exp := parseEpochTime(m["expirationDate"]); exp != nil {
		out["expirationDate"] = exp.UnixMilli()
	}
	if musicBlock, ok := m["music"].(map[string]any); ok {
		cleanMusic := map[string]any{}
		for _, key := range safeMusicSubKeys {
			val, exists := musicBlock[key]
			if !exists || val == nil {
				continue
			}
			switch x := val.(type) {
			case bool, int, int64, uint64, float64:
				cleanMusic[key] = x
			case string:
				if len(x) <= 64 && !strings.Contains(x, "@") {
					cleanMusic[key] = x
				}
			}
		}
		if len(cleanMusic) > 0 {
			out["music"] = cleanMusic
		}
	}
	if fam, ok := m["family"].(map[string]any); ok {
		if hasFam, ok := fam["hasFamily"].(bool); ok {
			out["family"] = map[string]any{"hasFamily": hasFam}
		}
	}
	if terms, ok := m["terms"].([]any); ok {
		var cleanTerms []map[string]any
		limit := len(terms)
		if limit > 4 {
			limit = 4
		}
		for _, item := range terms[:limit] {
			tm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			entry := map[string]any{}
			if tp, ok := tm["type"].(string); ok && len(tp) <= 32 {
				entry["type"] = tp
			}
			for _, numKey := range []string{"agreedToTerms", "latestTerms"} {
				switch nv := tm[numKey].(type) {
				case int:
					entry[numKey] = nv
				case int64:
					entry[numKey] = nv
				case float64:
					if math.Trunc(nv) == nv {
						entry[numKey] = int64(nv)
					}
				}
			}
			if len(entry) > 0 {
				cleanTerms = append(cleanTerms, entry)
			}
		}
		if len(cleanTerms) > 0 {
			out["terms"] = cleanTerms
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SessionFailure describes a classified store session expiry response.
type SessionFailure struct {
	Expired     bool
	Reason      string
	HTTPStatus  int
	FailureType string
	ErrorCode   string
}

func cleanCode(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case bool:
		return ""
	case string:
		return strings.TrimSpace(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float64:
		if math.Trunc(x) == x {
			return strconv.FormatInt(int64(x), 10)
		}
		return strings.TrimSpace(fmt.Sprint(x))
	default:
		return strings.TrimSpace(fmt.Sprint(x))
	}
}

// IsDeviceLimitDoc reports whether doc indicates Apple's 10-device slot limit (3058).
func IsDeviceLimitDoc(doc map[string]any) bool {
	if doc == nil {
		return false
	}
	for _, k := range []string{"failureType", "errorCode", "status"} {
		if cleanCode(doc[k]) == "3058" {
			return true
		}
	}
	return false
}

// ClassifySessionFailure inspects an HTTP status and/or decoded Store plist/JSON
// document to determine whether the session has expired and requires re-login.
func ClassifySessionFailure(httpStatus int, doc map[string]any) *SessionFailure {
	if httpStatus == http.StatusUnauthorized || httpStatus == http.StatusForbidden {
		return &SessionFailure{
			Expired:    true,
			Reason:     fmt.Sprintf("HTTP %d", httpStatus),
			HTTPStatus: httpStatus,
		}
	}
	if doc == nil {
		return nil
	}
	failure := cleanCode(doc["failureType"])
	errCode := cleanCode(doc["errorCode"])
	docStatus := cleanCode(doc["status"])
	codes := []string{}
	for _, c := range []string{failure, errCode, docStatus} {
		if c != "" {
			codes = append(codes, c)
		}
	}
	for _, c := range codes {
		if nonExpiredServiceCodes[c] {
			return nil
		}
	}
	for _, c := range codes {
		if sessionExpiredCodes[c] {
			fDisp := failure
			if fDisp == "" {
				fDisp = "-"
			}
			eDisp := errCode
			if eDisp == "" {
				eDisp = "-"
			}
			return &SessionFailure{
				Expired:     true,
				Reason:      fmt.Sprintf("store rejected session (failure=%s, errorCode=%s)", fDisp, eDisp),
				HTTPStatus:  httpStatus,
				FailureType: failure,
				ErrorCode:   errCode,
			}
		}
	}
	// Only an explicit sessionExpiredCodes hit (or HTTP 401/403 above) marks
	// the session expired. Non-session playback/authorization refusals such as
	// 5113 must surface as service errors rather than SessionExpired (Hiro 5b25dbe).
	return nil
}

// SubscriptionStatus summarizes an account's Apple Music subscription state.
type SubscriptionStatus struct {
	Active    *bool      `json:"active"`
	State     string     `json:"state"`
	RawStatus string     `json:"raw_status,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	IsFamily  bool       `json:"is_family,omitempty"`
	Reason    string     `json:"reason,omitempty"`
	Source    string     `json:"source,omitempty"`
}

func boolPtr(v bool) *bool { return &v }

func optionalBoolField(m map[string]any, key string) (bool, bool) {
	if m == nil {
		return false, false
	}
	b, ok := m[key].(bool)
	return b, ok
}

func parseEpochTime(v any) *time.Time {
	if v == nil {
		return nil
	}
	var num float64
	switch x := v.(type) {
	case bool:
		return nil
	case int:
		num = float64(x)
	case int64:
		num = float64(x)
	case uint64:
		num = float64(x)
	case float64:
		num = x
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return nil
		}
		num = f
	default:
		return nil
	}
	if num <= 0 {
		return nil
	}
	if num > 1e11 {
		num /= 1000.0
	}
	sec := int64(num)
	nsec := int64((num - float64(sec)) * 1e9)
	t := time.Unix(sec, nsec).UTC()
	return &t
}

// EvaluateSubscriptionStatus interprets cached session fields or online
// getSubscriptionStatusSrv / account-flags payloads.
func EvaluateSubscriptionStatus(doc map[string]any, now time.Time, source string) SubscriptionStatus {
	res := SubscriptionStatus{State: "unknown", Source: source}
	if doc == nil {
		return res
	}
	if now.IsZero() {
		now = time.Now()
	}

	// Check restricted account flags first.
	if flags, ok := doc["accountFlags"].(map[string]any); ok {
		restricted := []struct{ key, label string }{
			{"isDisabledAccount", "account disabled"},
			{"isRestrictedAccount", "account restricted"},
			{"isInBadCredit", "account billing issue"},
			{"isInRestrictedRegion", "account in restricted region"},
		}
		for _, r := range restricted {
			if b, ok := flags[r.key].(bool); ok && b {
				res.Active = boolPtr(false)
				res.State = "restricted"
				res.RawStatus = "restricted"
				res.Reason = r.label
				return res
			}
		}
	}

	// Unwrap nested subscriptionStatus / music containers.
	sub := doc
	if nested, ok := doc["subscriptionStatus"].(map[string]any); ok {
		sub = nested
	}
	musicBlock, _ := sub["music"].(map[string]any)

	// Detect Family Sharing / shared member entitlement. For Family Sharing
	// members (isFamilySubscription=true or isPurchaser=false) and live
	// getSubscriptionStatusSrv responses, Apple frequently returns status="Enabled"
	// alongside a historical/past expirationDate from an earlier bundle or
	// individual cycle. Never override Apple's authoritative Enabled status to
	// expired in those cases.
	isFamily, _ := optionalBoolField(musicBlock, "isFamilySubscription")
	if !isFamily {
		isFamily, _ = optionalBoolField(sub, "isFamilySubscription")
	}
	isPurchaser, hasPurchaser := optionalBoolField(musicBlock, "isPurchaser")
	if !hasPurchaser {
		isPurchaser, hasPurchaser = optionalBoolField(sub, "isPurchaser")
	}
	if isFamily {
		res.IsFamily = true
	}
	trustActiveOverPastExpiry := source == subscriptionStatusEndpoint || isFamily || (hasPurchaser && !isPurchaser)

	// Extract expiration timestamp if present.
	for _, m := range []map[string]any{musicBlock, sub} {
		if m != nil && res.ExpiresAt == nil {
			if exp := parseEpochTime(m["expirationDate"]); exp != nil {
				res.ExpiresAt = exp
			}
		}
	}

	// Check explicit string status fields.
	for _, m := range []map[string]any{musicBlock, sub} {
		if m == nil {
			continue
		}
		if raw, ok := m["status"].(string); ok && strings.TrimSpace(raw) != "" {
			norm := strings.ToLower(strings.TrimSpace(raw))
			res.RawStatus = raw
			switch {
			case subActiveStates[norm]:
				if res.ExpiresAt != nil && !res.ExpiresAt.After(now) {
					if trustActiveOverPastExpiry {
						res.ExpiresAt = nil
					} else {
						res.Active = boolPtr(false)
						res.State = "expired"
						res.Reason = "subscription expired"
						return res
					}
				}
				res.Active = boolPtr(true)
				res.State = "active"
				return res
			case subExpiredStates[norm]:
				res.Active = boolPtr(false)
				res.State = "expired"
				res.Reason = "subscription " + norm
				return res
			case subInactiveStates[norm]:
				res.Active = boolPtr(false)
				res.State = "inactive"
				res.Reason = "subscription " + norm
				return res
			}
		}
		for _, bk := range []string{"isActive", "isSubscribed", "active", "subscribed"} {
			if b, ok := m[bk].(bool); ok {
				if b {
					if res.ExpiresAt != nil && !res.ExpiresAt.After(now) {
						if trustActiveOverPastExpiry {
							res.ExpiresAt = nil
						} else {
							res.Active = boolPtr(false)
							res.State = "expired"
							res.Reason = "subscription expired"
							return res
						}
					}
					res.Active = boolPtr(true)
					res.State = "active"
					return res
				}
				res.Active = boolPtr(false)
				res.State = "inactive"
				res.Reason = bk + "=false"
				return res
			}
		}
	}

	return res
}

// SubscriptionStatus checks the account's Apple Music subscription status,
// first from cached session metadata (zero requests) and then online via
// getSubscriptionStatusSrv / account-flags when unknown or when cached
// metadata looks expired (in case an auto-renewed or shared plan updated).
func (c *StoreClient) SubscriptionStatus(ctx context.Context, session *StoreSession) (SubscriptionStatus, error) {
	now := time.Now()
	var staleLocal *SubscriptionStatus
	if session != nil && session.Account != nil {
		local := EvaluateSubscriptionStatus(session.Account, now, "session")
		if local.Active != nil {
			if *local.Active || local.State != "expired" {
				return local, nil
			}
			// Cached session expirationDate may be stale after renewal; verify online.
			staleLocal = &local
		}
	}

	bag, err := c.LoadBag(ctx)
	if err != nil {
		if staleLocal != nil {
			return *staleLocal, nil
		}
		return SubscriptionStatus{State: "unavailable", Reason: err.Error()}, nil
	}

	for _, ep := range []string{accountFlagsEndpoint} {
		rawURL, _ := bag[ep].(string)
		if !strings.HasPrefix(rawURL, "https://") {
			continue
		}
		status, _, body, reqErr := c.Request(ctx, session, http.MethodGet, rawURL, map[string]string{
			"Accept": "application/json, text/xml, */*",
		}, nil)
		if reqErr != nil {
			continue
		}
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return SubscriptionStatus{State: "session_expired", Source: ep, Reason: fmt.Sprintf("HTTP %d", status)},
				fmt.Errorf("%w: HTTP %d", ErrSessionExpired, status)
		}
		if status != http.StatusOK || len(bytesTrimLeftSpace(body)) == 0 {
			continue
		}
		doc, decErr := decodeJSONOrPlistDict(body)
		if decErr != nil || doc == nil {
			continue
		}
		if sf := ClassifySessionFailure(status, doc); sf != nil {
			return SubscriptionStatus{State: "session_expired", Source: ep, Reason: sf.Reason},
				fmt.Errorf("%w: %s", ErrSessionExpired, sf.Reason)
		}
		eval := EvaluateSubscriptionStatus(doc, now, ep)
		if eval.Active != nil {
			if *eval.Active && session != nil {
				if session.Account == nil {
					session.Account = map[string]any{}
				}
				session.Account["subscriptionStatus"] = doc
			}
			return eval, nil
		}
		if ep == accountFlagsEndpoint {
			if flags, ok := doc["accountFlags"].(map[string]any); ok {
				if session != nil {
					if session.Account == nil {
						session.Account = map[string]any{}
					}
					session.Account["accountFlags"] = flags
				}
				if staleLocal != nil {
					return *staleLocal, nil
				}
				eval.State = "account_ok"
				return eval, nil
			}
		}
	}

	if staleLocal != nil {
		return *staleLocal, nil
	}
	return SubscriptionStatus{State: "unavailable", Source: "none", Reason: "subscription endpoint unavailable"}, nil
}

func decodeJSONOrPlistDict(body []byte) (map[string]any, error) {
	trimmed := bytesTrimLeftSpace(body)
	if len(trimmed) == 0 {
		return map[string]any{}, nil
	}
	if trimmed[0] == '{' {
		var doc map[string]any
		if err := json.Unmarshal(trimmed, &doc); err != nil {
			return nil, err
		}
		return doc, nil
	}
	if trimmed[0] == '<' {
		return plist.UnmarshalXMLDict(trimmed)
	}
	return nil, errors.New("account: response is neither JSON nor XML plist")
}
