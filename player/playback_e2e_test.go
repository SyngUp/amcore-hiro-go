package player_test

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/amhelper"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/ampapi/browse"
	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/cdnhttp"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/playback"
	"github.com/SyngUp/amcore-hiro-go/player"
)

func encryptCBCSBlocks(t *testing.T, keyBytes, ivBytes, plain []byte) []byte {
	t.Helper()
	blk, err := aes.NewCipher(keyBytes)
	if err != nil {
		t.Fatal(err)
	}
	ct := bytes.Clone(plain)
	aligned := len(ct) &^ (aes.BlockSize - 1)
	if aligned > 0 {
		cipher.NewCBCEncrypter(blk, ivBytes).CryptBlocks(ct[:aligned], ct[:aligned])
	}
	return ct
}

func makeLoudnessPayload(lkfsCode byte, truePeak uint16) []byte {
	peaks := uint32(truePeak & 0xfff)
	return []byte{
		1, 0, 0, 0, 1,
		0, 0, 0,
		byte(peaks >> 16), byte(peaks >> 8), byte(peaks),
		0x23, 1, 1, lkfsCode, 0x23,
	}
}

func encodeMP4Box(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func injectLudtIntoInit(t *testing.T, initBytes []byte) []byte {
	t.Helper()
	ludt := encodeMP4Box("ludt", append(
		encodeMP4Box("tlou", makeLoudnessPayload(167, 782)),
		encodeMP4Box("alou", makeLoudnessPayload(176, 727))...,
	))
	udta := encodeMP4Box("udta", ludt)
	ftypSize := int(binary.BigEndian.Uint32(initBytes[0:4]))
	moovBody := initBytes[ftypSize+8:]
	var newMoov []byte
	injected := false
	for pos := 0; pos < len(moovBody); {
		sz := int(binary.BigEndian.Uint32(moovBody[pos : pos+4]))
		typ := string(moovBody[pos+4 : pos+8])
		box := moovBody[pos : pos+sz]
		if typ == "trak" && !injected {
			injected = true
			trakBody := append(bytes.Clone(box[8:]), udta...)
			newMoov = append(newMoov, encodeMP4Box("trak", trakBody)...)
		} else {
			newMoov = append(newMoov, box...)
		}
		pos += sz
	}
	return append(bytes.Clone(initBytes[:ftypSize]), encodeMP4Box("moov", newMoov)...)
}

// buildTwoKeyEncryptedALAC turns player/testdata/seek.m4a (a real 2-second
// 44.1 kHz ALAC file) into a FairPlay CBCS-encrypted fragmented MP4 whose first
// fragment (>1s) uses sample description 1 (PrefetchKey) and second fragment
// uses sample description 2 (per-song TrackKey).
func buildTwoKeyEncryptedALAC(t *testing.T) (mp4Bytes []byte, headLen, seg1Len int, prefKey, trackKey *fairplay.Key) {
	t.Helper()
	raw, err := os.ReadFile("testdata/seek.m4a")
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := mp4ff.DecodeFile(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	srcTrak := decoded.Moov.Traks[0]
	alacBox := srcTrak.Mdia.Minf.Stbl.Stsd.Alac
	if alacBox == nil {
		t.Fatal("seek.m4a missing alac sample entry")
	}
	stbl := srcTrak.Mdia.Minf.Stbl
	nrSamples := stbl.Stsz.SampleNumber
	var samples [][]byte
	var durations []uint32
	for i := uint32(1); i <= nrSamples; i++ {
		chunkNr, firstSampleInChunk, err := stbl.Stsc.ChunkNrFromSampleNr(int(i))
		if err != nil {
			t.Fatal(err)
		}
		off, err := stbl.Stco.GetOffset(chunkNr)
		if err != nil {
			t.Fatal(err)
		}
		for s := firstSampleInChunk; s < int(i); s++ {
			off += uint64(stbl.Stsz.GetSampleSize(s))
		}
		sz := stbl.Stsz.GetSampleSize(int(i))
		samples = append(samples, bytes.Clone(raw[off:off+uint64(sz)]))
		_, dur, err := stbl.Stts.GetDecodeTime(i)
		if err != nil {
			t.Fatal(err)
		}
		durations = append(durations, dur)
	}
	if len(samples) < 16 {
		t.Fatalf("expected >=16 ALAC frames in seek.m4a, got %d", len(samples))
	}

	prefKeyBytes := bytes.Repeat([]byte{0x12}, 16)
	prefIVBytes := bytes.Repeat([]byte{0x34}, 16)
	trackKeyBytes := bytes.Repeat([]byte{0x56}, 16)
	trackIVBytes := bytes.Repeat([]byte{0x78}, 16)
	prefKey, err = fairplay.NewKey(prefKeyBytes, prefIVBytes)
	if err != nil {
		t.Fatal(err)
	}
	trackKey, err = fairplay.NewKey(trackKeyBytes, trackIVBytes)
	if err != nil {
		t.Fatal(err)
	}

	makeEnca := func() *mp4ff.AudioSampleEntryBox {
		entry := mp4ff.NewAudioSampleEntryBox("enca")
		entry.SampleRate = alacBox.SampleRate
		entry.ChannelCount = alacBox.ChannelCount
		entry.SampleSize = alacBox.SampleSize
		if alacBox.Alac != nil {
			cp := *alacBox.Alac
			entry.AddChild(&cp)
		}
		sinf := &mp4ff.SinfBox{}
		sinf.AddChild(&mp4ff.FrmaBox{DataFormat: "alac"})
		sinf.AddChild(&mp4ff.SchmBox{SchemeType: "cbcs", SchemeVersion: 0x00010000})
		schi := &mp4ff.SchiBox{}
		schi.AddChild(&mp4ff.TencBox{
			Version:               1,
			DefaultCryptByteBlock: 1,
			DefaultIsProtected:    1,
			DefaultKID:            make(mp4ff.UUID, 16),
			DefaultConstantIV:     make([]byte, 16),
		})
		sinf.AddChild(schi)
		entry.AddChild(sinf)
		return entry
	}

	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(srcTrak.Mdia.Mdhd.Timescale, "audio", "und")
	trak.Mdia.Minf.Stbl.Stsd.AddChild(makeEnca())
	trak.Mdia.Minf.Stbl.Stsd.AddChild(makeEnca())

	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		t.Fatal(err)
	}
	head := injectLudtIntoInit(t, initBuf.Bytes())

	// Split after 12 samples (~1.11s at 44100/4096) so OutputRefragment flushes
	// a full playable 1s chunk from moof #0 before moof #1 is read.
	split := 12
	var out bytes.Buffer
	out.Write(head)

	var dt uint64
	encodeFrag := func(seq, sdIndex uint32, from, to int, kBytes, ivBytes []byte) int {
		before := out.Len()
		frag, err := mp4ff.CreateFragment(seq, trak.Tkhd.TrackID)
		if err != nil {
			t.Fatal(err)
		}
		frag.Moof.Traf.Tfhd.Flags |= mp4ff.TfhdSampleDescriptionIndexPresentFlag
		frag.Moof.Traf.Tfhd.SampleDescriptionIndex = sdIndex
		for i := from; i < to; i++ {
			ct := encryptCBCSBlocks(t, kBytes, ivBytes, samples[i])
			frag.AddFullSample(mp4ff.FullSample{
				Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, durations[i], uint32(len(ct)), 0),
				DecodeTime: dt,
				Data:       ct,
			})
			dt += uint64(durations[i])
		}
		if err := frag.Encode(&out); err != nil {
			t.Fatal(err)
		}
		return out.Len() - before
	}

	seg1Len = encodeFrag(1, 1, 0, split, prefKeyBytes, prefIVBytes)
	encodeFrag(2, 2, split, len(samples), trackKeyBytes, trackIVBytes)
	return out.Bytes(), len(head), seg1Len, prefKey, trackKey
}

