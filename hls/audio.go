package hls

import (
	"bufio"
	"regexp"
	"sort"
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
}

var alacGroupPattern = regexp.MustCompile(`^audio-alac-(?:stereo|mono)-(\d{5,6})-(\d{2})$`)

// codecGroupPatterns maps canonical audio codec names to ordered slices of
// matching Apple Music AUDIO group-ID patterns. Earlier patterns take priority
// (e.g. HE-AAC prefers audio-HE-stereo-* / audio-HE-mono-* and falls back to
// audio-stereo-64 / audio-mono-64 on older tracks; AAC binaural/downmix falls
// back to HE-AAC spatial groups when full-rate spatial groups are absent).
var codecGroupPatterns = map[string][]*regexp.Regexp{
	CodecALAC: {
		regexp.MustCompile(`^audio-alac-(?:stereo|mono)-\d{5,6}-\d{2}$`),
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
				if m := alacGroupPattern.FindStringSubmatch(audio); len(m) == 3 {
					if sampleRate == 0 {
						sampleRate = atoi(m[1])
					}
					if bitDepth == 0 {
						bitDepth = atoi(m[2])
					}
				}
			}
			out = append(out, AudioVariant{
				URI:        ResolveURL(baseURL, line),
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
			if !pat.MatchString(v.Audio) {
				continue
			}
			if canonical == CodecALAC {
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
			if strings.Contains(strings.ToLower(v.Codecs), "mp4a.40.42") {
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
