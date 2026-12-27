package audio

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"syscall/js"
	"time"
	"unsafe"
)

// A context belongs to the page, not to an individual song or queue. Only
// UnlockBrowser (called directly by a user gesture) creates or resumes it.
//
// On WebKit (macOS/iPadOS/iOS Safari and iOS browsers), Web Audio direct
// AudioContext.destination output can silently drop to zeros in WebKit's GPU
// audio process and cannot keep background/Lock Screen playback alive on iOS.
// Routing the AudioWorkletNode exclusively through a persistent
// MediaStreamAudioDestinationNode -> HTMLAudioElement sink avoids both issues
// without altering non-WebKit direct routing or setSinkId support.
type browserContext struct {
	ac           js.Value
	streamDest   js.Value // MediaStreamAudioDestinationNode on WebKit; undefined elsewhere
	audio        js.Value // persistent HTMLAudioElement playing streamDest.stream on WebKit
	onState      js.Func
	hasState     bool
	onVisibility js.Func
	hasVis       bool
	done         chan struct{}
	start        *activation    // guarded by browser.Mutex
	active       *browserDevice // guarded by browser.Mutex
	wantPlay     bool           // guarded by browser.Mutex
	mediaGen     uint64         // guarded by browser.Mutex
}

type activation struct {
	ready chan struct{}
	err   error // published by closing ready
}

func (b *browserContext) activate(p js.Value, revoke string) {
	a := &activation{ready: make(chan struct{})}
	b.start = a
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, a.err = await(ctx, p)
		if revoke != "" {
			js.Global().Get("URL").Call("revokeObjectURL", revoke)
		}
		if a.err != nil {
			browser.Lock()
			if browser.current == b {
				b.wantPlay = false
				b.mediaGen++
				pauseMediaSilently(b.audio)
				setErr(a.err)
			}
			browser.Unlock()
		}
		close(a.ready)
	}()
}

var browser struct {
	sync.Mutex
	current *browserContext
}

func browserError(err *error) {
	if r := recover(); r != nil {
		if e, ok := r.(js.Error); ok {
			*err = fmt.Errorf("%w: %s", ErrDevice, e.Error())
			return
		}
		panic(r)
	}
}

func isCurrentWebKit() bool {
	defer func() { _ = recover() }()
	nav := js.Global().Get("navigator")
	if !nav.Truthy() {
		return false
	}
	return isWebKitBrowser(nav.Get("vendor").String(), nav.Get("userAgent").String())
}

var pageAudioSession browserAudioSession

func navigatorAudioSession() js.Value {
	nav := js.Global().Get("navigator")
	if !nav.Truthy() {
		return js.Undefined()
	}
	session := nav.Get("audioSession")
	if !session.Truthy() {
		return js.Undefined()
	}
	return session
}

func applyBrowserAudioSession(next func(current string) string) {
	defer func() { _ = recover() }()
	session := navigatorAudioSession()
	if !session.Truthy() {
		return
	}
	cur := session.Get("type").String()
	if target := next(cur); target != "" && target != cur {
		session.Set("type", target)
	}
}

// configureAudioSession declares media playback intent on browsers supporting
// the Audio Session API (Safari 16.4+), bypassing iOS's hardware silent switch.
func configureAudioSession() {
	applyBrowserAudioSession(pageAudioSession.requestPlayback)
}

func releasePlaybackAudioSession() {
	applyBrowserAudioSession(pageAudioSession.releasePlayback)
}

func beginCaptureAudioSession() {
	applyBrowserAudioSession(pageAudioSession.beginCapture)
}

func endCaptureAudioSession() {
	applyBrowserAudioSession(pageAudioSession.endCapture)
}

func restorePlaybackAudioSessionIfIdle() {
	applyBrowserAudioSession(pageAudioSession.restorePlaybackIfIdle)
}

// ignorePromiseRejection attaches Function.prototype as a CSP-safe no-op catch
// handler (no eval / new Function) so fire-and-forget play/resume promises
// never trigger unhandledrejection events.
func ignorePromiseRejection(p js.Value) {
	if p.Truthy() && p.Get("catch").Type() == js.TypeFunction {
		p.Call("catch", js.Global().Get("Function").Get("prototype"))
	}
}

