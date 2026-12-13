package account

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestClassifySessionFailure(t *testing.T) {
	if sf := ClassifySessionFailure(401, nil); sf == nil || !sf.Expired {
		t.Fatalf("HTTP 401 should classify as expired: %+v", sf)
	}
	if sf := ClassifySessionFailure(200, map[string]any{"failureType": "2042"}); sf == nil || !sf.Expired {
		t.Fatalf("failureType 2042 should classify as expired: %+v", sf)
	}
	// Non-expired service codes (3058, 5113, 3077, 3046, 3006, unknown 9999) must NOT classify as session expired.
	for _, code := range []string{"3058", "-29004", "-22947", "5113", "3077", "3046", "3006", "9999"} {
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
	}, now, "session")
	if expired.Active == nil || *expired.Active || expired.State != "expired" {
		t.Fatalf("expected expired cached session subscription, got %+v", expired)
	}

	// Family Sharing members frequently have status="Enabled" alongside a past
	// historical expirationDate; this must stay active and drop the stale expiry.
	family := EvaluateSubscriptionStatus(map[string]any{
		"music": map[string]any{
			"status":               "Enabled",
			"reason":               "Member",
			"isFamilySubscription": true,
			"isPurchaser":          false,
			"expirationDate":       pastMS,
		},
	}, now, "session")
	if family.Active == nil || !*family.Active || family.State != "active" || !family.IsFamily || family.ExpiresAt != nil {
		t.Fatalf("expected active family subscription without past expiry, got %+v", family)
	}

	// Live getSubscriptionStatusSrv "Enabled" is authoritative even if expirationDate is in the past.
	live := EvaluateSubscriptionStatus(map[string]any{
		"music": map[string]any{
			"status":         "Enabled",
			"expirationDate": pastMS,
		},
	}, now, subscriptionStatusEndpoint)
	if live.Active == nil || !*live.Active || live.State != "active" || live.ExpiresAt != nil {
		t.Fatalf("expected live Enabled status to stay active, got %+v", live)
	}

	// Explicit live "Expired" status still reports expired.
	liveExpired := EvaluateSubscriptionStatus(map[string]any{
		"music": map[string]any{
			"status":               "Expired",
			"isFamilySubscription": true,
		},
	}, now, subscriptionStatusEndpoint)
	if liveExpired.Active == nil || *liveExpired.Active || liveExpired.State != "expired" {
		t.Fatalf("expected live Expired status to report expired, got %+v", liveExpired)
	}

	restricted := EvaluateSubscriptionStatus(map[string]any{
		"accountFlags": map[string]any{"isDisabledAccount": true},
	}, now, "test")
	if restricted.Active == nil || *restricted.Active || restricted.State != "restricted" || restricted.RawStatus != "restricted" {
		t.Fatalf("expected restricted account with raw_status=restricted, got %+v", restricted)
	}

	sanitized := sanitizeSubscriptionStatus(map[string]any{
		"status":               "Enabled",
		"isFamilySubscription": true,
		"isPurchaser":          false,
		"secretToken":          "drop-me",
	})
	if sanitized["isFamilySubscription"] != true || sanitized["isPurchaser"] != false {
		t.Fatalf("expected top-level family flags retained, got %+v", sanitized)
	}
	if _, exists := sanitized["secretToken"]; exists {
		t.Fatalf("expected secretToken stripped, got %+v", sanitized)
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

func TestSlotListingDoesNotRetryFailedBag(t *testing.T) {
	t.Parallel()
	var bags, lists atomic.Int32
	c, done := newMockStoreClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(strings.ToLower(r.URL.Path), "bag") {
			bags.Add(1)
			w.WriteHeader(503)
			return
		}
		lists.Add(1)
		io.WriteString(w, `{"devicesSlotInfo":[]}`)
	})
	defer done()
	c.SetSAP(nil)
	_, err := c.ListDeviceSlots(t.Context(), &StoreSession{Storefront: "143441-1,29"})
	if err != nil || bags.Load() != 1 || lists.Load() != 1 {
		t.Fatalf("bag %d, list %d, err %v", bags.Load(), lists.Load(), err)
	}
}

func TestBagIsSharedUntilLastWaiterLeaves(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var calls, active atomic.Int32
		c := &StoreClient{http: &http.Client{Transport: bagTestTransport(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			active.Add(1)
			defer active.Add(-1)
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}, bagURL: "https://example.invalid/bag"}
		first, cancel := context.WithCancel(t.Context())
		second, stop := context.WithCancel(t.Context())
		errs := make(chan error, 2)
		for _, ctx := range []context.Context{first, second} {
			go func() { _, err := c.LoadBag(ctx); errs <- err }()
		}
		synctest.Wait()
		cancel()
		synctest.Wait()
		if !errors.Is(<-errs, context.Canceled) || active.Load() != 1 || calls.Load() != 1 {
			t.Fatal("first waiter disrupted shared bag lookup")
		}
		stop()
		synctest.Wait()
		if !errors.Is(<-errs, context.Canceled) || active.Load() != 0 {
			t.Fatal("orphaned bag request")
		}
	})
}

type bagTestTransport func(*http.Request) (*http.Response, error)

func (f bagTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
