package amsdk

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/amhelper"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/cdnhttp/stream"
	"github.com/SyngUp/amcore-hiro-go/download"
	"github.com/SyngUp/amcore-hiro-go/internal/teststate"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

func testClient(t *testing.T) *Client {
	t.Helper()
	dir := t.TempDir()
	teststate.Seed(t, dir, "one", "a@example.com", "143462-1,31", "1")
	teststate.Seed(t, dir, "two", "b@example.com", "143441-1,29", "2")
	c, err := Open(Config{StateDir: dir, CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
	return c
}

func TestSessionWithWrappedDefaultTransport(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = amhelper.NewInProcessRoundTripper(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	c := testClient(t)
	s, err := c.Session(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for address, want := range map[string]int{
		s.BaseURL() + "/health":   http.StatusOK,
		"https://example.invalid": http.StatusForbidden,
	} {
		resp, err := c.HTTPClient().Get(address)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("status %d, want %d", resp.StatusCode, want)
		}
	}
}

func TestConcurrentSessionRoutingAndRevocation(t *testing.T) {
	c := testClient(t)
	var wg sync.WaitGroup
	for i := range 24 {
		id, sf := "one", "jp"
		if i%2 != 0 {
			id, sf = "two", "us"
		}
		wg.Go(func() {
			ctx := amcore.WithAccount(t.Context(), id)
			st, err := c.Resolve(ctx, playback.Request{ID: "ra.123"})
			if err != nil || !strings.HasSuffix(st.URL, "storefront="+sf) {
				t.Errorf("wrong scope for %s: %v", id, err)
				return
			}
			s, err := c.Session(ctx)
			if err != nil || st.CacheScope != s.Scope().Key() || !strings.HasPrefix(st.URL, s.BaseURL()+"/radio/") {
				t.Errorf("wrong session for %s", id)
				return
			}
			resp, err := c.HTTPClient().Get(s.BaseURL() + "/accounts")
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			if err != nil || !strings.Contains(string(b), `"id":"`+id+`"`) || strings.Count(string(b), `"id"`) != 1 {
				t.Errorf("wrong account exposed: %s", id)
			}
		})
	}
	wg.Wait()
	if len(c.sessions) != 2 {
		t.Fatalf("got %d sessions", len(c.sessions))
	}
	s, err := c.Session(amcore.WithAccount(t.Context(), "one"))
	if err != nil {
		t.Fatal(err)
	}
	if !s.Ready() {
		t.Fatal("fresh session rejected")
	}
	if err := c.Manager().RemoveAccount("one"); err != nil {
		t.Fatal(err)
	}
	if s.Ready() {
		t.Fatal("revoked session still ready")
	}
	if _, err := c.HTTPClient().Get(s.BaseURL() + "/accounts"); !errors.Is(err, ErrStaleAccount) {
		t.Fatalf("revoked URL: %v", err)
	}
	if _, err := s.Resolve(t.Context(), playback.Request{ID: "ra.123"}); !errors.Is(err, ErrStaleAccount) {
		t.Fatalf("cached plan after removal: %v", err)
	}
}

func TestClosedSessionAndClientLifetimes(t *testing.T) {
	c := testClient(t)
	borrower, err := Open(Config{Manager: c.Manager()})
	if err != nil {
		t.Fatal(err)
	}
	s, err := borrower.Session(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := borrower.Session(t.Context())
	if err != nil || s.Ready() || !after.Ready() || s.BaseURL() == after.BaseURL() {
		t.Fatal("did not replace closed session")
	}
	if err := borrower.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := after.Resolve(t.Context(), playback.Request{ID: "ra.1"}); !errors.Is(err, ErrClosed) {
		t.Fatalf("resolve after close: %v", err)
	}
	if _, err := borrower.Session(t.Context()); !errors.Is(err, ErrClosed) {
		t.Fatalf("session after close: %v", err)
	}
	if _, err := c.Session(t.Context()); err != nil {
		t.Fatalf("owner: %v", err)
	}
}

func TestRemovalCancelsExistingWorkBeforeAnotherResolve(t *testing.T) {
	c := testClient(t)
	s, err := c.Session(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := s.operation(t.Context())
	defer cancel()
	if err := c.Manager().RemoveAccount(s.Scope().AccountID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Done():
	default:
		t.Fatal("buffered work can outlive a removed login")
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("active operation did not stop")
	}
	if _, err := s.Resolve(t.Context(), playback.Request{ID: "ra.1"}); !errors.Is(err, ErrStaleAccount) {
		t.Fatalf("removed login: %v", err)
	}
}

type testHost struct{ rt http.RoundTripper }

func (h testHost) Base() string                                      { return "http://" + amhelper.InProcessHost + "/test" }
func (h testHost) WrapTransport(http.RoundTripper) http.RoundTripper { return h.rt }
func (h testHost) Close() error                                      { return nil }

func sessionWithHandler(t *testing.T, handler http.HandlerFunc) *Session {
	t.Helper()
	s, err := NewSession(SessionConfig{Playback: playback.Config{MediaUserToken: func(context.Context, bool) (string, error) { return "test", nil }}, Start: func(amhelper.Config) (Host, error) { return testHost{amhelper.NewInProcessRoundTripper(handler)}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func TestSessionCloseInterruptsActiveBodies(t *testing.T) {
	s := sessionWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		<-r.Context().Done()
	})
	resp, err := s.HTTPClient().Get(s.BaseURL() + "/song")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = io.ReadAll(resp.Body); !errors.Is(err, context.Canceled) {
		t.Fatalf("active response survived close: %v", err)
	}
}

func TestSessionDownloadUsesItsResolverAndTransport(t *testing.T) {
	s := sessionWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/test/prepare/1":
			io.WriteString(w, `{"bitRate":256000}`)
		case "/test/song/1.m4a":
			io.WriteString(w, "sample")
		default:
			http.NotFound(w, r)
		}
	})
	res, err := s.Download(t.Context(), playback.Request{ID: "1"}, download.File{Path: filepath.Join(t.TempDir(), "a.m4a")})
	if err != nil || res.Bytes != 6 || res.Selection.ActualQuality != "high" {
		t.Fatalf("%+v %v", res, err)
	}
}

// Simulate a replacement login after selection but before binding. Neither a
// cache namespace nor a helper may be created using the previous storefront.
func TestClientRejectsChangedStorefrontDuringBind(t *testing.T) {
	c := testClient(t)
	wrong := playback.Scope{AccountID: "one", Storefront: "us"}
	if s, err := c.openNativeSession(wrong); s != nil || !errors.Is(err, ErrStaleAccount) {
		t.Fatalf("bound mismatched scope: %v", err)
	}
	ctx := amcore.WithAccount(t.Context(), "one")
	s, err := c.Session(ctx)
	if err != nil || s.Scope().Storefront != "jp" || !s.Ready() {
		t.Fatalf("valid binding: %v", err)
	}
	if err := c.Manager().SetDefault("two"); err != nil {
		t.Fatal(err)
	}
	bound, err := s.native.Info()
	if err != nil || bound.ID != "one" || bound.Region != "jp" {
		t.Fatalf("binding followed the default: %v", err)
	}
}

type stubIndexedBody struct {
	io.ReadCloser
	index *stream.Index
}

func (b *stubIndexedBody) PlaybackIndex() *stream.Index { return b.index }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSessionTransportPreservesPlaybackIndex(t *testing.T) {
	t.Parallel()
	want := &stream.Index{}
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body io.ReadCloser = io.NopCloser(strings.NewReader("ok"))
		if strings.HasSuffix(r.URL.Path, "/indexed") {
			body = &stubIndexedBody{ReadCloser: body, index: want}
		}
		return &http.Response{StatusCode: http.StatusOK, Body: body, Request: r}, nil
	})
	s, err := NewSession(SessionConfig{
		Playback: playback.Config{MediaUserToken: func(context.Context, bool) (string, error) { return "test", nil }},
		Start:    func(amhelper.Config) (Host, error) { return testHost{rt}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	res, err := s.HTTPClient().Get(s.BaseURL() + "/indexed")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	indexed, ok := res.Body.(interface{ PlaybackIndex() *stream.Index })
	if !ok || indexed.PlaybackIndex() != want {
		t.Fatalf("indexed response lost PlaybackIndex: ok=%v got=%p want=%p", ok, func() *stream.Index {
			if ok {
				return indexed.PlaybackIndex()
			}
			return nil
		}(), want)
	}

	plain, err := s.HTTPClient().Get(s.BaseURL() + "/plain")
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Body.Close()
	if p, ok := plain.Body.(interface{ PlaybackIndex() *stream.Index }); ok && p.PlaybackIndex() != nil {
		t.Fatalf("plain response unexpectedly exposed PlaybackIndex %p", p.PlaybackIndex())
	}
}

type blockingHost struct {
	base    string
	rt      http.RoundTripper
	onClose func() error
}

func (h *blockingHost) Base() string                                      { return h.base }
func (h *blockingHost) WrapTransport(http.RoundTripper) http.RoundTripper { return h.rt }
func (h *blockingHost) Close() error {
	if h.onClose != nil {
		return h.onClose()
	}
	return nil
}

func TestSessionCleansUpOrphanedSessionAfterStorefrontDiscovery(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// Unknown storefront ID so Manager starts with Region=="" and runs async storefront discovery.
	teststate.Seed(t, dir, "one", "a@example.com", "999999", "1")
	sessPath := filepath.Join(dir, "accounts", "one", "session.json")
	sess, err := account.LoadStoreSession(sessPath)
	if err != nil {
		t.Fatal(err)
	}
	sess.MediaUserToken = "tok-storefront-discovery"
	sess.MediaUserTokenAcquiredAt = float64(time.Now().Unix())
	if err := account.SaveRunSession(sessPath, sess); err != nil {
		t.Fatal(err)
	}

	releaseDiscovery := make(chan struct{})
	var closeOnce sync.Once
	unlockDiscovery := func() { closeOnce.Do(func() { close(releaseDiscovery) }) }
	t.Cleanup(unlockDiscovery)

	discoveryStarted := make(chan struct{})
	var startedOnce sync.Once
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1/me/storefront" {
			startedOnce.Do(func() { close(discoveryStarted) })
			select {
			case <-releaseDiscovery:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"jp"}]}`)),
				Request:    r,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    r,
		}, nil
	})

	hc := &http.Client{Transport: rt}
	api := ampapi.NewClient(ampapi.Config{
		HTTPClient: hc,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev", time.Now().Add(time.Hour), nil
		},
	})
	c, err := Open(Config{
		StateDir: dir,
		CacheDir: t.TempDir(),
		ManagerOptions: amcore.ManagerOptions{
			DisableDiskKeyCache: true,
			HTTPClient:          hc,
			AMPClient:           api,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		unlockDiscovery()
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	}()

	// Before discovery finishes, opening a session creates one with Storefront=="".
	ctx := amcore.WithAccount(t.Context(), "one")
	s1, err := c.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s1.Scope().AccountID != "one" || s1.Scope().Storefront != "" {
		t.Fatalf("initial scope = %+v, want AccountID=one Storefront=''", s1.Scope())
	}

	// Verify also that closing an orphaned session happens outside c.mu by
	// inserting an additional stale session for account "one" whose host.Close
	// acquires c.mu.
	var closedOutsideLock atomic.Bool
	probeScope := playback.Scope{AccountID: "one", Storefront: "us"}
	probeSession, err := NewSession(SessionConfig{
		Playback: playback.Config{
			Scope:          probeScope,
			MediaUserToken: FixedToken("tok"),
		},
		Start: func(amhelper.Config) (Host, error) {
			return &blockingHost{
				base: "http://" + amhelper.InProcessHost + "/probe-old",
				rt:   amhelper.NewInProcessRoundTripper(http.NotFoundHandler()),
				onClose: func() error {
					c.mu.Lock()
					c.mu.Unlock()
					closedOutsideLock.Store(true)
					return nil
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.sessions[probeScope.Key()] = probeSession
	c.mu.Unlock()

	select {
	case <-discoveryStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("async storefront discovery did not start")
	}
	unlockDiscovery()

	deadline := time.Now().Add(5 * time.Second)
	for {
		accts := c.Manager().Accounts()
		if len(accts) == 1 && accts[0].Region == "jp" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("storefront discovery did not publish jp: %+v", accts)
		}
		time.Sleep(10 * time.Millisecond)
	}

	s2, err := c.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s2.Scope().AccountID != "one" || s2.Scope().Storefront != "jp" {
		t.Fatalf("discovered scope = %+v, want AccountID=one Storefront=jp", s2.Scope())
	}
	if s1.Ready() || probeSession.Ready() {
		t.Fatalf("orphaned sessions were not closed: s1.Ready=%v probe.Ready=%v", s1.Ready(), probeSession.Ready())
	}
	if !closedOutsideLock.Load() {
		t.Fatal("stale session was not closed outside Client.mu")
	}
	c.mu.Lock()
	sessionCount := len(c.sessions)
	c.mu.Unlock()
	if sessionCount != 1 {
		t.Fatalf("len(c.sessions) = %d, want 1", sessionCount)
	}
	if _, err := c.HTTPClient().Get(s1.BaseURL() + "/health"); !errors.Is(err, ErrStaleAccount) {
		t.Fatalf("orphaned session URL err = %v, want ErrStaleAccount", err)
	}
	resp, err := c.HTTPClient().Get(s2.BaseURL() + "/health")
	if err != nil {
		t.Fatalf("new session health: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("new session status = %d, want 200", resp.StatusCode)
	}
}

func TestClientCloseUnlocksDuringIOAndCoalescesConcurrentClosers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	teststate.Seed(t, dir, "one", "a@example.com", "143462-1,31", "1")
	c, err := Open(Config{StateDir: dir, CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	enteredClose := make(chan struct{})
	releaseClose := make(chan struct{})
	sentinel := errors.New("host close failed")
	scope := playback.Scope{AccountID: "one", Storefront: "jp"}
	blockingSession, err := NewSession(SessionConfig{
		Playback: playback.Config{
			Scope:          scope,
			MediaUserToken: FixedToken("tok"),
		},
		Start: func(amhelper.Config) (Host, error) {
			return &blockingHost{
				base: "http://" + amhelper.InProcessHost + "/blocking",
				rt:   amhelper.NewInProcessRoundTripper(http.NotFoundHandler()),
				onClose: func() error {
					close(enteredClose)
					<-releaseClose
					return sentinel
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.sessions[scope.Key()] = blockingSession
	c.mu.Unlock()

	errCh1 := make(chan error, 1)
	go func() { errCh1 <- c.Close() }()

	select {
	case <-enteredClose:
	case <-time.After(5 * time.Second):
		t.Fatal("Client.Close did not enter session host Close")
	}

	// While Close is blocked on host I/O, c.mu must NOT be held: Session and route
	// must fail immediately with ErrClosed without blocking.
	if _, err := c.Session(t.Context()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Session during Close err = %v, want ErrClosed", err)
	}
	if _, err := c.HTTPClient().Get(blockingSession.BaseURL() + "/health"); !errors.Is(err, ErrClosed) {
		t.Fatalf("HTTPClient.Get during Close err = %v, want ErrClosed", err)
	}

	// Second concurrent Close must wait for the first to finish and get the same error.
	errCh2 := make(chan error, 1)
	go func() { errCh2 <- c.Close() }()
	select {
	case err := <-errCh2:
		t.Fatalf("second Close returned early with %v before first finished", err)
	case <-time.After(30 * time.Millisecond):
	}

	close(releaseClose)

	err1 := <-errCh1
	err2 := <-errCh2
	if !errors.Is(err1, sentinel) || !errors.Is(err2, sentinel) {
		t.Fatalf("concurrent Close errors = (%v, %v), want sentinel %v", err1, err2, sentinel)
	}
	if err1.Error() != err2.Error() {
		t.Fatalf("concurrent Close errors differ: %q vs %q", err1.Error(), err2.Error())
	}
	// Subsequent Close returns the same error without blocking.
	if err3 := c.Close(); !errors.Is(err3, sentinel) {
		t.Fatalf("subsequent Close err = %v, want sentinel", err3)
	}
}
