package audio

import (
	"errors"
	"math"
	"sync"
	"testing"
	"time"
)

func setupChannels(t *testing.T, ch int) {
	t.Helper()
	setup(t)
	mu.Lock()
	outChannels, outLayout = ch, layoutFor(ch, 0)
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		outChannels, outLayout = channels, stereoLayout
		mu.Unlock()
	})
}

func renderCh(frames, ch int) []float32 {
	out := make([]float32, frames*ch)
	for i := 0; i < frames; i += 256 {
		n := min(frames-i, 256)
		mix(out[i*ch : (i+n)*ch])
	}
	return out
}

func TestMultichannelDiscrete51And71(t *testing.T) {
	for _, ch := range []int{6, 8} {
		t.Run(string(rune('0'+ch))+"ch_1x1", func(t *testing.T) {
			setupChannels(t, ch)
			const nFrames = 512
			pcm := make([]float32, nFrames*ch)
			for i := range nFrames {
				for c := range ch {
					pcm[i*ch+c] = float32(c+1) * 0.1
				}
			}
			p := NewSound(defaultRate, ch, pcm).Play()
			out := renderCh(nFrames, ch)
			p.Close()
			for i := range nFrames {
				for c := range ch {
					want := float32(c+1) * 0.1
					got := out[i*ch+c]
					if !near(got, want) {
						t.Fatalf("ch=%d frame=%d slot=%d got=%v want=%v", ch, i, c, got, want)
					}
				}
			}
		})

		t.Run(string(rune('0'+ch))+"ch_resampled", func(t *testing.T) {
			setupChannels(t, ch)
			const nFrames = 512
			pcm := make([]float32, nFrames*ch)
			for i := range nFrames {
				for c := range ch {
					pcm[i*ch+c] = float32(c+1) * 0.08
				}
			}
			// Source at 44.1 kHz played into 48 kHz output forces Catmull-Rom spline path.
			p := NewSound(44100, ch, pcm).Play()
			out := renderCh(256, ch)
			p.Close()
			// Check interior frames away from boundary ramp-in.
			for i := 16; i < 200; i++ {
				for c := range ch {
					want := float32(c+1) * 0.08
					got := out[i*ch+c]
					if math.Abs(float64(got-want)) > 1e-3 {
						t.Fatalf("resampled ch=%d frame=%d slot=%d got=%v want=%v", ch, i, c, got, want)
					}
				}
			}
		})
	}
}

func TestMultichannelFallbackStereoFolddown(t *testing.T) {
	setupChannels(t, 2)
	const nFrames = 64
	// 5.1 SMPTE order: L(0), R(1), C(2), LFE(3), Ls(4), Rs(5).
	// Put signal ONLY in Center (0.5) and Left Surround (0.4), zero in L/R.
	pcm := make([]float32, nFrames*6)
	for i := range nFrames {
		pcm[i*6+2] = 0.5 // C
		pcm[i*6+4] = 0.4 // Ls
	}
	p := NewSound(defaultRate, 6, pcm).Play()
	out := renderCh(nFrames, 2)
	p.Close()

	const cMix = 0.70710678
	const norm = 1.0 / (1.0 + cMix + cMix)
	wantL := float32((0.5*cMix + 0.4*cMix) * norm)
	wantR := float32((0.5 * cMix) * norm)
	for i := 4; i < nFrames-4; i++ {
		if math.Abs(float64(out[2*i]-wantL)) > 1e-4 || math.Abs(float64(out[2*i+1]-wantR)) > 1e-4 {
			t.Fatalf("frame %d got=(%v,%v) want=(%v,%v)", i, out[2*i], out[2*i+1], wantL, wantR)
		}
	}
}

