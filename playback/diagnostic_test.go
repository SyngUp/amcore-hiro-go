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
		{amcore.ErrNoAccount, Diagnostic{Code: DiagSignIn}},
		{amcore.ErrSubscriptionInactive, Diagnostic{Code: DiagSetup}},
		{amcore.ErrCredentialLocked, Diagnostic{Code: DiagSetup}},
		{amcore.ErrCredentialCorrupt, Diagnostic{Code: DiagSetup}},
		{amcore.ErrRegionalUnavailable, Diagnostic{Code: DiagUnavailable, Region: true}},
		{context.Canceled, Diagnostic{Code: DiagCanceled}},
		{context.DeadlineExceeded, Diagnostic{Code: DiagTimeout, Retryable: true}},
		{ErrQualityUnavailable, Diagnostic{Code: DiagQuality}},
		{&Error{Code: DiagUnsupported}, Diagnostic{Code: DiagUnsupported}},
		{ampapi.RequestError{StatusCode: 429, Body: "private", RetryAfter: 3 * time.Second}, Diagnostic{Code: DiagRateLimited, Retryable: true, Status: 429, RetryAfter: 3 * time.Second}},
		{&Error{Code: DiagUnavailable, Err: &ampapi.RequestError{StatusCode: 503}}, Diagnostic{Code: DiagNetwork, Status: 503, Retryable: true}},
		{&Error{Code: "private", Op: "private", Message: "private"}, Diagnostic{Code: DiagInternal}},
	} {
		if got := Diagnose(fmt.Errorf("wrapped: %w", tc.err)); got != tc.want {
			t.Fatalf("got %+v want %+v", got, tc.want)
		}
	}

	// Verify exported constant wire values remain verbatim.
	if DiagSignIn != "signIn" || DiagSetup != "setup" || DiagUnavailable != "unavailable" ||
		DiagUnsupported != "unsupported" || DiagQuality != "quality" || DiagRateLimited != "rateLimited" ||
		DiagNetwork != "network" || DiagTimeout != "timeout" || DiagCanceled != "canceled" || DiagInternal != "internal" {
		t.Fatal("diagnostic code constant mismatch")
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
