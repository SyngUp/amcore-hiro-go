// Package bufferpool caches large buffers in exact-capacity LIFO buckets.
package bufferpool

import (
	"runtime"
	"sync"
)

// Pool shares one idle byte limit across all sizes and all processors.
// Callers choose which capacities to pool and own allocation on a miss.
type Pool[T any] struct {
	mu           sync.Mutex
	buckets      map[int]*bucket[T]
	maxIdleBytes int
	idleBytes    int
	armed        bool
}

type bucket[T any] struct {
	stack   []T
	touched bool
}

func New[T any](maxIdleBytes int) *Pool[T] {
	return &Pool[T]{buckets: make(map[int]*bucket[T]), maxIdleBytes: maxIdleBytes}
}

// Get returns the most recently returned buffer of this capacity, or zero.
func (p *Pool[T]) Get(size int) (v T) {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.buckets[size]
	if b == nil {
		return v
	}
	b.touched = true
	if n := len(b.stack); n > 0 {
		v = b.stack[n-1]
		clear(b.stack[n-1:]) // Do not pin a checked-out buffer behind the slice.
		b.stack = b.stack[:n-1]
		p.idleBytes -= size
	}
	return v
}

// Put takes ownership of v. Charge the entire backing capacity, not its length.
func (p *Pool[T]) Put(size int, v T) {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.buckets[size]
	if b != nil {
		b.touched = true
	}
	if size <= 0 || size > p.maxIdleBytes-p.idleBytes {
		return
	}
	if b == nil {
		b = &bucket[T]{touched: true}
		p.buckets[size] = b
	}
	b.stack = append(b.stack, v)
	p.idleBytes += size
	if !p.armed {
		p.armLocked()
	}
}

// Only this sync.Pool holds the canaries. Keeping it separate ensures
// the cleanup argument has no path back to the object being watched.
var canaries sync.Pool

func (p *Pool[T]) armLocked() {
	p.armed = true
	// A tiny allocation could share a GC slot with a long-lived object.
	token := new([32]byte)
	runtime.AddCleanup(token, (*Pool[T]).expire, p)
	canaries.Put(token)
}

func (p *Pool[T]) expire() {
	p.mu.Lock()
	defer p.mu.Unlock()
	// One canary samples all buckets. An active size must not keep cold
	// sizes resident forever at the expense of the shared byte budget.
	for size, b := range p.buckets {
		if b.touched && len(b.stack) != 0 {
			b.touched = false
			continue
		}
		p.idleBytes -= size * len(b.stack)
		delete(p.buckets, size)
	}
	p.armed = false
	if p.idleBytes != 0 {
		p.armLocked()
	}
}
