package playback

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

func TestMediaFailureCanCrossModuleBoundary(t *testing.T) {
	cause := HTTPFailure(&http.Response{StatusCode: 429, Status: "429 private", Header: http.Header{"Retry-After": {"12"}}})
	err := RedactURLs(fmt.Errorf("fetch https://example.org/private: %w", cause))
	if strings.Contains(err.Error(), "private") || !errors.Is(err, cause) {
		t.Fatal("unexpected redaction or error chain")
	}
	if got := Diagnose(err); got.Status != 429 || got.RetryAfter != 12*time.Second {
		t.Fatalf("diagnosis %+v", got)
	}
}

func TestDiagnosePreservesCausesWithoutPayloads(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want Diagnostic
	}{
		{amcore.ErrNoAccount, Diagnostic{Code: "signIn"}},
		{amcore.ErrSubscriptionInactive, Diagnostic{Code: "setup"}},
		{amcore.ErrRegionalUnavailable, Diagnostic{Code: "unavailable", Region: true}},
		{context.Canceled, Diagnostic{Code: "canceled"}},
		{ampapi.RequestError{StatusCode: 429, Body: "private", RetryAfter: 3 * time.Second}, Diagnostic{Code: "rateLimited", Retryable: true, Status: 429, RetryAfter: 3 * time.Second}},
		{&Error{Code: "unavailable", Err: &ampapi.RequestError{StatusCode: 503}}, Diagnostic{Code: "network", Status: 503, Retryable: true}},
		{&Error{Code: "private", Op: "private", Message: "private"}, Diagnostic{Code: "internal"}},
	} {
		if got := Diagnose(fmt.Errorf("wrapped: %w", tc.err)); got != tc.want {
			t.Fatalf("got %+v want %+v", got, tc.want)
		}
	}
}

func TestRegionFailureStopsFallback(t *testing.T) {
	var rec captured
	r, ts := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		rec.note(req)
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"code":"region"}`)
	}, nil)
	defer ts.Close()
	_, err := r.Resolve(t.Context(), Request{ID: "1", Quality: "high"})
	if !InRegionError(err) || len(rec.all()) != 1 || !Diagnose(err).Region {
		t.Fatalf("got %v after %v", err, rec.all())
	}
}
