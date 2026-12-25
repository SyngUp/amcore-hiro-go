package hls

import (
	"bufio"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// MediaPlaylist holds the parsed metadata of a FairPlay HLS media playlist
// (both VOD audio tracks and live-radio CMAF streams).
type MediaPlaylist struct {
	// MediaURI is the first resolved #EXT-X-MAP URI (typically the fragmented MP4 file).
	MediaURI string
	// MapRange is the parsed #EXT-X-MAP BYTERANGE attribute, or nil when absent.
	MapRange *ByteRange
	// HeadLen is the length in bytes of the initialization segment (ftyp+moov)
	// when #EXT-X-MAP declares a BYTERANGE starting at offset 0 (or no offset); 0 otherwise.
	HeadLen int
	// Keys starts with PrefetchKey followed by unique FairPlay skd:// key URIs in
	// playlist appearance order. Non-FairPlay keys (Widevine, PlayReady) are ignored.
	Keys []string
	// Duration is the sum of positive #EXTINF segment durations in seconds.
	Duration float64
	// TargetDuration is the parsed #EXT-X-TARGETDURATION value in seconds.
	TargetDuration float64
	// MediaSequence is the parsed #EXT-X-MEDIA-SEQUENCE starting sequence number.
	MediaSequence int64
	// EndList reports whether #EXT-X-ENDLIST appeared in the playlist.
	EndList bool
	// Segments lists every media segment in playlist order with its resolved URI,
	// active FairPlay KeyURI, active #EXT-X-MAP, optional ByteRange, and Duration.
	Segments []Segment
}

// isFairPlayKey reports whether an #EXT-X-KEY attribute map declares an Apple
// FairPlay key (KEYFORMAT="com.apple.streamingkeydelivery", or empty KEYFORMAT
// with an skd:// URI) using SAMPLE-AES (or unspecified METHOD).
// Widevine and PlayReady key declarations return false so they never replace or
// pollute the active FairPlay key context.
func isFairPlayKey(attrs map[string]string) bool {
	uri := attrs["URI"]
	if !strings.HasPrefix(uri, "skd://") {
		return false
	}
	format := attrs["KEYFORMAT"]
	if format != "" && !strings.EqualFold(format, FairPlayKeyFormat) {
		return false
	}
	method := attrs["METHOD"]
	if method != "" && !strings.EqualFold(method, "SAMPLE-AES") && !strings.EqualFold(method, "SAMPLE-AES-CTR") {
		return false
	}
	return true
}

// ParseMediaPlaylist parses a FairPlay-encrypted HLS media playlist (ALAC, AAC,
// HE-AAC, xHE-AAC, binaural, downmix, E-AC-3, AC-3, and live-radio CMAF).
//
// Multi-DRM playlists declaring Widevine or PlayReady #EXT-X-KEY lines alongside
// FairPlay are handled cleanly: only FairPlay keys (KEYFORMAT="com.apple.streamingkeydelivery"
// or empty KEYFORMAT with skd:// URI and SAMPLE-AES method) update the active key
// context and are collected into Keys.
func ParseMediaPlaylist(body, baseURL string) (MediaPlaylist, error) {
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)

	out := MediaPlaylist{
		Keys: []string{PrefetchKey},
	}

	var currentKey string
	var currentKeyIV string
	var currentKeyMethod string
	var currentMapURI string
	var currentMapRange *ByteRange
	var pendingDur float64
	var pendingRange *ByteRange
	var pendingPDT string
	var pendingDiscont bool
	var seqOffset uint64

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
			raw := strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:"))
			if f, err := strconv.ParseFloat(raw, 64); err == nil && f > 0 && !math.IsNaN(f) && !math.IsInf(f, 0) {
				out.TargetDuration = f
			}
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			raw := strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"))
			if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 0 {
				out.MediaSequence = n
			}
		case line == "#EXT-X-ENDLIST":
			out.EndList = true
		case line == "#EXT-X-DISCONTINUITY":
			pendingDiscont = true
		case strings.HasPrefix(line, "#EXT-X-PROGRAM-DATE-TIME:"):
			pendingPDT = strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-PROGRAM-DATE-TIME:"))
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			attrs := ParseAttrs(strings.TrimPrefix(line, "#EXT-X-KEY:"))
			if strings.EqualFold(attrs["METHOD"], "NONE") {
				currentKey = ""
				currentKeyIV = ""
				currentKeyMethod = ""
				continue
			}
			if isFairPlayKey(attrs) {
				uri := attrs["URI"]
				currentKey = uri
				currentKeyIV = attrs["IV"]
				currentKeyMethod = attrs["METHOD"]
				if !slices.Contains(out.Keys, uri) {
					out.Keys = append(out.Keys, uri)
				}
			}
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			attrs := ParseAttrs(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			var brPtr *ByteRange
			if raw := attrs["BYTERANGE"]; raw != "" {
				br, err := ParseByteRange(raw)
				if err != nil {
					return MediaPlaylist{}, err
				}
				brCopy := br
				brPtr = &brCopy
			}
			if u := attrs["URI"]; u != "" {
				resolved := ResolveMediaURL(baseURL, u)
				currentMapURI = resolved
				currentMapRange = brPtr
				if out.MediaURI == "" {
					out.MediaURI = resolved
					out.MapRange = brPtr
					if brPtr != nil && (!brPtr.HasOffset || brPtr.Offset == 0) && brPtr.Length <= math.MaxInt {
						out.HeadLen = int(brPtr.Length)
					}
				}
			}
		case strings.HasPrefix(line, "#EXTINF:"):
			raw := strings.TrimPrefix(line, "#EXTINF:")
			raw, _, _ = strings.Cut(raw, ",")
			if f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil && f > 0 && !math.IsNaN(f) && !math.IsInf(f, 0) {
				pendingDur = f
				if sum := out.Duration + f; !math.IsInf(sum, 0) {
					out.Duration = sum
				}
			}
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			raw := strings.TrimPrefix(line, "#EXT-X-BYTERANGE:")
			br, err := ParseByteRange(raw)
			if err != nil {
				return MediaPlaylist{}, err
			}
			pendingRange = &br
		case strings.HasPrefix(line, "#"):
			continue
		default:
			segURI := ResolveMediaURL(baseURL, line)
			if err := resolveImplicitByteRange(pendingRange, segURI, out.Segments, currentMapURI, currentMapRange); err != nil {
				return MediaPlaylist{}, err
			}
			if seqOffset > uint64(math.MaxInt64-out.MediaSequence) {
				return MediaPlaylist{}, fmt.Errorf("hls: media sequence overflow")
			}
			out.Segments = append(out.Segments, Segment{
				URI:             segURI,
				KeyURI:          currentKey,
				KeyIV:           currentKeyIV,
				KeyMethod:       currentKeyMethod,
				MapURI:          currentMapURI,
				MapRange:        currentMapRange,
				ByteRange:       pendingRange,
				Duration:        pendingDur,
				MediaSequence:   out.MediaSequence + int64(seqOffset),
				ProgramDateTime: pendingPDT,
				Discontinuity:   pendingDiscont,
			})
			seqOffset++
			pendingDur = 0
			pendingRange = nil
			pendingPDT = ""
			pendingDiscont = false
		}
	}
	if err := sc.Err(); err != nil {
		return MediaPlaylist{}, err
	}
	if out.MediaURI == "" {
		return MediaPlaylist{}, ErrNoMediaURI
	}
	return out, nil
}

