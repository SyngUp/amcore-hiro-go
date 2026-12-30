package amcore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

func TestManagerSetAccountOrderPriorityAndDefaultPreserved(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	seedTestAccount(t, dir, "jp1@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "jp2@example.com", "143462-1,31", "20002")
	seedTestAccount(t, dir, "jp3@example.com", "143462-1,31", "20003")
	seedTestAccount(t, dir, "us1@example.com", "143441-1,29", "10001")

	mgr, err := Open(dir, ManagerOptions{DisableStoreGate: true})
	if err != nil {
		t.Fatal(err)
	}

	idJP1 := AccountID("jp1@example.com")
	idJP2 := AccountID("jp2@example.com")
	idJP3 := AccountID("jp3@example.com")
	idUS1 := AccountID("us1@example.com")

	// Set explicit priority order: jp3 > jp2 > jp1 (with duplicates & whitespace).
	mgr.SetAccountOrder([]string{" " + idJP3 + " ", idJP2, idJP3, "", idJP1})

	accts := mgr.Accounts()
	if len(accts) != 4 {
		t.Fatalf("got %d accounts, want 4", len(accts))
	}
	wantOrder := []string{idJP3, idJP2, idJP1, idUS1}
	for i, want := range wantOrder {
		if accts[i].ID != want {
			t.Fatalf("Accounts()[%d].ID = %s, want %s (full=%+v)", i, accts[i].ID, want, accts)
		}
	}

	// Default fallback (when no explicit SetDefault was called) uses accounts[0] == jp3.
	_, info, err := mgr.Account("")
	if err != nil || info.ID != idJP3 {
		t.Fatalf("default fallback = %+v, err=%v, want %s", info, err, idJP3)
	}

	// Same-region pool starts in priority order [jp3, jp2, jp1].
	pool, err := mgr.pickPlaybackPool(context.Background(), "jp", "", false, assetHLS)
	if err != nil || len(pool.primary) != 3 {
		t.Fatalf("pickPlaybackPool(jp) = %+v, err=%v", pool, err)
	}
	if pool.primary[0].id != idJP3 || pool.primary[1].id != idJP2 || pool.primary[2].id != idJP1 {
		t.Fatalf("same-region pool order = [%s, %s, %s], want [%s, %s, %s]",
			pool.primary[0].id, pool.primary[1].id, pool.primary[2].id, idJP3, idJP2, idJP1)
	}

	// Explicit SetDefault is NOT clobbered by subsequent SetAccountOrder calls.
	if err := mgr.SetDefault(idUS1); err != nil {
		t.Fatal(err)
	}
	mgr.SetAccountOrder([]string{idJP2, idJP1, idJP3})
	_, info, err = mgr.Account("")
	if err != nil || info.ID != idUS1 || !info.Default {
		t.Fatalf("SetDefault was clobbered by SetAccountOrder: got %+v, err=%v", info, err)
	}
	// Region pick for "jp" still respects the updated priority order (jp2 first).
	jpAcct, err := mgr.pick("jp")
	if err != nil || jpAcct.id != idJP2 {
		t.Fatalf("pick(jp) = %v, err=%v, want %s", jpAcct, err, idJP2)
	}

	// Concurrency safety check under -race.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for range 20 {
				if n%2 == 0 {
					mgr.SetAccountOrder([]string{idJP1, idJP2, idJP3})
				} else {
					mgr.SetAccountOrder([]string{idJP3, idJP1, idJP2})
				}
				_ = mgr.Accounts()
				_, _ = mgr.pick("jp")
				_, _ = mgr.pickPlaybackPool(context.Background(), "jp", "", false, assetHLS)
			}
		}(i)
	}
	wg.Wait()
}

