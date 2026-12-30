package player

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/playback"
)

// Exercise the same close/rename/reopen path as a completed download.
func keepTestFile(t *testing.T, c *Cache, id, ask string, st *StreamInfo, part *os.File) {
	t.Helper()
	d := newTestDownload()
	d.file, d.part = part, part.Name()
	defer d.Close()
	info, err := part.Stat()
	if err != nil {
		t.Fatal(err)
	}
	d.n.Store(info.Size())
	c.keep(id, ask, st, d)
	if err := d.Err(); err != nil {
		t.Fatal(err)
	}
}

// The cache gives back what it kept, at the quality asked for or a better
// one, and drops what was played longest ago once over its limit.
func TestCache(t *testing.T) {
	dir := t.TempDir()
	c := NewCache(dir, 400)
	store := func(id string, st *StreamInfo, n int) {
		f := c.part(st)
		f.Write(make([]byte, n))
		keepTestFile(t, c, id, st.Quality, st, f)
	}
	store("1", &StreamInfo{Quality: "lossless", Type: "m4a", Gain: -3}, 100)
	dl, st, ok := c.Lookup("1", "high")
	if !ok || dl.size != 100 || st.Type != "m4a" || st.Gain != -3 {
		t.Fatalf("lookup: %v %+v", ok, st)
	}
	dl.Close()
	old := time.Now().Add(-time.Hour)
	os.Chtimes(filepath.Join(dir, cacheKey("1", "lossless")+".m4a"), old, old)
	store("2", &StreamInfo{Quality: "high", Type: "m4a"}, 100)
	store("3", &StreamInfo{Quality: "high", Type: "m4a"}, 100)
	store("4", &StreamInfo{Quality: "high", Type: "m4a"}, 100)
	store("5", &StreamInfo{Quality: "high", Type: "m4a"}, 100)
	if _, _, ok := c.Lookup("1", "high"); ok {
		t.Error("kept the song played longest ago")
	}
	if _, _, ok := c.Lookup("2", "lossless"); ok {
		t.Error("found a high quality song for lossless")
	}
	if dl, _, ok := c.Lookup("5", "high"); !ok {
		t.Error("dropped the song just kept")
	} else {
		dl.Close()
	}
	if n := c.Size(); n > 400 {
		t.Errorf("takes %d of 400", n)
	}
	c.Clear()
	if n := c.Size(); n != 0 {
		t.Errorf("cleared to %d", n)
	}
}

// A song kept at Hi-Res Lossless plays for a request at Lossless or below,
// and one kept at Lossless does not for a request at Hi-Res Lossless: it
// would play without the rates past 48 kHz that were asked for.
func TestCacheServesTheLevelsBelow(t *testing.T) {
	c := NewCache(t.TempDir(), 1000)
	keep := func(id, quality string) {
		st := &StreamInfo{Quality: quality, Type: "m4a"}
		f := c.part(st)
		f.Write(make([]byte, 100))
		keepTestFile(t, c, id, quality, st, f)
	}
	keep("hi", "hires")
	keep("lo", "lossless")
	for _, want := range []struct {
		id, quality string
		found       bool
	}{
		{"hi", "high", true}, {"hi", "lossless", true}, {"hi", "hires", true},
		{"lo", "high", true}, {"lo", "lossless", true}, {"lo", "hires", false},
	} {
		if got := c.Has(want.id, want.quality); got != want.found {
			t.Errorf("song kept as %s, asked for at %s: found %v", map[string]string{"hi": "hires", "lo": "lossless"}[want.id], want.quality, got)
		}
	}
}

