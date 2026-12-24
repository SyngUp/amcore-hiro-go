//go:build js

package player

import (
	"context"
	"errors"
	"math"
	"syscall/js"

	"github.com/SyngUp/amcore-hiro-go/recognize"
)

// DecodeClipTo16k decodes an audio/video clip locally in the browser using
// Web Audio (AudioContext.decodeAudioData + OfflineAudioContext) to resample
// to 16 kHz mono PCM, falling back to DecodeClipPureGo when the browser cannot
// decode a format natively (for example ALAC in Chromium).
//
// Callers on js/wasm must invoke DecodeClipTo16k from a goroutine rather than
// synchronously inside a JS event callback, as it awaits Web Audio promises.
func DecodeClipTo16k(ctx context.Context, filename string, data []byte) ([]int16, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if len(data) == 0 {
		return nil, ErrUnsupportedClipFormat
	}

	win := js.Global()
	audioCtxCtor := win.Get("AudioContext")
	if audioCtxCtor.IsUndefined() || audioCtxCtor.IsNull() {
		audioCtxCtor = win.Get("webkitAudioContext")
	}
	offlineCtor := win.Get("OfflineAudioContext")
	if offlineCtor.IsUndefined() || offlineCtor.IsNull() {
		offlineCtor = win.Get("webkitOfflineAudioContext")
	}
	if audioCtxCtor.IsUndefined() || audioCtxCtor.IsNull() || offlineCtor.IsUndefined() || offlineCtor.IsNull() {
		return DecodeClipPureGo(filename, data)
	}

	type result struct {
		pcm []int16
		err error
	}
	resCh := make(chan result, 1)
	finish := func(pcm []int16, err error) {
		select {
		case resCh <- result{pcm: pcm, err: err}:
		default:
		}
	}

	u8 := win.Get("Uint8Array").New(len(data))
	js.CopyBytesToJS(u8, data)
	ab := u8.Get("buffer").Call("slice", u8.Get("byteOffset"), u8.Get("byteOffset").Int()+len(data))

	ac := audioCtxCtor.New()
	closeAC := func() {
		if !ac.IsUndefined() && !ac.IsNull() && ac.Get("close").Type() == js.TypeFunction {
			ac.Call("close")
		}
	}

	var onDecoded, onDecodeErr js.Func
	onDecoded = js.FuncOf(func(_ js.Value, args []js.Value) any {
		onDecoded.Release()
		onDecodeErr.Release()
		closeAC()
		if len(args) == 0 || args[0].IsUndefined() || args[0].IsNull() {
			finish(nil, errors.New("player: empty decoded buffer"))
			return nil
		}
		audioBuf := args[0]
		dur := audioBuf.Get("duration").Float()
		if dur > 180 {
			dur = 180
		}
		targetFrames := int(math.Ceil(dur * float64(recognize.TargetSampleRate)))
		if targetFrames <= 0 {
			finish(nil, errors.New("player: empty decoded audio"))
			return nil
		}

		offline := offlineCtor.New(1, targetFrames, recognize.TargetSampleRate)
		src := offline.Call("createBufferSource")
		src.Set("buffer", audioBuf)
		src.Call("connect", offline.Get("destination"))
		src.Call("start", 0)

		var onRendered, onRenderErr js.Func
		onRendered = js.FuncOf(func(_ js.Value, rArgs []js.Value) any {
			onRendered.Release()
			onRenderErr.Release()
			if len(rArgs) == 0 || rArgs[0].IsUndefined() || rArgs[0].IsNull() {
				finish(nil, errors.New("player: resample failed"))
				return nil
			}
			f32 := rArgs[0].Call("getChannelData", 0)
			byteLen := f32.Get("byteLength").Int()
			rawBytes := make([]byte, byteLen)
			view := win.Get("Uint8Array").New(f32.Get("buffer"), f32.Get("byteOffset"), byteLen)
			js.CopyBytesToGo(rawBytes, view)

			n := byteLen / 4
			pcm := make([]int16, n)
			for i := range n {
				bits := uint32(rawBytes[i*4]) | uint32(rawBytes[i*4+1])<<8 | uint32(rawBytes[i*4+2])<<16 | uint32(rawBytes[i*4+3])<<24
				v := float64(math.Float32frombits(bits))
				if v > 1 {
					v = 1
				} else if v < -1 {
					v = -1
				}
				pcm[i] = int16(math.Round(v * 32767.0))
			}
			finish(pcm, nil)
			return nil
		})
		onRenderErr = js.FuncOf(func(_ js.Value, rArgs []js.Value) any {
			onRendered.Release()
			onRenderErr.Release()
			msg := "player: resample failed"
			if len(rArgs) > 0 && !rArgs[0].IsUndefined() && !rArgs[0].IsNull() {
				msg = rArgs[0].Call("toString").String()
			}
			finish(nil, errors.New(msg))
			return nil
		})
		offline.Call("startRendering").Call("then", onRendered, onRenderErr)
		return nil
	})
	onDecodeErr = js.FuncOf(func(_ js.Value, args []js.Value) any {
		onDecoded.Release()
		onDecodeErr.Release()
		closeAC()
		// Fall back locally to the pure-Go decoders linked into Wasm (e.g.
		// ALAC in M4A, which Chromium's Web Audio does not decode natively).
		go func() {
			if pcm, err := DecodeClipPureGo(filename, data); err == nil && len(pcm) > 0 {
				finish(pcm, nil)
				return
			}
			if len(args) > 0 && !args[0].IsUndefined() && !args[0].IsNull() {
				if raw := args[0].Call("toString").String(); raw != "" {
					finish(nil, errors.New(raw))
					return
				}
			}
			finish(nil, ErrUnsupportedClipFormat)
		}()
		return nil
	})
	ac.Call("decodeAudioData", ab).Call("then", onDecoded, onDecodeErr)

	if ctx == nil {
		r := <-resCh
		return r.pcm, r.err
	}
	select {
	case r := <-resCh:
		return r.pcm, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