func TestManagerPrepareKeysConcurrentDedup(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	seedTestAccount(t, dir, "jp1@example.com", "143462-1,31", "20001")

	mgr, err := Open(dir, ManagerOptions{DisableStoreGate: true})
	if err != nil {
		t.Fatal(err)
	}

	// Pre-seed two keys in KeyStore to verify deduplication & concurrent retrieval
	// without needing live FairPlay CKC unwrapping, plus test empty input.
	k1, err := fairplay.NewKey(make([]byte, 16), make([]byte, 16))
	if err != nil {
		t.Fatal(err)
	}
	iv2 := make([]byte, 16)
	iv2[0] = 0x99
	k2, err := fairplay.NewKey(make([]byte, 16), iv2)
	if err != nil {
		t.Fatal(err)
	}
	uri1 := "skd://itunes.apple.com/P111111111/s1/e1"
	uri2 := "skd://itunes.apple.com/P222222222/s1/e1"
	mgr.KeyStore().Put(uri1, k1)
	mgr.KeyStore().Put(uri2, k2)

	empty, err := mgr.PrepareKeys(context.Background(), "", "12345", []string{"", "   "})
	if err != nil || len(empty) != 0 {
		t.Fatalf("PrepareKeys(empty) = (%v, %v), want (empty map, nil)", empty, err)
	}

	got, err := mgr.PrepareKeys(context.Background(), "jp1@example.com", "12345", []string{
		" " + uri1 + " ",
		uri2,
		uri1,
		"",
	})
	if err != nil {
		t.Fatalf("PrepareKeys: %v", err)
	}
	if len(got) != 2 || got[uri1] != k1 || got[uri2] != k2 {
		t.Fatalf("PrepareKeys map mismatch: %+v", got)
	}

	// Verify unknown selector returns ErrAccountNotFound for uncached key.
	_, err = mgr.PrepareKeys(context.Background(), "nonexistent", "12345", []string{"skd://itunes.apple.com/P999/s1/e1"})
	if !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("PrepareKeys(unknown selector) = %v, want ErrAccountNotFound", err)
	}
}

func TestManagerPrefetchKeysBackgroundPriorityDoesNotPreempt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testManagerPrefetchKeysBackgroundPriorityDoesNotPreempt)
}

func testManagerPrefetchKeysBackgroundPriorityDoesNotPreempt(t *testing.T) {

	dir := t.TempDir()
	seedTestAccount(t, dir, "jp1@example.com", "143462-1,31", "20001")
	certDER := generateTestSelfSignedCert(t)

	blockerEntered := make(chan struct{}, 1)
	releaseBlocker := make(chan struct{})
	allDone := make(chan struct{}, 4)
	var mu sync.Mutex
	var order []string
	var fpsCount atomic.Int32

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "certbundle") {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(string(certDER))),
			}, nil
		}
		if strings.Contains(r.URL.Path, "subPlaybackDispatch") {
			blockerEntered <- struct{}{}
			<-releaseBlocker
			return plistMasterResponse("https://cdn.example/master.m3u8"), nil
		}
		fpsCount.Add(1)
		p, hasP := ampapi.PriorityFromContext(r.Context())
		label := "foreground"
		if hasP && p == ampapi.BackgroundPriority {
			label = "background"
		}
		mu.Lock()
		order = append(order, label)
		mu.Unlock()
		allDone <- struct{}{}
		body, _ := json.Marshal(map[string]any{"status": -1002})
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(string(body))),
		}, nil
	})

	// Configure a 1-slot StoreGate so queued requests strictly obey priority.
	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:             &http.Client{Transport: rt},
		StoreMaxParallel:       1,
		StoreRequestsPerSecond: 100,
		StoreRequestBurst:      100,
		DisableDiskKeyCache:    true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Pre-populate valid FPS cert so Key() goes directly into StoreGate /music/fps.
	cl, _, err := mgr.Account("jp1@example.com")
	if err != nil {
		t.Fatal(err)
	}
	cl.certMu.Lock()
	cl.certDER = certDER
	cl.certMu.Unlock()

	// Test 1: PrefetchKeys skips already-cached keys without hitting transport at all.
	kCached, _ := fairplay.NewKey(make([]byte, 16), make([]byte, 16))
	cachedURI := "skd://itunes.apple.com/PCACHED/s1/e1"
	mgr.KeyStore().Put(cachedURI, kCached)
	mgr.PrefetchKeys(context.Background(), "jp1@example.com", "100", []string{cachedURI})
	if fpsCount.Load() != 0 {
		t.Fatalf("PrefetchKeys hit network for already-cached key (%d requests)", fpsCount.Load())
	}

	// Test 2: Hold the 1-slot StoreGate busy with a Dispatch call, enqueue two
	// PrefetchKeys calls (BackgroundPriority) so the second parks in rateSem's
	// priority heap, then enqueue a foreground PrepareKeys call, and verify
	// foreground cuts ahead of the queued background prefetch.
	dispDone := make(chan struct{})
	go func() {
		defer close(dispDone)
		_, _ = mgr.Dispatch(context.Background(), "1001")
	}()
	<-blockerEntered

	mgr.PrefetchKeys(context.Background(), "jp1@example.com", "100", []string{
		"skd://itunes.apple.com/p200/bg1",
		"skd://itunes.apple.com/p200/bg2",
	})
	synctest.Wait()
	if cl.storeGate.InFlight() != 3 {
		t.Fatal("background not queued")
	}
	fgDone := make(chan struct{})
	go func() {
		defer close(fgDone)
		_, _ = mgr.PrepareKeys(context.Background(), "jp1@example.com", "100", []string{"skd://itunes.apple.com/p200/fg1"})
	}()
	synctest.Wait()
	if cl.storeGate.InFlight() != 4 {
		t.Fatal("foreground not queued")
	}
	close(releaseBlocker)
	<-dispDone
	<-fgDone
	// Wait for all 3 FPS calls (bg1 head, fg1 promoted ahead of bg2, bg2 last).
	for range 3 {
		select {
		case <-allDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for FPS calls to finish")
		}
	}

	mu.Lock()
	gotOrder := append([]string(nil), order...)
	mu.Unlock()
	if len(gotOrder) != 3 || gotOrder[1] != "foreground" || gotOrder[2] != "background" {
		t.Fatalf("priority order = %v, want foreground to cut ahead of queued background ([background foreground background])", gotOrder)
	}

	// Test 3: Calling PrefetchKeys with canceled context is a safe no-op.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	mgr.PrefetchKeys(canceledCtx, "jp1@example.com", "100", []string{"skd://itunes.apple.com/PNEW/s1/e1"})
}

