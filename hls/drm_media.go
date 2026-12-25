package hls

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/base64"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"strconv"
	"strings"
)

const maxActiveKeyFormats = 16

// comparePixelArea compares non-negative pixel areas (aw*ah) vs (bw*bh)
// using exact 128-bit products so large dimensions never wrap 64-bit ints.
func comparePixelArea(aw, ah, bw, bh int) int {
	aHi, aLo := bits.Mul64(uint64(max(0, aw)), uint64(max(0, ah)))
	bHi, bLo := bits.Mul64(uint64(max(0, bw)), uint64(max(0, bh)))
	if c := cmp.Compare(aHi, bHi); c != 0 {
		return c
	}
	return cmp.Compare(aLo, bLo)
}

const (
	// PlayReadyKeyFormat is the HLS KEYFORMAT value for Microsoft PlayReady.
	PlayReadyKeyFormat = "com.microsoft.playready"
	// WidevineKeyFormat is the HLS KEYFORMAT UUID URI for Google Widevine.
	WidevineKeyFormat = "urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"
)

// VideoCodecPolicy selects the preferred video codec family for HLS music videos.
type VideoCodecPolicy string

const (
	// VideoCodecHEVC prefers HEVC (hvc1/hev1/dvh1), falling back to H.264/AVC.
	VideoCodecHEVC VideoCodecPolicy = "hevc"
	// VideoCodecH264 prefers H.264/AVC (avc1/avc3), falling back to HEVC.
	VideoCodecH264 VideoCodecPolicy = "h264"
)

// VideoDynamicRange selects the preferred video dynamic range when HEVC is used.
type VideoDynamicRange string

const (
	// VideoRangeHDR prefers HDR10/HLG (non-Dolby Vision) and falls back to SDR.
	VideoRangeHDR VideoDynamicRange = "hdr"
	// VideoRangeDV prefers Dolby Vision, then HDR10/HLG, then SDR.
	VideoRangeDV VideoDynamicRange = "dv"
	// VideoRangeSDR prefers standard dynamic range only, avoiding HDR/DV when SDR exists.
	VideoRangeSDR VideoDynamicRange = "sdr"
)

// VideoAudioPolicy selects the preferred independent audio rendition for HLS music videos.
type VideoAudioPolicy string

const (
	// VideoAudioAAC prefers stereo AAC (mp4a).
	VideoAudioAAC VideoAudioPolicy = "aac"
	// VideoAudioAtmos prefers Dolby Atmos (ec-3), falling back to AC-3 then AAC.
	VideoAudioAtmos VideoAudioPolicy = "atmos"
	// VideoAudioAC3 prefers Dolby Digital (ac-3), falling back to AAC.
	VideoAudioAC3 VideoAudioPolicy = "ac3"
)

// MVSelectOptions configures [OrderMVVideoVariants].
type MVSelectOptions struct {
	// Quality is the maximum resolution tier: "best", "2160p"/"4k", "1080p",
	// "720p", "480p", or "sd". Empty defaults to "best".
	Quality string
	// Codec selects HEVC vs H.264 preference. Empty defaults to VideoCodecHEVC.
	Codec VideoCodecPolicy
	// DynamicRange selects HDR/DV/SDR preference for HEVC variants. Empty defaults to VideoRangeHDR.
	DynamicRange VideoDynamicRange
	// Allow4K controls whether variants above 1080p are eligible.
	Allow4K bool
	// AllowFairPlay controls whether variants decryptable by built-in FairPlay
	// (Baseline/AppleBaseline up to 1080p HDCP=TYPE-0) are eligible.
	AllowFairPlay bool
	// AllowPlayReadySL3000 controls whether variants admitting PlayReady SL3000 are eligible.
	AllowPlayReadySL3000 bool
	// AllowWidevineL1 controls whether variants admitting Widevine hardware DRM (L1) are eligible.
	AllowWidevineL1 bool
	// Declare standard devices too, so a hardware restriction on one
	// KEYFORMAT does not exclude another device that can play the variant.
	AllowPlayReadySL2000 bool
	AllowWidevineL3      bool
	// StrictDynamicRange, when true with DynamicRange == VideoRangeSDR,
	// strictly excludes HDR and Dolby Vision variants (returning ErrNoVariants
	// when no SDR variant exists) rather than only deprioritizing them.
	StrictDynamicRange bool
	// RequireHEVC4K, when true, excludes 2160p/4K variants that do not use
	// HEVC/Dolby Vision and prefers HEVC when Allow4K is enabled and Quality
	// targets 4K ("", "best", "4k", "2160p").
	RequireHEVC4K bool
}

