package ampapi

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestCachedDeveloperTokenIsReadOnly(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var calls int
		c := NewClient(Config{
			TokenTTL: time.Minute,
			DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
				calls++
				return "cached", time.Time{}, nil
			},
		})
		if tok, ok := c.CachedDeveloperToken(); ok || tok != "" || calls != 0 {
			t.Fatal("cold cache read fetched a token")
		}
		if _, err := c.DeveloperToken(t.Context()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := c.RefreshDeveloperToken(ctx, "cached"); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled refresh: %v", err)
		}
		if tok, ok := c.CachedDeveloperToken(); !ok || tok != "cached" || calls != 1 {
			t.Fatal("canceled refresh evicted or replaced a valid token")
		}
		time.Sleep(time.Minute)
		if tok, ok := c.CachedDeveloperToken(); ok || tok != "" || calls != 1 {
			t.Fatal("expired token was returned or refreshed")
		}
	})
}

func TestDeveloperTokenRejectedOnceAcrossConcurrentReaders(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	c := NewClient(Config{
		DeveloperTokenProvider: func(_ context.Context, force bool) (string, time.Time, error) {
			n := calls.Add(1)
			if !force {
				return "stale", time.Time{}, nil
			}
			if n == 2 {
				close(started)
				<-release
			}
			return "fresh", time.Time{}, nil
		},
	})
	if _, err := c.DeveloperToken(t.Context()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	refresh := func() {
		if tok, err := c.RefreshDeveloperToken(t.Context(), "stale"); err != nil || tok != "fresh" {
			t.Errorf("refresh did not return the replacement: %v", err)
		}
	}
	wg.Go(refresh)
	<-started
	if _, ok := c.CachedDeveloperToken(); ok {
		t.Error("rejected token still visible during refresh")
	}
	for range 8 {
		wg.Go(refresh)
		wg.Go(func() {
			if tok, err := c.DeveloperToken(t.Context()); err != nil || tok != "fresh" {
				t.Errorf("cache miss did not share the replacement: %v", err)
			}
		})
	}
	close(release)
	wg.Wait()
	if n := calls.Load(); n != 2 {
		t.Errorf("provider calls = %d, want one load and one refresh", n)
	}
}

func TestCheckAppleRedirectSeparatesPublicAndAuthenticatedTraffic(t *testing.T) {
	t.Parallel()
	request := func(target string) *http.Request {
		r, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	cdn := request("http://cdn.example/cover")
	if err := CheckAppleRedirect(cdn, nil); err != nil {
		t.Fatalf("public artwork: %v", err)
	}
	if err := NewClient(Config{}).http.CheckRedirect(cdn, nil); !errors.Is(err, ErrRedirectDisallowed) {
		t.Fatalf("AMP allowed anonymous HTTP downgrade: %v", err)
	}
	orig := request(DefaultAPIBase)
	orig.Header.Set("Authorization", "Bearer dev")
	via := []*http.Request{orig}
	if err := CheckAppleRedirect(cdn, via); !errors.Is(err, ErrRedirectDisallowed) {
		t.Fatalf("ignored original credentials: %v", err)
	}
	allowed := request("https://api.music.apple.com/")
	if err := CheckAppleRedirect(allowed, via); err != nil || len(allowed.Header) != 0 {
		t.Fatalf("mixed-use guard should not restore stripped credentials: %v", err)
	}
	gateway := request("https://gateway.example/")
	custom := NewClient(Config{AllowedAPIHosts: []string{"gateway.example"}})
	if err := custom.http.CheckRedirect(gateway, via); err != nil || gateway.Header.Get("Authorization") == "" {
		t.Fatalf("client-specific gateway not trusted: %v", err)
	}
	if err := CheckAppleRedirect(gateway, via); !errors.Is(err, ErrRedirectDisallowed) || len(gateway.Header) != 0 {
		t.Fatalf("client-specific gateway trusted by shared guard: %v", err)
	}
	for _, target := range []string{"http://api.music.apple.com/", "https://api.music.apple.com.example/"} {
		r := request(target)
		r.Header["media-user-token"] = []string{"", "user"}
		if err := CheckAppleRedirect(r, nil); !errors.Is(err, ErrRedirectDisallowed) || len(r.Header) != 0 {
			t.Errorf("failed to block and strip credentials at %s: %v", target, err)
		}
	}
	allowed.Header = orig.Header.Clone()
	if err := CheckAppleRedirect(allowed, make([]*http.Request, 5)); !errors.Is(err, ErrRedirectLimit) || len(allowed.Header) != 0 {
		t.Fatalf("redirect limit did not strip credentials: %v", err)
	}
}

func TestDeveloperTokenSoftRefreshAndHardExpiry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		release := make(chan struct{})
		exp := time.Now().Add(time.Hour)
		c := NewClient(Config{DeveloperTokenProvider: func(ctx context.Context, force bool) (string, time.Time, error) {
			calls++
			if calls == 1 {
				return "old", exp, nil
			}
			select {
			case <-release:
			case <-ctx.Done():
				return "", time.Time{}, ctx.Err()
			}
			return "fresh", time.Now().Add(time.Hour), nil
		}})
		if _, err := c.DeveloperToken(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Minute)
		results := make(chan string, 8)
		for range cap(results) {
			go func() { v, _ := c.DeveloperToken(t.Context()); results <- v }()
		}
		synctest.Wait()
		if len(results) != cap(results) || calls != 2 {
			close(release)
			t.Fatalf("readers %d, provider calls %d", len(results), calls)
		}
		for range cap(results) {
			if <-results != "old" {
				t.Fatal("lost valid token")
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		errs := make(chan error, 1)
		go func() { _, err := c.RefreshDeveloperToken(ctx, "old"); errs <- err }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		if len(errs) == 0 || !errors.Is(<-errs, context.Canceled) {
			t.Error("waiter ignored cancellation")
		}
		if _, ok := c.CachedDeveloperToken(); ok {
			t.Error("rejected JWT still visible")
		}
		close(release)
		synctest.Wait()
		if tok, err := c.RefreshDeveloperToken(t.Context(), "old"); err != nil || tok != "fresh" || calls != 2 {
			t.Fatalf("late rejection: %v, calls %d", err, calls)
		}
	})
}

func TestDeveloperTokenHonorsEarlierExpiry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			provider, claim time.Duration
		}{
			{"expired provider", -time.Minute, time.Hour},
			{"expired JWT", time.Hour, -time.Minute},
			{"short provider", time.Minute, 15 * time.Minute},
			{"short JWT", time.Hour, time.Minute},
		} {
			token := makeTestJWT("WebPlayKid", time.Now().Add(tc.claim))
			exp := time.Now().Add(tc.provider)
			c := NewClient(Config{DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) { return token, exp, nil }})
			got, err := c.DeveloperToken(t.Context())
			if tc.claim < 0 || tc.provider < 0 {
				if err == nil || got != "" {
					t.Errorf("%s: accepted expired token", tc.name)
				}
				continue
			}
			if err != nil || got != token {
				t.Errorf("%s: %v", tc.name, err)
			}
			time.Sleep(time.Minute)
			if _, ok := c.CachedDeveloperToken(); ok {
				t.Errorf("%s: expired token still readable", tc.name)
			}
		}
	})
}