func playMediaSilently(el js.Value) {
	defer func() { _ = recover() }()
	if !el.Truthy() {
		return
	}
	ignorePromiseRejection(el.Call("play"))
}

func pauseMediaSilently(el js.Value) {
	defer func() { _ = recover() }()
	if !el.Truthy() {
		return
	}
	el.Call("pause")
}

func initMediaStreamSink(ac js.Value) (streamDest, audio js.Value) {
	defer func() {
		if recover() != nil {
			streamDest, audio = js.Undefined(), js.Undefined()
		}
	}()
	if !isCurrentWebKit() {
		return js.Undefined(), js.Undefined()
	}
	if ac.Get("createMediaStreamDestination").Type() != js.TypeFunction {
		return js.Undefined(), js.Undefined()
	}
	doc := js.Global().Get("document")
	if !doc.Truthy() || doc.Get("createElement").Type() != js.TypeFunction {
		return js.Undefined(), js.Undefined()
	}
	dest := ac.Call("createMediaStreamDestination")
	if !dest.Truthy() || !dest.Get("stream").Truthy() {
		return js.Undefined(), js.Undefined()
	}
	el := doc.Call("createElement", "audio")
	if !el.Truthy() {
		return js.Undefined(), js.Undefined()
	}
	el.Set("playsInline", true)
	el.Call("setAttribute", "playsinline", "")
	el.Set("autoplay", false)
	el.Set("muted", false)
	el.Set("volume", 1.0)
	el.Set("srcObject", dest.Get("stream"))
	return dest, el
}

func (b *browserContext) installRecovery() {
	defer func() { _ = recover() }()
	if b.ac.Get("addEventListener").Type() == js.TypeFunction {
		b.onState = js.FuncOf(func(js.Value, []js.Value) any {
			b.recoverIfNeeded(false)
			return nil
		})
		b.hasState = true
		b.ac.Call("addEventListener", "statechange", b.onState)
	}
	doc := js.Global().Get("document")
	if doc.Truthy() && doc.Get("addEventListener").Type() == js.TypeFunction {
		b.onVisibility = js.FuncOf(func(js.Value, []js.Value) any {
			if !doc.Get("hidden").Bool() {
				b.recoverIfNeeded(true)
			}
			return nil
		})
		b.hasVis = true
		doc.Call("addEventListener", "visibilitychange", b.onVisibility)
	}
}

func (b *browserContext) removeRecovery() {
	defer func() { _ = recover() }()
	if b.hasState {
		b.ac.Call("removeEventListener", "statechange", b.onState)
		b.onState.Release()
		b.hasState = false
	}
	if b.hasVis {
		if doc := js.Global().Get("document"); doc.Truthy() {
			doc.Call("removeEventListener", "visibilitychange", b.onVisibility)
		}
		b.onVisibility.Release()
		b.hasVis = false
	}
}

func (b *browserContext) recoverIfNeeded(fromVisibility bool) {
	defer func() { _ = recover() }()
	browser.Lock()
	if browser.current != b || !b.wantPlay {
		browser.Unlock()
		return
	}
	ac, audioEl := b.ac, b.audio
	browser.Unlock()

	state := ac.Get("state").String()
	if state == "suspended" || (fromVisibility && state == "interrupted") {
		configureAudioSession()
		ignorePromiseRejection(ac.Call("resume"))
	}
	if audioEl.Truthy() && audioEl.Get("paused").Bool() {
		playMediaSilently(audioEl)
	}
}