// DRMKey holds one #EXT-X-KEY declaration from a multi-DRM HLS media playlist.
type DRMKey struct {
	Format   string // Normalized KEYFORMAT (e.g. PlayReadyKeyFormat, WidevineKeyFormat, FairPlayKeyFormat)
	Method   string // METHOD (e.g. SAMPLE-AES, SAMPLE-AES-CTR)
	URI      string // Raw URI attribute
	IV       string // Optional IV attribute
	InitData []byte // Decoded base64 payload for data: URIs
}

// EncryptedMediaPlaylist holds the parsed initialization map, segments, and
// multi-DRM #EXT-X-KEY declarations of an HLS video or audio media playlist.
type EncryptedMediaPlaylist struct {
	InitURI   string
	InitRange *ByteRange
	Segments  []Segment
	Keys      []DRMKey
	Duration  float64
	EndList   bool
}

// SingleFileSpec describes an encrypted HLS media playlist backed by a single
// contiguous byte-range resource (or a single whole-file segment) suitable for
// parallel segmented HTTP Range downloading.
type SingleFileSpec struct {
	URL       string
	InitLen   int64
	TotalSize int64
}

func equalByteRange(a, b *ByteRange) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// IsContinuous reports whether p has at least one media segment and no
// discontinuities or mid-playlist EXT-X-MAP changes (including introducing,
// altering, or dropping a MAP URI or BYTERANGE after segment 0).
func (p EncryptedMediaPlaylist) IsContinuous() bool {
	if len(p.Segments) == 0 {
		return false
	}
	baseMapURI := p.Segments[0].MapURI
	baseMapRange := p.Segments[0].MapRange
	if baseMapURI == "" && baseMapRange == nil {
		for _, s := range p.Segments {
			if s.Discontinuity || s.MapURI != "" || s.MapRange != nil {
				return false
			}
		}
		return true
	}
	if p.InitURI != "" && (baseMapURI != p.InitURI || !equalByteRange(baseMapRange, p.InitRange)) {
		return false
	}
	for _, s := range p.Segments {
		if s.Discontinuity {
			return false
		}
		if s.MapURI != baseMapURI || !equalByteRange(s.MapRange, baseMapRange) {
			return false
		}
	}
	return true
}

// ContiguousSingleFile reports whether p is backed by one URL (with signed
// same-origin query parameters preserved from playlistURL) whose init + media
// segments form a single contiguous prefix starting at byte 0, or a single
// whole-file segment without byte ranges. When minByteRangeTotal > 0,
// byte-range layouts smaller than minByteRangeTotal return (_, false).
func (p EncryptedMediaPlaylist) ContiguousSingleFile(playlistURL string, minByteRangeTotal int64) (SingleFileSpec, bool) {
	if !p.IsContinuous() {
		return SingleFileSpec{}, false
	}
	if p.InitURI == "" {
		if len(p.Segments) == 1 && p.Segments[0].ByteRange == nil {
			return SingleFileSpec{
				URL: ResourceURL(playlistURL, p.Segments[0].URI),
			}, true
		}
		return SingleFileSpec{}, false
	}
	if p.InitRange == nil || p.InitRange.Offset != 0 || p.InitRange.Length <= 0 {
		return SingleFileSpec{}, false
	}
	baseURL := ResourceURL(playlistURL, p.InitURI)
	cursor := p.InitRange.Length
	for _, seg := range p.Segments {
		if ResourceURL(playlistURL, seg.URI) != baseURL {
			return SingleFileSpec{}, false
		}
		if seg.ByteRange == nil || seg.ByteRange.Length <= 0 || seg.ByteRange.Offset != cursor || cursor > math.MaxInt64-seg.ByteRange.Length {
			return SingleFileSpec{}, false
		}
		cursor += seg.ByteRange.Length
	}
	if minByteRangeTotal > 0 && cursor < minByteRangeTotal {
		return SingleFileSpec{}, false
	}
	return SingleFileSpec{
		URL:       baseURL,
		InitLen:   p.InitRange.Length,
		TotalSize: cursor,
	}, true
}

