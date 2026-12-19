package audio

import (
	"context"
	"testing"
	"time"
)

type stalledDecoder struct {
	ctx   context.Context
	stop  <-chan struct{}
	calls chan int64
}

func (d *stalledDecoder) SetReadContext(ctx context.Context) { d.ctx = ctx }
func (d *stalledDecoder) SampleRate() int                    { return 48000 }
func (d *stalledDecoder) Channels() int                      { return 2 }
func (d *stalledDecoder) Len() int64                         { return 480000 }
func (d *stalledDecoder) Read([]float32) (int, error)        { return 0, d.SetPosition(-1) }
func (d *stalledDecoder) SetPosition(frame int64) error {
	d.calls <- frame
	select {
	case <-d.ctx.Done():
	case <-d.stop:
	}
	return context.Canceled
}

func TestSeekSupersedesStalledDecode(t *testing.T) {
	t.Parallel()
	stop := make(chan struct{})
	defer close(stop)
	d := &stalledDecoder{ctx: t.Context(), stop: stop, calls: make(chan int64, 4)}
	s := newStream(d, 0, 0)
	defer s.close()
	for _, want := range []int64{-1, 400000, 100} {
		if want >= 0 {
			s.seek(want)
		}
		select {
		case got := <-d.calls:
			if got != want {
				t.Fatalf("decode at %d, want %d", got, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("stalled decode blocked seek to %d", want)
		}
	}
}
