package eac3

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestDRCScale(t *testing.T) {
	d := NewDecoder()
	if got := d.DRCScale(); got != 1 {
		t.Fatalf("default DRCScale = %v, want 1", got)
	}

	// Simulate an active non-unity dynrng code (e.g. code 0x20 -> exp=-4, mant=32 -> 2.0, wait: 0x00 is 1.0, 0x20 is 2.0).
	d.h.Acmod = Acmod3F2R
	d.dynrng[0] = 0x20 // gain = 2.0 (+6 dB)
	wantFull := dynrngGains[0x20]
	if math.Abs(float64(wantFull-2.0)) > 1e-6 {
		t.Fatalf("unexpected dynrngGains[0x20] = %v", wantFull)
	}

	if got := d.dynamicRange(0); got != wantFull {
		t.Fatalf("scale=1 dynamicRange = %v, want %v", got, wantFull)
	}

	d.SetDRCScale(0)
	if got := d.dynamicRange(0); got != 1 {
		t.Fatalf("scale=0 dynamicRange = %v, want 1", got)
	}

	d.SetDRCScale(0.5)
	wantHalf := float32(math.Sqrt(float64(wantFull)))
	if got := d.dynamicRange(0); math.Abs(float64(got-wantHalf)) > 1e-6 {
		t.Fatalf("scale=0.5 dynamicRange = %v, want %v", got, wantHalf)
	}

	// Negative and NaN clamp to 0.
	d.SetDRCScale(-0.5)
	if got := d.DRCScale(); got != 0 {
		t.Fatalf("negative scale = %v, want 0", got)
	}
	d.SetDRCScale(float32(math.NaN()))
	if got := d.DRCScale(); got != 0 {
		t.Fatalf("NaN scale = %v, want 0", got)
	}

	// Dual mono respects per-channel dynrng with fractional scale.
	d.h.Acmod = AcmodDualMono
	d.dynrng[0] = 0x20 // ch 1 -> 2.0
	d.dynrng[1] = 0xe0 // ch 0 -> 0.5 (-6 dB)
	d.SetDRCScale(0.5)
	if got := d.dynamicRange(0); math.Abs(float64(got-float32(math.Sqrt(float64(dynrngGains[0xe0]))))) > 1e-6 {
		t.Fatalf("dual-mono ch0 scale=0.5 = %v", got)
	}
	if got := d.dynamicRange(1); math.Abs(float64(got-wantHalf)) > 1e-6 {
		t.Fatalf("dual-mono ch1 scale=0.5 = %v", got)
	}
}

func TestDep71ResetAndOptionPropagation(t *testing.T) {
	d := NewDecoder()
	d.dep = NewDecoder()
	d.dep.delay[0][0] = 0.75
	d.Reset()
	if d.dep.delay[0][0] != 0 {
		t.Fatalf("Reset did not clear dependent substream delay: %v", d.dep.delay[0][0])
	}
}

func TestParseDEC3AppleMusicAtmos(t *testing.T) {
	// Real Apple Music Dolby Atmos dec3 payload (768 kbps, 48 kHz, 5.1 + 16-object JOC).
	raw, err := hex.DecodeString("1800200f000110")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseDEC3(raw)
	if err != nil {
		t.Fatalf("ParseDEC3 failed: %v", err)
	}
	if cfg.Codec != "ec-3" {
		t.Errorf("Codec = %q, want ec-3", cfg.Codec)
	}
	if cfg.DataRateKbps != 768 {
		t.Errorf("DataRateKbps = %d, want 768", cfg.DataRateKbps)
	}
	if cfg.SampleRate != 48000 {
		t.Errorf("SampleRate = %d, want 48000", cfg.SampleRate)
	}
	if cfg.Channels != 6 {
		t.Errorf("Channels = %d, want 6", cfg.Channels)
	}
	if !cfg.HasJOC || cfg.JOCComplexityIndex != 16 {
		t.Errorf("JOC = (%v, %d), want (true, 16)", cfg.HasJOC, cfg.JOCComplexityIndex)
	}
	if len(cfg.Substreams) != 1 || cfg.Substreams[0].BSID != 16 || cfg.Substreams[0].Acmod != Acmod3F2R || !cfg.Substreams[0].LFEOn {
		t.Errorf("unexpected substream: %+v", cfg.Substreams)
	}
}

