package playback

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/hls"
)

const (
	// webALACMaxSampleRate is the highest ALAC sample rate reliably advertised
	// in public catalog extendedAssetUrls.enhancedHls manifests. Above 48 kHz
	// (88.2 / 96 / 192 kHz Hi-Res), catalog manifests sometimes omit the top
	// rendition whereas native subPlaybackDispatch lists it.
	webALACMaxSampleRate = 48000

	maxEnhancedPlaylistBytes int64 = 1 << 20
)

// ErrNoEnhancedHLS reports that neither a catalog enhancedHls URL nor a native
// device manifest URL was available for the requested song.
var ErrNoEnhancedHLS = errors.New("playback: no enhanced HLS manifest URL available")

// WantsDeviceManifest reports whether requesting codec with an ALAC ceiling of
// (maxSampleRate, maxBitDepth) may require the native device master playlist
// (subPlaybackDispatch) rather than relying solely on the catalog's public
// extendedAssetUrls.enhancedHls fast path.
//
// Standard AAC, HE-AAC, xHE-AAC, Dolby Atmos/AC-3, spatial binaural/downmix,
// and ALAC capped at <= 48 kHz match across both manifests, so they return
// false. Uncapped ALAC (maxSampleRate <= 0) or Hi-Res ALAC caps (> 48 kHz)
// return true because catalog enhancedHls may omit > 48 kHz tiers.
func WantsDeviceManifest(codec string, maxSampleRate, maxBitDepth int) bool {
	_ = maxBitDepth
	if hls.NormalizeAudioCodec(codec) != hls.CodecALAC {
		return false
	}
	return maxSampleRate <= 0 || maxSampleRate > webALACMaxSampleRate
}

// ALACSatisfiesCeiling reports whether variants (typically parsed from catalog
// extendedAssetUrls.enhancedHls) already contain an ALAC rendition satisfying
// the caller's (maxSampleRate, maxBitDepth) ceiling, allowing callers to skip
// a native subPlaybackDispatch round-trip.
func ALACSatisfiesCeiling(variants []hls.AudioVariant, maxSampleRate, maxBitDepth int) bool {
	return hls.MasterSatisfiesALAC(variants, maxSampleRate, maxBitDepth)
}

// EnhancedSelectOptions configures [SelectEnhancedStream].
type EnhancedSelectOptions struct {
	// SongID is the catalog Adam ID being resolved (used for diagnostics).
	SongID string
	// Codec is the requested HLS audio codec (e.g. "alac", "aac", "ec3", "aac-binaural").
	Codec string
	// EnhancedHLS is the optional public catalog extendedAssetUrls.enhancedHls
	// master playlist URL. When non-empty, SelectEnhancedStream inspects it over
	// CDN before calling DeviceManifest.
	EnhancedHLS string
	// HiResLossless hints that the catalog advertises hi-res-lossless (> 48 kHz)
	// for this song. When true and WantsDeviceManifest returns true, the catalog
	// manifest is accepted only if ALACSatisfiesCeiling holds; otherwise
	// SelectEnhancedStream escalates to DeviceManifest.
	HiResLossless bool
	// MaxSampleRate caps ALAC variant selection in Hz (0 = uncapped).
	MaxSampleRate int
	// MaxBitDepth caps ALAC variant selection in bits (0 = uncapped).
	MaxBitDepth int
	// MaxBitRate caps the advertised encoded bit rate (bits/s).
	MaxBitRate int

	// HTTPClient fetches master and media playlists when FetchText is nil.
	// Defaults to http.DefaultClient when both FetchText and HTTPClient are nil.
	HTTPClient *http.Client
	// FetchText optionally overrides playlist HTTP fetching (for custom headers,
	// rate limiting, or testing).
	FetchText func(ctx context.Context, rawURL string) (string, error)

	// DeviceManifest resolves the native device master playlist URL (e.g. via
	// amcore.Manager.M3U8). Optional when EnhancedHLS satisfies the request.
	DeviceManifest func(ctx context.Context) (string, error)
	// InvalidateDeviceManifest evicts a stale cached device master playlist URL
	// (e.g. via amcore.Manager.InvalidateM3U8) so SelectEnhancedStream can retry
	// once with a fresh URL.
	InvalidateDeviceManifest func(ctx context.Context)

	// WebPlaybackFallback optionally resolves FairPlay HLS AAC media playlist
	// variants (via webPlayback 30:cbcp256 / 34:cbcp64) when neither catalog
	// EnhancedHLS nor DeviceManifest supplies an HLS master playlist. Invoked
	// only for AAC / HE-AAC codecs; other codecs return hls.CodecNotFoundError
	// so callers can fall back cleanly to AAC.
	WebPlaybackFallback func(ctx context.Context) ([]hls.AudioVariant, error)
}