func TestDeveloperTokenBackgroundFailureDoesNotExtendExpiry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		c := NewClient(Config{TokenTTL: time.Minute, DeveloperTokenProvider: func(ctx context.Context, force bool) (string, time.Time, error) {
			calls++
			if calls == 1 {
				return "v1", time.Time{}, nil
			}
			return "expired", time.Now().Add(-time.Second), nil
		}})
		if _, err := c.DeveloperToken(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Second)
		for range 3 {
			if v, err := c.DeveloperToken(t.Context()); v != "v1" || err != nil {
				t.Fatalf("lost token: %v", err)
			}
			synctest.Wait()
		}
		if calls != 2 {
			t.Fatalf("repeated soft refresh: %d calls", calls)
		}
		time.Sleep(30 * time.Second)
		if v, err := c.DeveloperToken(t.Context()); v != "" || err == nil || calls != 3 {
			t.Fatal("extended token beyond expiry")
		}
	})
}

func TestRejectionJoinsHardExpiredDeveloperRefresh(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		calls := 0
		c := NewClient(Config{TokenTTL: time.Minute, DeveloperTokenProvider: func(ctx context.Context, force bool) (string, time.Time, error) {
			calls++
			if force {
				return "B", time.Time{}, nil
			}
			if calls > 1 {
				<-release
			}
			return "A", time.Time{}, nil
		}})
		if _, err := c.DeveloperToken(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		results := make(chan string, 2)
		go func() { v, _ := c.DeveloperToken(t.Context()); results <- v }()
		synctest.Wait()
		go func() { v, _ := c.RefreshDeveloperToken(t.Context(), "A"); results <- v }()
		synctest.Wait()
		close(release)
		for range 2 {
			if <-results != "B" {
				t.Error("republished rejected JWT")
			}
		}
		if calls != 3 {
			t.Errorf("provider calls: %d", calls)
		}
	})
}