// EstimatedBytes returns the total declared byte size across p's init map and
// media segments when every segment declares a positive ByteRange, or 0.
func (p EncryptedMediaPlaylist) EstimatedBytes() int64 {
	var total int64
	if p.InitRange != nil && p.InitRange.Length > 0 {
		total += p.InitRange.Length
	}
	for _, seg := range p.Segments {
		if seg.ByteRange == nil || seg.ByteRange.Length <= 0 || total > math.MaxInt64-seg.ByteRange.Length {
			return 0
		}
		total += seg.ByteRange.Length
	}
	return total
}

// KeyFor returns the first DRMKey matching format (case-insensitive).
func (p EncryptedMediaPlaylist) KeyFor(format string) (DRMKey, bool) {
	want := strings.ToLower(strings.TrimSpace(format))
	for _, k := range p.Keys {
		if strings.EqualFold(k.Format, want) {
			return k, true
		}
	}
	return DRMKey{}, false
}

// KeyFor returns the active DRMKey matching format (case-insensitive) for this
// segment, or (DRMKey{}, false) when the segment is unencrypted (e.g. after
// #EXT-X-KEY:METHOD=NONE) or does not carry a key for format.
func (s Segment) KeyFor(format string) (DRMKey, bool) {
	want := strings.ToLower(strings.TrimSpace(format))
	for _, k := range s.DRMKeys {
		if strings.EqualFold(k.Format, want) {
			return k, true
		}
	}
	return DRMKey{}, false
}