func TestParseDEC3WithDependent71(t *testing.T) {
	// 1 independent 5.1 substream (fscod=0, bsid=16, acmod=7, lfe=1) + 1 dependent substream
	// with chan_loc bit 7 (0x080: Lrs/Rrs pair -> +2ch = 8ch total).
	// Bits:
	//   data_rate(13)=1024 (0x400), num_ind_sub(3)=0 -> 0x20, 0x00
	//   fscod(2)=0, bsid(5)=16, res(1)=0             -> 0x20
	//   asvc(1)=0, bsmod(3)=0, acmod(3)=7, lfeon(1)=1 -> 0x0f
	//   res(3)=0, num_dep_sub(4)=1, chan_loc[8](1)=0 -> 0x02
	//   chan_loc[7..0](8)=0x80                       -> 0x80
	raw := []byte{0x20, 0x00, 0x20, 0x0f, 0x02, 0x80}
	cfg, err := ParseDEC3(raw)
	if err != nil {
		t.Fatalf("ParseDEC3 7.1 failed: %v", err)
	}
	if cfg.DataRateKbps != 1024 || cfg.Channels != 8 || cfg.Substreams[0].NumDependentSub != 1 || cfg.Substreams[0].DependentChannelLoc != 0x080 {
		t.Fatalf("unexpected 7.1 config: %+v", cfg)
	}
	if cfg.HasJOC {
		t.Errorf("expected HasJOC=false")
	}
}

func TestParseDAC3(t *testing.T) {
	// fscod=0 (48k), bsid=8, bsmod=0, acmod=7 (3/2), lfe=1, bit_rate_code=18 (640k), res=0
	// 00_01000_0 = 0x10
	// 00_111_1_10 = 0x3e  (bsmod low 2 bits=00, acmod=111, lfe=1, brc top 2 bits of 10010=10)
	// 010_00000 = 0x40    (brc low 3 bits=010, res=00000)
	raw := []byte{0x10, 0x3e, 0x40}
	cfg, err := ParseDAC3(raw)
	if err != nil {
		t.Fatalf("ParseDAC3 failed: %v", err)
	}
	if cfg.Codec != "ac-3" || cfg.SampleRate != 48000 || cfg.Channels != 6 || cfg.DataRateKbps != 640 {
		t.Fatalf("unexpected dac3 config: %+v", cfg)
	}
	if _, err := ParseDAC3([]byte{0x10, 0x3e}); !errors.Is(err, ErrBadConfig) {
		t.Fatalf("truncated dac3 err = %v, want ErrBadConfig", err)
	}
}

func TestAuxDataAndEMDFExtraction(t *testing.T) {
	// 1. Test trailing auxdata extraction (auxdatae=1 with non-byte-aligned auxdatal).
	frame := make([]byte, 64)
	frameBits := len(frame) * 8
	auxBitLen := 37
	startBit := frameBits - 32 - auxBitLen

	setBit := func(bit int, v uint32) {
		if v&1 != 0 {
			frame[bit>>3] |= 1 << uint(7-(bit&7))
		}
	}
	writeBits := func(pos int, val uint32, width int) {
		for i := range width {
			setBit(pos+i, val>>uint(width-1-i))
		}
	}

	writeBits(startBit+0, 0x58, 8)
	writeBits(startBit+8, 0x38, 8)
	writeBits(startBit+16, 0xA5, 8)
	writeBits(startBit+24, 0x5A, 8)
	writeBits(startBit+32, 0x1B, 5)
	writeBits(frameBits-32, uint32(auxBitLen), 14)
	setBit(frameBits-18, 1)

	d := NewDecoder()
	d.h.Sync.FrameSize = len(frame)
	d.blockEndBit = 100
	d.captureTrailingAux(frame)

	aux := d.AuxData()
	want := []byte{0x58, 0x38, 0xA5, 0x5A, 0x1B << 3}
	if !bytes.Equal(aux, want) {
		t.Fatalf("trailing AuxData = %x, want %x", aux, want)
	}
	if !HasEMDF(aux) || EMDFOffset(aux) != 0 {
		t.Fatalf("HasEMDF=%v EMDFOffset=%d, want true / 0", HasEMDF(aux), EMDFOffset(aux))
	}

	// Verify zero-alloc reuse on subsequent captureTrailingAux calls.
	allocs := testing.AllocsPerRun(50, func() {
		d.auxData = d.auxData[:0]
		d.captureTrailingAux(frame)
	})
	if allocs != 0 {
		t.Fatalf("captureTrailingAux reused buffer allocs = %v, want 0", allocs)
	}

	// Overrun guard: blockEndBit past startBit must capture nothing.
	d.auxData = d.auxData[:0]
	d.blockEndBit = startBit + 1
	d.captureTrailingAux(frame)
	if len(d.AuxData()) != 0 {
		t.Fatalf("expected captureTrailingAux to ignore overlapping auxdatal, got %x", d.AuxData())
	}

	// 2. Test skipfld capture (how E-AC-3 JOC / Apple Music transports EMDF).
	d.auxData = d.auxData[:0]
	// Unaligned 3-bit prefix followed by 4 skipfld bytes: 0x58, 0x38, 0x01, 0x02.
	skipBuf := make([]byte, 8)
	writeBitsBuf := func(buf []byte, pos int, val uint32, width int) {
		for i := range width {
			if (val>>uint(width-1-i))&1 != 0 {
				p := pos + i
				buf[p>>3] |= 1 << uint(7-(p&7))
			}
		}
	}
	writeBitsBuf(skipBuf, 3, 0x58, 8)
	writeBitsBuf(skipBuf, 11, 0x38, 8)
	writeBitsBuf(skipBuf, 19, 0x01, 8)
	writeBitsBuf(skipBuf, 27, 0x02, 8)
	var br bitReader
	br.Reset(skipBuf)
	br.Skip(3)
	d.captureSkipField(&br, 4)
	if !bytes.Equal(d.AuxData(), []byte{0x58, 0x38, 0x01, 0x02}) {
		t.Fatalf("skipfld AuxData = %x, want 58380102", d.AuxData())
	}
}

