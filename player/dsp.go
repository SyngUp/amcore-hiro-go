package player

import (
	"slices"

	"github.com/SyngUp/amcore-hiro-go/player/audio"
)

// DSPConfig applies to the current track and each queued or future track.
// NewProcessor optionally constructs an effect after the EQ. It must return
// independent state promptly and must not call back into the engine.
type DSPConfig struct {
	Equalizer    audio.Equalizer
	NewProcessor func() audio.Processor
}

func (cfg DSPConfig) active() bool {
	return cfg.NewProcessor != nil || cfg.Equalizer.PreampDB != 0 || len(cfg.Equalizer.Bands) > 0
}

func (cfg DSPConfig) attach(p *audio.Player) {
	var chain audio.Chain
	if eq, _ := cfg.Equalizer.NewProcessor(); eq != nil {
		chain = append(chain, eq)
	}
	if cfg.NewProcessor != nil {
		if effect := cfg.NewProcessor(); effect != nil {
			chain = append(chain, effect)
		}
	}
	if len(chain) == 0 {
		p.SetProcessor(nil)
	} else {
		p.SetProcessor(chain)
	}
}

// SetDSP validates changes before replacing any active filter. The zero
// configuration returns to the unprocessed path.
func (e *Engine) SetDSP(cfg DSPConfig) error {
	if err := cfg.Equalizer.Validate(); err != nil {
		return err
	}
	cfg.Equalizer.Bands = slices.Clone(cfg.Equalizer.Bands)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.directID != "" && cfg.active() {
		return ErrBitPerfect
	}
	e.dsp = cfg
	if e.cur != nil {
		cfg.attach(e.cur.Player)
	}
	if s := e.ahead; s != nil && s.next != nil {
		cfg.attach(s.handle.Player)
	}
	return nil
}
