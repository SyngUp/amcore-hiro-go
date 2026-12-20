package hls

import (
	"bufio"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// AudioVariant is one audio rendition declared in an HLS master playlist.
type AudioVariant struct {
	URI        string
	Audio      string // AUDIO / GROUP-ID identifier (e.g. "audio-alac-stereo-96000-24")
	Codecs     string // CODECS attribute (e.g. "alac", "mp4a.40.2", "ec-3")
	Bandwidth  int    // AVERAGE-BANDWIDTH if present, otherwise BANDWIDTH
	BitDepth   int    // BIT-DEPTH / bit_depth (for ALAC)
	SampleRate int    // SAMPLE-RATE / sample_rate (for ALAC)
	Channels   string // CHANNELS from #EXT-X-MEDIA, if declared
}

// SelectOptions constrains audio variant selection. Zero values impose no limit.
type SelectOptions struct {
	MaxSampleRate int // Maximum ALAC sample rate in Hz (e.g. 48000 for standard Lossless)
	MaxBitDepth   int // Maximum ALAC bit depth (e.g. 24)
	MaxBitRate    int // Maximum advertised bit rate in bits/s, zero for unlimited
}

var alacGroupPattern = regexp.MustCompile(`(?i)^audio-alac-(?:(?:stereo|mono)-)?([0-9]+(?:[.][0-9]+)?)-(16|20|24|32)$`)

// ParseALACAudioGroup parses an audio-alac-* HLS group into (sampleRate, bitDepth).
// It accepts kHz tokens (44/44.1/48/96) as well as fully spelled rates (44100).
func ParseALACAudioGroup(group string) (sampleRate, bitDepth int, ok bool) {
	m := alacGroupPattern.FindStringSubmatch(strings.TrimSpace(group))
	if len(m) != 3 {
		return 0, 0, false
	}
	number, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, 0, false
	}
	if number == 44 {
		number = 44.1
	}
	if number < 1000 {
		sampleRate = int(math.Round(number * 1000))
	} else {
		sampleRate = int(number)
	}
	if sampleRate < 8000 || sampleRate > 384000 {
		return 0, 0, false
	}
	bitDepth, err = strconv.Atoi(m[2])
	if err != nil {
		return 0, 0, false
	}
	return sampleRate, bitDepth, true
}

var audioGroupKeywordTokens = map[string]bool{
	"alac": true, "aac": true, "he": true, "he2": true, "heaac": true,
	"atmos": true, "ac3": true, "ec3": true, "eac3": true, "mp3": true,
	"opus": true, "flac": true, "lpcm": true, "pcm": true, "dolby": true,
	"mono": true, "stereo": true, "binaural": true, "downmix": true, "2ch": true, "6ch": true,
	"8ch": true, "5.1": true, "7.1": true,
}

var audioDepthTokens = map[float64]bool{16: true, 20: true, 24: true, 32: true}
var audioKhzTokens = map[float64]bool{32: true, 44: true, 44.1: true, 48: true, 88: true, 96: true, 176: true, 192: true}

// ValidateAudioGroupName validates an HLS audio-* GROUP-ID.
func ValidateAudioGroupName(group string) (string, error) {
	name := strings.TrimSpace(group)
	if name == "" {
		return "", fmt.Errorf("hls: empty audio group name")
	}
	low := strings.ToLower(name)
	if !strings.HasPrefix(low, "audio-") {
		return "", fmt.Errorf("hls: audio group name must start with \"audio-\": %q", name)
	}
	if strings.HasPrefix(low, "audio-alac") {
		if _, _, ok := ParseALACAudioGroup(name); !ok {
			return "", fmt.Errorf("hls: invalid ALAC audio group %q", name)
		}
		return name, nil
	}
	body := name[len("audio-"):]
	tokens := strings.Split(body, "-")
	if body == "" {
		return "", fmt.Errorf("hls: invalid audio group syntax %q", name)
	}
	for _, tok := range tokens {
		if tok == "" {
			return "", fmt.Errorf("hls: invalid audio group syntax %q", name)
		}
	}
	sawNumeric, sawRate := false, false
	for i, tok := range tokens {
		if audioGroupKeywordTokens[strings.ToLower(tok)] {
			continue
		}
		number, err := strconv.ParseFloat(tok, 64)
		if err != nil {
			return "", fmt.Errorf("hls: unknown audio group token %q in %q", tok, name)
		}
		sawNumeric = true
		if sawRate && audioDepthTokens[number] {
			continue
		}
		if number >= 1000 {
			if number < 8000 || number > 384000 {
				return "", fmt.Errorf("hls: audio group sample rate out of range in %q", name)
			}
			sawRate = true
			continue
		}
		if audioKhzTokens[number] {
			hasLaterDepth := false
			for _, later := range tokens[i+1:] {
				if v, err := strconv.ParseFloat(later, 64); err == nil && audioDepthTokens[v] {
					hasLaterDepth = true
					break
				}
			}
			if hasLaterDepth {
				sawRate = true
				continue
			}
		}
		if sawRate {
			return "", fmt.Errorf("hls: audio group bit depth must be 16/20/24/32 in %q", name)
		}
		if number < 8 || number > 1536 {
			return "", fmt.Errorf("hls: audio group bitrate out of range in %q", name)
		}
	}
	if !sawNumeric {
		return "", fmt.Errorf("hls: audio group name must carry a rate/bitrate/depth token: %q", name)
	}
	return name, nil
}