// ParseEncryptedMediaPlaylist parses a multi-DRM HLS media playlist (such as
// Apple Music's separate video and audio MV renditions), retaining FairPlay,
// PlayReady, and Widevine #EXT-X-KEY entries alongside #EXT-X-MAP and segments.
// Per RFC 8216 §4.3.2.4, each segment records the active keys in effect for
// that segment, handling key/IV rotation and #EXT-X-KEY:METHOD=NONE clears.
func ParseEncryptedMediaPlaylist(body, baseURL string) (EncryptedMediaPlaylist, error) {
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)

	var out EncryptedMediaPlaylist
	var currentMapURI string
	var currentMapRange *ByteRange
	var pendingDur float64
	var pendingRange *ByteRange
	var pendingPDT string
	var pendingDiscont bool
	var seqOffset uint64
	var mediaSeq int64

	seenKeys := make(map[string]struct{})
	activeKeys := make(map[string]DRMKey)
	var activeOrder []string
	var cachedKeys []DRMKey
	var cachedPrimary DRMKey
	var cachedHasKey bool
	snapshotDirty := false

	snapshotActiveKeys := func() ([]DRMKey, DRMKey, bool) {
		if !snapshotDirty {
			return cachedKeys, cachedPrimary, cachedHasKey
		}
		snapshotDirty = false
		if len(activeOrder) == 0 {
			cachedKeys, cachedPrimary, cachedHasKey = nil, DRMKey{}, false
			return nil, DRMKey{}, false
		}
		keys := make([]DRMKey, 0, len(activeOrder))
		var primary DRMKey
		hasPrimary := false
		for _, fmtID := range activeOrder {
			k, ok := activeKeys[fmtID]
			if !ok {
				continue
			}
			keys = append(keys, k)
			if !hasPrimary || strings.EqualFold(k.Format, FairPlayKeyFormat) {
				primary = k
				hasPrimary = true
			}
		}
		if len(keys) == 0 {
			cachedKeys, cachedPrimary, cachedHasKey = nil, DRMKey{}, false
			return nil, DRMKey{}, false
		}
		// Clip capacity so callers appending to seg.DRMKeys cannot alias or
		// mutate the shared immutable snapshot backing array across segments.
		keys = keys[:len(keys):len(keys)]
		cachedKeys, cachedPrimary, cachedHasKey = keys, primary, true
		return cachedKeys, cachedPrimary, cachedHasKey
	}

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			raw := strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"))
			if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 0 {
				mediaSeq = n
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
				format := strings.ToLower(strings.TrimSpace(attrs["KEYFORMAT"]))
				if format == "" {
					if len(activeKeys) > 0 {
						clear(activeKeys)
						activeOrder = nil
						snapshotDirty = true
					}
				} else if _, ok := activeKeys[format]; ok {
					delete(activeKeys, format)
					activeOrder = slices.DeleteFunc(activeOrder, func(s string) bool { return s == format })
					snapshotDirty = true
				}
				continue
			}
			key, ok := parseDRMKey(attrs)
			if !ok {
				continue
			}
			if prev, exists := activeKeys[key.Format]; !exists {
				if len(activeKeys) >= maxActiveKeyFormats {
					return EncryptedMediaPlaylist{}, fmt.Errorf("hls: too many active DRM key formats (max %d)", maxActiveKeyFormats)
				}
				activeOrder = append(activeOrder, key.Format)
				activeKeys[key.Format] = key
				snapshotDirty = true
			} else if prev.Method != key.Method || prev.URI != key.URI || prev.IV != key.IV || !bytes.Equal(prev.InitData, key.InitData) {
				activeKeys[key.Format] = key
				snapshotDirty = true
			}
			dedup := key.Format + "|" + key.Method + "|" + key.URI + "|" + key.IV
			if _, dup := seenKeys[dedup]; !dup {
				seenKeys[dedup] = struct{}{}
				out.Keys = append(out.Keys, key)
			}
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			attrs := ParseAttrs(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			var brPtr *ByteRange
			if raw := attrs["BYTERANGE"]; raw != "" {
				br, err := ParseByteRange(raw)
				if err != nil {
					return EncryptedMediaPlaylist{}, err
				}
				brCopy := br
				brPtr = &brCopy
			}
			if u := attrs["URI"]; u != "" {
				resolved := ResolveMediaURL(baseURL, u)
				currentMapURI = resolved
				currentMapRange = brPtr
				if out.InitURI == "" {
					out.InitURI = resolved
					out.InitRange = brPtr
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
				return EncryptedMediaPlaylist{}, err
			}
			pendingRange = &br
		case strings.HasPrefix(line, "#"):
			continue
		default:
			segURI := ResolveMediaURL(baseURL, line)
			if err := resolveImplicitByteRange(pendingRange, segURI, out.Segments, currentMapURI, currentMapRange); err != nil {
				return EncryptedMediaPlaylist{}, err
			}
			if seqOffset > uint64(math.MaxInt64-mediaSeq) {
				return EncryptedMediaPlaylist{}, fmt.Errorf("hls: media sequence overflow")
			}
			segKeys, primaryKey, hasKey := snapshotActiveKeys()
			seg := Segment{
				URI:             segURI,
				DRMKeys:         segKeys,
				MapURI:          currentMapURI,
				MapRange:        currentMapRange,
				ByteRange:       pendingRange,
				Duration:        pendingDur,
				MediaSequence:   mediaSeq + int64(seqOffset),
				ProgramDateTime: pendingPDT,
				Discontinuity:   pendingDiscont,
			}
			if hasKey {
				seg.KeyURI = primaryKey.URI
				seg.KeyIV = primaryKey.IV
				seg.KeyMethod = primaryKey.Method
			}
			out.Segments = append(out.Segments, seg)
			seqOffset++
			pendingDur = 0
			pendingRange = nil
			pendingPDT = ""
			pendingDiscont = false
		}
	}
	if err := sc.Err(); err != nil {
		return EncryptedMediaPlaylist{}, err
	}
	if out.InitURI == "" && len(out.Segments) == 0 {
		return EncryptedMediaPlaylist{}, ErrNoSegments
	}
	return out, nil
}

