package amsdk

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/amhelper"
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
