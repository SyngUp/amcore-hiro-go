package amcore

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

// WebPlaybackMusicVideo resolves the HLS master playlist metadata for catalog
// music video adamID via Apple's webPlayback endpoint, refreshing the account's
// media-user-token once if rejected.
func (c *Client) WebPlaybackMusicVideo(ctx context.Context, adamID string) (ampapi.WebPlaybackVideo, error) {
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return ampapi.WebPlaybackVideo{}, errors.New("amcore: empty adamID")
	}
	var rejected string
	for attempt := 0; attempt < 2; attempt++ {
		mut, _, _, err := c.mediaUserToken(ctx, false, rejected)
		if err != nil {
			return ampapi.WebPlaybackVideo{}, fmt.Errorf("amcore: webPlayback media-user-token: %w", err)
		}
		video, err := c.amp.WebPlaybackMusicVideo(ctx, mut, adamID)
		if err == nil {
			return video, nil
		}
		if attempt == 0 && ampapi.IsUserTokenRejected(err) {
			rejected = mut
			continue
		}
		if ampapi.IsRegionUnavailable(err) {
			return ampapi.WebPlaybackVideo{}, &regionalUnavailableError{msg: err.Error()}
		}
		if ampapi.IsUserTokenRejected(err) {
			c.rejectMediaToken(mut)
			return ampapi.WebPlaybackVideo{}, fmt.Errorf("%w: %v", ErrSessionExpired, err)
		}
		return ampapi.WebPlaybackVideo{}, fmt.Errorf("amcore: %w", err)
	}
	return ampapi.WebPlaybackVideo{}, errors.New("amcore: webPlayback music video retries exhausted")
}

// AcquireDRMLicense exchanges a PlayReady or Widevine challenge against Apple's
// acquireWebPlaybackLicense endpoint using this account's media-user-token.
func (c *Client) AcquireDRMLicense(ctx context.Context, adamID, keySystem, keyURI string, challenge []byte) ([]byte, error) {
	adamID = strings.TrimSpace(adamID)
	keySystem = strings.TrimSpace(keySystem)
	keyURI = strings.TrimSpace(keyURI)
	if adamID == "" || keySystem == "" || keyURI == "" || len(challenge) == 0 {
		return nil, errors.New("amcore: adamID, keySystem, keyURI, and challenge are required")
	}
	var rejected string
	for attempt := 0; attempt < 2; attempt++ {
		mut, _, _, err := c.mediaUserToken(ctx, false, rejected)
		if err != nil {
			return nil, fmt.Errorf("amcore: webPlayback media-user-token: %w", err)
		}
		raw, err := c.amp.AcquireWebPlaybackLicense(ctx, mut, adamID, keySystem, keyURI, challenge)
		if err == nil {
			return raw, nil
		}
		if attempt == 0 && ampapi.IsUserTokenRejected(err) {
			rejected = mut
			continue
		}
		if ampapi.IsRegionUnavailable(err) {
			return nil, &regionalUnavailableError{msg: err.Error()}
		}
		if ampapi.IsUserTokenRejected(err) {
			c.rejectMediaToken(mut)
			return nil, fmt.Errorf("%w: %v", ErrSessionExpired, err)
		}
		return nil, fmt.Errorf("amcore: %w", err)
	}
	return nil, errors.New("amcore: DRM license retries exhausted")
}

// WebPlaybackMusicVideo resolves the HLS master playlist metadata for catalog
// music video adamID using the selected or default account.
func (m *Manager) WebPlaybackMusicVideo(ctx context.Context, adamID string) (ampapi.WebPlaybackVideo, error) {
	selector, regionOnly := selectorFromContext(ctx)
	var (
		a   *managedAccount
		err error
	)
	if regionOnly {
		a, err = m.pickRegion(selector)
	} else {
		a, err = m.pick(selector)
	}
	if err != nil {
		return ampapi.WebPlaybackVideo{}, err
	}
	return a.client.WebPlaybackMusicVideo(ctx, adamID)
}

// AcquireDRMLicense exchanges a PlayReady or Widevine challenge against Apple's
// acquireWebPlaybackLicense endpoint using the selected or default account.
func (m *Manager) AcquireDRMLicense(ctx context.Context, adamID, keySystem, keyURI string, challenge []byte) ([]byte, error) {
	selector, regionOnly := selectorFromContext(ctx)
	var (
		a   *managedAccount
		err error
	)
	if regionOnly {
		a, err = m.pickRegion(selector)
	} else {
		a, err = m.pick(selector)
	}
	if err != nil {
		return nil, err
	}
	return a.client.AcquireDRMLicense(ctx, adamID, keySystem, keyURI, challenge)
}
