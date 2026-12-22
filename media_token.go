package amcore

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/internal/tokenctx"
)

type tokenFlight struct {
	done   chan struct{}
	cancel context.CancelFunc
	err    error
}

// MediaUserToken returns the token, acquisition time and local refresh time.
// A local deadline is a refresh hint, not an Apple expiry. An accepted token
// can be used for one more TTL while a single bounded exchange runs. Cold,
// forced and hard-expired callers wait independently for that exchange.
func (c *Client) MediaUserToken(ctx context.Context, forceRefresh bool) (string, time.Time, time.Time, error) {
	return c.mediaUserToken(ctx, forceRefresh, "")
}

func (c *Client) mediaUserToken(ctx context.Context, force bool, rejected string) (string, time.Time, time.Time, error) {
	c.tokMu.Lock()
	if force {
		if explicit, match := tokenctx.Rejection(ctx, c.mediaToken); explicit {
			// A newer credential may have won while the request was in flight.
			force = false
			if match {
				rejected = c.mediaToken
			}
		}
	}
	c.rejectMediaTokenLocked(rejected)
	if c.tokRetired {
		c.tokMu.Unlock()
		return "", time.Time{}, time.Time{}, os.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		c.tokMu.Unlock()
		return "", time.Time{}, time.Time{}, err
	}
	now := time.Now()
	usable := !force && c.mediaToken != "" && now.Before(c.tokExpires.Add(mediaTokenTTL))
	f := c.tokFlight
	if f == nil && (force || c.mediaToken == "" || !now.Before(c.tokExpires)) && !now.Before(c.tokRetryAt) {
		fetchCtx, cancel := detachedFlightContext(ctx, 30*time.Second)
		f = &tokenFlight{done: make(chan struct{}), cancel: cancel}
		c.tokFlight = f
		go func() {
			tokens, err := c.store.AcquireAMPTokens(fetchCtx, c.session)
			if err == nil {
				err = fetchCtx.Err()
			}
			c.finishMediaToken(f, tokens, err)
		}()
	}
	if usable || f == nil {
		defer c.tokMu.Unlock()
		if usable {
			return c.mediaToken, c.tokFetched, c.tokExpires, nil
		}
		return "", time.Time{}, time.Time{}, c.tokErr
	}
	c.tokMu.Unlock()
	select {
	case <-ctx.Done():
		return "", time.Time{}, time.Time{}, ctx.Err()
	case <-f.done:
		c.tokMu.Lock()
		defer c.tokMu.Unlock()
		if c.tokRetired {
			return "", time.Time{}, time.Time{}, os.ErrClosed
		}
		if f.err != nil {
			return "", time.Time{}, time.Time{}, f.err
		}
		if c.mediaToken == "" {
			return "", time.Time{}, time.Time{}, ErrUnauthorized
		}
		return c.mediaToken, c.tokFetched, c.tokExpires, nil
	}
}

func (c *Client) finishMediaToken(f *tokenFlight, tokens account.AMPTokens, err error) {
	defer f.cancel()
	c.tokMu.Lock()
	defer c.tokMu.Unlock()
	c.tokFlight = nil
	defer close(f.done)
	if c.tokRetired {
		f.err = os.ErrClosed
		return
	}
	if err == nil && (tokens.MediaUserToken == "" || tokens.MediaUserToken == c.tokRejected) {
		err = ErrUnauthorized
	}
	if err != nil {
		if ErrorCategory(err) == ErrorCategorySignIn || errors.Is(err, ErrCredentialsUnusable) {
			c.rejectMediaTokenLocked(c.mediaToken)
		}
		f.err, c.tokErr = err, err
		c.tokRetryAt = time.Now().Add(10 * time.Second)
		return
	}
	fetched := time.Now()
	if tokens.AcquiredAt > 0 {
		fetched = time.UnixMilli(int64(tokens.AcquiredAt * 1000))
	}
	if err := c.session.PersistAMPTokensWithCodec(c.sessionPath, tokens, c.storageCodec); err != nil {
		if errors.Is(err, os.ErrClosed) {
			c.retireTokensLocked()
			f.err = os.ErrClosed
			return
		}
		slog.Warn("amcore: cannot persist updated session tokens", "error", err)
	}
	c.cacheMediaToken(tokens.MediaUserToken, fetched)
	c.tokRetryAt, c.tokErr = time.Time{}, nil
	c.apiToken, c.apiTokenExp = tokens.APIToken, tokens.APITokenExpiresAt
	c.session.MediaUserToken, c.session.MediaUserTokenAcquiredAt = tokens.MediaUserToken, tokens.AcquiredAt
	c.session.APIToken, c.session.APITokenExpiresAt = tokens.APIToken, tokens.APITokenExpiresAt
}

func (c *Client) rejectMediaToken(token string) {
	c.tokMu.Lock()
	defer c.tokMu.Unlock()
	c.rejectMediaTokenLocked(token)
}

func (c *Client) rejectMediaTokenLocked(token string) {
	if c.tokRetired || token == "" || token != c.mediaToken {
		return
	}
	c.tokRejected, c.mediaToken = token, ""
	c.tokRetryAt = time.Time{}
	if err := c.session.PersistAMPTokensWithCodec(c.sessionPath, account.AMPTokens{}, c.storageCodec); err != nil {
		if errors.Is(err, os.ErrClosed) {
			c.retireTokensLocked()
		} else {
			slog.Warn("amcore: cannot clear rejected session token", "error", err)
		}
	}
	c.session.MediaUserToken, c.session.MediaUserTokenAcquiredAt = "", 0
}

func (c *Client) retireTokensLocked() {
	c.sessionPath = ""
	c.tokRetired = true
	if c.tokFlight != nil {
		c.tokFlight.cancel()
	}
}
