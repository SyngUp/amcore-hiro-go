package mp4

import (
	"bytes"
	"os"
	"slices"
	"testing"
)

// Raw packets from Apple's ALACEncoder, checked against its decoder.
// The mono frame is silence. Short frames alternate sign in coded channel order.
// Apple's AddFiller emits FIL(24) and DSE(2) before END for all aux packets,
// plus FIL(8) before audio except in aux-tail, and DSE(1) between elements
// in aux-multi. DSE aligns its payload to a byte boundary.
func TestALACApplePackets(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		bits, channels uint8
		samples, end   int
	}{
		{"1ch", 16, 1, 4096, 145},
		{"2ch", 32, 2, 3, 247},
		{"aux", 16, 2, 3, 464},
		{"aux-tail", 16, 2, 3, 392},
		{"aux-multi", 20, 3, 3, 632},
		{"4ch", 24, 4, 3, 453},
		{"5ch", 16, 5, 3, 405},
		{"6ch", 20, 6, 3, 580},
		{"7ch", 24, 7, 3, 779},
		{"8ch", 32, 8, 3, 1043},
	} {
		t.Run(tc.name, func(t *testing.T) {
			packet, err := os.ReadFile("testdata/apple-" + tc.name + ".alac")
			if err != nil {
				t.Fatal(err)
			}
			params := ALACParams{
				MaxSamplesPerFrame: 4096, SampleSize: tc.bits, Channels: tc.channels, SampleRate: 44100,
				RiceHistoryMult: 40, RiceInitialHistory: 10, RiceLimit: 14,
			}
			st := InspectALACPacket(packet, params)
			if st.BodyEndBit != tc.end || !st.CleanTerminator() || !st.CleanPadding || st.NeedsRepair() {
				t.Errorf("inspection = %+v, want clean END at %d", st, tc.end)
			}
			if end := findALACBodyEndBitSlow(packet, &params); end != tc.end {
				t.Errorf("slow END = %d, want %d", end, tc.end)
			}
			if !ricePacketCloses(packet, &params, riceApple) {
				t.Error("reference packet failed strict closure check")
			}
			pcm, n, err := DecodeALACPacket(packet, params)
			if err != nil || n != tc.samples || len(pcm) != int(tc.channels) {
				t.Fatalf("got %d samples, %d channels: %v", n, len(pcm), err)
			}
			for ch, values := range pcm {
				for i, v := range values {
					want := int32(0)
					if tc.channels != 1 {
						want = int32(i + 1 + 37*ch)
						if i%2 == 0 {
							want = -want
						}
					}
					if v != want {
						t.Fatalf("ch %d sample %d = %d, want %d", ch, i, v, want)
					}
				}
			}
			if tc.channels <= 2 {
				l, r, ch, err := decodeALACPacketPrefix(packet, &params, 2)
				if err != nil || ch != len(pcm) || !slices.Equal(l, pcm[0][:2]) || ch == 2 && !slices.Equal(r, pcm[1][:2]) {
					t.Fatalf("prefix = %v, %v: %v", l, r, err)
				}
			}
			repairer := streamALACRepairer{mode: ALACRepairTerminatorsOnly, params: params}
			stream := bytes.Clone(packet)
			repairer.processBatch([][]byte{stream}, nil, false)
			if repairer.report.PatchedPackets != 0 || !bytes.Equal(stream, packet) {
				t.Fatal("stream repair changed a clean packet")
			}
			// A parsed body offset alone must not authorize the progressive
			// muxer's fallback to clear or count an already clean terminator.
			mux := ProgressiveMuxer{alacParams: params}
			prog := bytes.Clone(packet)
			mux.concealOrPatchALACPacket(prog, nil, 1)
			if mux.repairedPackets != 0 || mux.unterminated != 0 || !bytes.Equal(packet, prog) {
				t.Fatal("progressive fallback rewrote a clean packet")
			}
			song := buildMinimalALACMP4(t, params, params.SampleRate, [][]byte{packet})
			out, report, err := RepairALAC(song)
			if err != nil || report.PatchedPackets != 0 || !bytes.Equal(song, out) {
				t.Fatalf("repair changed a clean packet: %+v, %v", report, err)
			}
		})
	}
}

