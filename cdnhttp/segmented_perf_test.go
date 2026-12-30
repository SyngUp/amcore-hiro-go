package cdnhttp

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func BenchmarkSegmentProgress(b *testing.B) {
	var next atomic.Int32
	p := newSegmentProgressTracker(0, int64(b.N), runtime.GOMAXPROCS(0), func(int64, int64) { runtime.Gosched() })
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		idx := int(next.Add(1) - 1)
		var n int64
		for pb.Next() {
			n++
			p.advance(idx, n)
		}
	})
}

func TestSegmentProgressCoalescesDuringReport(t *testing.T) {
	started, unblock, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var reports []int64
	p := newSegmentProgressTracker(10, 110, 2, func(done, total int64) {
		reports = append(reports, done)
		if done == 11 {
			close(started)
			<-unblock
		}
	})
	go func() { defer close(finished); p.advance(0, 1) }()
	<-started
	advanced := make(chan struct{})
	go func() {
		defer close(advanced)
		for n := int64(1); n <= 50; n++ {
			p.advance(1, n)
			p.advance(0, n)
			p.advance(1, n-1)
		}
	}()
	select {
	case <-advanced:
	case <-time.After(2 * time.Second):
		close(unblock)
		<-finished
		<-advanced
		t.Fatal("slow callback blocked other workers")
	}
	close(unblock)
	<-finished
	if len(reports) != 2 || reports[0] != 11 || reports[1] != 110 {
		t.Fatalf("progress = %v", reports)
	}
}
