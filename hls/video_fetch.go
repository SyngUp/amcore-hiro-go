package hls

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultMaxVideoPlaylistBytes caps one animated-cover HLS playlist fetch (1 MiB).
	DefaultMaxVideoPlaylistBytes int64 = 1 << 20

	// DefaultMaxVideoFileBytes caps one animated-cover video download (64 MiB).
	DefaultMaxVideoFileBytes int64 = 64 << 20

	// DefaultBalancedVideoShortPx is the target shorter-side resolution in pixels
	// used by VideoPreferBalanced (~768x768 square / ~664x886 tall).
	DefaultBalancedVideoShortPx = 640
)

var (
	// ErrVideoTooLarge reports a video rendition whose byte size exceeds MaxFileBytes.
	ErrVideoTooLarge = errors.New("hls: video rendition exceeds size limit")

	// ErrVideoStalled reports a video HTTP transfer that made no progress within StallTimeout.
	ErrVideoStalled = errors.New("hls: video transfer stalled")

	// ErrVideoPlaylistTooLarge reports an HLS playlist exceeding MaxPlaylistBytes.
	ErrVideoPlaylistTooLarge = errors.New("hls: video playlist exceeds size limit")
)

// VideoCodecPreference selects how SelectVideoVariant chooses an animated-cover
// video rendition from a parsed master playlist.
type VideoCodecPreference string

const (
	// VideoPreferHEVC chooses the highest-resolution HEVC (hvc1/hev1) rendition,
	// falling back to the highest H.264 (avc1/avc3) rendition and then to any
	// valid rendition when no HEVC stream is advertised.
	VideoPreferHEVC VideoCodecPreference = "hevc"

	// VideoPreferH264 chooses the highest-resolution H.264 (avc1/avc3) rendition.
	VideoPreferH264 VideoCodecPreference = "h264"

	// VideoPreferBalanced chooses a mid-resolution H.264 (avc1/avc3) rendition
	// targeting DefaultBalancedVideoShortPx on its shorter side via PickVideoByShortSide.
	VideoPreferBalanced VideoCodecPreference = "balanced"
)

// SelectVideoVariant picks one video rendition from variants according to pref.
// Variants with empty URIs or non-positive dimensions are ignored.
func SelectVideoVariant(variants []VideoVariant, pref VideoCodecPreference) (VideoVariant, bool) {
	valid := make([]VideoVariant, 0, len(variants))
	for _, v := range variants {
		if v.URI != "" && v.Width > 0 && v.Height > 0 {
			valid = append(valid, v)
		}
	}
	if len(valid) == 0 {
		return VideoVariant{}, false
	}

	switch VideoCodecPreference(strings.ToLower(strings.TrimSpace(string(pref)))) {
	case VideoPreferBalanced:
		avc := filterVideoCodec(valid, isAVCVideoCodec)
		if len(avc) == 0 {
			return VideoVariant{}, false
		}
		return PickVideoByShortSide(avc, DefaultBalancedVideoShortPx)
	case VideoPreferH264:
		avc := filterVideoCodec(valid, isAVCVideoCodec)
		if len(avc) == 0 {
			return VideoVariant{}, false
		}
		return pickHighestVideoVariant(avc), true
	default: // VideoPreferHEVC or empty
		if hevc := filterVideoCodec(valid, isHEVCVideoCodec); len(hevc) > 0 {
			return pickHighestVideoVariant(hevc), true
		}
		if avc := filterVideoCodec(valid, isAVCVideoCodec); len(avc) > 0 {
			return pickHighestVideoVariant(avc), true
		}
		return pickHighestVideoVariant(valid), true
	}
}

func filterVideoCodec(variants []VideoVariant, match func(string) bool) []VideoVariant {
	var out []VideoVariant
	for _, v := range variants {
		if match(v.Codecs) {
			out = append(out, v)
		}
	}
	return out
}

func hasVideoCodecPrefix(codecs string, prefixes ...string) bool {
	for _, part := range strings.Split(codecs, ",") {
		tok := strings.ToLower(strings.TrimSpace(part))
		for _, p := range prefixes {
			if strings.HasPrefix(tok, p) {
				return true
			}
		}
	}
	return false
}

