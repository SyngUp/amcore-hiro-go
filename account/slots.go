package account

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

const (
	ManageDevicesSlotInfoPath = "/account/v1/devices/manageDevicesSlotInfo"
	RemoveDeviceSlotPath      = "/account/v1/devices/removeDeviceSlot/{guid}"
	DefaultBuyHost            = "buy.itunes.apple.com"
	MaxDeviceSlots            = 10
)

var (
	podBuyHostRe = regexp.MustCompile(`(?i)^p\d+-buy\.itunes\.apple\.com$`)
	guidUnsafeRe = regexp.MustCompile(`[\s/\\?#%]`)
	digitsOnlyRe = regexp.MustCompile(`^\d+$`)
)

// DeviceSlot describes one remote device bound to an Apple ID (out of 10 max).
type DeviceSlot struct {
	GUID            string `json:"guid"`
	DeviceName      string `json:"device_name,omitempty"`
	ProductName     string `json:"product_name,omitempty"`
	RegisterDate    string `json:"register_date,omitempty"`
	UnlinkDisabled  bool   `json:"unlink_disabled"`
	Removable       bool   `json:"removable"`
	DaysRemaining   string `json:"days_remaining,omitempty"`
	IsCurrentDevice bool   `json:"is_current_device,omitempty"`
}

// DeviceSlotList summarizes all remote device slots bound to an Apple ID.
type DeviceSlotList struct {
	Endpoint       string       `json:"endpoint"`
	Pod            string       `json:"pod,omitempty"`
	Total          int          `json:"total"`
	Limit          int          `json:"limit"`
	RemovableCount int          `json:"removable_count"`
	LockedCount    int          `json:"locked_count"`
	AtLimit        bool         `json:"at_limit"`
	Slots          []DeviceSlot `json:"slots"`
}

// ResolveStorePod extracts the numeric Apple Store pod ID from session cookies.
func ResolveStorePod(session *StoreSession) string {
	if session == nil || session.Cookies == nil {
		return ""
	}
	for _, ck := range session.Cookies.All() {
		name := strings.ToLower(strings.TrimSpace(ck.Name))
		if name == "itspod" || name == "pod" {
			val := strings.TrimSpace(ck.Value)
			if digitsOnlyRe.MatchString(val) {
				return val
			}
		}
	}
	return ""
}

