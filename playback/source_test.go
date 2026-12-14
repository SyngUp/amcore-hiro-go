package playback

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/amhelper"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

type manifestEngine struct {
	amhelper.FairPlayEngine
	master              string
	dispatchErr, webErr error
	calls               atomic.Int32
}

func (e *manifestEngine) M3U8(context.Context, string) (string, error) {
	e.calls.Add(1)
	return e.master, e.dispatchErr
}

func (e *manifestEngine) WebPlaybackVariants(context.Context, string) ([]hls.AudioVariant, error) {
	return nil, e.webErr
}

func TestHelperNegativeCacheRequiresConfirmedAbsence(t *testing.T) {
	const base = "https://aod.itunes.apple.com/"
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing":
			io.WriteString(w, makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-stereo-256"`, "unavailable"))
		case "/invalid":
			io.WriteString(w, "invalid master")
		case "/media":
			io.WriteString(w, makeMasterPlaylist(`#EXT-X-STREAM-INF:AUDIO="audio-alac-stereo-48000-24"`, "expired"))
		case "/expired":
			w.WriteHeader(403)
		default:
			w.WriteHeader(503)
		}
	}))
	defer cdn.Close()
	noHLS := fairplay.ErrNoHLSPlaylist
	for _, tc := range []struct {
		name, catalog, device string
		dispatchErr, webErr   error
		missing               bool
	}{
		{"parsed master", "", "missing", nil, nil, true},
		{"confirmed empty legacy list", "", "", noHLS, nil, true},
		{"empty device URL", "", "", nil, nil, false},
		{"catalog 503 then no HLS", "busy", "", noHLS, nil, false},
		{"catalog 503 then missing codec", "busy", "missing", nil, nil, false},
		{"expired media then no HLS", "media", "", noHLS, nil, false},
		{"invalid master", "", "invalid", nil, nil, false},
		{"timeout", "", "", context.DeadlineExceeded, nil, false},
		{"disconnect", "", "", io.ErrUnexpectedEOF, nil, false},
		{"rate limited", "", "", ampapi.RequestError{StatusCode: 429}, nil, false},
		{"engine codec error", "", "", hls.ErrCodecNotFound, nil, false},
		{"web auth failure", "", "", noHLS, ampapi.ErrInvalidMediaUserToken, false},
		{"web outage", "", "", noHLS, ampapi.RequestError{StatusCode: 503}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &manifestEngine{dispatchErr: tc.dispatchErr, webErr: tc.webErr}
			if tc.device != "" {
				e.master = base + tc.device
			}
			s, err := amhelper.StartInProcess(amhelper.Config{Engine: e, Apple: cdn.URL})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			cfg := Config{CacheDir: t.TempDir(), HTTPClient: &http.Client{Transport: s.RoundTripper()},
				HelperBase: func(ctx context.Context) (string, error) {
					if schedule.EffectiveMaxRetries(ctx, 2) != 0 {
						t.Error("missing resolver retry cap")
					}
					return s.BaseURL(), nil
				},
				MediaUserToken: func(context.Context, bool) (string, error) { return "", errors.New("unexpected token lookup") },
			}
			r, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			req := Request{ID: "42", Quality: "lossless", Ahead: true}
			if tc.catalog != "" {
				req.Hints = AudioHints{MasterKnown: true, MasterURL: base + tc.catalog}
			}
			if err := r.Warm(t.Context(), req); err == nil {
				t.Fatal("unexpected successful warm")
			}
			if !tc.missing && e.calls.Load() != 1 {
				t.Fatalf("dispatches=%d", e.calls.Load())
			}
			if r.noAudioKnown("42", "lossless") != tc.missing || r.CacheError() != nil {
				t.Fatalf("cache=%v error=%v", r.state.NoAudio, r.CacheError())
			}
			r.Close()
			reopened, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if reopened.noAudioKnown("42", "lossless") != tc.missing || !tc.missing && len(reopened.state.NoAudio) != 0 {
				t.Fatalf("persistent misses=%v", reopened.state.NoAudio)
			}
		})
	}
}

func TestResolverRejectsMisleadingHelperErrors(t *testing.T) {
	for _, tc := range []struct {
		status     int
		code       string
		retryAfter string
		missing    bool
	}{
		{404, "noALAC", "", true}, {404, "noAudio", "10", false}, {429, "noAudio", "", false},
		{503, "noALAC", "", false}, {502, "noAudio", "", false}, {401, "noAudio", "", false},
	} {
		t.Run(fmt.Sprintf("%d/%s", tc.status, tc.code), func(t *testing.T) {
			r, srv := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"code":%q}`, tc.code)
			}, nil)
			defer srv.Close()
			defer r.Close()
			_, err := r.Resolve(t.Context(), Request{ID: "42", Quality: "lossless"})
			if err == nil || r.noAudioKnown("42", "lossless") != tc.missing {
				t.Fatalf("err=%v cache=%v", err, r.state.NoAudio)
			}
		})
	}
}