func isHEVCVideoCodec(codecs string) bool { return hasVideoCodecPrefix(codecs, "hvc1", "hev1") }
func isAVCVideoCodec(codecs string) bool  { return hasVideoCodecPrefix(codecs, "avc1", "avc3") }

func pickHighestVideoVariant(variants []VideoVariant) VideoVariant {
	best := variants[0]
	for _, v := range variants[1:] {
		pa, pb := v.Width*v.Height, best.Width*best.Height
		if pa != pb {
			if pa > pb {
				best = v
			}
			continue
		}
		if v.Bandwidth != best.Bandwidth {
			if v.Bandwidth > best.Bandwidth {
				best = v
			}
			continue
		}
		if v.FrameRate > best.FrameRate {
			best = v
		}
	}
	return best
}

// VideoDownloadOptions configures HTTP fetching and downloading of animated-cover
// HLS playlists and fragmented MP4 renditions.
type VideoDownloadOptions struct {
	// HTTPClient performs HTTP requests. Defaults to http.DefaultClient when nil.
	HTTPClient *http.Client
	// Headers are copied onto every outbound HTTP request (except Range, which
	// is managed per byte-range piece).
	Headers http.Header
	// MaxPlaylistBytes caps playlist responses. Defaults to DefaultMaxVideoPlaylistBytes (1 MiB) when <= 0.
	MaxPlaylistBytes int64
	// MaxFileBytes caps total media bytes written across all pieces. Defaults to DefaultMaxVideoFileBytes (64 MiB) when <= 0.
	MaxFileBytes int64
	// StallTimeout aborts a transfer with ErrVideoStalled if no data arrives for
	// this duration. Non-positive values disable the stall watchdog.
	StallTimeout time.Duration
}

func (o VideoDownloadOptions) client() *http.Client {
	if o.HTTPClient != nil {
		return o.HTTPClient
	}
	return http.DefaultClient
}

func (o VideoDownloadOptions) maxPlaylistBytes() int64 {
	if o.MaxPlaylistBytes > 0 {
		return o.MaxPlaylistBytes
	}
	return DefaultMaxVideoPlaylistBytes
}

func (o VideoDownloadOptions) maxFileBytes() int64 {
	if o.MaxFileBytes > 0 {
		return o.MaxFileBytes
	}
	return DefaultMaxVideoFileBytes
}

// FetchVideoMaster fetches masterURL over HTTP and parses its video variants.
func FetchVideoMaster(ctx context.Context, masterURL string, opts VideoDownloadOptions) ([]VideoVariant, error) {
	body, err := fetchVideoText(ctx, masterURL, opts)
	if err != nil {
		return nil, err
	}
	return ParseVideoMaster(body, masterURL)
}

// FetchVideoMedia fetches an unencrypted video media playlist over HTTP and parses
// its merged byte-range pieces.
func FetchVideoMedia(ctx context.Context, mediaURL string, opts VideoDownloadOptions) (VideoMediaPlaylist, error) {
	body, err := fetchVideoText(ctx, mediaURL, opts)
	if err != nil {
		return VideoMediaPlaylist{}, err
	}
	return ParseVideoMedia(body, mediaURL)
}

// DownloadVideoVariant fetches variant's media playlist and streams its media
// pieces into w, enforcing opts.MaxFileBytes and opts.StallTimeout.
func DownloadVideoVariant(ctx context.Context, variant VideoVariant, w io.Writer, opts VideoDownloadOptions) (int64, error) {
	if strings.TrimSpace(variant.URI) == "" {
		return 0, errors.New("hls: empty video variant URI")
	}
	media, err := FetchVideoMedia(ctx, variant.URI, opts)
	if err != nil {
		return 0, err
	}
	return DownloadVideoMedia(ctx, media, w, opts)
}

