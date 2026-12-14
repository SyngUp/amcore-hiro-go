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

	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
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
	// Keep the parsed playlist intact. WebPlayback excludes the prefetch
	// placeholder from the keys used for decryption.
	Keys []string
}

type Options struct {
	Catalog     string
	Codec       string
	HiRes       bool
	Limits      hls.SelectOptions
	FetchMaster func(context.Context, string) (string, error)
	Device      func(context.Context) (string, error)
	Invalidate  func(context.Context)
	WebPlayback func(context.Context) ([]hls.AudioVariant, error)
	// ConfirmMissing checks the legacy list after an explicit no-HLS
	// dispatch before reporting a cacheable miss for a non-legacy codec.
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
		// WebPlayback may return a shared cache entry.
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
	if err := r.failedMedia[best.URI]; err != nil {
		return err
	}
	if err := r.consume(ctx, set, best); err != nil {
		r.failedMedia[best.URI] = err
		return err
	}
	return ctx.Err()
}

func (r *resolver) consume(ctx context.Context, set Set, best hls.AudioVariant) error {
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
	keys := media.Keys
	if set.Source == "webplayback" {
		keys = hls.WebPlaybackKeys(media.Keys, r.Codec)
		if len(keys) == 0 {
			return errors.New("webPlayback media playlist missing FairPlay content key")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.Consume(ctx, Stream{Set: set, Variant: best, Media: media, Keys: keys})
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
	if r.Invalidate == nil || miss(err) || stopped(ctx, err) {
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
	r.Invalidate(ctx)
	return r.Consume != nil && ctx.Err() == nil && schedule.EffectiveMaxRetries(ctx, 1) > 0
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
		catalog, catalogErr = r.master(ctx, "catalog", catalogURL)
		if catalogErr == nil {
			deferred = r.needsDevice(catalog)
			if !deferred {
				if catalogErr = r.accept(ctx, catalog); catalogErr == nil {
					return catalog, nil
				}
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
		uri, err := r.Device(ctx)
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
		if uri == catalogURL {
			set, err = catalog, catalogErr
			set.Source = "device"
		} else {
			set, err = r.master(ctx, "device", uri)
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
	return r.web(ctx, noHLS, lastErr)
}

func (r *resolver) web(ctx context.Context, noHLS bool, lastErr error) (Set, error) {
	legacyCodec := r.Codec == "" || r.Codec == hls.CodecAAC || r.Codec == hls.CodecHE
	if lastErr != nil && (!legacyCodec || r.WebPlayback == nil) {
		return Set{}, lastErr
	}
	if r.WebPlayback == nil {
		return Set{}, ErrNoManifest
	}
	if !legacyCodec {
		if !r.ConfirmMissing {
			return Set{}, hls.CodecNotFoundError{Codec: r.Codec}
		}
		if !noHLS {
			return Set{}, ErrNoManifest
		}
	}
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return Set{}, err
		}
		variants, err := r.WebPlayback(ctx)
		if err != nil {
			return Set{}, fmt.Errorf("request webPlayback variants: %w", err)
		}
		set := Set{Source: "webplayback", Variants: playable(variants)}
		if !legacyCodec {
			// A legacy response cannot supply non-AAC media. An unexpected
			// matching entry is inconclusive, never evidence of absence.
			if _, err := hls.SelectAudioVariant(set.Variants, r.Codec, hls.SelectOptions{}); err == nil {
				return Set{}, ErrNoManifest
			}
			return Set{}, ErrMissing
		}
		if len(set.Variants) == 0 {
			if lastErr != nil {
				return Set{}, lastErr
			}
			if r.ConfirmMissing && noHLS && r.Codec != "" {
				return Set{}, ErrMissing
			}
			return Set{}, ErrNoManifest
		}
		err = r.accept(ctx, set)
		if err == ErrMissing && !noHLS && lastErr == nil && r.ConfirmMissing {
			return Set{}, ErrNoManifest
		}
		if err == nil {
			return set, nil
		}
		if attempt != 0 || !r.refresh(ctx, err) {
			return Set{}, preferFailure(lastErr, err)
		}
		lastErr = err
	}
}
