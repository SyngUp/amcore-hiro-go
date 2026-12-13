package amcore

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"testing"
	"testing/synctest"
	"time"
)

func restoredTokenClient(t *testing.T, acquired time.Time) *Client {
	t.Helper()
	fixture := newDispatchTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("unexpected request") }))
	session := fixture.Session()
	session.MediaUserToken = "stored"
	if !acquired.IsZero() {
		session.MediaUserTokenAcquiredAt = float64(acquired.Unix())
	}
	c, err := NewClient(fixture.Profile(), session, ClientOptions{HTTPClient: fixture.http})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRestoredMediaTokenHasFixedRefreshTime(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, age := range []time.Duration{0, 10 * time.Hour} {
			now := time.Now()
			var acquired time.Time
			if age != 0 {
				acquired = now.Add(-age)
			}
			c := restoredTokenClient(t, acquired)
			for range 2 {
				tok, got, deadline, err := c.MediaUserToken(context.Background(), false)
				if err != nil || tok != "stored" || !got.Equal(acquired) || !deadline.Equal(now.Add(mediaTokenTTL-age)) {
					t.Errorf("age %s, acquired %v, refresh in %v, err %v", age, got, deadline.Sub(now), err)
				}
				time.Sleep(time.Minute)
			}
		}
	})
}

func TestMediaTokenSoftRefreshIsNonblockingAndBounded(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := restoredTokenClient(t, time.Now().Add(-mediaTokenTTL))
		calls := 0
		release := make(chan struct{})
		c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return nil, errors.New("offline")
		})
		reads := make(chan string, 8)
		for range cap(reads) {
			go func() { tok, _, _, _ := c.MediaUserToken(t.Context(), false); reads <- tok }()
		}
		synctest.Wait()
		if len(reads) != cap(reads) || calls != 1 {
			close(release)
			t.Fatalf("before refresh completed: %d reads, %d probes", len(reads), calls)
		}
		for range cap(reads) {
			if tok := <-reads; tok != "stored" {
				t.Fatal("did not serve stored token")
			}
		}
		close(release)
		synctest.Wait()
		if tok, _, _, err := c.MediaUserToken(t.Context(), false); tok != "stored" || err != nil {
			t.Fatalf("lost stale token after temporary error: %v", err)
		}
		synctest.Wait()
		if calls != 1 {
			t.Fatalf("refresh during cooldown, calls = %d", calls)
		}
		time.Sleep(mediaTokenTTL)
		if tok, _, _, err := c.MediaUserToken(t.Context(), false); err == nil || tok != "" {
			t.Fatal("returned expired token after the stale window")
		}
	})
}

func TestMediaTokenRejectAndRetireDuringRefresh(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		replace string
		failure error
		retire  bool
		want    string
		wantErr error
	}{
		{"same rejected token", "stored", nil, false, "", ErrUnauthorized},
		{"renewed in background", "new", nil, false, "new", nil},
		{"expired session", "", ErrSessionExpired, false, "", ErrSessionExpired},
		{"retired account", "late", nil, true, "", os.ErrClosed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := restoredTokenClient(t, time.Now())
			path := filepath.Join(t.TempDir(), "session.json")
			raw := []byte(`{"dsid":"1234567890","passwordToken":"tok","media_user_token":"stored","media_user_token_acquired_at":123,"large":9007199254740993}`)
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			c.sessionPath = path
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f := &tokenFlight{done: make(chan struct{}), cancel: cancel}
			c.tokFlight = f
			before := c.Session()
			switch {
			case tt.retire:
				m := &Manager{accounts: []*managedAccount{{client: c}}}
				if err := m.Close(); err != nil || ctx.Err() == nil {
					t.Fatal("retired account did not stop pending refresh")
				}
			case tt.failure == nil:
				c.rejectMediaToken("stored")
			}
			c.finishMediaToken(f, account.AMPTokens{MediaUserToken: tt.replace, AcquiredAt: float64(time.Now().Unix())}, tt.failure)
			tok, _, _, err := c.mediaUserToken(t.Context(), false, "stored")
			if !errors.Is(err, tt.wantErr) || tok != tt.want {
				t.Fatalf("after refresh: %q, %v", tok, err)
			}
			if before.MediaUserToken != "stored" {
				t.Error("published snapshot changed")
			}
			saved, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(saved), "9007199254740993") {
				t.Fatal("lost high precision ID")
			}
			if tt.retire {
				if string(saved) != string(raw) {
					t.Fatal("late write after retirement")
				}
				return
			}
			restored, err := account.UnmarshalStoreSession(saved)
			if err != nil || restored.MediaUserToken != tt.want || (tt.want == "" && restored.MediaUserTokenAcquiredAt != 0) {
				t.Fatalf("incorrect saved token state, err %v", err)
			}
		})
	}
}

