package audio

import (
	"errors"
	"math"
	"slices"
)

// Processor runs on the mixer thread after resampling and before a voice
// joins the mix. Samples are interleaved stereo. Methods must not block,
// retain samples or call the player. Reset discards history after a seek.
type Processor interface {
	Process(samples []float32, sampleRate int)
	Reset()
}

// LayoutProcessor can process multichannel output in WAVE speaker order.
// The mixer bypasses stereo-only effects when more than two speakers are
// in use. The same realtime constraints as Processor apply.
type LayoutProcessor interface {
	Processor
	ProcessLayout(samples []float32, sampleRate int, channelMask uint32)
}

func processLayout(p Processor, pcm []float32, rate int, layout speakerLayout) {
	if layout == stereoLayout {
		p.Process(pcm, rate)
	} else if effect, ok := p.(LayoutProcessor); ok {
		effect.ProcessLayout(pcm, rate, uint32(layout))
	}
}

// Chain processes a voice in order. Each voice needs its own filter state.
type Chain []Processor

func (c Chain) Process(samples []float32, rate int) {
	for _, p := range c {
		p.Process(samples, rate)
	}
}
func (c Chain) ProcessLayout(samples []float32, rate int, mask uint32) {
	for _, p := range c {
		processLayout(p, samples, rate, speakerLayout(mask))
	}
}
func (c Chain) Reset() {
	for _, p := range c {
		p.Reset()
	}
}

type processing struct {
	layout    speakerLayout
	processor Processor
	scratch   [transitionBlock * MaxChannels]float32
}

// SetProcessor replaces this player's DSP. Nil bypasses all processing.
func (p *Player) SetProcessor(processor Processor) {
	var fx *processing
	if processor != nil {
		fx = &processing{processor: processor}
	}
	mu.Lock()
	if !p.v.direct() || fx == nil {
		p.v.fx = fx
	}
	mu.Unlock()
}

func (v *voice) process(out []float32, master float64) (int, bool) {
	if v.fx == nil {
		return v.play(out, master)
	}
	oc := outChannels
	if v.fx.layout != outLayout {
		if v.fx.layout != 0 {
			v.fx.processor.Reset()
		}
		v.fx.layout = outLayout
	}
	frames := 0
	for len(out) > 0 {
		limit := min(len(out), transitionBlock*oc)
		buf := v.fx.scratch[:limit]
		clear(buf)
		n, more := v.play(buf, master)
		if n > 0 {
			pcm := buf[:n*oc]
			processLayout(v.fx.processor, pcm, sampleRate, outLayout)
			for i, s := range pcm {
				if !math.IsNaN(float64(s)) && !math.IsInf(float64(s), 0) {
					out[i] += s
				}
			}
			frames += n
			out = out[len(pcm):]
		}
		if !more || n*oc < len(buf) {
			return frames, more
		}
	}
	return frames, true
}

// EQBand is a peaking filter. Frequencies at or above Nyquist are bypassed.
type EQBand struct {
	Frequency float64 `json:"frequency"`
	Q         float64 `json:"q"`
	GainDB    float64 `json:"gainDb"`
}

// Equalizer holds up to 32 parametric bands. Zero values bypass the EQ.
type Equalizer struct {
	PreampDB float64  `json:"preampDb"`
	Bands    []EQBand `json:"bands,omitempty"`
}

func within(v, lo, hi float64) bool { return v >= lo && v <= hi }

// Validate checks all settings before changing an active filter.
func (eq Equalizer) Validate() error {
	if !within(eq.PreampDB, -60, 24) || len(eq.Bands) > 32 {
		return errors.New("audio: invalid EQ preamp or band count")
	}
	for _, b := range eq.Bands {
		if !within(b.Frequency, 10, 96000) || !within(b.Q, .05, 50) || !within(b.GainDB, -24, 24) {
			return errors.New("audio: invalid EQ frequency, Q or gain")
		}
	}
	return nil
}

// NewProcessor constructs independent stereo filter state for one voice.
func (eq Equalizer) NewProcessor() (Processor, error) {
	if err := eq.Validate(); err != nil {
		return nil, err
	}
	if len(eq.Bands) == 0 && eq.PreampDB == 0 {
		return nil, nil
	}
	return &equalizer{bands: slices.Clone(eq.Bands), preamp: math.Pow(10, eq.PreampDB/20), filters: make([]biquad, len(eq.Bands))}, nil
}

type equalizer struct {
	rate    int
	bands   []EQBand
	preamp  float64
	filters []biquad
}
type biquad struct {
	b0, b1, b2, a1, a2 float64
	z1, z2             [MaxChannels]float64
}

// Peaking EQ from the W3C Audio EQ Cookbook, normalized by a0.
func peak(b EQBand, rate int) biquad {
	if b.Frequency >= float64(rate)/2 || b.GainDB == 0 {
		return biquad{b0: 1}
	}
	a := math.Pow(10, b.GainDB/40)
	sin, cos := math.Sincos(2 * math.Pi * b.Frequency / float64(rate))
	alpha := sin / (2 * b.Q)
	norm := 1 / (1 + alpha/a)
	return biquad{b0: (1 + alpha*a) * norm, b1: -2 * cos * norm, b2: (1 - alpha*a) * norm, a1: -2 * cos * norm, a2: (1 - alpha/a) * norm}
}
func (p *equalizer) Reset() { p.rate = 0 }
func (p *equalizer) Process(samples []float32, rate int) {
	p.ProcessLayout(samples, rate, uint32(stereoLayout))
}

func (p *equalizer) ProcessLayout(samples []float32, rate int, mask uint32) {
	oc := speakerLayout(mask).channels()
	if oc < 1 || oc > MaxChannels {
		return
	}
	if rate != p.rate {
		for i, b := range p.bands {
			p.filters[i] = peak(b, rate)
		}
		p.rate = rate
	}
	for i, s := range samples {
		ch := i % oc
		x := float64(s) * p.preamp
		for j := range p.filters {
			f := &p.filters[j]
			y := f.b0*x + f.z1[ch]
			f.z1[ch] = f.b1*x - f.a1*y + f.z2[ch]
			f.z2[ch] = f.b2*x - f.a2*y
			x = y
		}
		samples[i] = float32(x)
	}
}