// Select mode 1, orders 0 and 31, quantization 0 and mixRes -1 in Apple's
// reference encoder. Initial history 0 and kb=4 give the 41 leading zeros
// after the first sample an 8-bit suffix and a divisor of 15.
func TestALACAppleDelta(t *testing.T) {
	t.Parallel()
	packet, err := os.ReadFile("testdata/apple-delta.alac")
	if err != nil {
		t.Fatal(err)
	}
	params := ALACParams{MaxSamplesPerFrame: 4096, SampleSize: 16, Channels: 2, RiceHistoryMult: 40, RiceLimit: 4}
	st := InspectALACPacket(packet, params)
	if !st.CleanTerminator() || st.BodyEndBit != 975 || findALACBodyEndBitSlow(packet, &params) != 975 {
		t.Fatalf("want END at 975, got %+v", st)
	}
	pcm, n, err := DecodeALACPacket(packet, params)
	if err != nil || n != 128 {
		t.Fatalf("n=%d, err=%v", n, err)
	}
	for i := range n {
		v := int32(max(0, i-41))
		if pcm[0][i] != v*4 || pcm[1][i] != -v {
			t.Fatalf("sample %d: got (%d,%d), want (%d,%d)", i, pcm[0][i], pcm[1][i], v*4, -v)
		}
	}
	for _, keep := range []int{16, 64} {
		l, r, _, err := decodeALACPacketPrefix(packet, &params, keep)
		if err != nil || !slices.Equal(l, pcm[0][:keep]) || !slices.Equal(r, pcm[1][:keep]) {
			t.Fatalf("prefix of %d: %v", keep, err)
		}
	}
}

// The 65536-sample silence packet has one residual followed by a maximal
// zero run. A prefix may end inside it, but the full run must fit the frame.
func TestALACAppleMaxRun(t *testing.T) {
	t.Parallel()
	packet, err := os.ReadFile("testdata/apple-silence.alac")
	if err != nil {
		t.Fatal(err)
	}
	params := ALACParams{MaxSamplesPerFrame: 65536, SampleSize: 16, Channels: 1, RiceInitialHistory: 10, RiceHistoryMult: 40, RiceLimit: 14}
	st := InspectALACPacket(packet, params)
	if !st.CleanTerminator() || st.BodyEndBit != 145 {
		t.Fatalf("inspection: %+v", st)
	}
	const runStart = 120 // 23 header + 16 mixing + 16 predictor + 4*16 coefficients + 1 residual
	run, end, modifier, err := decodeALACRun(packet, runStart, len(packet)*8, 10, 14, 65535)
	if err != nil || run != 65535 || end != st.BodyEndBit || modifier != 0 {
		t.Fatalf("run=%d end=%d modifier=%d err=%v", run, end, modifier, err)
	}
	if _, _, _, err := decodeALACRun(packet, runStart, len(packet)*8, 10, 14, 65534); err == nil {
		t.Fatal("zero run exceeding the remaining samples was accepted")
	}
}

// A level-zero FFmpeg cookie has no Rice parameters. A decoder using it
// must still require a nonzero limit if an element requests compression.
func TestALACVerbatimCookie(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		bits, channels uint8
		verbatim       bool
	}{
		{"2ch", 32, 2, true}, {"1ch", 16, 1, false},
	} {
		packet, err := os.ReadFile("testdata/apple-" + tc.name + ".alac")
		if err != nil {
			t.Fatal(err)
		}
		params := ALACParams{MaxSamplesPerFrame: 4096, SampleSize: tc.bits, Channels: tc.channels}
		d, err := NewALACDecoder(params)
		if err != nil {
			t.Fatal(err)
		}
		_, _, decErr := d.DecodePacket(packet)
		_, _, _, prefixErr := decodeALACPacketPrefix(packet, &params, 2)
		st := InspectALACPacket(packet, params)
		if (decErr == nil) != tc.verbatim || (prefixErr == nil) != tc.verbatim || st.Valid() != tc.verbatim {
			t.Fatalf("%s: decode=%v prefix=%v inspection=%+v", tc.name, decErr, prefixErr, st)
		}
	}
}

// The last Rice code from Apple's 61-sample mono silence packet is 0xf0.
// For k=4 this encodes a run of 60 in exactly eight bits (11110 + 000).
// The first bit of END is not part of the code.
func TestALACRiceShortSuffix(t *testing.T) {
	t.Parallel()
	code := []byte{0xf0}
	if n, next, err := decodeALACScalarExact(code, 0, 8, 4, 16, 14); err != nil || n != 60 || next != 8 {
		t.Errorf("scalar = %d at bit %d, err = %v", n, next, err)
	}
	r := newALACBitReader(code)
	if n, err := decodeALACScalar(r, 4, 16); err != nil || n != 60 || r.pos != 8 {
		t.Errorf("slow scalar = %d at bit %d, err = %v", n, r.pos, err)
	}
}

