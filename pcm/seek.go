package pcm

// segmentAt locates the HLS segment containing targetSec and the
// intra-segment offset (seconds) to skip before emitting audio samples.
func segmentAt(count int, durationMS func(int) int64, targetSec float64) (segIdx int, skipSec float64) {
	if count <= 0 || targetSec <= 0 {
		return 0, 0
	}
	var cursor float64
	for i := range count {
		dur := float64(durationMS(i)) / 1000.0
		if dur <= 0 {
			continue
		}
		if cursor+dur > targetSec {
			return i, max(0, targetSec-cursor)
		}
		cursor += dur
	}
	return count - 1, 0
}

// SegmentSeek maps a unified presentation timestamp startSec to
// the HLS segment index taking elst priming delay into account, stepping back
// one segment near boundaries so slight #EXTINF rounding or AAC MDCT warm-up
// never starts past startSec.
func SegmentSeek(count int, durationMS func(int) int64, startSec, elstMediaTimeSec float64) (segIdx int, approxSkipSec float64) {
	decodeTarget := max(0, startSec+max(0, elstMediaTimeSec))
	idx, skip := segmentAt(count, durationMS, decodeTarget)
	if idx > 0 && skip < 0.05 {
		prevDur := float64(durationMS(idx-1)) / 1000.0
		return idx - 1, prevDur + skip
	}
	return idx, skip
}
