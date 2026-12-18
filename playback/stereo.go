package playback

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/playback/stereo"
)

// StereoRequest selects an online rendition for stereo-only clients. The
// default is Hi-Res with quality-first fallback. Slot overrides the preferences
// and requires an exact match from [stereo.Slots].
type StereoRequest struct {
	Level string
	Atmos string
	Mode  QualityMode
	Slot  string
}

func (r StereoRequest) preferences() qualityAsk {
	level := strings.ToLower(strings.TrimSpace(r.Level))
	if !slices.Contains(Qualities, level) {
		level = stereo.HiRes
	}
	atmos := strings.ToLower(strings.TrimSpace(r.Atmos))
	if atmos != AtmosHeadphones && atmos != AtmosSpeakers {
		atmos = AtmosOff
	}
	return qualityAsk{level: level, atmos: atmos}
}

func (opts EnhancedSelectOptions) stereoPolicy(mode QualityMode) QualityPolicy {
	return QualityPolicy{
		Mode: mode, MaxSampleRate: opts.MaxSampleRate, MaxBitDepth: opts.MaxBitDepth, MaxBitRate: opts.MaxBitRate,
	}
}

// Select resolves a stereo request through [SelectEnhancedStream]. The
// request and hints determine Codec, EnhancedHLS and HiResLossless; opts
// supplies source callbacks, transport and optional ceilings. Only missing
// renditions permit fallback, never transport or account failures.
func (r StereoRequest) Select(ctx context.Context, hints AudioHints, opts EnhancedSelectOptions) (*EnhancedSelection, SelectionResult, error) {
	var audio audioInfo
	audio.apply(hints)
	policy := opts.stereoPolicy(r.Mode)
	ask := r.preferences()
	opts.EnhancedHLS = audio.master
	hiRes := audio.hiRes || !audio.traitsKnown
	// Strict preferences bypass catalog hints. An explicit inventory pick
	// can reuse the catalog master but must always verify Hi-Res on device
	// when the catalog falls short, even with negative traits.
	if slot := strings.ToLower(strings.TrimSpace(r.Slot)); slot != "" {
		if !slices.Contains(stereo.Slots(), slot) {
			return nil, SelectionResult{}, ErrQualityUnavailable
		}
		ask, policy.Mode, hiRes = splitQuality(slot), Strict, true
	} else if policy.Mode == Strict {
		opts.EnhancedHLS, hiRes = "", false
	}
	if err := policy.validate(Ask(ask.level, ask.atmos)); err != nil {
		return nil, SelectionResult{}, err
	}
	cs, wanted := policy.candidates(ask, audio, audio.traitsKnown)
	var lastErr error
	for _, c := range cs {
		if err := ctx.Err(); err != nil {
			return nil, SelectionResult{}, err
		}
		opts.Codec, opts.MaxSampleRate, opts.MaxBitDepth = c.codec, c.maxRate, c.maxBits
		opts.HiResLossless = hiRes && c.quality == stereo.HiRes
		selected, err := SelectEnhancedStream(ctx, opts)
		if err != nil {
			if errors.Is(err, hls.ErrCodecNotFound) || errors.Is(err, ErrQualityUnavailable) || errors.Is(err, ErrNoEnhancedHLS) {
				lastErr = err
				continue
			}
			return nil, SelectionResult{}, err
		}
		if policy.Mode == Strict && c.quality == stereo.HiRes && selected.Variant.SampleRate <= losslessMaxRate {
			return nil, SelectionResult{}, ErrQualityUnavailable
		}
		result := c.stereoSelection(selected.Variant)
		result.RequestedQuality = wanted
		if result.ActualQuality != wanted {
			result.FallbackReason = FallbackUnavailable
			if policy.Mode == PreferStability {
				result.FallbackReason = FallbackStability
			} else if policy.MaxSampleRate > 0 && policy.MaxSampleRate <= losslessMaxRate && c.quality == stereo.HiRes {
				result.FallbackReason = FallbackLimit
			}
		}
		return selected, result, nil
	}
	return nil, SelectionResult{}, lastErr
}

// ResolveStereoStreams inventories the best variant in each stereo slot
// without fetching media playlists or keys. As in [StereoRequest.Select],
// source hints and the profile determine Codec, EnhancedHLS and HiResLossless.
func ResolveStereoStreams(ctx context.Context, hints AudioHints, opts EnhancedSelectOptions) ([]stereo.Stream, error) {
	var audio audioInfo
	audio.apply(hints)
	opts.Codec, opts.EnhancedHLS, opts.HiResLossless = "", audio.master, audio.hiRes || !audio.traitsKnown
	set, err := ResolveEnhancedVariants(ctx, opts)
	if err != nil {
		return nil, err
	}
	return stereoStreams(set.Variants, opts.stereoPolicy(Strict)), nil
}

func stereoStreams(variants []hls.AudioVariant, policy QualityPolicy) []stereo.Stream {
	var out []stereo.Stream
	for _, slot := range stereo.Slots() {
		cs, _ := policy.candidates(splitQuality(slot), audioInfo{}, false)
		c := cs[0]
		v, err := hls.SelectAudioVariant(variants, c.codec, hls.SelectOptions{
			MaxSampleRate: c.maxRate, MaxBitDepth: c.maxBits, MaxBitRate: policy.MaxBitRate,
		})
		if err != nil || slot == stereo.HiRes && v.SampleRate <= losslessMaxRate {
			continue
		}
		s := c.stereoSelection(v)
		// Older HE tracks use audio-stereo-64, matching both AAC selectors.
		if slot == stereo.High && s.BitRate > 0 && s.BitRate <= 64000 {
			continue
		}
		out = append(out, stereo.Stream{
			Slot: slot, Quality: slot, AudioGroup: v.Audio, Codec: s.Codec,
			BitDepth: s.BitDepth, SampleRate: s.SampleRate, BitRate: s.BitRate,
		})
	}
	return out
}

func (c candidate) stereoSelection(v hls.AudioVariant) SelectionResult {
	codecs := strings.ToLower(strings.TrimSpace(v.Codecs))
	if codecs == "" {
		codecs = c.codec
	}
	// Stereo clients report decoder families, not the helper's HLS kinds.
	codec := "aac"
	switch {
	case strings.Contains(codecs, "alac"):
		codec = "alac"
	case strings.Contains(codecs, "ec-3") || codecs == "ec3":
		codec = "ec3"
	case strings.Contains(codecs, "ac-3") || codecs == "ac3":
		codec = "ac3"
	}
	quality := c.quality
	if codec == "alac" {
		quality = stereo.SlotForSignal("", codec, v.SampleRate, 0)
	}
	return SelectionResult{
		ActualQuality: quality,
		Codec:         codec, BitDepth: v.BitDepth, SampleRate: v.SampleRate, BitRate: v.BitRate(),
	}
}
