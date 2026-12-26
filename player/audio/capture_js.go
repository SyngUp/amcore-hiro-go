//go:build js

package audio

import (
	"errors"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"syscall/js"

	"github.com/SyngUp/amcore-hiro-go/recognize"
)

const captureWorkletCode = `
class AMCoreAudioCaptureProcessor extends AudioWorkletProcessor {
  constructor() {
    super();
    this._buf = new Float32Array(2048);
    this._pos = 0;
  }
  process(inputs) {
    const input = inputs[0];
    if (!input || !input[0]) return true;
    const ch0 = input[0];
    const ch1 = input.length > 1 ? input[1] : null;
    for (let i = 0; i < ch0.length; i++) {
      this._buf[this._pos++] = ch1 ? 0.5 * (ch0[i] + ch1[i]) : ch0[i];
      if (this._pos >= this._buf.length) {
        this.port.postMessage(this._buf.slice(0));
        this._pos = 0;
      }
    }
    return true;
  }
}
registerProcessor('amcore-audio-capture', AMCoreAudioCaptureProcessor);
`

func captureBrowserUA() string {
	nav := js.Global().Get("navigator")
	if nav.IsUndefined() || nav.IsNull() {
		return ""
	}
	return nav.Get("userAgent").String()
}

func canCaptureSystemAudio() bool {
	nav := js.Global().Get("navigator")
	if nav.IsUndefined() || nav.IsNull() {
		return false
	}
	md := nav.Get("mediaDevices")
	if md.IsUndefined() || md.IsNull() || md.Get("getDisplayMedia").Type() != js.TypeFunction {
		return false
	}
	ua := captureBrowserUA()
	// Safari and Firefox do not reliably expose audio tracks via getDisplayMedia.
	if strings.Contains(ua, "Firefox") {
		return false
	}
	if strings.Contains(ua, "Safari") && !strings.Contains(ua, "Chrome") && !strings.Contains(ua, "Chromium") && !strings.Contains(ua, "Edg") {
		return false
	}
	return true
}

func systemAudioIsTabOnly() bool {
	// Chromium exposes full system audio on Windows/ChromeOS, while macOS/Linux
	// primarily support browser tab audio capture via getDisplayMedia.
	ua := captureBrowserUA()
	return !strings.Contains(ua, "Windows") && !strings.Contains(ua, "CrOS")
}

