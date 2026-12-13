package amsdk

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/amhelper"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

type throttledEngine struct {
	amhelper.FairPlayEngine
	url string
}

func (e throttledEngine) M3U8(context.Context, string) (string, error) { return e.url, nil }
func (throttledEngine) Ready() bool                                    { return true }

func TestCDNCooldownSurvivesHelperAndTierFallback(t *testing.T) {
	for _, status := range []int{429, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(status)
			}))
			defer srv.Close()
			s, err := NewSession(SessionConfig{Helper: amhelper.Config{Engine: throttledEngine{url: srv.URL}}})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			_, err = s.Resolve(t.Context(), playback.Request{ID: "42", Quality: "high"})
			d := playback.Diagnose(err)
			if calls.Load() != 1 || d.Status != status || d.RetryAfter != time.Minute || !d.Retryable || status == 429 && d.Code != "rateLimited" {
				t.Fatalf("calls=%d, diagnostic=%+v", calls.Load(), d)
			}
		})
	}
}
