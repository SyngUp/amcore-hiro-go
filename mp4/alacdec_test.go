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
		for _, q := range []int{1, 2, 5, 9, 12, 15} {
			for _, bps := range []int{16, 17, 24, 25, 31, 32} {
				check(fmt.Sprintf("wrap_o%d_q%d_b%d", order, q, bps), wrapErr, wrapCoefs, q, bps)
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
