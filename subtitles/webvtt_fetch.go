package subtitles

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/SyngUp/amcore-hiro-go/hls"
)

// WebVTTFetchOptions configures [FetchHLSWebVTTSegmentsWithOptions] and
// [FetchHLSWebVTTWithOptions].
type WebVTTFetchOptions struct {
	// HTTPClient performs playlist and segment requests. Defaults to http.DefaultClient.
	HTTPClient *http.Client
	// Headers are copied onto outbound CDN requests (except Range).
	Headers http.Header
	// FetchPlaylist optionally overrides how the top-level playlist URL is
	// downloaded (for example, to reuse a caller's route-aware playlist fetcher).
	FetchPlaylist func(ctx context.Context, rawURL string) (string, error)
	// WebVTT configures optional X-TIMESTAMP-MAP MediaOrigin rebasing and MaxDuration clamping.
	WebVTT WebVTTOptions
}

// FetchHLSWebVTTSegments downloads the raw WebVTT segment text(s) for an HLS
// WebVTT subtitle rendition (or direct .vtt URL) without rebasing timestamps,
// allowing callers to re-apply X-TIMESTAMP-MAP rebasing once the paired video
// fragment's tfdt presentation origin is observed.
func FetchHLSWebVTTSegments(ctx context.Context, hc *http.Client, playlistURL string) ([]string, error) {
	return FetchHLSWebVTTSegmentsWithOptions(ctx, playlistURL, WebVTTFetchOptions{HTTPClient: hc})
}

// FetchHLSWebVTTSegmentsWithOptions downloads the raw WebVTT segment text(s)
// for playlistURL (direct .vtt or HLS media playlist), preserving same-origin
// signed query parameters and validating byte ranges via [hls.FetchResourceWithOptions].
func FetchHLSWebVTTSegmentsWithOptions(ctx context.Context, playlistURL string, opts WebVTTFetchOptions) ([]string, error) {
	playlistURL = strings.TrimSpace(playlistURL)
	if playlistURL == "" {
		return nil, nil
	}
	resOpts := hls.ResourceOptions{
		HTTPClient: opts.HTTPClient,
		Headers:    opts.Headers,
	}
	var body string
	if opts.FetchPlaylist != nil {
		var err error
		body, err = opts.FetchPlaylist(ctx, playlistURL)
		if err != nil {
			return nil, err
		}
	} else {
		raw, err := hls.FetchResourceWithOptions(ctx, playlistURL, nil, resOpts)
		if err != nil {
			return nil, err
		}
		body = string(raw)
	}
	if strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(body, "\uFEFF")), "WEBVTT") {
		return []string{body}, nil
	}
	pl, err := hls.ParseEncryptedMediaPlaylist(body, playlistURL)
	if err != nil {
		return nil, err
	}
	if len(pl.Segments) == 0 {
		return nil, nil
	}
	type mapCacheKey struct {
		url      string
		hasRange bool
		offset   int64
		length   int64
	}
	mapHeaders := make(map[mapCacheKey]string)
	segments := make([]string, 0, len(pl.Segments))
	for _, seg := range pl.Segments {
		// Per RFC 8216 §4.3.2.5, EXT-X-MAP applies only to segments declared
		// after it (never retroactively from pl.InitURI to earlier segments).
		mapURI := seg.MapURI
		mapRange := seg.MapRange
		var headerText string
		if mapURI != "" {
			mapURL := hls.ResourceURL(playlistURL, mapURI)
			mk := mapCacheKey{url: mapURL}
			if mapRange != nil {
				mk.hasRange = true
				mk.offset = mapRange.Offset
				mk.length = mapRange.Length
			}
			var cached bool
			headerText, cached = mapHeaders[mk]
			if !cached {
				mb, err := hls.FetchResourceWithOptions(ctx, mapURL, mapRange, resOpts)
				if err != nil {
					return nil, err
				}
				headerText = strings.TrimRight(strings.TrimPrefix(string(mb), "\uFEFF"), "\r\n")
				mapHeaders[mk] = headerText
			}
		}
		segURL := hls.ResourceURL(playlistURL, seg.URI)
		sb, err := hls.FetchResourceWithOptions(ctx, segURL, seg.ByteRange, resOpts)
		if err != nil {
			// Per RFC 8216 §3.5, a cue-less WebVTT segment covered by a valid
			// EXT-X-MAP common header may legitimately return an empty 200 body.
			if headerText != "" && seg.ByteRange == nil && errors.Is(err, hls.ErrEmptyResponse) {
				continue
			}
			return nil, err
		}
		segText := string(sb)
		if headerText != "" {
			segText = headerText + "\n\n" + strings.TrimPrefix(segText, "\uFEFF")
		}
		segments = append(segments, segText)
	}
	return segments, nil
}

// FetchHLSWebVTT downloads and merges an HLS WebVTT subtitle rendition (or
// direct .vtt URL) into normalized cues.
func FetchHLSWebVTT(ctx context.Context, hc *http.Client, playlistURL string) ([]Cue, error) {
	return FetchHLSWebVTTWithOrigin(ctx, hc, playlistURL, nil)
}

// FetchHLSWebVTTWithOrigin downloads and merges an HLS WebVTT subtitle
// rendition, rebasing X-TIMESTAMP-MAP timestamps against mediaOrigin when non-nil.
func FetchHLSWebVTTWithOrigin(ctx context.Context, hc *http.Client, playlistURL string, mediaOrigin *time.Duration) ([]Cue, error) {
	return FetchHLSWebVTTWithOptions(ctx, playlistURL, WebVTTFetchOptions{
		HTTPClient: hc,
		WebVTT:     WebVTTOptions{MediaOrigin: mediaOrigin},
	})
}

// FetchHLSWebVTTWithOptions downloads, optionally rebases, and merges an HLS
// WebVTT subtitle rendition (or direct .vtt URL).
func FetchHLSWebVTTWithOptions(ctx context.Context, playlistURL string, opts WebVTTFetchOptions) ([]Cue, error) {
	segments, err := FetchHLSWebVTTSegmentsWithOptions(ctx, playlistURL, opts)
	if err != nil || len(segments) == 0 {
		return nil, err
	}
	return MergeWebVTTSegmentsWithOptions(segments, opts.WebVTT), nil
}

// AnnotateClosedCaptionTracks returns a shallow copy of tracks enriched with
// language, name, and forced flags from master's #EXT-X-MEDIA TYPE=CLOSED-CAPTIONS
// declarations for ccGroup (falling back to all CC renditions when ccGroup has none).
func AnnotateClosedCaptionTracks(tracks []Track, master *hls.MasterPlaylist, ccGroup string) []Track {
	if len(tracks) == 0 || master == nil {
		return tracks
	}
	ccs := master.ClosedCaptionRenditions(ccGroup)
	if len(ccs) == 0 {
		ccs = master.ClosedCaptionRenditions("")
	}
	if len(ccs) == 0 {
		return tracks
	}
	out := make([]Track, len(tracks))
	copy(out, tracks)
	for i := range out {
		if i >= len(ccs) {
			break
		}
		if ccs[i].Language != "" {
			out[i].Language = ccs[i].Language
		}
		if ccs[i].Name != "" {
			out[i].Name = ccs[i].Name
		}
		out[i].Forced = ccs[i].Forced
	}
	return out
}
