package ampapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type trackingBody struct {
	io.Reader
	closed atomic.Bool
}

func (b *trackingBody) Close() error {
	b.closed.Store(true)
	return nil
}

type edgeRoundTripFunc func(*http.Request) (*http.Response, error)

func (f edgeRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newEdgeTestClient(t *testing.T, primary, edge string, devFn DeveloperTokenProvider) *Client {
	t.Helper()
	if devFn == nil {
		devFn = func(context.Context, bool) (string, time.Time, error) {
			return "dev-jwt", time.Now().Add(time.Hour), nil
		}
	}
	return NewClient(Config{
		APIBase:                primary,
		EdgeAPIBase:            edge,
		AllowInsecureHTTP:      true,
		DeveloperTokenProvider: devFn,
		RetryDelay:             func(http.Header) time.Duration { return 20 * time.Millisecond },
	})
}

func TestEdgeRoutingMatrix(t *testing.T) {
	t.Parallel()

	var primaryHits, edgeHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"host":"primary"}`)
	}))
	defer primary.Close()
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		edgeHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"host":"edge"}`)
	}))
	defer edge.Close()

	client := newEdgeTestClient(t, primary.URL, edge.URL, nil)

	cases := []struct {
		name     string
		opts     RequestOptions
		wantEdge bool
	}{
		{"catalog song", RequestOptions{PathOrURL: "/v1/catalog/jp/songs/1"}, true},
		{"catalog album", RequestOptions{PathOrURL: "/v1/catalog/jp/albums/2"}, true},
		{"catalog charts", RequestOptions{PathOrURL: "/v1/catalog/jp/charts"}, true},
		{"search hints", RequestOptions{PathOrURL: "/v1/catalog/jp/search/hints"}, true},
		{"search suggestions", RequestOptions{PathOrURL: "/v1/catalog/jp/search/suggestions"}, true},
		{"editorial groupings", RequestOptions{PathOrURL: "/v1/editorial/jp/groupings"}, true},
		{"public recommendations", RequestOptions{PathOrURL: "/v1/recommendations/jp"}, true},
		{"storefronts", RequestOptions{PathOrURL: "/v1/storefronts/jp"}, true},
		{"absolute primary catalog url", RequestOptions{PathOrURL: primary.URL + "/v1/catalog/jp/songs/9"}, true},
		{"head catalog song", RequestOptions{Method: http.MethodHead, PathOrURL: "/v1/catalog/jp/songs/1"}, true},
		{"exact search stays primary", RequestOptions{PathOrURL: "/v1/catalog/jp/search"}, false},
		{"exact search trailing slash stays primary", RequestOptions{PathOrURL: "/v1/catalog/jp/search/"}, false},
		{"lyrics stays primary", RequestOptions{PathOrURL: "/v1/catalog/jp/songs/1/lyrics"}, false},
		{"syllable lyrics stays primary", RequestOptions{PathOrURL: "/v1/catalog/jp/songs/1/syllable-lyrics"}, false},
		{"catalog with user token stays primary", RequestOptions{PathOrURL: "/v1/catalog/jp/songs/1", MediaUserToken: "user-token-0123456789"}, false},
		{"me storefront stays primary", RequestOptions{PathOrURL: "/v1/me/storefront"}, false},
		{"me library stays primary", RequestOptions{PathOrURL: "/v1/me/library/songs"}, false},
		{"me recommendations stays primary", RequestOptions{PathOrURL: "/v1/me/recommendations"}, false},
		{"play assets stays primary", RequestOptions{PathOrURL: "/v1/play/assets"}, false},
		{"post stays primary", RequestOptions{Method: http.MethodPost, PathOrURL: "/v1/catalog/jp/songs/1"}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pBefore, eBefore := primaryHits.Load(), edgeHits.Load()
			_, _, err := client.DoRaw(t.Context(), tc.opts)
			if err != nil {
				t.Fatalf("DoRaw failed: %v", err)
			}
			gotPrimary := primaryHits.Load() - pBefore
			gotEdge := edgeHits.Load() - eBefore
			if tc.wantEdge && (gotEdge != 1 || gotPrimary != 0) {
				t.Fatalf("hits primary=%d edge=%d, want edge=1 primary=0", gotPrimary, gotEdge)
			}
			if !tc.wantEdge && (gotPrimary != 1 || gotEdge != 0) {
				t.Fatalf("hits primary=%d edge=%d, want primary=1 edge=0", gotPrimary, gotEdge)
			}
		})
	}

	t.Run("disabled for custom APIBase when EdgeAPIBase empty", func(t *testing.T) {
		plain := newEdgeTestClient(t, primary.URL, "", nil)
		pBefore, eBefore := primaryHits.Load(), edgeHits.Load()
		if _, _, err := plain.DoRaw(t.Context(), RequestOptions{PathOrURL: "/v1/catalog/jp/songs/1"}); err != nil {
			t.Fatalf("DoRaw failed: %v", err)
		}
		if primaryHits.Load()-pBefore != 1 || edgeHits.Load()-eBefore != 0 {
			t.Fatalf("expected primary-only when custom APIBase has empty EdgeAPIBase")
		}
	})

	t.Run("default enabled for DefaultAPIBase and disabled by DisableEdge", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cfg  Config
			want string
		}{
			{"empty APIBase", Config{}, DefaultEdgeAPIBase},
			{"explicit DefaultAPIBase", Config{APIBase: DefaultAPIBase}, DefaultEdgeAPIBase},
			{"DisableEdge true", Config{DisableEdge: true}, ""},
			{"explicit DefaultAPIBase with DisableEdge", Config{APIBase: DefaultAPIBase, DisableEdge: true}, ""},
			{"custom APIBase", Config{APIBase: primary.URL}, ""},
		} {
			if got := NewClient(tc.cfg).EdgeAPIBase(); got != tc.want {
				t.Errorf("%s: EdgeAPIBase() = %q, want %q", tc.name, got, tc.want)
			}
		}
	})
}