func TestManagerPrefetchKeysPropagatesPrefetchContext(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	seedTestAccount(t, dir, "jp1@example.com", "143462-1,31", "20001")
	certDER := generateTestSelfSignedCert(t)

	type ctxSnap struct {
		priority      int64
		hasPriority   bool
		maxRetries    int
		hasMaxRetries bool
	}
	snap := func(ctx context.Context) ctxSnap {
		p, hasP := schedule.PriorityFromContext(ctx)
		lim, hasLim := schedule.MaxRetriesFromContext(ctx)
		return ctxSnap{
			priority:      p,
			hasPriority:   hasP,
			maxRetries:    lim,
			hasMaxRetries: hasLim,
		}
	}

	var (
		hitMu  sync.Mutex
		hitCtx []ctxSnap

		missMu    sync.Mutex
		missCtx   []ctxSnap
		missCalls atomic.Int32
		missDone  = make(chan struct{}, 4)
	)

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "certbundle") {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(string(certDER))),
			}, nil
		}
		missMu.Lock()
		missCtx = append(missCtx, snap(r.Context()))
		missMu.Unlock()
		missCalls.Add(1)
		missDone <- struct{}{}
		// Return a retryable 503 to verify MaxRetries==0 prevents retries.
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("unavailable")),
		}, nil
	})

	mgr, err := Open(dir, ManagerOptions{
		HTTPClient:          &http.Client{Transport: rt},
		DisableStoreGate:    true,
		DisableDiskKeyCache: true,
		OnPlaybackCacheHit: func(ctx context.Context, ev PlaybackCacheEvent) {
			if ev.Op == "key" {
				hitMu.Lock()
				hitCtx = append(hitCtx, snap(ctx))
				hitMu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	cl, _, err := mgr.Account("jp1@example.com")
	if err != nil {
		t.Fatal(err)
	}
	cl.certMu.Lock()
	cl.certDER = certDER
	cl.certMu.Unlock()
	cl.retryBackoff = func(int) time.Duration { return 0 }

	// Cache-hit path: hitCtx must carry BackgroundPriority and MaxRetries==0.
	kCached, err := fairplay.NewKey(make([]byte, 16), make([]byte, 16))
	if err != nil {
		t.Fatal(err)
	}
	cachedURI := "skd://itunes.apple.com/PCACHED/s1/e1"
	mgr.KeyStore().Put(cachedURI, kCached)
	mgr.PrefetchKeys(t.Context(), "jp1@example.com", "100", []string{cachedURI})

	hitMu.Lock()
	if len(hitCtx) != 1 {
		hitMu.Unlock()
		t.Fatalf("cache-hit callback count = %d, want 1", len(hitCtx))
	}
	gotHit := hitCtx[0]
	hitMu.Unlock()
	if !gotHit.hasPriority || gotHit.priority != schedule.BackgroundPriority {
		t.Errorf("cache-hit priority = (%d, %t), want (%d, true)", gotHit.priority, gotHit.hasPriority, schedule.BackgroundPriority)
	}
	if !gotHit.hasMaxRetries || gotHit.maxRetries != 0 {
		t.Errorf("cache-hit maxRetries = (%d, %t), want (0, true)", gotHit.maxRetries, gotHit.hasMaxRetries)
	}

	// Cache-miss-only path (exercises bgCtx initialization separately from hitCtx):
	// must carry BackgroundPriority, MaxRetries==0, and issue only 1 attempt on 503.
	mgr.PrefetchKeys(t.Context(), "jp1@example.com", "100", []string{"skd://itunes.apple.com/PMISS/s1/e1"})
	select {
	case <-missDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for PrefetchKeys cache-miss FPS request")
	}

	// Allow any accidental retry (which has 0 backoff) to show up if MaxRetries were unset.
	deadline := time.Now().Add(50 * time.Millisecond)
	for time.Now().Before(deadline) {
		if missCalls.Load() > 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	if got := missCalls.Load(); got != 1 {
		t.Errorf("cache-miss HTTP attempts on 503 = %d, want 1 (zero retries)", got)
	}
	missMu.Lock()
	defer missMu.Unlock()
	if len(missCtx) == 0 {
		t.Fatal("no cache-miss request context recorded")
	}
	for i, gotMiss := range missCtx {
		if !gotMiss.hasPriority || gotMiss.priority != schedule.BackgroundPriority {
			t.Errorf("cache-miss[%d] priority = (%d, %t), want (%d, true)", i, gotMiss.priority, gotMiss.hasPriority, schedule.BackgroundPriority)
		}
		if !gotMiss.hasMaxRetries || gotMiss.maxRetries != 0 {
			t.Errorf("cache-miss[%d] maxRetries = (%d, %t), want (0, true)", i, gotMiss.maxRetries, gotMiss.hasMaxRetries)
		}
	}
}

func TestErrorCategory(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"unknown", errors.New("some transient network error"), ""},
		{"no account", ErrNoAccount, ErrorCategorySignIn},
		{"account not found", fmt.Errorf("lookup: %w", ErrAccountNotFound), ErrorCategorySignIn},
		{"session expired", fmt.Errorf("wrap: %w", ErrSessionExpired), ErrorCategorySignIn},
		{"reauth required", ErrReauthRequired, ErrorCategorySignIn},
		{"unauthorized", ErrUnauthorized, ErrorCategorySignIn},
		{"invalid 2fa", ErrInvalidTwoStepCode, ErrorCategorySignIn},
		{"2fa required", ErrTwoFactorRequired, ErrorCategorySignIn},
		{"account 2fa required", account.ErrTwoFactorRequired, ErrorCategorySignIn},
		{"2fa rejected", ErrTwoFactorCodeRejected, ErrorCategorySignIn},
		{"login session missing", ErrLoginSessionNotFound, ErrorCategorySignIn},
		{"auth failed", ErrAuthenticationFailed, ErrorCategorySignIn},
		{"device limit", fmt.Errorf("fps: %w", ErrDeviceLimitReached), ErrorCategorySetup},
		{"subscription inactive", ErrSubscriptionInactive, ErrorCategorySetup},
		{"credentials unusable", ErrCredentialsUnusable, ErrorCategorySetup},
		{"account limit", ErrAccountLimit, ErrorCategorySetup},
		{"credential locked", ErrCredentialLocked, ErrorCategorySetup},
		{"account credential locked wrapped", fmt.Errorf("open: %w", account.ErrCredentialLocked), ErrorCategorySetup},
		{"credential corrupt", ErrCredentialCorrupt, ErrorCategorySetup},
		{"account credential corrupt wrapped", fmt.Errorf("open: %w", account.ErrCredentialCorrupt), ErrorCategorySetup},
		{"regional unavailable", fmt.Errorf("dispatch: %w", ErrRegionalUnavailable), ErrorCategoryUnavailable},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ErrorCategory(tc.err); got != tc.want {
				t.Fatalf("ErrorCategory(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}
