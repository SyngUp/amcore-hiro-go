//go:build js

package audio

import (
	"sync/atomic"
	"syscall/js"
	"testing"
	"time"
)

// installMockCaptureEnv installs a minimal Web Audio / MediaDevices harness on
// globalThis for Node+WASM verification of capture_js.go (R4 & R5) and returns
// a restore closure plus a controller object.
func installMockCaptureEnv(t *testing.T, script string) js.Value {
	t.Helper()
	install := js.Global().Get("Function").New(script)
	ctrl := install.Invoke()
	t.Cleanup(func() {
		if restore := ctrl.Get("restore"); restore.Type() == js.TypeFunction {
			restore.Invoke()
		}
	})
	return ctrl
}

// Regression test for R4: pre-queued MessageChannel messages must never cause
// "call to released function" when OnStarted immediately calls stop().
func TestCaptureJSMessageChannelStopInsideOnStarted(t *testing.T) {
	if js.Global().Get("MessageChannel").IsUndefined() {
		t.Skip("MessageChannel unavailable")
	}

	ctrl := installMockCaptureEnv(t, `
const origNavigator = Object.getOwnPropertyDescriptor(globalThis, 'navigator');
const origAC = globalThis.AudioContext;
const origAWN = globalThis.AudioWorkletNode;
const origURL = globalThis.URL;
const origBlob = globalThis.Blob;

const state = {
  portClosed: false,
  onmessageCleared: false,
  disconnected: false,
  tracksStopped: 0,
  unhandledErrors: [],
};

const origConsoleError = console.error;
console.error = (...args) => {
  const msg = args.map(String).join(' ');
  state.unhandledErrors.push(msg);
  origConsoleError(...args);
};

const fakeTrack = {
  stop() { state.tracksStopped++; },
  addEventListener() {},
  removeEventListener() {},
};
const fakeStream = {
  getTracks() { return [fakeTrack]; },
  getVideoTracks() { return []; },
  getAudioTracks() { return [fakeTrack]; },
  removeTrack() {},
};

let resolveStream;
Object.defineProperty(globalThis, 'navigator', {
  configurable: true,
  value: {
    userAgent: 'Chrome/130',
    mediaDevices: {
      getDisplayMedia() {
        return new Promise((res) => { resolveStream = res; });
      },
    },
  },
});

globalThis.Blob = class FakeBlob { constructor(parts, opts) { this.parts = parts; this.opts = opts; } };
globalThis.URL = {
  createObjectURL() { return 'blob:fake-worklet'; },
  revokeObjectURL() {},
};

globalThis.AudioContext = class FakeAudioContext {
  constructor() {
    this.state = 'running';
    this.sampleRate = 48000;
    this.destination = {};
    this.audioWorklet = {
      addModule() { return Promise.resolve(); },
    };
  }
  createMediaStreamSource() { return { connect() {}, disconnect() {} }; }
  createGain() { return { gain: { value: 1 }, connect() {}, disconnect() {} }; }
  close() { this.state = 'closed'; return Promise.resolve(); }
};

globalThis.AudioWorkletNode = class FakeAudioWorkletNode {
  constructor() {
    const ch = new MessageChannel();
    const rawPort = ch.port1;
    this._peer = ch.port2;
    const origClose = rawPort.close.bind(rawPort);
    this.port = {
      set onmessage(fn) {
        if (fn === null) state.onmessageCleared = true;
        rawPort.onmessage = fn;
      },
      get onmessage() { return rawPort.onmessage; },
      close() {
        state.portClosed = true;
        origClose();
        ch.port2.close();
      },
    };
    // Pre-queue a Float32Array message before OnStarted runs so it sits in the
    // real Node MessageChannel queue when OnStarted calls stop().
    ch.port2.postMessage(new Float32Array(2048));
  }
  connect() {}
  disconnect() { state.disconnected = true; }
};

return {
  state,
  resolveStream() { resolveStream(fakeStream); },
  restore() {
    console.error = origConsoleError;
    if (origNavigator) Object.defineProperty(globalThis, 'navigator', origNavigator);
    else delete globalThis.navigator;
    globalThis.AudioContext = origAC;
    globalThis.AudioWorkletNode = origAWN;
    globalThis.URL = origURL;
    globalThis.Blob = origBlob;
  },
};
`)

	beforeFuncs := activeCaptureJSFuncs.Load()
	var startedCalls atomic.Int32
	done := make(chan struct{})
	stop, err := StartCapture(CaptureOptions{
		Source: CaptureSystem,
		OnStarted: func(cbStop func()) {
			startedCalls.Add(1)
			if cbStop == nil {
				t.Error("OnStarted received nil stop")
			} else {
				cbStop()
			}
			close(done)
		},
	})
	if err != nil || stop == nil {
		t.Fatalf("StartCapture failed: %v", err)
	}
	if startedCalls.Load() != 0 {
		t.Fatal("OnStarted fired synchronously before getDisplayMedia resolved")
	}

	ctrl.Call("resolveStream")
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("OnStarted never fired")
	}

	// Let queued MessagePort tasks and deferred setTimeout release callbacks flush.
	time.Sleep(50 * time.Millisecond)

	st := ctrl.Get("state")
	if !st.Get("onmessageCleared").Bool() {
		t.Fatal("port.onmessage was not cleared to null on stop()")
	}
	if !st.Get("portClosed").Bool() {
		t.Fatal("port.close() was not called on stop()")
	}
	if !st.Get("disconnected").Bool() {
		t.Fatal("workletNode.disconnect() was not called on stop()")
	}
	errs := st.Get("unhandledErrors")
	for i := range errs.Length() {
		t.Fatalf("unexpected console error (released callback?): %s", errs.Index(i).String())
	}
	if leaked := activeCaptureJSFuncs.Load() - beforeFuncs; leaked != 0 {
		t.Fatalf("leaked %d js.Func callbacks after stop", leaked)
	}
}

