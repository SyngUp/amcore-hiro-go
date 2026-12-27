//go:build linux && (amd64 || arm64)

package audio

import (
	"context"
	"fmt"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// The simple API follows the default device but cannot verify a pin. Named
// streams use libpulse directly so a server cannot silently redirect a sink.
var (
	pulseNativeOnce              sync.Once
	pulseNativeErr               error
	paLoopNew                    func() uintptr
	paLoopAPI                    func(uintptr) uintptr
	paLoopIterate                func(uintptr, int32, uintptr) int32
	paLoopFree                   func(uintptr)
	paContextNew                 func(uintptr, string) uintptr
	paConnect                    func(uintptr, uintptr, uint32, uintptr) int32
	paContextState               func(uintptr) int32
	paDisconnect, paContextUnref func(uintptr)
	paSinks                      func(uintptr, uintptr, uintptr) uintptr
	paOperationState             func(uintptr) int32
	paOperationUnref             func(uintptr)
	paNewStream                  func(uintptr, string, *paSampleSpec, *paChannelMap) uintptr
	paPlay                       func(uintptr, *byte, *paBufferAttr, uint32, uintptr, uintptr) int32
	paStreamState                func(uintptr) int32
	paStreamSink                 func(uintptr) string
	paUpdateTiming               func(uintptr, uintptr, uintptr) uintptr
	paLatency                    func(uintptr, *uint64, *int32) int32
	paWritable                   func(uintptr) uintptr
	paWrite                      func(uintptr, unsafe.Pointer, uintptr, uintptr, int64, int32) int32
	paStop                       func(uintptr) int32
	paUnref                      func(uintptr)
	sinkCallback                 uintptr
	enumerations                 sync.Map
)

type sinkHeader struct {
	name        *byte
	_           uint32 // pa_sink_info.index
	description *byte
	spec        paSampleSpec
	positions   paChannelMap
}

func pulseString(b *byte) string {
	if b == nil {
		return ""
	}
	for i := 0; i < 4096; i++ {
		if *(*byte)(unsafe.Add(unsafe.Pointer(b), i)) == 0 {
			return string(unsafe.Slice(b, i))
		}
	}
	return ""
}

func loadNativePulse() error {
	pulseNativeOnce.Do(func() {
		l, err := purego.Dlopen("libpulse.so.0", purego.RTLD_NOW|purego.RTLD_LOCAL)
		if err != nil {
			pulseNativeErr = err
			return
		}
		purego.RegisterLibFunc(&paLoopNew, l, "pa_mainloop_new")
		purego.RegisterLibFunc(&paLoopAPI, l, "pa_mainloop_get_api")
		purego.RegisterLibFunc(&paLoopIterate, l, "pa_mainloop_iterate")
		purego.RegisterLibFunc(&paLoopFree, l, "pa_mainloop_free")
		purego.RegisterLibFunc(&paContextNew, l, "pa_context_new")
		purego.RegisterLibFunc(&paConnect, l, "pa_context_connect")
		purego.RegisterLibFunc(&paContextState, l, "pa_context_get_state")
		purego.RegisterLibFunc(&paDisconnect, l, "pa_context_disconnect")
		purego.RegisterLibFunc(&paContextUnref, l, "pa_context_unref")
		purego.RegisterLibFunc(&paSinks, l, "pa_context_get_sink_info_list")
		purego.RegisterLibFunc(&paOperationState, l, "pa_operation_get_state")
		purego.RegisterLibFunc(&paOperationUnref, l, "pa_operation_unref")
		purego.RegisterLibFunc(&paNewStream, l, "pa_stream_new")
		purego.RegisterLibFunc(&paPlay, l, "pa_stream_connect_playback")
		purego.RegisterLibFunc(&paStreamState, l, "pa_stream_get_state")
		purego.RegisterLibFunc(&paStreamSink, l, "pa_stream_get_device_name")
		purego.RegisterLibFunc(&paUpdateTiming, l, "pa_stream_update_timing_info")
		purego.RegisterLibFunc(&paLatency, l, "pa_stream_get_latency")
		purego.RegisterLibFunc(&paWritable, l, "pa_stream_writable_size")
		purego.RegisterLibFunc(&paWrite, l, "pa_stream_write")
		purego.RegisterLibFunc(&paStop, l, "pa_stream_disconnect")
		purego.RegisterLibFunc(&paUnref, l, "pa_stream_unref")
		sinkCallback = purego.NewCallback(func(c uintptr, info *sinkHeader, eol int32, user uintptr) {
			if info == nil || eol != 0 {
				return
			}
			if value, ok := enumerations.Load(c); ok {
				list := value.(*[]Device)
				*list = append(*list, Device{ID: "pulse:" + pulseString(info.name), Name: pulseString(info.description), Backend: "pulse", SampleRate: int(info.spec.rate), ChannelMask: info.positions.mask()})
			}
		})
	})
	return pulseNativeErr
}

type nativePulse struct {
	loop, c, s uintptr
	sink       string
	ch         int
}

func (p *nativePulse) close() {
	if p.s != 0 {
		paStop(p.s)
		paUnref(p.s)
	}
	if p.c != 0 {
		paDisconnect(p.c)
		paContextUnref(p.c)
	}
	if p.loop != 0 {
		paLoopFree(p.loop)
	}
}
func (p *nativePulse) pump(ctx context.Context, deadline time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if time.Now().After(deadline) {
		return fmt.Errorf("%w: PulseAudio timed out", ErrDevice)
	}
	return p.iterate()
}

func (p *nativePulse) iterate() error {
	n := paLoopIterate(p.loop, 0, 0)
	if n < 0 || paContextState(p.c) > 4 || (p.s != 0 && paStreamState(p.s) > 2) {
		return ErrDevice
	}
	if n == 0 {
		time.Sleep(time.Millisecond)
	}
	return nil
}
func (p *nativePulse) connect(ctx context.Context, until time.Time) error {
	if err := loadNativePulse(); err != nil {
		return err
	}
	p.loop = paLoopNew()
	if p.loop == 0 {
		return ErrDevice
	}
	p.c = paContextNew(paLoopAPI(p.loop), appName())
	if p.c == 0 || paConnect(p.c, 0, 1, 0) < 0 {
		return ErrDevice
	}
	for paContextState(p.c) != 4 {
		if err := p.pump(ctx, until); err != nil {
			return err
		}
	}
	return nil
}
func pulseDevices(ctx context.Context) ([]Device, error) {
	p := &nativePulse{}
	defer p.close()
	until := time.Now().Add(2 * time.Second)
	if err := p.connect(ctx, until); err != nil {
		return nil, err
	}
	return p.devices(ctx, until)
}

func (p *nativePulse) devices(ctx context.Context, until time.Time) ([]Device, error) {
	var list []Device
	enumerations.Store(p.c, &list)
	defer enumerations.Delete(p.c)
	op := paSinks(p.c, sinkCallback, 0)
	if op == 0 {
		return nil, ErrDevice
	}
	defer paOperationUnref(op)
	for paOperationState(op) == 0 {
		if err := p.pump(ctx, until); err != nil {
			return nil, err
		}
	}
	if paOperationState(op) != 1 {
		return nil, ErrDevice
	}
	return list, nil
}

func openPulseSink(sink string, ahead time.Duration, rate, n int, layout speakerLayout) (device, error) {
	ch := layout.channels()
	p := &nativePulse{sink: sink, ch: ch}
	success := false
	defer func() {
		if !success {
			p.close()
		}
	}()
	until := time.Now().Add(2 * time.Second)
	if err := p.connect(context.Background(), until); err != nil {
		return nil, err
	}
	spec := paSampleSpec{format: paSampleFloat32LE, rate: uint32(rate), channels: uint8(ch)}
	p.s = paNewStream(p.c, appName(), &spec, pulseChannelMap(layout))
	if p.s == 0 {
		return nil, ErrDevice
	}
	frameBytes := uint32(ch * 4)
	attr := paBufferAttr{maxLength: ^uint32(0), tLength: uint32(int64(ahead)*int64(rate)/int64(time.Second)) * frameBytes, preBuf: ^uint32(0), minReq: uint32(n) * frameBytes, fragSize: ^uint32(0)}
	const (
		dontMove = 0x0200
		noRemix  = 0x0020
	)
	var target *byte
	var flags uint32
	if sink != "" {
		target = cstr(sink)
		flags |= dontMove
	}
	if layout.height() {
		flags |= noRemix
	}
	if paPlay(p.s, target, &attr, flags, 0, 0) < 0 {
		return nil, ErrDevice
	}
	for paStreamState(p.s) != 2 {
		if err := p.pump(context.Background(), until); err != nil {
			return nil, err
		}
	}
	p.sink = paStreamSink(p.s)
	if sink != "" && p.sink != sink {
		return nil, fmt.Errorf("%w: PulseAudio redirected the selected sink", ErrDevice)
	}
	if layout.height() {
		// An accepted stream does not establish what the destination can
		// reproduce. Check the actual sink before submitting any samples.
		devices, err := p.devices(context.Background(), until)
		if err != nil {
			return nil, err
		}
		var mask speakerLayout
		for _, d := range devices {
			if d.ID == "pulse:"+p.sink {
				mask = speakerLayout(d.ChannelMask)
				break
			}
		}
		if mask&layout != layout {
			return nil, errSpeakerLayout
		}
	}
	success = true
	return p, nil
}

func (p *nativePulse) write(samples []float32) error {
	deadline := time.Now().Add(2 * time.Second)
	for len(samples) > 0 {
		if err := p.pump(context.Background(), deadline); err != nil {
			return err
		}
		if paStreamSink(p.s) != p.sink {
			return ErrDevice
		}
		size := paWritable(p.s)
		if size == ^uintptr(0) {
			return ErrDevice
		}
		ch := p.ch
		if ch == 0 {
			ch = channels
		}
		frameBytes := uintptr(ch * 4)
		n := min(len(samples), int(size/frameBytes)*ch)
		if n == 0 {
			continue
		}
		if paWrite(p.s, unsafe.Pointer(&samples[0]), uintptr(n*4), 0, 0, 0) < 0 {
			return ErrDevice
		}
		samples = samples[n:]
	}
	return nil
}

// Refresh once at the live boundary, without polling during ordinary playback.
func (p *nativePulse) nextWriteTime(_ []float32) (time.Time, error) {
	op := paUpdateTiming(p.s, 0, 0)
	if op == 0 {
		return time.Now(), nil
	}
	defer paOperationUnref(op)
	until := time.Now().Add(30 * time.Millisecond)
	// Missing the optional clock deadline is not a device failure. Only
	// propagate actual errors from the main loop, context or stream.
	for paOperationState(op) == 0 && time.Now().Before(until) {
		if err := p.iterate(); err != nil {
			return time.Time{}, err
		}
	}
	var us uint64
	var neg int32
	if !time.Now().Before(until) || paOperationState(op) != 1 || paLatency(p.s, &us, &neg) < 0 || neg != 0 {
		return time.Now(), nil
	}
	return pulsePresentation(us), nil
}

func (p *nativePulse) smoothClock() bool { return true }
func (p *nativePulse) outputStatus() OutputStatus {
	return OutputStatus{Backend: "pulse", Format: "float32"}
}
