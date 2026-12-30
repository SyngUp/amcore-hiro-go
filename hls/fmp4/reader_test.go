package fmp4

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
	"github.com/SyngUp/amcore-hiro-go/hls"
)

func buildClearFMP4Track(t *testing.T, trackID uint32, handler string, timescale uint32, segTFDT []uint64) (initBytes []byte, frags [][]byte) {
	t.Helper()
	init := mp4ff.CreateEmptyInit()
	init.AddEmptyTrack(timescale, handler, "und")
	trak := init.Moov.Trak
	trak.Tkhd.TrackID = trackID
	if handler == "video" {
		_ = trak.SetAVCDescriptor("avc1", [][]byte{{0x67, 0x42, 0x00, 0x1e}}, [][]byte{{0x68, 0xce, 0x38, 0x80}}, true)
	} else {
		_ = trak.SetAACDescriptor(2, int(timescale))
	}
	init.Moov.Mvex.Trex.TrackID = trackID

	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		t.Fatalf("encode init: %v", err)
	}
	initBytes = initBuf.Bytes()

	for i, tfdt := range segTFDT {
		frag, err := mp4ff.CreateFragment(uint32(i+1), trackID)
		if err != nil {
			t.Fatalf("CreateFragment: %v", err)
		}
		frag.AddFullSample(mp4ff.FullSample{
			Sample: mp4ff.Sample{
				Flags: 0x02000000,
				Dur:   timescale,
				Size:  16,
			},
			DecodeTime: tfdt,
			Data:       bytes.Repeat([]byte{byte(0xA0 + i)}, 16),
		})
		var fb bytes.Buffer
		if err := frag.Encode(&fb); err != nil {
			t.Fatalf("encode frag %d: %v", i, err)
		}
		frags = append(frags, fb.Bytes())
	}
	return initBytes, frags
}

func buildCBCSAudioFMP4Track(t *testing.T, key, iv, plain []byte) (initBytes, fragBytes []byte) {
	t.Helper()
	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(48000, "audio", "und")
	trak.Tkhd.TrackID = 1
	ase := mp4ff.CreateAudioSampleEntryBox("enca", 2, 16, 48000, nil)
	sinf := &mp4ff.SinfBox{}
	sinf.AddChild(&mp4ff.FrmaBox{DataFormat: "mp4a"})
	sinf.AddChild(&mp4ff.SchmBox{SchemeType: "cbcs", SchemeVersion: 0x00010000})
	schi := &mp4ff.SchiBox{}
	tenc := &mp4ff.TencBox{
		Version:                1,
		DefaultIsProtected:     1,
		DefaultPerSampleIVSize: 0,
		DefaultKID:             mp4ff.UUID(bytes.Repeat([]byte{0xEE}, 16)),
		DefaultConstantIV:      bytes.Clone(iv),
	}
	schi.AddChild(tenc)
	sinf.AddChild(schi)
	ase.AddChild(sinf)
	trak.Mdia.Minf.Stbl.Stsd.AddChild(ase)

	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		t.Fatalf("encode enc init: %v", err)
	}

	// Encrypt sample with AES-128-CBC (cbcs full-sample audio encryption).
	blk, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	encSample := append([]byte(nil), plain...)
	fullBlocks := (len(encSample) / 16) * 16
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(encSample[:fullBlocks], encSample[:fullBlocks])

	frag, err := mp4ff.CreateFragment(1, 1)
	if err != nil {
		t.Fatal(err)
	}
	frag.AddFullSample(mp4ff.FullSample{
		Sample: mp4ff.Sample{
			Flags: 0x02000000,
			Dur:   1024,
			Size:  uint32(len(encSample)),
		},
		DecodeTime: 480000, // 10s
		Data:       encSample,
	})
	var fb bytes.Buffer
	if err := frag.Encode(&fb); err != nil {
		t.Fatal(err)
	}
	return initBuf.Bytes(), fb.Bytes()
}

