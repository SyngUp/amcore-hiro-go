// Package hlssource selects one enhanced HLS source for inventory, download
// and playback. A source is accepted only after its consumer succeeds.
package hlssource

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
	"github.com/SyngUp/amcore-hiro-go/internal/requesttrace"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

var (
	ErrNoManifest = errors.New("no enhanced HLS manifest URL available")
	// Only a successful inventory can establish a cacheable codec miss.
	ErrMissing = errors.New("the song has no such audio")
	ErrLimit   = errors.New("audio rendition exceeds the requested limits")
)

type Set struct {
	MasterURL string
	Source    string
	Variants  []hls.AudioVariant
}

type Stream struct {
	Set
	Variant hls.AudioVariant
	Media   hls.MediaPlaylist
	Keys    []string
}

// Timings accumulates caller wall time across sequential selections.
type Timings struct {
	CatalogMaster, DeviceManifest, DeviceMaster, MediaPlaylist time.Duration
	CatalogHits                                                int
	// Only the caller starting a native flight owns its Store attempts.
	// DeviceManifest also includes cache hits, joined flights and remote calls.
	StoreWait, StoreRequest time.Duration
	StoreAttempts, Store429 int
}

func elapsed(total *time.Duration, start time.Time) {
	*total += time.Since(start)
}

type Options struct {
	CatalogCache       *CatalogCache
	Storefront, SongID string
	Timings            *Timings
	Catalog            string
	Codec              string
	HiRes              bool
	Limits             hls.SelectOptions
	FetchMaster        func(context.Context, string) (string, error)
	Device             func(context.Context) (string, error)
	Invalidate         func(context.Context)
	// ConfirmMissing treats an explicit no-HLS dispatch (without prior
	// fetch errors) as a cacheable codec miss instead of ErrNoManifest.
	ConfirmMissing bool

	// Leave Consume nil for inventory. A failed consumption may trigger one
	// refresh of a cached URL, never a second fetch of the same media URL.
	FetchMedia func(context.Context, string) (string, error)
	Consume    func(context.Context, Stream) error
}

func LegacyAsset(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && strings.HasSuffix(strings.ToLower(u.Path), ".m4p")
}

func playable(variants []hls.AudioVariant) []hls.AudioVariant {
	invalid := func(v hls.AudioVariant) bool { return strings.TrimSpace(v.URI) == "" || LegacyAsset(v.URI) }
	if slices.ContainsFunc(variants, invalid) {
		return slices.DeleteFunc(slices.Clone(variants), invalid)
	}
	return variants
}

func (o Options) master(ctx context.Context, source, uri string) (Set, error) {
	body, err := o.FetchMaster(ctx, uri)
	if err != nil {
		return Set{}, fmt.Errorf("fetch enhanced master playlist: %w", err)
	}
	v := playable(hls.ParseAudioMaster(body, uri))
	if len(v) == 0 {
		return Set{}, hls.ErrNoVariants
	}
	return Set{MasterURL: uri, Source: source, Variants: v}, nil
}

func WantsDevice(codec string, maxRate int) bool {
	return hls.NormalizeAudioCodec(codec) == hls.CodecALAC && (maxRate <= 0 || maxRate > 48000)
}

func (o Options) needsDevice(set Set) bool {
	codec := o.Codec
	if codec == "" {
		codec = hls.CodecALAC
	}
	if o.Device == nil || !o.HiRes || !WantsDevice(codec, o.Limits.MaxSampleRate) {
		return false
	}
	best, err := hls.SelectAudioVariant(set.Variants, codec, o.Limits)
	return err != nil || !hls.MasterSatisfiesALAC([]hls.AudioVariant{best}, o.Limits.MaxSampleRate, o.Limits.MaxBitDepth)
}

type resolver struct {
	Options
	failedMedia map[string]error
	catalogHit  bool
}

