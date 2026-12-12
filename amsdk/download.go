package amsdk

import (
	"context"

	"github.com/SyngUp/amcore-hiro-go/download"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

// Download resolves and saves one finite song or upload. Live radio is not
// a finite resource. An unsuccessful operation leaves no completed file.
func (c *Client) Download(ctx context.Context, req playback.Request, dst download.File) (download.Result, error) {
	s, err := c.Session(ctx)
	if err != nil {
		return download.Result{}, err
	}
	return s.Download(ctx, req, dst)
}

// Download uses the same scope, quality policy and credentials as Resolve.
func (s *Session) Download(ctx context.Context, req playback.Request, dst download.File) (download.Result, error) {
	st, err := s.Resolve(ctx, req)
	if err != nil {
		return download.Result{}, err
	}
	return download.Stream(ctx, s.http, st, dst)
}