// Race cancellation in JS: a permission prompt or resume promise might
// never settle. Its late result must not retain or call a released Go func.
func await(ctx context.Context, p js.Value) (js.Value, error) {
	type result struct {
		value js.Value
		err   error
	}
	ch := make(chan result, 1)
	var ok, fail js.Func
	complete := func(r result) {
		ok.Release()
		fail.Release()
		ch <- r
	}
	ok = js.FuncOf(func(_ js.Value, a []js.Value) any {
		complete(result{value: a[0]})
		return nil
	})
	fail = js.FuncOf(func(_ js.Value, a []js.Value) any {
		complete(result{err: fmt.Errorf("%w: %s", ErrDevice, js.Global().Get("String").Invoke(a[0]).String())})
		return nil
	})
	promise := js.Global().Get("Promise")
	var abort js.Value
	executor := js.FuncOf(func(_ js.Value, a []js.Value) any { abort = a[0]; return nil })
	canceled := promise.New(executor)
	executor.Release()
	promise.Call("race", []any{p, canceled}).Call("then", ok, fail)
	select {
	case <-ctx.Done():
		abort.Invoke(js.Undefined())
		<-ch
		return js.Undefined(), ctx.Err()
	case r := <-ch:
		if err := ctx.Err(); err != nil {
			return js.Undefined(), err
		}
		return r.value, r.err
	}
}

// UnlockBrowser starts Web Audio synchronously. Pass a same-origin URL for
// BrowserWorklet, or "" to load the embedded module via a blob URL. Call
// WaitBrowser off the JS callback stack before starting the first queue.
func UnlockBrowser(workletURL string) (err error) {
	defer browserError(&err)
	browser.Lock()
	defer browser.Unlock()
	configureAudioSession()
	if b := browser.current; b != nil {
		select {
		case <-b.start.ready:
			if b.start.err != nil || b.ac.Get("state").String() == "closed" {
				closeBrowserLocked()
				break
			}
			if b.ac.Get("state").String() != "running" {
				b.activate(b.ac.Call("resume"), "")
			}
			if b.audio.Truthy() {
				b.wantPlay = true
				b.mediaGen++
				playMediaSilently(b.audio)
			}
			return nil
		default:
			if b.audio.Truthy() {
				b.wantPlay = true
				b.mediaGen++
				playMediaSilently(b.audio)
			}
			return nil
		}
	}
	ctor := js.Global().Get("AudioContext")
	if !ctor.Truthy() || !js.Global().Get("AudioWorkletNode").Truthy() {
		return errors.New("audio: Web Audio worklet unavailable")
	}
	ac := ctor.New()
	streamDest, audioEl := initMediaStreamSink(ac)
	b := &browserContext{
		ac:         ac,
		streamDest: streamDest,
		audio:      audioEl,
		done:       make(chan struct{}),
		wantPlay:   audioEl.Truthy(),
	}
	installed := false
	defer func() {
		if !installed {
			pauseMediaSilently(audioEl)
			if audioEl.Truthy() {
				audioEl.Set("srcObject", js.Null())
			}
			ac.Call("close")
		}
	}()
	worklet := ac.Get("audioWorklet")
	if !worklet.Truthy() {
		return ErrDevice
	}
	var revoke string
	if workletURL == "" {
		src := js.Global().Get("Blob").New([]any{BrowserWorklet()}, map[string]any{"type": "text/javascript"})
		workletURL = js.Global().Get("URL").Call("createObjectURL", src).String()
		revoke = workletURL
	}
	p := js.Global().Get("Promise").Call("all", []any{ac.Call("resume"), worklet.Call("addModule", workletURL)})
	if audioEl.Truthy() {
		// Start playback synchronously on the user gesture stack so Safari
		// authorizes the persistent HTMLAudioElement sink before openDevice.
		playMediaSilently(audioEl)
	}
	b.installRecovery()
	browser.current, installed = b, true
	mu.Lock()
	fixedMixRate = ac.Get("sampleRate").Int()
	mu.Unlock()
	b.activate(p, revoke)
	return nil
}

func currentContext() *browserContext {
	browser.Lock()
	defer browser.Unlock()
	return browser.current
}

// WaitBrowser reports failed activation or module loading instead of
// advancing a silent clock. Never wait on the gesture's JS callback stack.
func WaitBrowser(ctx context.Context) error {
	browser.Lock()
	b := browser.current
	if b == nil {
		browser.Unlock()
		return ErrDevice
	}
	a := b.start
	browser.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.done:
		return ErrDevice
	case <-a.ready:
		if currentContext() != b {
			return ErrDevice
		}
		return a.err
	}
}