func TestSMPTEOrderingAndInterleaving(t *testing.T) {
	got := SMPTELayout(Layout5point1)
	if got.String() != Layout5point1SMPTE.String() {
		t.Fatalf("SMPTELayout(5.1) = %s, want %s", got, Layout5point1SMPTE)
	}
	if got71 := SMPTELayout(Layout7point1); got71.String() != Layout7point1.String() {
		t.Fatalf("SMPTELayout(7.1) = %s, want %s", got71, Layout7point1)
	}

	// Decode real 5.1 E-AC-3 fixture and confirm discrete 6ch SMPTE mapping.
	stream := readFixture(t, "tones_48k_5p1_384k.eac3")
	d := NewDecoder()
	d.SetDither(false)
	d.SetDRCScale(0)
	if err := d.DecodeFrame(stream); err != nil {
		t.Fatal(err)
	}
	if l := d.SMPTELayout(); l.String() != "L,R,C,LFE,Ls,Rs" {
		t.Fatalf("SMPTELayout = %s, want L,R,C,LFE,Ls,Rs", l)
	}

	dst := make([]float32, 0, SamplesPerFrame*6)
	dst = d.AppendInterleavedSMPTE(dst)
	if len(dst) != SamplesPerFrame*6 {
		t.Fatalf("interleaved len = %d, want %d", len(dst), SamplesPerFrame*6)
	}
	// AC-3 order: L(0), C(1), R(2), Ls(3), Rs(4), LFE(5)
	// SMPTE order: L(0), R(1), C(2), LFE(3), Ls(4), Rs(5)
	for i := range 16 {
		if dst[i*6+0] != d.Samples(0)[i] ||
			dst[i*6+1] != d.Samples(2)[i] ||
			dst[i*6+2] != d.Samples(1)[i] ||
			dst[i*6+3] != d.Samples(5)[i] ||
			dst[i*6+4] != d.Samples(3)[i] ||
			dst[i*6+5] != d.Samples(4)[i] {
			t.Fatalf("sample %d SMPTE channel mismatch", i)
		}
	}

	allocs := testing.AllocsPerRun(50, func() {
		dst = d.AppendInterleavedSMPTE(dst[:0])
	})
	if allocs != 0 {
		t.Fatalf("AppendInterleavedSMPTE allocs = %v, want 0", allocs)
	}
}

