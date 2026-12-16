package amcore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

func testLeaseClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	id, err := fairplay.IdentityFromUsername("lease-test@example.com")
	if err != nil {
		t.Fatalf("IdentityFromUsername: %v", err)
	}
	prof := &account.DeviceProfile{
		AndroidID: id.AndroidID,
		GUID:      id.GUID,
		State: account.StateBody{
			Profile:       account.ProfileStore,
			ProfileData:   make([]byte, 60),
			Secondary:     make([]byte, 272),
			EncryptedSeed: make([]byte, 32),
			ExtraData:     make([]byte, 8),
		},
		Storefront: "143441-1,29",
	}
	sess := &account.StoreSession{
		GUID:          id.GUID,
		Storefront:    "143441-1,29",
		DSID:          "10002000300",
		PasswordToken: "PT_SECRET",
	}
	hc := srv.Client()
	orig := hc.Transport
	hc.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		clone := req.Clone(req.Context())
		clone.URL.Scheme = "http"
		clone.URL.Host = srv.Listener.Addr().String()
		resp, err := orig.RoundTrip(clone)
		if resp != nil {
			resp.Request = req
		}
		return resp, err
	})
	cl, err := NewClient(prof, sess, ClientOptions{HTTPClient: hc})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return cl
}

func TestLeaseLifecycleStartRenewStopAndErrors(t *testing.T) {
	var actions []string
	var lastBody map[string]any
	keyBagBytes := []byte("fake-subscription-keybag")

	cl := testLeaseClient(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		lastBody = body
		act, _ := body["action"].(string)
		actions = append(actions, act)

		w.Header().Set("Content-Type", "application/json")
		switch act {
		case LeaseActionStart:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"leaseDurationInSeconds": 300,
				"offlineSlotAvailable":   true,
				"subKeyBag":              base64.StdEncoding.EncodeToString(keyBagBytes),
			})
		case LeaseActionRenew:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"leaseDurationInSeconds": 600,
				"offlineSlotAvailable":   false,
			})
		case LeaseActionDownload:
			if body["salableAdamId"] == float64(999) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"failureType":     "3058",
					"customerMessage": "Device limit reached",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"leaseDurationInSeconds": 180,
			})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})

	lease, err := cl.StartLease(context.Background())
	if err != nil {
		t.Fatalf("StartLease: %v", err)
	}
	if !lease.Active || lease.Duration != 300*time.Second || lease.OfflineSlotAvailable == nil || !*lease.OfflineSlotAvailable {
		t.Fatalf("unexpected start lease: %+v", lease)
	}
	if string(lease.SubKeyBag) != string(keyBagBytes) {
		t.Fatalf("subKeyBag = %q, want %q", lease.SubKeyBag, keyBagBytes)
	}
	if lease.IsExpired(lease.StartedAt.Add(10 * time.Second)) {
		t.Fatal("fresh lease reported expired")
	}
	if !lease.NeedsRenew(lease.ExpiresAt.Add(-30*time.Second), DefaultLeaseRenewBuffer) {
		t.Fatal("lease within renew buffer should report NeedsRenew=true")
	}

	// Renew in place with numeric adamId.
	renewed, err := cl.RenewLease(context.Background(), lease, "1440857786")
	if err != nil {
		t.Fatalf("RenewLease: %v", err)
	}
	if renewed != lease || lease.RenewCount != 1 || lease.Duration != 600*time.Second {
		t.Fatalf("unexpected renewed lease: %+v", lease)
	}
	if lastBody["salableAdamId"] != float64(1440857786) {
		t.Fatalf("salableAdamId = %#v, want 1440857786", lastBody["salableAdamId"])
	}
	if lease.OfflineSlotAvailable == nil || *lease.OfflineSlotAvailable {
		t.Fatalf("expected updated offlineSlotAvailable=false")
	}

	// Stop is strictly local with zero network requests.
	callsBeforeStop := len(actions)
	lease.Stop(time.Now())
	if len(actions) != callsBeforeStop || lease.Active || lease.StopMode != "local" || lease.SubKeyBag != nil {
		t.Fatalf("Stop did not clear local lease cleanly: %+v", lease)
	}

	// DownloadLease classifies 3058 as ErrDeviceLimitReached.
	if _, err := cl.DownloadLease(context.Background(), "999"); !errors.Is(err, ErrDeviceLimitReached) {
		t.Fatalf("DownloadLease 3058 err = %v, want ErrDeviceLimitReached", err)
	}
	dl, err := cl.DownloadLease(context.Background(), "1440857786")
	if err != nil || dl.Duration != 180*time.Second {
		t.Fatalf("DownloadLease = (%+v, %v)", dl, err)
	}
}

