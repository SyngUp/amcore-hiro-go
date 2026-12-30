package mp4

import (
	"bytes"
	"errors"
	"io"
	"sync"
	"testing"
)

func BenchmarkHiResPayload(b *testing.B) {
	const size = 10 << 20
	src := make([]byte, size)
	var r bytes.Reader
	b.ReportAllocs()
	b.SetBytes(size)
	for b.Loop() {
		r.Reset(src)
		slab, err := readPayloadSlab(&r, nil, size, defaultMaxFragmentMdatBytes)
		if err != nil {
			b.Fatal(err)
		}
		releasePayloadSlab(slab)
	}
}

func TestPayloadSlabBucketsAndTruncation(t *testing.T) {
	const mib = 1 << 20
	for _, size := range []int{6 * mib, 16 * mib, 17 * mib} {
		buf, err := readPayloadSlab(bytes.NewReader([]byte{1}), nil, uint64(size), defaultMaxFragmentMdatBytes)
		if !errors.Is(err, io.ErrUnexpectedEOF) || len(buf) != 0 || cap(buf) != streamBufSize {
			t.Fatalf("%d truncated: len=%d cap=%d err=%v", size, len(buf), cap(buf), err)
		}
		releasePayloadSlab(buf)
	}
	src := bytes.Repeat([]byte{0x7b}, 16*mib)
	var buf []byte
	for _, tc := range []struct{ need, capacity int }{{5, 6}, {7, 8}, {9, 12}, {12, 12}, {13, 16}, {16, 16}} {
		var err error
		buf, err = readPayloadSlab(bytes.NewReader(src), buf, uint64(tc.need*mib), defaultMaxFragmentMdatBytes)
		if err != nil || cap(buf) != tc.capacity*mib || !bytes.Equal(buf, src[:tc.need*mib]) {
			t.Fatalf("%d MiB: len=%d cap=%d err=%v", tc.need, len(buf), cap(buf), err)
		}
	}
	releasePayloadSlab(buf)
	if b, err := readPayloadSlab(bytes.NewReader(src), nil, 16*mib, 8*mib); err == nil || cap(b) != 0 {
		t.Fatal("allocated before validating the payload limit")
	}
}

func TestPayloadSlabCustomLimit(t *testing.T) {
	for _, limit := range []int{192 << 10, 5 << 20} {
		src := bytes.NewReader(make([]byte, limit))
		buf, err := readPayloadSlab(src, nil, uint64(limit), uint64(limit))
		if err != nil || len(buf) != limit || cap(buf) != limit {
			t.Errorf("limit=%d len=%d cap=%d err=%v", limit, len(buf), cap(buf), err)
		}
		releasePayloadSlab(buf)
	}
}

func TestPayloadSlabConcurrentGrowth(t *testing.T) {
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			src := bytes.Repeat([]byte{byte(i + 1)}, 2<<20)
			for range 8 {
				var buf []byte
				for _, n := range []int{streamBufSize, 1 << 20, 2 << 20} {
					var err error
					buf, err = readPayloadSlab(bytes.NewReader(src), buf, uint64(n), defaultMaxFragmentMdatBytes)
					if err != nil || !bytes.Equal(buf, src[:n]) {
						t.Errorf("worker %d, size %d: corrupt payload (%v)", i, n, err)
						return
					}
				}
				releasePayloadSlab(buf)
			}
		})
	}
	wg.Wait()
}