func applyPodToBuyURL(rawURL, pod string) string {
	pod = strings.TrimSpace(pod)
	if pod == "" || !digitsOnlyRe.MatchString(pod) {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	if strings.EqualFold(u.Hostname(), DefaultBuyHost) {
		host := "p" + pod + "-" + DefaultBuyHost
		if port := u.Port(); port != "" {
			host += ":" + port
		}
		u.Host = host
		return u.String()
	}
	return rawURL
}

// resolveDeviceSlotURLs resolves (manageDevicesSlotInfo URL, removeDeviceSlot template URL)
// using the Store bag and account pod routing.
func resolveDeviceSlotURLs(pod string, bag map[string]any) (listURL, removeTemplate string, err error) {
	pod = strings.TrimSpace(pod)
	if pod != "" && !digitsOnlyRe.MatchString(pod) {
		return "", "", fmt.Errorf("account: invalid pod identifier %q", pod)
	}
	defaultHost := DefaultBuyHost
	if pod != "" {
		defaultHost = "p" + pod + "-" + DefaultBuyHost
	}
	bagList, _ := bag["manageDevicesSlotInfo"].(string)
	bagRemove, _ := bag["removeDeviceSlot"].(string)
	bagSummary, _ := bag["accountSummary"].(string)

	derivedHost := defaultHost
	for _, cand := range []string{bagRemove, bagSummary} {
		if strings.HasPrefix(cand, "https://") {
			if u, err := url.Parse(cand); err == nil {
				h := strings.ToLower(u.Hostname())
				if podBuyHostRe.MatchString(h) {
					derivedHost = h
					break
				}
				if h == DefaultBuyHost && pod == "" {
					derivedHost = h
				}
			}
		}
	}

	if strings.HasPrefix(bagList, "https://") {
		listURL = applyPodToBuyURL(bagList, pod)
	} else {
		listURL = "https://" + derivedHost + ManageDevicesSlotInfoPath
	}

	if strings.HasPrefix(bagRemove, "https://") {
		removeTemplate = applyPodToBuyURL(bagRemove, pod)
	} else {
		removeTemplate = "https://" + derivedHost + RemoveDeviceSlotPath
	}
	return listURL, removeTemplate, nil
}

// formatRemoveSlotURL substitutes guid safely into the removeDeviceSlot URL template.
func formatRemoveSlotURL(template, guid string) (string, error) {
	clean := strings.TrimSpace(guid)
	if clean == "" {
		return "", errors.New("account: device slot guid must not be empty")
	}
	if guidUnsafeRe.MatchString(clean) {
		return "", errors.New("account: device slot guid contains invalid URL characters")
	}
	encoded := url.PathEscape(clean)
	switch {
	case strings.Contains(template, "{guid}"):
		return strings.ReplaceAll(template, "{guid}", encoded), nil
	case strings.Contains(template, "%7Bguid%7D"):
		return strings.ReplaceAll(template, "%7Bguid%7D", encoded), nil
	case strings.Contains(template, "%7bguid%7d"):
		return strings.ReplaceAll(template, "%7bguid%7d", encoded), nil
	}
	return strings.TrimRight(template, "/") + "/" + encoded, nil
}

func isReauthRequired(status int, doc map[string]any) bool {
	if status == http.StatusUnauthorized {
		return true
	}
	if doc == nil {
		return false
	}
	if cleanCode(doc["failureType"]) == "5008" {
		return true
	}
	if strings.TrimSpace(stringField(doc, "errorMessageKey")) == "MZCommerce.NoAuthorization" {
		return true
	}
	if dialog, ok := doc["dialog"].(map[string]any); ok {
		if strings.TrimSpace(stringField(dialog, "explanationKey")) == "AuthDialogAdaptor.AuthRequired_explanation" {
			return true
		}
		if strings.EqualFold(strings.TrimSpace(stringField(dialog, "kind")), "authorization") {
			return true
		}
	}
	if metrics, ok := doc["metrics"].(map[string]any); ok {
		if strings.TrimSpace(stringField(metrics, "dialogId")) == "MZFinance.AccountSummaryLoginRequired" {
			return true
		}
	}
	return false
}

func extractRemoteError(doc map[string]any) string {
	if doc == nil {
		return ""
	}
	var parts []string
	if f := cleanCode(doc["failureType"]); f != "" {
		parts = append(parts, "failureType="+f)
	}
	if ec := cleanCode(doc["errorCode"]); ec != "" && ec != "0" {
		parts = append(parts, "errorCode="+ec)
	}
	if st := cleanCode(doc["status"]); st != "" && st != "0" {
		parts = append(parts, "status="+st)
	}
	if mk := strings.TrimSpace(stringField(doc, "errorMessageKey")); mk != "" {
		parts = append(parts, "key="+mk)
	}
	msg := firstNonEmpty(
		strings.TrimSpace(stringField(doc, "customerMessage")),
		strings.TrimSpace(stringField(doc, "errorMessage")),
		strings.TrimSpace(stringField(doc, "message")),
	)
	if msg != "" {
		parts = append(parts, msg)
	}
	return strings.Join(parts, "; ")
}

// parseDeviceSlotsResponse parses a manageDevicesSlotInfo HTTP response into
// deterministically sorted DeviceSlots (newest registerDate first, GUID tie-breaker).
func parseDeviceSlotsResponse(status int, body []byte, localGUIDs map[string]bool) ([]DeviceSlot, error) {
	doc, decErr := decodeJSONOrPlistDict(body)
	if isReauthRequired(status, doc) {
		return nil, fmt.Errorf("%w: device slot query requires fresh authentication", ErrReauthRequired)
	}
	if status != http.StatusOK {
		detail := extractRemoteError(doc)
		if detail != "" {
			return nil, fmt.Errorf("account: list device slots HTTP %d: %s", status, detail)
		}
		return nil, fmt.Errorf("account: list device slots HTTP %d", status)
	}
	if decErr != nil || doc == nil {
		return nil, fmt.Errorf("account: decode device slots response: %w", decErr)
	}
	rawSlots, hasSlots := doc["devicesSlotInfo"].([]any)
	if !hasSlots {
		if detail := extractRemoteError(doc); detail != "" {
			return nil, fmt.Errorf("account: list device slots rejected: %s", detail)
		}
		return nil, errors.New("account: response missing devicesSlotInfo list")
	}

	slots := make([]DeviceSlot, 0, len(rawSlots))
	for _, item := range rawSlots {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		guid := strings.TrimSpace(stringField(entry, "guid"))
		if guid == "" {
			continue
		}
		unlinkDisabled, _ := entry["isUnlinkDisabled"].(bool)
		days := cleanCode(entry["daysRemaining"])
		slots = append(slots, DeviceSlot{
			GUID:            guid,
			DeviceName:      strings.TrimSpace(stringField(entry, "deviceName")),
			ProductName:     strings.TrimSpace(stringField(entry, "productName")),
			RegisterDate:    strings.TrimSpace(stringField(entry, "registerDate")),
			UnlinkDisabled:  unlinkDisabled,
			Removable:       !unlinkDisabled,
			DaysRemaining:   days,
			IsCurrentDevice: localGUIDs[strings.ToLower(guid)],
		})
	}
	sort.SliceStable(slots, func(i, j int) bool {
		if slots[i].RegisterDate != slots[j].RegisterDate {
			return slots[i].RegisterDate > slots[j].RegisterDate
		}
		return strings.ToLower(slots[i].GUID) < strings.ToLower(slots[j].GUID)
	})
	return slots, nil
}

func (c *StoreClient) requestAppleRedirects(ctx context.Context, session *StoreSession, method, rawURL string, headers map[string]string, body []byte) (int, []byte, string, error) {
	cur := rawURL
	for range 3 {
		status, hdr, respBody, err := c.Request(ctx, session, method, cur, headers, body)
		if err != nil {
			return status, respBody, cur, err
		}
		if status != http.StatusMovedPermanently && status != http.StatusFound &&
			status != http.StatusSeeOther && status != http.StatusTemporaryRedirect &&
			status != http.StatusPermanentRedirect {
			return status, respBody, cur, nil
		}
		loc := strings.TrimSpace(hdr.Get("Location"))
		if loc == "" {
			return status, respBody, cur, nil
		}
		if strings.HasPrefix(loc, "/") {
			if u, err := url.Parse(cur); err == nil {
				loc = u.Scheme + "://" + u.Host + loc
			}
		}
		u, err := url.Parse(loc)
		if err != nil || u.Scheme != "https" || !strings.HasSuffix(strings.ToLower(u.Hostname()), ".apple.com") {
			return status, respBody, cur, nil
		}
		cur = loc
	}
	return 0, nil, cur, errors.New("account: too many redirects")
}

// Slot requests can fall back to the built-in buy endpoints and an existing
// signature session. Opening a new SAP session needs the same bag, so do not
// repeat a failed fetch as part of this operation.
func (c *StoreClient) slotBag(ctx context.Context) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stage := "bag"
	bag, err := c.LoadBag(ctx)
	if err == nil && ctx.Err() == nil {
		stage = "SAP"
		_, err = c.EnsureSAP(ctx)
	}
	if err != nil && ctx.Err() == nil {
		// A failed optional setup must not hide a valid fallback response
		// or expose signed URLs and response bodies in diagnostics.
		for errors.Unwrap(err) != nil {
			err = errors.Unwrap(err)
		}
		slog.Debug("account: using device slot fallback", "stage", stage, "cause", fmt.Sprintf("%T", err))
	}
	return bag, ctx.Err()
}

