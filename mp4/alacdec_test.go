package mp4

import (
	"fmt"
	"math"
	"math/rand/v2"
	"os/exec"
	"slices"
	"testing"
	"unsafe"
)

func TestALACDecodeRiceHotParityExhaustive(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261231, 4242))

	const sentinel int32 = 0x5A5A5A5A
	wantOut := make([]int32, 600)
	gotOut := make([]int32, 600)

	check := func(name string, buf []byte, pos, rem, bps, limit int, history, riceMult uint32) {
		t.Helper()
		fastBitLimit := (len(buf) - 8) * 8
		basePtr := unsafe.Pointer(unsafe.SliceData(buf))

		allocN := max(rem, 0) + 4
		wBuf := wantOut[:allocN]
		gBuf := gotOut[:allocN]
		for i := range wBuf {
			wBuf[i] = sentinel
			gBuf[i] = sentinel
		}

		wPos, wRem, wHist, wZero := decodeALACRiceHotPureGo(basePtr, unsafe.Pointer(unsafe.SliceData(wBuf)), pos, fastBitLimit, rem, bps, limit, history, riceMult)
		gPos, gRem, gHist, gZero := decodeALACRiceHot(basePtr, unsafe.Pointer(unsafe.SliceData(gBuf)), pos, fastBitLimit, rem, bps, limit, history, riceMult)
		if gPos != wPos || gRem != wRem || gHist != wHist || gZero != wZero {
			t.Fatalf("%s state mismatch (pos=%d fastLimit=%d rem=%d bps=%d limit=%d hist=%#x mult=%#x):\n  got  =(pos=%d rem=%d hist=%#x zero=%v)\n  want =(pos=%d rem=%d hist=%#x zero=%v)",
				name, pos, fastBitLimit, rem, bps, limit, history, riceMult,
				gPos, gRem, gHist, gZero, wPos, wRem, wHist, wZero)
		}
		if !slices.Equal(gBuf, wBuf) {
			for i := range wBuf {
				if gBuf[i] != wBuf[i] {
					t.Fatalf("%s output[%d] mismatch (pos=%d rem=%d bps=%d limit=%d hist=%#x mult=%#x): got=%d (%#x), want=%d (%#x)",
						name, i, pos, rem, bps, limit, history, riceMult, gBuf[i], uint32(gBuf[i]), wBuf[i], uint32(wBuf[i]))
				}
			}
		}
	}

	// 1. Entry boundary conditions: rem <= 0, pos > fastBitLimit, pos == fastBitLimit.
	minBuf := make([]byte, 8)
	for _, pos := range []int{0, 1, 7, 8} {
		for _, rem := range []int{-1, 0, 1, 2, 5} {
			check("minbuf", minBuf, pos, rem, 16, 14, 10, 40)
		}
	}

	// 2. Extreme bit patterns across bps, limit, bit offsets, and uint32 wraparound edges.
	patterns := [][]byte{
		make([]byte, 64),
		func() []byte {
			b := make([]byte, 64)
			for i := range b {
				b[i] = 0xff
			}
			return b
		}(),
		func() []byte {
			b := make([]byte, 64)
			for i := range b {
				b[i] = 0xfe
			}
			return b
		}(),
		func() []byte {
			b := make([]byte, 64)
			for i := range b {
				b[i] = 0xaa
			}
			return b
		}(),
		func() []byte {
			b := make([]byte, 64)
			for i := range b {
				b[i] = 0x55
			}
			return b
		}(),
		func() []byte {
			b := make([]byte, 64)
			for i := range b {
				b[i] = 0x7f
			}
			return b
		}(),
		func() []byte {
			b := make([]byte, 64)
			for i := 0; i < len(b); i += 2 {
				b[i] = 0xff
				if (i/2)%2 == 0 {
					b[i+1] = 0x00
				} else {
					b[i+1] = 0x80
				}
			}
			return b
		}(),
	}
	histories := []uint32{0, 1, 127, 128, 511, 512, 0xffff, 0x10000, 0x7fffffff, 0x80000000, 0xfffffa00, 0xffffffff}
	mults := []uint32{0, 1, 40, 446, 0x10000, 0xffffffff}

	for pi, buf := range patterns {
		for _, bps := range []int{1, 2, 8, 16, 17, 24, 25, 31, 32} {
			for _, limit := range []int{1, 2, 7, 14, 23, 30, 31} {
				for bitOff := 0; bitOff < 8; bitOff++ {
					h := histories[(pi+bps+limit+bitOff)%len(histories)]
					m := mults[(pi+bps+bitOff)%len(mults)]
					check("pattern", buf, bitOff, 200, bps, limit, h, m)
				}
			}
		}
	}

	// 3. Exhaustive sweep over all bps (1..32) and limit (1..31).
	randBuf := make([]byte, 256)
	for i := range randBuf {
		randBuf[i] = byte(rng.Uint32())
	}
	for bps := 1; bps <= 32; bps++ {
		for limit := 1; limit <= 31; limit++ {
			check("sweep", randBuf, rng.IntN(16), 300, bps, limit, histories[rng.IntN(len(histories))], mults[rng.IntN(len(mults))])
		}
	}

	// 4. Random fuzz: 10,000 trials covering normal ALAC ranges and full uint32 wraparound.
	fuzzBuf := make([]byte, 512)
	for trial := range 10000 {
		n := 8 + rng.IntN(len(fuzzBuf)-8)
		sub := fuzzBuf[:n]
		for i := 0; i < n; i++ {
			sub[i] = byte(rng.Uint32())
		}
		pos := rng.IntN((n-8)*8 + 8)
		rem := rng.IntN(500)
		bps := 1 + rng.IntN(32)
		limit := 1 + rng.IntN(31)
		var hist, mult uint32
		if trial%4 == 0 {
			hist = rng.Uint32()
			mult = rng.Uint32()
		} else {
			hist = uint32(rng.IntN(0x20000))
			mult = uint32(rng.IntN(512))
		}
		check("fuzz", sub, pos, rem, bps, limit, hist, mult)
	}
}