// codecGroupPatterns maps canonical audio codec names to ordered slices of
// matching Apple Music AUDIO group-ID patterns. Earlier patterns take priority
// (e.g. HE-AAC prefers audio-HE-stereo-* / audio-HE-mono-* and falls back to
// audio-stereo-64 / audio-mono-64 on older tracks; AAC binaural/downmix falls
// back to HE-AAC spatial groups when full-rate spatial groups are absent).
var codecGroupPatterns = map[string][]*regexp.Regexp{
	CodecALAC: {
		alacGroupPattern,
	},
	CodecAAC: {
		regexp.MustCompile(`^audio-(?:stereo|mono)-\d{2,3}$`),
	},
	CodecHE: {
		regexp.MustCompile(`^audio-HE-(?:stereo|mono)-\d{2,3}$`),
		regexp.MustCompile(`^audio-(?:stereo|mono)-64$`),
	},
	CodecXHE: {
		regexp.MustCompile(`^audio-(?:xhe|usac)-(?:stereo|mono)-\d{2,3}$`),
	},
	CodecAACBinaural: {
		regexp.MustCompile(`^audio-(?:stereo|mono)-\d{2,3}-binaural$`),
		regexp.MustCompile(`^audio-HE-(?:stereo|mono)-\d{2,3}-binaural$`),
	},
	CodecAACDownmix: {
		regexp.MustCompile(`^audio-(?:stereo|mono)-\d{2,3}-downmix$`),
		regexp.MustCompile(`^audio-HE-(?:stereo|mono)-\d{2,3}-downmix$`),
	},
	CodecHEBinaural: {
		regexp.MustCompile(`^audio-HE-(?:stereo|mono)-\d{2,3}-binaural$`),
	},
	CodecHEDownmix: {
		regexp.MustCompile(`^audio-HE-(?:stereo|mono)-\d{2,3}-downmix$`),
	},
	CodecEC3: {
		regexp.MustCompile(`^audio-(?:atmos|ec3)-\d{3,4}$`),
	},
	CodecAC3: {
		regexp.MustCompile(`^audio-ac3-\d{3}$`),
	},
}

// NormalizeAudioCodec canonicalizes common audio codec aliases (e.g. "binaural"
// -> "aac-binaural", "downmix" -> "aac-downmix", "atmos" -> "ec3", "he-aac" -> "he",
// "xhe-aac"/"usac" -> "xhe").
func NormalizeAudioCodec(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "binaural":
		return CodecAACBinaural
	case "downmix":
		return CodecAACDownmix
	case "atmos":
		return CodecEC3
	case "he-aac", "heaac":
		return CodecHE
	case "xhe-aac", "xheaac", "usac":
		return CodecXHE
	default:
		return strings.ToLower(strings.TrimSpace(codec))
	}
}

// KnownAudioCodec reports whether codec is a supported master-playlist audio codec.
func KnownAudioCodec(codec string) bool {
	_, ok := codecGroupPatterns[NormalizeAudioCodec(codec)]
	return ok
}

