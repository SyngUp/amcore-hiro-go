package cdnhttp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func BenchmarkFetchSegment(b *testing.B) {
	for _, size := range []int64{SmallSegmentChunkBytes, DefaultSegmentChunkBytes} {
		b.Run(fmt.Sprintf("%dMiB", size>>20), func(b *testing.B) {
			payload := make([]byte, size)
			header := http.Header{"Content-Range": {fmt.Sprintf("bytes 0-%d/%d", size-1, size)}}
			tr := rangeTransfer{uri: "https://example.test/audio", client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 206, Header: header, ContentLength: size, Body: io.NopCloser(bytes.NewReader(payload))}, nil
			})}}
			b.ReportAllocs()
			b.SetBytes(size)
			for b.Loop() {
				data, _, _, _, err := tr.fetchSegmentOnce(b.Context(), 0, 0, size-1, size, nil, nil)
				if err != nil || int64(len(data.data)) != size {
					b.Fatal(err)
				}
				data.release(nil)
			}
		})
	}
}

type heldSegmentSink struct {
	memorySink
	writing chan []byte
	resume  chan struct{}
}

func (s *heldSegmentSink) Write(p []byte) (int, error) {
	if s.Len() == 0 {
		return s.memorySink.Write(p)
	}
	s.writing <- p
	<-s.resume
	return 0, io.ErrShortWrite
}

func TestSegmentBufferLifetime(t *testing.T) {
	const size = 64 << 10
	for _, n := range []int64{0, size - 1, size + 1, DefaultSegmentChunkBytes * 2} {
		if poolableSegment(n) {
			t.Fatalf("unexpected pool for %d", n)
		}
	}
	for _, cancelEarly := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			primaryCtx, stop := context.WithCancelCause(ctx)
			defer stop(nil)
			body, writer := io.Pipe()
			defer writer.Close()
			defer body.Close()
			budget := NewByteBudget(2 * size)
			sink := &heldSegmentSink{writing: make(chan []byte), resume: make(chan struct{})}
			tr := rangeTransfer{dl: NewSegmentedDownloader(SegmentedOptions{PerTrack: 3, ChunkBytes: size, ByteBudget: budget, Hedge: HedgePolicy{Disabled: true}}), uri: "https://example.test/audio", sink: sink,
				client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					var start, end int
					if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
						return nil, err
					}
					data := bytes.Repeat([]byte{byte(start / size)}, size)
					return &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", start, end, 3*size)}}, ContentLength: size, Body: io.NopCloser(bytes.NewReader(data))}, nil
				})}}
			done := make(chan error, 1)
			go func() { _, err := tr.readSegmented(ctx, primaryCtx, stop, body, 0, 3*size, ""); done <- err }()
			synctest.Wait() // Both out-of-order segments must stay reserved behind chunk 0.
			if got := budget.Available(); got != 0 {
				t.Fatalf("unreserved bytes = %d", got)
			}
			wantErr := error(io.ErrShortWrite)
			if cancelEarly {
				cancel()
				synctest.Wait()
				writer.CloseWithError(context.Canceled)
				wantErr = context.Canceled
			} else {
				if _, err := writer.Write(make([]byte, size)); err != nil {
					t.Fatal(err)
				}
				inWrite := <-sink.writing
				other := acquireSegment(size)
				clear(other.data)
				if budget.Available() != 0 || !bytes.Equal(inWrite, bytes.Repeat([]byte{1}, size)) {
					t.Fatal("recycled a segment before Write returned")
				}
				other.release(nil)
				close(sink.resume)
			}
			if err := <-done; !errors.Is(err, wantErr) {
				t.Fatalf("got %v, want %v", err, wantErr)
			}
			if got := budget.Available(); got != budget.Capacity() {
				t.Fatalf("leaked budget, available %d", got)
			}
		})
	}
}

// The primary can keep streaming without Range permits and split later.
// Exercise a resumed prefix so the policy sees only bytes still outstanding.
func TestSegmentedLateAdmission(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"complete", "cancel", "slow"} {
		synctest.Test(t, func(t *testing.T) {
			const size = 64 << 10
			cancelEarly := mode != "complete"
			rangeIndex := 3
			if mode == "slow" {
				rangeIndex = 2 // admitted before the first primary chunk completes
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			primaryCtx, stop := context.WithCancelCause(ctx)
			defer stop(nil)
			body, writer := io.Pipe()
			defer writer.Close()
			defer body.Close()
			budget := NewByteBudget(size)
			sink := &memorySink{}
			_, _ = sink.Write(bytes.Repeat([]byte{1}, size))
			var calls, releases, requests int
			tr := rangeTransfer{
				dl:  NewSegmentedDownloader(SegmentedOptions{PerTrack: 3, ChunkBytes: size, ByteBudget: budget, Hedge: HedgePolicy{Disabled: true}}),
				uri: "https://example.test/stream", sink: sink,
				tryParallel: func(remaining, chunk int64, workers int) func() {
					calls++
					wantWorkers := 2
					if calls == 2 && mode != "slow" {
						wantWorkers = 1
					}
					if remaining != int64((wantWorkers+1)*size) || chunk != size || workers != wantWorkers {
						t.Errorf("boundary %d remaining=%d chunk=%d workers=%d", calls, remaining, chunk, workers)
					}
					if calls == 1 {
						return nil
					}
					return func() {
						releases++
						if budget.Available() != size {
							t.Error("released policy before draining buffered chunks")
						}
					}
				},
				client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					requests++
					if got := r.Header.Get("Range"); got != fmt.Sprintf("bytes=%d-%d", rangeIndex*size, (rangeIndex+1)*size-1) {
						return nil, fmt.Errorf("unexpected Range %s", got)
					}
					return &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", rangeIndex*size, (rangeIndex+1)*size-1, 4*size)}}, ContentLength: size, Body: io.NopCloser(bytes.NewReader(bytes.Repeat([]byte{4}, size)))}, nil
				})},
			}
			done := make(chan error, 1)
			go func() { _, err := tr.readSegmented(ctx, primaryCtx, stop, body, size, 4*size, ""); done <- err }()
			synctest.Wait()
			if calls != 1 || requests != 0 {
				t.Fatalf("issued Range before admission: calls=%d requests=%d", calls, requests)
			}
			n := size
			if mode == "slow" {
				time.Sleep(time.Second)
				n = size / 2
			}
			if _, err := writer.Write(bytes.Repeat([]byte{2}, n)); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if calls != 2 || requests != 1 || releases != 0 || budget.Available() != 0 {
				t.Fatalf("late admission: calls=%d requests=%d releases=%d budget=%d", calls, requests, releases, budget.Available())
			}
			if cancelEarly {
				cancel()
				_ = writer.CloseWithError(context.Canceled)
			} else if _, err := writer.Write(bytes.Repeat([]byte{3}, size)); err != nil {
				t.Fatal(err)
			}
			err := <-done
			if releases != 1 || (cancelEarly && !errors.Is(err, context.Canceled)) || (!cancelEarly && err != nil) {
				t.Fatalf("releases=%d err=%v", releases, err)
			}
			if !cancelEarly {
				for i := range 4 {
					if !bytes.Equal(sink.buf.Bytes()[i*size:(i+1)*size], bytes.Repeat([]byte{byte(i + 1)}, size)) {
						t.Fatalf("wrong payload in chunk %d", i)
					}
				}
			}
		})
	}
}