func BenchmarkDecodeALACRiceHot(b *testing.B) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		b.Skip("ffmpeg not available")
	}
	variants := []struct {
		name string
		fn   func(unsafe.Pointer, unsafe.Pointer, int, int, int, int, int, uint32, uint32) (int, int, uint32, bool)
	}{
		{"purego", decodeALACRiceHotPureGo},
		{"active", decodeALACRiceHot},
	}

	for _, tc := range []struct {
		name       string
		sampleRate int
		sampleFmt  string
	}{
		{"44.1k-16b", 44100, "s16p"},
		{"96k-24b", 96000, "s32p"},
		{"192k-24b", 192000, "s32p"},
	} {
		blocks, totalBytes := extractALACRiceBlocks(b, "6", tc.sampleRate, tc.sampleFmt)
		out := make([]int32, 8192)
		outPtr := unsafe.Pointer(unsafe.SliceData(out))
		for _, v := range variants {
			b.Run(tc.name+"/"+v.name, func(b *testing.B) {
				b.SetBytes(totalBytes)
				b.ReportAllocs()
				var sink int
				for b.Loop() {
					for i := range blocks {
						blk := &blocks[i]
						fl := (len(blk.pkt) - 8) * 8
						if fl < 0 {
							continue
						}
						p, _, _, _ := v.fn(
							unsafe.Pointer(unsafe.SliceData(blk.pkt)), outPtr,
							blk.pos, fl, blk.samples, blk.bps, blk.limit,
							blk.initHist, blk.riceMult,
						)
						sink += p
					}
				}
				if sink == 0 {
					b.Fatal("unexpected zero sink")
				}
			})
		}
	}
}

