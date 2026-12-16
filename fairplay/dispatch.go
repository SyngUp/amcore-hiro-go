package fairplay

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

// ErrNoHLSPlaylist reports that subPlaybackDispatch returned a song item
// carrying only legacy non-HLS assets (for example .m4p) and no HLS master
// playlist URL.
var ErrNoHLSPlaylist = errors.New("subPlaybackDispatch returned no HLS playlist URL")

func isExplicitNonHLSURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return true
	}
	p := strings.ToLower(u.Path)
	for _, ext := range []string{".m4p", ".m4a", ".mp4", ".m4v", ".mov", ".aac", ".mp3", ".flac", ".alac", ".wav"} {
		if strings.HasSuffix(p, ext) {
			return true
		}
	}
	return false
}

func isHLSPlaylistURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	p := strings.ToLower(u.Path)
	return strings.HasSuffix(p, ".m3u8") || strings.HasSuffix(p, ".m3u")
}

// BuildDispatchBody builds the XML plist body for subPlaybackDispatch.
func BuildDispatchBody(guid, adamID string, sbsyncPkt, kbsyncPkt []byte) ([]byte, error) {
	doc := map[string]any{
		"guid":              guid,
		"salableAdamId":     adamID,
		"productType":       "S",
		"pricingParameters": "SUBS",
		"price":             "0",
	}
	if len(kbsyncPkt) > 0 {
		doc["kbsync"] = kbsyncPkt
	}
	if len(sbsyncPkt) > 0 {
		doc["sbsync"] = base64.StdEncoding.EncodeToString(sbsyncPkt)
	}
	return plist.MarshalXML(doc)
}

// DispatchPlaylistURL extracts the master HLS playlist URL from a decoded
// subPlaybackDispatch plist dictionary.
func DispatchPlaylistURL(doc map[string]any) (string, error) {
	item := firstSongItem(doc)
	if item == nil {
		return "", errors.New("subPlaybackDispatch returned no items")
	}
	hasNonHLSAsset := false
	for _, key := range []string{"mp-hls-playlist-url", "hls-playlist-url"} {
		if s, ok := item[key].(string); ok {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			if isExplicitNonHLSURL(s) {
				hasNonHLSAsset = true
				continue
			}
			return s, nil
		}
	}
	if assets, ok := item["assets"].([]any); ok {
		for _, a := range assets {
			if m, ok := a.(map[string]any); ok {
				if u, ok := m["URL"].(string); ok {
					u = strings.TrimSpace(u)
					if u == "" {
						continue
					}
					if isHLSPlaylistURL(u) {
						return u, nil
					}
					hasNonHLSAsset = true
				}
			}
		}
	}
	if hasNonHLSAsset {
		return "", ErrNoHLSPlaylist
	}
	return "", errors.New("subPlaybackDispatch returned no playlist URL")
}

// DispatchCKC extracts an optional inline base64 CKC blob from a decoded
// subPlaybackDispatch plist dictionary.
func DispatchCKC(doc map[string]any) ([]byte, error) {
	item := firstSongItem(doc)
	if item == nil {
		return nil, nil
	}
	enc, ok := item["ckc"].(string)
	if !ok || enc == "" {
		return nil, nil
	}
	return base64.StdEncoding.DecodeString(enc)
}

func firstSongItem(doc map[string]any) map[string]any {
	if doc == nil {
		return nil
	}
	list, ok := doc["songList"].([]any)
	if !ok || len(list) == 0 {
		return nil
	}
	m, _ := list[0].(map[string]any)
	return m
}

// DispatchDiagnostics holds structured server refusal fields and recovery
// guidance extracted from a failed subPlaybackDispatch response.
type DispatchDiagnostics struct {
	FailureType     string
	ErrorCode       string
	Status          string
	MAllowed        *bool
	CustomerMessage string
	DialogMessage   string
	Hint            string
}

var dispatchServiceHints = map[string]string{
	"AMD-Action:subPlaybackDispatch:SM": "AMD device/OTP verification rejected on subPlaybackDispatch — check system clock synchronization (or stale CDN clock skew), verify the store profile, or re-authenticate.",
	"5113":                              "FairPlay subscription keybag/sbsync refresh refused — verify the store profile User-Agent carries (dt:66) and that the account has an active subscription, then re-authenticate.",
	"3076":                              "Track is currently unavailable for this account or storefront — verify storefront availability for this track.",
	"3077":                              "Playback asset unavailable for this account or storefront — verify storefront availability for this track.",
	"3046":                              "Item playback not permitted in the current storefront or region — verify that your account storefront matches the track region.",
	"3006":                              "Account authorization refused for playback — refresh account credentials and verify subscription eligibility.",
}

