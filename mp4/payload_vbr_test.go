package mp4

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

// One iteration models a fresh track. Within a track all fragments share
// the last slab, just as in DecryptFragments and the passthrough writer.
var vbrSequences = []struct {
	name     string
	sizes    []int
	capacity int
}{
	{"pooled", []int{42 << 20 / 10, 45 << 20 / 10, 51 << 20 / 10, 58 << 20 / 10}, 6 << 20},
	{"oversize", []int{17 << 20, 18 << 20, 19 << 20}, (17 << 20) * 5 / 4},
}

func BenchmarkPayloadSlabVBR(b *testing.B) {
	for _, seq := range vbrSequences {
		b.Run(seq.name, func(b *testing.B) {
			src := make([]byte, seq.sizes[len(seq.sizes)-1])
			var r bytes.Reader
			var total int64
			for _, n := range seq.sizes {
				total += int64(n)
			}
			b.SetBytes(total)
			b.ReportAllocs()
			for b.Loop() {
				var slab []byte
				for _, n := range seq.sizes {
					r.Reset(src[:n])
					var err error
					slab, err = readPayloadSlab(&r, slab, uint64(n), defaultMaxFragmentMdatBytes)
					if err != nil {
						b.Fatal(err)
					}
				}
				releasePayloadSlab(slab)
			}
		})
	}
}

func TestPayloadSlabRisingVBR(t *testing.T) {
	for _, seq := range vbrSequences {
		t.Run(seq.name, func(t *testing.T) {
			src := make([]byte, seq.sizes[len(seq.sizes)-1])
			for i := range src {
				src[i] = byte(i*31 + i/257)
			}
			var slab []byte
			var first *byte
			for _, n := range seq.sizes {
				r := bytes.NewReader(src)
				var err error
				slab, err = readPayloadSlab(r, slab, uint64(n), defaultMaxFragmentMdatBytes)
				if err != nil || len(slab) != n || cap(slab) != seq.capacity || !bytes.Equal(slab, src[:n]) || r.Len() != len(src)-n {
					t.Fatalf("need=%d len=%d cap=%d remaining=%d err=%v", n, len(slab), cap(slab), r.Len(), err)
				}
				if first == nil {
					first = &slab[0]
				} else if first != &slab[0] {
					t.Fatalf("reallocated for %d bytes", n)
				}
			}
			releasePayloadSlab(slab)
		})
	}
}

func TestPayloadSlabGrowthChecksInput(t *testing.T) {
	const mib = 1 << 20
	src := make([]byte, mib)
	for _, tc := range []struct{ declared, available, initial, wantCap int }{
		{400 * mib, streamBufSize - 1, 0, streamBufSize},
		{400 * mib, streamBufSize, 0, streamBufSize},
		{400 * mib, mib, 0, mib},
		{400 * mib, mib, 8 * mib, 8 * mib},
		{5 * mib, mib, streamBufSize, 6 * mib},
	} {
		var slab []byte
		if tc.initial != 0 {
			slab = acquirePayloadSlab(tc.initial, tc.initial)
		}
		got, err := readPayloadSlab(bytes.NewReader(src[:tc.available]), slab, uint64(tc.declared), defaultMaxFragmentMdatBytes)
		if !(errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) || len(got) != 0 || cap(got) != tc.wantCap {
			t.Fatalf("truncated %+v: len=%d cap=%d err=%v", tc, len(got), cap(got), err)
		}
		if tc.initial == tc.wantCap && &got[:1][0] != &slab[0] {
			t.Fatal("discarded existing capacity before it filled")
		}
		releasePayloadSlab(got)
	}
}

func TestPayloadSlabHeadroomRespectsLimit(t *testing.T) {
	const need = 17 << 20
	src := make([]byte, need)
	for _, limit := range []uint64{need, 18 << 20, ^uint64(0)} {
		got, err := readPayloadSlab(bytes.NewReader(src), nil, need, limit)
		if err != nil || len(got) != need || uint64(cap(got)) != min(limit, need+need/4) {
			t.Fatalf("limit=%d cap=%d err=%v", limit, cap(got), err)
		}
		releasePayloadSlab(got)
	}
}