// DownloadVideoMedia streams all pieces of media into w in order, supporting
// RFC 8216 Byte-Range requests, strict 206 Content-Range validation, automatic
// offset skipping when a server ignores Range and responds with 200 OK, total
// byte-budget enforcement, stall watchdog, and truncation detection.
func DownloadVideoMedia(ctx context.Context, media VideoMediaPlaylist, w io.Writer, opts VideoDownloadOptions) (int64, error) {
	if w == nil {
		return 0, errors.New("hls: nil writer")
	}
	if len(media.Pieces) == 0 {
		return 0, ErrNoSegments
	}
	maxBytes := opts.maxFileBytes()
	var written int64
	for _, piece := range media.Pieces {
		n, err := copyVideoPiece(ctx, opts, w, piece, maxBytes-written)
		written += n
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

func applyHeaders(dst, src http.Header) {
	for k, vals := range src {
		if strings.EqualFold(k, "Range") {
			continue
		}
		dst[http.CanonicalHeaderKey(k)] = append([]string(nil), vals...)
	}
}

func fetchVideoText(ctx context.Context, rawURL string, opts VideoDownloadOptions) (string, error) {
	reqCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var stallTimer *time.Timer
	if opts.StallTimeout > 0 {
		stallTimer = time.AfterFunc(opts.StallTimeout, func() { cancel(ErrVideoStalled) })
		defer stallTimer.Stop()
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	applyHeaders(req.Header, opts.Headers)

	resp, err := opts.client().Do(req)
	if err != nil {
		if errors.Is(context.Cause(reqCtx), ErrVideoStalled) {
			return "", fmt.Errorf("hls: fetch %s: %w", rawURL, ErrVideoStalled)
		}
		return "", err
	}
	defer resp.Body.Close()

	var reader io.Reader = resp.Body
	if stallTimer != nil {
		stallTimer.Reset(opts.StallTimeout)
		reader = newStallReaderWithTimer(resp.Body, opts.StallTimeout, stallTimer)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(reader, 64<<10))
		return "", fmt.Errorf("hls: GET %s: HTTP %d", rawURL, resp.StatusCode)
	}

	limit := opts.maxPlaylistBytes()
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		if errors.Is(context.Cause(reqCtx), ErrVideoStalled) {
			return "", fmt.Errorf("hls: read playlist %s: %w", rawURL, ErrVideoStalled)
		}
		return "", err
	}
	if int64(len(data)) > limit {
		return "", fmt.Errorf("hls: playlist %s exceeds %d bytes: %w", rawURL, limit, ErrVideoPlaylistTooLarge)
	}
	return string(data), nil
}

func copyVideoPiece(ctx context.Context, opts VideoDownloadOptions, w io.Writer, piece VideoPiece, budget int64) (int64, error) {
	if piece.Length == 0 {
		return 0, nil
	}
	if budget <= 0 {
		return 0, ErrVideoTooLarge
	}
	if piece.Length > 0 && piece.Length > budget {
		return 0, ErrVideoTooLarge
	}

	reqCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var stallTimer *time.Timer
	if opts.StallTimeout > 0 {
		stallTimer = time.AfterFunc(opts.StallTimeout, func() { cancel(ErrVideoStalled) })
		defer stallTimer.Stop()
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, piece.URI, nil)
	if err != nil {
		return 0, err
	}
	applyHeaders(req.Header, opts.Headers)
	if piece.Length > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", piece.Offset, piece.Offset+piece.Length-1))
	}

	resp, err := opts.client().Do(req)
	if err != nil {
		if errors.Is(context.Cause(reqCtx), ErrVideoStalled) {
			return 0, fmt.Errorf("hls: GET %s: %w", piece.URI, ErrVideoStalled)
		}
		return 0, err
	}
	defer resp.Body.Close()

	var body io.Reader = resp.Body
	if stallTimer != nil {
		stallTimer.Reset(opts.StallTimeout)
		body = newStallReaderWithTimer(resp.Body, opts.StallTimeout, stallTimer)
	}

	stallErr := func(err error) error {
		if errors.Is(context.Cause(reqCtx), ErrVideoStalled) {
			return fmt.Errorf("hls: video piece %s stalled after %s: %w", piece.URI, opts.StallTimeout, ErrVideoStalled)
		}
		return err
	}

	switch {
	case resp.StatusCode == http.StatusPartialContent:
		if piece.Length <= 0 {
			return 0, fmt.Errorf("hls: unexpected HTTP 206 for full-file request %s", piece.URI)
		}
		if err := validatePartialContentRange(resp.Header.Get("Content-Range"), piece.Offset, piece.Length); err != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
			return 0, fmt.Errorf("hls: GET %s: %w", piece.URI, err)
		}
	case resp.StatusCode == http.StatusOK && piece.Length > 0:
		// Origin ignored Range and returned the full representation; skip to Offset.
		if piece.Offset > 0 {
			if _, err := io.CopyN(io.Discard, body, piece.Offset); err != nil {
				if errors.Is(err, io.EOF) {
					return 0, fmt.Errorf("hls: video piece %s truncated before offset %d: %w", piece.URI, piece.Offset, io.ErrUnexpectedEOF)
				}
				return 0, stallErr(fmt.Errorf("hls: skip video offset %d on %s: %w", piece.Offset, piece.URI, err))
			}
		}
	case resp.StatusCode == http.StatusOK:
		// Full-file fetch.
	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
		return 0, fmt.Errorf("hls: GET %s: HTTP %d", piece.URI, resp.StatusCode)
	}

	if piece.Length > 0 {
		n, err := io.Copy(w, io.LimitReader(body, piece.Length))
		if err != nil {
			return n, stallErr(err)
		}
		if n < piece.Length {
			return n, fmt.Errorf("hls: video piece %s truncated (%d/%d bytes): %w", piece.URI, n, piece.Length, io.ErrUnexpectedEOF)
		}
		return n, nil
	}

	// Unbounded piece (Length < 0): copy up to budget, then probe 1 byte to detect overflow.
	n, err := io.Copy(w, io.LimitReader(body, budget))
	if err != nil {
		return n, stallErr(err)
	}
	if n == budget {
		var probe [1]byte
		pn, perr := body.Read(probe[:])
		if pn > 0 {
			return n, ErrVideoTooLarge
		}
		if perr != nil && !errors.Is(perr, io.EOF) {
			return n, stallErr(perr)
		}
	}
	return n, nil
}