type e2eEngine struct {
	m3u8URL  string
	prefKey  *fairplay.Key
	trackKey *fairplay.Key

	m3u8Hits atomic.Int32
	keyHits  atomic.Int32

	mu       sync.Mutex
	keyHooks map[string]func(ctx context.Context, adamID, uri string) (*fairplay.Key, error)
}

func (e *e2eEngine) Ready() bool       { return true }
func (e *e2eEngine) Regions() []string { return []string{"us"} }
func (e *e2eEngine) Accounts() []amcore.AccountInfo {
	return []amcore.AccountInfo{{ID: "acct-1", Region: "us", Ready: true}}
}
func (e *e2eEngine) MediaUserToken(_ context.Context, _ string, _ bool) (amcore.Token, error) {
	return amcore.Token{MusicToken: "mut-e2e", Region: "us", AccountID: "acct-1", NextRefreshAt: time.Now().Add(time.Hour)}, nil
}
func (e *e2eEngine) M3U8(_ context.Context, _ string) (string, error) {
	e.m3u8Hits.Add(1)
	return e.m3u8URL, nil
}
func (e *e2eEngine) Key(ctx context.Context, adamID, keyURI string) (*fairplay.Key, error) {
	e.keyHits.Add(1)
	e.mu.Lock()
	hook := e.keyHooks[adamID]
	e.mu.Unlock()
	if hook != nil {
		return hook(ctx, adamID, keyURI)
	}
	if keyURI == hls.PrefetchKey {
		return e.prefKey, nil
	}
	return e.trackKey, nil
}
func (e *e2eEngine) InvalidateKey(string) {}

