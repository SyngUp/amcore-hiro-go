package player

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func BenchmarkDownloadReadAt(b *testing.B) {
	f, err := os.CreateTemp(b.TempDir(), "*.part")
	if err != nil {
		b.Fatal(err)
	}
	if _, err = f.Write(make([]byte, 1<<20)); err != nil {
		b.Fatal(err)
	}
	d := opened(f, 1<<20)
	defer d.Close()
	b.ReportAllocs()
	b.SetBytes(4096)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		file := downloadFile{dl: d}
		buf := make([]byte, 4096)
		off := int64(0)
		for pb.Next() {
			if _, err := file.ReadAt(buf, off); err != nil {
				b.Error(err)
				return
			}
			off = (off + 4096) % (1 << 20)
		}
	})
}

// Hold a read lease and the state lock at the same time: another decoder
// with enough bytes should neither need the state lock nor an exclusive lease.
func TestDownloadBufferedReadDoesNotWaitForState(t *testing.T) {
	d := newTestDownload()
	defer d.Close()
	d.write([]byte("1234"))
	d.mu.Lock()
	d.storage.RLock()
	defer d.mu.Unlock()
	defer d.storage.RUnlock()
	done := make(chan error, 1)
	go func() {
		f := downloadFile{dl: d, tryCached: true}
		var buf [4]byte
		_, err := f.ReadAt(buf[:], 0)
		if err == nil && (string(buf[:]) != "1234" || d.Done()) {
			err = errors.New("wrong byte watermark")
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("buffered decoder serialized on a lock")
	}
}

func TestDownloadConcurrentHandoffAndFallback(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		dir := t.TempDir()
		file, err := os.CreateTemp(dir, "*.part")
		if err != nil {
			t.Fatal(err)
		}
		d := newTestDownload()
		d.file, d.part = file, file.Name()
		src := bytes.Repeat([]byte("abcdefg"), 50000)
		d.write(src[:memoryPage+1])
		if fallback {
			// Make the second write fail without breaking reads of the prefix.
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
			d.file, err = os.Open(d.part)
			if err != nil {
				t.Fatal(err)
			}
		}
		var readers sync.WaitGroup
		for i := range 4 {
			readers.Go(func() {
				f := downloadFile{dl: d}
				buf := make([]byte, 4097)
				for j := range 100 {
					off := (i*1357 + j*5003) % (len(src) - len(buf))
					n, err := f.ReadAt(buf, int64(off))
					if err != nil || n != len(buf) || !bytes.Equal(buf, src[off:off+n]) {
						t.Errorf("offset %d: %d bytes, err %v", off, n, err)
						return
					}
				}
			})
		}
		d.write(src[memoryPage+1:])
		if fallback {
			if d.file != nil || d.part != "" {
				t.Fatal("failed write did not switch to memory")
			}
		} else {
			path := filepath.Join(dir, "kept.m4a")
			got := d.hand(func(part string, n int64) (string, bool) {
				if _, err := file.Stat(); !errors.Is(err, os.ErrClosed) {
					t.Errorf("still open at rename: %v", err)
				}
				if n != int64(len(src)) {
					t.Errorf("published length = %d", n)
				}
				if err := os.Rename(part, path); err != nil {
					t.Error(err)
					return part, false
				}
				return path, true
			})
			if got != path {
				t.Errorf("handoff returned %q", got)
			}
		}
		finishTestDownload(d)
		readers.Wait()
		d.Close()
		if n, err := d.readAt(make([]byte, 8), 0); err != nil || n != 0 {
			t.Fatal("read from released backing store")
		}
	}
}

func TestDownloadHandReopenFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		file, err := os.CreateTemp(dir, "*.part")
		if err != nil {
			t.Fatal(err)
		}
		d := newTestDownload()
		defer d.Close()
		d.file, d.part = file, file.Name()
		d.write([]byte("x"))

		// One reader is waiting for the next byte before the handoff.
		var waiting, buffered error
		go func() {
			_, waiting = (&downloadReader{d: d, pos: 1}).Read(make([]byte, 1))
		}()
		synctest.Wait()

		path := filepath.Join(dir, "kept.m4a")
		got := d.hand(func(part string, _ int64) (string, bool) {
			// A second reader sees the published byte while hand owns storage.
			started := make(chan struct{})
			go func() {
				close(started)
				_, buffered = (&downloadReader{d: d}).Read(make([]byte, 1))
			}()
			<-started
			if err := os.Rename(part, path); err != nil {
				t.Fatal(err)
			}
			// Make reopen fail even when running as root.
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			return path, true
		})
		synctest.Wait()
		if got != path || d.part != "" || d.file != nil || !d.Done() || d.n.Load() != 0 {
			t.Errorf("committed=%q part=%q file=%v done=%v size=%d", got, d.part, d.file, d.Done(), d.n.Load())
		}
		if !errors.Is(d.Err(), os.ErrNotExist) || waiting != d.Err() || buffered != d.Err() {
			t.Errorf("reopen=%v waiting=%v buffered=%v", d.Err(), waiting, buffered)
		}
	})
}

func TestDownloadReaderEmptyRead(t *testing.T) {
	d := newTestDownload()
	defer d.Close()
	d.write([]byte("x"))
	r := downloadReader{d: d}
	if n, err := r.Read(nil); n != 0 || err != nil || r.pos != 0 {
		t.Fatalf("empty read returned %d, %v at %d", n, err, r.pos)
	}
}

func TestDownloadReadableWhileCacheBusy(t *testing.T) {
	c := NewCache(t.TempDir(), 1<<20)
	st := &StreamInfo{Quality: "lossless", Type: "m4a"}
	d := newTestDownload()
	defer d.Close()
	d.file = c.part(st)
	d.part = d.file.Name()
	d.write([]byte("available"))
	// Another cache operation owns the directory. Wait for keep to acquire
	// c.mu and block on metadata before trying to read the completed part.
	c.metaMu.Lock()
	kept := make(chan struct{})
	go func() { defer close(kept); c.keep("id", "lossless", st, d) }()
	deadline := time.Now().Add(2 * time.Second)
	for c.mu.TryLock() {
		c.mu.Unlock()
		if time.Now().After(deadline) {
			c.metaMu.Unlock()
			<-kept
			t.Fatal("handoff did not start")
		}
		time.Sleep(time.Millisecond)
	}
	read := make(chan error, 1)
	go func() {
		f := downloadFile{dl: d}
		var buf [9]byte
		_, err := f.ReadAt(buf[:], 0)
		if err == nil && string(buf[:]) != "available" {
			err = errors.New("corrupt buffered data")
		}
		read <- err
	}()
	select {
	case err := <-read:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(2 * time.Second):
		t.Error("cache blocked buffered read")
	}
	c.metaMu.Unlock()
	<-kept
	if !c.Has("id", "lossless") {
		t.Fatal("handoff failed")
	}
}
