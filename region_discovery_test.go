package amcore

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

func TestOpenDoesNotBlockOrRouteUnknownStorefrontsAsUS(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for i := range 4 {
		name := fmt.Sprintf("user%d@example.com", i)
		seedTestAccount(t, root, name, "999999-1,29", fmt.Sprint(i+1))
		file := filepath.Join(root, "accounts", AccountID(name), "session.json")
		if err := account.UpdateSessionAMPTokens(file, account.AMPTokens{MediaUserToken: fmt.Sprintf("token-%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		started := make(chan struct{}, 8)
		hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			started <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"jp"}]}`))}, nil
		})}
		api := ampapi.NewClient(ampapi.Config{HTTPClient: hc, DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) { return "dev", time.Time{}, nil }})
		opened := make(chan *Manager, 1)
		go func() {
			m, err := Open(root, ManagerOptions{HTTPClient: hc, AMPClient: api, DisableDiskKeyCache: true})
			if err != nil {
				t.Error(err)
			}
			opened <- m
		}()
		synctest.Wait()
		if len(opened) == 0 {
			close(release)
			m := <-opened
			if m != nil {
				m.Close()
			}
			t.Fatal("account loading waited on storefront lookup")
		}
		m := <-opened
		if m == nil {
			close(release)
			t.Fatal("no manager")
		}
		defer m.Close()
		if len(started) != 2 || len(m.Regions()) != 0 || len(m.Accounts()) != 4 {
			t.Errorf("lookups %d, regions %v", len(started), m.Regions())
		}
		if _, err := m.pick("us"); err == nil {
			t.Error("unknown storefront selected as US")
		}
		a, err := m.pick(AccountID("user1@example.com"))
		if err != nil || a == nil {
			t.Fatal("explicit selection blocked")
		}
		if err := m.RemoveAccount(a.id); err != nil {
			t.Fatal(err)
		}
		close(release)
		synctest.Wait()
		if got := m.Regions(); len(got) != 1 || got[0] != "jp" || len(m.Accounts()) != 3 {
			t.Fatalf("unexpected accounts after discovery: %v", got)
		}
		if _, err := m.pick("jp"); err != nil {
			t.Fatal("resolved storefront not selectable")
		}
	})
}

func TestCloseCancelsPendingRegionDiscovery(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := restoredTokenClient(t, time.Now())
		c.session.Storefront = "999999"
		c.store.Profile().Storefront = "999999"
		started := make(chan struct{})
		c.amp = ampapi.NewClient(ampapi.Config{HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			close(started)
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}, DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) { return "dev", time.Time{}, nil }})
		m := &Manager{accounts: []*managedAccount{{client: c}}}
		m.discoverStorefronts()
		<-started
		start := time.Now()
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		if len(m.Regions()) != 0 || time.Since(start) > 0 {
			t.Fatal("shutdown waited for discovery timeout or inferred a region")
		}
	})
}

func TestUnknownRegionsLimitAndStopColdStoreRequests(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var active, peak atomic.Int32
		m := &Manager{}
		for range 6 {
			c := newDispatchTestClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				n := active.Add(1)
				for prev := peak.Load(); prev < n && !peak.CompareAndSwap(prev, n); prev = peak.Load() {
				}
				defer active.Add(-1)
				<-r.Context().Done()
				return nil, r.Context().Err()
			}))
			c.session.Storefront = "999999"
			c.store.Profile().Storefront = "999999"
			m.accounts = append(m.accounts, &managedAccount{client: c})
		}
		m.discoverStorefronts()
		synctest.Wait()
		if active.Load() != 2 {
			t.Errorf("initial requests %d", active.Load())
		}
		time.Sleep(16 * time.Second)
		synctest.Wait()
		time.Sleep(15 * time.Second)
		synctest.Wait()
		if peak.Load() > 2 {
			t.Errorf("discovery overlapped %d Store requests", peak.Load())
		}
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if active.Load() != 0 {
			t.Errorf("active Store requests after shutdown %d", active.Load())
		}
	})
}

func TestLegacyMissingStorefrontUsesProfileAndRecoversAfterFailedDiscovery(t *testing.T) {
	t.Parallel()
	for _, sf := range []string{"143462-9,29", ""} {
		root := t.TempDir()
		user := "legacy@example.com"
		seedTestAccount(t, root, user, sf, "123")
		dir := filepath.Join(root, "accounts", AccountID(user))
		for _, name := range []string{"identity.json", "session.json"} {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "store.json"), []byte(`{"dsid":"123","passwordToken":"pt","media_user_token":"mut"}`), 0600); err != nil {
			t.Fatal(err)
		}
		var calls atomic.Int32
		hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			code := 200
			if calls.Add(1) == 1 {
				code = 503
			}
			return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"jp"}]}`)), Header: make(http.Header)}, nil
		})}
		api := ampapi.NewClient(ampapi.Config{HTTPClient: hc, DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) { return "dev", time.Time{}, nil }})
		m, err := Open(root, ManagerOptions{HTTPClient: hc, AMPClient: api, DisableDiskKeyCache: true})
		if err != nil {
			t.Fatal(err)
		}
		defer m.Close()
		m.discovery.Wait()
		if sf == "" {
			if calls.Load() != 1 || len(m.Regions()) != 0 {
				t.Errorf("assigned unverified region %v, probes %d", m.Regions(), calls.Load())
			}
			if got := m.accounts[0].client.Region(t.Context()); got != "jp" {
				t.Errorf("region after retry %q", got)
			}
		} else if calls.Load() != 0 {
			t.Error("queried despite known profile")
		}
		if _, info, err := m.Account("jp"); err != nil || info.Region != "jp" {
			t.Errorf("failed to select recovered JP account: %v, regions %v", err, m.Regions())
		}
	}
}