func TestRejectedTokenJoinsRefreshAndDoesNotEscapeDuringCooldown(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := restoredTokenClient(t, time.Now().Add(-mediaTokenTTL))
		release := make(chan struct{})
		var calls int
		c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			<-release
			return nil, errors.New("offline")
		})
		if v, _, _, err := c.MediaUserToken(t.Context(), false); err != nil || v != "stored" {
			t.Fatal("soft read blocked")
		}
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { _, _, _, err := c.mediaUserToken(ctx, false, "stored"); done <- err }()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("canceled waiter: %v", err)
		}
		var leaked bool
		go func() { v, _, _, err := c.MediaUserToken(t.Context(), false); leaked = v != "" || err == nil }()
		synctest.Wait()
		close(release)
		synctest.Wait()
		if v, _, _, err := c.MediaUserToken(t.Context(), false); leaked || err == nil || v != "" || calls != 1 {
			t.Fatalf("stale value after rejection or duplicate exchange, calls %d", calls)
		}
	})
}

func TestSessionSnapshotConcurrentSubscriptionStatus(t *testing.T) {
	t.Parallel()
	c := newDispatchTestClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"urlBag":{"account-flags":"https://buy.itunes.apple.com/flags"}}`
		if r.URL.Path == "/flags" {
			body = `{"accountFlags":{"test":true}}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	}))
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 200 {
			_ = c.Session().DSID
		}
	})
	if _, err := c.SubscriptionStatus(t.Context()); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	before := c.Session()
	if before.Account["accountFlags"] == nil {
		t.Fatal("subscription metadata not published")
	}
	delete(before.Account, "accountFlags")
	if c.Session().Account["accountFlags"] == nil {
		t.Fatal("snapshot shares mutable metadata")
	}
}

func TestLateRefreshCannotOverwriteReplacementSession(t *testing.T) {
	t.Parallel()
	c := restoredTokenClient(t, time.Now())
	path := filepath.Join(t.TempDir(), "session.json")
	c.sessionPath = path
	replacement := c.Session()
	replacement.PasswordToken = "new-login"
	replacement.MediaUserToken = "new-value"
	if err := account.SaveRunSession(path, replacement); err != nil {
		t.Fatal(err)
	}
	_, cancel := context.WithCancel(t.Context())
	f := &tokenFlight{done: make(chan struct{}), cancel: cancel}
	c.tokFlight = f
	c.finishMediaToken(f, account.AMPTokens{MediaUserToken: "late", AcquiredAt: float64(time.Now().Unix())}, nil)
	got, err := account.LoadStoreSession(path)
	if err != nil || got.MediaUserToken != "new-value" || got.PasswordToken != "new-login" {
		t.Fatalf("overwrote new login: %v", err)
	}
	if v, _, _, err := c.MediaUserToken(t.Context(), false); v != "" || err == nil {
		t.Fatal("old login remained usable")
	}
}

func TestRejectedStorefrontDoesNotLeaveMediaTokenUsable(t *testing.T) {
	t.Parallel()
	c := restoredTokenClient(t, time.Now())
	c.session.Storefront = "999999"
	c.store.Profile().Storefront = "999999"
	c.amp = ampapi.NewClient(ampapi.Config{HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 403, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})}, DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) { return "dev", time.Time{}, nil }})
	_ = c.Region(t.Context())
	if c.Session().MediaUserToken != "" {
		t.Fatal("rejected storefront token remains usable")
	}
}