func TestManagerEnsurePlaybackLeaseAndStop(t *testing.T) {
	var hits int
	cl := testLeaseClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":0,"leaseDurationInSeconds":600,"offlineSlotAvailable":true}`)
	})
	m := &Manager{
		accounts: []*managedAccount{{
			id:     "acct-1",
			name:   "lease-test@example.com",
			region: "us",
			client: cl,
		}},
		defaultAccount: "acct-1",
		leases:         map[string]*LeaseState{},
		leaseFlights:   map[string]*leaseFlight{},
	}

	l1, err := m.EnsurePlaybackLease(context.Background(), "acct-1", "1440857786")
	if err != nil || !l1.Active || l1.Duration != 600*time.Second || hits != 1 {
		t.Fatalf("first EnsurePlaybackLease = (%+v, %v) hits=%d", l1, err, hits)
	}
	l2, err := m.EnsurePlaybackLease(context.Background(), "acct-1", "1440857786")
	if err != nil || !l2.Active || hits != 1 {
		t.Fatalf("cached EnsurePlaybackLease = (%+v, %v) hits=%d, want 1", l2, err, hits)
	}
	m.StopLease("acct-1")
	l3, err := m.EnsurePlaybackLease(context.Background(), "acct-1", "1440857786")
	if err != nil || !l3.Active || hits != 2 {
		t.Fatalf("post-stop EnsurePlaybackLease = (%+v, %v) hits=%d, want 2", l3, err, hits)
	}
}

func TestManagerStopLeasePreventsInFlightZombieWritebackAndClonesSnapshot(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var hits int
	cl := testLeaseClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits == 1 {
			started <- struct{}{}
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":0,"leaseDurationInSeconds":600,"offlineSlotAvailable":true,"subKeyBag":"YWJjZA=="}`)
	})
	m := &Manager{
		accounts: []*managedAccount{{
			id:     "acct-1",
			name:   "lease-test@example.com",
			region: "us",
			client: cl,
		}},
		defaultAccount: "acct-1",
		leases:         map[string]*LeaseState{},
		leaseFlights:   map[string]*leaseFlight{},
	}

	done := make(chan *LeaseState, 1)
	go func() {
		l, err := m.EnsurePlaybackLease(context.Background(), "acct-1", "1440857786")
		if err != nil {
			t.Errorf("EnsurePlaybackLease: %v", err)
		}
		done <- l
	}()

	<-started
	// StopLease while the initial StartLease request is still in flight.
	m.StopLease("acct-1")
	close(release)

	stale := <-done
	if stale == nil || stale.Active || stale.StopMode != "local" {
		t.Fatalf("expected stopped snapshot after concurrent StopLease, got %+v", stale)
	}
	m.leaseMu.Lock()
	cached := m.leases["acct-1"]
	m.leaseMu.Unlock()
	if cached != nil {
		t.Fatalf("in-flight lease resurrected cache after StopLease: %+v", cached)
	}

	// Next call starts a fresh lease and returns isolated clones.
	fresh, err := m.EnsurePlaybackLease(context.Background(), "acct-1", "1440857786")
	if err != nil || !fresh.Active || hits != 2 {
		t.Fatalf("fresh EnsurePlaybackLease = (%+v, %v) hits=%d, want active hits=2", fresh, err, hits)
	}
	fresh.SubKeyBag[0] = 'X'
	*fresh.OfflineSlotAvailable = false

	second, err := m.EnsurePlaybackLease(context.Background(), "acct-1", "1440857786")
	if err != nil || string(second.SubKeyBag) != "abcd" || second.OfflineSlotAvailable == nil || !*second.OfflineSlotAvailable {
		t.Fatalf("cached lease mutated through caller snapshot: %+v", second)
	}
}
