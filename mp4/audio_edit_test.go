package mp4

import (
	"bytes"
	"math"
	"testing"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

func TestInitAudioEditSeconds(t *testing.T) {
	t.Parallel()
	aacElst := 2112.0 / 48000.0
	// Verify InitAudioEditSeconds parses a real fMP4 moov/trak/edts/elst.
	init := mp4ff.CreateEmptyInit()
	video := mp4ff.CreateEmptyTrak(2, 90000, "vide", "und")
	videoEdits := &mp4ff.EdtsBox{}
	videoEdits.AddChild(&mp4ff.ElstBox{Entries: []mp4ff.ElstEntry{{MediaTime: 9000, MediaRateInteger: 1}}})
	video.AddChild(videoEdits)
	init.Moov.AddChild(video)
	trak := mp4ff.CreateEmptyTrak(1, 48000, "soun", "und")
	edts := &mp4ff.EdtsBox{}
	edts.AddChild(&mp4ff.ElstBox{Entries: []mp4ff.ElstEntry{{SegmentDuration: 0, MediaTime: 2112, MediaRateInteger: 1}}})
	trak.AddChild(edts)
	init.Moov.AddChild(trak)
	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		t.Fatalf("encode init: %v", err)
	}
	if got := InitAudioEditSeconds(initBuf.Bytes()); math.Abs(got-aacElst) > 1e-6 {
		t.Fatalf("InitAudioEditSeconds = %v, want %v", got, aacElst)
	}
}