func parseDRMKey(attrs map[string]string) (DRMKey, bool) {
	uri := strings.TrimSpace(attrs["URI"])
	if uri == "" {
		return DRMKey{}, false
	}
	format := strings.ToLower(strings.TrimSpace(attrs["KEYFORMAT"]))
	lowURI := strings.ToLower(uri)
	isDataURI := strings.HasPrefix(lowURI, "data:")
	b64Idx := strings.Index(lowURI, "base64,")
	switch {
	case format == PlayReadyKeyFormat:
	case format == WidevineKeyFormat:
	case format == FairPlayKeyFormat || (format == "" && strings.HasPrefix(lowURI, "skd://")):
		format = FairPlayKeyFormat
	case format == "" && isDataURI && b64Idx >= 0:
		if strings.Contains(lowURI, "utf-16") {
			format = PlayReadyKeyFormat
		} else {
			format = WidevineKeyFormat
		}
	default:
		if format == "" {
			return DRMKey{}, false
		}
	}
	var initData []byte
	if isDataURI && b64Idx >= 0 {
		b64 := strings.TrimSpace(uri[b64Idx+len("base64,"):])
		if raw, err := base64.StdEncoding.DecodeString(b64); err == nil && len(raw) > 0 {
			initData = raw
		}
	}
	return DRMKey{
		Format:   format,
		Method:   strings.TrimSpace(attrs["METHOD"]),
		URI:      uri,
		IV:       strings.TrimSpace(attrs["IV"]),
		InitData: initData,
	}, true
}

// EffectiveHeight classifies a video variant into a canonical vertical tier
// (2160, 1080, 720, 480, 360) while accounting for wide aspect-ratio masters
// (for example 2.39:1 4K at 3832x1608).
func (v VideoVariant) EffectiveHeight() int {
	switch {
	case v.Height >= 2000 || v.Width >= 3200:
		return 2160
	case v.Height >= 1000 || v.Width >= 1600:
		return 1080
	case v.Height >= 680 || v.Width >= 1100:
		return 720
	case v.Height >= 440 || v.Width >= 700:
		return 480
	case v.Height > 0:
		return v.Height
	default:
		return 0
	}
}

// QualityTier maps v's dimensions to a canonical quality tier label
// ("2160p", "1080p", "720p", "480p", "sd", or "").
func (v VideoVariant) QualityTier() string {
	return VideoQualityTier(v.Width, v.Height)
}

// VideoQualityTier maps pixel dimensions to a canonical quality tier label
// ("2160p", "1080p", "720p", "480p", "sd", or ""), accounting for wide aspect
// ratio cinema masters (e.g. 3832x1608 -> "2160p").
func VideoQualityTier(width, height int) string {
	eff := (VideoVariant{Width: width, Height: height}).EffectiveHeight()
	switch {
	case eff >= 2160:
		return "2160p"
	case eff >= 1080:
		return "1080p"
	case eff >= 720:
		return "720p"
	case eff >= 480:
		return "480p"
	case eff > 0:
		return "sd"
	default:
		return ""
	}
}

// IsDolbyVision reports whether v declares a Dolby Vision video codec (dvh1/dvhe).
func (v VideoVariant) IsDolbyVision() bool {
	low := strings.ToLower(v.Codecs)
	return strings.Contains(low, "dvh1") || strings.Contains(low, "dvhe")
}

// IsHDR reports whether v declares HDR10 (PQ) or HLG without Dolby Vision.
func (v VideoVariant) IsHDR() bool {
	if v.IsDolbyVision() {
		return false
	}
	vr := strings.ToUpper(strings.TrimSpace(v.VideoRange))
	return vr == "PQ" || vr == "HLG"
}

// IsSDR reports whether v is standard dynamic range.
func (v VideoVariant) IsSDR() bool {
	return !v.IsDolbyVision() && !v.IsHDR()
}

// AllowsPlayReadySL3000 reports whether v's ALLOWED-CPC declares PlayReady SL3000.
func (v VideoVariant) AllowsPlayReadySL3000() bool {
	_, match := v.cpc(PlayReadyKeyFormat, "SL3000")
	return match
}

// AllowsWidevineHardware reports whether v's ALLOWED-CPC declares Widevine L1/hardware DRM.
func (v VideoVariant) AllowsWidevineHardware() bool {
	_, match := v.cpc(WidevineKeyFormat, "WIDEVINE_HARDWARE", "HARDWARE")
	return match
}