func BenchmarkDecodeALACRiceInto(b *testing.B) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		b.Skip("ffmpeg not available")
	}
	for _, tc := range []struct {
		name       string
		sampleRate int
		sampleFmt  string
	}{
		{"44.1k-16b", 44100, "s16p"},
		{"96k-24b", 96000, "s32p"},
		{"192k-24b", 192000, "s32p"},
	} {
		blocks, totalBytes := extractALACRiceBlocks(b, "6", tc.sampleRate, tc.sampleFmt)
		out := make([]int32, 8192)
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(totalBytes)
			b.ReportAllocs()
			for b.Loop() {
				for i := range blocks {
					blk := &blocks[i]
					br := fastALACBitReader{
						buf:       blk.pkt,
						totalBits: len(blk.pkt) * 8,
						pos:       blk.pos,
					}
					params := ALACParams{
						RiceInitialHistory: uint8(blk.initHist),
						RiceLimit:          uint8(blk.limit),
					}
					if err := decodeALACRiceInto(&br, out[:blk.samples], blk.samples, blk.bps, blk.riceMult, &params); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

func TestALACLPCPredictParityExhaustive(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261231, 9001))

	const sentinel int32 = 0x5A5A5A5A
	check := func(name string, errBuf []int32, coefs []int16, lpcQuant, bps int) {
		t.Helper()
		n := len(errBuf)
		want := make([]int32, n+4)
		got := make([]int32, n+4)
		for i := range want {
			want[i] = sentinel
			got[i] = sentinel
		}
		origCoefs := slices.Clone(coefs)
		origErr := slices.Clone(errBuf)

		alacLPCPredictPureGo(want[:n], errBuf, coefs, lpcQuant, bps)
		alacLPCPredictInto(got[:n], errBuf, coefs, lpcQuant, bps)

		if !slices.Equal(coefs, origCoefs) {
			t.Fatalf("%s mutated coefs", name)
		}
		if !slices.Equal(errBuf, origErr) {
			t.Fatalf("%s mutated errBuf", name)
		}
		if !slices.Equal(got, want) {
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("%s mismatch at idx=%d (order=%d n=%d q=%d bps=%d): got=%d (%#x), want=%d (%#x)",
						name, i, len(coefs), n, lpcQuant, bps, got[i], uint32(got[i]), want[i], uint32(want[i]))
				}
			}
		}
	}

	// 1. All orders 0..31 with edge lengths, bit depths, and quantization shifts.
	for order := 0; order <= 31; order++ {
		coefs := make([]int16, order)
		for j := range coefs {
			coefs[j] = int16(rng.IntN(4000) - 2000)
		}
		for _, n := range []int{0, 1, order, order + 1, order + 2, order + 5, 64} {
			if n < 0 {
				continue
			}
			errBuf := make([]int32, n)
			for i := range errBuf {
				errBuf[i] = int32(rng.IntN(2000) - 1000)
			}
			for _, tc := range []struct{ q, bps int }{
				{1, 16}, {9, 17}, {9, 25}, {15, 24}, {4, 8}, {1, 31}, {9, 32},
			} {
				check(fmt.Sprintf("order%d_n%d", order, n), errBuf, coefs, tc.q, tc.bps)
			}
		}
	}

	// 2. Focused stress on SIMD orders (4, 6, 8, 10, 12):
	//    - int16 coefficient wraparound (+32767 / -32768)
	//    - early-stop boundaries (e = 0, ±1, ±2, ±small, MaxInt32, MinInt32)
	//    - extreme amplitudes (±(2^23-1), ±(2^15-1), ±(2^30-1))
	//    - all-zero diffs and alternating +/- signs
	for _, order := range []int{4, 5, 6, 8, 10, 12} {
		// 2a. int16 wraparound test: coefs start at ±32767/-32768 and adapt continuously.
		wrapCoefs := make([]int16, order)
		for j := range wrapCoefs {
			switch j % 4 {
			case 0:
				wrapCoefs[j] = math.MaxInt16
			case 1:
				wrapCoefs[j] = math.MinInt16
			case 2:
				wrapCoefs[j] = math.MaxInt16 - 1
			case 3:
				wrapCoefs[j] = math.MinInt16 + 1
			}
		}
		wrapErr := make([]int32, 256)
		for i := range wrapErr {
			switch i % 7 {
			case 0:
				wrapErr[i] = 1
			case 1:
				wrapErr[i] = -1
			case 2:
				wrapErr[i] = 0
			case 3:
				wrapErr[i] = 1000
			case 4:
				wrapErr[i] = -1000
			case 5:
				wrapErr[i] = math.MaxInt32
			case 6:
				wrapErr[i] = math.MinInt32
			}
		}
		safeCoefs := make([]int16, order)
		for j := range safeCoefs {
			safeCoefs[j] = int16((order - j) * 200)
			if j%2 == 1 {
				safeCoefs[j] = -safeCoefs[j]
			}
		}
		for _, q := range []int{1, 2, 5, 9, 12, 15} {
			for _, bps := range []int{16, 17, 24, 25, 31, 32} {
				check(fmt.Sprintf("wrap_o%d_q%d_b%d", order, q, bps), wrapErr, wrapCoefs, q, bps)
				check(fmt.Sprintf("safe_minint_o%d_q%d_b%d", order, q, bps), wrapErr, safeCoefs, q, bps)
			}
		}

		// 2b. Extreme amplitudes + early-stop precision sweep.
		for _, amp := range []int32{(1 << 15) - 1, (1 << 23) - 1, (1 << 24) - 1} {
			errBuf := make([]int32, 512)
			for i := range errBuf {
				switch i % 10 {
				case 0:
					errBuf[i] = amp
				case 1:
					errBuf[i] = -amp
				case 2:
					errBuf[i] = 0
				case 3:
					errBuf[i] = 1
				case 4:
					errBuf[i] = -1
				case 5:
					errBuf[i] = 2
				case 6:
					errBuf[i] = -2
				default:
					errBuf[i] = int32(rng.IntN(int(amp)*2+1)) - amp
				}
			}
			coefs := make([]int16, order)
			for j := range coefs {
				coefs[j] = int16(rng.IntN(65536) - 32768)
			}
			for _, q := range []int{1, 4, 9, 15} {
				check(fmt.Sprintf("amp_o%d_q%d", order, q), errBuf, coefs, q, 25)
			}
		}

		// 2c. 500 random trials per SIMD order across all valid qShift (1..15) and bps (8..32).
		errBuf := make([]int32, 128)
		coefs := make([]int16, order)
		for trial := range 500 {
			q := 1 + rng.IntN(15)
			bps := 8 + rng.IntN(25) // 8..32
			for j := range coefs {
				coefs[j] = int16(rng.Uint32())
			}
			scale := int64(1) << min(bps-1, 24)
			for i := range errBuf {
				switch trial % 5 {
				case 0:
					errBuf[i] = int32(rng.IntN(17) - 8) // tiny residuals hitting early-stop constantly
				case 1:
					errBuf[i] = int32(rng.Int64N(scale*2) - scale)
				case 2:
					errBuf[i] = int32(rng.Uint32()) // full int32 range including MinInt32/MaxInt32
				default:
					errBuf[i] = int32(rng.IntN(1025) - 512)
				}
			}
			check(fmt.Sprintf("rand_o%d_t%d", order, trial), errBuf, coefs, q, bps)
		}
	}
}

