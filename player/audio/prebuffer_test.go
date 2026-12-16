package audio

import (
	"io"
	"testing"
	"testing/synctest"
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
		s := newStream(d, 2*defaultRate)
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