// With Dolby Atmos on, a song's Dolby Atmos version is kept apart, by how
// it plays: the binaural one for headphones never serves speakers, nor the
// downmix headphones, and neither serves a level. A song kept at a level
// serves Dolby Atmos only where it says the song has no such version, as
// one kept with Dolby Atmos off may have one.
func TestCacheKeepsDolbyAtmosApart(t *testing.T) {
	c := NewCache(t.TempDir(), 10000)
	keep := func(id, ask string, st StreamInfo) {
		st.Type = "m4a"
		f := c.part(&st)
		f.Write(make([]byte, 100))
		keepTestFile(t, c, id, ask, &st, f)
	}
	headphones, speakers := Ask("hires", AtmosHeadphones), Ask("hires", AtmosSpeakers)
	keep("atmos", headphones, StreamInfo{Quality: "atmos-binaural"})
	keep("speaker", speakers, StreamInfo{Quality: "atmos-downmix"})
	keep("plain", headphones, StreamInfo{Quality: "hires", NoAtmos: true})
	keep("before", "hires", StreamInfo{Quality: "hires"})
	keep("efficient", "efficient", StreamInfo{Quality: "efficient"})
	for _, want := range []struct {
		id, ask string
		found   string
	}{
		{"atmos", headphones, "atmos-binaural"},
		{"before", "atmos-headphones", ""},
		{"before", "atmos-speakers", ""},
		{"atmos", "atmos-headphones", "atmos-binaural"},
		{"atmos", "atmos-binaural", "atmos-binaural"},
		{"atmos", "atmos-speakers", ""},
		{"speaker", "atmos-speakers", "atmos-downmix"},
		{"speaker", "atmos-downmix", "atmos-downmix"},
		{"speaker", "atmos-headphones", ""},
		{"plain", "atmos-headphones", "hires"},
		{"atmos", speakers, ""},
		{"atmos", "hires", ""},
		{"atmos", "high", ""},
		{"plain", headphones, "hires"},
		{"plain", speakers, "hires"},
		{"plain", "lossless", "hires"},
		{"before", "hires", "hires"},
		{"before", headphones, ""},
		{"efficient", "efficient", "efficient"},
		{"efficient", "high", ""},
	} {
		f, st, ok := c.find(want.id, want.ask)
		got := ""
		if ok {
			got = st.Quality
			f.Close()
		}
		if got != want.found {
			t.Errorf("%s asked as %s: found %q, want %q", want.id, want.ask, got, want.found)
		}
	}
}

type cancelEOFRoundTripper struct {
	gotFirst chan struct{}
}

func (rt *cancelEOFRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("partial-m4a-bytes"))
		close(rt.gotFirst)
		<-req.Context().Done()
		// Deliberately close with clean io.EOF on cancel to verify Download
		// itself refuses to commit canceled unknown-length streams to Cache.
		_ = pw.Close()
	}()
	return &http.Response{
		StatusCode:    http.StatusOK,
		Status:        "200 OK",
		Header:        make(http.Header),
		Body:          pr,
		ContentLength: -1,
		Request:       req,
	}, nil
}

func TestCacheNeverCommitsCanceledUnknownLengthDownload(t *testing.T) {
	dir := t.TempDir()
	c := NewCache(dir, 10<<20)
	rt := &cancelEOFRoundTripper{gotFirst: make(chan struct{})}
	dl := c.Download(
		context.Background(),
		"1818784638",
		"hires",
		&StreamInfo{URL: "http://example.invalid/song.m4a", Quality: "hires", Type: "m4a"},
		DownloadOptions{Client: &http.Client{Transport: rt}},
	)
	<-rt.gotFirst
	dl.waitFor(int64(len("partial-m4a-bytes")))
	dl.Close()

	// Wait briefly for download goroutine to finish releasing its file.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		entries, _ := os.ReadDir(dir)
		if len(entries) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if c.Has("1818784638", "hires") {
		t.Fatal("canceled unknown-length download was committed to song cache")
	}
	if entries, err := os.ReadDir(dir); err != nil {
		t.Fatalf("ReadDir: %v", err)
	} else if len(entries) != 0 {
		t.Fatalf("expected empty cache dir after canceled download, found %d entries", len(entries))
	}
}