func BenchmarkALACLPCPredict(b *testing.B) {
	const frameN = 4096
	rng := rand.New(rand.NewPCG(42, 2026))
	errBuf := make([]int32, frameN)
	// Realistic 16/24-bit ALAC audio residuals (zero-mean, mixed small/medium
	// prediction error with realistic signal dynamics & qShift = 6, matching
	// real FFmpeg / Apple Music ALAC frames).
	for i := range errBuf {
		v := int32(rng.IntN(4097) - 2048)
		if i%8 == 0 {
			v *= 4
		}
		errBuf[i] = v
	}
	out := make([]int32, frameN)

	for _, order := range []int{4, 5, 6, 8, 10, 12} {
		coefs := make([]int16, order)
		for j := range coefs {
			coefs[j] = int16((order - j) * 200)
			if j%2 == 1 {
				coefs[j] = -coefs[j]
			}
		}
		for _, variant := range []struct {
			name string
			fn   func(out, errBuf []int32, coefs []int16, lpcQuant, bps int)
		}{
			{"purego", alacLPCPredictPureGo},
			{"active", alacLPCPredictInto},
		} {
			b.Run(fmt.Sprintf("order%d/%s", order, variant.name), func(b *testing.B) {
				b.SetBytes(frameN * 4)
				b.ReportAllocs()
				for b.Loop() {
					variant.fn(out, errBuf, coefs, 6, 17)
				}
			})
		}
	}
}

