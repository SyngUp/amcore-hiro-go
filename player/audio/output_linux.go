//go:build linux && (amd64 || arm64)

package audio

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Linux plays through PulseAudio's simple API, which PipeWire serves as
// well, or else ALSA's default device. Both block while the device holds
// enough, from the output's goroutine.

var (
	pulseLoad sync.Once
	pulseErr  error

	paSimpleNew   func(server, name *byte, dir int32, dev, stream *byte, spec *paSampleSpec, chmap, attr unsafe.Pointer, err *int32) uintptr
	paSimpleWrite func(s uintptr, data unsafe.Pointer, bytes uintptr, err *int32) int32
	paSimpleFree  func(s uintptr)
	paStrerror    func(err int32) string

	alsaLoad sync.Once
	alsaErr  error

	sndPcmOpen      func(pcm *uintptr, name *byte, stream int32, mode int32) int32
	sndPcmSetChmap  func(uintptr, *alsaChannelMap) int32
	sndPcmSetParams func(pcm uintptr, format, access int32, channels, rate uint32, softResample int32, latency uint32) int32
	sndPcmWritei    func(pcm uintptr, buf unsafe.Pointer, frames uintptr) int
	sndPcmRecover   func(pcm uintptr, err int32, silent int32) int32
	sndPcmClose     func(pcm uintptr) int32
	sndStrerror     func(err int32) string
)

type paSampleSpec struct {
	format   int32
	rate     uint32
	channels uint8
}

// paChannelMap mirrors PulseAudio's pa_channel_map (pulse/channelmap.h).
type paChannelMap struct {
	channels  uint8
	positions [32]int32
}

const (
	paChanFrontLeft  = 1
	paChanFrontRight = 2
	paChanFrontCtr   = 3
	paChanRearLeft   = 5
	paChanRearRight  = 6
	paChanLFE        = 7
	paChanSideLeft   = 10
	paChanSideRight  = 11
)

// Indexed by WAVE mask bit. PulseAudio calls back speakers "rear" and
// exposes height positions after the 32 auxiliary channel slots.
var pulsePositions = [18]int32{
	0: paChanFrontLeft, 1: paChanFrontRight, 2: paChanFrontCtr, 3: paChanLFE,
	4: paChanRearLeft, 5: paChanRearRight, 9: paChanSideLeft, 10: paChanSideRight,
	12: 45, 14: 46, 15: 48, 17: 49,
}

func (m *paChannelMap) mask() uint32 {
	var mask uint32
	if int(m.channels) > len(m.positions) {
		return 0
	}
	for _, position := range m.positions[:m.channels] {
		for bit, pos := range pulsePositions {
			if pos != 0 && pos == position {
				mask |= 1 << bit
				break
			}
		}
	}
	return mask
}

func pulseChannelMap(layout speakerLayout) *paChannelMap {
	if layout == stereoLayout {
		return nil
	}
	m := new(paChannelMap)
	for i, pos := range pulsePositions {
		if layout&(1<<i) != 0 {
			m.positions[m.channels] = pos
			m.channels++
		}
	}
	return m
}

type paBufferAttr struct {
	maxLength, tLength, preBuf, minReq, fragSize uint32
}

const (
	paStreamPlayback  = 1
	paSampleFloat32LE = 5

	sndPcmStreamPlayback      = 0
	sndPcmFormatFloatLE       = 14
	sndPcmAccessRWInterleaved = 3
)

func cstr(s string) *byte {
	b := append([]byte(s), 0)
	return &b[0]
}

func appName() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Base(exe)
	}
	return "mygo"
}

func openDevice(ahead time.Duration, rate int) (device, int, error) {
	return openDeviceChannels(ahead, rate, stereoLayout)
}

func openDeviceChannels(ahead time.Duration, rate int, layout speakerLayout) (device, int, error) {
	perWrite := rate / 100 // 10 ms
	if ahead >= 160*time.Millisecond {
		perWrite = rate / 25 // 40 ms for playback latency
	}
	d, perr := openPulse(ahead, rate, perWrite, layout)
	if perr == nil {
		return d, perWrite, nil
	}
	if errors.Is(perr, errSpeakerLayout) {
		return nil, 0, perr
	}
	d, aerr := openALSA(ahead, rate, layout)
	if aerr == nil {
		return d, perWrite, nil
	}
	return nil, 0, errors.Join(perr, aerr)
}

type pulseDevice struct{ s uintptr }

func (d *pulseDevice) smoothClock() bool { return true }

