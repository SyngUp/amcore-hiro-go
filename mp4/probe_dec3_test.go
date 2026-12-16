package mp4

import (
	"bytes"
	"encoding/hex"
	"testing"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

func TestProbeAudioInfoReadsDEC3Channels(t *testing.T) {
	// Apple Music Atmos dec3: 768 kbps, 48 kHz, 5.1 (6ch) + JOC.
	// Set AudioSampleEntry.ChannelCount to legacy ISO 2 to verify dec3 wins.
	dec3Payload, err := hex.DecodeString("1800200f000110")
	if err != nil {
		t.Fatal(err)
	}
	ec3Entry := mp4ff.NewAudioSampleEntryBox("ec-3")
	ec3Entry.ChannelCount = 2
	ec3Entry.SampleRate = 48000
	dec3Box, err := mp4ff.DecodeBox(0, bytes.NewReader(makeRawMP4Box("dec3", dec3Payload)))
	if err != nil {
		t.Fatal(err)
	}
	ec3Entry.AddChild(dec3Box)

	raw := buildProgressiveMP4WithSamples(t, "ec-3", ec3Entry, [][]byte{{0x0b, 0x77, 0x00, 0x00}})
	info, err := ProbeAudioInfo(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("ProbeAudioInfo: %v", err)
	}
	if info.Codec != "ec-3" || info.SampleRate != 48000 || info.Channels != 6 {
		t.Fatalf("ProbeAudioInfo = %+v, want codec=ec-3 rate=48000 ch=6", info)
	}
}