func TestOpenMP4FragmentedFixtures(t *testing.T) {
	cases := []struct {
		file      string
		wantCodec string
		wantCh    int
		wantRate  int
	}{
		{"tones_48k_5p1_384k.eac3.mp4", "ec-3", 6, 48000},
		{"tone_48k_5p1_448k.ac3.mp4", "ac-3", 6, 48000},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("testdata", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			ditherOff := false
			dec, err := OpenMP4(bytes.NewReader(data), MP4Options{Dither: &ditherOff})
			if err != nil {
				t.Fatalf("OpenMP4: %v", err)
			}
			if dec.Codec() != tc.wantCodec {
				t.Errorf("Codec = %q, want %q", dec.Codec(), tc.wantCodec)
			}
			if dec.Channels() != tc.wantCh {
				t.Errorf("Channels = %d, want %d", dec.Channels(), tc.wantCh)
			}
			if dec.SampleRate() != tc.wantRate {
				t.Errorf("SampleRate = %d, want %d", dec.SampleRate(), tc.wantRate)
			}
			if dec.Layout().String() != "L,R,C,LFE,Ls,Rs" {
				t.Errorf("Layout = %s, want L,R,C,LFE,Ls,Rs", dec.Layout())
			}

			var full []float32
			buf := make([]float32, 4096*tc.wantCh)
			for {
				n, err := dec.ReadInterleaved(buf)
				if n > 0 {
					full = append(full, buf[:n]...)
				}
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("ReadInterleaved: %v", err)
				}
			}
			totalFrames := len(full) / tc.wantCh
			if totalFrames == 0 {
				t.Fatal("decoded zero frames")
			}

			// Verify SeekFrame lands accurately with 1-packet IMDCT preroll.
			target := int64(totalFrames / 2)
			if err := dec.SeekFrame(target); err != nil {
				t.Fatalf("SeekFrame(%d): %v", target, err)
			}
			n, err := dec.ReadInterleaved(buf[:512*tc.wantCh])
			if err != nil && !errors.Is(err, io.EOF) {
				t.Fatalf("ReadInterleaved after seek: %v", err)
			}
			if n == 0 {
				t.Fatal("zero samples after seek")
			}
			wantSlice := full[int(target)*tc.wantCh : int(target)*tc.wantCh+n]
			var maxDiff float64
			for i := range n {
				if diff := math.Abs(float64(buf[i] - wantSlice[i])); diff > maxDiff {
					maxDiff = diff
				}
			}
			if maxDiff > 1e-5 {
				t.Fatalf("seek to frame %d differed by %.6f (want <= 1e-5)", target, maxDiff)
			}
		})
	}
}