func TestALACLPCPredictStereoParityExhaustive(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261231, 6666))
	const sentinel int32 = 0x5A5A5A5A

	check := func(name string, err0, err1 []int32, coef0, coef1 []int16, q0, q1, bps int) {
		t.Helper()
		n := len(err0)
		w0, w1 := make([]int32, n+4), make([]int32, n+4)
		g0, g1 := make([]int32, n+4), make([]int32, n+4)
		for i := range w0 {
			w0[i], w1[i], g0[i], g1[i] = sentinel, sentinel, sentinel, sentinel
		}
		alacLPCPredictPureGo(w0[:n], err0, coef0, q0, bps)
		alacLPCPredictPureGo(w1[:n], err1, coef1, q1, bps)
		alacLPCPredictStereoInto(g0[:n], g1[:n], err0, err1, coef0, coef1, q0, q1, bps)
		if !slices.Equal(g0, w0) || !slices.Equal(g1, w1) {
			for i := range w0 {
				if g0[i] != w0[i] {
					t.Fatalf("%s ch0 mismatch idx=%d (q0=%d q1=%d bps=%d): got=%d (%#x) want=%d (%#x)",
						name, i, q0, q1, bps, g0[i], uint32(g0[i]), w0[i], uint32(w0[i]))
				}
				if g1[i] != w1[i] {
					t.Fatalf("%s ch1 mismatch idx=%d (q0=%d q1=%d bps=%d): got=%d (%#x) want=%d (%#x)",
						name, i, q0, q1, bps, g1[i], uint32(g1[i]), w1[i], uint32(w1[i]))
				}
			}
		}
	}

	// 1. Edge lengths + mismatched orders + q0 != q1.
	for _, n := range []int{0, 1, 6, 7, 8, 9, 32, 128} {
		err0 := make([]int32, n)
		err1 := make([]int32, n)
		for i := range n {
			err0[i] = int32(rng.IntN(4097) - 2048)
			err1[i] = int32(rng.IntN(4097) - 2048)
		}
		c0 := []int16{1200, -900, 600, -400, 200, -100}
		c1 := []int16{-1100, 850, -500, 350, -150, 75}
		for _, pair := range [][2]int{{1, 15}, {6, 6}, {6, 9}, {9, 4}, {15, 1}} {
			for _, bps := range []int{8, 16, 17, 24, 25, 31, 32} {
				check(fmt.Sprintf("edge_n%d_q%d_%d_b%d", n, pair[0], pair[1], bps), err0, err1, c0, c1, pair[0], pair[1], bps)
			}
		}
	}

	// 2. Asymmetric cold-tail triggering (ch0 huge e, ch1 tiny e, and vice versa),
	//    plus int16 wraparound on 0, 1, or both channels, and MinInt32/MaxInt32/0.
	cSafe := []int16{1000, -800, 600, -400, 200, -100}
	cWrap := []int16{math.MaxInt16, math.MinInt16, math.MaxInt16 - 1, math.MinInt16 + 1, 32760, -32760}
	errCold := make([]int32, 256)
	errHot := make([]int32, 256)
	for i := range errCold {
		switch i % 8 {
		case 0:
			errCold[i] = (1 << 23) - 1
			errHot[i] = 0
		case 1:
			errCold[i] = -((1 << 23) - 1)
			errHot[i] = 1
		case 2:
			errCold[i] = math.MaxInt32
			errHot[i] = -1
		case 3:
			errCold[i] = math.MinInt32
			errHot[i] = 2
		default:
			errCold[i] = int32(rng.IntN(200000) - 100000)
			errHot[i] = int32(rng.IntN(5) - 2)
		}
	}
	for _, tc := range []struct {
		name   string
		e0, e1 []int32
		c0, c1 []int16
	}{
		{"cold_hot_safe", errCold, errHot, cSafe, cSafe},
		{"hot_cold_safe", errHot, errCold, cSafe, cSafe},
		{"cold_cold_safe", errCold, errCold, cSafe, cSafe},
		{"wrap_ch0_only", errCold, errHot, cWrap, cSafe},
		{"wrap_ch1_only", errHot, errCold, cSafe, cWrap},
		{"wrap_both", errCold, errCold, cWrap, cWrap},
	} {
		for _, q0 := range []int{1, 6, 9, 15} {
			for _, q1 := range []int{1, 5, 12, 15} {
				check(tc.name, tc.e0, tc.e1, tc.c0, tc.c1, q0, q1, 17)
			}
		}
	}

	// 3. 500 random trials across all valid q0, q1 (1..15) and bps (8..32).
	err0 := make([]int32, 128)
	err1 := make([]int32, 128)
	c0 := make([]int16, 6)
	c1 := make([]int16, 6)
	for trial := range 500 {
		q0 := 1 + rng.IntN(15)
		q1 := 1 + rng.IntN(15)
		bps := 8 + rng.IntN(25)
		for j := range 6 {
			c0[j] = int16(rng.IntN(4000) - 2000)
			c1[j] = int16(rng.IntN(4000) - 2000)
		}
		for i := range err0 {
			if trial%3 == 0 {
				err0[i] = int32(rng.Uint32())
				err1[i] = int32(rng.Uint32())
			} else {
				err0[i] = int32(rng.IntN(4097) - 2048)
				err1[i] = int32(rng.IntN(4097) - 2048)
			}
		}
		check(fmt.Sprintf("rand_%d", trial), err0, err1, c0, c1, q0, q1, bps)
	}
}

