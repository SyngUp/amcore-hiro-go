package player

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/amhelper"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

// The decoder must see exactly the original PCM across either kind of retry.
func TestRecoveryKeepsDecoderAndSamples(t *testing.T) {
	data, err := os.ReadFile("testdata/seek-aac-frag.m4a")
	if err != nil {
		t.Fatal(err)
	}
	expected := decodeAll(t, data)
	cut := len(data) / 2
	for _, ranged := range []bool{true, false} {
		t.Run(fmt.Sprintf("range-%t", ranged), func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if ranged {
					w.Header().Set("ETag", `"same"`)
					if calls.Add(1) == 1 {
						w.Header().Set("Content-Length", strconv.Itoa(len(data)))
						_, _ = w.Write(data[:cut])
						return
					}
					if r.Header.Get("If-Range") != `"same"` || r.Header.Get("Range") != fmt.Sprintf("bytes=%d-", cut) {
						t.Errorf("missing range: %v", r.Header)
					}
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", cut, len(data)-1, len(data)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(data[cut:])
					return
				}
				if calls.Add(1) == 1 {
					_, _ = w.Write(data[:cut])
					panic(http.ErrAbortHandler)
				}
				if r.Header.Get("Range") != "" {
					t.Error("requested unvalidated range")
				}
				_, _ = w.Write(data)
			})
			client := &http.Client{Transport: amhelper.NewInProcessRoundTripper(h)}
			url := "http://" + amhelper.InProcessHost + "/audio"
			if ranged {
				server := httptest.NewServer(h)
				defer server.Close()
				client, url = server.Client(), server.URL
			}
			c := NewCache(t.TempDir(), int64(len(data)*8))
			dl := c.Download(t.Context(), "song", "high", &StreamInfo{URL: url, Quality: "high", Type: "m4a"}, DownloadOptions{Client: client, Recovery: Recovery{OnRetry: func(ev RetryEvent) {
				if ev.Offset != int64(cut) || ev.Attempt != 1 {
					t.Errorf("bad retry: %+v", ev)
				}
			}}})
			defer dl.Close()
			stream, err := OpenMP4Stream(dl)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			var got []float32
			tmp := make([]float32, 4096)
			for {
				n, err := stream.Read(tmp)
				got = append(got, tmp[:n]...)
				if err != nil || n == 0 {
					break
				}
			}
			dl.waitFor(int64(len(data)) + 1)
			if calls.Load() != 2 || dl.Err() != nil || len(got) != len(expected) || maxDiff(got, expected) != 0 || !c.Has("song", "high") {
				t.Fatalf("%d requests, error %v, %d/%d samples diff %v cached %v", calls.Load(), dl.Err(), len(got), len(expected), maxDiff(got, expected), c.Has("song", "high"))
			}
		})
	}
}

func TestRecoveryRejectsChangedBytesOrValidators(t *testing.T) {
	for _, mode := range []string{"prefix", "etag", "offset", "total"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var n atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode != "prefix" {
					w.Header().Set("ETag", `"v1"`)
				}
				if n.Add(1) == 1 {
					w.Header().Set("Content-Length", "8")
					fmt.Fprint(w, "first")
					return
				}
				if mode == "prefix" {
					fmt.Fprint(w, "other123")
					return
				}
				cr := "bytes 5-7/8"
				switch mode {
				case "etag":
					w.Header().Set("ETag", `"v2"`)
				case "offset":
					cr = "bytes 4-6/8"
				case "total":
					cr = "bytes 5-7/9"
				}
				w.Header().Set("Content-Range", cr)
				w.WriteHeader(206)
				fmt.Fprint(w, "123")
			}))
			defer srv.Close()
			c := NewCache(t.TempDir(), 1024)
			dl := c.Download(t.Context(), "song", "high", &StreamInfo{URL: srv.URL, Quality: "high", Type: "m4a"}, DownloadOptions{})
			defer dl.Close()
			data, err := io.ReadAll(&downloadReader{d: dl})
			if string(data) != "first" || !errors.Is(err, ErrStreamChanged) || c.Has("song", "high") {
				t.Fatalf("%q %v", data, err)
			}
		})
	}
}

func TestRecoveryRenewsExpiredURLOnce(t *testing.T) {
	t.Parallel()
	var refreshes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			w.WriteHeader(403)
			return
		}
		if r.Header.Get("X-New") != "ok" || r.Header.Get("X-Old") != "" {
			t.Error("stale headers reused")
		}
		fmt.Fprint(w, "renewed")
	}))
	defer srv.Close()
	dl := StartDownload(t.Context(), srv.URL+"/old", 0, nil, nil, DownloadOptions{Header: http.Header{"X-Old": {"secret"}}, Recovery: Recovery{Refresh: func(context.Context) (*playback.Stream, error) {
		refreshes.Add(1)
		return &playback.Stream{URL: srv.URL + "/new", Headers: http.Header{"X-New": {"ok"}}}, nil
	}}})
	defer dl.Close()
	data, err := io.ReadAll(&downloadReader{d: dl})
	if !bytes.Equal(data, []byte("renewed")) || err != nil || refreshes.Load() != 1 {
		t.Fatalf("%q %v", data, err)
	}
}

func TestRecoveryHonorsCancellationAndServerCooldown(t *testing.T) {
	t.Parallel()
	for _, long := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if long {
				w.Header().Set("Retry-After", "120")
			}
			w.WriteHeader(429)
		}))
		dl := StartDownload(ctx, srv.URL, 0, nil, nil, DownloadOptions{Recovery: Recovery{OnRetry: func(RetryEvent) { cancel() }}})
		_, err := io.ReadAll(&downloadReader{d: dl})
		dl.Close()
		cancel()
		srv.Close()
		if calls.Load() != 1 || long && playback.Diagnose(err).Status != 429 || !long && !errors.Is(err, context.Canceled) {
			t.Fatalf("long=%v calls=%d err=%v", long, calls.Load(), err)
		}
	}
}