// EnhancedSelection holds the chosen HLS audio rendition and parsed media playlist.
type EnhancedSelection struct {
	MasterURL string
	Variant   hls.AudioVariant
	Media     hls.MediaPlaylist
	MediaURI  string
	Keys      []string // Filtered via hls.FilterKeysForCodec
	Source    string   // "catalog", "device", or "webplayback"
}

// SelectEnhancedStream selects an HLS audio stream and parses its media playlist.
//
// Resolution strategy:
//  1. If EnhancedHLS is provided and either HiResLossless is false or
//     WantsDeviceManifest returns false, try EnhancedHLS directly over CDN
//     (zero StoreGate cost). On error (when DeviceManifest is provided and ctx
//     is not canceled), fall back to DeviceManifest.
//  2. If EnhancedHLS is provided and HiResLossless && WantsDeviceManifest are
//     both true, inspect EnhancedHLS first over CDN: when ALACSatisfiesCeiling
//     holds (e.g. 192 kHz/24-bit uncapped or 96 kHz/24-bit under a 96 kHz cap),
//     use EnhancedHLS and skip DeviceManifest entirely.
//  3. Otherwise resolve DeviceManifest. If fetching/parsing the device manifest
//     fails with a retryable error (not context cancellation and not
//     hls.ErrCodecNotFound) and InvalidateDeviceManifest is provided, evict the
//     stale URL and retry once with a fresh DeviceManifest URL.
func SelectEnhancedStream(ctx context.Context, opts EnhancedSelectOptions) (*EnhancedSelection, error) {
	codec := hls.NormalizeAudioCodec(opts.Codec)
	if !hls.KnownAudioCodec(codec) {
		return nil, hls.CodecNotFoundError{Codec: opts.Codec}
	}

	fetch := opts.FetchText
	if fetch == nil {
		hc := opts.HTTPClient
		if hc == nil {
			hc = http.DefaultClient
		}
		fetch = func(fctx context.Context, rawURL string) (string, error) {
			return fetchEnhancedText(fctx, hc, rawURL)
		}
	}

	selectOpts := hls.SelectOptions{
		MaxSampleRate: opts.MaxSampleRate,
		MaxBitDepth:   opts.MaxBitDepth,
		MaxBitRate:    opts.MaxBitRate,
	}

	extractFromVariant := func(masterURL, source string, selected hls.AudioVariant) (*EnhancedSelection, error) {
		mediaBody, err := fetch(ctx, selected.URI)
		if err != nil {
			return nil, err
		}
		media, err := hls.ParseMediaPlaylist(mediaBody, selected.URI)
		if err != nil {
			return nil, err
		}
		keys := hls.FilterKeysForCodec(media.Keys, codec)
		if source == "webplayback" {
			keys = stripPrefetchKey(keys)
			if len(keys) == 0 {
				return nil, errors.New("webPlayback media playlist missing FairPlay content key")
			}
		}
		return &EnhancedSelection{
			MasterURL: masterURL,
			Variant:   selected,
			Media:     media,
			MediaURI:  media.MediaURI,
			Keys:      keys,
			Source:    source,
		}, nil
	}

	extractFromVariants := func(masterURL, source string, variants []hls.AudioVariant) (*EnhancedSelection, error) {
		selected, err := hls.SelectAudioVariant(variants, codec, selectOpts)
		if err != nil {
			return nil, err
		}
		return extractFromVariant(masterURL, source, selected)
	}

	extractFromMaster := func(masterURL, source string) (*EnhancedSelection, error) {
		masterBody, err := fetch(ctx, masterURL)
		if err != nil {
			return nil, err
		}
		variants := hls.ParseAudioMaster(masterBody, masterURL)
		return extractFromVariants(masterURL, source, variants)
	}

	webURL := strings.TrimSpace(opts.EnhancedHLS)
	wantsDevice := webURL == "" || (opts.HiResLossless && WantsDeviceManifest(codec, opts.MaxSampleRate, opts.MaxBitDepth))

	var webVariants []hls.AudioVariant
	if !wantsDevice {
		sel, err := extractFromMaster(webURL, "catalog")
		if err == nil {
			return sel, nil
		}
		if ctx.Err() != nil || opts.DeviceManifest == nil {
			return nil, fmt.Errorf("select %s media: %w", codec, err)
		}
	} else if webURL != "" {
		masterBody, webErr := fetch(ctx, webURL)
		if webErr == nil {
			webVariants = hls.ParseAudioMaster(masterBody, webURL)
			if ALACSatisfiesCeiling(webVariants, opts.MaxSampleRate, opts.MaxBitDepth) {
				sel, err := extractFromVariants(webURL, "catalog", webVariants)
				if err == nil {
					return sel, nil
				}
				if ctx.Err() != nil || opts.DeviceManifest == nil {
					return nil, fmt.Errorf("select %s media: %w", codec, err)
				}
			}
		} else if ctx.Err() != nil {
			return nil, fmt.Errorf("select %s media: %w", codec, webErr)
		}
	}

	noEnhancedErr := func() error {
		if opts.SongID != "" {
			return fmt.Errorf("song %s: %w", opts.SongID, ErrNoEnhancedHLS)
		}
		return ErrNoEnhancedHLS
	}

	tryWebPlayback := func() (*EnhancedSelection, error) {
		if opts.WebPlaybackFallback == nil {
			return nil, noEnhancedErr()
		}
		if codec != hls.CodecAAC && codec != hls.CodecHE {
			return nil, fmt.Errorf("select %s media: %w", codec, hls.CodecNotFoundError{Codec: codec})
		}
		variants, wpErr := opts.WebPlaybackFallback(ctx)
		if wpErr != nil {
			return nil, fmt.Errorf("request webPlayback variants: %w", wpErr)
		}
		if len(variants) == 0 {
			return nil, noEnhancedErr()
		}
		sel, selErr := extractFromVariants("", "webplayback", variants)
		if selErr != nil && ctx.Err() == nil && !errors.Is(selErr, hls.ErrCodecNotFound) && opts.InvalidateDeviceManifest != nil {
			opts.InvalidateDeviceManifest(ctx)
			freshVariants, freshErr := opts.WebPlaybackFallback(ctx)
			if freshErr != nil {
				return nil, fmt.Errorf("request webPlayback variants: %w", freshErr)
			}
			if len(freshVariants) == 0 {
				return nil, noEnhancedErr()
			}
			sel, selErr = extractFromVariants("", "webplayback", freshVariants)
		}
		if selErr != nil {
			return nil, fmt.Errorf("select %s media: %w", codec, selErr)
		}
		return sel, nil
	}

	if opts.DeviceManifest == nil {
		if webVariants != nil {
			sel, err := extractFromVariants(webURL, "catalog", webVariants)
			if err == nil {
				return sel, nil
			}
			return nil, fmt.Errorf("select %s media: %w", codec, err)
		}
		return tryWebPlayback()
	}

	masterURL, err := opts.DeviceManifest(ctx)
	if err != nil {
		if errors.Is(err, fairplay.ErrNoHLSPlaylist) {
			return tryWebPlayback()
		}
		return nil, fmt.Errorf("request device m3u8: %w", err)
	}
	masterURL = strings.TrimSpace(masterURL)
	if masterURL == "" {
		return tryWebPlayback()
	}

	var sel *EnhancedSelection
	if webVariants != nil && masterURL == webURL {
		sel, err = extractFromVariants(masterURL, "device", webVariants)
	} else {
		sel, err = extractFromMaster(masterURL, "device")
	}

	if err != nil && ctx.Err() == nil && !errors.Is(err, hls.ErrCodecNotFound) && opts.InvalidateDeviceManifest != nil {
		// Cached device master URL may have expired; invalidate and retry once.
		opts.InvalidateDeviceManifest(ctx)
		freshURL, freshErr := opts.DeviceManifest(ctx)
		if freshErr != nil {
			if errors.Is(freshErr, fairplay.ErrNoHLSPlaylist) {
				return tryWebPlayback()
			}
			return nil, fmt.Errorf("request device m3u8: %w", freshErr)
		}
		freshURL = strings.TrimSpace(freshURL)
		if freshURL == "" {
			return tryWebPlayback()
		}
		if freshURL != masterURL {
			sel, err = extractFromMaster(freshURL, "device")
			if err != nil && ctx.Err() == nil && !errors.Is(err, hls.ErrCodecNotFound) {
				opts.InvalidateDeviceManifest(ctx)
			}
		}
	}

	if err != nil {
		return nil, fmt.Errorf("select %s media: %w", codec, err)
	}
	return sel, nil
}

func fetchEnhancedText(ctx context.Context, hc *http.Client, rawURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return "", fmt.Errorf("GET %s: HTTP %d", rawURL, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxEnhancedPlaylistBytes+1))
	if err != nil {
		return "", err
	}
	if int64(len(data)) > maxEnhancedPlaylistBytes {
		return "", fmt.Errorf("playlist %s exceeds %d bytes", rawURL, maxEnhancedPlaylistBytes)
	}
	return string(data), nil
}

func stripPrefetchKey(keys []string) []string {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if k != "" && k != hls.PrefetchKey {
			out = append(out, k)
		}
	}
	return out
}