func TestCacheManagementLeavesUnrelatedFilesAndActiveParts(t *testing.T) {
	dir := t.TempDir()
	c := NewCache(dir, 1024)
	for _, f := range []string{"music.m4a", "session.json", "active.part", cacheKey("1", "high") + ".json", cacheKey("1", "high") + ".m4a"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("test"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	r, err := c.CacheStats(t.Context())
	if err != nil || r.Total().Files != 2 || r.Total().Bytes != 8 {
		t.Fatalf("%+v %v", r, err)
	}
	if err := c.ClearCache(t.Context()); err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadDir(dir)
	if err != nil || len(left) != 3 || c.Size() != 0 {
		t.Fatalf("left %v: %v", left, err)
	}
}

func TestCacheNoHiResServesHiResAndBackfillsLegacyEntry(t *testing.T) {
	dir := t.TempDir()
	c := NewCache(dir, 10<<20)

	keep := func(id, ask string, st StreamInfo) {
		st.Type = "m4a"
		f := c.part(&st)
		_, _ = f.Write(make([]byte, 128))
		keepTestFile(t, c, id, ask, &st, f)
	}

	// Song kept from a Hi-Res ask with FallbackUnavailable sets NoHiRes and hits future Hi-Res lookups.
	keep("no-hires", "hires", StreamInfo{Quality: "lossless", FallbackReason: playback.FallbackUnavailable})
	dl, st, ok := c.Lookup("no-hires", "hires")
	if !ok || st.Quality != "lossless" || !st.NoHiRes || st.RequestedQuality != "hires" || st.FallbackReason != playback.FallbackUnavailable {
		t.Fatalf("NoHiRes lookup = (%v, %+v)", ok, st)
	}
	dl.Close()

	// FallbackLimit (e.g. DAC cap) must NOT mark NoHiRes.
	keep("limited", "hires", StreamInfo{Quality: "lossless", FallbackReason: playback.FallbackLimit})
	if c.Has("limited", "hires") {
		t.Fatal("FallbackLimit lossless entry must not serve an uncapped hires ask")
	}

	// Atmos ask with NoAtmos=false must still miss a NoHiRes lossless entry so Atmos can be checked.
	if c.Has("no-hires", Ask("hires", AtmosHeadphones)) {
		t.Fatal("NoHiRes without NoAtmos must not serve Atmos ask")
	}

	// Legacy v1.3.0/v1.3.1 lossless entry (NoHiRes=false) misses initial probe, then
	// OpenTrack after Resolve reuses the disk file without downloading and backfills NoHiRes.
	var httpHits int
	eng := NewEngine(Events{}, WithCache(c))
	defer eng.Close()
	eng.SetHTTPClient(&http.Client{Transport: testRoundTripFunc(func(*http.Request) (*http.Response, error) {
		httpHits++
		return nil, io.ErrUnexpectedEOF
	})})
	legacyBytes, err := os.ReadFile("testdata/seek-aac-frag.m4a")
	if err != nil {
		t.Fatal(err)
	}
	legacyInfo := &StreamInfo{Quality: "lossless", Type: "m4a", Size: int64(len(legacyBytes))}
	part := c.part(legacyInfo)
	_, _ = part.Write(legacyBytes)
	keepTestFile(t, c, "legacy", "lossless", legacyInfo, part)

	// Call 1: cache-only probe misses because legacy JSON lacks NoHiRes.
	if _, err := eng.OpenTrack(context.Background(), TrackRequest{Key: "k1", TrackID: "legacy", Quality: "hires"}); err != ErrCacheMiss {
		t.Fatalf("expected ErrCacheMiss on legacy entry, got %v", err)
	}

	// Call 2: after Resolve returns Quality="lossless" + FallbackUnavailable, OpenTrack
	// hits the on-disk lossless file directly (0 HTTP downloads) and backfills NoHiRes.
	h, err := eng.OpenTrack(context.Background(), TrackRequest{
		Key:     "k2",
		TrackID: "legacy",
		Quality: "hires",
		URL:     "http://example.invalid/should-not-download.m4a",
		Info: &StreamInfo{
			URL:              "http://example.invalid/should-not-download.m4a",
			Type:             "m4a",
			Quality:          "lossless",
			RequestedQuality: "hires",
			FallbackReason:   playback.FallbackUnavailable,
		},
	})
	if err != nil {
		t.Fatalf("OpenTrack legacy fallback hit failed: %v", err)
	}
	h.Close()
	if httpHits != 0 {
		t.Fatalf("OpenTrack downloaded %d times instead of reusing legacy cache", httpHits)
	}

	// Call 3: next cache-only probe for "hires" now hits disk immediately!
	if !c.Has("legacy", "hires") {
		t.Fatal("legacy entry was not backfilled with NoHiRes")
	}

	// Finding 2: Existing lossless entry with NoHiRes=true, NoAtmos=false MUST NOT
	// satisfy a resolved Hi-Res stream when asking hires+headphones!
	keep("hi-reappear", "hires", StreamInfo{Quality: "lossless", FallbackReason: playback.FallbackUnavailable})
	var downloadedHiRes int
	engHi := NewEngine(Events{}, WithCache(c))
	defer engHi.Close()
	engHi.SetHTTPClient(&http.Client{Transport: testRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		downloadedHiRes++
		return &http.Response{
			StatusCode:    http.StatusOK,
			Status:        "200 OK",
			Header:        make(http.Header),
			Body:          io.NopCloser(bytes.NewReader(legacyBytes)),
			ContentLength: int64(len(legacyBytes)),
			Request:       r,
		}, nil
	})})
	hHi, err := engHi.OpenTrack(context.Background(), TrackRequest{
		Key:     "k-hi",
		TrackID: "hi-reappear",
		Quality: Ask("hires", AtmosHeadphones),
		URL:     "http://example.invalid/real-hires.m4a",
		Info: &StreamInfo{
			URL:              "http://example.invalid/real-hires.m4a",
			Type:             "m4a",
			Quality:          "hires",
			RequestedQuality: Ask("hires", AtmosHeadphones),
			NoAtmos:          true,
		},
	})
	if err != nil {
		t.Fatalf("OpenTrack resolved hires failed: %v", err)
	}
	if hHi.Info.Quality != "hires" || downloadedHiRes != 1 {
		hHi.Close()
		t.Fatalf("second lookup downgraded resolved hires to %q (downloads=%d)", hHi.Info.Quality, downloadedHiRes)
	}
	hHi.Close()

	// Finding 7: Separate noteResolved updates merge both NoHiRes and NoAtmos, and a
	// stale snapshot never overwrites a replaced audio file's Size.
	keep("merge", "lossless", StreamInfo{Quality: "lossless"})
	_, snap1, ok1 := c.Lookup("merge", "lossless")
	_, snap2, ok2 := c.Lookup("merge", "lossless")
	if !ok1 || !ok2 {
		t.Fatal("merge setup lookup failed")
	}
	c.noteResolved("merge", "hires", snap1, &StreamInfo{Quality: "lossless", FallbackReason: playback.FallbackUnavailable})
	c.noteResolved("merge", Ask("lossless", AtmosHeadphones), snap2, &StreamInfo{Quality: "lossless", NoAtmos: true})
	dlMerged, stMerged, okMerged := c.Lookup("merge", Ask("hires", AtmosHeadphones))
	if !okMerged || !stMerged.NoHiRes || !stMerged.NoAtmos {
		t.Fatalf("merged flags lost: ok=%v st=%+v", okMerged, stMerged)
	}
	dlMerged.Close()

	// Replace audio with different size; stale snap1 must not clobber the new Size.
	newPart := c.part(&StreamInfo{Quality: "lossless", Type: "m4a"})
	_, _ = newPart.Write(make([]byte, 256))
	keepTestFile(t, c, "merge", "lossless", &StreamInfo{Quality: "lossless", Type: "m4a"}, newPart)
	snap1.NoHiRes = false
	c.noteResolved("merge", "hires", snap1, &StreamInfo{Quality: "lossless", FallbackReason: playback.FallbackUnavailable})
	dlNew, stNew, okNew := c.Lookup("merge", "hires")
	if !okNew || stNew.Size != 256 || !stNew.NoHiRes {
		t.Fatalf("stale noteResolved corrupted replaced entry: ok=%v st=%+v", okNew, stNew)
	}
	dlNew.Close()
}

type testRoundTripFunc func(*http.Request) (*http.Response, error)

func (f testRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
