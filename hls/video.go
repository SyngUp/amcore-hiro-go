package hls

import (
	"bufio"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// VideoVariant is one stream rendition declared in an HLS master playlist.
type VideoVariant struct {
	URI              string
	Width            int
	Height           int
	Resolution       string
	Codecs           string
	Audio            string
	Subtitles        string
	ClosedCaptions   string
	Bandwidth        int     // AVERAGE-BANDWIDTH if present, otherwise BANDWIDTH
	AverageBandwidth int     // Explicit AVERAGE-BANDWIDTH when declared
	FrameRate        float64 // FRAME-RATE, 0 when not specified
	HDCP             string  // HDCP-LEVEL attribute
	AllowedCPC       string  // ALLOWED-CPC attribute
	VideoRange       string  // VIDEO-RANGE attribute
}

// IsVideo reports whether v carries a video track.
func (v VideoVariant) IsVideo() bool {
	if v.Height > 0 {
		return true
	}
	low := strings.ToLower(v.Codecs)
	return strings.Contains(low, "avc1") || strings.Contains(low, "avc3") ||
		strings.Contains(low, "hvc1") || strings.Contains(low, "hev1") ||
		strings.Contains(low, "dvh1") || strings.Contains(low, "dvhe")
}

// IsHEVC reports whether v uses an HEVC or Dolby Vision video codec.
func (v VideoVariant) IsHEVC() bool {
	low := strings.ToLower(v.Codecs)
	return strings.Contains(low, "hvc1") || strings.Contains(low, "hev1") ||
		strings.Contains(low, "dvh1") || strings.Contains(low, "dvhe")
}

// IsAVC reports whether v uses an H.264/AVC video codec.
func (v VideoVariant) IsAVC() bool {
	low := strings.ToLower(v.Codecs)
	return strings.Contains(low, "avc1") || strings.Contains(low, "avc3")
}

// VideoCodec returns the first trimmed video codec token in v.Codecs matching
// an Apple Music video codec family (avc1, avc3, hvc1, hev1, dvh1, or dvhe),
// or "" when none is present.
func (v VideoVariant) VideoCodec() string {
	for raw := range strings.SplitSeq(v.Codecs, ",") {
		tok := strings.TrimSpace(raw)
		if tok != "" && isVideoCodecToken(tok) {
			return tok
		}
	}
	return ""
}

func isVideoCodecToken(tok string) bool {
	family, _, _ := strings.Cut(strings.ToLower(tok), ".")
	switch family {
	case "avc1", "avc3", "hvc1", "hev1", "dvh1", "dvhe":
		return true
	default:
		return false
	}
}

func isAudioCodecToken(tok string) bool {
	low := strings.ToLower(tok)
	switch {
	case low == "ec-3" || strings.HasPrefix(low, "ec-3.") || low == "ec+3" || strings.HasPrefix(low, "ec+3."):
		return true
	case low == "ac-3" || strings.HasPrefix(low, "ac-3."):
		return true
	case strings.HasPrefix(low, "mp4a"):
		return true
	case low == "alac" || low == "flac":
		return true
	default:
		return false
	}
}

// MediaRendition is an independent rendition entry parsed from an #EXT-X-MEDIA tag.
type MediaRendition struct {
	Type            string
	GroupID         string
	Name            string
	URI             string
	Language        string
	Channels        string
	InstreamID      string
	Default         bool
	Autoselect      bool
	Forced          bool
	Characteristics string
	StableID        string
}

// IsAudio reports whether r declares TYPE=AUDIO.
func (r MediaRendition) IsAudio() bool {
	return strings.EqualFold(r.Type, "AUDIO")
}

// IsSubtitles reports whether r declares TYPE=SUBTITLES.
func (r MediaRendition) IsSubtitles() bool {
	return strings.EqualFold(r.Type, "SUBTITLES")
}

// IsClosedCaptions reports whether r declares TYPE=CLOSED-CAPTIONS.
func (r MediaRendition) IsClosedCaptions() bool {
	return strings.EqualFold(r.Type, "CLOSED-CAPTIONS")
}

// IsSpatialDownmix reports whether r is an Atmos binaural or downmix render.
func (r MediaRendition) IsSpatialDownmix() bool {
	for _, tok := range strings.Split(strings.ToLower(r.GroupID), "-") {
		if tok == "downmix" || tok == "binaural" {
			return true
		}
	}
	for _, part := range strings.Split(r.Channels, "/") {
		switch strings.ToUpper(strings.TrimSpace(part)) {
		case "DOWNMIX", "BINAURAL":
			return true
		}
	}
	return false
}

// BitrateHint extracts a trailing numeric bitrate hint from r.GroupID, or 0.
func (r MediaRendition) BitrateHint() int {
	parts := strings.Split(r.GroupID, "-")
	for i := len(parts) - 1; i >= 0; i-- {
		if n, err := strconv.Atoi(parts[i]); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// MasterPlaylist holds all stream variants and independent #EXT-X-MEDIA
// renditions parsed from an HLS master playlist.
type MasterPlaylist struct {
	Variants []VideoVariant
	Media    []MediaRendition
}

// VideoPiece is a contiguous byte range of a video media file.
// Length < 0 indicates the entire file should be fetched.
type VideoPiece struct {
	URI    string
	Offset int64
	Length int64
}

// VideoMediaPlaylist holds the parsed initialization section and segments of an
// unencrypted animated-cover video media playlist.
type VideoMediaPlaylist struct {
	// Pieces contains ordered byte-range spans with contiguous ranges in the same
	// file merged together (Apple's animated covers typically collapse to one piece).
	Pieces []VideoPiece
	// Files contains unique resolved media file URLs in appearance order, for callers
	// that fetch each underlying MP4 file whole.
	Files []string
}

// ParseMasterPlaylist parses all #EXT-X-STREAM-INF variants and #EXT-X-MEDIA
// renditions of an HLS master playlist, resolving URIs against baseURL.
func ParseMasterPlaylist(body, baseURL string) (*MasterPlaylist, error) {
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	var out MasterPlaylist
	var pending *VideoVariant

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			attrs := ParseAttrs(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
			uri := attrs["URI"]
			if uri != "" {
				uri = ResolveMediaURL(baseURL, uri)
			}
			out.Media = append(out.Media, MediaRendition{
				Type:            attrs["TYPE"],
				GroupID:         attrs["GROUP-ID"],
				Name:            attrs["NAME"],
				URI:             uri,
				Language:        attrs["LANGUAGE"],
				Channels:        attrs["CHANNELS"],
				InstreamID:      attrs["INSTREAM-ID"],
				Default:         strings.EqualFold(attrs["DEFAULT"], "YES"),
				Autoselect:      strings.EqualFold(attrs["AUTOSELECT"], "YES"),
				Forced:          strings.EqualFold(attrs["FORCED"], "YES"),
				Characteristics: attrs["CHARACTERISTICS"],
				StableID:        attrs["STABLE-RENDITION-ID"],
			})
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			attrs := ParseAttrs(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			res := attrs["RESOLUTION"]
			w, h := parseResolution(res)
			avgBW := atoi(attrs["AVERAGE-BANDWIDTH"])
			bw := atoi(firstNonEmpty(attrs["AVERAGE-BANDWIDTH"], attrs["BANDWIDTH"]))
			fps, err := strconv.ParseFloat(attrs["FRAME-RATE"], 64)
			if err != nil || math.IsNaN(fps) || math.IsInf(fps, 0) || fps < 0 {
				fps = 0
			}
			pending = &VideoVariant{
				Width:            w,
				Height:           h,
				Resolution:       res,
				Codecs:           attrs["CODECS"],
				Audio:            attrs["AUDIO"],
				Subtitles:        attrs["SUBTITLES"],
				ClosedCaptions:   attrs["CLOSED-CAPTIONS"],
				Bandwidth:        bw,
				AverageBandwidth: avgBW,
				FrameRate:        fps,
				HDCP:             attrs["HDCP-LEVEL"],
				AllowedCPC:       attrs["ALLOWED-CPC"],
				VideoRange:       attrs["VIDEO-RANGE"],
			}
		case line == "" || strings.HasPrefix(line, "#"):
			continue
		case pending != nil:
			pending.URI = ResolveMediaURL(baseURL, line)
			out.Variants = append(out.Variants, *pending)
			pending = nil
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out.Variants) == 0 {
		return nil, ErrNoVariants
	}
	return &out, nil
}

// ParseVideoMaster parses the video renditions of an HLS master playlist,
// resolving their URIs against baseURL. I-frame (trick play) renditions are ignored.
func ParseVideoMaster(body, baseURL string) ([]VideoVariant, error) {
	mp, err := ParseMasterPlaylist(body, baseURL)
	if err != nil {
		return nil, err
	}
	return mp.Variants, nil
}

// AudioRenditions returns independent #EXT-X-MEDIA audio renditions that carry a URI.
func (m *MasterPlaylist) AudioRenditions(groupID string) []MediaRendition {
	if m == nil {
		return nil
	}
	var out []MediaRendition
	for _, r := range m.Media {
		if !r.IsAudio() || r.URI == "" {
			continue
		}
		if groupID != "" && r.GroupID != groupID {
			continue
		}
		out = append(out, r)
	}
	return out
}

// AudioCodecForGroup returns the first trimmed audio codec token declared by a
// variant whose AUDIO attribute matches groupID, or "" when no matching variant
// declares a recognized Apple Music audio codec.
func (m *MasterPlaylist) AudioCodecForGroup(groupID string) string {
	if m == nil || groupID == "" {
		return ""
	}
	for _, v := range m.Variants {
		if v.Audio != groupID || v.Codecs == "" {
			continue
		}
		for raw := range strings.SplitSeq(v.Codecs, ",") {
			tok := strings.TrimSpace(raw)
			if tok != "" && isAudioCodecToken(tok) {
				return tok
			}
		}
	}
	return ""
}

// SubtitleRenditions returns independent #EXT-X-MEDIA subtitle renditions with a URI.
func (m *MasterPlaylist) SubtitleRenditions(groupID string) []MediaRendition {
	if m == nil {
		return nil
	}
	var out []MediaRendition
	for _, r := range m.Media {
		if !r.IsSubtitles() || r.URI == "" {
			continue
		}
		if groupID != "" && r.GroupID != groupID {
			continue
		}
		out = append(out, r)
	}
	return out
}

// ClosedCaptionRenditions returns #EXT-X-MEDIA closed-caption renditions
// (in-stream CEA-608/708 tracks such as INSTREAM-ID="CC1").
func (m *MasterPlaylist) ClosedCaptionRenditions(groupID string) []MediaRendition {
	if m == nil || strings.EqualFold(groupID, "NONE") {
		return nil
	}
	var out []MediaRendition
	for _, r := range m.Media {
		if !r.IsClosedCaptions() {
			continue
		}
		if groupID != "" && r.GroupID != groupID {
			continue
		}
		out = append(out, r)
	}
	return out
}

// SelectVideo chooses the best matching video variant for quality.
func (m *MasterPlaylist) SelectVideo(quality string, preferHEVC bool) (VideoVariant, error) {
	if m == nil {
		return VideoVariant{}, ErrNoVariants
	}
	return SelectVideoByQuality(m.Variants, quality, preferHEVC)
}

// SelectVideoByQuality selects the best matching video variant for a quality tier
// ("best", "4k", "2160p", "1080p", "720p", "480p", "sd") using Hiro's ranking.
func SelectVideoByQuality(variants []VideoVariant, quality string, preferHEVC bool) (VideoVariant, error) {
	tier := strings.ToLower(strings.TrimSpace(quality))
	if tier == "" {
		tier = "best"
	}
	switch tier {
	case "best", "4k", "2160p", "1080p", "720p", "480p", "sd":
	default:
		return VideoVariant{}, fmt.Errorf("hls: unknown video quality %q", quality)
	}
	var videos []VideoVariant
	for _, v := range variants {
		if v.IsVideo() {
			videos = append(videos, v)
		}
	}
	if len(videos) == 0 {
		return VideoVariant{}, ErrNoVariants
	}
	var candidates []VideoVariant
	for _, v := range videos {
		switch tier {
		case "4k", "2160p":
			if v.Height >= 2160 {
				candidates = append(candidates, v)
			}
		case "1080p":
			if v.Height <= 1080 {
				candidates = append(candidates, v)
			}
		case "720p":
			if v.Height <= 720 {
				candidates = append(candidates, v)
			}
		case "480p":
			if v.Height <= 576 {
				candidates = append(candidates, v)
			}
		case "sd":
			if v.Height <= 480 {
				candidates = append(candidates, v)
			}
		default:
			candidates = append(candidates, v)
		}
	}
	if len(candidates) == 0 {
		return VideoVariant{}, fmt.Errorf("hls: no video variant matching quality %q", quality)
	}
	if tier == "sd" {
		best := candidates[0]
		rank := func(v VideoVariant) (int, int, int, int) {
			avc := 1
			if strings.Contains(strings.ToLower(v.Codecs), "avc1") {
				avc = 0
			}
			return v.Height, v.Width, avc, v.Bandwidth
		}
		for _, v := range candidates[1:] {
			bh, bw, ba, bb := rank(best)
			vh, vw, va, vb := rank(v)
			if vh < bh || vh == bh && (vw < bw || vw == bw && (va < ba || va == ba && vb < bb)) {
				best = v
			}
		}
		return best, nil
	}
	codecPref := func(v VideoVariant) int {
		if (preferHEVC && v.IsHEVC()) || (!preferHEVC && v.IsAVC()) {
			return 1
		}
		return 0
	}
	best := candidates[0]
	for _, v := range candidates[1:] {
		if v.Height != best.Height {
			if v.Height > best.Height {
				best = v
			}
			continue
		}
		if v.Width != best.Width {
			if v.Width > best.Width {
				best = v
			}
			continue
		}
		if cp, bp := codecPref(v), codecPref(best); cp != bp {
			if cp > bp {
				best = v
			}
			continue
		}
		if v.Bandwidth > best.Bandwidth {
			best = v
		}
	}
	return best, nil
}

// SelectAudioFor chooses the best matching independent audio rendition for v.
func (m *MasterPlaylist) SelectAudioFor(v VideoVariant) (MediaRendition, bool) {
	if m == nil {
		return MediaRendition{}, false
	}
	boolInt := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	if v.Audio != "" {
		if group := m.AudioRenditions(v.Audio); len(group) > 0 {
			best := group[0]
			for _, r := range group[1:] {
				if boolInt(r.Default) != boolInt(best.Default) {
					if r.Default {
						best = r
					}
					continue
				}
				if boolInt(r.Autoselect) != boolInt(best.Autoselect) {
					if r.Autoselect {
						best = r
					}
					continue
				}
				if r.BitrateHint() > best.BitrateHint() {
					best = r
				}
			}
			return best, true
		}
	}
	all := m.AudioRenditions("")
	if len(all) == 0 {
		return MediaRendition{}, false
	}
	best := all[0]
	for _, r := range all[1:] {
		if nonSpatialR, nonSpatialB := boolInt(!r.IsSpatialDownmix()), boolInt(!best.IsSpatialDownmix()); nonSpatialR != nonSpatialB {
			if nonSpatialR > nonSpatialB {
				best = r
			}
			continue
		}
		if r.BitrateHint() != best.BitrateHint() {
			if r.BitrateHint() > best.BitrateHint() {
				best = r
			}
			continue
		}
		if boolInt(r.Default) != boolInt(best.Default) {
			if r.Default {
				best = r
			}
			continue
		}
		if boolInt(r.Autoselect) != boolInt(best.Autoselect) {
			if r.Autoselect {
				best = r
			}
		}
	}
	return best, true
}

// PickVideoByShortSide chooses the video rendition to display at least minShortPx
// pixels on its shorter side: prefers H.264 ("avc1") renditions when present,
// picking the smallest rendition whose shorter side >= minShortPx (highest
// bandwidth on tie), or the largest available rendition when none reaches minShortPx.
func PickVideoByShortSide(variants []VideoVariant, minShortPx int) (VideoVariant, bool) {
	candidates := variants
	var avc []VideoVariant
	for _, v := range variants {
		if strings.HasPrefix(v.Codecs, "avc1") {
			avc = append(avc, v)
		}
	}
	if len(avc) > 0 {
		candidates = avc
	}
	short := func(v VideoVariant) int { return min(v.Width, v.Height) }

	var best VideoVariant
	found := false
	for _, v := range candidates {
		if short(v) < minShortPx {
			continue
		}
		if !found || short(v) < short(best) || (short(v) == short(best) && v.Bandwidth > best.Bandwidth) {
			best, found = v, true
		}
	}
	if found {
		return best, true
	}
	for _, v := range candidates {
		if !found || short(v) > short(best) || (short(v) == short(best) && v.Bandwidth > best.Bandwidth) {
			best, found = v, true
		}
	}
	return best, found
}

// PickVideoByBounds chooses an H.264 ("avc1") rendition to display at targetW x targetH
// pixels within maxW x maxH bounds: prefers the smallest pixel area covering
// targetW x targetH (lowest bandwidth on tie), otherwise the largest rendition
// within bounds.
func PickVideoByBounds(variants []VideoVariant, targetW, targetH, maxW, maxH int) (VideoVariant, bool) {
	var fits, under []VideoVariant
	for _, v := range variants {
		if !strings.HasPrefix(v.Codecs, "avc1") || v.Width <= 0 || v.Height <= 0 {
			continue
		}
		if (maxW > 0 && v.Width > maxW) || (maxH > 0 && v.Height > maxH) {
			continue
		}
		if v.Width >= targetW && v.Height >= targetH {
			fits = append(fits, v)
		} else {
			under = append(under, v)
		}
	}
	better := func(a, b VideoVariant, smaller bool) bool {
		if c := comparePixelArea(a.Width, a.Height, b.Width, b.Height); c != 0 {
			return (c < 0) == smaller
		}
		return a.Bandwidth < b.Bandwidth
	}
	pick := func(list []VideoVariant, smaller bool) (VideoVariant, bool) {
		if len(list) == 0 {
			return VideoVariant{}, false
		}
		best := list[0]
		for _, v := range list[1:] {
			if better(v, best, smaller) {
				best = v
			}
		}
		return best, true
	}
	if v, ok := pick(fits, true); ok {
		return v, true
	}
	return pick(under, false)
}

// ParseVideoMedia reads the initialization section and segments of an unencrypted
// video media playlist, resolving URIs against baseURL, merging contiguous byte
// ranges in the same file into Pieces, and recording unique file URLs in Files.
// Encrypted playlists (any #EXT-X-KEY with METHOD != NONE) return ErrEncryptedStream.
func ParseVideoMedia(body, baseURL string) (VideoMediaPlaylist, error) {
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)

	var out VideoMediaPlaylist
	add := func(ref, rawRange string) error {
		uri := ResolveMediaURL(baseURL, ref)
		if !slices.Contains(out.Files, uri) {
			out.Files = append(out.Files, uri)
		}
		p := VideoPiece{URI: uri, Length: -1}
		if rawRange != "" {
			br, err := ParseByteRange(rawRange)
			if err != nil {
				return err
			}
			p.Length = br.Length
			if br.HasOffset {
				p.Offset = br.Offset
			} else if len(out.Pieces) > 0 && out.Pieces[len(out.Pieces)-1].URI == uri && out.Pieces[len(out.Pieces)-1].Length >= 0 {
				last := out.Pieces[len(out.Pieces)-1]
				if last.Offset > math.MaxInt64-last.Length {
					return fmt.Errorf("hls: byte range offset overflow")
				}
				p.Offset = last.Offset + last.Length
			}
			if p.Offset > math.MaxInt64-p.Length {
				return fmt.Errorf("hls: byte range overflow")
			}
		}
		if len(out.Pieces) > 0 {
			last := &out.Pieces[len(out.Pieces)-1]
			if last.URI == p.URI && last.Length >= 0 && p.Length >= 0 &&
				last.Offset <= math.MaxInt64-last.Length && last.Offset+last.Length == p.Offset &&
				last.Length <= math.MaxInt64-p.Length && last.Offset <= math.MaxInt64-(last.Length+p.Length) {
				last.Length += p.Length
				return nil
			}
		}
		out.Pieces = append(out.Pieces, p)
		return nil
	}

	pendingRange := ""
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			attrs := ParseAttrs(strings.TrimPrefix(line, "#EXT-X-KEY:"))
			if !strings.EqualFold(attrs["METHOD"], "NONE") {
				return VideoMediaPlaylist{}, ErrEncryptedStream
			}
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			attrs := ParseAttrs(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			if u := attrs["URI"]; u != "" {
				if err := add(u, attrs["BYTERANGE"]); err != nil {
					return VideoMediaPlaylist{}, err
				}
			}
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			pendingRange = strings.TrimPrefix(line, "#EXT-X-BYTERANGE:")
		case line == "" || strings.HasPrefix(line, "#"):
			continue
		default:
			if err := add(line, pendingRange); err != nil {
				return VideoMediaPlaylist{}, err
			}
			pendingRange = ""
		}
	}
	if err := sc.Err(); err != nil {
		return VideoMediaPlaylist{}, err
	}
	if len(out.Pieces) == 0 {
		return VideoMediaPlaylist{}, ErrNoSegments
	}
	return out, nil
}

func parseResolution(s string) (w, h int) {
	ws, hs, ok := strings.Cut(strings.ToLower(strings.TrimSpace(s)), "x")
	if !ok {
		return 0, 0
	}
	w, errW := strconv.Atoi(ws)
	h, errH := strconv.Atoi(hs)
	if errW != nil || errH != nil || w <= 0 || h <= 0 {
		return 0, 0
	}
	return w, h
}

// IsALAC reports whether v uses the ALAC codec.
func (v VideoVariant) IsALAC() bool {
	return strings.Contains(strings.ToLower(v.Codecs), "alac")
}

// IsAAC reports whether v uses the AAC codec (mp4a).
func (v VideoVariant) IsAAC() bool {
	return strings.Contains(strings.ToLower(v.Codecs), "mp4a")
}

// IsDownmix reports whether v targets an Atmos downmix audio group.
func (v VideoVariant) IsDownmix() bool {
	return slices.Contains(strings.Split(strings.ToLower(v.Audio), "-"), "downmix")
}

// IsBinaural reports whether v targets a binaural audio group.
func (v VideoVariant) IsBinaural() bool {
	return slices.Contains(strings.Split(strings.ToLower(v.Audio), "-"), "binaural")
}

// IsAtmos reports whether v uses Dolby Atmos (EC-3 or an atmos audio group).
func (v VideoVariant) IsAtmos() bool {
	return strings.Contains(strings.ToLower(v.Codecs), "ec-3") || strings.Contains(strings.ToLower(v.Audio), "atmos")
}

// IsAC3 reports whether v uses Dolby Digital (AC-3) without Atmos.
func (v VideoVariant) IsAC3() bool {
	return strings.Contains(strings.ToLower(v.Codecs), "ac-3") && !v.IsAtmos()
}

// SampleRate parses the audio sample rate in Hz from the AUDIO group id, or 0.
func (v VideoVariant) SampleRate() int {
	if sr, _, ok := ParseALACAudioGroup(v.Audio); ok {
		return sr
	}
	parts := strings.Split(v.Audio, "-")
	for i := len(parts) - 1; i >= 0; i-- {
		n, err := strconv.Atoi(parts[i])
		if err != nil {
			continue
		}
		switch n {
		case 44100, 48000, 88200, 96000, 176400, 192000:
			return n
		}
	}
	return 0
}

// BitDepth parses the audio bit depth from the AUDIO group id, or 0.
func (v VideoVariant) BitDepth() int {
	if _, bd, ok := ParseALACAudioGroup(v.Audio); ok {
		return bd
	}
	parts := strings.Split(v.Audio, "-")
	for i := len(parts) - 1; i >= 0; i-- {
		n, err := strconv.Atoi(parts[i])
		if err != nil {
			continue
		}
		switch n {
		case 16, 24, 32:
			return n
		}
	}
	return 0
}

// IsHiRes reports whether v is an ALAC variant above 48 kHz.
func (v VideoVariant) IsHiRes() bool {
	return v.IsALAC() && v.SampleRate() > 48000
}

// Describe returns a human-readable summary string for v.
func (v VideoVariant) Describe() string {
	bits := []string{firstNonEmpty(v.Audio, v.Codecs), strconv.Itoa(v.Bandwidth)}
	if v.Resolution != "" {
		bits = append(bits, v.Resolution)
	}
	return strings.Join(bits, " | ")
}

// IsAudioGroupQuality reports whether value is an audio-* HLS GROUP-ID.
func IsAudioGroupQuality(value string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(value)), "audio-")
}

