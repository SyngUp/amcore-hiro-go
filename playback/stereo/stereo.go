// Package stereo describes the stereo playback profile without importing the
// resolver or its media dependencies. It is safe to use in browser clients.
package stereo

const (
	HiRes         = "hires"
	Lossless      = "lossless"
	AtmosEC3      = "atmos-ec3"
	AtmosBinaural = "atmos-binaural"
	AtmosDownmix  = "atmos-downmix"
	High          = "high"
	Efficient     = "efficient"
)

// Slots returns the online renditions in inventory order. Spatial mixes are
// stereo AAC, not the standalone multichannel streams supported by native players.
func Slots() []string {
	return []string{HiRes, Lossless, AtmosBinaural, AtmosDownmix, High, Efficient}
}

// SpatialSlots returns the online renditions in inventory order for players
// that also support standalone Dolby Atmos (EC-3 JOC) playback.
func SpatialSlots() []string {
	return []string{HiRes, Lossless, AtmosEC3, AtmosBinaural, AtmosDownmix, High, Efficient}
}

// Stream is a single advertised rendition, without signed playlist URLs.
type Stream struct {
	Slot       string `json:"slot"`
	Codec      string `json:"codec"`
	BitDepth   int    `json:"bit_depth,omitempty"`
	SampleRate int    `json:"sample_rate,omitempty"`
	BitRate    int    `json:"bitrate,omitempty"`
	Quality    string `json:"quality,omitempty"`
	AudioGroup string `json:"audio_group,omitempty"`
}

// SlotForSignal identifies the active rendition. Sample rate distinguishes
// lossless tiers; for AAC a reported mix or tier takes precedence over bitrate.
func SlotForSignal(quality, codec string, sampleRate, bitRate int) string {
	switch {
	case quality == AtmosBinaural || quality == AtmosDownmix:
		return quality
	case quality == AtmosEC3 || codec == "ec3" || codec == "ec-3":
		return AtmosEC3
	case codec == "alac" || codec == "flac":
		if sampleRate > 48000 {
			return HiRes
		}
		return Lossless
	case quality == Efficient || quality == High:
		return quality
	case codec == "aac" && bitRate > 0 && bitRate <= 64000:
		return Efficient
	case codec != "":
		return High
	default:
		return ""
	}
}