// ParseAudioMaster parses an Apple Music HLS master playlist and returns all
// stream variants with URIs resolved against baseURL. Quality metadata
// (SampleRate, BitDepth, Channels) is joined from #EXT-X-MEDIA groups, with
// fallback to #EXT-X-STREAM-INF attributes and stable ALAC group names.
func ParseAudioMaster(body, baseURL string) []AudioVariant {
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	var out []AudioVariant
	var pending map[string]string
	mediaExtras := make(map[string]map[string]string)

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			attrs := ParseAttrs(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
			if gid := attrs["GROUP-ID"]; gid != "" {
				mediaExtras[gid] = attrs
			}
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			pending = ParseAttrs(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
		case pending != nil && line != "" && !strings.HasPrefix(line, "#"):
			audio := pending["AUDIO"]
			extras := mediaExtras[audio]
			sampleRate := atoi(firstNonEmpty(extras["SAMPLE-RATE"], extras["sample_rate"], pending["SAMPLE-RATE"]))
			bitDepth := atoi(firstNonEmpty(extras["BIT-DEPTH"], extras["bit_depth"], pending["BIT-DEPTH"]))
			if sampleRate == 0 || bitDepth == 0 {
				if sr, bd, ok := ParseALACAudioGroup(audio); ok {
					if sampleRate == 0 {
						sampleRate = sr
					}
					if bitDepth == 0 {
						bitDepth = bd
					}
				}
			}
			out = append(out, AudioVariant{
				URI:        ResolveMediaURL(baseURL, line),
				Audio:      audio,
				Codecs:     pending["CODECS"],
				Bandwidth:  atoi(firstNonEmpty(pending["AVERAGE-BANDWIDTH"], pending["BANDWIDTH"])),
				BitDepth:   bitDepth,
				SampleRate: sampleRate,
				Channels:   extras["CHANNELS"],
			})
			pending = nil
		}
	}
	return out
}

// BitRate returns the nominal encoded rate of a group, falling back to
// its advertised HLS bandwidth. ALAC group names end in the sample depth.
func (v AudioVariant) BitRate() int {
	if !alacGroupPattern.MatchString(v.Audio) {
		if nominal := GroupBitRate(v.Audio); nominal > 0 {
			return nominal
		}
	}
	return v.Bandwidth
}

func (o SelectOptions) permits(v AudioVariant) bool {
	if o.MaxBitRate <= 0 {
		return true
	}
	rate := v.BitRate()
	return rate > 0 && rate <= o.MaxBitRate
}

// SelectAudioVariant picks the highest-bandwidth variant matching codec within
// opts. The input slice is never mutated. Returns CodecNotFoundError when no
// matching variant exists.
func SelectAudioVariant(variants []AudioVariant, codec string, opts SelectOptions) (AudioVariant, error) {
	canonical := NormalizeAudioCodec(codec)
	patterns, ok := codecGroupPatterns[canonical]
	if !ok {
		return AudioVariant{}, CodecNotFoundError{Codec: codec}
	}
	for _, pat := range patterns {
		var filtered []AudioVariant
		for _, v := range variants {
			if !pat.MatchString(v.Audio) || !opts.permits(v) {
				continue
			}
			if canonical == CodecALAC {
				if sr, bd, ok := ParseALACAudioGroup(v.Audio); ok {
					if v.SampleRate == 0 {
						v.SampleRate = sr
					}
					if v.BitDepth == 0 {
						v.BitDepth = bd
					}
				}
				if opts.MaxSampleRate > 0 && v.SampleRate > opts.MaxSampleRate {
					continue
				}
				if opts.MaxBitDepth > 0 && v.BitDepth > opts.MaxBitDepth {
					continue
				}
			}
			filtered = append(filtered, v)
		}
		if len(filtered) > 0 {
			sort.SliceStable(filtered, func(i, j int) bool {
				return filtered[i].Bandwidth > filtered[j].Bandwidth
			})
			return filtered[0], nil
		}
	}
	// Secondary CODECS-based match for xHE-AAC / USAC (mp4a.40.42) when Apple
	// emits a generic AUDIO group name instead of audio-xhe-*.
	if canonical == CodecXHE {
		var filtered []AudioVariant
		for _, v := range variants {
			if opts.permits(v) && strings.Contains(strings.ToLower(v.Codecs), "mp4a.40.42") {
				filtered = append(filtered, v)
			}
		}
		if len(filtered) > 0 {
			sort.SliceStable(filtered, func(i, j int) bool {
				return filtered[i].Bandwidth > filtered[j].Bandwidth
			})
			return filtered[0], nil
		}
	}
	return AudioVariant{}, CodecNotFoundError{Codec: codec}
}

const (
	webALACMaxSampleRate = 48000
	topHiResSampleRate   = 192000
	topHiResBitDepth     = 24
)

