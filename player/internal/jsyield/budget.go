package jsyield

import (
	"sync"
	"time"
)

const (
	// DefaultTurnBudget bounds cumulative audio decode/preroll CPU work across
	// concurrent stream goroutines within a single browser event-loop turn
	// before yielding via a JS macrotask.
	DefaultTurnBudget = 3 * time.Millisecond

	// idleResetGap treats a wall-clock gap of at least this duration between
	// decode calls as a fresh browser turn.
	idleResetGap = 2 * time.Millisecond
)

// turnPacer coordinates cooperative macrotask yields across concurrent audio
// decode goroutines on single-threaded js/wasm. Unlike time.Sleep(1ms), whose
// Go runtime timer can expire synchronously while a sibling decode goroutine
// runs (causing cur/ahead ping-pong starvation), yielding via a JS setTimeout
// macrotask forces Go's _resume() to return to the browser event loop.
type turnPacer struct {
	mu      sync.Mutex
	budget  time.Duration
	spent   time.Duration
	lastEnd time.Time
	now     func() time.Time
	yieldFn func()
}

func newTurnPacer(budget time.Duration, yieldFn func()) *turnPacer {
	if budget <= 0 {
		budget = DefaultTurnBudget
	}
	return &turnPacer{
		budget:  budget,
		now:     time.Now,
		yieldFn: yieldFn,
	}
}

// beforeWork checks whether another decode goroutine has already consumed this
// browser turn's CPU budget; if so, it yields to a fresh JS macrotask before
// starting another heavy decode block.
func (p *turnPacer) beforeWork() {
	if p == nil || p.yieldFn == nil {
		return
	}
	p.mu.Lock()
	now := p.now()
	if !p.lastEnd.IsZero() && now.Sub(p.lastEnd) >= idleResetGap {
		p.spent = 0
	}
	needYield := p.spent >= p.budget
	p.mu.Unlock()
	if !needYield {
		return
	}
	p.yieldFn()
	p.mu.Lock()
	p.spent = 0
	p.lastEnd = p.now()
	p.mu.Unlock()
}

// afterWork accounts for d of decode/preroll work and yields via a JS macrotask
// once cumulative turn work reaches the budget.
func (p *turnPacer) afterWork(d time.Duration) {
	if p == nil || p.yieldFn == nil {
		return
	}
	if d < 0 {
		d = 0
	}
	p.mu.Lock()
	now := p.now()
	if !p.lastEnd.IsZero() && now.Sub(p.lastEnd) >= idleResetGap {
		p.spent = 0
	}
	p.spent += d
	p.lastEnd = now
	needYield := p.spent >= p.budget
	p.mu.Unlock()
	if !needYield {
		return
	}
	p.yieldFn()
	p.mu.Lock()
	p.spent = 0
	p.lastEnd = p.now()
	p.mu.Unlock()
}
