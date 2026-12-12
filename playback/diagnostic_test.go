package playback

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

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