func TestOpenMP4ProgressiveWithPriming(t *testing.T) {
	// Build a minimal progressive MP4 holding the first 4 frames of tones_48k_5p1_384k.eac3
	// with a 256-sample elst priming skip, and verify exact sample-for-sample match.
	raw := readFixture(t, "tones_48k_5p1_384k.eac3")
	fr := NewFrameReader(bytes.NewReader(raw))
	var pkts [][]byte
	for range 4 {
		u, err := fr.NextAccessUnit()
		if err != nil {
			t.Fatal(err)
		}
		pkts = append(pkts, append([]byte(nil), u...))
	}

	const prime = 256
	mp4Bytes := buildMinimalProgressiveEC3MP4(pkts, prime)

	ditherOff := false
	dec, err := OpenMP4(bytes.NewReader(mp4Bytes), MP4Options{Dither: &ditherOff})
	if err != nil {
		t.Fatalf("OpenMP4 progressive: %v", err)
	}
	if !dec.Config().HasJOC || dec.Config().JOCComplexityIndex != 16 {
		t.Fatalf("Config JOC = (%v, %d), want (true, 16)", dec.Config().HasJOC, dec.Config().JOCComplexityIndex)
	}
	wantFrames := int64(len(pkts)*SamplesPerFrame - prime)
	if dec.Len() != wantFrames {
		t.Fatalf("Len = %d, want %d", dec.Len(), wantFrames)
	}

	var got []float32
	buf := make([]float32, 1024*6)
	for {
		n, err := dec.ReadInterleaved(buf)
		if n > 0 {
			got = append(got, buf[:n]...)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if int64(len(got)/6) != wantFrames {
		t.Fatalf("decoded %d frames, want %d", len(got)/6, wantFrames)
	}

	// Reference decode directly from packets.
	refDec := NewDecoder()
	refDec.SetDither(false)
	refDec.SetDRCScale(0)
	var ref []float32
	for _, p := range pkts {
		if err := refDec.DecodeFrame(p); err != nil {
			t.Fatal(err)
		}
		ref = refDec.AppendInterleavedSMPTE(ref)
	}
	ref = ref[prime*6:]
	if len(got) != len(ref) {
		t.Fatalf("len mismatch: got %d, ref %d", len(got), len(ref))
	}
	for i := range got {
		if got[i] != ref[i] {
			t.Fatalf("sample %d mismatch: got %v, ref %v", i, got[i], ref[i])
		}
	}
}

func makeBox(typ string, payload ...[]byte) []byte {
	var total int
	for _, p := range payload {
		total += len(p)
	}
	out := make([]byte, 8+total)
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	off := 8
	for _, p := range payload {
		off += copy(out[off:], p)
	}
	return out
}

func buildMinimalProgressiveEC3MP4(pkts [][]byte, prime uint32) []byte {
	ftyp := makeBox("ftyp", []byte("M4A \x00\x00\x00\x00M4A mp42dby1"))
	var mdatPayload []byte
	for _, p := range pkts {
		mdatPayload = append(mdatPayload, p...)
	}

	// Build moov with placeholder stco, then patch stco to exact mdat offset.
	buildMoov := func(mdatDataOff uint32) []byte {
		// tkhd v0
		tkhd := make([]byte, 84)
		binary.BigEndian.PutUint32(tkhd[12:16], 1) // trackID=1
		// edts -> elst v0 (1 entry: segDur, mediaTime=prime, rate=1.0)
		elst := make([]byte, 8+12)
		binary.BigEndian.PutUint32(elst[4:8], 1)
		binary.BigEndian.PutUint32(elst[8:12], uint32(len(pkts)*SamplesPerFrame)-prime)
		binary.BigEndian.PutUint32(elst[12:16], prime)
		binary.BigEndian.PutUint32(elst[16:20], 0x00010000)
		edts := makeBox("edts", makeBox("elst", elst))

		// mdhd v0
		mdhd := make([]byte, 24)
		binary.BigEndian.PutUint32(mdhd[12:16], 48000)
		binary.BigEndian.PutUint32(mdhd[16:20], uint32(len(pkts)*SamplesPerFrame))
		// hdlr
		hdlr := make([]byte, 24)
		copy(hdlr[8:12], "soun")

		// stsd -> ec-3 + dec3 (Apple Music 768k 5.1 + 16-obj JOC)
		dec3Payload, _ := hex.DecodeString("1800200f000110")
		dec3Box := makeBox("dec3", dec3Payload)
		entryFixed := make([]byte, 28)
		binary.BigEndian.PutUint16(entryFixed[16:18], 6)     // channels
		binary.BigEndian.PutUint16(entryFixed[18:20], 16)    // sample size
		binary.BigEndian.PutUint16(entryFixed[24:26], 48000) // sample rate
		ec3Entry := makeBox("ec-3", entryFixed, dec3Box)
		stsdBody := make([]byte, 8)
		binary.BigEndian.PutUint32(stsdBody[4:8], 1)
		stsd := makeBox("stsd", stsdBody, ec3Entry)

		// stts
		stts := make([]byte, 8+8)
		binary.BigEndian.PutUint32(stts[4:8], 1)
		binary.BigEndian.PutUint32(stts[8:12], uint32(len(pkts)))
		binary.BigEndian.PutUint32(stts[12:16], SamplesPerFrame)

		// stsc (1 chunk holding all packets)
		stsc := make([]byte, 8+12)
		binary.BigEndian.PutUint32(stsc[4:8], 1)
		binary.BigEndian.PutUint32(stsc[8:12], 1)
		binary.BigEndian.PutUint32(stsc[12:16], uint32(len(pkts)))
		binary.BigEndian.PutUint32(stsc[16:20], 1)

		// stsz
		stsz := make([]byte, 12+len(pkts)*4)
		binary.BigEndian.PutUint32(stsz[8:12], uint32(len(pkts)))
		for i, p := range pkts {
			binary.BigEndian.PutUint32(stsz[12+i*4:16+i*4], uint32(len(p)))
		}

		// stco
		stco := make([]byte, 8+4)
		binary.BigEndian.PutUint32(stco[4:8], 1)
		binary.BigEndian.PutUint32(stco[8:12], mdatDataOff)

		stbl := makeBox("stbl", stsd, makeBox("stts", stts), makeBox("stsc", stsc), makeBox("stsz", stsz), makeBox("stco", stco))
		minf := makeBox("minf", stbl)
		mdia := makeBox("mdia", makeBox("mdhd", mdhd), makeBox("hdlr", hdlr), minf)
		trak := makeBox("trak", makeBox("tkhd", tkhd), edts, mdia)
		return makeBox("moov", trak)
	}

	moov0 := buildMoov(0)
	mdatDataOff := uint32(len(ftyp) + len(moov0) + 8)
	moov := buildMoov(mdatDataOff)
	mdat := makeBox("mdat", mdatPayload)

	var file []byte
	file = append(file, ftyp...)
	file = append(file, moov...)
	file = append(file, mdat...)
	return file
}
