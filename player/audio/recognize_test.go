package audio

import (
	"testing"

	"github.com/SyngUp/amcore-hiro-go/recognize"
)

func TestReadMono16kStopsAtLimit(t *testing.T) {
	t.Parallel()
	const rate = 44100
	d := &constDecoder{rate: rate, ch: 2, len: 600 * rate, val: 0.5}
	pcm, err := ReadMono16k(t.Context(), d, 1)
	if err != nil || d.pos != rate || len(pcm) != recognize.TargetSampleRate {
		t.Fatalf("frames read=%d, samples=%d, err=%v", d.pos, len(pcm), err)
	}
}
