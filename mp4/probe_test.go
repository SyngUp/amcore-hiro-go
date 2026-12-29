package mp4

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"
)

func buildDurationHeaderPayload(version byte, timescale uint32, duration uint64) []byte {
	if version == 1 {
		p := make([]byte, 32)
		p[0] = 1
		binary.BigEndian.PutUint32(p[20:24], timescale)
		binary.BigEndian.PutUint64(p[24:32], duration)
		return p
	}
	p := make([]byte, 24)
	p[0] = 0
	binary.BigEndian.PutUint32(p[12:16], timescale)
	binary.BigEndian.PutUint32(p[16:20], uint32(duration))
	return p
}

func makeTestAudioDurationMP4(mdhdBox, mvhdBox []byte, mvhdAfterTrak bool) []byte {
	hdlrPayload := make([]byte, 16)
	copy(hdlrPayload[8:12], "soun")
	hdlr := buildTestBox("hdlr", hdlrPayload)

	entryPayload := make([]byte, 28)
	binary.BigEndian.PutUint16(entryPayload[16:18], 2)     // channels
	binary.BigEndian.PutUint16(entryPayload[18:20], 16)    // sample size
	binary.BigEndian.PutUint16(entryPayload[24:26], 48000) // sample rate
	entry := buildTestBox("mp4a", entryPayload)

	stsdPayload := make([]byte, 8)
	binary.BigEndian.PutUint32(stsdPayload[4:8], 1)
	stsdPayload = append(stsdPayload, entry...)
	stsd := buildTestBox("stsd", stsdPayload)
	stbl := buildTestBox("stbl", stsd)
	minf := buildTestBox("minf", stbl)

	var mdiaChildren [][]byte
	if len(mdhdBox) > 0 {
		mdiaChildren = append(mdiaChildren, mdhdBox)
	}
	mdiaChildren = append(mdiaChildren, hdlr, minf)
	mdia := buildTestBox("mdia", bytes.Join(mdiaChildren, nil))
	trak := buildTestBox("trak", mdia)

	var moovChildren [][]byte
	if !mvhdAfterTrak && len(mvhdBox) > 0 {
		moovChildren = append(moovChildren, mvhdBox)
	}
	moovChildren = append(moovChildren, trak)
	if mvhdAfterTrak && len(mvhdBox) > 0 {
		moovChildren = append(moovChildren, mvhdBox)
	}
	moov := buildTestBox("moov", bytes.Join(moovChildren, nil))
	ftyp := buildTestBox("ftyp", []byte("M4A \x00\x00\x00\x00M4A mp42isom"))
	mdat := buildTestBox("mdat", []byte("audio"))
	return bytes.Join([][]byte{ftyp, moov, mdat}, nil)
}

func TestProbeAudioInfoDuration(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		mdhd          []byte
		mvhd          []byte
		mvhdAfterTrak bool
		wantDur       time.Duration
	}{
		{
			name:    "aac_priming_mvhd_wins_over_mdhd",
			mdhd:    buildTestBox("mdhd", buildDurationHeaderPayload(0, 48000, 48000*10+1024)), // 10.021333s coded w/ priming
			mvhd:    buildTestBox("mvhd", buildDurationHeaderPayload(0, 1000, 10_000)),         // 10.000s presentation
			wantDur: 10 * time.Second,
		},
		{
			name:          "mvhd_after_trak_wins_over_mdhd",
			mdhd:          buildTestBox("mdhd", buildDurationHeaderPayload(0, 48000, 48000*62)),
			mvhd:          buildTestBox("mvhd", buildDurationHeaderPayload(0, 1000, 61_250)),
			mvhdAfterTrak: true,
			wantDur:       61250 * time.Millisecond,
		},
		{
			name:    "fallback_to_mdhd_v0_when_mvhd_zero",
			mdhd:    buildTestBox("mdhd", buildDurationHeaderPayload(0, 48000, 48000*180+24000)), // 180.5s
			mvhd:    buildTestBox("mvhd", buildDurationHeaderPayload(0, 1000, 0)),
			wantDur: 180*time.Second + 500*time.Millisecond,
		},
		{
			name:    "fallback_to_mdhd_v1_when_mvhd_missing",
			mdhd:    buildTestBox("mdhd", buildDurationHeaderPayload(1, 96000, 96000*245)), // 245s
			mvhd:    nil,
			wantDur: 245 * time.Second,
		},
		{
			name:    "fallback_to_mdhd_when_mvhd_unknown_sentinel",
			mdhd:    buildTestBox("mdhd", buildDurationHeaderPayload(0, 48000, 48000*90)),
			mvhd:    buildTestBox("mvhd", buildDurationHeaderPayload(0, 1000, 0xFFFFFFFF)),
			wantDur: 90 * time.Second,
		},
		{
			name:    "fallback_to_mvhd_when_mdhd_unknown_sentinel",
			mdhd:    buildTestBox("mdhd", buildDurationHeaderPayload(0, 48000, 0xFFFFFFFF)),
			mvhd:    buildTestBox("mvhd", buildDurationHeaderPayload(1, 44100, 44100*90)),
			wantDur: 90 * time.Second,
		},
		{
			name:    "unavailable_when_both_zero",
			mdhd:    buildTestBox("mdhd", buildDurationHeaderPayload(0, 48000, 0)),
			mvhd:    buildTestBox("mvhd", buildDurationHeaderPayload(0, 1000, 0)),
			wantDur: 0,
		},
		{
			name:    "overflow_v1_duration_clamps_to_zero",
			mdhd:    buildTestBox("mdhd", buildDurationHeaderPayload(1, 1, 1<<62)),
			mvhd:    buildTestBox("mvhd", buildDurationHeaderPayload(1, 1, 1<<62)),
			wantDur: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := makeTestAudioDurationMP4(tc.mdhd, tc.mvhd, tc.mvhdAfterTrak)
			info, err := ProbeAudioInfo(bytes.NewReader(raw), int64(len(raw)))
			if err != nil {
				t.Fatalf("ProbeAudioInfo(%s): %v", tc.name, err)
			}
			if info.Codec != "mp4a" || info.SampleRate != 48000 || info.Channels != 2 {
				t.Fatalf("unexpected stream params: %+v", info)
			}
			if info.Duration != tc.wantDur {
				t.Fatalf("Duration = %v, want %v", info.Duration, tc.wantDur)
			}
		})
	}
}
