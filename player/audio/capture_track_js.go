//go:build js

package audio

import (
	"context"
	"errors"
	"syscall/js"
	"time"
	"unsafe"

	"github.com/SyngUp/amcore-hiro-go/recognize"
)

// Some browsers expose microphone frames as AudioData with timestamps
// relative to the page's time origin. Use them only with a compatible clock.
// Older implementations use a different epoch or support video only.
func microphoneReader(stream js.Value) (reader js.Value, err error) {
	defer browserError(&err)
	ctor := js.Global().Get("MediaStreamTrackProcessor")
	if ctor.Type() != js.TypeFunction || stream.Get("getAudioTracks").Type() != js.TypeFunction {
		return js.Undefined(), nil
	}
	tracks := stream.Call("getAudioTracks")
	if tracks.Length() != 1 {
		return js.Undefined(), nil
	}
	proc := ctor.New(map[string]any{"track": tracks.Index(0), "maxBufferSize": 128})
	return proc.Get("readable").Call("getReader"), nil
}

type micFrames struct {
	rate      int
	samples   []float32
	buffer    js.Value
	delivered bool
}

// Read one mono frame and keep exactly 50 ms per signature chunk. The
// input device rate can differ from both Web Audio and the 16 kHz target.
func (m *micFrames) appendFrame(frame js.Value) (chunk CaptureChunk, err error) {
	defer browserError(&err)
	defer frame.Call("close")
	n, rate := frame.Get("numberOfFrames").Int(), frame.Get("sampleRate").Int()
	if rate < 8000 || rate > 384000 || rate%20 != 0 || n < 1 || n > rate/20 || frame.Get("numberOfChannels").Int() != 1 || (m.rate != 0 && m.rate != rate) {
		return chunk, errors.New("audio: unsupported microphone frame format")
	}
	timestamp := frame.Get("timestamp").Float()
	now := time.Now()
	age := js.Global().Get("performance").Call("now").Float() - timestamp/1000 - float64(n)*1000/float64(rate)
	validTime := age >= -1 && age <= 1000
	if !validTime && !m.delivered {
		return chunk, errors.New("audio: microphone clock is not page-relative")
	}
	if m.rate == 0 {
		m.rate = rate
		m.samples = make([]float32, 0, rate/10)
		m.buffer = js.Global().Get("Uint8Array").New(4 * rate / 20)
	}
	frame.Call("copyTo", m.buffer, map[string]any{"planeIndex": 0, "format": "f32-planar"})
	pos := len(m.samples)
	m.samples = m.samples[:pos+n]
	js.CopyBytesToGo(unsafe.Slice((*byte)(unsafe.Pointer(&m.samples[pos])), n*4), m.buffer)
	size := rate / 20
	if len(m.samples) < size {
		return chunk, nil
	}
	pcm := recognize.ResampleMonoTo16k(m.samples[:size], rate)
	m.samples = m.samples[:copy(m.samples, m.samples[size:])]
	// A late frame after startup can still contain valid audio. Only the
	// frame containing the chunk boundary is needed to timestamp its end.
	var end time.Time
	if validTime {
		end = now.Add(-time.Duration(age*float64(time.Millisecond)) - frames(int64(len(m.samples)), rate))
	}
	m.delivered = true
	return CaptureChunk{PCM: pcm, Level: recognize.PCMLevel(pcm), End: end}, nil
}

// Before the first good chunk, use the existing Web Audio capture path
// if this optional API cannot provide a timestamped microphone stream.
func readMicrophone(ctx context.Context, reader js.Value, emit func(CaptureChunk)) (err error) {
	defer browserError(&err)
	defer func() { ignorePromiseRejection(reader.Call("cancel")) }()
	first, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var m micFrames
	for ctx.Err() == nil {
		result, err := await(first, reader.Call("read"))
		if err != nil {
			return err
		}
		if result.Get("done").Bool() {
			return errors.New("audio: microphone stream ended")
		}
		chunk, err := m.appendFrame(result.Get("value"))
		if err != nil {
			return err
		}
		if len(chunk.PCM) > 0 {
			cancel()
			first = ctx
			emit(chunk)
		}
	}
	return ctx.Err()
}
