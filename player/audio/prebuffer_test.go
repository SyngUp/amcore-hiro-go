package audio

import (
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Pause at the end of the sixth decoded packet, after renderer priming.
type packetGateDecoder struct {
	genDecoder
	gate chan struct{}
}

const partialPacketBurst = 6*1536 - 108

func (d *packetGateDecoder) Read(buf []float32) (int, error) {
	if d.pos == partialPacketBurst {
		<-d.gate
	} else if d.pos < partialPacketBurst {
		buf = buf[:min(len(buf), int(partialPacketBurst-d.pos)*d.ch)]
	}
	return d.genDecoder.Read(buf)
}

func TestPrebufferBeforeFirstDeviceBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setup(t)
		d := &packetGateDecoder{genDecoder{ch: 2, length: defaultRate}, make(chan struct{})}
		p := NewPlayerWithPrebuffer(d, defaultRate/3)
		defer p.Close()
		p.Play()
		synctest.Wait()
		// The first device writes run back to back, before its clock starts.
		const burst = 6 * (defaultRate / 25)
		prefix := render(burst)
		close(d.gate)
		synctest.Wait()
		for i, v := range prefix {
			if v != 0 {
				t.Fatalf("partial start escaped at frame %d", i/2)
			}
		}
		got := render(burst)
		for i := range burst {
			if !near(got[2*i], float32(i%1000)/1000) {
				t.Fatalf("discontinuous output at %d: %g", i, got[2*i])
			}
		}
	})
}

// Short inputs release their remaining samples even if the startup
// watermark is unreachable. A seek must wait for the new generation again.
func TestPrebufferSeekAndShortTail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &packetGateDecoder{genDecoder{ch: 12, length: defaultRate}, make(chan struct{})}
		close(d.gate)
		s := newStream(d, 2*defaultRate, 0)
		defer s.close()
		buf := make([]float32, 12*256)
		synctest.Wait()
		if n, _ := s.read(buf); n != 256 {
			t.Fatalf("oversized prebuffer stalled the decode ring: %d frames", n)
		}
		d.gate = make(chan struct{})
		s.seek(0)
		synctest.Wait()
		n, ended := s.read(buf)
		close(d.gate)
		if n != 0 || ended {
			t.Fatalf("seek exposed a partial burst: %d, %v", n, ended)
		}
		s.seek(defaultRate - 11)
		synctest.Wait()
		if n, ended := s.read(buf); n != 11 || !ended || !near(buf[0], .989) {
			t.Fatalf("short tail: %d, %v, first %v", n, ended, buf[0])
		}
	})
}

type partialErrorDecoder struct{ genDecoder }

func (d *partialErrorDecoder) Read(buf []float32) (int, error) {
	n, _ := d.genDecoder.Read(buf)
	return n, io.ErrUnexpectedEOF
}

func TestPrebufferReleasesPCMBeforeError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setup(t)
		p := NewPlayerWithPrebuffer(&partialErrorDecoder{genDecoder{ch: 2, length: 17}}, defaultRate/3)
		defer p.Close()
		p.Play()
		synctest.Wait()
		got := render(32)
		if !near(got[32], .016) || got[34] != 0 || p.Playing() || p.Err() != io.ErrUnexpectedEOF {
			t.Fatalf("last %v, next %v, playing %v, err %v", got[32], got[34], p.Playing(), p.Err())
		}
	})
}

func TestStreamMaxAheadCapsReadAhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &genDecoder{ch: 2, length: 5 * defaultRate}
		const maxAhead = 2560
		s := newStream(d, 1024, maxAhead)
		defer s.close()
		synctest.Wait()

		s.mu.Lock()
		bufferedFrames := s.n / s.keep
		s.mu.Unlock()
		if bufferedFrames > maxAhead {
			t.Fatalf("buffered %d frames, exceeds maxAhead %d", bufferedFrames, maxAhead)
		}
		if bufferedFrames < 1024 {
			t.Fatalf("buffered %d frames, below prebuffer 1024", bufferedFrames)
		}

		// Reading drains and wakes the decoder without exceeding maxAhead.
		buf := make([]float32, 2*512)
		if n, ended := s.read(buf); n != 512 || ended {
			t.Fatalf("read = (%d, %v), want (512, false)", n, ended)
		}
		synctest.Wait()
		s.mu.Lock()
		afterRead := s.n / s.keep
		s.mu.Unlock()
		if afterRead > maxAhead {
			t.Fatalf("after read buffered %d frames, exceeds maxAhead %d", afterRead, maxAhead)
		}

		// Restoring 0 removes the cap and lets the 1-second ring fill.
		s.setMaxAhead(0, 0)
		synctest.Wait()
		s.mu.Lock()
		uncapped := s.n / s.keep
		s.mu.Unlock()
		if uncapped < defaultRate-decodeBlockFrames {
			t.Fatalf("uncapped buffered %d frames, want near %d", uncapped, defaultRate)
		}
	})
}

type constDecoder struct {
	rate, ch int
	val      float32
	pos, len int64
}

func (d *constDecoder) SampleRate() int { return d.rate }
func (d *constDecoder) Channels() int   { return d.ch }
func (d *constDecoder) Len() int64      { return d.len }
func (d *constDecoder) SetPosition(frame int64) error {
	d.pos = frame
	return nil
}
func (d *constDecoder) Read(dst []float32) (int, error) {
	rem := int(d.len - d.pos)
	if rem <= 0 {
		return 0, io.EOF
	}
	frames := min(len(dst)/d.ch, rem)
	n := frames * d.ch
	for i := range n {
		dst[i] = d.val
	}
	d.pos += int64(frames)
	if d.pos >= d.len {
		return n, io.EOF
	}
	return n, nil
}

type chunkCaptureDevice struct {
	bufs    chan []float32
	proceed chan struct{}
	done    chan struct{}
	closed  atomic.Bool
}

func (d *chunkCaptureDevice) write(samples []float32) error {
	cp := append([]float32(nil), samples...)
	select {
	case d.bufs <- cp:
	case <-d.done:
		return io.EOF
	}
	if d.proceed != nil {
		select {
		case <-d.proceed:
		case <-d.done:
			return io.EOF
		}
	}
	return nil
}

func (d *chunkCaptureDevice) close() {
	if d.closed.CompareAndSwap(false, true) {
		close(d.done)
	}
}

type flushingChunkCaptureDevice struct{ *chunkCaptureDevice }

func (d flushingChunkCaptureDevice) flush() (time.Duration, error) { return 0, nil }