func openPulse(ahead time.Duration, rate, perWrite int, layout speakerLayout) (device, error) {
	if layout.height() {
		return openPulseSink("", ahead, rate, perWrite, layout)
	}
	ch := layout.channels()
	pulseLoad.Do(func() {
		lib, err := purego.Dlopen("libpulse-simple.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			pulseErr = err
			return
		}
		purego.RegisterLibFunc(&paSimpleNew, lib, "pa_simple_new")
		purego.RegisterLibFunc(&paSimpleWrite, lib, "pa_simple_write")
		purego.RegisterLibFunc(&paSimpleFree, lib, "pa_simple_free")
		purego.RegisterLibFunc(&paStrerror, lib, "pa_strerror")
	})
	if pulseErr != nil {
		return nil, pulseErr
	}
	spec := paSampleSpec{format: paSampleFloat32LE, rate: uint32(rate), channels: uint8(ch)}
	// ahead, asking for more every 10 ms.
	frame := int64(ch * 4)
	attr := paBufferAttr{
		maxLength: ^uint32(0),
		tLength:   uint32(int64(ahead) * int64(rate) / int64(time.Second) * frame),
		preBuf:    ^uint32(0),
		minReq:    uint32(int64(perWrite) * frame),
		fragSize:  ^uint32(0),
	}
	var chmapPtr unsafe.Pointer
	if cm := pulseChannelMap(layout); cm != nil {
		chmapPtr = unsafe.Pointer(cm)
	}
	var code int32
	name := appName()
	s := paSimpleNew(nil, cstr(name), paStreamPlayback, nil, cstr(name), &spec, chmapPtr, unsafe.Pointer(&attr), &code)
	if s == 0 {
		return nil, fmt.Errorf("audio: PulseAudio: %s", paStrerror(code))
	}
	return &pulseDevice{s}, nil
}

func (d *pulseDevice) write(samples []float32) error {
	var code int32
	if paSimpleWrite(d.s, unsafe.Pointer(&samples[0]), uintptr(len(samples)*4), &code) < 0 {
		return fmt.Errorf("audio: PulseAudio: %s", paStrerror(code))
	}
	return nil
}

func (d *pulseDevice) close() { paSimpleFree(d.s) }

type alsaDevice struct {
	pcm        uintptr
	format     pcmFormat
	rate, bits int
	ch         int
	buffer     []byte
}

func (d *alsaDevice) smoothClock() bool { return true }

func loadALSA() error {
	alsaLoad.Do(func() {
		lib, err := purego.Dlopen("libasound.so.2", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			alsaErr = err
			return
		}
		purego.RegisterLibFunc(&sndPcmOpen, lib, "snd_pcm_open")
		purego.RegisterLibFunc(&sndPcmSetParams, lib, "snd_pcm_set_params")
		if sym, err := purego.Dlsym(lib, "snd_pcm_set_chmap"); err == nil {
			purego.RegisterFunc(&sndPcmSetChmap, sym)
		}
		purego.RegisterLibFunc(&sndPcmWritei, lib, "snd_pcm_writei")
		purego.RegisterLibFunc(&sndPcmRecover, lib, "snd_pcm_recover")
		purego.RegisterLibFunc(&sndPcmClose, lib, "snd_pcm_close")
		purego.RegisterLibFunc(&sndStrerror, lib, "snd_strerror")
		registerHardware(lib)
	})
	return alsaErr
}
func openALSA(ahead time.Duration, rate int, layout speakerLayout) (device, error) {
	ch := layout.channels()
	if err := loadALSA(); err != nil {
		return nil, err
	}
	var pcm uintptr
	if e := sndPcmOpen(&pcm, cstr("default"), sndPcmStreamPlayback, 0); e < 0 {
		return nil, fmt.Errorf("audio: ALSA: %s", sndStrerror(e))
	}
	if e := sndPcmSetParams(pcm, sndPcmFormatFloatLE, sndPcmAccessRWInterleaved, uint32(ch), uint32(rate), 1, uint32(ahead.Microseconds())); e < 0 {
		sndPcmClose(pcm)
		return nil, fmt.Errorf("audio: ALSA: %s", sndStrerror(e))
	}
	if err := setALSALayout(pcm, layout); err != nil {
		sndPcmClose(pcm)
		return nil, err
	}
	return &alsaDevice{pcm: pcm, ch: ch}, nil
}

func (d *alsaDevice) write(samples []float32) error {
	if len(samples) == 0 {
		return nil
	}
	var raw []byte
	if d.format == pcmFloat {
		raw = unsafe.Slice((*byte)(unsafe.Pointer(&samples[0])), len(samples)*4)
	} else {
		d.buffer = d.format.encode(d.buffer, samples)
		raw = d.buffer
	}
	ch := d.ch
	if ch == 0 {
		ch = channels
	}
	width := d.format.width() * ch
	for len(raw) > 0 {
		n := sndPcmWritei(d.pcm, unsafe.Pointer(&raw[0]), uintptr(len(raw)/width))
		if n < 0 {
			// An underrun or a suspend, recovered from by preparing the
			// device again.
			if e := sndPcmRecover(d.pcm, int32(n), 1); e < 0 {
				return fmt.Errorf("audio: ALSA: %s", sndStrerror(e))
			}
			continue
		}
		if n == 0 {
			return errors.New("audio: ALSA made no progress")
		}
		raw = raw[n*width:]
	}
	return nil
}

func (d *alsaDevice) close() { sndPcmClose(d.pcm) }

// restoreDeviceRate does nothing: only macOS sets the device's rate.
func restoreDeviceRate() {}

// outputDevice returns 0: only macOS sets the device's rate, so only there
// is a new device opened again.
func outputDevice() uint32 { return 0 }
