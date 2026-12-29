package player

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/SyngUp/amcore-hiro-go/playback"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
	"github.com/SyngUp/amcore-hiro-go/player/spatial"
)

// engineOutput lets the engine negotiate a process route independently of
// a particular operating system or audio device.
type engineOutput interface {
	SelectLayout(context.Context, string, uint32) error
	Reserve(context.Context, string, int, int) error
	Bind(*audio.Player, int)
	Available() bool
	OwnsExclusive() bool
	Release()
}

// OutputOptions selects the shared process output by stable device ID.
// The empty ID follows the system default. BitPerfect requires a named
// exclusive device and verified stereo ALAC or FLAC at 16 or 24 bits.
type OutputOptions struct {
	DeviceID   string `json:"deviceId"`
	BitPerfect bool   `json:"bitPerfect"`
}

var ErrBitPerfect = errors.New("player: bit-perfect requires exact stereo ALAC or FLAC, unity gain, no DSP and an exclusive PCM device")

// OutputDevices enumerates available endpoints without changing the OS default.
func OutputDevices(ctx context.Context) ([]audio.Device, error) { return audio.Devices(ctx) }

// SetOutput switches live audio at the last heard position. With no track
// loaded, direct mode validates the endpoint now and negotiates the exact
// format on Activate. A failure never enables a shared-mode fallback.
func (e *Engine) SetOutput(ctx context.Context, opts OutputOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return context.Canceled
	}
	if !opts.BitPerfect {
		mask := e.spatialLayout.ChannelMask()
		if e.cur != nil {
			mask = e.cur.decoded.ChannelMask
		}
		if err := e.output.SelectLayout(ctx, opts.DeviceID, mask); err != nil {
			return err
		}
		wasDirect := e.directID != ""
		e.directID = ""
		if wasDirect && e.cur != nil && e.fades {
			e.fade.Attach(e.cur.Player, 1)
			e.fade.SetGain(e.gainLocked(e.cur))
		}
		return nil
	}
	if opts.DeviceID == "" || e.volume != 1 || e.soundCheck || e.dsp.active() || !e.output.Available() {
		return ErrBitPerfect
	}
	if e.cur == nil {
		devices, err := OutputDevices(ctx)
		if err != nil {
			return err
		}
		supported := false
		for _, d := range devices {
			if d.ID == opts.DeviceID && d.Exclusive {
				supported = true
				break
			}
		}
		if !supported {
			return ErrBitPerfect
		}
	} else {
		if !e.cur.directEligible() {
			return ErrBitPerfect
		}
		if s := e.ahead; s != nil && s.next != nil && (!s.handle.directEligible() || s.handle.decoded != e.cur.decoded || s.next.overlap != 0) {
			return ErrBitPerfect
		}
		// A paused fader leaves the player at zero gain. Detach it before
		// reserving the device, since an exclusive voice refuses volume changes.
		pausedFade := e.directID == "" && e.fades && !e.playing
		if pausedFade {
			e.pauseGen++
			e.fade.Attach(nil, 1)
			e.cur.Player.Pause()
			e.cur.Player.SetVolume(1)
		}
		if err := e.reserveLocked(ctx, opts.DeviceID, e.cur); err != nil {
			if pausedFade {
				e.fade.Attach(e.cur.Player, 0)
			}
			return err
		}
		if e.fades {
			e.fade.Attach(nil, 1)
		}
	}
	e.directID = opts.DeviceID
	return nil
}

func (h *TrackHandle) directEligible() bool {
	return h != nil && h.verified && (h.decoded.Codec == "alac" || h.decoded.Codec == "flac") && h.decoded.Channels == 2 &&
		(h.decoded.BitDepth == 16 || h.decoded.BitDepth == 24) && h.decoded.SampleRate > 0
}
func (e *Engine) reserveLocked(ctx context.Context, id string, h *TrackHandle) error {
	if !h.directEligible() || h.Player.Volume() != 1 || h.Player.Speed() != 1 || h.Player.Pan() != 0 || h.Player.PreservesPitch() {
		return ErrBitPerfect
	}
	if err := e.output.Reserve(ctx, id, h.decoded.SampleRate, h.decoded.BitDepth); err != nil {
		return fmt.Errorf("%w: %w", ErrBitPerfect, err)
	}
	return nil
}

