package playback

import (
	"strings"

	"github.com/SyngUp/amcore-hiro-go/playback/stereo"
)

// Qualities are Apple Music's audio levels, worst first.
var Qualities = []string{stereo.Efficient, stereo.High, stereo.Lossless, stereo.HiRes}

// How a song that has a Dolby Atmos version plays, apart from the level.
const (
	AtmosOff        = ""
	AtmosHeadphones = "headphones"
	AtmosSpeakers   = "speakers"
	AtmosEC3        = "ec3"
)

// AtmosQualities are the stream qualities of Dolby Atmos renderings, by the
// setting they were asked with.
var AtmosQualities = map[string]string{
	AtmosHeadphones: stereo.AtmosBinaural,
	AtmosSpeakers:   stereo.AtmosDownmix,
	AtmosEC3:        "atmos-ec3",
}

// IsLossless reports whether quality is one of the ALAC lossless levels.
func IsLossless(quality string) bool {
	return quality == "lossless" || quality == "hires"
}

// IsAtmos reports whether quality is one of [AtmosQualities].
func IsAtmos(quality string) bool {
	return quality == AtmosQualities[AtmosHeadphones] ||
		quality == AtmosQualities[AtmosSpeakers] ||
		quality == AtmosQualities[AtmosEC3]
}

// Ask joins a level and an Atmos setting into the quality key a source is
// asked for. [SplitAsk] takes one apart.
func Ask(level, atmos string) string {
	if atmos == AtmosOff {
		return level
	}
	return level + "+" + atmos
}

// SplitAsk is the level and the Dolby Atmos setting an [Ask] joined; an Atmos
// setting it doesn't know is [AtmosOff]. A standalone Atmos request or
// rendition name uses the high tier as its stereo fallback.
func SplitAsk(ask string) (level, atmos string) {
	ask = strings.ToLower(strings.TrimSpace(ask))
	switch ask {
	case "atmos-headphones", stereo.AtmosBinaural:
		return "high", AtmosHeadphones
	case "atmos-speakers", stereo.AtmosDownmix:
		return "high", AtmosSpeakers
	case "atmos-ec3", "ec3", "ec-3", "atmos-native", "atmos-surround":
		return "high", AtmosEC3
	}
	level, atmos, _ = strings.Cut(ask, "+")
	if _, ok := AtmosQualities[atmos]; !ok {
		atmos = AtmosOff
	}
	return level, atmos
}

// IsCodecDowngrade reports whether falling back from requested to actual
// represents a lossy quality downgrade (for example ALAC -> AAC, Dolby Atmos ->
// stereo AAC, or AAC -> HE-AAC). Equivalent lossless transcodes (ALAC <-> FLAC)
// and identical codecs return false.
func IsCodecDowngrade(requested, actual string) bool {
	req := strings.ToLower(strings.TrimSpace(requested))
	act := strings.ToLower(strings.TrimSpace(actual))
	if req == "" || act == "" || req == act {
		return false
	}
	if act == "aac-lc" {
		return true
	}
	switch req {
	case "alac":
		return act != "flac"
	case "flac":
		return act != "alac"
	case "ec3", "ac3":
		return act == "aac" || act == "aac-classic" || act == "he" || act == "xhe" || act == "aac-binaural" || act == "aac-downmix" || act == "he-binaural" || act == "he-downmix"
	case "aac", "aac-classic":
		return act == "he" || act == "xhe" || act == "he-binaural" || act == "he-downmix"
	default:
		return false
	}
}

// CodecDisplayName formats a canonical codec identifier for concise English messages.
func CodecDisplayName(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "alac":
		return "ALAC"
	case "flac":
		return "FLAC"
	case "ec3":
		return "Dolby Atmos"
	case "ac3":
		return "Dolby Digital"
	case "aac":
		return "AAC"
	case "aac-classic":
		return "AAC Classic"
	case "he":
		return "HE-AAC"
	case "xhe":
		return "xHE-AAC"
	case "aac-binaural":
		return "AAC Binaural"
	case "aac-downmix":
		return "AAC Downmix"
	case "he-binaural":
		return "HE-AAC Binaural"
	case "he-downmix":
		return "HE-AAC Downmix"
	case "aac-lc":
		return "AAC-LC"
	default:
		return strings.ToUpper(strings.TrimSpace(codec))
	}
}