// AllowsFairPlayMain reports whether v's ALLOWED-CPC declares FairPlay Main/AppleMain.
func (v VideoVariant) AllowsFairPlayMain() bool {
	_, match := v.cpc(FairPlayKeyFormat, "Main", "AppleMain")
	return match
}

// ALLOWED-CPC scopes slash-separated labels to one KEYFORMAT. A UUID
// KEYFORMAT itself contains colons; split only at the final colon.
func (v VideoVariant) cpc(format string, labels ...string) (listed, match bool) {
	for entry := range strings.SplitSeq(v.AllowedCPC, ",") {
		i := strings.LastIndexByte(entry, ':')
		if i < 0 || !strings.EqualFold(strings.TrimSpace(entry[:i]), format) {
			continue
		}
		listed = true
		for label := range strings.SplitSeq(entry[i+1:], "/") {
			for _, want := range labels {
				if strings.EqualFold(strings.TrimSpace(label), want) {
					return true, true
				}
			}
		}
	}
	return listed, false
}

// AllowsDRM checks a single device against this variant's protection
// requirements. An absent KEYFORMAT imposes no CPC restriction; the
// media playlist must still supply a key for that format.
func (v VideoVariant) AllowsDRM(format string, hardware bool) bool {
	if !hardware && strings.EqualFold(strings.TrimSpace(v.HDCP), "TYPE-1") {
		return false
	}
	switch format {
	case FairPlayKeyFormat:
		listed, baseline := v.cpc(format, "Baseline", "AppleBaseline")
		if listed {
			return baseline || (hardware && v.AllowsFairPlayMain())
		}
		if hardware {
			return true
		}
		// Without an explicit FairPlay CPC entry, built-in software FairPlay
		// handles up to 1080p HDCP=NONE/TYPE-0 (c0/c1 ExtendedCK tiers); 1440p+
		// or SL3000-gated tiers require hardware DRM (c2).
		return v.EffectiveHeight() <= 1080 && v.Height <= 1200 && !v.AllowsPlayReadySL3000()
	case PlayReadyKeyFormat:
		listed, standard := v.cpc(format, "SL2000")
		return !listed || standard || hardware && v.AllowsPlayReadySL3000()
	case WidevineKeyFormat:
		listed, standard := v.cpc(format, "WIDEVINE_SOFTWARE", "SOFTWARE")
		if !listed || standard {
			return true
		}
		if !v.AllowsWidevineHardware() {
			return false
		}
		if hardware {
			return true
		}
		// Apple Music labels 576p/720p/1080p HDCP=TYPE-0 variants with
		// WIDEVINE_HARDWARE in ALLOWED-CPC while still issuing Widevine L3
		// licenses for them; only HDCP=TYPE-1 / SL3000 / 1440p+ hardware
		// tiers reject L3 (-42604).
		return v.EffectiveHeight() <= 1080 && v.Height <= 1200 && !v.AllowsPlayReadySL3000()
	default:
		return false
	}
}

// RequiresHardwareDRM reports whether v advertises a hardware restriction.
// Use AllowsDRM to check a specific device in a mixed-format playlist.
func (v VideoVariant) RequiresHardwareDRM() bool {
	if v.AllowsPlayReadySL3000() || v.AllowsWidevineHardware() {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(v.HDCP), "TYPE-1")
}

