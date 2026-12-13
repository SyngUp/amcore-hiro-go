package playback

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/internal/tokenctx"
)

const aacBitRate = 256000

func (r *Resolver) userToken(ctx context.Context, refresh bool) (string, error) {
	tok, err := r.mediaUserToken(ctx, refresh)
	if err != nil {
		return "", wrapError("media user token", err)
	}
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return "", errorf("media user token", "signIn", nil, "sign in first")
	}
	return tok, nil
}

// withUserRetry runs call with the current media-user-token, replacing it once
// when Apple says the token itself was refused.
func (r *Resolver) withUserRetry(ctx context.Context, call func(string) error) error {
	tok, err := r.userToken(ctx, false)
	if err != nil {
		return err
	}
	err = call(tok)
	if !tokenRefused(err) {
		return err
	}
	fresh, ferr := r.userToken(tokenctx.WithRejection(ctx, tok), true)
	if ferr != nil || fresh == "" || fresh == tok {
		return err
	}
	return call(fresh)
}

func tokenRefused(err error) bool {
	var pe ampapi.PlaybackError
	if errors.As(err, &pe) && pe.UserTokenRejected() {
		return true
	}
	var re ampapi.RequestError
	return errors.As(err, &re) && (re.StatusCode == http.StatusUnauthorized || re.StatusCode == http.StatusForbidden)
}

func durationSeconds(seconds float64) time.Duration {
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds * float64(time.Second))
}

func (r *Resolver) resolveUpload(ctx context.Context, id string) (string, error) {
	var link string
	err := r.withUserRetry(ctx, func(tok string) error {
		var err error
		link, err = r.api.UploadAsset(ctx, tok, id)
		return err
	})
	if err != nil {
		return "", wrapError("upload webPlayback", err)
	}
	return link, nil
}

func (r *Resolver) materializeUpload(ctx context.Context, plan *streamPlan) (*Stream, error) {
	base, err := r.helperBaseURL(ctx)
	if err != nil {
		return nil, err
	}
	var out struct {
		Size int64 `json:"size"`
	}
	err = r.helperJSON(ctx, http.MethodPost, base+"/upload/"+plan.id, map[string]string{"url": plan.uploadURL}, &out)
	if err != nil {
		return nil, err
	}
	return &Stream{
		URL:     base + "/upload/" + plan.id + ".m4a",
		Type:    "m4a",
		Codec:   "aac",
		BitRate: aacBitRate,
		Quality: "high",
		Size:    out.Size,
	}, nil
}
