package amcore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

func TestKeyStoreMemoryAndDiskRoundTrip(t *testing.T) {
	dir := t.TempDir()
	ks := NewKeyStore(dir, 4)

	keyBytes := bytes.Repeat([]byte{0x42}, 16)
	ivBytes := bytes.Repeat([]byte{0x24}, 16)
	k, err := fairplay.NewKey(keyBytes, ivBytes)
	if err != nil {
		t.Fatal(err)
	}
	uri := "skd://itunes.apple.com/P000000000/s1/e1"
	ks.Put(uri, k)

	got, ok := ks.Get(uri)
	if !ok || !bytes.Equal(got.KeyBytes(), keyBytes) || !bytes.Equal(got.IVBytes(), ivBytes) {
		t.Fatal("memory hit mismatch")
	}

	// Reload fresh store from disk only.
	ks2 := NewKeyStore(dir, 4)
	got2, ok := ks2.Get(uri)
	if !ok || !bytes.Equal(got2.KeyBytes(), keyBytes) || !bytes.Equal(got2.IVBytes(), ivBytes) {
		t.Fatal("disk reload mismatch")
	}

	ks2.Delete(uri)
	if _, ok := ks2.Get(uri); ok {
		t.Fatal("expected deleted key to be gone")
	}
}

func TestManagerMultiAccountLifecycle(t *testing.T) {
	dir := t.TempDir()
	mgr, err := Open(dir, ManagerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if mgr.Ready() {
		t.Fatal("empty manager should not be ready")
	}
	if _, _, err := mgr.Account(""); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("expected ErrNoAccount, got %v", err)
	}

	// Seed two synthetic accounts on disk and reopen.
	for _, acct := range []struct {
		user       string
		storefront string
		dsid       string
	}{
		{"alice@example.com", "143441-1,29", "10001"},
		{"bob@example.com", "143462-9,29", "10002"},
	} {
		id := AccountID(acct.user)
		ad := filepath.Join(dir, "accounts", id)
		devID, err := fairplay.IdentityFromUsername(acct.user)
		if err != nil {
			t.Fatal(err)
		}
		prof := &account.DeviceProfile{
			AndroidID:  devID.AndroidID,
			GUID:       devID.GUID,
			DeviceID:   devID.DeviceID,
			Storefront: acct.storefront,
			State: account.StateBody{
				Profile:       account.ProfileStore,
				ProfileData:   make([]byte, 60),
				Secondary:     make([]byte, 272),
				EncryptedSeed: make([]byte, 32),
				ExtraData:     make([]byte, 8),
			},
		}
		sess := &account.StoreSession{
			DSID:          acct.dsid,
			PasswordToken: "test-password-token",
			Storefront:    acct.storefront,
			GUID:          devID.GUID,
		}
		if err := account.SaveProfile(filepath.Join(ad, "device.json"), prof); err != nil {
			t.Fatal(err)
		}
		if err := account.SaveRunSession(filepath.Join(ad, "session.json"), sess); err != nil {
			t.Fatal(err)
		}
		rawID, _ := json.Marshal(map[string]string{"username": acct.user})
		if err := writeAtomic(filepath.Join(ad, "identity.json"), rawID, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	mgr2, err := Open(dir, ManagerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !mgr2.Ready() {
		t.Fatal("expected ready manager after loading seeded accounts")
	}
	accts := mgr2.Accounts()
	if len(accts) != 2 {
		t.Fatalf("got %d accounts, want 2", len(accts))
	}

	// Switch default by Apple ID and verify persistence.
	if err := mgr2.SetDefault("bob@example.com"); err != nil {
		t.Fatalf("SetDefault: %v", err)
	}
	_, info, err := mgr2.Account("")
	if err != nil || info.Name != "bob@example.com" || info.Region != "jp" {
		t.Fatalf("default account = %+v, err=%v", info, err)
	}

	// Context selector routes by region.
	ctx := WithAccount(context.Background(), "us")
	a, err := mgr2.pick(accountFromContext(ctx))
	if err != nil || a.name != "alice@example.com" {
		t.Fatalf("WithAccount(us) picked %+v, err=%v", a, err)
	}

	// Remove default account promotes remaining account.
	if err := mgr2.RemoveAccount("bob@example.com"); err != nil {
		t.Fatalf("RemoveAccount: %v", err)
	}
	if len(mgr2.Accounts()) != 1 {
		t.Fatalf("expected 1 remaining account")
	}
	_, info, err = mgr2.Account("")
	if err != nil || info.Name != "alice@example.com" {
		t.Fatalf("after removal default = %+v, err=%v", info, err)
	}
}

func TestManagerPickPrefersDefaultForRegion(t *testing.T) {
	mgr := &Manager{
		accounts: []*managedAccount{
			{id: "acct-cn-1", name: "first@example.com", dsid: "1001", region: "cn"},
			{id: "acct-jp-1", name: "jp@example.com", dsid: "1002", region: "jp"},
			{id: "acct-cn-2", name: "second@example.com", dsid: "1003", region: "cn"},
		},
		defaultAccount: "acct-cn-2",
	}

	// Region selector should prefer the default account when it matches the region.
	got, err := mgr.pick("cn")
	if err != nil || got.id != "acct-cn-2" {
		t.Fatalf("pick(cn) with default acct-cn-2 = (%+v, %v), want acct-cn-2", got, err)
	}
	got, err = mgr.pick("CN")
	if err != nil || got.id != "acct-cn-2" {
		t.Fatalf("pick(CN) with default acct-cn-2 = (%+v, %v), want acct-cn-2", got, err)
	}

	// Explicit account selector still overrides defaultAccount.
	got, err = mgr.pick("first@example.com")
	if err != nil || got.id != "acct-cn-1" {
		t.Fatalf("pick(first@example.com) = (%+v, %v), want acct-cn-1", got, err)
	}

	// When default account belongs to another region, pick(cn) falls back to the first cn account.
	mgr.defaultAccount = "acct-jp-1"
	got, err = mgr.pick("cn")
	if err != nil || got.id != "acct-cn-1" {
		t.Fatalf("pick(cn) with default acct-jp-1 = (%+v, %v), want acct-cn-1", got, err)
	}
	got, err = mgr.pick("jp")
	if err != nil || got.id != "acct-jp-1" {
		t.Fatalf("pick(jp) = (%+v, %v), want acct-jp-1", got, err)
	}
	got, err = mgr.pick("")
	if err != nil || got.id != "acct-jp-1" {
		t.Fatalf("pick('') = (%+v, %v), want acct-jp-1", got, err)
	}
}

func TestKeyStoreDiskEviction(t *testing.T) {
	dir := t.TempDir()
	ks := NewKeyStore(dir, 16)
	ks.SetMaxDisk(2)

	base := time.Now().Add(-10 * time.Minute)
	uris := []string{
		"skd://itunes.apple.com/k1",
		"skd://itunes.apple.com/k2",
		"skd://itunes.apple.com/k3",
	}
	for i, uri := range uris {
		k, err := fairplay.NewKey(bytes.Repeat([]byte{byte(i + 1)}, 16), bytes.Repeat([]byte{byte(i + 10)}, 16))
		if err != nil {
			t.Fatal(err)
		}
		ks.Put(uri, k)
		ts := base.Add(time.Duration(i) * time.Minute)
		_ = os.Chtimes(filepath.Join(dir, keyFilename(uri)), ts, ts)
	}
	// Trigger eviction with a 4th key; k1 and k2 (oldest) should be pruned, leaving k3 and k4.
	k4, err := fairplay.NewKey(bytes.Repeat([]byte{4}, 16), bytes.Repeat([]byte{14}, 16))
	if err != nil {
		t.Fatal(err)
	}
	ks.Put("skd://itunes.apple.com/k4", k4)

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 .key files after disk eviction, got %d", len(entries))
	}
	ks.Clear()
	if _, ok := ks.Get(uris[0]); ok {
		t.Fatal("expected oldest key k1 to be evicted from disk")
	}
	if _, ok := ks.Get("skd://itunes.apple.com/k4"); !ok {
		t.Fatal("expected newest key k4 to remain on disk")
	}
}

func TestClientMediaUserTokenCacheAndSingleflight(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(40 * time.Millisecond)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	// Route all outbound requests from this test HTTP client to our local mock server.
	hc := srv.Client()
	origTransport := hc.Transport
	hc.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		clone := req.Clone(req.Context())
		clone.URL.Scheme = "http"
		clone.URL.Host = srv.Listener.Addr().String()
		return origTransport.RoundTrip(clone)
	})

	prof := &account.DeviceProfile{
		GUID: "GUID-SINGLEFLIGHT",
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
		GUID:           "GUID-SINGLEFLIGHT",
		Storefront:     "143441-1,29",
		DSID:           "10002000300",
		PasswordToken:  "PT_SECRET",
		MediaUserToken: "CACHED_MUT_123",
	}
	cl, err := NewClient(prof, sess, ClientOptions{HTTPClient: hc})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// 1. Cached token returns without network hit.
	tok, _, _, err := cl.MediaUserToken(context.Background(), false)
	if err != nil || tok != "CACHED_MUT_123" || hits.Load() != 0 {
		t.Fatalf("cached MediaUserToken = (%q, %v), hits=%d", tok, err, hits.Load())
	}

	// 2. Concurrent forceRefresh calls coalesce into a single flight.
	var wg sync.WaitGroup
	const workers = 12
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _, _ = cl.MediaUserToken(context.Background(), true)
		}()
	}
	wg.Wait()
	if got := hits.Load(); got != 1 {
		t.Fatalf("concurrent forceRefresh made %d upstream requests, want 1", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDefaultStoreHTTPClientUsesSystemRootsOnly(t *testing.T) {
	t.Parallel()

	cl := defaultStoreHTTPClient()
	cloner, ok := cl.Transport.(interface{ CloneTransport() *http.Transport })
	if !ok {
		t.Fatalf("expected EdgeTransport with CloneTransport, got %T", cl.Transport)
	}
	tr := cloner.CloneTransport()
	if tr == nil || tr.TLSClientConfig == nil {
		t.Fatalf("expected cloned *http.Transport with TLSClientConfig")
	}
	if tr.TLSClientConfig.RootCAs != nil {
		t.Fatalf("defaultStoreHTTPClient should use system roots only, got non-nil RootCAs")
	}
}

type testDeadlineNetErr struct{}

func (testDeadlineNetErr) Error() string   { return "net/http: timeout awaiting response headers" }
func (testDeadlineNetErr) Timeout() bool   { return true }
func (testDeadlineNetErr) Temporary() bool { return true }
func (testDeadlineNetErr) Unwrap() error   { return context.DeadlineExceeded }

func TestIsRetryableStoreErrorDistinguishesTransportAndCallerDeadlines(t *testing.T) {
	t.Parallel()

	// Transport timeout (e.g. ResponseHeaderTimeout) wraps context.DeadlineExceeded
	// as a net.Error while the caller context is still active: must retry.
	if !isRetryableStoreError(context.Background(), testDeadlineNetErr{}) {
		t.Fatal("expected transport net.Error deadline timeout to be retryable when caller ctx is active")
	}
	// Without a caller context to prove the deadline was internal, do not retry.
	if isRetryableStoreError(nil, context.DeadlineExceeded) {
		t.Fatal("expected context.DeadlineExceeded with nil caller ctx not to retry")
	}
	// Expired caller context must never retry even on net.Error.
	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if isRetryableStoreError(expiredCtx, testDeadlineNetErr{}) || isRetryableStoreError(expiredCtx, context.DeadlineExceeded) {
		t.Fatal("expected expired caller context not to retry")
	}
}

func assertBytesZeroed(t *testing.T, buf []byte) {
	t.Helper()
	for i, b := range buf {
		if b != 0 {
			t.Fatalf("password buffer byte %d was not zeroed (got 0x%02x)", i, b)
		}
	}
}

func TestManagerPendingLoginHardening(t *testing.T) {
	t.Run("TTL expiry prunes and wipes password", func(t *testing.T) {
		mgr, err := Open(t.TempDir(), ManagerOptions{})
		if err != nil {
			t.Fatal(err)
		}
		now := time.Unix(1700000000, 0)
		mgr.nowFn = func() time.Time { return now }
		mgr.pendingLoginTTL = 2 * time.Minute

		pw := []byte("super-secret-password")
		id := AccountID("alice@example.com")
		mgr.logins[id] = &pendingLogin{
			id:       id,
			username: "alice@example.com",
			password: pw,
			created:  now,
		}

		// Advance past TTL -> SubmitTwoFactor must fail with ErrLoginSessionNotFound and wipe pw.
		now = now.Add(2*time.Minute + time.Second)
		if _, err := mgr.SubmitTwoFactor(context.Background(), id, "123456"); !errors.Is(err, ErrLoginSessionNotFound) {
			t.Fatalf("expected ErrLoginSessionNotFound after TTL, got %v", err)
		}
		assertBytesZeroed(t, pw)
		if len(mgr.logins) != 0 {
			t.Fatalf("expected pending logins map to be empty, got %d", len(mgr.logins))
		}
	})

	t.Run("max 2FA failures revokes and wipes pending login", func(t *testing.T) {
		mgr, err := Open(t.TempDir(), ManagerOptions{})
		if err != nil {
			t.Fatal(err)
		}
		mgr.pendingMaxFails = 3

		pw := []byte("another-secret-pw")
		id := AccountID("bob@example.com")
		mgr.logins[id] = &pendingLogin{
			id:       id,
			username: "bob@example.com",
			password: pw,
			created:  time.Now(),
			loginFn: func(context.Context, string, string, string) (*account.StoreSession, error) {
				return nil, account.ErrTwoFactorCodeRejected
			},
		}

		for i := 1; i <= 3; i++ {
			if _, err := mgr.SubmitTwoFactor(context.Background(), id, "000000"); !errors.Is(err, ErrInvalidTwoStepCode) {
				t.Fatalf("attempt %d: expected ErrInvalidTwoStepCode, got %v", i, err)
			}
		}
		assertBytesZeroed(t, pw)
		if _, err := mgr.SubmitTwoFactor(context.Background(), id, "123456"); !errors.Is(err, ErrLoginSessionNotFound) {
			t.Fatalf("expected ErrLoginSessionNotFound after max failures, got %v", err)
		}
	})

	t.Run("fatal auth failure wipes pending login immediately", func(t *testing.T) {
		mgr, err := Open(t.TempDir(), ManagerOptions{})
		if err != nil {
			t.Fatal(err)
		}

		pw := []byte("fatal-secret-pw")
		id := AccountID("carol@example.com")
		mgr.logins[id] = &pendingLogin{
			id:       id,
			username: "carol@example.com",
			password: pw,
			created:  time.Now(),
			loginFn: func(context.Context, string, string, string) (*account.StoreSession, error) {
				return nil, errors.New("account locked")
			},
		}

		if _, err := mgr.SubmitTwoFactor(context.Background(), id, "123456"); !errors.Is(err, ErrAuthenticationFailed) {
			t.Fatalf("expected ErrAuthenticationFailed, got %v", err)
		}
		assertBytesZeroed(t, pw)
		if len(mgr.logins) != 0 {
			t.Fatalf("expected pending login removed on fatal error")
		}
	})

	t.Run("CancelLogin wipes idle and in-flight pending login", func(t *testing.T) {
		mgr, err := Open(t.TempDir(), ManagerOptions{})
		if err != nil {
			t.Fatal(err)
		}

		// Idle cancel
		pwIdle := []byte("idle-secret-pw")
		idIdle := AccountID("dave@example.com")
		mgr.logins[idIdle] = &pendingLogin{
			id:       idIdle,
			username: "dave@example.com",
			password: pwIdle,
			created:  time.Now(),
		}
		if !mgr.CancelLogin(idIdle) {
			t.Fatal("CancelLogin returned false for existing pending login")
		}
		assertBytesZeroed(t, pwIdle)
		if mgr.CancelLogin(idIdle) {
			t.Fatal("CancelLogin should return false on second call")
		}

		// In-flight cancel prevents finalization and wipes password on return
		pwBusy := []byte("busy-secret-pw")
		idBusy := AccountID("erin@example.com")
		started := make(chan struct{})
		release := make(chan struct{})
		mgr.logins[idBusy] = &pendingLogin{
			id:       idBusy,
			username: "erin@example.com",
			password: pwBusy,
			created:  time.Now(),
			loginFn: func(context.Context, string, string, string) (*account.StoreSession, error) {
				close(started)
				<-release
				return &account.StoreSession{DSID: "1", PasswordToken: "tok"}, nil
			},
		}
		done := make(chan error, 1)
		go func() {
			_, err := mgr.SubmitTwoFactor(context.Background(), idBusy, "123456")
			done <- err
		}()
		<-started
		if !mgr.CancelLogin(idBusy) {
			t.Fatal("CancelLogin returned false for in-flight login")
		}
		close(release)
		if err := <-done; !errors.Is(err, ErrLoginSessionNotFound) {
			t.Fatalf("expected ErrLoginSessionNotFound for cancelled in-flight login, got %v", err)
		}
		assertBytesZeroed(t, pwBusy)
		if mgr.Ready() {
			t.Fatal("cancelled in-flight login must not finalize account")
		}
	})

	t.Run("Close wipes all pending logins", func(t *testing.T) {
		mgr, err := Open(t.TempDir(), ManagerOptions{})
		if err != nil {
			t.Fatal(err)
		}
		pw := []byte("close-secret-pw")
		id := AccountID("frank@example.com")
		mgr.logins[id] = &pendingLogin{
			id:       id,
			username: "frank@example.com",
			password: pw,
			created:  time.Now(),
		}
		if err := mgr.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		assertBytesZeroed(t, pw)
		if len(mgr.logins) != 0 {
			t.Fatalf("expected Close to clear pending logins")
		}
	})
}

func TestResolveLoginIdentityPreservesLegacyF2AndFilePermissions(t *testing.T) {
	dir := t.TempDir()
	user := "alice@example.com"

	// 1. Fresh account derives deterministic non-zero F2.
	fresh, err := resolveLoginIdentity(dir, user, nil)
	if err != nil {
		t.Fatal(err)
	}
	freshF2, ok := fairplay.GUIDF2(fresh.GUID)
	if !ok || freshF2 == fairplay.DefaultF2 {
		t.Fatalf("fresh identity should derive non-zero F2, got %q (guid=%s)", freshF2, fresh.GUID)
	}

	// 2. Existing device.json with legacy zero F2 must preserve zero F2.
	legacy, err := fairplay.IdentityFromUsernameWithF2(user, fairplay.DefaultF2)
	if err != nil {
		t.Fatal(err)
	}
	legacyProf := &account.DeviceProfile{
		AndroidID:  legacy.AndroidID,
		GUID:       legacy.GUID,
		DeviceID:   legacy.DeviceID,
		Storefront: account.DefaultStorefront,
		State: account.StateBody{
			Profile:       account.ProfileStore,
			ProfileData:   make([]byte, 60),
			Secondary:     make([]byte, 272),
			EncryptedSeed: make([]byte, 32),
			ExtraData:     make([]byte, 8),
		},
	}
	preservedFromProf, err := resolveLoginIdentity(dir, user, legacyProf)
	if err != nil || preservedFromProf.GUID != legacy.GUID {
		t.Fatalf("resolveLoginIdentity(existingProfile) = (%+v, %v), want legacy GUID %s", preservedFromProf, err, legacy.GUID)
	}

	// 3. Existing identity.json (without device.json) preserves its F2.
	customF2 := "abcdef01234567"
	customID, err := fairplay.IdentityFromUsernameWithF2(user, customF2)
	if err != nil {
		t.Fatal(err)
	}
	idBytes, _ := json.MarshalIndent(map[string]string{
		"username":   user,
		"android_id": customID.AndroidID,
		"guid":       customID.GUID,
		"device_id":  customID.DeviceID,
	}, "", "  ")
	idPath := filepath.Join(dir, "identity.json")
	if err := writeAtomic(idPath, idBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	preservedFromID, err := resolveLoginIdentity(dir, user, nil)
	if err != nil || preservedFromID.GUID != customID.GUID {
		t.Fatalf("resolveLoginIdentity(identity.json) = (%+v, %v), want custom GUID %s", preservedFromID, err, customID.GUID)
	}

	// 4. Verify state files are persisted with 0600 permissions.
	devPath := filepath.Join(dir, "device.json")
	sessPath := filepath.Join(dir, "session.json")
	if err := account.SaveProfile(devPath, legacyProf); err != nil {
		t.Fatal(err)
	}
	if err := account.SaveRunSession(sessPath, &account.StoreSession{
		DSID:          "10001",
		PasswordToken: "tok",
		Storefront:    account.DefaultStorefront,
		GUID:          legacy.GUID,
	}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{devPath, idPath, sessPath} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if mode := st.Mode().Perm(); mode != 0o600 {
			t.Errorf("%s mode = %04o, want 0600", filepath.Base(p), mode)
		}
	}
}

func TestLoginPreservesUnreadableDevice(t *testing.T) {
	const user = "saved@example.com"
	dir := t.TempDir()
	var requests atomic.Int32
	m, err := Open(dir, ManagerOptions{HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return nil, errors.New("unexpected login or provisioning")
	})}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	d := filepath.Join(dir, "accounts", AccountID(user))
	if err := os.MkdirAll(d, 0700); err != nil {
		t.Fatal(err)
	}
	original := []byte(`{"state":`)
	path := filepath.Join(d, "device.json")
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	_, err = m.StartLogin(t.Context(), user, "test-password")
	var invalid *json.SyntaxError
	if !errors.As(err, &invalid) || requests.Load() != 0 {
		t.Fatalf("profile error = %v, requests = %d", err, requests.Load())
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, original) {
		t.Fatal("existing device changed")
	}
	if _, err := os.Stat(filepath.Join(d, "identity.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created a new login identity")
	}
}

func TestStartLoginAndSubmitTwoFactorPreserveInnerErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		want error
	}{
		{
			name: "canceled",
			ctx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				return ctx, cancel
			},
			want: context.Canceled,
		},
		{
			name: "deadline_exceeded",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
			},
			want: context.DeadlineExceeded,
		},
	} {
		t.Run("StartLogin_"+tc.name, func(t *testing.T) {
			t.Parallel()
			m, err := Open(t.TempDir(), ManagerOptions{
				HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					return nil, req.Context().Err()
				})},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()

			ctx, cancel := tc.ctx()
			defer cancel()
			_, err = m.StartLogin(ctx, "user@example.com", "secret-pw")
			if !errors.Is(err, ErrAuthenticationFailed) {
				t.Fatalf("StartLogin err = %v, want ErrAuthenticationFailed", err)
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("StartLogin err = %v, want wrapped %v", err, tc.want)
			}
			if !strings.HasPrefix(err.Error(), ErrAuthenticationFailed.Error()+": ") {
				t.Fatalf("StartLogin err text = %q, want %q prefix", err.Error(), ErrAuthenticationFailed.Error()+": ")
			}
		})
	}

	t.Run("SubmitTwoFactor_preserves_inner_error", func(t *testing.T) {
		t.Parallel()
		m, err := Open(t.TempDir(), ManagerOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer m.Close()

		sentinel := errors.New("upstream transport reset")
		id := AccountID("twofa@example.com")
		m.logins[id] = &pendingLogin{
			id:       id,
			username: "twofa@example.com",
			password: []byte("pw"),
			created:  time.Now(),
			loginFn: func(context.Context, string, string, string) (*account.StoreSession, error) {
				return nil, fmt.Errorf("store rpc: %w", sentinel)
			},
		}
		_, err = m.SubmitTwoFactor(t.Context(), id, "123456")
		if !errors.Is(err, ErrAuthenticationFailed) || !errors.Is(err, sentinel) {
			t.Fatalf("SubmitTwoFactor err = %v, want both ErrAuthenticationFailed and sentinel", err)
		}
		if err.Error() != ErrAuthenticationFailed.Error()+": store rpc: upstream transport reset" {
			t.Fatalf("SubmitTwoFactor err text = %q", err.Error())
		}
	})
}
