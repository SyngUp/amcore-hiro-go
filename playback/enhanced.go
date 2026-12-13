package playback

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
)

// ErrNoEnhancedHLS reports that no enhanced HLS source was available.
var ErrNoEnhancedHLS = errors.New("playback: no enhanced HLS manifest URL available")

// WantsDeviceManifest reports whether the requested ALAC tier may be missing
// from catalog extendedAssetUrls.enhancedHls even on a Hi-Res track.
func WantsDeviceManifest(codec string, maxSampleRate, maxBitDepth int) bool {
	return hls.NormalizeAudioCodec(codec) == hls.CodecALAC && (maxSampleRate <= 0 || maxSampleRate > losslessMaxRate)
}

// ALACSatisfiesCeiling reports whether the catalog already advertises the
// requested ALAC ceiling, avoiding a native subPlaybackDispatch round-trip.
func ALACSatisfiesCeiling(variants []hls.AudioVariant, maxSampleRate, maxBitDepth int) bool {
	return hls.MasterSatisfiesALAC(variants, maxSampleRate, maxBitDepth)
}

// EnhancedSelectOptions configures [ResolveEnhancedVariants] and [SelectEnhancedStream].
type EnhancedSelectOptions struct {
	// SongID is the catalog Adam ID being resolved (used for diagnostics).
	SongID string
	// Codec is a concrete HLS codec (e.g. "alac", "aac", "ec3"). Leave it
	// empty only for an inventory of all codecs with ResolveEnhancedVariants.
	Codec string
	// EnhancedHLS is the optional catalog extendedAssetUrls.enhancedHls URL.
	EnhancedHLS string
	// HiResLossless indicates the catalog advertises hi-res-lossless. Check
	// the device if the catalog may be missing the requested ALAC ceiling.
	HiResLossless bool
	// MaxSampleRate caps ALAC variant selection in Hz (0 = uncapped).
	MaxSampleRate int
	// MaxBitDepth caps ALAC variant selection in bits (0 = uncapped).
	MaxBitDepth int
	// MaxBitRate caps the advertised encoded bit rate (bits/s).
	MaxBitRate int

	// HTTPClient fetches playlists when FetchText is nil. Defaults to http.DefaultClient.
	HTTPClient *http.Client
	// FetchText overrides playlist HTTP fetching. Return an ampapi.RequestError
	// for HTTP failures to preserve rate limits and Retry-After.
	FetchText func(ctx context.Context, rawURL string) (string, error)

	// DeviceManifest resolves the native master (e.g. via amcore.Manager.M3U8).
	DeviceManifest func(ctx context.Context) (string, error)
	// InvalidateDeviceManifest evicts stale device and WebPlayback URLs
	// (e.g. via amcore.Manager.InvalidateM3U8).
	InvalidateDeviceManifest func(ctx context.Context)
	// WebPlaybackFallback supplies legacy AAC / HE-AAC media playlist
	// variants when no device master is available.
	WebPlaybackFallback func(ctx context.Context) ([]hls.AudioVariant, error)
}

// EnhancedVariants is one source's full set of renditions. URLs may be
// signed; do not log or persist them.
type EnhancedVariants struct {
	MasterURL string // Empty for WebPlayback, which supplies variants directly.
	Source    string // "catalog", "device", or "webplayback"
	Variants  []hls.AudioVariant
}

// EnhancedSelection holds the chosen HLS audio rendition and parsed media playlist.
type EnhancedSelection struct {
	MasterURL string
	Variant   hls.AudioVariant
	Media     hls.MediaPlaylist
	MediaURI  string
	Keys      []string // Codec-specific keys in sample description order.
	Source    string   // "catalog", "device", or "webplayback"
}

// ResolveEnhancedVariants inventories one source without fetching media
// playlists or keys. An empty Codec inventories all codecs and keeps a
// below-ceiling catalog master if the device has no master. A concrete Codec
// requires a matching rendition within the limits. Stale device URLs are
// evicted; the inventory caller controls the retry budget.
func ResolveEnhancedVariants(ctx context.Context, opts EnhancedSelectOptions) (*EnhancedVariants, error) {
	set, err := opts.resolve(ctx, nil)
	return set, errtext.Media(err)
}