func TestMultichannelEQAndTransition(t *testing.T) {
	setupChannels(t, 6)
	const nFrames = 512
	pcmA := make([]float32, nFrames*6)
	pcmB := make([]float32, nFrames*6)
	for i := range nFrames {
		for c := range 6 {
			pcmA[i*6+c] = 0.25
			pcmB[i*6+c] = 0.50
		}
	}
	eq, err := (Equalizer{PreampDB: 6.0206}).NewProcessor() // ~2x gain
	if err != nil {
		t.Fatal(err)
	}
	a := NewSound(defaultRate, 6, pcmA).NewPlayer()
	b := NewSound(defaultRate, 6, pcmB).NewPlayer()
	a.SetProcessor(eq)
	tr, err := a.QueueNext(b, 0)
	if err != nil {
		t.Fatalf("QueueNext 6ch: %v", err)
	}
	a.Play()
	out := renderCh(nFrames*2, 6)
	a.Close()
	b.Close()
	if promoted, _ := tr.Promoted(); !promoted {
		t.Fatal("6ch gapless transition did not promote")
	}
	// First track doubled by +6 dB preamp -> ~0.5 on every channel.
	for c := range 6 {
		if math.Abs(float64(out[100*6+c]-0.5)) > 0.01 {
			t.Fatalf("EQ track A ch %d got=%v want ~0.5", c, out[100*6+c])
		}
		if math.Abs(float64(out[(nFrames+100)*6+c]-0.5)) > 0.01 {
			t.Fatalf("track B ch %d got=%v want ~0.5", c, out[(nFrames+100)*6+c])
		}
	}
}

type fakeChDevice struct {
	ch     int
	mu     sync.Mutex
	writes [][]float32
	closed chan struct{}
}

func (d *fakeChDevice) write(samples []float32) error {
	cp := append([]float32(nil), samples...)
	d.mu.Lock()
	d.writes = append(d.writes, cp)
	d.mu.Unlock()
	time.Sleep(time.Millisecond)
	return nil
}

func (d *fakeChDevice) close() {
	select {
	case <-d.closed:
	default:
		close(d.closed)
	}
}

func TestMultichannelOutputDeviceFallback(t *testing.T) {
	origOpen := openOutput
	origOpenCh := openOutputChannels
	origTest := testMode
	t.Cleanup(func() {
		mu.Lock()
		for _, v := range voices {
			v.close()
		}
		voices = nil
		outChannels, outLayout = channels, stereoLayout
		wantedLayout = stereoLayout
		wanted = defaultRate
		testMode = origTest
		mu.Unlock()
		openOutput = origOpen
		openOutputChannels = origOpenCh
	})

	mu.Lock()
	testMode = false
	for _, v := range voices {
		v.close()
	}
	voices = nil
	outChannels, outLayout = channels, stereoLayout
	wantedLayout = stereoLayout
	wanted = defaultRate
	reopens++
	mu.Unlock()

	var (
		openMu    sync.Mutex
		triedCh   []int
		reject6ch = true
		activeDev *fakeChDevice
	)
	openOutput = func(_ time.Duration, rate int) (device, int, error) {
		openMu.Lock()
		triedCh = append(triedCh, 2)
		d := &fakeChDevice{ch: 2, closed: make(chan struct{})}
		activeDev = d
		openMu.Unlock()
		return d, rate / 100, nil
	}
	openOutputChannels = func(_ time.Duration, rate int, layout speakerLayout) (device, int, error) {
		ch := layout.channels()
		openMu.Lock()
		triedCh = append(triedCh, ch)
		rej := reject6ch
		openMu.Unlock()
		if rej {
			return nil, 0, errors.New("2ch device only")
		}
		d := &fakeChDevice{ch: ch, closed: make(chan struct{})}
		openMu.Lock()
		activeDev = d
		openMu.Unlock()
		return d, rate / 100, nil
	}

	// 1. Play 6ch sound while device rejects 6ch -> must fall back to 2ch cleanly.
	pcm6 := make([]float32, 48000*6)
	for i := range 48000 {
		pcm6[i*6+2] = 0.5 // Center channel
	}
	p1 := NewSound(48000, 6, pcm6).Play()
	defer p1.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := Status()
		if st.Active && st.Channels == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st := Status(); !st.Active || st.Channels != 2 {
		t.Fatalf("expected 2ch fallback active status, got %+v", st)
	}
	openMu.Lock()
	gotTried := append([]int(nil), triedCh...)
	openMu.Unlock()
	if len(gotTried) < 2 || gotTried[0] != 6 || gotTried[1] != 2 {
		t.Fatalf("expected open attempts [6, 2], got %v", gotTried)
	}

	// 2. Now allow 6ch and force reopen -> must open discrete 6ch.
	openMu.Lock()
	reject6ch = false
	triedCh = nil
	openMu.Unlock()
	mu.Lock()
	reopens++
	mu.Unlock()
	wakeOutput()

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := Status()
		if st.Active && st.Channels == 6 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st := Status(); !st.Active || st.Channels != 6 {
		t.Fatalf("expected 6ch discrete active status, got %+v", st)
	}
	p1.Close()
	_ = activeDev
}
