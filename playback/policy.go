package playback

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// QualityMode determines what happens when the preferred rendition is missing.
type QualityMode string

const (
	// PreferQuality tries the requested rendition first, then native alternatives.
	PreferQuality QualityMode = ""
	// Strict requires the requested tier. Hi-Res must actually exceed 48 kHz.
	Strict QualityMode = "strict"
	// PreferStability tries stereo AAC and HE-AAC before high bandwidth options.
	PreferStability QualityMode = "stable"
)

// QualityPolicy limits rendition selection. Zero values retain the default
// resolver behavior. Sample rate (Hz) and depth apply to lossless tracks.
// MaxBitRate is in bits/s, using the advertised group rate or HLS bandwidth.
type QualityPolicy struct {
	Mode          QualityMode `json:"mode,omitempty"`
	MaxSampleRate int         `json:"maxSampleRate,omitempty"`
	MaxBitDepth   int         `json:"maxBitDepth,omitempty"`
	MaxBitRate    int         `json:"maxBitRate,omitempty"`
}

// FallbackReason explains a change from the caller's preferred rendition.
type FallbackReason string

const (
	FallbackUnavailable FallbackReason = "unavailable"
	FallbackLimit       FallbackReason = "limit"
	FallbackStability   FallbackReason = "stability"
	FallbackTemporary   FallbackReason = "temporary"
	FallbackFixed       FallbackReason = "fixed"
)

// ErrQualityUnavailable means no rendition satisfied the requested policy.
var ErrQualityUnavailable = errors.New("playback: requested quality unavailable")

// SelectionResult contains only media attributes safe for diagnostics.
type SelectionResult struct {
	RequestedQuality string
	ActualQuality    string
	Codec            string
	SampleRate       int
	BitDepth         int
	BitRate          int
	FallbackReason   FallbackReason
}

// Selection reports the requested and delivered formats without stream URLs.
func (s *Stream) Selection() SelectionResult {
	return SelectionResult{RequestedQuality: s.RequestedQuality, ActualQuality: s.Quality, Codec: s.Codec,
		SampleRate: s.SampleRate, BitDepth: s.BitDepth, BitRate: s.BitRate, FallbackReason: s.FallbackReason}
}

func (p QualityPolicy) validate(quality string) error {
	if p.Mode != PreferQuality && p.Mode != Strict && p.Mode != PreferStability ||
		p.MaxSampleRate < 0 || p.MaxBitDepth < 0 || p.MaxBitRate < 0 {
		return errorf("quality", "unsupported", nil, "invalid quality policy")
	}
	if p.Mode == Strict {
		level, spatial, combined := strings.Cut(quality, "+")
		if !(slices.Contains(Qualities, level) && (!combined || spatial == AtmosHeadphones || spatial == AtmosSpeakers || spatial == AtmosEC3)) &&
			!IsAtmos(quality) && quality != "atmos-headphones" && quality != "atmos-speakers" && quality != "ec3" && quality != "ec-3" && quality != "live" {
			return errorf("quality", "unsupported", nil, "unknown quality %q", quality)
		}
	}
	return nil
}

func (p QualityPolicy) key() string {
	if p == (QualityPolicy{}) {
		return ""
	}
	return fmt.Sprintf("|%s|%d|%d|%d", p.Mode, p.MaxSampleRate, p.MaxBitDepth, p.MaxBitRate)
}

func (p QualityPolicy) limited() bool {
	return p.MaxSampleRate > 0 || p.MaxBitDepth > 0 || p.MaxBitRate > 0
}

func (p QualityPolicy) candidates(ask qualityAsk, audio audioInfo, known bool) ([]candidate, string) {
	wanted := ask.level
	if ask.atmos != "" {
		wanted = AtmosQualities[ask.atmos]
	}
	// In strict mode verify the manifest directly, even when catalog hints
	// were absent or are stale.
	cs := candidatesFor(ask, audio, known && p.Mode != Strict)
	if p.Mode == Strict {
		cs = cs[:1]
	}
	if p.Mode == PreferStability && (ask.atmos != "" || IsLossless(ask.level)) {
		slices.SortStableFunc(cs, func(a, b candidate) int {
			rank := func(c candidate) int {
				switch c.quality {
				case "high":
					return 0
				case "efficient":
					return 1
				default:
					return 2
				}
			}
			return rank(a) - rank(b)
		})
	}
	for i := range cs {
		c := &cs[i]
		if c.codec == "alac" {
			if p.MaxSampleRate > 0 {
				c.maxRate = min(c.maxRate, p.MaxSampleRate)
			}
			if p.MaxBitDepth > 0 {
				c.maxBits = min(c.maxBits, p.MaxBitDepth)
			}
		}
	}
	return cs, wanted
}

func unavailableQuality() error {
	return &Error{Op: "quality", Code: "unavailable", Err: ErrQualityUnavailable}
}

// FixedAAC applies the same limits as a library upload to a source that
// supplies only high-quality stereo AAC, including app-specific providers.
// The result can be checked before making any media or license requests.
func (p QualityPolicy) FixedAAC(quality string, bitRate int) (SelectionResult, error) {
	req := Request{Quality: quality}
	normalizeRequest(&req)
	if err := p.validate(req.Quality); err != nil {
		return SelectionResult{}, err
	}
	if p.Mode == Strict && req.Quality != "high" || p.MaxBitRate > 0 && (bitRate <= 0 || bitRate > p.MaxBitRate) {
		return SelectionResult{}, unavailableQuality()
	}
	s := SelectionResult{RequestedQuality: req.Quality, ActualQuality: "high", Codec: "aac", BitRate: bitRate}
	if req.Quality != "high" {
		s.FallbackReason = FallbackFixed
	}
	return s, nil
}