// CloseBrowser releases the page's output after all players have stopped.
func CloseBrowser() {
	browser.Lock()
	defer browser.Unlock()
	closeBrowserLocked()
	releasePlaybackAudioSession()
}

func closeBrowserLocked() {
	if b := browser.current; b != nil {
		browser.current = nil
		b.active = nil
		b.wantPlay = false
		b.mediaGen++
		b.removeRecovery()
		pauseMediaSilently(b.audio)
		if b.audio.Truthy() {
			func() {
				defer func() { _ = recover() }()
				b.audio.Set("srcObject", js.Null())
			}()
		}
		close(b.done)
		if b.ac.Get("state").String() != "closed" {
			b.ac.Call("close")
		}
		mu.Lock()
		fixedMixRate = 0
		mu.Unlock()
	}
}

// BrowserSinkSupported reports capability, not permission to use a device.
// WebKit routes through a MediaStreamAudioDestinationNode + HTMLAudioElement
// sink where AudioContext.setSinkId would not steer output.
func BrowserSinkSupported() bool {
	if isCurrentWebKit() {
		return false
	}
	c := js.Global().Get("AudioContext")
	n := js.Global().Get("navigator")
	return c.Truthy() && c.Get("prototype").Get("setSinkId").Truthy() &&
		n.Truthy() && n.Get("mediaDevices").Truthy() && n.Get("mediaDevices").Get("enumerateDevices").Truthy()
}

func listDevices(ctx context.Context) (out []Device, err error) {
	defer browserError(&err)
	if !BrowserSinkSupported() {
		return nil, nil
	}
	items, err := await(ctx, js.Global().Get("navigator").Get("mediaDevices").Call("enumerateDevices"))
	if err != nil {
		return nil, err
	}
	for i := 0; i < items.Length(); i++ {
		d := items.Index(i)
		id, name := d.Get("deviceId").String(), d.Get("label").String()
		if d.Get("kind").String() == "audiooutput" && id != "" && id != "default" && name != "" {
			out = append(out, Device{ID: id, Name: name, Backend: "webaudio"})
		}
	}
	return out, nil
}

func restoreDeviceRate()   {}
func outputDevice() uint32 { return 0 }

func openDevice(ahead time.Duration, rate int) (device, int, error) {
	return openNamedDevice(route{}, ahead, rate)
}

func openDeviceChannels(ahead time.Duration, rate int, layout speakerLayout) (device, int, error) {
	return openNamedDeviceChannels(route{}, ahead, rate, layout)
}

func openNamedDeviceChannels(r route, ahead time.Duration, rate int, layout speakerLayout) (device, int, error) {
	if layout != stereoLayout {
		return nil, 0, errSpeakerLayout
	}
	return openNamedDevice(r, ahead, rate)
}

const browserFrames = 1024

type browserDevice struct {
	b                   *browserContext
	node, port          js.Value
	ack, failure        js.Func
	credit              chan int
	failed              chan struct{}
	rate                int
	targetDepth         int
	generation, pending int
	lastFade            time.Duration
}

func browserAheadDepth(ahead time.Duration, rate int) int {
	// The UI, decoder and mixer share one JS thread. Leave generous room during
	// background playback (400 ms), while keeping interactive spatial turns
	// crisp (~64 ms = 3x1024 chunks at 48 kHz, >42 ms floor before underrun).
	if ahead == LatencyPlayback.ahead() {
		ahead = 400 * time.Millisecond
	} else if ahead < 64*time.Millisecond {
		ahead = 64 * time.Millisecond
	}
	return max(2, (int(ahead*time.Duration(rate)/time.Second)+browserFrames-1)/browserFrames)
}

