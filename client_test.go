package amcore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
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

func TestSongLyricsPreservesRefreshSessionExpiredError(t *testing.T) {
	t.Parallel()
	c := restoredTokenClient(t, time.Now())
	c.session.Storefront = "143441"
	c.store.Profile().Storefront = "143441"
	c.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("store refresh: %w", ErrSessionExpired)
	})
	c.amp = ampapi.NewClient(ampapi.Config{
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Status:     "403 Forbidden",
				Request:    r,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})},
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev", time.Now().Add(time.Hour), nil
		},
	})

	_, err := c.SongLyrics(t.Context(), "123456", LyricsOptions{})
	if !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("SongLyrics err = %v, want wrapped ErrSessionExpired", err)
	}
	if !ampapi.IsUserTokenRejected(err) {
		t.Fatalf("SongLyrics err = %v, want wrapped 403 rejection", err)
	}
}

func TestStoreCooldownPrecedesPermitHandoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		entered, respond := make(chan struct{}), make(chan struct{})
		var calls int
		cl := newDispatchTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			status := http.StatusOK
			if calls == 1 {
				close(entered)
				<-respond
				status = http.StatusTooManyRequests
			}
			return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
		}))
		cl.storeGate = ampapi.NewRequestGate(1, 10, 10)
		cl.retryDelay = func(http.Header) time.Duration {
			time.Sleep(25 * time.Millisecond)
			return time.Second
		}
		ctx := schedule.WithMaxRetries(t.Context(), 0)
		start := time.Now()
		done := make(chan time.Duration, 2)
		run := func() {
			_, _, _, err := cl.doStoreRequest(ctx, http.MethodPost, DispatchURL, nil, nil, account.RequestOptions{})
			if err != nil {
				t.Error(err)
			}
			done <- time.Since(start)
		}
		go run()
		<-entered
		go run()
		synctest.Wait()
		close(respond)
		<-done
		if elapsed := <-done; elapsed != 1025*time.Millisecond || calls != 2 || cl.storeGate.InFlight() != 0 {
			t.Fatalf("elapsed=%v calls=%d in flight=%d", elapsed, calls, cl.storeGate.InFlight())
		}
	})
}
