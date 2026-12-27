//go:build js

package audio

import (
	"context"
	"errors"
	"syscall/js"
	"testing"
	"time"
)

// A 128-frame hardware packet can straddle a 50 ms fingerprint chunk.
// Verify that both the samples and the reported time exclude its tail.
func TestTimedMicPacketBoundary(t *testing.T) {
	t.Parallel()
	source := js.Global().Get("Function").New(`
 const start=performance.now()-240;
 return {
  start, closed:0,
  frame(i) {
   const owner=this;
   return {
     numberOfFrames:128, sampleRate:48000, numberOfChannels:1,
     timestamp:(start+i*128/48)*1000,
     copyTo(dst,opts) {
       if (opts.planeIndex!==0 || opts.format!=="f32-planar") throw Error("unexpected format")
       new Float32Array(dst.buffer).fill(i>=18 ? 0.25 : -0.25,0,128);
     },
     close() {owner.closed++}
   }
  }
 }`).Invoke()
	var m micFrames
	var chunks []CaptureChunk
	for i := 0; i < 38; i++ {
		c, err := m.appendFrame(source.Call("frame", i))
		if err != nil {
			t.Fatal(err)
		}
		if len(c.PCM) > 0 {
			chunks = append(chunks, c)
		}
	}
	if got := source.Get("closed").Int(); got != 38 {
		t.Fatalf("closed %d frames", got)
	}
	if len(chunks) != 2 || len(chunks[0].PCM) != 800 || len(chunks[1].PCM) != 800 || len(m.samples) != 64 {
		t.Fatalf("got %d chunks and %d samples left", len(chunks), len(m.samples))
	}
	if chunks[0].PCM[100] >= 0 || chunks[1].PCM[100] <= 0 {
		t.Fatal("lost or swapped audio")
	}
	if delta := chunks[1].End.Sub(chunks[0].End); delta < 49*time.Millisecond || delta > 51*time.Millisecond {
		t.Fatalf("time between chunks = %v", delta)
	}
	// A transient delay after startup must not abort capture. The third
	// chunk ends on a late packet, the fourth has a fresh timestamp again.
	for i := 38; i < 75; i++ {
		frame := source.Call("frame", i)
		if i == 56 {
			frame.Set("timestamp", frame.Get("timestamp").Float()-2e6)
		}
		c, err := m.appendFrame(frame)
		if err != nil {
			t.Fatal(err)
		}
		if len(c.PCM) > 0 {
			chunks = append(chunks, c)
		}
	}
	if len(chunks) != 4 || len(chunks[2].PCM) != 800 || !chunks[2].End.IsZero() || chunks[3].End.IsZero() || source.Get("closed").Int() != 75 {
		t.Fatal("a late microphone frame interrupted audio or prevented clock recovery")
	}
}

func TestTimedMicStopsPendingRead(t *testing.T) {
	t.Parallel()
	reader := js.Global().Get("Function").New(`return { read(){this.pending=true; return new Promise(()=>{})},cancel(){ this.stopped=true;return Promise.resolve() } }`).Invoke()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- readMicrophone(ctx, reader, func(CaptureChunk) { t.Error("unexpected chunk") }) }()
	deadline := time.After(time.Second)
	for !reader.Get("pending").Truthy() {
		select {
		case <-deadline:
			t.Fatal("read never started")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) || !reader.Get("stopped").Truthy() {
			t.Fatalf("reader not canceled, result %v", err)
		}
	case <-deadline:
		t.Fatal("stop blocked on read")
	}
}

// A processor may accept the track but report timestamps from a different
// epoch. Release its reader and use the existing pipeline on the same mic.
func TestTimedMicFallsBackToWebAudio(t *testing.T) {
	t.Run("running", func(t *testing.T) { testTimedMicFallback(t, false) })
	t.Run("interrupted", func(t *testing.T) { testTimedMicFallback(t, true) })
}

func testTimedMicFallback(t *testing.T, interrupt bool) {
	t.Helper()
	ctrl := installMockCaptureEnv(t, `
const nav = Object.getOwnPropertyDescriptor(globalThis,"navigator");
const oldAC=globalThis.AudioContext, oldProcessor=globalThis.MediaStreamTrackProcessor;
const track={stop(){state.stopped++}};
const stream={getAudioTracks(){return [track]},getTracks(){return [track]}};
let node;
const state={stopped:0,canceled:0,closed:0,send(){node.onaudioprocess({inputBuffer:{getChannelData(){return new Float32Array(480)}}})},
 restore(){
  if(nav) Object.defineProperty(globalThis,"navigator",nav); else delete globalThis.navigator;
  globalThis.AudioContext=oldAC; globalThis.MediaStreamTrackProcessor=oldProcessor;
 }};
Object.defineProperty(globalThis,"navigator",{configurable:true,value:{mediaDevices:{getUserMedia:async()=>stream}}});
globalThis.MediaStreamTrackProcessor=class {
 constructor(){this.readable={getReader:()=>({
  read:async()=>({done:false,value:{numberOfFrames:128,numberOfChannels:1,sampleRate:48000,timestamp:1e15,close(){state.closed++}}}),
  cancel:async()=>{state.canceled++; if (state.interrupt) state.context.state="interrupted"}
 })}}
};
globalThis.AudioContext=class {
 constructor(){state.context=this;this.state="running";this.sampleRate=48000;this.destination={}}
 createMediaStreamSource(){return {connect(){},disconnect(){}}}
 createGain(){return {gain:{},connect(){},disconnect(){}}}
 createScriptProcessor(){return node={connect(){},disconnect(){}}}
 close(){this.state="closed"}
};
return state;`)
	ctrl.Set("interrupt", interrupt)
	ready := make(chan struct{}, 1)
	failed := make(chan error, 1)
	chunks := make(chan CaptureChunk, 1)
	stop, err := StartCapture(CaptureOptions{
		Source:       CaptureMic,
		OnStarted:    func(func()) { ready <- struct{}{} },
		OnTimedChunk: func(c CaptureChunk) { chunks <- c },
		OnError:      func(err error) { failed <- err },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	select {
	case err := <-failed:
		if !interrupt || err == nil || ctrl.Get("stopped").Int() != 1 || ctrl.Get("context").Get("state").String() != "closed" {
			t.Fatalf("unexpected fallback failure or microphone still open: %v", err)
		}
		return
	case <-ready:
		if interrupt {
			t.Fatal("started with an interrupted context")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no Web Audio fallback")
	}
	ctrl.Call("send")
	select {
	case c := <-chunks:
		if len(c.PCM) != 160 || !c.End.IsZero() {
			t.Fatalf("unexpected fallback chunk: %d samples, end %v", len(c.PCM), c.End)
		}
	case <-time.After(time.Second):
		t.Fatal("fallback produced no data")
	}
	stop()
	for _, k := range []string{"stopped", "closed", "canceled"} {
		if ctrl.Get(k).Int() != 1 {
			t.Errorf("%s = %d", k, ctrl.Get(k).Int())
		}
	}
}
