package amcore

import (
	"context"
	"net/http"
	"time"

	"github.com/SyngUp/amcore-hiro-go/activity"
)

// Reporter creates an opt-in listening history sink bound to this login.
// Derive consent from Lifetime and cancel it on opt-out. A nil transport
// uses the default HTTP transport.
func (b *PlaybackAccount) Reporter(consent context.Context, transport http.RoundTripper, onError func(error)) *activity.Reporter {
	return activity.NewWithContext(consent, activity.Config{
		HTTPClient: &http.Client{
			Transport: transport, Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		Enabled: b.Ready,
		MediaUserToken: func(ctx context.Context) (string, error) {
			token, err := b.MediaUserToken(ctx, b.account.id, false)
			return token.MusicToken, err
		},
		DeveloperToken: b.manager.AMPClient().DeveloperToken,
		Storefront: func(context.Context) (string, error) {
			info, err := b.Info()
			return info.Region, err
		},
		OnError: onError,
	})
}
