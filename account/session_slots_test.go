package account

import (
	"errors"
	"testing"
	"time"
)

func TestClassifySessionFailure(t *testing.T) {
	if sf := ClassifySessionFailure(401, nil); sf == nil || !sf.Expired {
		t.Fatalf("HTTP 401 should classify as expired: %+v", sf)
	}
	if sf := ClassifySessionFailure(200, map[string]any{"failureType": "2042"}); sf == nil || !sf.Expired {
		t.Fatalf("failureType 2042 should classify as expired: %+v", sf)
	}
	// Non-expired service codes (3058 device limit, -22947 2FA) must NOT classify as session expired.
	for _, code := range []string{"3058", "-29004", "-22947"} {
		if sf := ClassifySessionFailure(200, map[string]any{"failureType": code}); sf != nil {
			t.Fatalf("code %s should not classify as expired: %+v", code, sf)
		}
	}
	if !IsDeviceLimitDoc(map[string]any{"errorCode": 3058}) {
		t.Fatal("expected IsDeviceLimitDoc=true for 3058")
	}
	// Normal dispatch response with songList must not classify as expired.
	if sf := ClassifySessionFailure(200, map[string]any{"songList": []any{map[string]any{}}}); sf != nil {
		t.Fatalf("valid songList doc classified as expired: %+v", sf)
	}
}

func TestEvaluateSubscriptionStatus(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	futureMS := float64(now.Add(24 * time.Hour).UnixMilli())
	pastMS := float64(now.Add(-24 * time.Hour).UnixMilli())

	active := EvaluateSubscriptionStatus(map[string]any{
		"music": map[string]any{"status": "Enabled", "expirationDate": futureMS},
	}, now, "test")
	if active.Active == nil || !*active.Active || active.State != "active" {
		t.Fatalf("expected active subscription, got %+v", active)
	}

	expired := EvaluateSubscriptionStatus(map[string]any{
		"music": map[string]any{"status": "Enabled", "expirationDate": pastMS},
	}, now, "test")
	if expired.Active == nil || *expired.Active || expired.State != "expired" {
		t.Fatalf("expected expired subscription, got %+v", expired)
	}

	restricted := EvaluateSubscriptionStatus(map[string]any{
		"accountFlags": map[string]any{"isDisabledAccount": true},
	}, now, "test")
	if restricted.Active == nil || *restricted.Active || restricted.State != "restricted" {
		t.Fatalf("expected restricted account, got %+v", restricted)
	}
}

func TestResolveDeviceSlotURLsAndParse(t *testing.T) {
	listURL, remTpl, err := resolveDeviceSlotURLs("42", map[string]any{
		"manageDevicesSlotInfo": "https://buy.itunes.apple.com/account/v1/devices/manageDevicesSlotInfo",
		"removeDeviceSlot":      "https://buy.itunes.apple.com/account/v1/devices/removeDeviceSlot/{guid}",
	})
	if err != nil {
		t.Fatal(err)
	}
	if listURL != "https://p42-buy.itunes.apple.com/account/v1/devices/manageDevicesSlotInfo" {
		t.Fatalf("listURL = %s", listURL)
	}
	remURL, err := formatRemoveSlotURL(remTpl, "ABC.123")
	if err != nil || remURL != "https://p42-buy.itunes.apple.com/account/v1/devices/removeDeviceSlot/ABC.123" {
		t.Fatalf("remURL = %s, err = %v", remURL, err)
	}
	if _, err := formatRemoveSlotURL(remTpl, "../bad"); err == nil {
		t.Fatal("expected error for unsafe guid")
	}

	body := []byte(`{"devicesSlotInfo":[
		{"guid":"older-guid","deviceName":"Old","productName":"Pixel","registerDate":"2025-01-01","isUnlinkDisabled":true,"daysRemaining":30},
		{"guid":"newer-guid","deviceName":"New","productName":"Pixel 8","registerDate":"2026-06-01","isUnlinkDisabled":false}
	]}`)
	slots, err := parseDeviceSlotsResponse(200, body, map[string]bool{"newer-guid": true})
	if err != nil {
		t.Fatal(err)
	}
	if len(slots) != 2 || slots[0].GUID != "newer-guid" || !slots[0].IsCurrentDevice || !slots[0].Removable || slots[1].Removable {
		t.Fatalf("unexpected parsed slots: %+v", slots)
	}

	if _, err := parseDeviceSlotsResponse(200, []byte(`{"failureType":"5008"}`), nil); !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("expected ErrReauthRequired for 5008, got %v", err)
	}
}
