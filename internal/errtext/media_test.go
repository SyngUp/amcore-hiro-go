package errtext

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func TestRedactCapabilitiesPreservesCause(t *testing.T) {
	source := &url.Error{Op: "Get", URL: "https://redacted.example/private/opaque?token=secret", Err: context.DeadlineExceeded}
	err := Media(fmt.Errorf("range 10-20: %w, helper http://localhost/secret/path key skd://secret tail", source))
	var parsed *url.Error
	if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &parsed) || parsed != source {
		t.Fatal("lost structured cause")
	}
	if got := err.Error(); strings.Contains(got, "secret") || strings.Contains(got, "opaque") || strings.Count(got, "<URL>") != 3 || !strings.HasPrefix(got, "range 10-20:") || !strings.HasSuffix(got, " tail") {
		t.Fatal("wrong URL masking")
	}
	if Media(nil) != nil || Media(context.Canceled) != context.Canceled {
		t.Fatal("changed unrelated cause")
	}
}