// OrderMVVideoVariants orders HLS video variants according to opts so callers
// can attempt the highest-ranked compatible rendition first and fall back
// deterministically on license rejection or transfer failure. Variants
// exceeding opts.Quality, opts.Allow4K, or hardware DRM capability caps are
// excluded; [ErrNoVariants] is returned when none satisfy the constraints.
func OrderMVVideoVariants(variants []VideoVariant, opts MVSelectOptions) ([]VideoVariant, error) {
	tier := strings.ToLower(strings.TrimSpace(opts.Quality))
	if tier == "" {
		tier = "best"
	}
	maxTierHeight := 0
	switch tier {
	case "best", "4k", "2160p":
		maxTierHeight = 2160
	case "1080p":
		maxTierHeight = 1080
	case "720p":
		maxTierHeight = 720
	case "480p", "sd":
		maxTierHeight = 480
	default:
		return nil, fmt.Errorf("hls: unknown video quality %q", opts.Quality)
	}
	if !opts.Allow4K && maxTierHeight > 1080 {
		maxTierHeight = 1080
	}

	codecPref := opts.Codec
	if codecPref == "" {
		codecPref = VideoCodecHEVC
	}
	if opts.RequireHEVC4K && opts.Allow4K && (tier == "best" || tier == "4k" || tier == "2160p") {
		codecPref = VideoCodecHEVC
	}
	rangePref := opts.DynamicRange
	if rangePref == "" {
		rangePref = VideoRangeHDR
	}
	sdrOnly := opts.StrictDynamicRange && strings.EqualFold(strings.TrimSpace(string(rangePref)), string(VideoRangeSDR))

	var videos []VideoVariant
	for _, v := range variants {
		if !v.IsVideo() || strings.TrimSpace(v.URI) == "" {
			continue
		}
		if sdrOnly && !v.IsSDR() {
			continue
		}
		if opts.RequireHEVC4K && v.EffectiveHeight() >= 2160 && !v.IsHEVC() {
			continue
		}
		pr := opts.AllowPlayReadySL2000 || opts.AllowPlayReadySL3000
		wv := opts.AllowWidevineL3 || opts.AllowWidevineL1
		fp := opts.AllowFairPlay
		if !pr && !wv && !fp {
			// Legacy callers provide no device information for software DRM.
			if v.RequiresHardwareDRM() {
				continue
			}
		} else if !(pr && v.AllowsDRM(PlayReadyKeyFormat, opts.AllowPlayReadySL3000) ||
			wv && v.AllowsDRM(WidevineKeyFormat, opts.AllowWidevineL1) ||
			fp && v.AllowsDRM(FairPlayKeyFormat, false)) {
			continue
		}
		videos = append(videos, v)
	}
	if len(videos) == 0 {
		return nil, ErrNoVariants
	}

	var candidates []VideoVariant
	for _, v := range videos {
		if v.EffectiveHeight() <= maxTierHeight {
			candidates = append(candidates, v)
		}
	}
	if len(candidates) == 0 {
		return nil, ErrNoVariants
	}

	codecScore := func(v VideoVariant) int {
		if codecPref == VideoCodecH264 {
			if v.IsAVC() {
				return 2
			}
			return 0
		}
		if v.IsHEVC() {
			return 2
		}
		if v.IsAVC() {
			return 1
		}
		return 0
	}
	rangeScore := func(v VideoVariant) int {
		switch rangePref {
		case VideoRangeDV:
			if v.IsDolbyVision() {
				return 3
			}
			if v.IsHDR() {
				return 2
			}
			return 1
		case VideoRangeSDR:
			if v.IsSDR() {
				return 3
			}
			if v.IsHDR() {
				return 2
			}
			return 1
		default: // VideoRangeHDR: HDR10/HLG > SDR > DV (avoids Profile 5 tint mismatch on non-DV players)
			if v.IsHDR() {
				return 3
			}
			if v.IsSDR() {
				return 2
			}
			return 1
		}
	}

	slices.SortStableFunc(candidates, func(a, b VideoVariant) int {
		if c := cmp.Compare(b.EffectiveHeight(), a.EffectiveHeight()); c != 0 {
			return c
		}
		if c := cmp.Compare(codecScore(b), codecScore(a)); c != 0 {
			return c
		}
		if c := cmp.Compare(rangeScore(b), rangeScore(a)); c != 0 {
			return c
		}
		if c := comparePixelArea(b.Width, b.Height, a.Width, a.Height); c != 0 {
			return c
		}
		if c := cmp.Compare(b.FrameRate, a.FrameRate); c != 0 {
			return c
		}
		return cmp.Compare(b.Bandwidth, a.Bandwidth)
	})
	return candidates, nil
}