func BenchmarkALACLPCPredictStereo(b *testing.B) {
	const frameN = 4096
	rng := rand.New(rand.NewPCG(42, 2026))
	err0 := make([]int32, frameN)
	err1 := make([]int32, frameN)
	for i := range frameN {
		err0[i] = int32(rng.IntN(2049) - 1024)
		err1[i] = int32(rng.IntN(2049) - 1024)
	}
	out0 := make([]int32, frameN)
	out1 := make([]int32, frameN)
	c0 := []int16{1200, -1000, 800, -600, 400, -200}
	c1 := []int16{1100, -900, 700, -500, 300, -150}

	b.Run("order6/purego", func(b *testing.B) {
		b.SetBytes(frameN * 8)
		b.ReportAllocs()
		for b.Loop() {
			alacLPCPredictPureGo(out0, err0, c0, 6, 17)
			alacLPCPredictPureGo(out1, err1, c1, 6, 17)
		}
	})
	b.Run("order6/active", func(b *testing.B) {
		b.SetBytes(frameN * 8)
		b.ReportAllocs()
		for b.Loop() {
			alacLPCPredictStereoInto(out0, out1, err0, err1, c0, c1, 6, 6, 17)
		}
	})
}

func TestALACFinishElementParityExhaustive(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261231, 7777))
	const sentinel int32 = 0x5A5A5A5A

	lengths := []int{0, 1, 2, 7, 8, 9, 15, 16, 17, 31, 32, 33, 64, 65, 257}
	extShifts := []uint{0, 8, 12, 16, 24}
	mixBitsList := []uint{0, 1, 2, 8, 15, 31}
	mixResList := []int32{-128, -40, -1, 0, 1, 40, 127}

	for _, n := range lengths {
		c0 := make([]int32, n)
		c1 := make([]int32, n)
		for i := range n {
			switch i % 8 {
			case 0:
				c0[i], c1[i] = (1<<15)-1, -(1 << 15)
			case 1:
				c0[i], c1[i] = (1<<23)-1, -(1 << 23)
			case 2:
				c0[i], c1[i] = math.MaxInt32, math.MinInt32
			default:
				c0[i] = int32(rng.Uint32())
				c1[i] = int32(rng.Uint32())
			}
		}

		// Tightly sized extra buffer (zero slack beyond last valid byte) to catch OOB loads.
		for bitOff := 0; bitOff < 8; bitOff++ {
			for _, extShift := range extShifts {
				// Mono extraBits=0
				if bitOff == 0 {
					w0 := make([]int32, n+4)
					g0 := make([]int32, n+4)
					for i := range w0 {
						w0[i], g0[i] = sentinel, sentinel
					}
					alacFinishMono0PureGo(w0[:n], c0, extShift)
					alacFinishMono0(g0[:n], c0, extShift)
					if !slices.Equal(g0, w0) {
						t.Fatalf("mono0 mismatch n=%d extShift=%d", n, extShift)
					}
				}

				// Mono extraBits=8
				monoBytes := (bitOff + n*8 + 7) / 8
				if monoBytes == 0 {
					monoBytes = 1
				}
				monoBuf := make([]byte, monoBytes)
				for i := range monoBuf {
					monoBuf[i] = byte(rng.Uint32())
				}
				w0 := make([]int32, n+4)
				g0 := make([]int32, n+4)
				for i := range w0 {
					w0[i], g0[i] = sentinel, sentinel
				}
				alacFinishMonoExtra8PureGo(w0[:n], c0, monoBuf, bitOff, extShift)
				alacFinishMonoExtra8(g0[:n], c0, monoBuf, bitOff, extShift)
				if !slices.Equal(g0, w0) {
					t.Fatalf("monoExtra8 mismatch n=%d bitOff=%d extShift=%d", n, bitOff, extShift)
				}

				// Stereo extraBits=0 & extraBits=8
				stereoBytes := (bitOff + n*16 + 7) / 8
				if stereoBytes == 0 {
					stereoBytes = 1
				}
				stereoBuf := make([]byte, stereoBytes)
				for i := range stereoBuf {
					stereoBuf[i] = byte(rng.Uint32())
				}
				for _, mixRes := range mixResList {
					mixBits := mixBitsList[(n+bitOff+int(extShift)+int(mixRes+128))%len(mixBitsList)]
					if bitOff == 0 {
						wL, wR := make([]int32, n+4), make([]int32, n+4)
						gL, gR := make([]int32, n+4), make([]int32, n+4)
						for i := range wL {
							wL[i], wR[i], gL[i], gR[i] = sentinel, sentinel, sentinel, sentinel
						}
						alacFinishStereo0PureGo(wL[:n], wR[:n], c0, c1, mixBits, mixRes, extShift)
						alacFinishStereo0(gL[:n], gR[:n], c0, c1, mixBits, mixRes, extShift)
						if !slices.Equal(gL, wL) || !slices.Equal(gR, wR) {
							t.Fatalf("stereo0 mismatch n=%d mixBits=%d mixRes=%d extShift=%d", n, mixBits, mixRes, extShift)
						}
					}

					wL, wR := make([]int32, n+4), make([]int32, n+4)
					gL, gR := make([]int32, n+4), make([]int32, n+4)
					for i := range wL {
						wL[i], wR[i], gL[i], gR[i] = sentinel, sentinel, sentinel, sentinel
					}
					alacFinishStereoExtra8PureGo(wL[:n], wR[:n], c0, c1, stereoBuf, bitOff, mixBits, mixRes, extShift)
					alacFinishStereoExtra8(gL[:n], gR[:n], c0, c1, stereoBuf, bitOff, mixBits, mixRes, extShift)
					if !slices.Equal(gL, wL) || !slices.Equal(gR, wR) {
						t.Fatalf("stereoExtra8 mismatch n=%d bitOff=%d mixBits=%d mixRes=%d extShift=%d", n, bitOff, mixBits, mixRes, extShift)
					}
				}
			}
		}
	}
}