func openNamedDevice(r route, ahead time.Duration, rate int) (_ device, _ int, err error) {
	defer browserError(&err)
	if r.owner != nil {
		return nil, 0, ErrExclusive
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err = WaitBrowser(ctx); err != nil {
		return nil, 0, err
	}
	b := currentContext()
	if b == nil || rate != b.ac.Get("sampleRate").Int() {
		return nil, 0, ErrDevice
	}
	if r.id != "" && !BrowserSinkSupported() {
		return nil, 0, ErrDevice
	}
	if BrowserSinkSupported() && b.ac.Get("sinkId").String() != r.id {
		if _, err = await(ctx, b.ac.Call("setSinkId", r.id)); err != nil {
			return nil, 0, err
		}
	}
	node := js.Global().Get("AudioWorkletNode").New(b.ac, "amcore-stereo", map[string]any{
		"numberOfInputs": 0, "numberOfOutputs": 1, "outputChannelCount": []any{2},
	})
	maxDepth := browserAheadDepth(LatencyPlayback.ahead(), rate)
	targetDepth := browserAheadDepth(ahead, rate)
	d := &browserDevice{
		b:           b,
		node:        node,
		port:        node.Get("port"),
		credit:      make(chan int, max(maxDepth, targetDepth)),
		failed:      make(chan struct{}, 1),
		rate:        rate,
		targetDepth: targetDepth,
	}
	d.ack = js.FuncOf(func(_ js.Value, args []js.Value) any {
		g := args[0].Get("data").Int()
		if g == d.generation {
			select {
			case d.credit <- g:
			default:
			}
		}
		return nil
	})
	d.failure = js.FuncOf(func(js.Value, []js.Value) any {
		select {
		case d.failed <- struct{}{}:
		default:
		}
		return nil
	})
	connected := false
	defer func() {
		if !connected {
			d.close()
		}
	}()
	d.port.Set("onmessage", d.ack)
	node.Set("onprocessorerror", d.failure)
	if b.streamDest.Truthy() {
		// Connect exclusively to the MediaStream sink so WebKit never outputs
		// duplicate audio if direct AudioContext.destination also plays.
		node.Call("connect", b.streamDest)
	} else {
		node.Call("connect", b.ac.Get("destination"))
	}
	browser.Lock()
	if browser.current == b {
		b.active = d
		b.wantPlay = true
		b.mediaGen++
		if b.audio.Truthy() && b.audio.Get("paused").Bool() {
			playMediaSilently(b.audio)
		}
	}
	browser.Unlock()
	connected = true
	return d, browserFrames, nil
}

func (d *browserDevice) outputStatus() OutputStatus {
	return OutputStatus{Backend: "webaudio", Format: "float32"}
}

func (d *browserDevice) setLatency(l Latency) {
	depth := browserAheadDepth(l.ahead(), d.rate)
	d.targetDepth = min(depth, cap(d.credit))
}

func (d *browserDevice) setParked(paused bool) {
	browser.Lock()
	defer browser.Unlock()
	if browser.current != d.b || d.b.active != d {
		return
	}
	d.b.wantPlay = !paused
	d.b.mediaGen++
	if !d.b.audio.Truthy() {
		return
	}
	if !paused {
		if d.b.audio.Get("paused").Bool() {
			playMediaSilently(d.b.audio)
		}
		return
	}
	// Let the worklet's short pause fade-out (~10 ms) finish before pausing
	// the HTMLAudioElement so pause stays click-free without racing resume.
	fade := d.lastFade
	d.lastFade = 0
	if fade <= 0 {
		pauseMediaSilently(d.b.audio)
		return
	}
	gen := d.b.mediaGen
	b := d.b
	time.AfterFunc(fade, func() {
		browser.Lock()
		defer browser.Unlock()
		if browser.current == b && b.mediaGen == gen && !b.wantPlay {
			pauseMediaSilently(b.audio)
		}
	})
}

func (d *browserDevice) smoothClock() bool { return true }
func (d *browserDevice) holds() (int64, bool) {
	return int64(max(d.pending-len(d.credit), 0) * browserFrames), false
}

// nextWriteTime is used once for a live start. Measure before posting
// PCM, excluding credits already returned by the rendering thread.
func (d *browserDevice) nextWriteTime(_ []float32) (at time.Time, err error) {
	defer browserError(&err)
	now := time.Now()
	return now.Add(d.presentationDelay(js.Global().Get("performance").Call("now").Float())), nil
}

func (d *browserDevice) presentationDelay(performanceMS float64) time.Duration {
	held, _ := d.holds()
	queued := frames(held, d.rate)
	ac := d.b.ac
	if d.b.streamDest.Truthy() || ac.Get("state").String() != "running" {
		// WebKit plays through a separate media element. The context's
		// destination clock does not timestamp that sink.
		return queued
	}
	// Project the next render frame onto getOutputTimestamp's performance
	// clock. Both baseLatency and outputLatency are already in that mapping.
	if ac.Get("getOutputTimestamp").Type() == js.TypeFunction {
		stamp := ac.Call("getOutputTimestamp")
		if stamp.Truthy() {
			ctx, wall := stamp.Get("contextTime"), stamp.Get("performanceTime")
			if ctx.Type() == js.TypeNumber && wall.Type() == js.TypeNumber && wall.Float() > 0 && ctx.Float() > 0 {
				delay := ac.Get("currentTime").Float() - ctx.Float() + (wall.Float()-performanceMS)/1000
				if delay > 0 && delay <= latencyMost.Seconds() {
					return queued + time.Duration(math.Round(delay*float64(time.Second)))
				}
			}
		}
	}
	// Before the first timestamp or on engines without one, use only
	// latency estimates reported for the current destination.
	var delay float64
	for _, prop := range []string{"baseLatency", "outputLatency"} {
		if v := ac.Get(prop); v.Type() == js.TypeNumber && v.Float() > 0 && v.Float() <= latencyMost.Seconds() {
			delay += v.Float()
		}
	}
	return queued + time.Duration(math.Round(delay*float64(time.Second)))
}

func (d *browserDevice) write(samples []float32) (err error) {
	defer browserError(&err)
	// Drain naturally when targetDepth shrinks (e.g. entering interactive spatial
	// mode) so latency drops smoothly from 400 ms to ~85 ms with zero dropout.
	for d.pending >= d.targetDepth {
		select {
		case <-d.b.done:
			return ErrDevice
		case <-d.failed:
			return ErrDevice
		case <-flushWake:
			// This write still belongs to the generation being retired.
			return nil
		case <-time.After(2 * time.Second):
			return ErrDevice
		case <-d.credit:
			d.pending--
		}
	}
	// Wasm and Web Audio both use little-endian IEEE float32. Transfer
	// the JS copy, never a view onto the mixer's reusable Go buffer.
	buf := js.Global().Get("Uint8Array").New(len(samples) * 4)
	js.CopyBytesToJS(buf, unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(samples))), len(samples)*4))
	array := buf.Get("buffer")
	pcm := js.Global().Get("Float32Array").New(array)
	d.port.Call("postMessage", map[string]any{"generation": d.generation, "pcm": pcm}, []any{array})
	d.pending++
	return nil
}

func (d *browserDevice) flush() (_ time.Duration, err error) {
	defer browserError(&err)
	rate := int64(d.b.ac.Get("sampleRate").Int())
	held, _ := d.holds()
	fade := min(held, rate/100)
	d.generation++
	d.pending = 0
	for len(d.credit) > 0 {
		<-d.credit
	}
	d.port.Call("postMessage", map[string]any{"fadeFrames": int(fade)})
	faded := frames(fade, int(rate))
	d.lastFade = faded
	return faded, nil
}

func (d *browserDevice) close() {
	browser.Lock()
	if browser.current == d.b && d.b.active == d {
		d.b.active = nil
		d.b.wantPlay = false
		d.b.mediaGen++
		pauseMediaSilently(d.b.audio)
	}
	browser.Unlock()
	d.port.Set("onmessage", js.Null())
	d.node.Set("onprocessorerror", js.Null())
	d.port.Call("postMessage", "close")
	d.node.Call("disconnect")
	d.port.Call("close")
	d.ack.Release()
	d.failure.Release()
}
