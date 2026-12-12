package amsdk

import (
	"context"
	"errors"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/ampapi/library"
)

// SyncLibrary computes an account-scoped delta. Persist changes.Next with
// your library update. The SDK supplies the scope and retries refused tokens
// once, without changing the selected identity in the middle of a scan.
func (c *Client) SyncLibrary(ctx context.Context, opts library.SyncOptions, previous library.Snapshot) (library.Changes, error) {
	s, err := c.Session(ctx)
	if err != nil {
		return library.Changes{}, err
	}
	ctx, done := s.operation(ctx)
	defer done()
	opts.Scope = s.scope.Key()
	api := library.New(c.manager.AMPClient())
	for attempt := 0; ; attempt++ {
		if err := s.check(); err != nil {
			return library.Changes{}, err
		}
		tok, err := c.manager.MediaUserToken(ctx, s.scope.AccountID, attempt > 0)
		if err != nil {
			return library.Changes{}, err
		}
		ch, err := api.Sync(ctx, tok.MusicToken, opts, previous)
		var re ampapi.RequestError
		if attempt == 0 && errors.As(err, &re) && re.UserTokenRejected() {
			continue
		}
		if err != nil {
			return library.Changes{}, err
		}
		if err := s.check(); err != nil {
			return library.Changes{}, err
		}
		return ch, nil
	}
}
