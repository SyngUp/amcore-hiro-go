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

// A primary can keep claiming contiguous chunks while optional workers are
// queued elsewhere. Their reservations become useless on the last claim,
// even if the final body read is still blocked.
func TestSegmentedLastClaimRetiresWaiters(t *testing.T) {
	t.Parallel()
	for _, resource := range []string{"memory", "connection"} {
		t.Run(resource, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const size = 64 << 10
				budget := NewByteBudget(size)
				dl := NewSegmentedDownloader(SegmentedOptions{PerTrack: 3, ChunkBytes: size, ByteBudget: budget, Hedge: HedgePolicy{Disabled: true}})
				if resource == "memory" {
					held, _ := budget.TryAcquire(size)
					defer budget.Release(held)
				} else {
					for range dl.extraConns.Limit() {
						release, _ := dl.extraConns.TryAcquire()
						defer release()
					}
				}
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				body, writer := io.Pipe()
				defer body.Close()
				defer writer.Close()
				sink := &memorySink{limit: 3 * size}
				tr := rangeTransfer{dl: dl, sink: sink}
				done := make(chan error, 1)
				go func() { _, err := tr.readSegmented(ctx, ctx, cancel, body, 0, 3*size, ""); done <- err }()
				queued := func() int {
					if resource == "memory" {
						return budget.Waiting()
					}
					return dl.extraConns.Load() - dl.extraConns.Limit()
				}
				synctest.Wait()
				if queued() != 2 {
					t.Fatalf("queued before streaming: %d", queued())
				}
				chunk := bytes.Repeat([]byte{3}, size)
				for i := range 3 {
					if _, err := writer.Write(chunk); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					if i == 1 && queued() != 0 {
						t.Errorf("last chunk still has %d idle %s waiters", queued(), resource)
					}
				}
				writer.Close()
				if err := <-done; err != nil || !bytes.Equal(sink.buf.Bytes(), bytes.Repeat(chunk, 3)) {
					t.Fatalf("primary failed: %v", err)
				}
			})
		})
	}
}

// Chunk 2 stalls after a prefix while chunk 3 is already buffered. A clean
// batch can hedge the suffix sooner, but the existing permit still gates it.
func TestSegmentedEarlyLastHedge(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"default", "denied", "early", "busy", "retry", "two outstanding"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const size, prefix = 512 << 10, 64 << 10
				payload := deterministicPayload(4 * size)
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				body, primary := io.Pipe()
				defer primary.Close()
				defer body.Close()
				stuck, writer := io.Pipe()
				defer writer.Close()
				defer stuck.Close()
				dl := NewSegmentedDownloader(SegmentedOptions{PerTrack: 4, ChunkBytes: size})
				sink := &memorySink{limit: int64(len(payload))}
				started := time.Now()
				hedged := make(chan time.Duration, 4)
				tr := rangeTransfer{dl: dl, uri: "https://example.test/stream", sink: sink,
					client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						var start, end int
						if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
							return nil, err
						}
						if start%size != 0 {
							if start != 2*size+prefix || end != 3*size-1 {
								return nil, fmt.Errorf("unexpected suffix %d-%d", start, end)
							}
							hedged <- time.Since(started)
						}
						time.Sleep(250 * time.Millisecond)
						if mode == "two outstanding" && start == 3*size {
							time.Sleep(2 * time.Second)
						}
						var reader io.Reader = bytes.NewReader(payload[start : end+1])
						if start == 2*size {
							reader = io.MultiReader(io.LimitReader(reader, prefix), stuck)
							context.AfterFunc(r.Context(), func() { writer.CloseWithError(r.Context().Err()) })
						}
						return &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload))}}, ContentLength: int64(end - start + 1), Body: io.NopCloser(reader)}, nil
					})}}
				if mode != "default" {
					tr.allowEarly = func() bool { return mode != "denied" }
				}
				var release []func()
				if mode == "busy" {
					for range dl.hedgeConns.Limit() {
						free, _ := dl.hedgeConns.TryAcquire()
						release = append(release, free)
					}
				}
				done := make(chan error, 1)
				go func() { _, err := tr.readSegmented(ctx, ctx, cancel, body, 0, int64(len(payload)), ""); done <- err }()
				synctest.Wait()
				if mode == "retry" {
					tr.lastStats.recordRetry()
				}
				time.Sleep(250 * time.Millisecond)
				if _, err := primary.Write(payload[:size]); err != nil {
					t.Fatal(err)
				}
				want := 4 * time.Second
				switch mode {
				case "early":
					want = 2 * time.Second
				case "two outstanding":
					want = 2500 * time.Millisecond
				case "busy":
					time.Sleep(2 * time.Second)
					for _, free := range release {
						free()
					}
					want = 2500 * time.Millisecond
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if len(hedged) != 1 {
					t.Fatalf("suffix requests = %d", len(hedged))
				}
				if got := <-hedged; got != want {
					t.Fatalf("hedged at %v, want %v", got, want)
				}
				if !bytes.Equal(payload, sink.buf.Bytes()) {
					t.Fatal("incorrect ordered payload")
				}
				if dl.hedgeConns.Load() != 0 || dl.extraConns.Load() != 0 || dl.byteBudget.Available() != dl.byteBudget.Capacity() {
					t.Fatal("leaked permits after hedge")
				}
			})
		})
	}
}