func (r *resolver) accept(ctx context.Context, set Set) error {
	if ctx.Err() != nil || r.Codec == "" {
		return ctx.Err()
	}
	best, err := hls.SelectAudioVariant(set.Variants, r.Codec, r.Limits)
	if err != nil {
		if !errors.Is(err, hls.ErrCodecNotFound) {
			return err
		}
		if _, err := hls.SelectAudioVariant(set.Variants, r.Codec, hls.SelectOptions{}); err == nil {
			return ErrLimit
		}
		return ErrMissing
	}
	if r.Consume == nil {
		return nil
	}
	// A refreshed catalog can point at a media URL already rejected by
	// this selection. Evict it too, without issuing another media request.
	err = r.failedMedia[best.URI]
	if err == nil {
		err = r.consume(ctx, set, best)
	}
	if err != nil {
		if set.MasterURL == strings.TrimSpace(r.Catalog) && ctx.Err() == nil {
			r.CatalogCache.Forget(r.Storefront, r.SongID, set.MasterURL)
		}
		r.failedMedia[best.URI] = err
		return err
	}
	return ctx.Err()
}

func (r *resolver) consume(ctx context.Context, set Set, best hls.AudioVariant) error {
	if r.Timings != nil {
		defer elapsed(&r.Timings.MediaPlaylist, time.Now())
	}
	body, err := r.FetchMedia(ctx, best.URI)
	if err != nil {
		return fmt.Errorf("fetch %s %s media playlist: %w", set.Source, r.Codec, err)
	}
	media, err := hls.ParseMediaPlaylist(body, best.URI)
	if err != nil {
		return err
	}
	if LegacyAsset(media.MediaURI) {
		return errors.New("media playlist references legacy .m4p asset")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.Consume(ctx, Stream{Set: set, Variant: best, Media: media, Keys: media.Keys})
}

func stopped(ctx context.Context, err error) bool {
	_, cooldown := mediahttp.Cooldown(err)
	// A single HTTP request may time out before the operation does.
	return cooldown || ctx.Err() != nil || errors.Is(err, context.Canceled)
}

func miss(err error) bool { return err == ErrMissing || err == ErrLimit }

// Don't replace a failed fetch with negative evidence from a different source.
func preferFailure(previous, err error) error {
	if miss(err) && previous != nil && previous != ErrMissing {
		return previous
	}
	return err
}

func (r *resolver) refresh(ctx context.Context, err error) bool {
	if r.Invalidate == nil || !refreshable(ctx, err) {
		return false
	}
	r.Invalidate(ctx)
	return r.Consume != nil && ctx.Err() == nil && schedule.EffectiveMaxRetries(ctx, 1) > 0
}

func refreshable(ctx context.Context, err error) bool {
	if miss(err) || stopped(ctx, err) {
		return false
	}
	// A network outage says nothing about the signed URL. Re-dispatching
	// would repeat a Store request without fixing the CDN connection.
	var network net.Error
	status, _ := mediahttp.Cooldown(err)
	if errors.As(err, &network) || errors.Is(err, io.ErrUnexpectedEOF) ||
		status.StatusCode == http.StatusRequestTimeout || status.StatusCode >= 500 {
		return false
	}
	return true
}

func Resolve(ctx context.Context, o Options) (Set, error) {
	if err := ctx.Err(); err != nil {
		return Set{}, err
	}
	if (o.Consume != nil || o.Codec != "") && !hls.KnownAudioCodec(o.Codec) {
		return Set{}, hls.CodecNotFoundError{Codec: o.Codec}
	}
	o.Codec = hls.NormalizeAudioCodec(o.Codec)
	r := resolver{Options: o, failedMedia: make(map[string]error)}
	set, err := r.resolve(ctx)
	if ctx.Err() != nil {
		return Set{}, ctx.Err()
	}
	return set, err
}

func (r *resolver) resolve(ctx context.Context) (Set, error) {
	catalogURL := strings.TrimSpace(r.Catalog)
	var catalog Set
	var catalogErr error
	var deferred bool
	if catalogURL != "" && !LegacyAsset(catalogURL) {
		for attempt := 0; ; attempt++ {
			catalog, catalogErr = r.catalogMaster(ctx, catalogURL)
			if catalogErr != nil {
				break
			}
			deferred = r.needsDevice(catalog)
			if deferred {
				break
			}
			if catalogErr = r.accept(ctx, catalog); catalogErr == nil {
				return catalog, nil
			}
			// A cached master can point at a stale media URL. Re-read it
			// once within the caller's retry cap. failedMedia prevents a
			// duplicate GET if the refreshed variant URL is unchanged.
			if attempt != 0 || !r.catalogHit || !refreshable(ctx, catalogErr) ||
				schedule.EffectiveMaxRetries(ctx, 1) == 0 {
				break
			}
		}
		if stopped(ctx, catalogErr) {
			return Set{}, catalogErr
		}
	}

	lastErr := catalogErr
	var previous string
	noHLS := false
	for r.Device != nil {
		if err := ctx.Err(); err != nil {
			return Set{}, err
		}
		start := time.Now()
		deviceCtx := ctx
		var trace *requesttrace.Trace
		if r.Timings != nil {
			deviceCtx, trace = requesttrace.Start(ctx)
		}
		uri, err := r.Device(deviceCtx)
		if r.Timings != nil {
			elapsed(&r.Timings.DeviceManifest, start)
			stats := trace.Snapshot()
			r.Timings.StoreWait += stats.GateWait
			r.Timings.StoreRequest += stats.Request
			r.Timings.StoreAttempts += stats.Attempts
			r.Timings.Store429 += stats.RateLimited
		}
		noHLS = errors.Is(err, fairplay.ErrNoHLSPlaylist)
		if err != nil && (!noHLS || stopped(ctx, err)) {
			return Set{}, fmt.Errorf("request device m3u8: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return Set{}, err
		}
		uri = strings.TrimSpace(uri)
		if noHLS || uri == "" || LegacyAsset(uri) {
			break
		}
		if uri == previous {
			return Set{}, lastErr
		}
		var set Set
		if uri == catalogURL && !r.catalogHit {
			set, err = catalog, catalogErr
			set.Source = "device"
		} else {
			if uri == catalogURL {
				// Dispatch can return the same URL with updated renditions.
				// Only a master read during this selection can serve both
				// sources. Never fall back to the older cached copy.
				deferred = false
			}
			start = time.Now()
			set, err = r.master(ctx, "device", uri)
			if uri == catalogURL && !slices.Equal(set.Variants, catalog.Variants) {
				// An independent validation of identical renditions does not
				// invalidate the public inventory or extend its lifetime.
				r.CatalogCache.Forget(r.Storefront, r.SongID, uri)
			}
			if r.Timings != nil {
				elapsed(&r.Timings.DeviceMaster, start)
			}
		}
		if err == nil {
			err = r.accept(ctx, set)
		}
		if err == nil {
			return set, nil
		}
		if deferred && miss(err) {
			lastErr = preferFailure(lastErr, err)
			break
		}
		if !r.refresh(ctx, err) || previous != "" {
			return Set{}, preferFailure(lastErr, err)
		}
		previous, lastErr = uri, err
	}

	// Dispatch was only looking for a higher tier. Its absence doesn't
	// disqualify a usable below-ceiling catalog rendition.
	if deferred {
		err := r.accept(ctx, catalog)
		if err == nil {
			return catalog, nil
		}
		lastErr = preferFailure(lastErr, err)
	}
	if lastErr != nil {
		return Set{}, lastErr
	}
	if r.ConfirmMissing && noHLS && r.Codec != "" {
		return Set{}, ErrMissing
	}
	return Set{}, ErrNoManifest
}
