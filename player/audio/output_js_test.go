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
