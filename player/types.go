package player

import (
	ammp4 "github.com/SyngUp/amcore-hiro-go/mp4"
	"github.com/SyngUp/amcore-hiro-go/pcm"
	"github.com/SyngUp/amcore-hiro-go/playback"
	"github.com/SyngUp/amcore-hiro-go/player/spatial"
)

// StreamInfo describes a playable audio stream. It is the metadata the cache
// keeps beside a downloaded song and the loudness information the engine uses
// for Sound Check; the network URL itself is never written to the cache.
type StreamInfo struct {
	Codec            string                  `json:"codec,omitempty"`
	RequestedQuality string                  `json:"requestedQuality,omitempty"`
	FallbackReason   playback.FallbackReason `json:"fallbackReason,omitempty"`
	URL              string                  `json:"url"`
	Type             string                  `json:"type"` // m4a (MP4 audio), flac, or mp3
	Quality          string                  `json:"quality,omitempty"`
	NoAtmos          bool                    `json:"noAtmos,omitempty"`
	NoHiRes          bool                    `json:"noHiRes,omitempty"`
	BitRate          int                     `json:"bitRate,omitempty"`
	SampleRate       int                     `json:"sampleRate,omitempty"`
	BitDepth         int                     `json:"bitDepth,omitempty"`
	Size             int64                   `json:"size,omitempty"`
	Peak             float64                 `json:"peak,omitempty"`
	Gain             float64                 `json:"gain,omitempty"`
	AlbumPeak        float64                 `json:"albumPeak,omitempty"`
	AlbumGain        float64                 `json:"albumGain,omitempty"`
}

// Format reports the decoded audio stream format.
type Format struct {
	// Spatial identifies local object rendering. ChannelMask is the
	// interleaved WAVE speaker order, zero if not explicitly specified.
	Spatial     spatial.Layout `json:"spatial,omitempty"`
	ChannelMask uint32         `json:"channelMask,omitempty"`
	Channels    int            `json:"channels,omitempty"`
	Codec       string         `json:"codec"`
	SampleRate  int            `json:"sampleRate"`
	BitDepth    int            `json:"bitDepth"`
	BitRate     int            `json:"bitRate,omitempty"`
}

// Qualities are Apple Music's audio levels, worst first.
var Qualities = playback.Qualities

// How a song that has a Dolby Atmos version plays, apart from the level.
const (
	AtmosOff        = playback.AtmosOff
	AtmosHeadphones = playback.AtmosHeadphones
	AtmosSpeakers   = playback.AtmosSpeakers
	AtmosEC3        = playback.AtmosEC3
)

// AtmosQualities are the stream qualities of the two stereo Dolby Atmos
// renderings, by the setting they were asked with.
var AtmosQualities = playback.AtmosQualities

// IsAtmos reports whether quality is one of AtmosQualities.
func IsAtmos(quality string) bool {
	return playback.IsAtmos(quality)
}

// Ask joins a level and an Atmos setting into the quality key a source is
// asked for. SplitAsk takes one apart.
func Ask(level, atmos string) string {
	return playback.Ask(level, atmos)
}

// SplitAsk is the level and the Dolby Atmos setting an Ask joined; an Atmos
// setting it doesn't know is off.
func SplitAsk(ask string) (level, atmos string) {
	return playback.SplitAsk(ask)
}

// StreamInfoFromPlayback converts a resolved [playback.Stream] into the
// player engine's [StreamInfo], preserving codec/quality and Sound Check
// loudness metadata.
func StreamInfoFromPlayback(st *playback.Stream) *StreamInfo {
	if st == nil {
		return nil
	}
	info := LoudnessInfo(st.Loudness)
	if info == nil {
		info = &StreamInfo{}
	}
	info.URL = st.URL
	info.Codec, info.RequestedQuality, info.FallbackReason = st.Codec, st.RequestedQuality, st.FallbackReason
	info.Type = st.Type
	info.Quality = st.Quality
	info.NoAtmos = st.NoAtmos
	info.BitRate = st.BitRate
	info.SampleRate = st.SampleRate
	info.BitDepth = st.BitDepth
	info.Size = st.Size
	return info
}

// TrackRequestFromStream builds a [TrackRequest] directly from a resolved
// [playback.Stream]. Callers may adjust CacheID or Quality afterward if their
// cache key differs from TrackID or st.Quality.
func TrackRequestFromStream(key, trackID string, st *playback.Stream) TrackRequest {
	if st == nil {
		return TrackRequest{
			Key:     key,
			TrackID: trackID,
		}
	}
	req := TrackRequest{
		Key:              key,
		TrackID:          trackID,
		CacheID:          playback.ScopedID(st.CacheScope, trackID),
		Quality:          st.Quality,
		URL:              st.URL,
		Open:             st.Open,
		Headers:          st.Headers.Clone(),
		ExpectedDuration: st.Duration,
		Info:             StreamInfoFromPlayback(st),
		Format: Format{
			Codec:      st.Codec,
			SampleRate: st.SampleRate,
			BitDepth:   st.BitDepth,
			BitRate:    st.BitRate,
		},
	}
	if st.Quality == "live" {
		req.Quality = ""
		req.Recovery.Retries = -1
	}
	return req
}

// LoudnessInfo turns MP4 loudness metadata into the gain fields of a stream.
func LoudnessInfo(l *ammp4.Loudness) *StreamInfo {
	if l == nil {
		return nil
	}
	st := &StreamInfo{}
	if l.LKFS != 0 {
		st.Gain = l.SoundCheckGain()
		st.Peak = l.Peak
	}
	if l.Album != nil && l.Album.LKFS != 0 {
		st.AlbumGain = l.Album.SoundCheckGain()
		st.AlbumPeak = l.Album.Peak
	}
	return st
}

// NormalizeGain is the linear gain of gainDB, limited so that a lift doesn't
// clip at peak. A peak past full scale only prevents a lift; it never turns
// the sound down further than its gain.
func NormalizeGain(gainDB, peak float64) float64 {
	return pcm.NormalizeGain(gainDB, peak)
}

// SoundCheckGain is the linear gain that loudness metadata gives a track when
// Sound Check is enabled, target loudness -16 LKFS with true-peak limiting.
func SoundCheckGain(l *ammp4.Loudness, enabled bool) float64 {
	if !enabled || l == nil {
		return 1
	}
	return NormalizeGain(l.SoundCheckGain(), l.Peak)
}

// StreamGain is the normalizing gain of st, at the album's loudness when
// album is true, or 1 where the source didn't measure it.
func StreamGain(st *StreamInfo, album bool) float64 {
	if st == nil {
		return 1
	}
	gain, peak := st.Gain, st.Peak
	if album && (st.AlbumGain != 0 || st.AlbumPeak != 0) {
		gain, peak = st.AlbumGain, st.AlbumPeak
	}
	return NormalizeGain(gain, peak)
}