func TestALACOverwrittenTailLookingLikeEmptyFILRemainsRepairable(t *testing.T) {
	t.Parallel()
	const fl = 4096
	params := ALACParams{
		MaxSamplesPerFrame: fl,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         44100,
	}
	l0, r0 := makeSmoothWave(fl, 16, 0)
	pkt := buildTestEscapePacket(t, 16, 2, l0, r0, nil)
	audioEnd := 23 + fl*2*16
	if rem := len(pkt)*8 - audioEnd; rem != 9 {
		t.Fatalf("escape packet tail bits = %d, want 9", rem)
	}
	// Overwrite the 9-bit END+padding tail with 110_0000_00 (an empty FIL(0)
	// header followed by 2 bits, leaving no room for ID_END).
	writeALACBits(pkt, audioEnd, 0b110_0000_00, 9)

	st := InspectALACPacket(pkt, params)
	if st.BodyEndBit != audioEnd || st.TrailingPadBits != 6 || !st.DamagedEscape() || !st.NeedsRepair() {
		t.Fatalf("9-bit FIL(0)-lookalike tail inspection = %+v, want BodyEndBit=%d TrailingPadBits=6 NeedsRepair=true", st, audioEnd)
	}
	if end := findALACBodyEndBitSlow(pkt, &params); end != audioEnd {
		t.Fatalf("slow oracle BodyEndBit = %d, want %d", end, audioEnd)
	}

	// Verify both RepairALAC and ConcealALACEscapePacket repair and pass VerifyMP4Layout.
	song := buildMinimalALACMP4(t, params, params.SampleRate, [][]byte{pkt})
	repaired, report, err := RepairALAC(song)
	if err != nil || report.PatchedPackets != 1 || report.DamagedEscapeFrames != 1 {
		t.Fatalf("RepairALAC = (report=%+v, err=%v), want 1 patched escape packet", report, err)
	}
	if err := VerifyMP4Layout(t.Context(), bytes.NewReader(repaired), int64(len(repaired))); err != nil {
		t.Fatalf("VerifyMP4Layout after RepairALAC: %v", err)
	}

	concealed := bytes.Clone(pkt)
	if !ConcealALACEscapePacket(concealed, nil, params) || !InspectALACPacket(concealed, params).CleanTerminator() {
		t.Fatal("ConcealALACEscapePacket failed on 9-bit FIL(0)-lookalike damaged tail")
	}

	// Also check the 10-bit boundary (audioEnd % 8 == 6):
	// SCE(23 + 3*16 = 71) + CPE(23 + 3*2*16 = 119) -> audioEnd = 190 (10 bits left in 25 bytes).
	// 110_0000_111 is a valid empty FIL(0) + ID_END; 110_0000_000 is an overwritten 10-bit END slot.
	p3Params := ALACParams{MaxSamplesPerFrame: 3, SampleSize: 16, Channels: 3, SampleRate: 44100}
	pkt10 := make([]byte, 25) // 200 bits; audioEnd = 190 -> 10 bits remaining!
	writeALACBits(pkt10, 0, (0<<20)|1, 23)
	writeALACBits(pkt10, 71, (1<<20)|1, 23)

	validFil0End := bytes.Clone(pkt10)
	writeALACBits(validFil0End, 190, 0b110_0000_111, 10)
	stValid10 := InspectALACPacket(validFil0End, p3Params)
	if stValid10.BodyEndBit != 197 || !stValid10.CleanTerminator() || stValid10.NeedsRepair() {
		t.Fatalf("valid 10-bit FIL(0)+END inspection = %+v, want clean END at 197", stValid10)
	}

	damaged10 := bytes.Clone(pkt10)
	writeALACBits(damaged10, 190, 0b110_0000_000, 10)
	stDamaged10 := InspectALACPacket(damaged10, p3Params)
	if stDamaged10.BodyEndBit != 190 || stDamaged10.TrailingPadBits != 7 || !stDamaged10.NeedsRepair() {
		t.Fatalf("overwritten 10-bit FIL(0)+000 inspection = %+v, want BodyEndBit=190 TrailingPadBits=7 NeedsRepair=true", stDamaged10)
	}
}