// ListDeviceSlots queries all remote device slots bound to session's Apple ID.
func (c *StoreClient) ListDeviceSlots(ctx context.Context, session *StoreSession) (*DeviceSlotList, error) {
	bag, err := c.slotBag(ctx)
	if err != nil {
		return nil, err
	}
	pod := ResolveStorePod(session)
	listURL, _, err := resolveDeviceSlotURLs(pod, bag)
	if err != nil {
		return nil, err
	}
	status, body, finalURL, err := c.requestAppleRedirects(ctx, session, http.MethodGet, listURL, map[string]string{
		"Accept": "application/json",
	}, nil)
	if err != nil {
		return nil, err
	}

	localGUIDs := map[string]bool{}
	if p := c.Profile(); p != nil {
		if p.GUID != "" {
			localGUIDs[strings.ToLower(p.GUID)] = true
		}
		if p.StoreGUID != "" {
			localGUIDs[strings.ToLower(p.StoreGUID)] = true
		}
	}
	slots, err := parseDeviceSlotsResponse(status, body, localGUIDs)
	if err != nil {
		return nil, err
	}
	removable := 0
	for _, s := range slots {
		if s.Removable {
			removable++
		}
	}
	return &DeviceSlotList{
		Endpoint:       finalURL,
		Pod:            pod,
		Total:          len(slots),
		Limit:          MaxDeviceSlots,
		RemovableCount: removable,
		LockedCount:    len(slots) - removable,
		AtLimit:        len(slots) >= MaxDeviceSlots,
		Slots:          slots,
	}, nil
}

// RemoveDeviceSlot unbinds a single remote device slot by GUID from session's Apple ID.
func (c *StoreClient) RemoveDeviceSlot(ctx context.Context, session *StoreSession, guid string) error {
	bag, err := c.slotBag(ctx)
	if err != nil {
		return err
	}
	pod := ResolveStorePod(session)
	_, removeTpl, err := resolveDeviceSlotURLs(pod, bag)
	if err != nil {
		return err
	}
	targetURL, err := formatRemoveSlotURL(removeTpl, guid)
	if err != nil {
		return err
	}
	status, body, _, err := c.requestAppleRedirects(ctx, session, http.MethodPost, targetURL, map[string]string{
		"Accept": "application/json",
	}, nil)
	if err != nil {
		return err
	}
	doc, _ := decodeJSONOrPlistDict(body)
	if isReauthRequired(status, doc) {
		return fmt.Errorf("%w: device slot unbind requires fresh authentication", ErrReauthRequired)
	}
	if status != http.StatusOK && status != http.StatusNoContent {
		if detail := extractRemoteError(doc); detail != "" {
			return fmt.Errorf("account: remove device slot HTTP %d: %s", status, detail)
		}
		return fmt.Errorf("account: remove device slot HTTP %d", status)
	}
	if doc != nil {
		if detail := extractRemoteError(doc); detail != "" {
			return fmt.Errorf("account: remove device slot rejected: %s", detail)
		}
		if v, ok := doc["success"].(bool); ok && !v {
			return errors.New("account: remove device slot returned success=false")
		}
		if v, ok := doc["removed"].(bool); ok && !v {
			return errors.New("account: remove device slot returned removed=false")
		}
	}
	return nil
}