func (e *Engine) prepareOutputLocked(h *TrackHandle) error {
	e.output.Bind(h.Player, h.decoded.BitDepth)
	if !e.output.Available() {
		return audio.ErrExclusive
	}
	if e.directID == "" {
		return nil
	}
	old := e.cur
	changing := old != nil && old.decoded != h.decoded && old.Player.Playing()
	if changing {
		old.Player.Pause()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := e.reserveLocked(ctx, e.directID, h); err != nil {
		if changing {
			err = errors.Join(err, old.Player.Start(0))
		}
		return err
	}
	return nil
}

// SignalPath separates the file's advertised rendition, the verified
// decoder clock and the device's native format. Unknown values stay zero.
// No temporary URLs, authorization headers or account identities are included.
type SignalPath struct {
	Cached           bool                    `json:"cached,omitempty"`
	TrackID          string                  `json:"trackId,omitempty"`
	RequestedQuality string                  `json:"requestedQuality,omitempty"`
	Quality          string                  `json:"quality,omitempty"`
	FallbackReason   playback.FallbackReason `json:"fallbackReason,omitempty"`
	SpatialRequested spatial.Layout          `json:"spatialRequested,omitempty"`
	// SpatialFallback covers a different source rendition or an active
	// output with a different speaker map, even at the same channel count.
	SpatialFallback     bool                 `json:"spatialFallback,omitempty"`
	Source              Format               `json:"source"`
	Decoded             Format               `json:"decoded"`
	PCM                 string               `json:"pcm,omitempty"`
	Verified            bool                 `json:"verified"`
	Output              audio.OutputStatus   `json:"output"`
	SoundCheck          bool                 `json:"soundCheck"`
	Gain                float64              `json:"gain"`
	Speed               float64              `json:"speed"`
	DSP                 bool                 `json:"dsp"`
	Resampled           bool                 `json:"resampled"`
	BitPerfectRequested bool                 `json:"bitPerfectRequested"`
	BitPerfect          bool                 `json:"bitPerfect"`
	HeadTracking        bool                 `json:"headTracking,omitempty"`
	SpatialInteractive  bool                 `json:"spatialInteractive,omitempty"`
	BinauralHead        string               `json:"binauralHead,omitempty"`
	BinauralRoom        spatial.BinauralRoom `json:"binauralRoom,omitempty"`
	BinauralDynamics    bool                 `json:"binauralDynamics,omitempty"`
}

// SignalPath reports the current audio chain, including the distinction
// between a requested direct route and an active, verified one.
func (e *Engine) SignalPath() SignalPath {
	e.mu.Lock()
	defer e.mu.Unlock()
	path := SignalPath{
		Output:              audio.Status(),
		SoundCheck:          e.soundCheck,
		DSP:                 e.dsp.active(),
		BitPerfectRequested: e.directID != "",
		HeadTracking:        e.spatialLayout == spatial.Binaural && e.headTracker != nil,
		SpatialInteractive:  e.spatialInteractive,
	}
	path.SpatialRequested = e.spatialLayout
	if e.spatialLayout == spatial.Binaural {
		head := e.binauralOpts.Head
		if head == "" && len(e.binauralOpts.CustomIR) == 0 {
			head = spatial.DefaultHeadModel
		}
		path.BinauralHead = head
		path.BinauralRoom = e.binauralOpts.Room
		path.BinauralDynamics = e.binauralOpts.Dynamics
	}
	h := e.cur
	if h == nil {
		return path
	}
	path.TrackID, path.Source, path.Decoded, path.Verified = h.TrackID, h.source, h.decoded, h.verified
	path.Cached = h.cached
	path.PCM = "float32"
	if h.Info != nil {
		path.RequestedQuality, path.Quality, path.FallbackReason = h.Info.RequestedQuality, h.Info.Quality, h.Info.FallbackReason
		if h.Info.BitRate > 0 {
			path.Source.BitRate = h.Info.BitRate
		}
	}
	path.Gain, path.Speed = h.Player.Volume(), h.Player.Speed()
	out := path.Output
	if l := path.SpatialRequested; l != "" {
		path.SpatialFallback = path.Decoded.Spatial != l || out.Active && out.ChannelMask != l.ChannelMask()
	}
	path.Resampled = out.Active && (out.SampleRate != path.Decoded.SampleRate || out.HardwareRate > 0 && out.HardwareRate != out.SampleRate || path.Speed != 1)
	path.BitPerfect = path.BitPerfectRequested && out.BitPerfect && out.Active && e.output.OwnsExclusive() &&
		e.playing && h.directEligible() && !path.Resampled && path.Gain == 1 && !path.DSP && !path.SoundCheck
	return path
}