// MasterSatisfiesALAC reports whether a parsed HLS master playlist (such as a
// catalog extendedAssetUrls.enhancedHls manifest) already advertises an ALAC
// rendition that meets the caller's (maxSampleRate, maxBitDepth) ceiling
// (0 = uncapped), allowing callers to skip a Store subPlaybackDispatch call.
//
// Specifically:
//   - For caps <= 48000 Hz, any matching ALAC rendition suffices (web catalog
//     enhancedHls matches device subPlaybackDispatch across <=48 kHz ALAC).
//   - For caps > 48000 Hz, the best matching rendition must reach maxSampleRate
//     and maxBitDepth (defaulting bit depth to 24 when uncapped).
//   - When maxSampleRate <= 0 (uncapped Hi-Res), only a rendition reaching
//     192 kHz / 24-bit is guaranteed not to have a higher tier omitted from
//     the web catalog manifest.
func MasterSatisfiesALAC(variants []AudioVariant, maxSampleRate, maxBitDepth int) bool {
	best, err := SelectAudioVariant(variants, CodecALAC, SelectOptions{
		MaxSampleRate: maxSampleRate,
		MaxBitDepth:   maxBitDepth,
	})
	if err != nil {
		return false
	}
	if maxSampleRate > 0 && maxSampleRate <= webALACMaxSampleRate {
		return true
	}
	wantRate := maxSampleRate
	if wantRate <= 0 {
		wantRate = topHiResSampleRate
	}
	wantBits := maxBitDepth
	if wantBits <= 0 {
		wantBits = topHiResBitDepth
	}
	return best.SampleRate >= wantRate && best.BitDepth >= wantBits
}

// codecKeySuffix returns the Apple FairPlay key URI suffix expected for codec
// ("c23" for ALAC, "c22" for AAC/HE-AAC/xHE-AAC, "c24" for Atmos/AC-3/spatial),
// or "" when codec has no codec-specific key suffix.
func codecKeySuffix(codec string) string {
	switch NormalizeAudioCodec(codec) {
	case CodecALAC:
		return "c23"
	case CodecAAC, "aac-lc", CodecHE, "aac-he", CodecXHE:
		return "c22"
	case CodecEC3, CodecAC3, CodecAACBinaural, CodecAACDownmix, CodecHEBinaural, CodecHEDownmix:
		return "c24"
	default:
		return ""
	}
}

func hasKeySuffix(key, suffix string) bool {
	if suffix == "" || !strings.HasSuffix(key, suffix) {
		return false
	}
	if len(key) == len(suffix) {
		return true
	}
	prev := key[len(key)-len(suffix)-1]
	return prev == '/' || prev == '-' || prev == '_' || prev == '.' || prev == ':'
}

// FilterKeysForCodec filters a media playlist's FairPlay key list down to the
// keys matching codec while preserving appearance order and removing duplicates.
//
// Apple Music media playlists sometimes list multiple skd:// keys for different
// codecs. FilterKeysForCodec matches keys by suffix:
//   - alac -> c23
//   - aac, aac-lc, he, aac-he, xhe -> c22
//   - ec3, ac3, atmos, binaural, downmix, aac-binaural, aac-downmix, he-binaural, he-downmix -> c24
//
// PrefetchKey (when present) is always retained. If no content key matches the
// codec-specific suffix, FilterKeysForCodec falls back to keys ending in "c6";
// if still no content key matches, the deduplicated original slice is returned.
func FilterKeysForCodec(keys []string, codec string) []string {
	if len(keys) == 0 {
		return nil
	}
	dedup := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if k == "" {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		dedup = append(dedup, k)
	}
	if len(dedup) == 0 {
		return nil
	}

	selectBySuffix := func(suffix string) ([]string, bool) {
		out := make([]string, 0, len(dedup))
		matchedContent := false
		for _, k := range dedup {
			if k == PrefetchKey {
				out = append(out, k)
				continue
			}
			if hasKeySuffix(strings.ToLower(k), suffix) {
				out = append(out, k)
				matchedContent = true
			}
		}
		return out, matchedContent
	}

	if primary := codecKeySuffix(codec); primary != "" {
		if out, ok := selectBySuffix(primary); ok {
			return out
		}
	}
	if out, ok := selectBySuffix("c6"); ok {
		return out
	}
	return dedup
}

// WebPlaybackKeys selects content keys only. Unlike native masters,
// WebPlayback renditions cannot use the placeholder prefetch key.
func WebPlaybackKeys(keys []string, codec string) []string {
	return slices.DeleteFunc(FilterKeysForCodec(keys, codec), func(k string) bool { return k == PrefetchKey })
}
