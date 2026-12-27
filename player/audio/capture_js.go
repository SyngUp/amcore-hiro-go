//go:build js

package audio

import (
	"context"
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

var (
	activeCaptureJSFuncs atomic.Int64

	// Package-level singleton callbacks allocated once in init() to stop
	// MediaStreams that resolve after stop() already cancelled a pending
	// permission/picker prompt. Keeps per-session js.Func growth strictly 0
	// while ensuring 100% of late-approved tracks are stopped (CSP-safe, no eval).
	stopLateMicStreamFunc js.Func
	stopLateSysStreamFunc js.Func
	noopPromiseRejectFunc js.Func
)

func stopMediaStreamTracks(st js.Value) {
	if st.IsUndefined() || st.IsNull() {
		return
	}
	if st.Get("getTracks").Type() != js.TypeFunction {
		return
	}
	tracks := st.Call("getTracks")
	for i := range tracks.Length() {
		t := tracks.Index(i)
		if !t.IsUndefined() && !t.IsNull() && t.Get("stop").Type() == js.TypeFunction {
			t.Call("stop")
		}
	}
}

func init() {
	stopLateMicStreamFunc = js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) > 0 {
			stopMediaStreamTracks(args[0])
		}
		restorePlaybackAudioSessionIfIdle()
		return nil
	})
	stopLateSysStreamFunc = js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) > 0 {
			stopMediaStreamTracks(args[0])
		}
		return nil
	})
	noopPromiseRejectFunc = js.FuncOf(func(_ js.Value, _ []js.Value) any {
		return nil
	})
}

type trackedJSFunc struct {
	fn   js.Func
	once sync.Once
}

func makeCaptureFunc(f func(this js.Value, args []js.Value) any) *trackedJSFunc {
	activeCaptureJSFuncs.Add(1)
	return &trackedJSFunc{fn: js.FuncOf(f)}
}

