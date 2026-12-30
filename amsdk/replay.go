package amsdk

import (
	"context"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/ampapi/library"
)

func (l Library) replayOptions(opts library.ReplayOptions) library.ReplayOptions {
	if strings.TrimSpace(opts.Storefront) == "" {
		opts.Storefront = l.d.knownStorefront()
	}
	return opts
}

func (l Library) replayViewOptions(opts library.ReplayViewOptions) library.ReplayViewOptions {
	if strings.TrimSpace(opts.Storefront) == "" {
		opts.Storefront = l.d.knownStorefront()
	}
	return opts
}

func (l Library) replayShareOptions(opts library.ReplayShareAssetOptions) library.ReplayShareAssetOptions {
	if strings.TrimSpace(opts.Storefront) == "" {
		opts.Storefront = l.d.knownStorefront()
	}
	return opts
}

// ReplayIndex lists the signed-in account's available Replay years and All-Time summary.
func (l Library) ReplayIndex(ctx context.Context, opts library.ReplayOptions) (library.ReplayIndex, error) {
	opts = l.replayOptions(opts)
	return call(ctx, l.d, personal, func(ctx context.Context, token string) (library.ReplayIndex, error) {
		return l.api.ReplayIndex(ctx, token, opts)
	})
}

// ReplayMonths fetches the 12-month Replay availability index for year.
func (l Library) ReplayMonths(ctx context.Context, year int, opts library.ReplayOptions) (library.ReplayMonthIndex, error) {
	opts = l.replayOptions(opts)
	return call(ctx, l.d, personal, func(ctx context.Context, token string) (library.ReplayMonthIndex, error) {
		return l.api.ReplayMonths(ctx, token, year, opts)
	})
}

// ReplayMonthsAbridged fetches the abridged monthly top songs, artists, and albums for year.
func (l Library) ReplayMonthsAbridged(ctx context.Context, year int, opts library.ReplayOptions) ([]library.ReplayMonthAbridged, error) {
	opts = l.replayOptions(opts)
	return call(ctx, l.d, personal, func(ctx context.Context, token string) ([]library.ReplayMonthAbridged, error) {
		return l.api.ReplayMonthsAbridged(ctx, token, year, opts)
	})
}

// ReplayYear fetches the merged Page + Highlights yearly Replay summary for year.
func (l Library) ReplayYear(ctx context.Context, year int, opts library.ReplayOptions) (library.ReplayPeriod, error) {
	opts = l.replayOptions(opts)
	return call(ctx, l.d, personal, func(ctx context.Context, token string) (library.ReplayPeriod, error) {
		return l.api.ReplayYear(ctx, token, year, opts)
	})
}

// ReplayMonth fetches one monthly Replay summary.
func (l Library) ReplayMonth(ctx context.Context, year, month int, opts library.ReplayOptions) (library.ReplayPeriod, error) {
	opts = l.replayOptions(opts)
	return call(ctx, l.d, personal, func(ctx context.Context, token string) (library.ReplayPeriod, error) {
		return l.api.ReplayMonth(ctx, token, year, month, opts)
	})
}

// ReplayAllTime fetches the account's All-Time Replay summary.
func (l Library) ReplayAllTime(ctx context.Context, opts library.ReplayOptions) (library.ReplayPeriod, error) {
	opts = l.replayOptions(opts)
	return call(ctx, l.d, personal, func(ctx context.Context, token string) (library.ReplayPeriod, error) {
		return l.api.ReplayAllTime(ctx, token, opts)
	})
}

// ReplayViewPage fetches one paginated page of a Replay view.
func (l Library) ReplayViewPage(ctx context.Context, periodID, viewName string, opts library.ReplayViewOptions) (library.ReplayView, error) {
	opts = l.replayViewOptions(opts)
	return call(ctx, l.d, personal, func(ctx context.Context, token string) (library.ReplayView, error) {
		return l.api.ReplayViewPage(ctx, token, periodID, viewName, opts)
	})
}

// ReplayMilestones fetches achieved milestones for year with historical Top-3 snapshots.
func (l Library) ReplayMilestones(ctx context.Context, year int, opts library.ReplayOptions) ([]library.ReplayMilestoneSnapshot, error) {
	opts = l.replayOptions(opts)
	return call(ctx, l.d, personal, func(ctx context.Context, token string) ([]library.ReplayMilestoneSnapshot, error) {
		return l.api.ReplayMilestones(ctx, token, year, opts)
	})
}

// ReplayShareAsset generates a 1080x1920 PNG share image URL for periodID.
func (l Library) ReplayShareAsset(ctx context.Context, periodID string, opts library.ReplayShareAssetOptions) (library.ReplayShareAsset, error) {
	opts = l.replayShareOptions(opts)
	return call(ctx, l.d, personal, func(ctx context.Context, token string) (library.ReplayShareAsset, error) {
		return l.api.ReplayShareAsset(ctx, token, periodID, opts)
	})
}
