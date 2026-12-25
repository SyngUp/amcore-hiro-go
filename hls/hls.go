// Package hls parses Apple Music audio and animated-cover video HLS playlists.
//
// It unifies master and media playlist parsing across native FairPlay HLS
// (ALAC, AAC stereo/mono, HE-AAC stereo/mono, AAC/HE binaural & downmix,
// Dolby Atmos E-AC-3, AC-3, xHE-AAC, live radio CMAF) and unencrypted
// animated-cover video streams.
package hls

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	// PrefetchKey is Apple Music's universal FairPlay prefetch key URI.
	// It is always prepended to FairPlay media playlist key lists (index 0)
	// and requested from key servers with adamId "0".
	PrefetchKey = "skd://itunes.apple.com/P000000000/s1/e1"

	// FairPlayKeyFormat is the HLS KEYFORMAT value identifying Apple FairPlay.
	FairPlayKeyFormat = "com.apple.streamingkeydelivery"
)

// Supported audio codec identifiers for master playlist selection.
const (
	CodecALAC        = "alac"
	CodecAAC         = "aac"
	CodecHE          = "he"
	CodecXHE         = "xhe"
	CodecAACBinaural = "aac-binaural"
	CodecAACDownmix  = "aac-downmix"
	CodecHEBinaural  = "he-binaural"
	CodecHEDownmix   = "he-downmix"
	CodecEC3         = "ec3"
	CodecAC3         = "ac3"
)

var (
	// ErrCodecNotFound indicates the requested codec is not present in the master playlist.
	ErrCodecNotFound = errors.New("hls: codec not found in manifest")

	// ErrNoMediaURI indicates a media playlist does not declare an EXT-X-MAP URI.
	ErrNoMediaURI = errors.New("hls: manifest has no EXT-X-MAP media URI")

	// ErrNoVariants indicates a master playlist contains no stream variants.
	ErrNoVariants = errors.New("hls: no variants in master playlist")

	// ErrNoSegments indicates a media playlist contains no segments or map entries.
	ErrNoSegments = errors.New("hls: media playlist has no segments")

	// ErrEncryptedStream indicates an unexpected encrypted video stream.
	ErrEncryptedStream = errors.New("hls: encrypted video stream")
)

// CodecNotFoundError reports that no variant matched the requested audio codec
// (or quality limits). It unwraps to ErrCodecNotFound and marks itself
// non-retryable for download pipelines.
type CodecNotFoundError struct {
	Codec string
}

func (e CodecNotFoundError) Error() string {
	return fmt.Sprintf("codec %s not found in manifest", e.Codec)
}

// Unwrap returns ErrCodecNotFound so callers can match with errors.Is.
func (e CodecNotFoundError) Unwrap() error {
	return ErrCodecNotFound
}

// NonRetryable reports that retrying the same manifest cannot supply the missing codec.
func (e CodecNotFoundError) NonRetryable() bool {
	return true
}

// ByteRange represents an HLS BYTERANGE specification ("length@offset" or "length").
type ByteRange struct {
	Length    int64
	Offset    int64
	HasOffset bool
}

// Segment is one media segment entry in an HLS media playlist.
type Segment struct {
	URI             string
	KeyURI          string
	KeyIV           string
	KeyMethod       string
	DRMKeys         []DRMKey
	MapURI          string
	MapRange        *ByteRange
	ByteRange       *ByteRange
	Duration        float64
	MediaSequence   int64
	ProgramDateTime string
	Discontinuity   bool
}

// IsMasterPlaylist reports whether body looks like an HLS master playlist
// (declaring #EXT-X-STREAM-INF or #EXT-X-MEDIA tags).
func IsMasterPlaylist(body string) bool {
	for _, line := range strings.Split(body, "\n") {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "#EXT-X-STREAM-INF:") || strings.HasPrefix(s, "#EXT-X-MEDIA:") {
			return true
		}
	}
	return false
}

// ParseAttrs parses an HLS attribute list (key=value pairs separated by commas).
// Quoted values preserve commas and equals signs inside quotes and have outer
// quotes stripped. Empty keys are ignored; empty values are retained.
func ParseAttrs(v string) map[string]string {
	out := make(map[string]string)
	var key, val strings.Builder
	inKey := true
	inQuote := false
	flush := func() {
		k := strings.TrimSpace(key.String())
		value := strings.Trim(strings.TrimSpace(val.String()), `"`)
		if k != "" {
			out[k] = value
		}
		key.Reset()
		val.Reset()
		inKey = true
	}
	for _, r := range v {
		switch {
		case inKey && r == '=':
			inKey = false
		case !inKey && r == '"':
			inQuote = !inQuote
			val.WriteRune(r)
		case !inKey && r == ',' && !inQuote:
			flush()
		case inKey:
			key.WriteRune(r)
		default:
			val.WriteRune(r)
		}
	}
	flush()
	return out
}

// ResolveURL resolves ref against base using RFC 3986 reference resolution.
// If ref is already absolute, or if either URL cannot be parsed, ref is returned unchanged.
func ResolveURL(base, ref string) string {
	r, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	if r.IsAbs() {
		return ref
	}
	b, err := url.Parse(base)
	if err != nil {
		return ref
	}
	return b.ResolveReference(r).String()
}

// ResolveMediaURL resolves a media-playlist relative reference against base,
// preserving base's query string when ref is a same-host relative reference
// without its own query (or explicit empty "?"). Apple Music MV media playlists
// sign the playlist URL with an accessKey query and reference segments and init
// maps by relative filename.
func ResolveMediaURL(base, ref string) string {
	r, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	if r.IsAbs() {
		return ref
	}
	b, err := url.Parse(base)
	if err != nil {
		return ResolveURL(base, ref)
	}
	joined := b.ResolveReference(r)
	if r.Host == "" && r.RawQuery == "" && !r.ForceQuery &&
		joined.RawQuery == "" && b.RawQuery != "" &&
		strings.EqualFold(joined.Host, b.Host) {
		joined.RawQuery = b.RawQuery
	}
	return joined.String()
}

// ParseByteRange parses an HLS BYTERANGE attribute value of the form
// "<length>@<offset>" or "<length>".
func ParseByteRange(raw string) (ByteRange, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ByteRange{}, fmt.Errorf("hls: empty byte range")
	}
	lenStr, offStr, hasOffset := strings.Cut(raw, "@")
	length, err := strconv.ParseInt(strings.TrimSpace(lenStr), 10, 64)
	if err != nil || length < 0 {
		return ByteRange{}, fmt.Errorf("hls: invalid byte range %q", raw)
	}
	br := ByteRange{Length: length, HasOffset: hasOffset}
	if hasOffset {
		offset, err := strconv.ParseInt(strings.TrimSpace(offStr), 10, 64)
		if err != nil || offset < 0 || offset > math.MaxInt64-length {
			return ByteRange{}, fmt.Errorf("hls: invalid byte range offset in %q", raw)
		}
		br.Offset = offset
	}
	return br, nil
}

var groupBitRatePattern = regexp.MustCompile(`^audio-(?:HE-)?(?:stereo|mono)-(\d{2,3})(?:-|$)`)

// GroupBitRate returns the nominal bitrate in bits per second encoded in an
// Apple Music AAC audio group ID (e.g. "audio-stereo-256-binaural" -> 256000,
// "audio-HE-stereo-64" -> 64000), or 0 for non-AAC groups such as ALAC.
func GroupBitRate(audioGroup string) int {
	m := groupBitRatePattern.FindStringSubmatch(audioGroup)
	if len(m) != 2 {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n * 1000
}

func atoi(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
