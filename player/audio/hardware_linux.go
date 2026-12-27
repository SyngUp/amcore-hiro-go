//go:build linux && (amd64 || arm64)

package audio

import (
	"fmt"
	"time"

	"github.com/ebitengine/purego"
)

var (
	pcmBlocking              func(uintptr, int32) int32
	paramsNew                func(*uintptr) int32
	paramsFree               func(uintptr)
	paramsAny, paramsCurrent func(uintptr, uintptr) int32
	testFormat               func(uintptr, uintptr, int32) int32
	testRate                 func(uintptr, uintptr, uint32, int32) int32
	getFormat                func(uintptr, *int32) int32
	getChannels              func(uintptr, *uint32) int32
	getRate                  func(uintptr, *uint32, *int32) int32
	pcmDelay                 func(uintptr, *int64) int32
)

func registerHardware(lib uintptr) {
	purego.RegisterLibFunc(&pcmBlocking, lib, "snd_pcm_nonblock")
	purego.RegisterLibFunc(&paramsNew, lib, "snd_pcm_hw_params_malloc")
	purego.RegisterLibFunc(&paramsFree, lib, "snd_pcm_hw_params_free")
	purego.RegisterLibFunc(&paramsAny, lib, "snd_pcm_hw_params_any")
	purego.RegisterLibFunc(&paramsCurrent, lib, "snd_pcm_hw_params_current")
	purego.RegisterLibFunc(&testFormat, lib, "snd_pcm_hw_params_test_format")
	purego.RegisterLibFunc(&testRate, lib, "snd_pcm_hw_params_test_rate")
	purego.RegisterLibFunc(&getFormat, lib, "snd_pcm_hw_params_get_format")
	purego.RegisterLibFunc(&getChannels, lib, "snd_pcm_hw_params_get_channels")
	purego.RegisterLibFunc(&getRate, lib, "snd_pcm_hw_params_get_rate")
	purego.RegisterLibFunc(&pcmDelay, lib, "snd_pcm_delay")
}

func (d *alsaDevice) holds() (int64, bool) {
	var n int64
	if pcmDelay(d.pcm, &n) < 0 || n <= 0 {
		return 0, false
	}
	return n, false
}

func openHardware(id string, ahead time.Duration, rate, bits int, layout speakerLayout) (device, error) {
	ch := layout.channels()
	if err := loadALSA(); err != nil {
		return nil, err
	}
	var pcm, params uintptr
	// Nonblocking open reports a busy device immediately. Only writes block.
	if e := sndPcmOpen(&pcm, cstr(id), sndPcmStreamPlayback, 1); e < 0 {
		return nil, fmt.Errorf("%w: ALSA %s: %s", ErrDevice, id, sndStrerror(e))
	}
	defer func() {
		if pcm != 0 {
			sndPcmClose(pcm)
		}
	}()
	if pcmBlocking(pcm, 0) < 0 || paramsNew(&params) < 0 {
		return nil, ErrDevice
	}
	defer paramsFree(params)
	if paramsAny(pcm, params) < 0 || testRate(pcm, params, uint32(rate), 0) < 0 {
		return nil, fmt.Errorf("%w: ALSA %s does not accept %d Hz", ErrDevice, id, rate)
	}
	formats := []pcmFormat{pcm24Packed, pcm24, pcm32}
	if bits == 16 {
		formats = append([]pcmFormat{pcm16}, formats...)
	}
	if bits == 0 {
		formats = append([]pcmFormat{pcmFloat}, append(formats, pcm16)...)
	}
	native := [...]int32{pcmFloat: 14, pcm16: 2, pcm24Packed: 32, pcm24: 6, pcm32: 10}
	for _, f := range formats {
		format := native[f]
		if testFormat(pcm, params, format) < 0 {
			continue
		}
		if sndPcmSetParams(pcm, format, sndPcmAccessRWInterleaved, uint32(ch), uint32(rate), 0, uint32(ahead.Microseconds())) < 0 {
			continue
		}
		var hz, gotCh uint32
		var got, dir int32
		if paramsCurrent(pcm, params) < 0 || getChannels(params, &gotCh) < 0 || getRate(params, &hz, &dir) < 0 || getFormat(params, &got) < 0 ||
			int(hz) != rate || dir != 0 || int(gotCh) != ch || got != format {
			return nil, fmt.Errorf("%w: ALSA changed the requested PCM format", ErrDevice)
		}
		if err := setALSALayout(pcm, layout); err != nil {
			return nil, err
		}
		d := &alsaDevice{pcm: pcm, clockRate: rate, format: f, rate: rate, bits: bits, ch: ch}
		pcm = 0
		return d, nil
	}
	return nil, fmt.Errorf("%w: unsupported ALSA format for %d-bit audio at %d Hz", ErrDevice, bits, rate)
}

// snd_pcm_chmap_t, with entries from enum snd_pcm_chmap_position in pcm.h.
type alsaChannelMap struct {
	channels  uint32
	positions [MaxChannels]uint32
}

func setALSALayout(pcm uintptr, layout speakerLayout) error {
	if !layout.height() {
		return nil
	}
	// Without a channel map eight channels can mean a horizontal 7.1
	// device. Refuse ambiguous height opens and let the mixer fold down.
	positions := [18]uint32{0: 3, 1: 4, 2: 7, 3: 8, 4: 5, 5: 6, 9: 9, 10: 10, 12: 22, 14: 23, 15: 25, 17: 26}
	var m alsaChannelMap
	for i, pos := range positions {
		if layout&(1<<i) != 0 {
			m.positions[m.channels] = pos
			m.channels++
		}
	}
	if sndPcmSetChmap == nil || sndPcmSetChmap(pcm, &m) < 0 {
		return errSpeakerLayout
	}
	return nil
}