// Regression test for R5: suspended AudioContext must wait for resume() to
// resolve into "running" before firing OnStarted, and must not fire OnStarted
// when resume() stays pending, rejects, or stop() is called during resume.
func TestCaptureJSWaitsForAudioContextResume(t *testing.T) {
	t.Run("pending resume never fires OnStarted until running", func(t *testing.T) {
		ctrl := installMockCaptureEnv(t, `
const origNavigator = Object.getOwnPropertyDescriptor(globalThis, 'navigator');
const origAC = globalThis.AudioContext;
const origAWN = globalThis.AudioWorkletNode;
const origURL = globalThis.URL;
const origBlob = globalThis.Blob;

let resolveResume;
let ctxInstance;
const fakeTrack = { stop() {}, addEventListener() {}, removeEventListener() {} };
const fakeStream = {
  getTracks() { return [fakeTrack]; },
  getVideoTracks() { return []; },
  getAudioTracks() { return [fakeTrack]; },
  removeTrack() {},
};

Object.defineProperty(globalThis, 'navigator', {
  configurable: true,
  value: {
    userAgent: 'Chrome/130',
    mediaDevices: {
      getDisplayMedia() { return Promise.resolve(fakeStream); },
    },
  },
});
globalThis.Blob = class FakeBlob {};
globalThis.URL = { createObjectURL() { return 'blob:fake'; }, revokeObjectURL() {} };
globalThis.AudioWorkletNode = undefined;
globalThis.AudioContext = class FakeAudioContext {
  constructor() {
    ctxInstance = this;
    this.state = 'suspended';
    this.sampleRate = 48000;
    this.destination = {};
  }
  resume() {
    return new Promise((res) => {
      resolveResume = () => {
        this.state = 'running';
        res();
      };
    });
  }
  createMediaStreamSource() { return { connect() {}, disconnect() {} }; }
  createGain() { return { gain: { value: 1 }, connect() {}, disconnect() {} }; }
  createScriptProcessor() { return { connect() {}, disconnect() {}, onaudioprocess: null }; }
  close() { this.state = 'closed'; return Promise.resolve(); }
};

return {
  resolveResume() { resolveResume(); },
  hasResume() { return typeof resolveResume === 'function'; },
  restore() {
    if (origNavigator) Object.defineProperty(globalThis, 'navigator', origNavigator);
    else delete globalThis.navigator;
    globalThis.AudioContext = origAC;
    globalThis.AudioWorkletNode = origAWN;
    globalThis.URL = origURL;
    globalThis.Blob = origBlob;
  },
};
`)

		var startedCalls atomic.Int32
		startedCh := make(chan struct{}, 1)
		stop, err := StartCapture(CaptureOptions{
			Source: CaptureSystem,
			OnStarted: func(func()) {
				startedCalls.Add(1)
				startedCh <- struct{}{}
			},
		})
		if err != nil {
			t.Fatalf("StartCapture failed: %v", err)
		}
		defer stop()

		// Wait several ticks while resume() stays pending.
		time.Sleep(40 * time.Millisecond)
		if !ctrl.Call("hasResume").Bool() {
			t.Fatal("expected AudioContext.resume() to be called")
		}
		if startedCalls.Load() != 0 {
			t.Fatal("OnStarted fired while AudioContext.resume() was still pending")
		}

		// Now resolve resume() -> state becomes "running" -> OnStarted must fire once.
		ctrl.Call("resolveResume")
		select {
		case <-startedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("OnStarted never fired after AudioContext.resume() resolved")
		}
		if startedCalls.Load() != 1 {
			t.Fatalf("OnStarted calls = %d, want 1", startedCalls.Load())
		}
	})

	t.Run("rejected resume fires OnError and never OnStarted", func(t *testing.T) {
		installMockCaptureEnv(t, `
const origNavigator = Object.getOwnPropertyDescriptor(globalThis, 'navigator');
const origAC = globalThis.AudioContext;
const origAWN = globalThis.AudioWorkletNode;

const fakeTrack = { stop() {}, addEventListener() {}, removeEventListener() {} };
const fakeStream = {
  getTracks() { return [fakeTrack]; },
  getVideoTracks() { return []; },
  getAudioTracks() { return [fakeTrack]; },
  removeTrack() {},
};

Object.defineProperty(globalThis, 'navigator', {
  configurable: true,
  value: {
    userAgent: 'Chrome/130',
    mediaDevices: {
      getDisplayMedia() { return Promise.resolve(fakeStream); },
    },
  },
});
globalThis.AudioWorkletNode = undefined;
globalThis.AudioContext = class FakeAudioContext {
  constructor() {
    this.state = 'suspended';
    this.sampleRate = 48000;
    this.destination = {};
  }
  resume() { return Promise.reject(new Error('autoplay blocked')); }
  createMediaStreamSource() { return { connect() {}, disconnect() {} }; }
  createGain() { return { gain: { value: 1 }, connect() {}, disconnect() {} }; }
  close() { this.state = 'closed'; return Promise.resolve(); }
};

return {
  restore() {
    if (origNavigator) Object.defineProperty(globalThis, 'navigator', origNavigator);
    else delete globalThis.navigator;
    globalThis.AudioContext = origAC;
    globalThis.AudioWorkletNode = origAWN;
  },
};
`)

		var startedCalls atomic.Int32
		errCh := make(chan error, 1)
		stop, err := StartCapture(CaptureOptions{
			Source:    CaptureSystem,
			OnStarted: func(func()) { startedCalls.Add(1) },
			OnError:   func(e error) { errCh <- e },
		})
		if err != nil {
			t.Fatalf("StartCapture failed: %v", err)
		}
		defer stop()

		select {
		case gotErr := <-errCh:
			if gotErr == nil {
				t.Fatal("OnError received nil error")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("OnError never fired after AudioContext.resume() rejected")
		}
		if startedCalls.Load() != 0 {
			t.Fatalf("OnStarted calls = %d after resume reject, want 0", startedCalls.Load())
		}
	})

	t.Run("stop during pending resume suppresses OnStarted and OnError", func(t *testing.T) {
		ctrl := installMockCaptureEnv(t, `
const origNavigator = Object.getOwnPropertyDescriptor(globalThis, 'navigator');
const origAC = globalThis.AudioContext;
const origAWN = globalThis.AudioWorkletNode;

let resolveResume;
const fakeTrack = { stop() {}, addEventListener() {}, removeEventListener() {} };
const fakeStream = {
  getTracks() { return [fakeTrack]; },
  getVideoTracks() { return []; },
  getAudioTracks() { return [fakeTrack]; },
  removeTrack() {},
};

Object.defineProperty(globalThis, 'navigator', {
  configurable: true,
  value: {
    userAgent: 'Chrome/130',
    mediaDevices: {
      getDisplayMedia() { return Promise.resolve(fakeStream); },
    },
  },
});
globalThis.AudioWorkletNode = undefined;
globalThis.AudioContext = class FakeAudioContext {
  constructor() {
    this.state = 'suspended';
    this.sampleRate = 48000;
    this.destination = {};
  }
  resume() {
    return new Promise((res) => {
      resolveResume = () => {
        this.state = 'running';
        res();
      };
    });
  }
  createMediaStreamSource() { return { connect() {}, disconnect() {} }; }
  createGain() { return { gain: { value: 1 }, connect() {}, disconnect() {} }; }
  createScriptProcessor() { return { connect() {}, disconnect() {}, onaudioprocess: null }; }
  close() { this.state = 'closed'; return Promise.resolve(); }
};

return {
  resolveResume() { resolveResume(); },
  restore() {
    if (origNavigator) Object.defineProperty(globalThis, 'navigator', origNavigator);
    else delete globalThis.navigator;
    globalThis.AudioContext = origAC;
    globalThis.AudioWorkletNode = origAWN;
  },
};
`)

		var startedCalls, errCalls atomic.Int32
		stop, err := StartCapture(CaptureOptions{
			Source:    CaptureSystem,
			OnStarted: func(func()) { startedCalls.Add(1) },
			OnError:   func(error) { errCalls.Add(1) },
		})
		if err != nil {
			t.Fatalf("StartCapture failed: %v", err)
		}
		time.Sleep(30 * time.Millisecond)
		stop()
		ctrl.Call("resolveResume")
		time.Sleep(40 * time.Millisecond)

		if startedCalls.Load() != 0 {
			t.Fatalf("OnStarted called %d times after stop during resume, want 0", startedCalls.Load())
		}
		if errCalls.Load() != 0 {
			t.Fatalf("OnError called %d times after stop during resume, want 0", errCalls.Load())
		}
	})
}

// Regression test for R5: permanently pending resume(), getDisplayMedia(), and
// addModule() Promises must release all js.Func callbacks via Promise.race with
// abortPromise when stop() is called, leaving 0 leaked callbacks across repeated
// start/stop cycles and 0 errors if the original Promise later settles.
func TestCaptureJSPendingPromisesZeroFuncLeaks(t *testing.T) {
	t.Run("permanently pending resume 5 cycles leaks zero js.Func", func(t *testing.T) {
		ctrl := installMockCaptureEnv(t, `
const origNavigator = Object.getOwnPropertyDescriptor(globalThis, 'navigator');
const origAC = globalThis.AudioContext;
const origAWN = globalThis.AudioWorkletNode;
const origConsoleError = console.error;
const state = { errors: [], resumeCalls: 0, resolvers: [], rejecters: [] };
console.error = (...args) => {
  state.errors.push(args.map(String).join(' '));
  origConsoleError(...args);
};

const fakeTrack = { stop() {}, addEventListener() {}, removeEventListener() {} };
const fakeStream = {
  getTracks() { return [fakeTrack]; },
  getVideoTracks() { return []; },
  getAudioTracks() { return [fakeTrack]; },
  removeTrack() {},
};

Object.defineProperty(globalThis, 'navigator', {
  configurable: true,
  value: {
    userAgent: 'Chrome/130',
    mediaDevices: {
      getDisplayMedia() { return Promise.resolve(fakeStream); },
    },
  },
});
globalThis.AudioWorkletNode = undefined;
globalThis.AudioContext = class FakeAudioContext {
  constructor() {
    this.state = 'suspended';
    this.sampleRate = 48000;
    this.destination = {};
  }
  resume() {
    state.resumeCalls++;
    return new Promise((res, rej) => {
      state.resolvers.push(() => { this.state = 'running'; res(); });
      state.rejecters.push((e) => { rej(e); });
    });
  }
  createMediaStreamSource() { return { connect() {}, disconnect() {} }; }
  createGain() { return { gain: { value: 1 }, connect() {}, disconnect() {} }; }
  createScriptProcessor() { return { connect() {}, disconnect() {}, onaudioprocess: null }; }
  close() { this.state = 'closed'; return Promise.resolve(); }
};

return {
  state,
  settleLate() {
    if (state.resolvers[0]) state.resolvers[0]();
    if (state.rejecters[1]) state.rejecters[1](new Error('late reject'));
  },
  restore() {
    console.error = origConsoleError;
    if (origNavigator) Object.defineProperty(globalThis, 'navigator', origNavigator);
    else delete globalThis.navigator;
    globalThis.AudioContext = origAC;
    globalThis.AudioWorkletNode = origAWN;
  },
};
`)

		before := activeCaptureJSFuncs.Load()
		var startedCalls, errCalls atomic.Int32
		for i := range 5 {
			stop, err := StartCapture(CaptureOptions{
				Source:    CaptureSystem,
				OnStarted: func(func()) { startedCalls.Add(1) },
				OnError:   func(error) { errCalls.Add(1) },
			})
			if err != nil {
				t.Fatalf("cycle %d: StartCapture failed: %v", i, err)
			}
			// Let getDisplayMedia resolve so resume() is called and stays pending.
			time.Sleep(15 * time.Millisecond)
			stop()
			// Drain microtasks and deferred setTimeout release callbacks.
			time.Sleep(25 * time.Millisecond)
			if leaked := activeCaptureJSFuncs.Load() - before; leaked != 0 {
				t.Fatalf("cycle %d: leaked %d js.Func callbacks after stop()", i, leaked)
			}
		}

		// Late resolve + late reject on original resume Promises must not invoke
		// any released js.Func or trigger callbacks/errors.
		ctrl.Call("settleLate")
		time.Sleep(25 * time.Millisecond)

		if got := ctrl.Get("state").Get("resumeCalls").Int(); got != 5 {
			t.Fatalf("resume() calls = %d, want 5", got)
		}
		if startedCalls.Load() != 0 || errCalls.Load() != 0 {
			t.Fatalf("unexpected callbacks: started=%d err=%d", startedCalls.Load(), errCalls.Load())
		}
		if leaked := activeCaptureJSFuncs.Load() - before; leaked != 0 {
			t.Fatalf("leaked %d js.Func callbacks after late settle", leaked)
		}
		errs := ctrl.Get("state").Get("errors")
		for i := range errs.Length() {
			t.Fatalf("unexpected console error: %s", errs.Index(i).String())
		}
	})

	t.Run("permanently pending getUserMedia and addModule 5 cycles leak zero js.Func", func(t *testing.T) {
		// 1. Permanently pending getUserMedia.
		installMockCaptureEnv(t, `
const origNavigator = Object.getOwnPropertyDescriptor(globalThis, 'navigator');
const origAC = globalThis.AudioContext;
Object.defineProperty(globalThis, 'navigator', {
  configurable: true,
  value: {
    userAgent: 'Chrome/130',
    mediaDevices: {
      getUserMedia() { return new Promise(() => {}); },
    },
  },
});
globalThis.AudioContext = class FakeAudioContext {};
return {
  restore() {
    if (origNavigator) Object.defineProperty(globalThis, 'navigator', origNavigator);
    else delete globalThis.navigator;
    globalThis.AudioContext = origAC;
  },
};
`)
		before := activeCaptureJSFuncs.Load()
		for i := range 5 {
			stop, err := StartCapture(CaptureOptions{Source: CaptureMic})
			if err != nil {
				t.Fatalf("getUserMedia cycle %d: %v", i, err)
			}
			stop()
			time.Sleep(20 * time.Millisecond)
			if leaked := activeCaptureJSFuncs.Load() - before; leaked != 0 {
				t.Fatalf("getUserMedia cycle %d: leaked %d js.Func callbacks", i, leaked)
			}
		}

		// 2. Permanently pending audioWorklet.addModule.
		installMockCaptureEnv(t, `
const origNavigator = Object.getOwnPropertyDescriptor(globalThis, 'navigator');
const origAC = globalThis.AudioContext;
const origAWN = globalThis.AudioWorkletNode;
const origURL = globalThis.URL;
const origBlob = globalThis.Blob;

const fakeTrack = { stop() {}, addEventListener() {}, removeEventListener() {} };
const fakeStream = {
  getTracks() { return [fakeTrack]; },
  getVideoTracks() { return []; },
  getAudioTracks() { return [fakeTrack]; },
  removeTrack() {},
};
Object.defineProperty(globalThis, 'navigator', {
  configurable: true,
  value: {
    userAgent: 'Chrome/130',
    mediaDevices: {
      getDisplayMedia() { return Promise.resolve(fakeStream); },
    },
  },
});
globalThis.Blob = class FakeBlob {};
globalThis.URL = { createObjectURL() { return 'blob:fake'; }, revokeObjectURL() {} };
globalThis.AudioWorkletNode = class FakeAWN {};
globalThis.AudioContext = class FakeAudioContext {
  constructor() {
    this.state = 'running';
    this.sampleRate = 48000;
    this.destination = {};
    this.audioWorklet = {
      addModule() { return new Promise(() => {}); },
    };
  }
  createMediaStreamSource() { return { connect() {}, disconnect() {} }; }
  createGain() { return { gain: { value: 1 }, connect() {}, disconnect() {} }; }
  close() { this.state = 'closed'; return Promise.resolve(); }
};
return {
  restore() {
    if (origNavigator) Object.defineProperty(globalThis, 'navigator', origNavigator);
    else delete globalThis.navigator;
    globalThis.AudioContext = origAC;
    globalThis.AudioWorkletNode = origAWN;
    globalThis.URL = origURL;
    globalThis.Blob = origBlob;
  },
};
`)
		before = activeCaptureJSFuncs.Load()
		for i := range 5 {
			stop, err := StartCapture(CaptureOptions{Source: CaptureSystem})
			if err != nil {
				t.Fatalf("addModule cycle %d: %v", i, err)
			}
			time.Sleep(15 * time.Millisecond)
			stop()
			time.Sleep(25 * time.Millisecond)
			if leaked := activeCaptureJSFuncs.Load() - before; leaked != 0 {
				t.Fatalf("addModule cycle %d: leaked %d js.Func callbacks", i, leaked)
			}
		}
	})
}

// Regression test for late-approved getUserMedia/getDisplayMedia MediaStreams:
// calling stop() while the browser permission dialog is pending must still stop
// 3/3 tracks when the user approves afterward, restore playback audioSession on
// mic capture, handle late rejection with 0 unhandled rejections, and keep
// per-session js.Func growth strictly at 0.
func TestCaptureJSLateApprovedMediaStreamStopsAllTracksWithZeroLeak(t *testing.T) {
	for _, tc := range []struct {
		name      string
		source    CaptureSource
		method    string
		checkSess bool
	}{
		{name: "getDisplayMedia system", source: CaptureSystem, method: "getDisplayMedia", checkSess: false},
		{name: "getUserMedia mic", source: CaptureMic, method: "getUserMedia", checkSess: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := installMockCaptureEnv(t, `
const origNavigator = Object.getOwnPropertyDescriptor(globalThis, 'navigator');
const origAC = globalThis.AudioContext;
const origConsoleError = console.error;
const state = {
  errors: [],
  unhandledRejections: [],
  stoppedTracks: [0, 0, 0],
  audioSession: { type: 'playback' },
  resolvers: [],
  rejecters: [],
};
console.error = (...args) => {
  state.errors.push(args.map(String).join(' '));
  origConsoleError(...args);
};
const onUnhandled = (reason) => {
  state.unhandledRejections.push(String(reason));
};
if (typeof process !== 'undefined' && process.on) {
  process.on('unhandledRejection', onUnhandled);
}

const makeStream = () => ({
  getTracks() {
    return [
      { stop() { state.stoppedTracks[0]++; } },
      { stop() { state.stoppedTracks[1]++; } },
      { stop() { state.stoppedTracks[2]++; } },
    ];
  },
});

const pendingPrompt = () => new Promise((res, rej) => {
  state.resolvers.push(() => res(makeStream()));
  state.rejecters.push((err) => rej(err));
});

Object.defineProperty(globalThis, 'navigator', {
  configurable: true,
  value: {
    userAgent: 'Chrome/130',
    audioSession: state.audioSession,
    mediaDevices: {
      getDisplayMedia: pendingPrompt,
      getUserMedia: pendingPrompt,
    },
  },
});
globalThis.AudioContext = class FakeAudioContext {};

return {
  state,
  approve(idx) { state.resolvers[idx](); },
  reject(idx) { state.rejecters[idx](new Error('late permission denied')); },
  simulateBrowserMicCategory() { state.audioSession.type = 'play-and-record'; },
  restore() {
    if (typeof process !== 'undefined' && process.off) {
      process.off('unhandledRejection', onUnhandled);
    }
    console.error = origConsoleError;
    if (origNavigator) Object.defineProperty(globalThis, 'navigator', origNavigator);
    else delete globalThis.navigator;
    globalThis.AudioContext = origAC;
  },
};
`)

			if tc.checkSess {
				// Pretend playback owns the browser audio session so late mic
				// stream cleanup must restore "playback" after browser flip.
				configureAudioSession()
				t.Cleanup(releasePlaybackAudioSession)
			}

			before := activeCaptureJSFuncs.Load()
			var startedCalls, errCalls atomic.Int32

			// Cycle 0: stop() while pending -> verify 0 js.Func leak -> late approve with 3 tracks.
			stop0, err := StartCapture(CaptureOptions{
				Source:    tc.source,
				OnStarted: func(func()) { startedCalls.Add(1) },
				OnError:   func(error) { errCalls.Add(1) },
			})
			if err != nil {
				t.Fatalf("StartCapture(0) failed: %v", err)
			}
			stop0()
			time.Sleep(25 * time.Millisecond)
			if leaked := activeCaptureJSFuncs.Load() - before; leaked != 0 {
				t.Fatalf("after stop() while pending: leaked %d js.Func callbacks", leaked)
			}

			if tc.checkSess {
				// Simulate Safari/browser switching category when user grants mic late.
				ctrl.Call("simulateBrowserMicCategory")
			}
			ctrl.Call("approve", 0)
			time.Sleep(30 * time.Millisecond)

			st := ctrl.Get("state")
			stoppedTracks := st.Get("stoppedTracks")
			for i := range 3 {
				if got := stoppedTracks.Index(i).Int(); got != 1 {
					t.Fatalf("late track %d stop count = %d, want 1 (all 3/3 tracks must stop)", i, got)
				}
			}
			if tc.checkSess {
				if got := st.Get("audioSession").Get("type").String(); got != "playback" {
					t.Fatalf("audioSession.type after late mic stop = %q, want playback", got)
				}
			}

			// Cycle 1: stop() while pending -> late reject -> 0 unhandled rejections, 0 leaks.
			stop1, err := StartCapture(CaptureOptions{
				Source:    tc.source,
				OnStarted: func(func()) { startedCalls.Add(1) },
				OnError:   func(error) { errCalls.Add(1) },
			})
			if err != nil {
				t.Fatalf("StartCapture(1) failed: %v", err)
			}
			stop1()
			time.Sleep(25 * time.Millisecond)
			ctrl.Call("reject", 1)
			time.Sleep(30 * time.Millisecond)

			if leaked := activeCaptureJSFuncs.Load() - before; leaked != 0 {
				t.Fatalf("after late reject: leaked %d js.Func callbacks", leaked)
			}
			if startedCalls.Load() != 0 || errCalls.Load() != 0 {
				t.Fatalf("unexpected callbacks after stop: started=%d err=%d", startedCalls.Load(), errCalls.Load())
			}
			errs := st.Get("errors")
			for i := range errs.Length() {
				t.Fatalf("unexpected console error: %s", errs.Index(i).String())
			}
			unhandled := st.Get("unhandledRejections")
			for i := range unhandled.Length() {
				t.Fatalf("unexpected unhandledRejection: %s", unhandled.Index(i).String())
			}
		})
	}
}