func TestNewTrackValidationAndSignedQuery(t *testing.T) {
	t.Parallel()
	const plURL = "https://cdn.example.com/mv/v.m3u8?accessKey=xyz"
	pl, err := hls.ParseEncryptedMediaPlaylist(`#EXTM3U
#EXT-X-MAP:URI="init.mp4",BYTERANGE="500@0"
#EXTINF:4.0,
#EXT-X-BYTERANGE:1000@500
seg.m4s
#EXT-X-ENDLIST
`, plURL)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := NewTrack(plURL, "avc1.640028", pl, nil, nil)
	if err != nil {
		t.Fatalf("NewTrack: %v", err)
	}
	if tr.Init.URL != "https://cdn.example.com/mv/init.mp4?accessKey=xyz" || tr.Segments[0].URL != "https://cdn.example.com/mv/seg.m4s?accessKey=xyz" {
		t.Fatalf("signed query not preserved: init=%q seg=%q", tr.Init.URL, tr.Segments[0].URL)
	}
	if TrackDuration(tr) != 4*time.Second {
		t.Fatalf("TrackDuration = %v, want 4s", TrackDuration(tr))
	}

	// Discontinuous playlist rejected.
	pl.Segments[0].Discontinuity = true
	if _, err := NewTrack(plURL, "avc1.640028", pl, nil, nil); !errors.Is(err, ErrDiscontinuousPlaylist) {
		t.Fatalf("discontinuous err = %v, want ErrDiscontinuousPlaylist", err)
	}

	// Non-nil zero-length ByteRange (#EXT-X-BYTERANGE:0@120) must return an error instead of dropping Range to nil.
	zeroPL, err := hls.ParseEncryptedMediaPlaylist(`#EXTM3U
#EXT-X-MAP:URI="init.mp4",BYTERANGE="500@0"
#EXTINF:4.0,
#EXT-X-BYTERANGE:0@120
seg.m4s
#EXT-X-ENDLIST
`, plURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewTrack(plURL, "avc1.640028", zeroPL, nil, nil); err == nil {
		t.Fatal("expected error for non-nil zero-length ByteRange in NewTrack")
	}
}

func TestInitCacheIsolationAndCloning(t *testing.T) {
	t.Parallel()
	var cache InitCache
	var calls atomic.Int32
	fetch := func() ([]byte, error) {
		calls.Add(1)
		return []byte("init-bytes"), nil
	}
	b1, err := cache.Read(t.Context(), "https://cdn/a.mp4?k=1", &hls.ByteRange{Offset: 0, Length: 10}, fetch)
	if err != nil || string(b1) != "init-bytes" {
		t.Fatalf("Read 1 = %q, %v", b1, err)
	}
	b1[0] = 'X'
	b2, err := cache.Read(t.Context(), "https://cdn/a.mp4?k=1", &hls.ByteRange{Offset: 0, Length: 10}, fetch)
	if err != nil || string(b2) != "init-bytes" || calls.Load() != 1 {
		t.Fatalf("Read 2 = %q, err=%v, calls=%d", b2, err, calls.Load())
	}
	// Different signed URL is a miss.
	if _, err := cache.Read(t.Context(), "https://cdn/a.mp4?k=2", &hls.ByteRange{Offset: 0, Length: 10}, fetch); err != nil || calls.Load() != 2 {
		t.Fatalf("different URL should miss: err=%v calls=%d", err, calls.Load())
	}
}

func TestReaderDualTrackTimelineSeekPrimeAndCBCSDecrypt(t *testing.T) {
	t.Parallel()
	vInit, vFrags := buildClearFMP4Track(t, 1, "video", 90000, []uint64{900000, 1260000})
	key := bytes.Repeat([]byte{0x11}, 16)
	iv := bytes.Repeat([]byte{0x22}, 16)
	plainAudio := append([]byte("AUDIO-PLAIN-0123"), bytes.Repeat([]byte{0x5A}, 32)...)
	aInit, aFrag0 := buildCBCSAudioFMP4Track(t, key, iv, plainAudio)

	// Pack video init + 2 frags into one ranged file to exercise Range fetching too.
	vFile := append(append(append([]byte(nil), vInit...), vFrags[0]...), vFrags[1]...)
	vInitLen := int64(len(vInit))
	vFrag0Len := int64(len(vFrags[0]))
	vFrag1Len := int64(len(vFrags[1]))

	var initFetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v.mp4":
			rng := r.Header.Get("Range")
			if rng == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			spec := strings.TrimPrefix(rng, "bytes=")
			sStr, eStr, _ := strings.Cut(spec, "-")
			s, _ := strconv.Atoi(sStr)
			e, _ := strconv.Atoi(eStr)
			if s == 0 {
				initFetches.Add(1)
			}
			chunk := vFile[s : e+1]
			w.Header().Set("Content-Range", "bytes "+sStr+"-"+eStr+"/"+strconv.Itoa(len(vFile)))
			w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(chunk)
		case "/a_init.mp4":
			initFetches.Add(1)
			_, _ = w.Write(aInit)
		case "/a_0.m4s":
			_, _ = w.Write(aFrag0)
		case "/a_1.m4s":
			_, _ = w.Write(aFrag0)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	plan := &Plan{
		Video: Track{
			Codec: "avc1.640028",
			Init:  Piece{URL: srv.URL + "/v.mp4", Range: &hls.ByteRange{Offset: 0, Length: vInitLen, HasOffset: true}},
			Segments: []Piece{
				{URL: srv.URL + "/v.mp4", Range: &hls.ByteRange{Offset: vInitLen, Length: vFrag0Len, HasOffset: true}, Duration: 4.0},
				{URL: srv.URL + "/v.mp4", Range: &hls.ByteRange{Offset: vInitLen + vFrag0Len, Length: vFrag1Len, HasOffset: true}, Duration: 4.0},
			},
		},
		Audio: Track{
			Codec: "mp4a.40.2",
			Key:   key,
			IV:    iv,
			Init:  Piece{URL: srv.URL + "/a_init.mp4"},
			Segments: []Piece{
				{URL: srv.URL + "/a_0.m4s", Duration: 3.0},
				{URL: srv.URL + "/a_1.m4s", Duration: 5.0},
			},
		},
		Bandwidth: 5_000_000,
	}

	var initCache InitCache
	rd, err := OpenWithOptions(t.Context(), plan, OpenOptions{
		HTTPClient: srv.Client(),
		InitCache:  &initCache,
	})
	if err != nil {
		t.Fatalf("OpenWithOptions: %v", err)
	}
	if rd.Duration() != 8*time.Second || !rd.HasAudio() {
		t.Fatalf("Duration=%v HasAudio=%v", rd.Duration(), rd.HasAudio())
	}
	// Merged timeline: t=0 (v0,a0), t=3s (a1), t=4s (v1) => 3 entries.
	if rd.SegmentCount() != 3 {
		t.Fatalf("SegmentCount = %d, want 3", rd.SegmentCount())
	}
	if idx := rd.SegmentIndexForTime(4500 * time.Millisecond); idx != 1 {
		// At 4.5s, v1 starts at 4s (idx 2) and a1 starts at 3s (idx 1), so seek backs up to idx 1!
		t.Fatalf("SegmentIndexForTime(4.5s) = %d, want 1", idx)
	}
	if vi, start, ok := rd.VideoSegmentAtTimeline(2); !ok || vi != 1 || start != 4*time.Second {
		t.Fatalf("VideoSegmentAtTimeline(2) = (%d, %v, %v), want (1, 4s, true)", vi, start, ok)
	}

	// PrimeAudio decrypts audio segment 0 and exposes presentation origin (10s).
	primedA, err := rd.PrimeAudio(t.Context())
	if err != nil {
		t.Fatalf("PrimeAudio: %v", err)
	}
	if !bytes.Contains(primedA, plainAudio) {
		t.Fatal("decrypted audio fragment missing plaintext payload")
	}
	if orig, ok := rd.Audio.SegmentOrigin(primedA); !ok || orig != 10*time.Second {
		t.Fatalf("Audio.SegmentOrigin = (%v, %v), want (10s, true)", orig, ok)
	}
	// Prepared audio init must be plaintext mp4a (not enca).
	if bytes.Contains(rd.AudioInit(), []byte("enca")) {
		t.Fatal("AudioInit still contains enca after PrepareInit")
	}

	// ReadSegmentPair(0) reuses primedA and reads v0.
	v0, a0, err := rd.ReadSegmentPair(t.Context(), 0)
	if err != nil {
		t.Fatalf("ReadSegmentPair(0): %v", err)
	}
	if !bytes.Equal(a0, primedA) || len(v0) == 0 {
		t.Fatalf("ReadSegmentPair(0) unexpected: len(v0)=%d a0Equal=%v", len(v0), bytes.Equal(a0, primedA))
	}
	if orig, ok := rd.Video.SegmentOrigin(v0); !ok || orig != 10*time.Second {
		t.Fatalf("Video.SegmentOrigin = (%v, %v), want (10s, true)", orig, ok)
	}

	// Direct DecryptSegment works standalone for pre-fetched raw segments.
	decDirect, err := rd.Audio.DecryptSegment(t.Context(), aFrag0)
	if err != nil || !bytes.Contains(decDirect, plainAudio) {
		t.Fatalf("DecryptSegment err=%v containsPlain=%v", err, bytes.Contains(decDirect, plainAudio))
	}

	// Reopening with warm InitCache hits cache (zero extra init HTTP fetches).
	before := initFetches.Load()
	if _, err := OpenWithOptions(t.Context(), plan, OpenOptions{
		HTTPClient: srv.Client(),
		InitCache:  &initCache,
	}); err != nil {
		t.Fatalf("second OpenWithOptions: %v", err)
	}
	if initFetches.Load() != before {
		t.Fatalf("InitCache missed on reopen: fetches %d -> %d", before, initFetches.Load())
	}
}

func TestReaderConcurrentReadSegmentPairPreservesPrimedAudio(t *testing.T) {
	t.Parallel()
	vInit, vFrags := buildClearFMP4Track(t, 1, "video", 90000, []uint64{900000, 1260000})
	aInit, aFrags := buildClearFMP4Track(t, 2, "audio", 48000, []uint64{480000, 624000})

	var a0Fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v_init.mp4":
			_, _ = w.Write(vInit)
		case "/v_0.m4s":
			_, _ = w.Write(vFrags[0])
		case "/v_1.m4s":
			_, _ = w.Write(vFrags[1])
		case "/a_init.mp4":
			_, _ = w.Write(aInit)
		case "/a_0.m4s":
			a0Fetches.Add(1)
			_, _ = w.Write(aFrags[0])
		case "/a_1.m4s":
			_, _ = w.Write(aFrags[1])
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	plan := &Plan{
		Video: Track{
			Codec: "avc1.640028",
			Init:  Piece{URL: srv.URL + "/v_init.mp4"},
			Segments: []Piece{
				{URL: srv.URL + "/v_0.m4s", Duration: 4.0},
				{URL: srv.URL + "/v_1.m4s", Duration: 4.0},
			},
		},
		Audio: Track{
			Codec: "mp4a.40.2",
			Init:  Piece{URL: srv.URL + "/a_init.mp4"},
			Segments: []Piece{
				{URL: srv.URL + "/a_0.m4s", Duration: 3.0},
				{URL: srv.URL + "/a_1.m4s", Duration: 5.0},
			},
		},
	}

	rd, err := Open(t.Context(), srv.Client(), plan)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	primed, err := rd.PrimeAudio(t.Context())
	if err != nil {
		t.Fatalf("PrimeAudio: %v", err)
	}
	if a0Fetches.Load() != 1 {
		t.Fatalf("PrimeAudio fetches = %d, want 1", a0Fetches.Load())
	}

	// Reading non-0 timeline entry (index 1 has audio=1, video=-1) concurrently
	// with index 0 must neither race nor discard primed audio segment 0.
	var (
		wg         sync.WaitGroup
		a0Got      []byte
		a1Got      []byte
		err0, err1 error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, a1Got, err1 = rd.ReadSegmentPair(t.Context(), 1)
	}()
	go func() {
		defer wg.Done()
		_, a0Got, err0 = rd.ReadSegmentPair(t.Context(), 0)
	}()
	wg.Wait()
	if err0 != nil || err1 != nil {
		t.Fatalf("concurrent ReadSegmentPair err0=%v err1=%v", err0, err1)
	}
	if !bytes.Equal(a0Got, primed) || len(a1Got) == 0 {
		t.Fatalf("unexpected concurrent audio outputs: a0Equal=%v len(a1)=%d", bytes.Equal(a0Got, primed), len(a1Got))
	}
	if a0Fetches.Load() != 1 {
		t.Fatalf("primed audio 0 was discarded and re-fetched: fetches=%d, want 1", a0Fetches.Load())
	}
}

func TestTrackReaderSegmentDuration(t *testing.T) {
	t.Parallel()

	var nilReader *TrackReader
	if got := nilReader.SegmentDuration(0); got != 0 {
		t.Fatalf("nil.SegmentDuration(0) = %v, want 0", got)
	}
	if got := nilReader.SegmentDuration(-1); got != 0 {
		t.Fatalf("nil.SegmentDuration(-1) = %v, want 0", got)
	}

	empty := &TrackReader{}
	if got := empty.SegmentDuration(0); got != 0 {
		t.Fatalf("empty.SegmentDuration(0) = %v, want 0", got)
	}

	r := &TrackReader{
		track: Track{
			Segments: []Piece{
				{Duration: 3.0},
				{Duration: 4.5},
				{Duration: 6.006},
			},
		},
	}

	cases := []struct {
		index int
		want  time.Duration
	}{
		{index: -1, want: 0},
		{index: 0, want: 3 * time.Second},
		{index: 1, want: 4500 * time.Millisecond},
		{index: 2, want: time.Duration(6.006 * float64(time.Second))},
		{index: 3, want: 0},
		{index: 99, want: 0},
	}
	for _, tc := range cases {
		if got := r.SegmentDuration(tc.index); got != tc.want {
			t.Fatalf("SegmentDuration(%d) = %v, want %v", tc.index, got, tc.want)
		}
	}
}
