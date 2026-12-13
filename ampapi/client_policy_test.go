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