func BenchmarkALACFinishStereo(b *testing.B) {
	const frameN = 4096
	rng := rand.New(rand.NewPCG(123, 456))
	c0 := make([]int32, frameN)
	c1 := make([]int32, frameN)
	out0 := make([]int32, frameN)
	out1 := make([]int32, frameN)
	buf := make([]byte, frameN*2+4)
	for i := range frameN {
		c0[i] = int32(rng.IntN(65536) - 32768)
		c1[i] = int32(rng.IntN(65536) - 32768)
	}
	for i := range buf {
		buf[i] = byte(rng.Uint32())
	}

	b.Run("16bit/purego", func(b *testing.B) {
		b.SetBytes(frameN * 8)
		b.ReportAllocs()
		for b.Loop() {
			alacFinishStereo0PureGo(out0, out1, c0, c1, 2, 1, 16)
		}
	})
	b.Run("16bit/active", func(b *testing.B) {
		b.SetBytes(frameN * 8)
		b.ReportAllocs()
		for b.Loop() {
			alacFinishStereo0(out0, out1, c0, c1, 2, 1, 16)
		}
	})
	b.Run("24bit_aligned/purego", func(b *testing.B) {
		b.SetBytes(frameN * 8)
		b.ReportAllocs()
		for b.Loop() {
			alacFinishStereoExtra8PureGo(out0, out1, c0, c1, buf, 0, 2, 1, 8)
		}
	})
	b.Run("24bit_aligned/active", func(b *testing.B) {
		b.SetBytes(frameN * 8)
		b.ReportAllocs()
		for b.Loop() {
			alacFinishStereoExtra8(out0, out1, c0, c1, buf, 0, 2, 1, 8)
		}
	})
	b.Run("24bit_unaligned/purego", func(b *testing.B) {
		b.SetBytes(frameN * 8)
		b.ReportAllocs()
		for b.Loop() {
			alacFinishStereoExtra8PureGo(out0, out1, c0, c1, buf, 3, 2, 1, 8)
		}
	})
	b.Run("24bit_unaligned/active", func(b *testing.B) {
		b.SetBytes(frameN * 8)
		b.ReportAllocs()
		for b.Loop() {
			alacFinishStereoExtra8(out0, out1, c0, c1, buf, 3, 2, 1, 8)
		}
	})
}

