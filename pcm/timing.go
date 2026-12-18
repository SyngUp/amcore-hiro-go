package pcm

import "math"

// SkipSeconds converts the first decoded timestamp to presentation time
// before computing how much PCM to discard. Use fallbackSec when the time
// base is unknown. Encoder priming is separate from decoder output delay.
func SkipSeconds(startSec, primingSec float64, firstTick uint64, ticksPerSec uint32, fallbackSec float64) float64 {
	if ticksPerSec == 0 {
		return max(0, fallbackSec)
	}
	firstSec := float64(firstTick)/float64(ticksPerSec) - max(0, primingSec)
	return max(0, startSec-firstSec)
}

// AACSkipFrames converts a presentation skip to decoded frames for AAC
// decoders that expose the SBR filterbank delay (e.g. WebCodecs). Do not
// apply it to already compensated output. Backwards-compatible HE-AAC may
// signal AAC-LC but decode at twice the core rate.
func AACSkipFrames(skipSec float64, codec string, coreRate, outputRate int) int64 {
	if outputRate <= 0 {
		outputRate = coreRate
	}
	frames := int64(math.Round(skipSec * float64(outputRate)))
	if codec == "mp4a.40.5" || codec == "mp4a.40.29" || (coreRate > 0 && outputRate/2 >= coreRate) {
		frames += 962 // SBR synthesis delay, in output frames
	}
	return frames
}