func startCapture(opts CaptureOptions) (func(), error) {
	isSystem := opts.Source == CaptureSystem
	win := js.Global()
	nav := win.Get("navigator")
	mediaDevices := js.Undefined()
	if !nav.IsUndefined() && !nav.IsNull() {
		mediaDevices = nav.Get("mediaDevices")
	}
	method := "getUserMedia"
	if isSystem {
		method = "getDisplayMedia"
	}
	if mediaDevices.IsUndefined() || mediaDevices.IsNull() || mediaDevices.Get(method).Type() != js.TypeFunction {
		return nil, errors.New("browser audio capture requires HTTPS or localhost")
	}
	audioCtxCtor := win.Get("AudioContext")
	if audioCtxCtor.IsUndefined() || audioCtxCtor.IsNull() {
		audioCtxCtor = win.Get("webkitAudioContext")
	}
	if audioCtxCtor.IsUndefined() || audioCtxCtor.IsNull() {
		return nil, errors.New("Web Audio API is unavailable in this browser")
	}

	var (
		stopped       atomic.Bool
		sessionActive atomic.Bool
		started       = newCaptureStartGate(opts.OnStarted)
		mu            sync.Mutex
		stream        js.Value
		audioCtx      js.Value
		sourceNode    js.Value
		workletNode   js.Value
		scriptNode    js.Value
		silentGain    js.Value
		blobURL       string
		funcs         []js.Func
	)

	addFunc := func(fn js.Func) js.Func {
		mu.Lock()
		funcs = append(funcs, fn)
		mu.Unlock()
		return fn
	}

	var stopOnce sync.Once
	cleanup := func() {
		mu.Lock()
		st := stream
		ac := audioCtx
		sn := sourceNode
		wn := workletNode
		sp := scriptNode
		gn := silentGain
		bu := blobURL
		rel := funcs
		stream = js.Undefined()
		audioCtx = js.Undefined()
		sourceNode = js.Undefined()
		workletNode = js.Undefined()
		scriptNode = js.Undefined()
		silentGain = js.Undefined()
		blobURL = ""
		funcs = nil
		mu.Unlock()

		if !wn.IsUndefined() && !wn.IsNull() {
			wn.Call("disconnect")
		}
		if !sp.IsUndefined() && !sp.IsNull() {
			sp.Call("disconnect")
		}
		if !sn.IsUndefined() && !sn.IsNull() {
			sn.Call("disconnect")
		}
		if !gn.IsUndefined() && !gn.IsNull() {
			gn.Call("disconnect")
		}
		if !st.IsUndefined() && !st.IsNull() {
			tracks := st.Call("getTracks")
			for i := range tracks.Length() {
				tracks.Index(i).Call("stop")
			}
		}
		if !ac.IsUndefined() && !ac.IsNull() && ac.Get("close").Type() == js.TypeFunction {
			ac.Call("close")
		}
		if bu != "" {
			win.Get("URL").Call("revokeObjectURL", bu)
		}
		for _, f := range rel {
			f.Release()
		}
		if sessionActive.Swap(false) {
			endCaptureAudioSession()
		}
	}

	stop := func() {
		stopOnce.Do(func() {
			stopped.Store(true)
			started.markStopped()
			cleanup()
		})
	}

	deliverFloat32 := func(f32 js.Value, sampleRate int) {
		if stopped.Load() || f32.IsUndefined() || f32.IsNull() {
			return
		}
		byteLen := f32.Get("byteLength").Int()
		if byteLen < 4 {
			return
		}
		raw := make([]byte, byteLen)
		view := win.Get("Uint8Array").New(f32.Get("buffer"), f32.Get("byteOffset"), byteLen)
		js.CopyBytesToGo(raw, view)
		n := byteLen / 4
		mono := make([]float32, n)
		for i := range n {
			bits := uint32(raw[i*4]) | uint32(raw[i*4+1])<<8 | uint32(raw[i*4+2])<<16 | uint32(raw[i*4+3])<<24
			mono[i] = math.Float32frombits(bits)
		}
		pcm := recognize.ResampleMonoTo16k(mono, sampleRate)
		if len(pcm) == 0 {
			return
		}
		if !stopped.Load() && opts.OnChunk != nil {
			opts.OnChunk(pcm, recognize.PCMLevel(pcm))
		}
	}

	audioConstraints := map[string]any{
		"echoCancellation": false,
		"noiseSuppression": false,
		"autoGainControl":  false,
	}
	var constraints map[string]any
	if isSystem {
		constraints = map[string]any{
			"video":       map[string]any{"displaySurface": "browser"},
			"audio":       audioConstraints,
			"systemAudio": "include",
		}
	} else {
		constraints = map[string]any{"audio": audioConstraints}
	}

	var (
		onStream, onStreamErr js.Func
		settleReleaseOnce     sync.Once
	)
	releaseSettleFuncs := func() {
		settleReleaseOnce.Do(func() {
			onStream.Release()
			onStreamErr.Release()
		})
	}
	onStream = js.FuncOf(func(_ js.Value, args []js.Value) any {
		defer releaseSettleFuncs()
		if stopped.Load() || len(args) == 0 {
			if len(args) > 0 && !args[0].IsUndefined() && !args[0].IsNull() {
				tracks := args[0].Call("getTracks")
				for i := range tracks.Length() {
					tracks.Index(i).Call("stop")
				}
			}
			if !isSystem {
				restorePlaybackAudioSessionIfIdle()
			}
			return nil
		}
		st := args[0]
		if isSystem {
			// Immediately drop video tracks; only audio is needed for capture.
			vTracks := st.Call("getVideoTracks")
			for i := range vTracks.Length() {
				vt := vTracks.Index(i)
				vt.Call("stop")
				st.Call("removeTrack", vt)
			}
			aTracks := st.Call("getAudioTracks")
			if aTracks.Length() == 0 {
				tracks := st.Call("getTracks")
				for i := range tracks.Length() {
					tracks.Index(i).Call("stop")
				}
				stop()
				if opts.OnError != nil {
					opts.OnError(errors.New("no audio track shared (enable 'Share audio' in the browser picker)"))
				}
				return nil
			}
			onEnded := addFunc(js.FuncOf(func(_ js.Value, _ []js.Value) any {
				if !stopped.Load() {
					stop()
					if opts.OnError != nil {
						opts.OnError(errors.New("audio sharing stopped"))
					}
				}
				return nil
			}))
			aTracks.Index(0).Call("addEventListener", "ended", onEnded)
		}

		ac := audioCtxCtor.New()
		if ac.Get("state").String() == "suspended" {
			ac.Call("resume")
		}
		sr := ac.Get("sampleRate").Int()
		if sr <= 0 {
			sr = 48000
		}
		src := ac.Call("createMediaStreamSource", st)
		gain := ac.Call("createGain")
		gain.Get("gain").Set("value", 0)
		gain.Call("connect", ac.Get("destination"))

		mu.Lock()
		stream = st
		audioCtx = ac
		sourceNode = src
		silentGain = gain
		mu.Unlock()

		attachScriptFallback := func() {
			if stopped.Load() {
				return
			}
			var proc js.Value
			var procErr error
			func() {
				defer func() {
					if r := recover(); r != nil {
						if e, ok := r.(js.Error); ok {
							procErr = e
							return
						}
						panic(r)
					}
				}()
				proc = ac.Call("createScriptProcessor", 4096, 1, 1)
			}()
			if procErr != nil || proc.IsUndefined() || proc.IsNull() {
				stop()
				if opts.OnError != nil {
					if procErr != nil {
						opts.OnError(procErr)
					} else {
						opts.OnError(errors.New("Web Audio capture processor unavailable"))
					}
				}
				return
			}
			onAudio := addFunc(js.FuncOf(func(_ js.Value, pArgs []js.Value) any {
				if stopped.Load() || len(pArgs) == 0 {
					return nil
				}
				inBuf := pArgs[0].Get("inputBuffer")
				deliverFloat32(inBuf.Call("getChannelData", 0), sr)
				return nil
			}))
			proc.Set("onaudioprocess", onAudio)
			src.Call("connect", proc)
			proc.Call("connect", gain)
			mu.Lock()
			if stopped.Load() {
				mu.Unlock()
				proc.Call("disconnect")
				return
			}
			scriptNode = proc
			mu.Unlock()
			started.fire()
		}

		aw := ac.Get("audioWorklet")
		if aw.IsUndefined() || aw.IsNull() || win.Get("AudioWorkletNode").IsUndefined() {
			attachScriptFallback()
			return nil
		}
		blobParts := win.Get("Array").New(captureWorkletCode)
		blob := win.Get("Blob").New(blobParts, map[string]any{"type": "application/javascript"})
		urlStr := win.Get("URL").Call("createObjectURL", blob).String()
		mu.Lock()
		blobURL = urlStr
		mu.Unlock()

		var (
			onModOK, onModErr js.Func
			modReleaseOnce    sync.Once
		)
		releaseModFuncs := func() {
			modReleaseOnce.Do(func() {
				onModOK.Release()
				onModErr.Release()
			})
		}
		onModOK = js.FuncOf(func(_ js.Value, _ []js.Value) any {
			defer releaseModFuncs()
			if stopped.Load() {
				return nil
			}
			var wn js.Value
			var modErr bool
			func() {
				defer func() {
					if r := recover(); r != nil {
						if _, ok := r.(js.Error); ok {
							modErr = true
							return
						}
						panic(r)
					}
				}()
				wn = win.Get("AudioWorkletNode").New(ac, "amcore-audio-capture")
			}()
			if modErr || wn.IsUndefined() || wn.IsNull() {
				attachScriptFallback()
				return nil
			}
			onMsg := addFunc(js.FuncOf(func(_ js.Value, mArgs []js.Value) any {
				if stopped.Load() || len(mArgs) == 0 {
					return nil
				}
				deliverFloat32(mArgs[0].Get("data"), sr)
				return nil
			}))
			wn.Get("port").Set("onmessage", onMsg)
			src.Call("connect", wn)
			wn.Call("connect", gain)
			mu.Lock()
			if stopped.Load() {
				mu.Unlock()
				wn.Call("disconnect")
				return nil
			}
			workletNode = wn
			mu.Unlock()
			started.fire()
			return nil
		})
		onModErr = js.FuncOf(func(_ js.Value, _ []js.Value) any {
			defer releaseModFuncs()
			attachScriptFallback()
			return nil
		})
		var addModErr bool
		func() {
			defer func() {
				if r := recover(); r != nil {
					if _, ok := r.(js.Error); ok {
						addModErr = true
						return
					}
					panic(r)
				}
			}()
			aw.Call("addModule", urlStr).Call("then", onModOK, onModErr)
		}()
		if addModErr {
			releaseModFuncs()
			attachScriptFallback()
		}
		return nil
	})

	onStreamErr = js.FuncOf(func(_ js.Value, args []js.Value) any {
		defer releaseSettleFuncs()
		if stopped.Load() {
			return nil
		}
		msg := "audio permission denied or unavailable"
		if len(args) > 0 && !args[0].IsUndefined() && !args[0].IsNull() {
			if name := args[0].Get("name"); !name.IsUndefined() && !name.IsNull() {
				switch name.String() {
				case "NotAllowedError", "PermissionDeniedError":
					if isSystem {
						msg = "audio sharing cancelled or denied"
					} else {
						msg = "microphone permission denied"
					}
				case "NotFoundError", "DevicesNotFoundError":
					msg = "no audio input device found"
				default:
					msg = args[0].Call("toString").String()
				}
			}
		}
		stop()
		if opts.OnError != nil {
			opts.OnError(errors.New(msg))
		}
		return nil
	})

	if !isSystem {
		sessionActive.Store(true)
		beginCaptureAudioSession()
	}
	var callErr error
	func() {
		defer func() {
			if r := recover(); r != nil {
				if e, ok := r.(js.Error); ok {
					callErr = e
					return
				}
				panic(r)
			}
		}()
		mediaDevices.Call(method, constraints).Call("then", onStream, onStreamErr)
	}()
	if callErr != nil {
		releaseSettleFuncs()
		stop()
		return nil, callErr
	}
	return stop, nil
}
