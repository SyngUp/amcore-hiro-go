package amsdk

import (
	"context"
	"errors"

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

// DownloadMusicVideo downloads a catalog music video from Apple's enhanced
// HLS master (separate video and audio renditions) using the selected account.
func (c *Client) DownloadMusicVideo(ctx context.Context, adamID string, opts download.MusicVideoOptions, dst download.File) (*download.MusicVideoResult, error) {
	s, err := c.Session(ctx)
	if err != nil {
		return nil, err
	}
	return s.DownloadMusicVideo(ctx, adamID, opts, dst)
}

// DownloadMusicVideo uses the session's bound identity and native credentials.
func (s *Session) DownloadMusicVideo(ctx context.Context, adamID string, opts download.MusicVideoOptions, dst download.File) (*download.MusicVideoResult, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	if s.native == nil {
		return nil, errors.New("amsdk: music video download requires a native playback account")
	}
	ctx, done := s.operation(ctx)
	defer done()
	return download.NativeMusicVideo(ctx, s.native, adamID, opts, dst)
}
