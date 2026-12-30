package stream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
)

type chunkTransport []byte

func (data chunkTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {"bytes 0-1048575/1048576"}}, ContentLength: int64(len(data)), Body: io.NopCloser(bytes.NewReader(data))}, nil
}

func BenchmarkPrefetchChunk(b *testing.B) {
	const size = 1 << 20
	p := parallelRangeBody{ctx: b.Context(), url: "https://example.test/audio", client: &http.Client{Transport: make(chunkTransport, size)}, total: size}
	b.ReportAllocs()
	b.SetBytes(size)
	for b.Loop() {
		data, err := p.fetchChunk(0, size-1)
		if err != nil || len(data) != size {
			b.Fatal(err)
		}
		releaseChunk(data)
	}
}

func TestPrefetchChunkOwnership(t *testing.T) {
	for _, finish := range []string{"drain", "close", "error"} {
		t.Run(finish, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			data := acquireChunk(pooledChunkSize)
			for i := range data {
				data[i] = byte(i)
			}
			p := &parallelRangeBody{
				ctx: ctx, cancel: cancel, first: http.NoBody, firstDone: true,
				consumeChunk: 1, totalChunks: 4,
				done: map[int][]byte{1: data, 3: acquireChunk(pooledChunkSize)},
			}
			p.cond = sync.NewCond(&p.mu)
			defer p.Close()
			dst := make([]byte, 17)
			if n, err := p.Read(dst); err != nil || n != len(dst) {
				t.Fatal(n, err)
			}
			if p.cur == nil || p.curOff != len(dst) {
				t.Fatal("lost partially read buffer")
			}
			if finish == "close" {
				done := make(chan struct{})
				go func() { defer close(done); _ = p.Close() }()
				_, err := io.Copy(io.Discard, p)
				<-done
				if !errors.Is(err, io.ErrClosedPipe) {
					t.Fatalf("Read after Close: %v", err)
				}
			} else {
				p.err = io.ErrUnexpectedEOF
				if finish == "drain" {
					p.totalChunks = 2
					releaseChunk(p.done[3])
					delete(p.done, 3)
				}
				tail, err := io.ReadAll(p)
				if finish == "drain" && err != nil || finish == "error" && !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("Read: %v", err)
				}
				if len(tail) != pooledChunkSize-len(dst) {
					t.Fatal(len(tail))
				}
				for i, v := range tail {
					if v != byte(i+len(dst)) {
						t.Fatalf("bad byte %d", i)
					}
				}
			}
			if p.cur != nil || len(p.done) != 0 {
				t.Fatal("retained unread chunks")
			}
			recycled := acquireChunk(pooledChunkSize)
			clear(recycled)
			releaseChunk(recycled)
			for i, v := range dst {
				if v != byte(i) {
					t.Fatal("destination aliases returned buffer")
				}
			}
		})
	}
}

func TestCloseDuringFirstRange(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	const size = 1 << 20
	p := newParallelRangeBody(ctx, cancel, http.DefaultClient, "https://example.test/audio", "test",
		&http.Response{Body: reader, ContentLength: size}, size-1, size, size, 1, 1)
	done := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, p); done <- err }()
	if _, err := writer.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("expected interrupted read")
	}
}
