package pcm

import (
	"math"
	"testing"
)

func TestFindSegmentForTime(t *testing.T) {
	t.Parallel()
	segs := []int64{4000, 4000, 2500}
	duration := func(i int) int64 { return segs[i] }
	idx, skip := segmentAt(len(segs), duration, 0)
	if idx != 0 || skip != 0 {
		t.Fatalf("t=0 -> (%d, %v), want (0, 0)", idx, skip)
	}
	idx, skip = segmentAt(len(segs), duration, 5.25)
	if idx != 1 || math.Abs(skip-1.25) > 1e-6 {
		t.Fatalf("t=5.25 -> (%d, %v), want (1, 1.25)", idx, skip)
	}
	idx, skip = segmentAt(len(segs), duration, 99.0)
	if idx != 2 || skip != 0 {
		t.Fatalf("t=99 -> (%d, %v), want (2, 0)", idx, skip)
	}
}

func TestSegmentSeekWithPriming(t *testing.T) {
	t.Parallel()
	const aacElst = 2112.0 / 48000.0
	// Segment boundary step-back prevents #EXTINF rounding from starting past startSec.
	duration := func(int) int64 { return 14997 }
	idx, _ := SegmentSeek(3, duration, 14.960, aacElst) // decodeTarget = 15.004 (<50ms into seg 1)
	if idx != 0 {
		t.Fatalf("boundary step-back segIdx = %d, want 0", idx)
	}
	idx2, _ := SegmentSeek(3, duration, 16.0, aacElst)
	if idx2 != 1 {
		t.Fatalf("mid-segment segIdx = %d, want 1", idx2)
	}
}