// SelectAudioGroup returns the audio-only variant whose AUDIO attribute exactly
// matches groupID, preferring highest bandwidth then sample rate.
func (m *MasterPlaylist) SelectAudioGroup(groupID string) (VideoVariant, error) {
	if m == nil {
		return VideoVariant{}, ErrNoVariants
	}
	target := strings.TrimSpace(groupID)
	var matches []VideoVariant
	for _, v := range m.Variants {
		if v.Audio == target {
			matches = append(matches, v)
		}
	}
	if len(matches) == 0 {
		return VideoVariant{}, fmt.Errorf("hls: unknown audio group %q", target)
	}
	var pool []VideoVariant
	for _, v := range matches {
		if !v.IsVideo() {
			pool = append(pool, v)
		}
	}
	if len(pool) == 0 {
		pool = matches
	}
	best := pool[0]
	for _, v := range pool[1:] {
		if v.Bandwidth > best.Bandwidth || (v.Bandwidth == best.Bandwidth && v.SampleRate() > best.SampleRate()) {
			best = v
		}
	}
	return best, nil
}

// ByQuality selects the best audio/master variant for a catalog quality alias
// (alac, hi-res, atmos, ac3, aac, auto, or an explicit audio-* group id).
func (m *MasterPlaylist) ByQuality(quality string, alacMax int) (VideoVariant, bool) {
	if m == nil {
		return VideoVariant{}, false
	}
	trimmed := strings.TrimSpace(quality)
	if IsAudioGroupQuality(trimmed) {
		v, err := m.SelectAudioGroup(trimmed)
		return v, err == nil
	}
	q := strings.ToLower(trimmed)
	if q == "auto" {
		for _, cand := range []string{"hi-res", "alac", "atmos", "ac3", "aac"} {
			if v, ok := m.ByQuality(cand, alacMax); ok {
				return v, true
			}
		}
		return VideoVariant{}, false
	}
	pickMax := func(list []VideoVariant, key func(VideoVariant) int) (VideoVariant, bool) {
		if len(list) == 0 {
			return VideoVariant{}, false
		}
		best := list[0]
		for _, v := range list[1:] {
			if key(v) > key(best) {
				best = v
			}
		}
		return best, true
	}
	switch q {
	case "alac", "hi-res":
		var list []VideoVariant
		for _, v := range m.Variants {
			if v.IsVideo() || !v.IsALAC() || (alacMax > 0 && v.SampleRate() > alacMax) {
				continue
			}
			if q == "hi-res" && !v.IsHiRes() {
				continue
			}
			list = append(list, v)
		}
		if len(list) == 0 {
			return VideoVariant{}, false
		}
		best := list[0]
		for _, v := range list[1:] {
			if vsr, bsr := v.SampleRate(), best.SampleRate(); vsr != bsr {
				if vsr > bsr {
					best = v
				}
				continue
			}
			if vbd, bbd := v.BitDepth(), best.BitDepth(); vbd != bbd {
				if vbd > bbd {
					best = v
				}
				continue
			}
			if v.Bandwidth > best.Bandwidth {
				best = v
			}
		}
		return best, true
	case "atmos":
		var list []VideoVariant
		for _, v := range m.Variants {
			if !v.IsVideo() && v.IsAtmos() {
				list = append(list, v)
			}
		}
		return pickMax(list, func(v VideoVariant) int { return v.Bandwidth })
	case "ac3":
		var list []VideoVariant
		for _, v := range m.Variants {
			if !v.IsVideo() && v.IsAC3() {
				list = append(list, v)
			}
		}
		return pickMax(list, func(v VideoVariant) int { return v.Bandwidth })
	case "aac":
		var candidates []VideoVariant
		for _, v := range m.Variants {
			if !v.IsVideo() && v.IsAAC() {
				candidates = append(candidates, v)
			}
		}
		var standard []VideoVariant
		for _, v := range candidates {
			if !m.isSpatialAACVariant(v) {
				standard = append(standard, v)
			}
		}
		pool := standard
		if len(pool) == 0 {
			pool = candidates
		}
		return pickMax(pool, func(v VideoVariant) int { return v.Bandwidth })
	default:
		return VideoVariant{}, false
	}
}

func (m *MasterPlaylist) isSpatialAACVariant(v VideoVariant) bool {
	if v.IsDownmix() || v.IsBinaural() {
		return true
	}
	if v.Audio != "" {
		for _, r := range m.Media {
			if r.IsAudio() && r.GroupID == v.Audio && r.IsSpatialDownmix() {
				return true
			}
		}
	}
	return false
}