// Regression test for macOS LatencyPlayback (3072-frame AudioQueue writes @ 48 kHz)
// when SetMaxAhead(2048) is applied mid-stream (entering Spatial Stage) or at startup.
// Before the fix, once the initial 1-second ring drained, every 3072-frame write
// ran out after 2048 frames and left the tail 1024 frames zeroed out.
func TestMaxAheadFloorsToOutputWriteChunk(t *testing.T) {
	cases := []struct {
		name      string
		rate      int
		bufFrames int
		maxAhead  int
		flushing  bool
		midStream bool
	}{
		{name: "macos_48k_flushing_midstream", rate: 48000, bufFrames: 3072, maxAhead: 2048, flushing: true, midStream: true},
		{name: "macos_48k_flushing_startup", rate: 48000, bufFrames: 3072, maxAhead: 2048, flushing: true, midStream: false},
		{name: "nonflushing_48k_midstream", rate: 48000, bufFrames: 3072, maxAhead: 2048, flushing: false, midStream: true},
		{name: "macos_96k_flushing_midstream", rate: 96000, bufFrames: 6144, maxAhead: 4000, flushing: true, midStream: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			SetLatency(LatencyPlayback)
			t.Cleanup(func() { SetLatency(LatencyInteractive) })

			var opens, closes atomic.Int32
			var openedMu sync.Mutex
			var opened []*chunkCaptureDevice
			devs := make(chan *chunkCaptureDevice, 4)
			openOutput = func(ahead time.Duration, rate int) (device, int, error) {
				opens.Add(1)
				base := &chunkCaptureDevice{
					bufs: make(chan []float32),
					done: make(chan struct{}),
				}
				if !tc.flushing {
					base.proceed = make(chan struct{})
				}
				openedMu.Lock()
				opened = append(opened, base)
				openedMu.Unlock()
				devs <- base
				if tc.flushing {
					return trackedFlusher{tracked{flushingChunkCaptureDevice{base}, &closes}}, tc.bufFrames, nil
				}
				return tracked{base, &closes}, tc.bufFrames, nil
			}
			mu.Lock()
			testMode = false
			mu.Unlock()
			t.Cleanup(func() {
				mu.Lock()
				testMode = true
				mu.Unlock()
				for start := time.Now(); closes.Load() != opens.Load(); time.Sleep(time.Millisecond) {
					openedMu.Lock()
					for _, d := range opened {
						d.close()
					}
					openedMu.Unlock()
					select {
					case wake <- struct{}{}:
					default:
					}
					if time.Since(start) > 10*time.Second {
						t.Error("the output never closed its device")
						break
					}
				}
				openOutput = openDevice
			})

			dec := &constDecoder{rate: tc.rate, ch: 2, val: 0.5, len: int64(tc.rate * 5)}
			var p *Player
			if tc.midStream {
				p = NewPlayerWithBuffer(dec, 0, 0)
			} else {
				p = NewPlayerWithBuffer(dec, 1536, tc.maxAhead)
			}
			defer p.Close()
			st := p.v.src.(*stream)
			if !tc.flushing {
				// Non-flushing outputs do not wait on readyForWrite before
				// their first mix; wait for the decoder goroutine to prime.
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					st.mu.Lock()
					primed := st.n >= tc.bufFrames*st.keep
					st.mu.Unlock()
					if primed {
						break
					}
					time.Sleep(time.Millisecond)
				}
			}
			p.Play()

			dev := waitFor(t, "output open", devs)
			// Drain >1.5s of audio (25 buffers of 64ms) so the initial 1-second
			// ring buffer is completely flushed and steady-state maxAhead runs.
			const writes = 25
			for w := range writes {
				if tc.midStream && w == 2 {
					p.SetMaxAhead(tc.maxAhead)
				}
				buf := waitFor(t, "device write", dev.bufs)
				if len(buf) != tc.bufFrames*2 {
					t.Fatalf("write %d: got %d samples, want %d", w, len(buf), tc.bufFrames*2)
				}
				// Skip frame 0..rampFrames on write 0 (initial fade-in/hist priming);
				// every sample thereafter must remain continuous and non-zero.
				start := 0
				if w == 0 {
					start = (tc.rate/200 + 8) * 2
				}
				for i := start; i < len(buf); i++ {
					if buf[i] < 0.25 {
						t.Fatalf("write %d underrun at frame %d/%d: sample=%v (maxAhead=%d)",
							w, i/2, tc.bufFrames, buf[i], tc.maxAhead)
					}
				}
				if dev.proceed != nil {
					// Simulate real-time playback pacing for non-flushing devices:
					// wait until the decode goroutine finishes refilling the capped
					// ring before requesting the next output write.
					deadline := time.Now().Add(2 * time.Second)
					for time.Now().Before(deadline) {
						st.mu.Lock()
						limit, block := st.readLimit()
						ready := st.atEOF || limit-st.n < block*st.keep
						st.mu.Unlock()
						if ready {
							break
						}
						time.Sleep(time.Millisecond)
					}
					select {
					case dev.proceed <- struct{}{}:
					case <-dev.done:
					}
				}
			}
			p.Close()
		})
	}
}
