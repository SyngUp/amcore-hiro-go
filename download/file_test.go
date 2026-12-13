package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/playback"
)

func TestStreamCommitsOnlyCompleteAudio(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test") != "ok" {
			http.Error(w, "missing", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Length", "8")
		if r.URL.Path == "/short" {
			fmt.Fprint(w, "short")
			return
		}
		fmt.Fprint(w, "complete")
	}))
	defer srv.Close()
	dir := t.TempDir()
	dst := File{Path: filepath.Join(dir, "track.m4a")}
	st := &playback.Stream{URL: srv.URL, Quality: "high", Headers: http.Header{"X-Test": {"ok"}}}
	var n, total int64
	dst.Progress = func(written, size int64) { n, total = written, size }
	res, err := Stream(t.Context(), srv.Client(), st, dst)
	if err != nil || n != 8 || total != 8 || res.Bytes != 8 {
		t.Fatalf("got %+v, %v (%d/%d)", res, err, n, total)
	}
	if _, err := Stream(t.Context(), srv.Client(), st, dst); !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	dst.Overwrite = true
	st.URL = srv.URL + "/short"
	if _, err := Stream(t.Context(), srv.Client(), st, dst); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short body: %v", err)
	}
	st.URL = srv.URL
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dst.Progress = func(int64, int64) { cancel() }
	if _, err := Stream(ctx, srv.Client(), st, dst); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("left partials: %v %v", files, err)
	}
	data, err := os.ReadFile(dst.Path)
	if err != nil || string(data) != "complete" {
		t.Fatalf("lost original file: %q %v", data, err)
	}
}

func TestExclusiveCommitRacingWriters(t *testing.T) {
	dst := File{Path: filepath.Join(t.TempDir(), "one.m4a")}
	var success atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := dst.save(t.Context(), func(f *os.File) error { _, err := f.WriteString("audio"); return err })
			if err == nil {
				success.Add(1)
			} else if !errors.Is(err, os.ErrExist) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if success.Load() != 1 {
		t.Fatalf("committed %d writers", success.Load())
	}
}
