package bufferpool

import (
	"runtime"
	"runtime/debug"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestIdleByteLimits(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name                    string
		limit, size, puts, kept int
	}{
		{"segment", 32 * mib, 8 * mib, 10, 4},
		{"payload", 24 * mib, 16 * mib, 10, 1},
		{"prefetch", 16 * mib, mib, 24, 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Track buffer identities without allocating hundreds of MiB.
			p := New[int](tc.limit)
			for i := 1; i <= tc.puts; i++ {
				p.Put(tc.size, i)
				p.mu.Lock()
				got := p.idleBytes
				p.mu.Unlock()
				if want := min(i, tc.kept) * tc.size; got != want {
					t.Fatalf("after %d returns: idle=%d, want %d", i, got, want)
				}
			}
			if left := tc.limit - tc.kept*tc.size; left > 0 {
				p.Put(left, -1)
			}
			p.Put(256<<10, -2)
			if got := p.Get(256 << 10); got != 0 {
				t.Fatalf("retained %d beyond the shared limit", got)
			}
			for i := tc.kept; i > 0; i-- {
				if got := p.Get(tc.size); got != i {
					t.Fatalf("got %d, want %d", got, i)
				}
			}
			if left := tc.limit - tc.kept*tc.size; left > 0 && p.Get(left) != -1 {
				t.Fatal("lost the smaller bucket")
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.idleBytes != 0 {
				t.Fatalf("idle after drain: %d", p.idleBytes)
			}
			for _, b := range p.buckets {
				for _, v := range b.stack[:cap(b.stack)] {
					if v != 0 {
						t.Fatal("retained a checked-out value")
					}
				}
			}
		})
	}
}

func TestIdleCleanup(t *testing.T) {
	// Only the explicit collections below should advance the observation
	// windows, including while constructing the multi-megabyte test inputs.
	prev := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prev)
	runtime.GC()
	p := New[[]byte](4 << 20)
	window := func(want int) {
		t.Helper()
		// Hold off the callback until both collections have run. With
		// -race, sync.Pool may drop a canary immediately on Put.
		p.mu.Lock()
		runtime.GC()
		runtime.GC()
		p.mu.Unlock()

		// GC queues cleanups but does not wait for them to finish.
		deadline := time.Now().Add(5 * time.Second)
		for {
			p.mu.Lock()
			got := p.idleBytes
			done := got == want && p.armed == (want > 0)
			for _, b := range p.buckets {
				done = done && !b.touched && len(b.stack) > 0
			}
			p.mu.Unlock()
			if done {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("after cleanup: idle=%d, want %d", got, want)
			}
			runtime.Gosched()
		}
	}
	p.Put(1<<20, make([]byte, 1<<20))
	p.Put(1<<20, make([]byte, 1<<20))
	p.Put(2<<20, make([]byte, 2<<20))
	window(4 << 20) // Active buckets renew the canary.
	held := p.Get(1 << 20)
	window(1 << 20) // Only the 2 MiB bucket was idle.
	window(0)       // No activity for two collections.
	if len(held) != 1<<20 {
		t.Fatal("lost the active buffer")
	}
}

func TestConcurrentReuse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const size = 64 << 10
		p := New[[]byte](4 * size)
		var wg sync.WaitGroup
		for i := range 24 {
			wg.Go(func() {
				for range 50 {
					b := p.Get(size)
					if b == nil {
						b = make([]byte, size)
					}
					b[0] = byte(i)
					runtime.Gosched()
					if b[0] != byte(i) {
						t.Error("shared a checked-out buffer")
					}
					p.Put(cap(b), b)
				}
			})
		}
		wg.Wait()
		p.mu.Lock()
		defer p.mu.Unlock()
		n := 0
		if b := p.buckets[size]; b != nil {
			n = len(b.stack)
		}
		if p.idleBytes > 4*size || p.idleBytes != n*size {
			t.Fatalf("idle=%d buffers=%d", p.idleBytes, n)
		}
	})
}