// validatePartialContentRange verifies an HTTP 206 Content-Range header matches
// the requested [offset, offset+length-1] byte range (RFC 9110 §14.4).
func validatePartialContentRange(header string, offset, length int64) error {
	raw := strings.TrimSpace(header)
	if len(raw) < len("bytes ") || !strings.EqualFold(raw[:len("bytes ")], "bytes ") {
		return fmt.Errorf("invalid Content-Range %q", header)
	}
	spec := strings.TrimSpace(raw[len("bytes "):])
	rangePart, totalPart, ok := strings.Cut(spec, "/")
	if !ok {
		return fmt.Errorf("invalid Content-Range %q", header)
	}
	startStr, endStr, ok := strings.Cut(rangePart, "-")
	if !ok {
		return fmt.Errorf("invalid Content-Range %q", header)
	}
	start, err1 := strconv.ParseInt(startStr, 10, 64)
	end, err2 := strconv.ParseInt(endStr, 10, 64)
	wantEnd := offset + length - 1
	if err1 != nil || err2 != nil || start < 0 || end < 0 || start != offset || end != wantEnd {
		return fmt.Errorf("unexpected Content-Range %q, want bytes %d-%d/*", header, offset, wantEnd)
	}
	if totalPart != "*" {
		total, err := strconv.ParseInt(totalPart, 10, 64)
		if err != nil || total <= end {
			return fmt.Errorf("invalid Content-Range total %q", header)
		}
	}
	return nil
}

// stallReader wraps an io.Reader with a progress watchdog that fires onStall
// whenever no bytes are read for timeout.
type stallReader struct {
	r             io.Reader
	timeout       time.Duration
	resetInterval time.Duration
	timer         *time.Timer
	lastReset     time.Time
}

func newStallReaderWithTimer(r io.Reader, timeout time.Duration, timer *time.Timer) *stallReader {
	interval := min(timeout/4, time.Second)
	return &stallReader{
		r:             r,
		timeout:       timeout,
		resetInterval: interval,
		timer:         timer,
		lastReset:     time.Now(),
	}
}

func (s *stallReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		if now := time.Now(); now.Sub(s.lastReset) >= s.resetInterval {
			s.timer.Reset(s.timeout)
			s.lastReset = now
		}
	}
	return n, err
}

func (s *stallReader) Stop() {
	s.timer.Stop()
}
