package mp4

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Both encoders encounter 0xffff after a zero run at frame 1. Apple's
// alacconvert (c38887c5) and FFmpeg 9.0.2 then use different Rice parameters.
func TestALACRiceHistoryPackets(t *testing.T) {
	t.Parallel()
	for _, encoder := range []string{"apple", "ffmpeg"} {
		t.Run(encoder, func(t *testing.T) {
			t.Parallel()
			checkALACRicePacket(t, encoder)
		})
	}
}

func checkALACRicePacket(t *testing.T, encoder string) {
	packet, err := os.ReadFile("testdata/" + encoder + "-rice-ffff.alac")
	if err != nil {
		t.Fatal(err)
	}
	params := ALACParams{
		MaxSamplesPerFrame: 4096, SampleSize: 16, Channels: 2, SampleRate: 44100,
		RiceHistoryMult: 40, RiceInitialHistory: 10, RiceLimit: 14,
	}
	st := InspectALACPacket(packet, params)
	if !st.CleanTerminator() {
		t.Errorf("valid packet flagged as damaged: %+v", st)
	}
	if end := findALACBodyEndBitSlow(packet, &params); end != st.BodyEndBit {
		t.Errorf("slow end = %d, fast end = %d", end, st.BodyEndBit)
	}
	if InspectALACPacket(packet[:len(packet)-1], params).CleanTerminator() {
		t.Error("truncated packet passed inspection")
	}
	if encoder == "ffmpeg" {
		dirty := bytes.Clone(packet)
		dirty[len(dirty)-1] |= 1
		if InspectALACPacket(dirty, params).CleanTerminator() {
			t.Error("accepted legacy interpretation with nonzero padding")
		}
	}
	check := func(left, right []int32, n int) {
		t.Helper()
		if len(left) != n || len(right) != n {
			t.Fatalf("channel lengths = %d, %d, want %d", len(left), len(right), n)
		}
		for i := range n {
			v := int32(i)
			if encoder == "ffmpeg" {
				v = int32(i%2) * 100
			}
			l, r := v, v
			if i == 1 {
				l, r = 16384, -16384
			}
			if left[i] != l || right[i] != r {
				t.Fatalf("frame %d: got (%d, %d), want (%d, %d)", i, left[i], right[i], l, r)
			}
		}
	}
	ch, _, err := DecodeALACPacket(packet, params)
	if err != nil {
		t.Fatal(err)
	}
	check(ch[0], ch[1], 4096)
	left, right, _, err := decodeALACPacketPrefix(packet, &params, 32)
	if err != nil {
		t.Fatal(err)
	}
	check(left, right, 32)
}

func TestALACRiceHistoryTail(t *testing.T) {
	t.Parallel()
	params := ALACParams{RiceInitialHistory: 10, RiceLimit: 14}
	for _, tc := range []struct {
		coded uint32
		k     int
	}{{0xfffe, 12}, {0xffff, 12}, {0x10000, 7}} {
		// A zero residual and empty run take five bits. The next scalar
		// escapes, followed by scalar 3 encoded with the expected k.
		buf := make([]byte, 6)
		writeALACBits(buf, 5, 0x1ff, 9)
		writeALACBits(buf, 14, tc.coded, 17)
		writeALACBits(buf, 32, 4, tc.k)
		end := 32 + tc.k
		br := fastALACBitReader{buf: buf, totalBits: end}
		var out [3]int32
		if err := decodeALACRiceInto(&br, out[:], len(out), 17, 40, &params); err != nil || br.pos != end || out[2] != -2 {
			t.Errorf("coded %#x: decoded %v at bit %d, want -2 at bit %d: %v", tc.coded, out, br.pos, end, err)
		}
		br.pos = 0
		if pos, err := skipALACRiceFast(&br, 3, 17, 40, &params); err != nil || pos != end {
			t.Errorf("coded %#x: skipped to bit %d, want %d: %v", tc.coded, pos, end, err)
		}
	}
}

