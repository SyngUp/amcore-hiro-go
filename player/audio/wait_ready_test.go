package audio

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type delayedSeekDecoder struct {
	rate      int
	ch        int
	length    int64
	pos       int64
	seekDelay time.Duration
	seekErr   error
	seeks     atomic.Int32
}

func (d *delayedSeekDecoder) SampleRate() int { return d.rate }
func (d *delayedSeekDecoder) Channels() int   { return d.ch }
func (d *delayedSeekDecoder) Len() int64      { return d.length }

func (d *delayedSeekDecoder) Read(dst []float32) (int, error) {
	if d.pos >= d.length {
		return 0, nil
	}
	frames := min(int64(len(dst)/d.ch), d.length-d.pos)
	n := int(frames) * d.ch
	for i := range n {
		dst[i] = 0.05
	}
	d.pos += frames
	return n, nil
}

func (d *delayedSeekDecoder) SetPosition(frame int64) error {
	if d.seekDelay > 0 {
		time.Sleep(d.seekDelay)
	}
	d.seeks.Add(1)
	if d.seekErr != nil {
		return d.seekErr
	}
	d.pos = frame
	return nil
}

func TestPlayerWaitReadyAfterSeekAndCancel(t *testing.T) {
	dec := &delayedSeekDecoder{
		rate:      44100,
		ch:        2,
		length:    44100 * 10,
		seekDelay: 40 * time.Millisecond,
	}
	p := NewPlayerWithBuffer(dec, 0, 0)
	t.Cleanup(p.Close)

	p.Seek(2 * time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := p.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	if dec.seeks.Load() == 0 {
		t.Fatal("WaitReady returned before seek executed")
	}

	// Verify context cancellation unblocks WaitReady promptly on slow seeks.
	slow := &delayedSeekDecoder{
		rate:      44100,
		ch:        2,
		length:    44100 * 10,
		seekDelay: 2 * time.Second,
	}
	pSlow := NewPlayerWithBuffer(slow, 0, 0)
	t.Cleanup(pSlow.Close)
	pSlow.Seek(time.Second)
	cctx, ccancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer ccancel()
	if err := pSlow.WaitReady(cctx); err != context.DeadlineExceeded {
		t.Fatalf("WaitReady cancel err = %v, want DeadlineExceeded", err)
	}

	// Verify a failing seek wakes WaitReady promptly with the error instead of hanging.
	wantErr := errors.New("seek io error")
	failing := &delayedSeekDecoder{
		rate:      96000,
		ch:        2,
		length:    96000 * 10,
		seekDelay: 20 * time.Millisecond,
		seekErr:   wantErr,
	}
	pFail := NewPlayerWithBuffer(failing, 0, 0)
	t.Cleanup(pFail.Close)
	pFail.Seek(time.Second)
	fctx, fcancel := context.WithTimeout(t.Context(), time.Second)
	defer fcancel()
	if err := pFail.WaitReady(fctx); !errors.Is(err, wantErr) {
		t.Fatalf("WaitReady fail err = %v, want %v", err, wantErr)
	}
}