func cleanDocStr(v any) string {
	if v == nil {
		return ""
	}
	if _, isBool := v.(bool); isBool {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func extractDialogMessage(doc map[string]any) string {
	dialog, ok := doc["dialog"].(map[string]any)
	if !ok {
		return ""
	}
	var parts []string
	for _, key := range []string{"message", "explanation"} {
		val := cleanDocStr(dialog[key])
		if val == "" {
			continue
		}
		dup := false
		for _, p := range parts {
			if p == val {
				dup = true
				break
			}
		}
		if !dup {
			parts = append(parts, val)
		}
	}
	return strings.Join(parts, " — ")
}

func lookupDispatchHint(candidates ...string) string {
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if hint, ok := dispatchServiceHints[c]; ok {
			return hint
		}
	}
	return ""
}

// IsAMDClockRetryable reports whether doc is a transient
// AMD-Action:subPlaybackDispatch* refusal (m-allowed=false, no songList, empty
// failureType) that typically recovers on a single immediate retry after
// synchronizing the OTP clock from Apple's authoritative Date header.
func IsAMDClockRetryable(doc map[string]any) bool {
	if doc == nil {
		return false
	}
	if firstSongItem(doc) != nil {
		return false
	}
	mAllowed, hasAllowed := doc["m-allowed"].(bool)
	if !hasAllowed || mAllowed {
		return false
	}
	if cleanDocStr(doc["failureType"]) != "" {
		return false
	}
	return strings.HasPrefix(cleanDocStr(doc["customerMessage"]), "AMD-Action:subPlaybackDispatch")
}

// DiagnoseDispatchDocument extracts structured server refusal fields and
// recovery hints from a subPlaybackDispatch response dictionary.
func DiagnoseDispatchDocument(doc map[string]any) *DispatchDiagnostics {
	if doc == nil {
		return nil
	}
	failureType := cleanDocStr(doc["failureType"])
	errorCode := cleanDocStr(doc["errorCode"])
	statusStr := cleanDocStr(doc["status"])
	hasNonZeroErr := errorCode != "" && errorCode != "0"
	hasNonZeroStatus := statusStr != "" && statusStr != "0"
	mAllowed, hasAllowed := doc["m-allowed"].(bool)
	mAllowedFalse := hasAllowed && !mAllowed
	customerMsg := cleanDocStr(doc["customerMessage"])
	dialogMsg := extractDialogMessage(doc)
	hint := lookupDispatchHint(errorCode, failureType, statusStr, customerMsg)

	if failureType == "" && !hasNonZeroErr && !hasNonZeroStatus && !mAllowedFalse && customerMsg == "" && dialogMsg == "" && hint == "" {
		return nil
	}
	diag := &DispatchDiagnostics{
		FailureType:     failureType,
		CustomerMessage: customerMsg,
		DialogMessage:   dialogMsg,
		Hint:            hint,
	}
	if hasNonZeroErr {
		diag.ErrorCode = errorCode
	}
	if hasNonZeroStatus {
		diag.Status = statusStr
	}
	if mAllowedFalse {
		f := false
		diag.MAllowed = &f
	}
	return diag
}

// FormatDispatchFailure formats a clear user-facing error message for a failed
// subPlaybackDispatch response dictionary, including structured server refusal
// fields and actionable recovery hints when available.
func FormatDispatchFailure(doc map[string]any, defaultMsg string) string {
	if defaultMsg == "" {
		defaultMsg = "subPlaybackDispatch returned no playlist URL"
	}
	diag := DiagnoseDispatchDocument(doc)
	if diag == nil {
		return defaultMsg
	}
	var parts []string
	if diag.FailureType != "" {
		parts = append(parts, "failureType="+diag.FailureType)
	}
	if diag.ErrorCode != "" {
		parts = append(parts, "errorCode="+diag.ErrorCode)
	}
	if diag.Status != "" {
		parts = append(parts, "status="+diag.Status)
	}
	if diag.MAllowed != nil && !*diag.MAllowed {
		parts = append(parts, "m-allowed=false")
	}
	if diag.CustomerMessage != "" {
		parts = append(parts, "customerMessage="+diag.CustomerMessage)
	}
	if diag.DialogMessage != "" {
		parts = append(parts, "dialog="+diag.DialogMessage)
	}
	base := defaultMsg
	if len(parts) > 0 {
		base = fmt.Sprintf("subPlaybackDispatch rejected (%s)", strings.Join(parts, ", "))
	}
	if diag.Hint != "" {
		return base + " — " + diag.Hint
	}
	return base
}

// DispatchSubKeyBag extracts and base64-decodes the subscription key bag from a
// decoded subPlaybackDispatch dictionary, if present.
func DispatchSubKeyBag(doc map[string]any) []byte {
	if doc == nil {
		return nil
	}
	sources := []map[string]any{doc}
	if list, ok := doc["songList"].([]any); ok && len(list) > 0 {
		if item, ok := list[0].(map[string]any); ok {
			sources = append(sources, item)
		}
	}
	for _, src := range sources {
		for _, key := range []string{"subKeyBag", "sub-key-bag", "subscription-key-bag"} {
			switch v := src[key].(type) {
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
				if dec, err := base64.RawStdEncoding.DecodeString(s); err == nil && len(dec) > 0 {
					return dec
				}
			}
		}
	}
	return nil
}
