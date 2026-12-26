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

	var startedCalls atomic.Int32
	done := make(chan struct{})
	var stop func()
	var err error
	stop, err = StartCapture(CaptureOptions{
		Source: CaptureSystem,
		OnStarted: func() {
			startedCalls.Add(1)
			stop()
			close(done)
		},
	})
	if err != nil {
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
			OnStarted: func() {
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
			OnStarted: func() { startedCalls.Add(1) },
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
			OnStarted: func() { startedCalls.Add(1) },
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
