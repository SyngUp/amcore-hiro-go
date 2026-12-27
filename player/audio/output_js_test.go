package audio

import (
	"context"
	"errors"
	"syscall/js"
	"testing"
	"time"
)

// Run the Go Wasm test binary in a browser from a click handler. Capture
// real samples from the worklet, not just the mixer's idea of the position.
func TestBrowserOutput(t *testing.T) {
	if !js.Global().Get("document").Truthy() {
		t.Skip("requires a browser")
	}
	if err := UnlockBrowser(""); err != nil {
		t.Fatal(err)
	}
	defer CloseBrowser()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := WaitBrowser(ctx); err != nil {
		t.Fatal(err)
	}
	b := currentContext()
	rate, layout, _ := outputFormat()
	if rate != b.ac.Get("sampleRate").Int() || layout != stereoLayout {
		t.Fatal("wrong context format")
	}
	dev, n, err := openDevice(50*time.Millisecond, rate)
	if err != nil {
		t.Fatal(err)
	}
	defer dev.close()
	d := dev.(*browserDevice)
	// Monitor without sending the synthetic signal to the speakers.
	d.node.Call("disconnect")
	analyser := b.ac.Call("createAnalyser")
	mute := b.ac.Call("createGain")
	mute.Get("gain").Set("value", 0)
	d.node.Call("connect", analyser)
	analyser.Call("connect", mute)
	mute.Call("connect", b.ac.Get("destination"))
	samples := make([]float32, n*2)
	for i := range samples {
		samples[i] = 0.25
	}
	// Saturate the bounded port, flush while work is pending, then refill.
	for range cap(d.credit) {
		if err := d.write(samples); err != nil {
			t.Fatal(err)
		}
	}
	if fade, err := d.flush(); err != nil || fade <= 0 || fade > 10*time.Millisecond {
		t.Fatalf("pause ramp: %v, %v", fade, err)
	}
	if frames, _ := d.holds(); frames != 0 {
		t.Fatal("stale audio retained after flush")
	}
	for range cap(d.credit) + 4 {
		if err := d.write(samples); err != nil {
			t.Fatal(err)
		}
	}
	buf := js.Global().Get("Float32Array").New(analyser.Get("fftSize"))
	analyser.Call("getFloatTimeDomainData", buf)
	if js.Global().Get("Math").Get("max").Call("apply", js.Null(), buf).Float() < .2 {
		t.Fatal("worklet consumed buffers but emitted silence")
	}
}

func TestBrowserWaitCanceled(t *testing.T) {
	// A canceled request must not keep the JS event loop or its waiter alive.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p := js.Global().Get("Promise").Call("race", []any{})
	if _, err := await(ctx, p); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// Map the next context frame into performance time. A clock reading
// already includes the sink delay, even when the browser also reports it.
func TestBrowserLivePresentation(t *testing.T) {
	ac := js.ValueOf(map[string]any{"state": "running", "currentTime": 2.5, "baseLatency": 0.006, "outputLatency": 0.024})
	d := &browserDevice{b: &browserContext{ac: ac}, rate: 48000, credit: make(chan int, 3)}
	stamp := js.FuncOf(func(js.Value, []js.Value) any { return map[string]any{"contextTime": 2.45, "performanceTime": 990} })
	defer stamp.Release()
	ac.Set("getOutputTimestamp", stamp)
	if got := d.presentationDelay(1000); got != 40*time.Millisecond {
		t.Fatalf("clock delay = %v, want 40ms", got)
	}
	d.pending = 3
	d.credit <- 0
	if got, want := d.presentationDelay(1000), 40*time.Millisecond+frames(2*browserFrames, d.rate); got != want {
		t.Fatalf("queued delay = %v, want %v", got, want)
	}
	d.pending = 0
	<-d.credit
	if got := d.presentationDelay(2000); got != 30*time.Millisecond {
		t.Fatalf("stale timestamp fallback = %s", got)
	}
	ac.Delete("getOutputTimestamp")
	if got := d.presentationDelay(1000); got != 30*time.Millisecond {
		t.Fatalf("latency fallback = %s", got)
	}
	d.b.streamDest = js.ValueOf(map[string]any{})
	if got := d.presentationDelay(1000); got != 0 {
		t.Fatalf("applied direct sink delay to media element: %v", got)
	}
}
