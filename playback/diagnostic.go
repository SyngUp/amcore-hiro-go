package playback

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
)

// RedactURLs hides signed media and local capability URLs in err.Error().
// The original cause is still available to errors.Is/As; do not log it.
func RedactURLs(err error) error { return errtext.Media(err) }

// HTTPFailure turns a rejected media response into an error for Diagnose.
// It preserves status and retry delay, not URLs, response text or payloads.
// The caller still owns the body.
func HTTPFailure(res *http.Response) error { return mediahttp.Failure(res) }

// Diagnostic is a credential-free classification for UI, logs and retry
// decisions. The original error stays with the caller for errors.Is/As.
type Diagnostic struct {
	Code       string
	Status     int
	Region     bool
	Retryable  bool
	RetryAfter time.Duration
}

// Diagnose classifies native account, AMP, resolver and transport errors
// without parsing error text. Unknown errors are not automatically retried.
func Diagnose(err error) Diagnostic {
	if err == nil {
		return Diagnostic{}
	}
	if errors.Is(err, context.Canceled) {
		return Diagnostic{Code: "canceled"}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return Diagnostic{Code: "timeout", Retryable: true}
	}
	if code := amcore.ErrorCategory(err); code != "" {
		return Diagnostic{Code: code, Region: errors.Is(err, amcore.ErrRegionalUnavailable)}
	}
	var re ampapi.RequestError
	var he *helperHTTPError
	var pe *Error
	var ae ampapi.PlaybackError
	var ne net.Error
	d := Diagnostic{Code: "internal"}
	if errors.As(err, &pe) {
		d.Region = pe.Region
		switch pe.Code {
		case "signIn", "setup", "unavailable", "unsupported", "internal", "quality", "rateLimited", "network", "timeout", "canceled":
			d.Code = pe.Code
		}
	}
	switch {
	case errors.Is(err, ErrQualityUnavailable), errors.Is(err, hls.ErrCodecNotFound):
		d.Code = "quality"
	case errors.Is(err, ampapi.ErrInvalidMediaUserToken):
		d.Code = "signIn"
	case errors.As(err, &ae):
		d.Code = "unavailable"
		d.Region = ae.UnavailableInRegion()
		if ae.UserTokenRejected() {
			d.Code = "signIn"
		}
	case errors.As(err, &re):
		d.Status, d.RetryAfter = re.StatusCode, re.RetryAfter
		if re.UserTokenRejected() {
			d.Code = "signIn"
		} else if re.NotFound() {
			d.Code = "unavailable"
		}
	case errors.As(err, &he):
		d.Status, d.RetryAfter = he.status, he.retryAfter
		switch he.code {
		case "signIn", "account", "engine":
			d.Code = "signIn"
		case "setup":
			d.Code = "setup"
		case "region":
			d.Code, d.Region = "unavailable", true
		case "noAudio", "noALAC", "audioLimit":
			if he.status == http.StatusNotFound && he.retryAfter == 0 {
				d.Code = "quality"
			}
		}
	case errors.As(err, &ne), errors.Is(err, io.ErrUnexpectedEOF):
		d.Code, d.Retryable = "network", true
	}
	if d.Region || d.Code == "signIn" || d.Code == "setup" || d.Code == "quality" || d.Code == "unsupported" {
		return d
	}
	switch {
	case d.Status == http.StatusTooManyRequests:
		d.Code, d.Retryable = "rateLimited", true
	case d.Status == http.StatusRequestTimeout:
		d.Code, d.Retryable = "timeout", true
	case d.Status >= 500 && d.Status < 600:
		d.Code, d.Retryable = "network", true
	}
	return d
}