func TestRefreshedDeveloperTokenMustDifferAfterExplicitRejection(t *testing.T) {
	t.Parallel()
	c := NewClient(Config{DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) { return "A", time.Time{}, nil }})
	if _, err := c.DeveloperToken(t.Context()); err != nil {
		t.Fatal(err)
	}
	if v, err := c.RefreshDeveloperToken(t.Context(), "A"); err == nil || v != "" {
		t.Fatal("reused rejected value")
	}
	if _, ok := c.CachedDeveloperToken(); ok {
		t.Fatal("rejected JWT in cache")
	}
}

func TestWebPlayerSkipsExpiredCandidates(t *testing.T) {
	t.Parallel()
	valid := makeTestJWT("WebPlayKid", time.Now().Add(time.Hour))
	for _, exp := range []int64{-1, 0, 1} {
		stale := makeTestJWT("WebPlayKid", time.Unix(exp, 0))
		if got := extractWebPlayerJWT(stale + " " + valid); got != valid {
			t.Errorf("selected expired exp=%d", exp)
		}
		if _, err := newWebToken(time.Now(), stale, time.Time{}, time.Hour); err == nil {
			t.Errorf("accepted exp=%d", exp)
		}
	}
}

func TestNestedTokenRevalidationDoesNotRejectAnUnchangedJWT(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	inner := NewClient(Config{DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
		calls.Add(1)
		return "A", time.Time{}, nil
	}})
	var outer tokenCache
	outer.fetch = func(ctx context.Context, force bool) (webToken, error) {
		var v string
		var err error
		if force {
			v, err = inner.RefreshDeveloperToken(ctx, "A")
		} else {
			v, err = inner.DeveloperToken(ctx)
		}
		if err != nil {
			return webToken{}, err
		}
		return newWebToken(time.Now(), v, time.Time{}, time.Hour)
	}
	if _, err := outer.get(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := outer.refreshIfExpiring(t.Context(), time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := outer.load(t.Context(), recheckPair, "A", 0); err != nil {
		t.Fatal(err)
	}
	if _, ok := inner.CachedDeveloperToken(); !ok || calls.Load() != 3 {
		t.Fatalf("valid=%v calls=%d", ok, calls.Load())
	}
	if _, err := outer.forceRefresh(t.Context(), "A"); err == nil {
		t.Fatal("explicit refusal failed to invalidate nested JWT")
	}
	if _, ok := inner.CachedDeveloperToken(); ok {
		t.Fatal("explicitly rejected JWT in upstream cache")
	}
}