func TestALACDecoderMatchesFFmpeg(t *testing.T) {
	t.Parallel()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found on PATH; skipping reference ALAC comparison")
	}

	cases := []struct {
		name       string
		sampleRate int
		channels   int
		bitDepth   int
		signal     string
	}{
		{"16bit_44k1_stereo_music_and_silence", 44100, 2, 16, "mixed"},
		{"16bit_44k1_mono_sweep", 44100, 1, 16, "mixed"},
		{"24bit_48k_stereo_mixed", 48000, 2, 24, "mixed"},
		{"24bit_96k_stereo_mixed", 96000, 2, 24, "mixed"},
		{"24bit_192k_stereo_noise_escape", 192000, 2, 24, "noise"},
		{"16bit_44k1_stereo_noise_escape", 44100, 2, 16, "noise"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			wavPath := filepath.Join(dir, "in.wav")
			m4aPath := filepath.Join(dir, "out.m4a")

			totalFrames := tc.sampleRate / 2 // 0.5s covers multiple 4096-sample packets + partial tail packet
			if totalFrames < 5000 {
				totalFrames = 5000
			}
			wantPCM := synthTestPCM(totalFrames, tc.channels, tc.bitDepth, tc.signal)
			if err := writeTestWAV(wavPath, tc.sampleRate, tc.channels, tc.bitDepth, wantPCM); err != nil {
				t.Fatalf("write test wav: %v", err)
			}

			sampleFmt := "s16p"
			if tc.bitDepth == 24 {
				sampleFmt = "s32p"
			}
			cmd := exec.Command(ffmpegPath,
				"-v", "error", "-y",
				"-i", wavPath,
				"-c:a", "alac",
				"-sample_fmt", sampleFmt,
				m4aPath,
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("ffmpeg encode alac: %v (%s)", err, string(out))
			}

			f, err := os.Open(m4aPath)
			if err != nil {
				t.Fatalf("open m4a: %v", err)
			}
			defer f.Close()
			st, err := f.Stat()
			if err != nil {
				t.Fatalf("stat m4a: %v", err)
			}
			layout, err := InspectMP4Layout(f, st.Size())
			if err != nil {
				t.Fatalf("InspectMP4Layout: %v", err)
			}
			if len(layout.Tracks) != 1 || layout.Tracks[0].ALAC == nil {
				t.Fatalf("expected 1 ALAC track, got %+v", layout.Tracks)
			}
			tr := layout.Tracks[0]
			if int(tr.ALAC.SampleRate) != tc.sampleRate {
				t.Fatalf("ALACParams.SampleRate = %d, want %d", tr.ALAC.SampleRate, tc.sampleRate)
			}
			if int(tr.ALAC.SampleSize) != tc.bitDepth {
				t.Fatalf("ALACParams.SampleSize = %d, want %d", tr.ALAC.SampleSize, tc.bitDepth)
			}
			if int(tr.ALAC.Channels) != tc.channels {
				t.Fatalf("ALACParams.Channels = %d, want %d", tr.ALAC.Channels, tc.channels)
			}

			dec, err := NewALACDecoder(*tr.ALAC)
			if err != nil {
				t.Fatalf("NewALACDecoder: %v", err)
			}

			got := make([][]int32, tc.channels)
			var pktBuf []byte
			for i, loc := range tr.Samples {
				if cap(pktBuf) < loc.Size {
					pktBuf = make([]byte, loc.Size)
				}
				pkt := pktBuf[:loc.Size]
				if _, err := f.ReadAt(pkt, loc.Offset); err != nil {
					t.Fatalf("read sample %d: %v", i, err)
				}
				chans, n, err := dec.DecodePacket(pkt)
				if err != nil {
					t.Fatalf("DecodePacket(%d): %v", i, err)
				}
				if len(chans) != tc.channels {
					t.Fatalf("packet %d channels = %d, want %d", i, len(chans), tc.channels)
				}
				for ch := 0; ch < tc.channels; ch++ {
					got[ch] = append(got[ch], chans[ch][:n]...)
				}
			}

			if len(got[0]) != totalFrames {
				t.Fatalf("decoded %d frames, want %d", len(got[0]), totalFrames)
			}
			for ch := 0; ch < tc.channels; ch++ {
				for i := 0; i < totalFrames; i++ {
					if got[ch][i] != wantPCM[ch][i] {
						t.Fatalf("sample mismatch ch=%d idx=%d: got %d, want %d", ch, i, got[ch][i], wantPCM[ch][i])
					}
				}
			}
		})
	}
}