func (t *trackedJSFunc) Release() {
	if t == nil {
		return
	}
	t.once.Do(func() {
		t.fn.Release()
		activeCaptureJSFuncs.Add(-1)
	})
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
		streamHandled atomic.Bool
		started       = newCaptureStartGate(opts.OnStarted)
		mu            sync.Mutex
		mediaPromise  js.Value
		stream        js.Value
		audioCtx      js.Value
		sourceNode    js.Value
		workletNode   js.Value
		scriptNode    js.Value
		silentGain    js.Value
		endedTrack    js.Value
		endedHandler  *trackedJSFunc
		blobURL       string
		funcs         []*trackedJSFunc
	)

	// Create a session-level abortPromise whose executor runs synchronously and
	// releases immediately (zero persistent callback overhead, 100% CSP-safe).
	// Racing all pending JS Promises (getDisplayMedia/getUserMedia, resume,
	// addModule) against abortPromise guarantees their .then js.Func callbacks
	// are released on the very next microtask after stop() even if the browser
	// Promise stays pending forever, and prevents late settlement from invoking
	// released Go callbacks or emitting unhandled rejections.
	promiseCtor := win.Get("Promise")
	var (
		abortPromise js.Value
		abortResolve js.Value
		abortOnce    sync.Once
	)
	if !promiseCtor.IsUndefined() && !promiseCtor.IsNull() {
		exec := makeCaptureFunc(func(_ js.Value, args []js.Value) any {
			if len(args) > 0 {
				abortResolve = args[0]
			}
			return nil
		})
		abortPromise = promiseCtor.New(exec.fn)
		exec.Release()
	}
	signalAbort := func() {
		abortOnce.Do(func() {
			if !abortResolve.IsUndefined() && !abortResolve.IsNull() && abortResolve.Type() == js.TypeFunction {
				abortResolve.Invoke(js.Undefined())
			}
		})
	}
	raceWithAbort := func(p js.Value) js.Value {
		if abortPromise.IsUndefined() || abortPromise.IsNull() || promiseCtor.Get("race").Type() != js.TypeFunction {
			return p
		}
		pair := win.Get("Array").New(p, abortPromise)
		return promiseCtor.Call("race", pair)
	}

	releaseFuncsDeferred := func(rel []*trackedJSFunc) {
		if len(rel) == 0 {
			return
		}
		setTimeout := win.Get("setTimeout")
		if setTimeout.Type() != js.TypeFunction {
			for _, f := range rel {
				f.Release()
			}
			return
		}
		var cb *trackedJSFunc
		cb = makeCaptureFunc(func(_ js.Value, _ []js.Value) any {
			for _, f := range rel {
				f.Release()
			}
			cb.Release()
			return nil
		})
		setTimeout.Invoke(cb.fn, 0)
	}

	addFunc := func(fn *trackedJSFunc) *trackedJSFunc {
		mu.Lock()
		if stopped.Load() {
			mu.Unlock()
			releaseFuncsDeferred([]*trackedJSFunc{fn})
			return fn
		}
		funcs = append(funcs, fn)
		mu.Unlock()
		return fn
	}

	teardownWorklet := func(wn js.Value) {
		if wn.IsUndefined() || wn.IsNull() {
			return
		}
		port := wn.Get("port")
		if !port.IsUndefined() && !port.IsNull() {
			port.Set("onmessage", js.Null())
			if port.Get("close").Type() == js.TypeFunction {
				port.Call("close")
			}
		}
		if wn.Get("disconnect").Type() == js.TypeFunction {
			wn.Call("disconnect")
		}
	}

	teardownScript := func(sp js.Value) {
		if sp.IsUndefined() || sp.IsNull() {
			return
		}
		sp.Set("onaudioprocess", js.Null())
		if sp.Get("disconnect").Type() == js.TypeFunction {
			sp.Call("disconnect")
		}
	}

	trackCtx, cancelTrack := context.WithCancel(context.Background())
	var stopOnce sync.Once
	cleanup := func() {
		mu.Lock()
		mp := mediaPromise
		st := stream
		ac := audioCtx
		sn := sourceNode
		wn := workletNode
		sp := scriptNode
		gn := silentGain
		et := endedTrack
		eh := endedHandler
		bu := blobURL
		rel := funcs
		mediaPromise = js.Undefined()
		stream = js.Undefined()
		audioCtx = js.Undefined()
		sourceNode = js.Undefined()
		workletNode = js.Undefined()
		scriptNode = js.Undefined()
		silentGain = js.Undefined()
		endedTrack = js.Undefined()
		endedHandler = nil
		blobURL = ""
		funcs = nil
		mu.Unlock()

		// If the permission/picker Promise has not delivered a MediaStream yet,
		// attach a package-level singleton cleanup handler to the original
		// mediaPromise so any late-approved stream has all tracks stopped without
		// leaking any per-session js.Func callbacks.
		if !streamHandled.Load() && !mp.IsUndefined() && !mp.IsNull() && mp.Get("then").Type() == js.TypeFunction {
			lateStop := stopLateMicStreamFunc
			if isSystem {
				lateStop = stopLateSysStreamFunc
			}
			func() {
				defer func() { _ = recover() }()
				mp.Call("then", lateStop, noopPromiseRejectFunc)
			}()
		}

		// Resolve abortPromise first so any pending getDisplayMedia/getUserMedia,
		// resume(), or addModule() Promise.race handlers settle and release their
		// js.Func callbacks on the next microtask.
		signalAbort()
		cancelTrack()

		// Always detach JS callbacks and close ports before deferring js.Func
		// release so pre-queued MessagePort/ScriptProcessor events never invoke
		// a released Go callback.
		teardownWorklet(wn)
		teardownScript(sp)
		if !sn.IsUndefined() && !sn.IsNull() && sn.Get("disconnect").Type() == js.TypeFunction {
			sn.Call("disconnect")
		}
		if !gn.IsUndefined() && !gn.IsNull() && gn.Get("disconnect").Type() == js.TypeFunction {
			gn.Call("disconnect")
		}
		if eh != nil && !et.IsUndefined() && !et.IsNull() && et.Get("removeEventListener").Type() == js.TypeFunction {
			et.Call("removeEventListener", "ended", eh.fn)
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
		releaseFuncsDeferred(rel)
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
		onStream, onStreamErr *trackedJSFunc
		settleReleaseOnce     sync.Once
	)
	releaseSettleFuncs := func() {
		settleReleaseOnce.Do(func() {
			onStream.Release()
			onStreamErr.Release()
		})
	}
	onStream = makeCaptureFunc(func(_ js.Value, args []js.Value) any {
		defer releaseSettleFuncs()
		hasStream := len(args) > 0 && !args[0].IsUndefined() && !args[0].IsNull()
		if hasStream {
			streamHandled.Store(true)
		}
		if stopped.Load() || !hasStream {
			if hasStream {
				stopMediaStreamTracks(args[0])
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
			onEnded := addFunc(makeCaptureFunc(func(_ js.Value, _ []js.Value) any {
				if !stopped.Load() {
					stop()
					if opts.OnError != nil {
						opts.OnError(errors.New("audio sharing stopped"))
					}
				}
				return nil
			}))
			firstAudio := aTracks.Index(0)
			firstAudio.Call("addEventListener", "ended", onEnded.fn)
			mu.Lock()
			if stopped.Load() {
				mu.Unlock()
				if firstAudio.Get("removeEventListener").Type() == js.TypeFunction {
					firstAudio.Call("removeEventListener", "ended", onEnded.fn)
				}
				tracks := st.Call("getTracks")
				for i := range tracks.Length() {
					tracks.Index(i).Call("stop")
				}
				return nil
			}
			endedTrack = firstAudio
			endedHandler = onEnded
			mu.Unlock()
		}

		ac := audioCtxCtor.New()
		sr := ac.Get("sampleRate").Int()
		if sr <= 0 {
			sr = 48000
		}
		src := ac.Call("createMediaStreamSource", st)
		gain := ac.Call("createGain")
		gain.Get("gain").Set("value", 0)
		gain.Call("connect", ac.Get("destination"))

		mu.Lock()
		if stopped.Load() {
			mu.Unlock()
			if src.Get("disconnect").Type() == js.TypeFunction {
				src.Call("disconnect")
			}
			if gain.Get("disconnect").Type() == js.TypeFunction {
				gain.Call("disconnect")
			}
			tracks := st.Call("getTracks")
			for i := range tracks.Length() {
				tracks.Index(i).Call("stop")
			}
			if ac.Get("close").Type() == js.TypeFunction {
				ac.Call("close")
			}
			return nil
		}
		stream = st
		audioCtx = ac
		sourceNode = src
		silentGain = gain
		mu.Unlock()

		// A microphone probe or worklet load can outlive a running context.
		// Don't leave its tracks open if the fallback can no longer start.
		checkRunning := func() bool {
			if stopped.Load() {
				return false
			}
			if state := ac.Get("state").String(); state != "running" {
				stop()
				if opts.OnError != nil {
					opts.OnError(errors.New("audio context is not running (" + state + ")"))
				}
				return false
			}
			return true
		}

		attachScriptFallback := func() {
			if !checkRunning() {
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
			onAudio := addFunc(makeCaptureFunc(func(_ js.Value, pArgs []js.Value) any {
				if stopped.Load() || len(pArgs) == 0 {
					return nil
				}
				inBuf := pArgs[0].Get("inputBuffer")
				deliverFloat32(inBuf.Call("getChannelData", 0), sr)
				return nil
			}))
			proc.Set("onaudioprocess", onAudio.fn)
			src.Call("connect", proc)
			proc.Call("connect", gain)
			mu.Lock()
			if stopped.Load() {
				mu.Unlock()
				teardownScript(proc)
				return
			}
			scriptNode = proc
			mu.Unlock()
			started.fire(stop)
		}

		startWebAudio := func() {
			if !checkRunning() {
				return
			}
			aw := ac.Get("audioWorklet")
			if aw.IsUndefined() || aw.IsNull() || win.Get("AudioWorkletNode").IsUndefined() {
				attachScriptFallback()
				return
			}
			blobParts := win.Get("Array").New(captureWorkletCode)
			blob := win.Get("Blob").New(blobParts, map[string]any{"type": "application/javascript"})
			urlStr := win.Get("URL").Call("createObjectURL", blob).String()
			mu.Lock()
			if stopped.Load() {
				mu.Unlock()
				win.Get("URL").Call("revokeObjectURL", urlStr)
				return
			}
			blobURL = urlStr
			mu.Unlock()

			var (
				onModOK, onModErr *trackedJSFunc
				modReleaseOnce    sync.Once
			)
			releaseModFuncs := func() {
				modReleaseOnce.Do(func() {
					onModOK.Release()
					onModErr.Release()
				})
			}
			onModOK = makeCaptureFunc(func(_ js.Value, _ []js.Value) any {
				defer releaseModFuncs()
				if !checkRunning() {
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
				onMsg := addFunc(makeCaptureFunc(func(_ js.Value, mArgs []js.Value) any {
					if stopped.Load() || len(mArgs) == 0 {
						return nil
					}
					deliverFloat32(mArgs[0].Get("data"), sr)
					return nil
				}))
				wn.Get("port").Set("onmessage", onMsg.fn)
				src.Call("connect", wn)
				wn.Call("connect", gain)
				mu.Lock()
				if stopped.Load() {
					mu.Unlock()
					teardownWorklet(wn)
					return nil
				}
				workletNode = wn
				mu.Unlock()
				started.fire(stop)
				return nil
			})
			onModErr = makeCaptureFunc(func(_ js.Value, _ []js.Value) any {
				defer releaseModFuncs()
				if stopped.Load() {
					return nil
				}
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
				raceWithAbort(aw.Call("addModule", urlStr)).Call("then", onModOK.fn, onModErr.fn)
			}()
			if addModErr {
				releaseModFuncs()
				attachScriptFallback()
			}
		}

		startPipeline := func() {
			if !isSystem && opts.OnTimedChunk != nil && !stopped.Load() {
				if reader, err := microphoneReader(st); err == nil && reader.Truthy() {
					go func() {
						delivering := false
						err := readMicrophone(trackCtx, reader, func(c CaptureChunk) {
							if !delivering {
								started.fire(stop)
								delivering = true
							}
							if !stopped.Load() {
								opts.OnTimedChunk(c)
							}
						})
						if stopped.Load() {
							return
						}
						if !delivering {
							startWebAudio()
							return
						}
						stop()
						if opts.OnError != nil {
							opts.OnError(err)
						}
					}()
					return
				}
			}
			startWebAudio()
		}
		if state := ac.Get("state").String(); state == "running" {
			startPipeline()
			return nil
		} else if state != "suspended" {
			stop()
			if opts.OnError != nil {
				opts.OnError(errors.New("audio context is not running (" + state + ")"))
			}
			return nil
		}

		// AudioContext starts suspended until resume() resolves and state enters
		// "running". Never fire OnStarted while audio capture cannot progress.
		var (
			resumePromise js.Value
			resumeCallErr error
		)
		func() {
			defer func() {
				if r := recover(); r != nil {
					if e, ok := r.(js.Error); ok {
						resumeCallErr = e
						return
					}
					panic(r)
				}
			}()
			resumePromise = ac.Call("resume")
		}()
		if resumeCallErr != nil {
			if !stopped.Load() {
				stop()
				if opts.OnError != nil {
					opts.OnError(resumeCallErr)
				}
			}
			return nil
		}
		if resumePromise.IsUndefined() || resumePromise.IsNull() || resumePromise.Get("then").Type() != js.TypeFunction {
			if ac.Get("state").String() == "running" {
				startPipeline()
				return nil
			}
			if !stopped.Load() {
				stop()
				if opts.OnError != nil {
					opts.OnError(errors.New("audio context failed to resume"))
				}
			}
			return nil
		}
		var (
			onResumeOK, onResumeErr *trackedJSFunc
			resumeReleaseOnce       sync.Once
		)
		releaseResumeFuncs := func() {
			resumeReleaseOnce.Do(func() {
				onResumeOK.Release()
				onResumeErr.Release()
			})
		}
		onResumeOK = makeCaptureFunc(func(_ js.Value, _ []js.Value) any {
			defer releaseResumeFuncs()
			if stopped.Load() {
				return nil
			}
			if ac.Get("state").String() != "running" {
				stop()
				if opts.OnError != nil {
					opts.OnError(errors.New("audio context failed to resume"))
				}
				return nil
			}
			startPipeline()
			return nil
		})
		onResumeErr = makeCaptureFunc(func(_ js.Value, args []js.Value) any {
			defer releaseResumeFuncs()
			if stopped.Load() {
				return nil
			}
			msg := "audio context resume failed"
			if len(args) > 0 && !args[0].IsUndefined() && !args[0].IsNull() {
				msg = args[0].Call("toString").String()
			}
			stop()
			if opts.OnError != nil {
				opts.OnError(errors.New(msg))
			}
			return nil
		})
		var resumeThenErr error
		func() {
			defer func() {
				if r := recover(); r != nil {
					if e, ok := r.(js.Error); ok {
						resumeThenErr = e
						return
					}
					panic(r)
				}
			}()
			raceWithAbort(resumePromise).Call("then", onResumeOK.fn, onResumeErr.fn)
		}()
		if resumeThenErr != nil {
			releaseResumeFuncs()
			if !stopped.Load() {
				stop()
				if opts.OnError != nil {
					opts.OnError(resumeThenErr)
				}
			}
		}
		return nil
	})

	onStreamErr = makeCaptureFunc(func(_ js.Value, args []js.Value) any {
		defer releaseSettleFuncs()
		streamHandled.Store(true)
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
		mp := mediaDevices.Call(method, constraints)
		mu.Lock()
		mediaPromise = mp
		mu.Unlock()
		raceWithAbort(mp).Call("then", onStream.fn, onStreamErr.fn)
	}()
	if callErr != nil {
		streamHandled.Store(true)
		releaseSettleFuncs()
		stop()
		return nil, callErr
	}
	return stop, nil
}