// SelectEnhancedStream resolves a concrete codec, accepting a source only
// after its media playlist parses. A stale device or WebPlayback URL can be
// refreshed once. Cancellation and upstream cooldowns stop all fallback.
func SelectEnhancedStream(ctx context.Context, opts EnhancedSelectOptions) (*EnhancedSelection, error) {
	var sel EnhancedSelection
	if _, err := opts.resolve(ctx, &sel); err != nil {
		return nil, errtext.Media(err)
	}
	return &sel, nil
}

func (o EnhancedSelectOptions) fetch(ctx context.Context, rawURL string) (string, error) {
	if o.FetchText != nil {
		return o.FetchText(ctx, rawURL)
	}
	hc := o.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	return mediahttp.Playlist(ctx, hc, rawURL, nil, 1<<20)
}

// Dispatch and WebPlayback already exclude legacy assets. Enforce the same
// boundary for caller-supplied callbacks and catalog URLs, including signed URLs.
func legacyAsset(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && strings.HasSuffix(strings.ToLower(u.Path), ".m4p")
}

func playlistVariants(variants []hls.AudioVariant) []hls.AudioVariant {
	invalid := func(v hls.AudioVariant) bool { return v.URI == "" || legacyAsset(v.URI) }
	if slices.ContainsFunc(variants, invalid) {
		// WebPlayback callbacks may return a cached slice shared by other callers.
		return slices.DeleteFunc(slices.Clone(variants), invalid)
	}
	return variants
}

func (o EnhancedSelectOptions) master(ctx context.Context, rawURL string) ([]hls.AudioVariant, error) {
	body, err := o.fetch(ctx, rawURL)
	if err != nil {
		return nil, fmt.Errorf("fetch enhanced master playlist: %w", err)
	}
	variants := playlistVariants(hls.ParseAudioMaster(body, rawURL))
	if len(variants) == 0 {
		return nil, hls.ErrNoVariants
	}
	return variants, nil
}

// A resolver belongs to a single operation. Inventory uses the same source
// traversal as stream selection but supplies no media destination.
type enhancedResolver struct {
	EnhancedSelectOptions
	limits      hls.SelectOptions
	selection   *EnhancedSelection
	failedMedia map[string]error
}

func (r *enhancedResolver) needsDevice(variants []hls.AudioVariant) bool {
	codec := r.Codec
	if codec == "" {
		codec = hls.CodecALAC // The inventory includes the highest available ALAC tier.
	}
	if !r.HiResLossless || !WantsDeviceManifest(codec, r.MaxSampleRate, r.MaxBitDepth) {
		return false
	}
	best, err := hls.SelectAudioVariant(variants, hls.CodecALAC, r.limits)
	return err != nil || !ALACSatisfiesCeiling([]hls.AudioVariant{best}, r.MaxSampleRate, r.MaxBitDepth)
}

func stopEnhanced(ctx context.Context, err error) bool {
	_, cooldown := mediahttp.Cooldown(err)
	// An individual HTTP timeout can wrap DeadlineExceeded even when the
	// caller still has time to try another source.
	return cooldown || ctx.Err() != nil || errors.Is(err, context.Canceled)
}

// Inventory evicts stale entries but leaves retries to the host's policy.
func (r *enhancedResolver) refresh(ctx context.Context, err error) bool {
	if r.InvalidateDeviceManifest == nil || stopEnhanced(ctx, err) || errors.Is(err, hls.ErrCodecNotFound) {
		return false
	}
	r.InvalidateDeviceManifest(ctx)
	return r.selection != nil && ctx.Err() == nil
}

func (r *enhancedResolver) accept(ctx context.Context, set *EnhancedVariants) error {
	if ctx.Err() != nil || r.Codec == "" {
		return ctx.Err()
	}
	v, err := hls.SelectAudioVariant(set.Variants, r.Codec, r.limits)
	if err != nil || r.selection == nil {
		return err
	}
	// A new master can point to the very same expired media URL.
	if err := r.failedMedia[v.URI]; err != nil {
		return err
	}
	if err := r.selectMedia(ctx, set, v); err != nil {
		r.failedMedia[v.URI] = err
		return err
	}
	return ctx.Err()
}