func TestNewALACDecoderValidation(t *testing.T) {
	t.Parallel()
	if _, err := NewALACDecoder(ALACParams{}); err == nil {
		t.Fatal("expected error for zero ALACParams")
	}
	dec, err := NewALACDecoder(ALACParams{
		MaxSamplesPerFrame: 4096,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         44100,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, _, err := dec.DecodePacket(nil); err == nil {
		t.Fatal("expected error for empty packet")
	}
	if _, _, st, err := dec.DecodeAndInspectPacket(nil); err == nil || st.Valid() {
		t.Fatalf("expected error and invalid inspection for empty packet, got st=%+v err=%v", st, err)
	}
}

func TestALACDecodeAndInspectParity(t *testing.T) {
	t.Parallel()
	_, _, pt := loadFairPlayGolden(t)
	goldenParams := ALACParams{
		MaxSamplesPerFrame: 4096,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         44100,
	}

	assertParity := func(t *testing.T, label string, pkt []byte, params ALACParams) {
		t.Helper()
		want := InspectALACPacket(pkt, params)
		dec, err := NewALACDecoder(params)
		if err != nil {
			t.Fatalf("%s: NewALACDecoder: %v", label, err)
		}
		_, _, got, decErr := dec.DecodeAndInspectPacket(pkt)
		if got != want {
			t.Fatalf("%s: DecodeAndInspectPacket=%+v, want InspectALACPacket=%+v (err=%v)", label, got, want, decErr)
		}
		if got.Valid() != (decErr == nil) {
			t.Fatalf("%s: Valid()=%v but err=%v", label, got.Valid(), decErr)
		}
	}

	// 1. Real Apple ALAC packet + every byte truncation, plus synthetic FairPlay golden.
	applePkt, err := os.ReadFile("testdata/apple-rice-ffff.alac")
	if err != nil {
		t.Fatal(err)
	}
	dec, err := NewALACDecoder(goldenParams)
	if err != nil {
		t.Fatal(err)
	}
	for _, sample := range [][]byte{applePkt, pt} {
		for cut := 0; cut <= len(sample); cut++ {
			sub := sample[:cut]
			want := InspectALACPacket(sub, goldenParams)
			_, _, got, decErr := dec.DecodeAndInspectPacket(sub)
			if got != want || got.Valid() != (decErr == nil) {
				t.Fatalf("truncation cut=%d/%d: got=%+v (err=%v), want=%+v", cut, len(sample), got, decErr, want)
			}
		}
	}

	// 2. Edge RiceLimit values (including 0 and 32).
	for _, limit := range []uint8{0, 1, 14, 31, 32} {
		p := goldenParams
		p.RiceLimit = limit
		assertParity(t, "RiceLimit", pt, p)
	}

	// 3. Random single-bit corruptions (on real Apple ALAC packet) and random fuzz packets.
	rng := rand.New(rand.NewPCG(42, 99))
	buf := make([]byte, len(applePkt))
	for trial := range 500 {
		copy(buf, applePkt)
		bit := rng.IntN(len(buf) * 8)
		buf[bit/8] ^= 1 << uint(7-(bit&7))
		want := InspectALACPacket(buf, goldenParams)
		_, _, got, decErr := dec.DecodeAndInspectPacket(buf)
		if got != want || got.Valid() != (decErr == nil) {
			t.Fatalf("bitflip trial %d (bit=%d): got=%+v (err=%v), want=%+v", trial, bit, got, decErr, want)
		}
	}
	for trial := range 500 {
		n := rng.IntN(256)
		fuzz := make([]byte, n)
		for j := range fuzz {
			fuzz[j] = byte(rng.Uint32())
		}
		want := InspectALACPacket(fuzz, goldenParams)
		_, _, got, decErr := dec.DecodeAndInspectPacket(fuzz)
		if got != want || got.Valid() != (decErr == nil) {
			t.Fatalf("fuzz trial %d (len=%d): got=%+v (err=%v), want=%+v", trial, n, got, decErr, want)
		}
	}

	// 5. Reference Apple & legacy FFmpeg packets (1..8 channels, aux FIL/DSE, delta, silence, 0xffff Rice).
	for _, tc := range []struct {
		file           string
		maxN           uint32
		bits, channels uint8
		initHist, lim  uint8
	}{
		{"apple-1ch.alac", 4096, 16, 1, 10, 14},
		{"apple-2ch.alac", 4096, 32, 2, 10, 14},
		{"apple-aux.alac", 4096, 16, 2, 10, 14},
		{"apple-aux-tail.alac", 4096, 16, 2, 10, 14},
		{"apple-aux-multi.alac", 4096, 20, 3, 10, 14},
		{"apple-4ch.alac", 4096, 24, 4, 10, 14},
		{"apple-5ch.alac", 4096, 16, 5, 10, 14},
		{"apple-6ch.alac", 4096, 20, 6, 10, 14},
		{"apple-7ch.alac", 4096, 24, 7, 10, 14},
		{"apple-8ch.alac", 4096, 32, 8, 10, 14},
		{"apple-delta.alac", 4096, 16, 2, 0, 4},
		{"apple-silence.alac", 65536, 16, 1, 10, 14},
		{"apple-rice-ffff.alac", 4096, 16, 2, 10, 14},
		{"ffmpeg-rice-ffff.alac", 4096, 16, 2, 10, 14},
	} {
		pkt, err := os.ReadFile("testdata/" + tc.file)
		if err != nil {
			t.Fatal(err)
		}
		p := ALACParams{
			MaxSamplesPerFrame: tc.maxN,
			SampleSize:         tc.bits,
			RiceHistoryMult:    40,
			RiceInitialHistory: tc.initHist,
			RiceLimit:          tc.lim,
			Channels:           tc.channels,
			SampleRate:         44100,
		}
		assertParity(t, tc.file, pkt, p)
	}

	// 6. Clean, visible damaged, invisible damaged, and FIL(0)-lookalike escape packets.
	escParams := ALACParams{
		MaxSamplesPerFrame: 64,
		SampleSize:         24,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         96000,
	}
	l, r := makeSmoothWave(64, 24, 0)
	cleanEsc := buildTestEscapePacket(t, 24, 2, l, r, nil)
	visDamaged := buildTestEscapePacket(t, 24, 2, l, r, []byte{0xde, 0xad, 0xbe, 0xef})
	invDamaged := bytes.Clone(cleanEsc)
	invDamaged[len(invDamaged)-1] |= 0x05 // keeps 0b111 END tag, dirties trailing pad bits
	filLookalike := bytes.Clone(cleanEsc)
	writeALACBits(filLookalike, 23+64*2*24, 0b110_0000_00, 9)

	for name, pkt := range map[string][]byte{
		"escape-clean":         cleanEsc,
		"escape-visible":       visDamaged,
		"escape-invisible":     invDamaged,
		"escape-fil-lookalike": filLookalike,
	} {
		assertParity(t, name, pkt, escParams)
	}
}

func TestALACDecodeAndInspectZeroAllocs(t *testing.T) {
	pkt, err := os.ReadFile("testdata/apple-rice-ffff.alac")
	if err != nil {
		t.Fatal(err)
	}
	params := ALACParams{
		MaxSamplesPerFrame: 4096,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         44100,
	}
	dec, err := NewALACDecoder(params)
	if err != nil {
		t.Fatal(err)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		_, _, st, err := dec.DecodeAndInspectPacket(pkt)
		if err != nil || !st.CleanTerminator() {
			t.Fatalf("apple DecodeAndInspectPacket: st=%+v err=%v", st, err)
		}
	}); allocs != 0 {
		t.Fatalf("DecodeAndInspectPacket allocs/op = %v, want 0", allocs)
	}
}

// Regression test for decodeALACRiceInto escape samples near packet end:
// previously an escape code (ones > 8) at pos in (len*8-73, len*8-64] performed
// a second Uint64 load at (pos+9)>>3 and panicked with index out of range.
func TestALACRiceEscapeNearPacketEnd(t *testing.T) {
	t.Parallel()
	params := ALACParams{
		MaxSamplesPerFrame: 64,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         44100,
	}
	for _, bps := range []int{16, 17, 24, 25, 32} {
		for startBit := 0; startBit <= 80; startBit++ {
			buf := make([]byte, 16) // 128 bits -> fastBitLimit = 64
			for i := range buf {
				buf[i] = byte(0xA5 ^ (i * 17))
			}
			// Place an escape sample (9 ones + bps payload bits) at startBit.
			if startBit+9+bps > len(buf)*8 {
				continue
			}
			writeALACBits(buf, startBit, 0x1ff, 9)
			payload := uint32(0x13579BDF) & uint32((uint64(1)<<uint(bps))-1)
			writeALACBits(buf, startBit+9, payload, bps)

			wantScalar, wantNext, err := decodeALACScalarExact(buf, startBit, len(buf)*8, 14, bps, 14)
			if err != nil {
				t.Fatalf("bps=%d startBit=%d scalar err: %v", bps, startBit, err)
			}
			wantSigned := int32(wantScalar>>1) ^ -int32(wantScalar&1)

			br := fastALACBitReader{buf: buf, totalBits: len(buf) * 8, pos: startBit}
			out := make([]int32, 1)
			if err := decodeALACRiceInto(&br, out, len(out), bps, 40, &params); err != nil {
				t.Fatalf("bps=%d startBit=%d decodeALACRiceInto err: %v", bps, startBit, err)
			}
			if out[0] != wantSigned || br.pos != wantNext {
				t.Fatalf("bps=%d startBit=%d: got (val=%d, pos=%d), want (val=%d, pos=%d)",
					bps, startBit, out[0], br.pos, wantSigned, wantNext)
			}
		}
	}
}

func BenchmarkALACDecoder(b *testing.B) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		b.Skip("ffmpeg not found on PATH")
	}
	cases := []struct {
		name       string
		sampleRate int
		bitDepth   int
	}{
		{"44k1_16bit", 44100, 16},
		{"48k_24bit", 48000, 24},
		{"96k_24bit", 96000, 24},
		{"192k_24bit", 192000, 24},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			dir := b.TempDir()
			wavPath := filepath.Join(dir, "in.wav")
			m4aPath := filepath.Join(dir, "out.m4a")
			// 1 second of realistic stereo audio
			pcm := synthTestPCM(tc.sampleRate, 2, tc.bitDepth, "mixed")
			if err := writeTestWAV(wavPath, tc.sampleRate, 2, tc.bitDepth, pcm); err != nil {
				b.Fatal(err)
			}
			sampleFmt := "s16p"
			if tc.bitDepth == 24 {
				sampleFmt = "s32p"
			}
			cmd := exec.Command(ffmpegPath, "-v", "error", "-y", "-i", wavPath, "-c:a", "alac", "-sample_fmt", sampleFmt, m4aPath)
			if out, err := cmd.CombinedOutput(); err != nil {
				b.Fatalf("ffmpeg: %v (%s)", err, string(out))
			}
			f, err := os.Open(m4aPath)
			if err != nil {
				b.Fatal(err)
			}
			defer f.Close()
			st, err := f.Stat()
			if err != nil {
				b.Fatal(err)
			}
			layout, err := InspectMP4Layout(f, st.Size())
			if err != nil {
				b.Fatal(err)
			}
			tr := layout.Tracks[0]
			pkts := make([][]byte, len(tr.Samples))
			var totalBytes int64
			for i, loc := range tr.Samples {
				buf := make([]byte, loc.Size)
				if _, err := f.ReadAt(buf, loc.Offset); err != nil {
					b.Fatal(err)
				}
				pkts[i] = buf
				totalBytes += int64(loc.Size)
			}
			dec, err := NewALACDecoder(*tr.ALAC)
			if err != nil {
				b.Fatal(err)
			}
			b.SetBytes(totalBytes)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for _, pkt := range pkts {
					if _, _, err := dec.DecodePacket(pkt); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

func synthTestPCM(frames, channels, bitDepth int, mode string) [][]int32 {
	out := make([][]int32, channels)
	for ch := range out {
		out[ch] = make([]int32, frames)
	}
	maxVal := float64((int64(1) << (bitDepth - 1)) - 2)
	var rng uint64 = 0x9e3779b97f4a7c15
	nextRand := func() int32 {
		rng ^= rng >> 12
		rng ^= rng << 25
		rng ^= rng >> 27
		v := uint32((rng * 0x2545f4914f6cdd1d) >> 32)
		return alacSignExtend(int32(v>>(32-bitDepth)), bitDepth)
	}
	for i := 0; i < frames; i++ {
		if mode == "noise" {
			for ch := 0; ch < channels; ch++ {
				out[ch][i] = nextRand()
			}
			continue
		}
		// Include silence blocks (triggers ALAC zero-run Rice coding),
		// low-amplitude tones, and full-scale harmonic sweeps.
		switch {
		case i >= 1200 && i < 2400:
			continue // exact zeros
		case i >= 4100 && i < 4500:
			for ch := 0; ch < channels; ch++ {
				out[ch][i] = nextRand()
			}
		default:
			t := float64(i) / 44100.0
			for ch := 0; ch < channels; ch++ {
				freq := 220.0 + float64(ch)*110.0 + 300.0*t
				v := 0.75*math.Sin(2*math.Pi*freq*t) + 0.2*math.Cos(2*math.Pi*(freq*2.5)*t)
				out[ch][i] = int32(math.Round(v * maxVal))
			}
		}
	}
	return out
}

func writeTestWAV(path string, sampleRate, channels, bitDepth int, pcm [][]int32) error {
	bytesPerSample := bitDepth / 8
	frames := len(pcm[0])
	dataSize := frames * channels * bytesPerSample
	var buf bytes.Buffer
	buf.Grow(44 + dataSize)
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1)) // PCM
	_ = binary.Write(&buf, binary.LittleEndian, uint16(channels))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate*channels*bytesPerSample))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(channels*bytesPerSample))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(bitDepth))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(dataSize))
	for i := 0; i < frames; i++ {
		for ch := 0; ch < channels; ch++ {
			v := pcm[ch][i]
			switch bytesPerSample {
			case 2:
				buf.WriteByte(byte(v))
				buf.WriteByte(byte(v >> 8))
			case 3:
				buf.WriteByte(byte(v))
				buf.WriteByte(byte(v >> 8))
				buf.WriteByte(byte(v >> 16))
			}
		}
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}
