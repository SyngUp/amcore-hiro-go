package amsdk

import (
	"context"
	"net/http"
	"time"

	"github.com/SyngUp/amcore-hiro-go/activity"
)

// Reporter creates an opt-in listening history sink for this login. Creating
// it sends nothing. Use one per player, flush it before closing the session,
// and never reuse it across logins.
func (s *Session) Reporter(onError func(error)) *activity.Reporter {
	hc := *s.HTTPClient()
	if hc.Timeout == 0 {
		hc.Timeout = 30 * time.Second
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return activity.New(activity.Config{
		HTTPClient: &hc, Enabled: s.Ready, OnError: onError,
		MediaUserToken: func(context.Context) (string, error) {
			return s.token(s.ctx, false)
		},
		DeveloperToken: func(context.Context) (string, error) {
			if err := s.check(); err != nil {
				return "", err
			}
			return s.api.DeveloperToken(s.ctx)
		},
		Storefront: func(context.Context) (string, error) {
			return s.storefront(s.ctx, "")
		},
	})
}
