package amcore

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

func TestStoreRequestRetryCap(t *testing.T) {
	for _, tc := range []struct {
		name          string
		status, limit int
	}{
		{"429", http.StatusTooManyRequests, 0},
		{"503", http.StatusServiceUnavailable, 0},
		{"transport", 0, 0},
		{"one retry", http.StatusServiceUnavailable, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls int
				cl := newDispatchTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
					calls++
					if tc.status == 0 {
						return nil, io.ErrUnexpectedEOF
					}
					header := make(http.Header)
					if tc.status == 429 {
						header.Set("Retry-After", "7")
					}
					return &http.Response{
						StatusCode: tc.status,
						Header:     header,
						Body:       io.NopCloser(strings.NewReader("busy")),
					}, nil
				}))
				cl.retryBackoff = func(int) time.Duration { return time.Second }
				ctx := schedule.WithMaxRetries(t.Context(), tc.limit)
				start := time.Now()
				status, hdr, body, err := cl.doStoreRequest(ctx, http.MethodPost, DispatchURL, nil, nil, account.RequestOptions{})
				if calls != tc.limit+1 || time.Since(start) != time.Duration(tc.limit)*time.Second {
					t.Fatalf("calls=%d elapsed=%v", calls, time.Since(start))
				}
				if tc.status == 0 {
					if !errors.Is(err, io.ErrUnexpectedEOF) {
						t.Fatalf("transport error = %v", err)
					}
					return
				}
				if status != tc.status || err != nil || string(body) != "busy" {
					t.Fatalf("status=%d body=%q err=%v", status, body, err)
				}
				if status == 429 && (cl.storeCooldown() != 7*time.Second || hdr.Get("Retry-After") != "7") {
					t.Fatalf("cooldown=%v Retry-After=%q", cl.storeCooldown(), hdr.Get("Retry-After"))
				}
			})
		})
	}
}