// SelectMVAudioRendition chooses an independent #EXT-X-MEDIA audio rendition
// for an HLS music video according to policy (AAC stereo, Atmos E-AC-3, or AC-3).
func SelectMVAudioRendition(master *MasterPlaylist, v VideoVariant, policy VideoAudioPolicy) (MediaRendition, bool) {
	if master == nil {
		return MediaRendition{}, false
	}
	all := master.AudioRenditions("")
	if len(all) == 0 {
		return MediaRendition{}, false
	}
	if policy == "" {
		policy = VideoAudioAAC
	}

	type audioGroupCodecs struct {
		hasEC3  bool
		hasAC3  bool
		hasAAC  bool
		hasALAC bool
		hasFLAC bool
	}
	groupCodecs := make(map[string]audioGroupCodecs)
	for _, mv := range master.Variants {
		if mv.Audio == "" || mv.Codecs == "" {
			continue
		}
		gc := groupCodecs[mv.Audio]
		for _, rawTok := range strings.Split(mv.Codecs, ",") {
			tok := strings.ToLower(strings.TrimSpace(rawTok))
			switch {
			case tok == "ec-3" || strings.HasPrefix(tok, "ec-3.") || tok == "ec+3" || strings.HasPrefix(tok, "ec+3."):
				gc.hasEC3 = true
			case tok == "ac-3" || strings.HasPrefix(tok, "ac-3."):
				gc.hasAC3 = true
			case strings.HasPrefix(tok, "mp4a"):
				gc.hasAAC = true
			case tok == "alac":
				gc.hasALAC = true
			case tok == "flac":
				gc.hasFLAC = true
			}
		}
		groupCodecs[mv.Audio] = gc
	}
	channelCount := func(ch string) int {
		head, _, _ := strings.Cut(strings.TrimSpace(ch), "/")
		n, err := strconv.Atoi(strings.TrimSpace(head))
		if err != nil || n < 0 {
			return 0
		}
		return n
	}

	isAtmos := func(r MediaRendition) bool {
		if r.IsSpatialDownmix() {
			return false
		}
		gc := groupCodecs[r.GroupID]
		if gc.hasEC3 {
			return true
		}
		if strings.Contains(strings.ToLower(r.Channels), "joc") {
			return true
		}
		if gc.hasAC3 || gc.hasAAC || gc.hasALAC || gc.hasFLAC {
			return false
		}
		g := strings.ToLower(r.GroupID)
		return strings.Contains(g, "atmos") || strings.Contains(g, "ec3") || strings.Contains(g, "ec-3") || strings.Contains(g, "eac3")
	}
	isAC3 := func(r MediaRendition) bool {
		if r.IsSpatialDownmix() || isAtmos(r) {
			return false
		}
		gc := groupCodecs[r.GroupID]
		if gc.hasAC3 {
			return true
		}
		if gc.hasAAC || gc.hasEC3 || gc.hasALAC || gc.hasFLAC {
			return false
		}
		g := strings.ToLower(r.GroupID)
		if strings.Contains(g, "ac3") || strings.Contains(g, "ac-3") {
			return true
		}
		return channelCount(r.Channels) >= 6
	}
	isStereoAAC := func(r MediaRendition) bool {
		if r.IsSpatialDownmix() || isAtmos(r) || isAC3(r) {
			return false
		}
		gc := groupCodecs[r.GroupID]
		if gc.hasAAC {
			return true
		}
		if gc.hasALAC || gc.hasFLAC {
			return false
		}
		return channelCount(r.Channels) <= 2
	}

	score := func(r MediaRendition) int {
		switch policy {
		case VideoAudioAtmos:
			if isAtmos(r) {
				return 4
			}
			if isAC3(r) {
				return 3
			}
			if isStereoAAC(r) {
				return 2
			}
			return 1
		case VideoAudioAC3:
			if isAC3(r) {
				return 4
			}
			if isStereoAAC(r) {
				return 3
			}
			if isAtmos(r) {
				return 2
			}
			return 1
		default: // VideoAudioAAC
			if isStereoAAC(r) {
				if v.Audio != "" && r.GroupID == v.Audio {
					return 5
				}
				return 4
			}
			if isAC3(r) {
				return 2
			}
			if isAtmos(r) {
				return 2
			}
			return 1
		}
	}

	best := all[0]
	for _, r := range all[1:] {
		if sr, sb := score(r), score(best); sr != sb {
			if sr > sb {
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
		if r.Default != best.Default {
			if r.Default {
				best = r
			}
			continue
		}
		if r.Autoselect && !best.Autoselect {
			best = r
		}
	}
	return best, true
}