func (e *e2eEngine) setKeyHook(adamID string, fn func(context.Context, string, string) (*fairplay.Key, error)) {
	e.mu.Lock()
	if e.keyHooks == nil {
		e.keyHooks = map[string]func(context.Context, string, string) (*fairplay.Key, error){}
	}
	if fn == nil {
		delete(e.keyHooks, adamID)
	} else {
		e.keyHooks[adamID] = fn
	}
	e.mu.Unlock()
}

type e2eStack struct {
	cdn          *httptest.Server
	amp          *httptest.Server
	api          *ampapi.Client
	eng          *e2eEngine
	cacheDir     string
	songCache    *player.Cache
	songHits     atomic.Int32
	metaSongHits atomic.Int32
	prepareHits  atomic.Int32
	songSawAhead atomic.Bool

	mu          sync.Mutex
	onAheadPrep func(*http.Request) error
}

func (st *e2eStack) setAheadPrepHook(fn func(*http.Request) error) {
	st.mu.Lock()
	st.onAheadPrep = fn
	st.mu.Unlock()
}

func newE2EStack(t *testing.T) *e2eStack {
	t.Helper()
	mp4Data, headLen, seg1Len, prefKey, trackKey := buildTwoKeyEncryptedALAC(t)
	seg2Off := headLen + seg1Len
	seg2Len := len(mp4Data) - seg2Off

	master48 := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-48000-24",NAME="ALAC48",SAMPLE-RATE=48000,BIT-DEPTH=24
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=1500000,BANDWIDTH=1600000,AUDIO="audio-alac-stereo-48000-24"
alac48.m3u8
`
	master96 := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-96000-24",NAME="ALAC96",SAMPLE-RATE=96000,BIT-DEPTH=24
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=3200000,BANDWIDTH=3500000,AUDIO="audio-alac-stereo-96000-24"
alac96.m3u8
`
	mediaPlaylist := func(keyID string) string {
		return fmt.Sprintf(`#EXTM3U
#EXT-X-TARGETDURATION:15
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="%s",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-MAP:URI="song.mp4",BYTERANGE="%d@0"
#EXTINF:1.11,
#EXT-X-BYTERANGE:%d@%d
song.mp4
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/%s/c23",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:0.89,
#EXT-X-BYTERANGE:%d@%d
song.mp4
#EXT-X-ENDLIST
`, hls.PrefetchKey, headLen, seg1Len, headLen, keyID, seg2Len, seg2Off)
	}

	st := &e2eStack{
		cacheDir:  t.TempDir(),
		songCache: player.NewCache(t.TempDir(), 32<<20),
	}
	st.eng = &e2eEngine{
		m3u8URL:  "https://aod-ssl.itunes.apple.com/device96/master.m3u8",
		prefKey:  prefKey,
		trackKey: trackKey,
	}

	st.cdn = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cat48/master.m3u8":
			_, _ = w.Write([]byte(master48))
		case "/device96/master.m3u8":
			_, _ = w.Write([]byte(master96))
		case "/cat48/alac48.m3u8":
			_, _ = w.Write([]byte(mediaPlaylist("cat48")))
		case "/device96/alac96.m3u8":
			_, _ = w.Write([]byte(mediaPlaylist("dev96")))
		case "/cat48/song.mp4", "/device96/song.mp4":
			if r.Header.Get("Range") == "" || r.Header.Get("Range") != fmt.Sprintf("bytes=0-%d", (256<<10)-1) {
				st.songHits.Add(1)
			}
			http.ServeContent(w, r, "song.mp4", time.Time{}, bytes.NewReader(mp4Data))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(st.cdn.Close)

	st.amp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/catalog/us/albums/9000":
			_, _ = w.Write([]byte(`{
				"data":[{"id":"9000","type":"albums"}],
				"resources":{
					"albums":{"9000":{"id":"9000","type":"albums","attributes":{"name":"E2E Album"},"relationships":{"tracks":{"data":[
						{"id":"9001","type":"songs"},
						{"id":"9002","type":"songs"},
						{"id":"9003","type":"songs"}
					]}}}},
					"songs":{
						"9001":{"id":"9001","type":"songs","attributes":{"name":"Cold Song","audioTraits":["lossless"],"extendedAssetUrls":{"enhancedHls":"https://aod-ssl.itunes.apple.com/cat48/master.m3u8"}}},
						"9002":{"id":"9002","type":"songs","attributes":{"name":"Warm Blocked Song","audioTraits":["lossless"],"extendedAssetUrls":{"enhancedHls":"https://aod-ssl.itunes.apple.com/cat48/master.m3u8"}}},
						"9003":{"id":"9003","type":"songs","attributes":{"name":"Strict Upgrade Song","audioTraits":["lossless"],"extendedAssetUrls":{"enhancedHls":"https://aod-ssl.itunes.apple.com/cat48/master.m3u8"}}}
					}
				}
			}`))
		default:
			st.metaSongHits.Add(1)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(st.amp.Close)

	st.api = ampapi.NewClient(ampapi.Config{
		HTTPClient: &http.Client{Transport: e2eRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			cp := r.Clone(r.Context())
			cp.URL.Scheme = "http"
			cp.URL.Host = st.amp.Listener.Addr().String()
			cp.Host = cp.URL.Host
			return st.amp.Client().Transport.RoundTrip(cp)
		})},
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev-token", time.Now().Add(time.Hour), nil
		},
	})
	return st
}

