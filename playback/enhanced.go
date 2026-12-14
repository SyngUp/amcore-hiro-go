package playback

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
	"github.com/SyngUp/amcore-hiro-go/internal/hlssource"
	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
)

// ErrNoEnhancedHLS reports that no enhanced HLS source was available.
var ErrNoEnhancedHLS = errors.New("playback: no enhanced HLS manifest URL available")

// WantsDeviceManifest reports whether the requested ALAC tier may be missing
// from catalog extendedAssetUrls.enhancedHls even on a Hi-Res track.
func WantsDeviceManifest(codec string, maxSampleRate, maxBitDepth int) bool {
	return hlssource.WantsDevice(codec, maxSampleRate)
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

func (o EnhancedSelectOptions) resolve(ctx context.Context, selection *EnhancedSelection) (*EnhancedVariants, error) {
	codec := hls.NormalizeAudioCodec(o.Codec)
	opts := hlssource.Options{
		Catalog: o.EnhancedHLS, Codec: o.Codec, HiRes: o.HiResLossless,
		Limits:      hls.SelectOptions{MaxSampleRate: o.MaxSampleRate, MaxBitDepth: o.MaxBitDepth, MaxBitRate: o.MaxBitRate},
		FetchMaster: o.fetch, FetchMedia: o.fetch, Device: o.DeviceManifest, Invalidate: o.InvalidateDeviceManifest,
		WebPlayback: o.WebPlaybackFallback,
	}
	if selection != nil {
		opts.Consume = func(_ context.Context, stream hlssource.Stream) error {
			keys := stream.Keys
			if stream.Source != "webplayback" {
				keys = hls.FilterKeysForCodec(keys, codec)
			}
			*selection = EnhancedSelection{
				MasterURL: stream.MasterURL, Source: stream.Source, Variant: stream.Variant,
				Media: stream.Media, MediaURI: stream.Media.MediaURI, Keys: keys,
			}
			return nil
		}
	}
	set, err := hlssource.Resolve(ctx, opts)
	switch err {
	case nil:
		result := EnhancedVariants(set)
		return &result, nil
	case hlssource.ErrMissing, hlssource.ErrLimit:
		return nil, hls.CodecNotFoundError{Codec: codec}
	case hlssource.ErrNoManifest:
		if o.SongID != "" {
			return nil, fmt.Errorf("song %s: %w", o.SongID, ErrNoEnhancedHLS)
		}
		return nil, ErrNoEnhancedHLS
	default:
		return nil, err
	}
}