func (o EnhancedSelectOptions) resolve(ctx context.Context, selection *EnhancedSelection) (*EnhancedVariants, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if (selection != nil || o.Codec != "") && !hls.KnownAudioCodec(o.Codec) {
		return nil, hls.CodecNotFoundError{Codec: o.Codec}
	}
	o.Codec = hls.NormalizeAudioCodec(o.Codec)
	r := enhancedResolver{
		EnhancedSelectOptions: o,
		limits:                hls.SelectOptions{MaxSampleRate: o.MaxSampleRate, MaxBitDepth: o.MaxBitDepth, MaxBitRate: o.MaxBitRate},
		selection:             selection,
		failedMedia:           make(map[string]error),
	}

	webURL := strings.TrimSpace(o.EnhancedHLS)
	var catalog []hls.AudioVariant
	var catalogErr error
	if webURL != "" && !legacyAsset(webURL) {
		catalog, catalogErr = o.master(ctx, webURL)
		if catalogErr == nil && (o.DeviceManifest == nil || !r.needsDevice(catalog)) {
			set := &EnhancedVariants{MasterURL: webURL, Source: "catalog", Variants: catalog}
			if catalogErr = r.accept(ctx, set); catalogErr == nil {
				return set, nil
			}
		}
		if stopEnhanced(ctx, catalogErr) {
			return nil, enhancedError(ctx, catalogErr)
		}
	}

	lastErr := catalogErr
	var previousURL string
	for o.DeviceManifest != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rawURL, err := o.DeviceManifest(ctx)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil && !errors.Is(err, fairplay.ErrNoHLSPlaylist) {
			return nil, fmt.Errorf("request device m3u8: %w", err)
		}
		rawURL = strings.TrimSpace(rawURL)
		if err != nil || rawURL == "" || legacyAsset(rawURL) {
			break
		}
		if rawURL == previousURL {
			return nil, lastErr
		}
		set := &EnhancedVariants{MasterURL: rawURL, Source: "device"}
		if rawURL == webURL {
			set.Variants, err = catalog, catalogErr
		} else {
			set.Variants, err = o.master(ctx, rawURL)
		}
		if err == nil {
			err = r.accept(ctx, set)
		}
		if err == nil {
			return set, nil
		}
		if !r.refresh(ctx, err) || previousURL != "" {
			return nil, enhancedError(ctx, err)
		}
		previousURL, lastErr = rawURL, err
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if o.Codec == "" && catalogErr == nil && len(catalog) != 0 {
		return &EnhancedVariants{MasterURL: webURL, Source: "catalog", Variants: catalog}, nil
	}
	return r.webPlayback(ctx, lastErr)
}

// A missing fallback is not a reason to hide an earlier playlist failure.
func (r *enhancedResolver) webPlayback(ctx context.Context, lastErr error) (*EnhancedVariants, error) {
	if r.WebPlaybackFallback != nil && r.Codec != "" && r.Codec != hls.CodecAAC && r.Codec != hls.CodecHE {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, hls.CodecNotFoundError{Codec: r.Codec}
	}
	for attempt := 0; r.WebPlaybackFallback != nil && attempt < 2; attempt++ {
		variants, err := r.WebPlaybackFallback(ctx)
		if err != nil {
			return nil, fmt.Errorf("request webPlayback variants: %w", enhancedError(ctx, err))
		}
		variants = playlistVariants(variants)
		if len(variants) == 0 {
			break
		}
		set := &EnhancedVariants{Source: "webplayback", Variants: variants}
		if lastErr = r.accept(ctx, set); lastErr == nil {
			return set, nil
		}
		if attempt != 0 || !r.refresh(ctx, lastErr) {
			break
		}
	}
	if lastErr == nil {
		lastErr = ErrNoEnhancedHLS
		if r.SongID != "" {
			lastErr = fmt.Errorf("song %s: %w", r.SongID, lastErr)
		}
	}
	return nil, enhancedError(ctx, lastErr)
}

func enhancedError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (r *enhancedResolver) selectMedia(ctx context.Context, set *EnhancedVariants, v hls.AudioVariant) error {
	body, err := r.fetch(ctx, v.URI)
	if err != nil {
		return fmt.Errorf("fetch %s %s media playlist: %w", set.Source, r.Codec, err)
	}
	media, err := hls.ParseMediaPlaylist(body, v.URI)
	if err != nil {
		return err
	}
	var keys []string
	if set.Source == "webplayback" {
		keys = hls.WebPlaybackKeys(media.Keys, r.Codec)
		if len(keys) == 0 {
			return errors.New("webPlayback media playlist missing FairPlay content key")
		}
	} else {
		keys = hls.FilterKeysForCodec(media.Keys, r.Codec)
	}
	*r.selection = EnhancedSelection{
		MasterURL: set.MasterURL, Source: set.Source,
		Variant: v, Media: media, MediaURI: media.MediaURI, Keys: keys,
	}
	return nil
}