// resolveImplicitByteRange resolves an #EXT-X-BYTERANGE tag with an omitted
// @offset per RFC 8216 §4.3.2.2: the sub-range begins at the byte immediately
// following the previous media segment's sub-range on the same resource (or
// after #EXT-X-MAP's byte range when it is the first segment on that resource).
func resolveImplicitByteRange(br *ByteRange, segURI string, segments []Segment, mapURI string, mapRange *ByteRange) error {
	if br == nil || br.HasOffset {
		return nil
	}
	for i := len(segments) - 1; i >= 0; i-- {
		if segments[i].URI == segURI {
			if prev := segments[i].ByteRange; prev != nil {
				if prev.Offset > math.MaxInt64-prev.Length {
					return fmt.Errorf("hls: byte range offset overflow")
				}
				nextOff := prev.Offset + prev.Length
				if nextOff > math.MaxInt64-br.Length {
					return fmt.Errorf("hls: byte range overflow")
				}
				br.Offset = nextOff
			}
			return nil
		}
	}
	if mapRange != nil && mapURI == segURI {
		if mapRange.Offset > math.MaxInt64-mapRange.Length {
			return fmt.Errorf("hls: byte range offset overflow")
		}
		nextOff := mapRange.Offset + mapRange.Length
		if nextOff > math.MaxInt64-br.Length {
			return fmt.Errorf("hls: byte range overflow")
		}
		br.Offset = nextOff
	}
	return nil
}
