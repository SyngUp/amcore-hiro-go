package amhelper

import (
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

// In-process clients can retain Retry-After even after receiving media bytes.
func TestCooldownAfterStreamingHeaders(t *testing.T) {
	c := &http.Client{Transport: NewInProcessRoundTripper(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "prefix")
		abortStream(w, ampapi.RequestError{StatusCode: 429, RetryAfter: time.Minute})
	}))}
	res, err := c.Get("http://" + InProcessHost + "/song")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	var e ampapi.RequestError
	if string(b) != "prefix" || !errors.As(err, &e) || e.StatusCode != 429 || e.RetryAfter != time.Minute {
		t.Fatalf("body %q: %v", b, err)
	}
}
