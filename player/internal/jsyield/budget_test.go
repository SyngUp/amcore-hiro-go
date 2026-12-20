package jsyield

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTurnPacerYieldsAcrossConcurrentDecoders(t *testing.T) {
	t.Parallel()
	var clockMu sync.Mutex
	now := time.Unix(1000, 0)
	readNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	var yields atomic.Int32
	gate := make(chan struct{})
	inYield := make(chan struct{}, 2)

	p := newTurnPacer(3*time.Millisecond, func() {
		yields.Add(1)
		inYield <- struct{}{}
		<-gate
	})
	p.now = readNow

	// Stream A (cur) spends 3ms in the current turn and parks in yieldFn.
	doneA := make(chan struct{})
	go func() {
		p.beforeWork()
		p.afterWork(3 * time.Millisecond)
		close(doneA)
	}()
	<-inYield

	// Stream B (ahead) wakes in the SAME browser turn (wall clock unchanged)
	// and must immediately yield BEFORE starting its own decode block.
	doneB := make(chan struct{})
	go func() {
		p.beforeWork()
		close(doneB)
	}()
	<-inYield

	if got := yields.Load(); got != 2 {
		t.Fatalf("expected both streams to yield before starting second block, got %d yields", got)
	}

	// Release both macrotask yields on the next browser turn.
	advance(5 * time.Millisecond)
	close(gate)
	<-doneA
	<-doneB

	// After a fresh turn, small work below budget must not yield immediately,
	// and accumulating up to budget yields once.
	var yields2 int
	p2 := newTurnPacer(3*time.Millisecond, func() { yields2++ })
	p2.now = readNow
	p2.afterWork(1 * time.Millisecond)
	p2.afterWork(1 * time.Millisecond)
	if yields2 != 0 {
		t.Fatalf("unexpected early yield after 2ms: %d", yields2)
	}
	p2.afterWork(1 * time.Millisecond)
	if yields2 != 1 {
		t.Fatalf("expected yield at 3ms budget, got %d", yields2)
	}
	// Idle gap >= 2ms resets accumulated sub-budget work.
	p2.afterWork(2 * time.Millisecond)
	advance(3 * time.Millisecond)
	p2.beforeWork()
	p2.afterWork(2 * time.Millisecond)
	if yields2 != 1 {
		t.Fatalf("expected idle gap to reset turn budget, got %d yields", yields2)
	}
}