func TestEdgeFallbackOnFailure(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		edgeStatus     int
		edgeBody       string
		wantPrimaryHit int32
	}{
		{"503 falls back", http.StatusServiceUnavailable, `{}`, 1},
		{"429 falls back without stalling", http.StatusTooManyRequests, `{}`, 1},
		{"400 falls back", http.StatusBadRequest, `{}`, 1},
		{"403 falls back", http.StatusForbidden, `{}`, 1},
		{"401 unchanged dev token falls back", http.StatusUnauthorized, `{}`, 1},
		{"gateway 404 falls back", http.StatusNotFound, `{"message":"no Route matched with those values"}`, 1},
		{"normal catalog 404 does not fall back", http.StatusNotFound, `{"errors":[{"status":"404","title":"Resource Not Found"}]}`, 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var pHits, eHits atomic.Int32
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				pHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":[]}`)
			}))
			defer primary.Close()
			edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				eHits.Add(1)
				w.WriteHeader(tc.edgeStatus)
				_, _ = io.WriteString(w, tc.edgeBody)
			}))
			defer edge.Close()

			client := newEdgeTestClient(t, primary.URL, edge.URL, nil)
			_, _, err := client.DoRaw(t.Context(), RequestOptions{PathOrURL: "/v1/catalog/jp/songs/1"})
			if tc.wantPrimaryHit == 1 && err != nil {
				t.Fatalf("expected fallback success, got %v", err)
			}
			if tc.wantPrimaryHit == 0 && !IsNotFound(err) {
				t.Fatalf("expected 404 error without fallback, got %v", err)
			}
			if eHits.Load() != 1 || pHits.Load() != tc.wantPrimaryHit {
				t.Fatalf("hits edge=%d primary=%d, want edge=1 primary=%d", eHits.Load(), pHits.Load(), tc.wantPrimaryHit)
			}
		})
	}
}

func TestEdgeFallbackOnTransportErrorAndCooldown(t *testing.T) {
	t.Parallel()

	var pHits, eHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	defer primary.Close()

	// Closed listener produces an immediate transport error.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	client := newEdgeTestClient(t, primary.URL, deadURL, nil)
	if _, _, err := client.DoRaw(t.Context(), RequestOptions{PathOrURL: "/v1/catalog/jp/songs/1"}); err != nil {
		t.Fatalf("transport fallback failed: %v", err)
	}
	if pHits.Load() != 1 {
		t.Fatalf("primary hits = %d, want 1", pHits.Load())
	}

	// Canceled context must not fall back after edge error.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := client.DoRaw(ctx, RequestOptions{PathOrURL: "/v1/catalog/jp/songs/1"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if pHits.Load() != 1 {
		t.Fatalf("canceled request should not fall back, primary hits = %d", pHits.Load())
	}

	// 429 on edge sets a short cooldown so the next request skips edge directly.
	edge429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		eHits.Add(1)
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer edge429.Close()

	cdClient := newEdgeTestClient(t, primary.URL, edge429.URL, nil)
	pHits.Store(0)
	if _, _, err := cdClient.DoRaw(t.Context(), RequestOptions{PathOrURL: "/v1/catalog/jp/songs/1"}); err != nil {
		t.Fatalf("first 429 fallback failed: %v", err)
	}
	if _, _, err := cdClient.DoRaw(t.Context(), RequestOptions{PathOrURL: "/v1/catalog/jp/songs/2"}); err != nil {
		t.Fatalf("second request during edge cooldown failed: %v", err)
	}
	if eHits.Load() != 1 || pHits.Load() != 2 {
		t.Fatalf("hits edge=%d primary=%d, want edge=1 primary=2 during cooldown", eHits.Load(), pHits.Load())
	}
}

func TestEdgeClosesOriginalBodyOnNonFallback404(t *testing.T) {
	t.Parallel()

	body := &trackingBody{Reader: strings.NewReader(`{"errors":[{"status":"404"}]}`)}
	client := NewClient(Config{
		APIBase:     DefaultAPIBase,
		EdgeAPIBase: DefaultEdgeAPIBase,
		HTTPClient: &http.Client{
			Transport: edgeRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "amp-api-edge.music.apple.com" {
					t.Errorf("unexpected fallback host %s for normal 404", r.URL.Host)
				}
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Status:     "404 Not Found",
					Header:     make(http.Header),
					Body:       body,
					Request:    r,
				}, nil
			}),
		},
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev-jwt", time.Now().Add(time.Hour), nil
		},
	})
	if _, _, err := client.DoRaw(t.Context(), RequestOptions{PathOrURL: "/v1/catalog/us/songs/1"}); !IsNotFound(err) {
		t.Fatalf("expected 404, got %v", err)
	}
	if !body.closed.Load() {
		t.Fatal("original edge response body was not closed before replacing resp.Body")
	}
}