func FuzzALACDecodeKernels(f *testing.F) {
	f.Add([]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0xff, 0x80, 0x00, 0x55, 0xaa, 0xfe, 0x11, 0x22}, uint8(6), uint8(9), uint8(17), uint8(3), int8(1))
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 0x00, 0x00, 0x00, 0x00, 0x7f, 0x80, 0x01, 0xfe, 0xaa, 0x55, 0x33, 0xcc}, uint8(12), uint8(1), uint8(25), uint8(0), int8(-40))
	f.Fuzz(func(t *testing.T, data []byte, orderB, qShiftB, bpsB, bitOffB uint8, mixResB int8) {
		// 1. Fuzz Rice hot decode parity.
		if len(data) >= 16 {
			fastBitLimit := (len(data) - 8) * 8
			pos := int(bitOffB) % (fastBitLimit + 8)
			rem := 1 + int(orderB)%128
			bps := 1 + int(bpsB)%32
			limit := 1 + int(qShiftB)%31
			hist := uint32(data[0]) | uint32(data[1])<<8
			mult := uint32(data[2])
			wOut := make([]int32, rem)
			gOut := make([]int32, rem)
			base := unsafe.Pointer(unsafe.SliceData(data))
			wPos, wRem, wHist, wZero := decodeALACRiceHotPureGo(base, unsafe.Pointer(unsafe.SliceData(wOut)), pos, fastBitLimit, rem, bps, limit, hist, mult)
			gPos, gRem, gHist, gZero := decodeALACRiceHot(base, unsafe.Pointer(unsafe.SliceData(gOut)), pos, fastBitLimit, rem, bps, limit, hist, mult)
			if gPos != wPos || gRem != wRem || gHist != wHist || gZero != wZero || !slices.Equal(gOut, wOut) {
				t.Fatalf("Rice fuzz mismatch")
			}
		}

		// 2. Fuzz LPC prediction parity across all orders 0..31.
		order := int(orderB) & 31
		qShift := 1 + int(qShiftB)%15
		bps := 8 + int(bpsB)%25
		n := order + 2 + len(data)
		if n > 256 {
			n = 256
		}
		errBuf := make([]int32, n)
		for i := range n {
			if len(data) > 0 {
				b0 := data[i%len(data)]
				b1 := data[(i+1)%len(data)]
				errBuf[i] = int32(int16(uint16(b0) | uint16(b1)<<8))
			}
		}
		coefs := make([]int16, order)
		for j := range order {
			if len(data) > 0 {
				coefs[j] = int16(uint16(data[j%len(data)]) | uint16(data[(j+3)%len(data)])<<8)
			}
		}
		wLPC := make([]int32, n)
		gLPC := make([]int32, n)
		alacLPCPredictPureGo(wLPC, errBuf, coefs, qShift, bps)
		alacLPCPredictInto(gLPC, errBuf, coefs, qShift, bps)
		if !slices.Equal(gLPC, wLPC) {
			t.Fatalf("LPC fuzz mismatch order=%d q=%d bps=%d", order, qShift, bps)
		}
		if order == 6 && n > 7 {
			err1 := make([]int32, n)
			for i := range n {
				err1[i] = -errBuf[i] + int32(i)
			}
			c1 := make([]int16, 6)
			for j := range 6 {
				c1[j] = coefs[5-j]
			}
			q1 := 1 + int(bitOffB)%15
			w0, w1 := make([]int32, n), make([]int32, n)
			g0, g1 := make([]int32, n), make([]int32, n)
			alacLPCPredictPureGo(w0, errBuf, coefs, qShift, bps)
			alacLPCPredictPureGo(w1, err1, c1, q1, bps)
			alacLPCPredictStereoInto(g0, g1, errBuf, err1, coefs, c1, qShift, q1, bps)
			if !slices.Equal(g0, w0) || !slices.Equal(g1, w1) {
				t.Fatalf("Stereo LPC6 fuzz mismatch q0=%d q1=%d bps=%d", qShift, q1, bps)
			}
		}

		// 3. Fuzz stereo finish (extraBits=8 & 0) parity.
		bitOff := int(bitOffB & 7)
		if len(data) >= 3 {
			maxS := (len(data)*8 - bitOff) / 16
			if maxS > 64 {
				maxS = 64
			}
			if maxS > 0 {
				c0 := errBuf[:maxS]
				c1 := make([]int32, maxS)
				for i := range maxS {
					c1[i] = -errBuf[i] + int32(i)
				}
				wL, wR := make([]int32, maxS), make([]int32, maxS)
				gL, gR := make([]int32, maxS), make([]int32, maxS)
				extShift := uint(qShiftB) % 25
				mixBits := uint(bpsB) & 31
				alacFinishStereoExtra8PureGo(wL, wR, c0, c1, data, bitOff, mixBits, int32(mixResB), extShift)
				alacFinishStereoExtra8(gL, gR, c0, c1, data, bitOff, mixBits, int32(mixResB), extShift)
				if !slices.Equal(gL, wL) || !slices.Equal(gR, wR) {
					t.Fatalf("stereoExtra8 fuzz mismatch n=%d bitOff=%d", maxS, bitOff)
				}
			}
		}

		// 4. Fuzz full packet decoder robustness (must never panic on corrupted packets).
		if len(data) > 0 {
			params := ALACParams{
				MaxSamplesPerFrame: 64,
				SampleSize:         24,
				RiceHistoryMult:    40,
				RiceInitialHistory: 10,
				RiceLimit:          14,
				Channels:           2,
				SampleRate:         96000,
			}
			dec, err := NewALACDecoder(params)
			if err == nil {
				_, _, _ = dec.DecodePacket(data)
			}
		}
	})
}