// A new chunk must not restart the admission clock. Here the host finishes
// sampling at 500 ms, before another chunk boundary is due.
func TestSegmentedProbeSpansFastChunks(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const size = 64 << 10
		const total = 4 * size
		data := deterministicPayload(total)
		body, writer := io.Pipe()
		defer body.Close()
		defer writer.Close()
		started := time.Now()
		sink := &memorySink{limit: total}
		requests := make(chan string, 1)
		tr := rangeTransfer{
			dl: NewSegmentedDownloader(SegmentedOptions{PerTrack: 2, ChunkBytes: size, MinBytes: size, Hedge: HedgePolicy{Disabled: true}}),
			client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if header := r.Header.Get("Range"); header != "" {
					requests <- header
					return &http.Response{
						StatusCode:    http.StatusPartialContent,
						Header:        http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", 3*size, total-1, total)}},
						ContentLength: size,
						Body:          io.NopCloser(bytes.NewReader(data[3*size:])),
					}, nil
				}
				time.Sleep(100 * time.Millisecond)
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{"Accept-Ranges": {"bytes"}, "Etag": {`"fixture"`}, "Content-Length": {fmt.Sprint(total)}},
					ContentLength: total,
					Body:          body,
				}, nil
			})},
			uri: "https://example.test/stream", sink: sink, allowSegments: true,
			tryParallel: func(remaining, chunk int64, workers int) func() {
				if time.Since(started) < 500*time.Millisecond {
					return nil
				}
				return func() {}
			},
		}
		done := make(chan error, 1)
		go func() { done <- tr.attempt(t.Context()) }()
		write := func(part []byte) {
			t.Helper()
			if _, err := writer.Write(part); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		// Include 100 ms for headers, then two 150 ms chunks and
		// another 100 ms of progress in the third chunk.
		time.Sleep(250 * time.Millisecond)
		write(data[:size])
		time.Sleep(150 * time.Millisecond)
		write(data[size : 2*size])
		time.Sleep(100 * time.Millisecond)
		write(data[2*size : 2*size+size/2])
		want := fmt.Sprintf("bytes=%d-%d", 3*size, total-1)
		select {
		case got := <-requests:
			if got != want {
				t.Errorf("Range = %s, want %s", got, want)
			}
		default:
			t.Fatal("missed the mid-chunk split at the first bandwidth sample")
		}
		write(data[2*size+size/2 : 3*size])
		writer.Close()
		if err := <-done; err != nil || !bytes.Equal(data, sink.buf.Bytes()) {
			t.Fatalf("incorrect transfer: %v", err)
		}
	})
}