type countingHost struct {
	inner *amhelper.Server
	st    *e2eStack
}

func (h *countingHost) Base() string { return h.inner.Base() }
func (h *countingHost) Close() error { return h.inner.Close() }
func (h *countingHost) WrapTransport(base http.RoundTripper) http.RoundTripper {
	wrapped := h.inner.WrapTransport(base)
	return e2eRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL != nil && r.URL.Hostname() == amhelper.InProcessHost {
			switch {
			case bytes.Contains([]byte(r.URL.Path), []byte("/prepare/")):
				h.st.prepareHits.Add(1)
				if r.URL.Query().Get("ahead") == "1" {
					h.st.mu.Lock()
					hook := h.st.onAheadPrep
					h.st.mu.Unlock()
					if hook != nil {
						if err := hook(r); err != nil {
							return nil, err
						}
					}
				}
			case bytes.Contains([]byte(r.URL.Path), []byte("/song/")):
				if r.URL.Query().Get("ahead") == "1" {
					h.st.songSawAhead.Store(true)
				}
			}
		}
		return wrapped.RoundTrip(r)
	})
}

func (st *e2eStack) openSession(t *testing.T) *amsdk.Session {
	t.Helper()
	edge := cdnhttp.NewEdgeTransport(cdnhttp.EdgeTransportOptions{
		DialTimeout:           5 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
	})
	sess, err := amsdk.NewSession(amsdk.SessionConfig{
		Playback: playback.Config{
			Scope:      playback.Scope{AccountID: "acct-1", Storefront: "us"},
			CacheDir:   st.cacheDir,
			HTTPClient: edge.Client(),
			API:        st.api,
		},
		Helper: amhelper.Config{
			Engine:       st.eng,
			Apple:        st.cdn.URL,
			CDNTransport: edge,
		},
		Start: func(cfg amhelper.Config) (amsdk.Host, error) {
			srv, err := amhelper.StartInProcess(cfg)
			if err != nil {
				return nil, err
			}
			return &countingHost{inner: srv, st: st}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

// assertStartsPlaying activates h on eng (muted) and verifies real decoded PCM
// advances playback position. Calling Activate instead of h.Stream.Read avoids
// racing with audio.Player's own decode goroutine. Pass requireUnstarved=false
// only when the test intentionally blocks a later fragment (e.g. TrackKey after
// a 1.1s moof #0) so decode-ahead legitimately hits the artificial barrier.
func assertStartsPlaying(t *testing.T, eng *player.Engine, h *player.TrackHandle, gen int64, requireUnstarved bool) {
	t.Helper()
	eng.SetVolume(0)
	if !eng.BeginGeneration(gen) {
		t.Fatalf("BeginGeneration(%d) rejected", gen)
	}
	if _, err := eng.Activate(h, player.ActivationRequest{Generation: gen}); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		snap := eng.State()
		if snap.Failed {
			t.Fatalf("playback failed while starting: %+v", snap)
		}
		if snap.Playing && (!requireUnstarved || !snap.Starved) && snap.Position >= 50*time.Millisecond {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("playback never advanced past buffering: %+v", eng.State())
}

// Cold-start playback from a browsed catalog album skips subPlaybackDispatch
// via enhancedHls and produces decoded PCM from moof #0 before TrackKey even
// unblocks; once TrackKey arrives, the full track commits to cache so a fresh
// session replays 48 kHz lossless under Hi-Res preference with zero network hits.
func TestE2EColdStartEnhancedHLSPrefetchKeyAndHiResCacheReplay(t *testing.T) {
	st := newE2EStack(t)
	sess := st.openSession(t)
	ctx := t.Context()

	alb, err := browse.New(st.api).RichAlbum(ctx, "us", "9000", browse.DetailOptions{})
	if err != nil || len(alb.Tracks) != 3 {
		t.Fatalf("RichAlbum = (%+v, %v)", alb, err)
	}
	for _, tr := range alb.Tracks {
		sess.NoteAudioMaster(tr.ID, tr.AudioTraits, tr.EnhancedHLS)
	}

	// Block TrackKey behind a barrier while allowing PrefetchKey immediately.
	releaseTrackKey := make(chan struct{})
	st.eng.setKeyHook("9001", func(ctx context.Context, _ string, uri string) (*fairplay.Key, error) {
		if uri == hls.PrefetchKey {
			return st.eng.prefKey, nil
		}
		select {
		case <-releaseTrackKey:
			return st.eng.trackKey, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})

	eng := player.NewEngine(player.Events{}, player.WithCache(st.songCache))
	defer eng.Close()
	eng.SetHTTPClient(sess.HTTPClient())

	// 1. Cold start under Hi-Res preference: must start & play real PCM before TrackKey unblocks!
	h, err := eng.PrepareSong(ctx, ctx, sess, "cold-9001", playback.Request{ID: "9001", Kind: playback.KindCatalog, Quality: "hires"})
	if err != nil {
		t.Fatalf("PrepareSong(cold): %v", err)
	}
	if h.Info.Quality != "lossless" || h.Format.SampleRate != 44100 {
		h.Close()
		t.Fatalf("unexpected cold format: info=%+v fmt=%+v", h.Info, h.Format)
	}
	dl := h.Download
	assertStartsPlaying(t, eng, h, 1, false)
	if st.eng.m3u8Hits.Load() != 0 {
		t.Fatalf("enhancedHls fast path unexpectedly called M3U8 %d times", st.eng.m3u8Hits.Load())
	}
	if st.metaSongHits.Load() != 0 {
		t.Fatalf("cold play unexpectedly fetched song metadata %d times", st.metaSongHits.Load())
	}

	// 2. Unblock TrackKey and wait for full download + cache commit.
	close(releaseTrackKey)
	deadline := time.Now().Add(5 * time.Second)
	for !dl.Done() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !dl.Done() {
		t.Fatal("download did not finish after TrackKey unblocked")
	}
	eng.Stop()

	// 3. Open a fresh Session (simulating app restart) and replay under "hires":
	// must hit disk cache directly with ZERO prepare, M3U8, key, or media hits!
	sess2 := st.openSession(t)
	eng.SetHTTPClient(sess2.HTTPClient())
	prepBefore := st.prepareHits.Load()
	m3u8Before := st.eng.m3u8Hits.Load()
	keyBefore := st.eng.keyHits.Load()
	songBefore := st.songHits.Load()

	h2, err := eng.PrepareSong(ctx, ctx, sess2, "replay-9001", playback.Request{ID: "9001", Kind: playback.KindCatalog, Quality: "hires"})
	if err != nil {
		t.Fatalf("PrepareSong(replay): %v", err)
	}
	assertStartsPlaying(t, eng, h2, 2, true)
	eng.Stop()

	if st.prepareHits.Load() != prepBefore || st.eng.m3u8Hits.Load() != m3u8Before ||
		st.eng.keyHits.Load() != keyBefore || st.songHits.Load() != songBefore {
		t.Fatalf("Hi-Res replay missed disk cache: prepare +%d, m3u8 +%d, keys +%d, media +%d",
			st.prepareHits.Load()-prepBefore, st.eng.m3u8Hits.Load()-m3u8Before,
			st.eng.keyHits.Load()-keyBefore, st.songHits.Load()-songBefore)
	}

	// 4. Legacy v1.3.0/v1.3.1 cache entry (no NoHiRes flag): first Hi-Res play
	// after upgrade reuses local audio (0 media downloads) and backfills NoHiRes
	// so the next fresh-session replay hits disk with 0 prepare calls.
	legacyBytes, err := os.ReadFile("testdata/seek.m4a")
	if err != nil {
		t.Fatal(err)
	}
	legacyScope := sess2.Scope().AudioKey(playback.QualityPolicy{}, "hires")
	legacyID := playback.ScopedID(legacyScope, "9002")
	// Seed via Cache directly using a real HTTP 200 body so keep writes legacy JSON (NoHiRes=false).
	dlReal := st.songCache.Download(ctx, legacyID, "lossless", &player.StreamInfo{
		URL: "http://legacy.invalid/seed.m4a", Type: "m4a", Quality: "lossless", Size: int64(len(legacyBytes)),
	}, player.DownloadOptions{Client: &http.Client{Transport: e2eRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        make(http.Header),
			Body:          ioNopCloserBytes(legacyBytes),
			ContentLength: int64(len(legacyBytes)),
			Request:       r,
		}, nil
	})}})
	for !dlReal.Done() {
		time.Sleep(5 * time.Millisecond)
	}
	dlReal.Close()
	if st.songCache.Has(legacyID, "hires") {
		t.Fatal("expected legacy lossless entry without NoHiRes to miss initial hires probe")
	}

	sess2.NoteAudioMaster("9002", []string{"lossless"}, "https://aod-ssl.itunes.apple.com/cat48/master.m3u8")
	songBefore = st.songHits.Load()
	hLeg, err := eng.PrepareSong(ctx, ctx, sess2, "legacy-first", playback.Request{ID: "9002", Kind: playback.KindCatalog, Quality: "hires"})
	if err != nil {
		t.Fatalf("PrepareSong(legacy first): %v", err)
	}
	assertStartsPlaying(t, eng, hLeg, 3, true)
	eng.Stop()
	if st.songHits.Load() != songBefore {
		t.Fatalf("legacy lossless entry was re-downloaded (%d media hits)", st.songHits.Load()-songBefore)
	}
	if !st.songCache.Has(legacyID, "hires") {
		t.Fatal("legacy lossless entry was not backfilled with NoHiRes")
	}
}

func ioNopCloserBytes(b []byte) *bytesReadCloser {
	return &bytesReadCloser{Reader: bytes.NewReader(b)}
}

type bytesReadCloser struct{ *bytes.Reader }

func (*bytesReadCloser) Close() error { return nil }

type e2eRoundTripFunc func(*http.Request) (*http.Response, error)

func (f e2eRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A slow or stuck background Warm(Ahead: true) must never block a foreground
// play of the same track, and cached song URLs must never carry ahead=1.
func TestE2EForegroundSupersedesBlockedWarmAndStrictBypassesCatalogCache(t *testing.T) {
	st := newE2EStack(t)
	sess := st.openSession(t)
	ctx := t.Context()

	sess.NoteAudioMaster("9002", []string{"lossless"}, "https://aod-ssl.itunes.apple.com/cat48/master.m3u8")
	sess.NoteAudioMaster("9003", []string{"lossless"}, "https://aod-ssl.itunes.apple.com/cat48/master.m3u8")

	aheadEntered := make(chan struct{})
	aheadCanceled := make(chan struct{})
	var enteredOnce sync.Once
	st.setAheadPrepHook(func(r *http.Request) error {
		enteredOnce.Do(func() { close(aheadEntered) })
		<-r.Context().Done()
		select {
		case <-aheadCanceled:
		default:
			close(aheadCanceled)
		}
		return r.Context().Err()
	})
	defer st.setAheadPrepHook(nil)

	warmErr := make(chan error, 1)
	go func() {
		warmErr <- sess.Warm(ctx, playback.Request{ID: "9002", Kind: playback.KindCatalog, Quality: "hires", Ahead: true})
	}()
	select {
	case <-aheadEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("background Warm never reached /prepare?ahead=1")
	}

	eng := player.NewEngine(player.Events{}, player.WithCache(st.songCache))
	defer eng.Close()
	eng.SetHTTPClient(sess.HTTPClient())

	// Foreground PrepareSong must supersede blocked Warm immediately and start playing.
	h, err := eng.PrepareSong(ctx, ctx, sess, "fg-9002", playback.Request{ID: "9002", Kind: playback.KindCatalog, Quality: "hires"})
	if err != nil {
		t.Fatalf("foreground PrepareSong failed: %v", err)
	}
	assertStartsPlaying(t, eng, h, 1, true)
	eng.Stop()

	select {
	case <-aheadCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked ahead Warm was not canceled when foreground superseded it")
	}
	if err := <-warmErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("superseded Warm err = %v, want context.Canceled", err)
	}
	if st.songSawAhead.Load() {
		t.Fatal("foreground /song request leaked ahead=1")
	}

	// Catalog 48 kHz play for 9003 must not poison a subsequent Strict Hi-Res play
	// whose device manifest actually offers 96 kHz.
	hCat, err := eng.PrepareSong(ctx, ctx, sess, "cat-9003", playback.Request{ID: "9003", Kind: playback.KindCatalog, Quality: "hires"})
	if err != nil {
		t.Fatalf("catalog PrepareSong(9003): %v", err)
	}
	if hCat.Info.Quality != "lossless" || st.eng.m3u8Hits.Load() != 0 {
		hCat.Close()
		t.Fatalf("catalog 9003 got quality=%s m3u8Hits=%d", hCat.Info.Quality, st.eng.m3u8Hits.Load())
	}
	hCat.Close()

	hStrict, err := eng.PrepareSong(ctx, ctx, sess, "strict-9003", playback.Request{
		ID:      "9003",
		Kind:    playback.KindCatalog,
		Quality: "hires",
		Policy:  playback.QualityPolicy{Mode: playback.Strict},
	})
	if err != nil {
		t.Fatalf("Strict Hi-Res PrepareSong(9003) poisoned by catalog cache: %v", err)
	}
	if hStrict.Info.Quality != "hires" || hStrict.Info.SampleRate != 96000 || st.eng.m3u8Hits.Load() != 1 {
		hStrict.Close()
		t.Fatalf("Strict 9003 = quality=%s rate=%d m3u8Hits=%d", hStrict.Info.Quality, hStrict.Info.SampleRate, st.eng.m3u8Hits.Load())
	}
	assertStartsPlaying(t, eng, hStrict, 2, true)
	eng.Stop()
}
