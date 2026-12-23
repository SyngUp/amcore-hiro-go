package amhelper

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/classic"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/wrapper"
)

func classicTestBox(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func makeAudioTestSinf2(iv []byte) []byte {
	blob := make([]byte, 0, 440)
	blob = append(blob, bytes.Repeat([]byte{0x00}, 24)...)
	blob = append(blob, 0x04, 0x10)
	blob = append(blob, iv...)
	blob = append(blob, 0x04, 0x82, 0x01, 0x5c)
	var hdr [12]byte
	binary.BigEndian.PutUint32(hdr[0:4], 0x24) // audio track type
	binary.BigEndian.PutUint32(hdr[8:12], 0x05000001)
	blob = append(blob, hdr[:]...)
	blob = append(blob, bytes.Repeat([]byte{0x33}, 16)...)
	blob = append(blob, bytes.Repeat([]byte{0x44}, 320)...)
	blob = append(blob, []byte("mp4a")...)
	blob = append(blob, 0x02, 0x05, 0x00, 0x11, 0x22, 0x33, 0x44)
	return blob
}

func buildClassicTestM4P(samples [][]byte, key, iv []byte) []byte {
	var mdatPayload []byte
	offs := make([]int, len(samples))
	blk, _ := aes.NewCipher(key)
	for i, s := range samples {
		offs[i] = len(mdatPayload)
		enc := bytes.Clone(s)
		nblk := (len(enc) / aes.BlockSize) * aes.BlockSize
		if nblk > 0 {
			cipher.NewCBCEncrypter(blk, iv).CryptBlocks(enc[:nblk], enc[:nblk])
		}
		mdatPayload = append(mdatPayload, enc...)
	}

	ftyp := classicTestBox("ftyp", []byte("M4P \x00\x00\x00\x00M4P mp42isom"))

	hdlrP := make([]byte, 16)
	copy(hdlrP[8:12], "soun")
	hdlr := classicTestBox("hdlr", hdlrP)

	sinf := classicTestBox("sinf", bytes.Repeat([]byte{0xaa}, 16))
	entryPayload := append(make([]byte, 28), sinf...)
	stsdP := make([]byte, 8)
	binary.BigEndian.PutUint32(stsdP[4:8], 1)
	stsdP = append(stsdP, classicTestBox("drms", entryPayload)...)
	stsd := classicTestBox("stsd", stsdP)

	stscP := make([]byte, 20)
	binary.BigEndian.PutUint32(stscP[4:8], 1)
	binary.BigEndian.PutUint32(stscP[8:12], 1)
	binary.BigEndian.PutUint32(stscP[12:16], uint32(len(samples)))
	binary.BigEndian.PutUint32(stscP[16:20], 1)
	stsc := classicTestBox("stsc", stscP)

	stszP := make([]byte, 12+4*len(samples))
	binary.BigEndian.PutUint32(stszP[8:12], uint32(len(samples)))
	for i, s := range samples {
		binary.BigEndian.PutUint32(stszP[12+4*i:16+4*i], uint32(len(s)))
	}
	stsz := classicTestBox("stsz", stszP)

	// Minimal ISO/IEC 14496-12 tlou box (-16.00 LKFS: (-16 + 57.75)*4 = 167).
	tlou := classicTestBox("tlou", []byte{
		0x00, 0x00, 0x00, 0x00, // version=0, flags=0
		0x00, 0x00, // downmix=0, drc=0
		0x00, 0x00, 0x00, // samplePeak=0, truePeak=0
		0x00,            // reserved
		0x01,            // measurement count = 1
		0x01, 167, 0x00, // method=1 (programLoudness), value=-16.00 LKFS, system=0
	})
	udta := classicTestBox("udta", classicTestBox("ludt", tlou))

	buildMoov := func(mdatDataStart int) []byte {
		stcoP := make([]byte, 12)
		binary.BigEndian.PutUint32(stcoP[4:8], 1)
		binary.BigEndian.PutUint32(stcoP[8:12], uint32(mdatDataStart))
		stco := classicTestBox("stco", stcoP)
		stbl := classicTestBox("stbl", bytes.Join([][]byte{stsd, stsc, stsz, stco}, nil))
		minf := classicTestBox("minf", stbl)
		mdia := classicTestBox("mdia", bytes.Join([][]byte{hdlr, minf}, nil))
		trak := classicTestBox("trak", bytes.Join([][]byte{mdia, udta}, nil))
		return classicTestBox("moov", trak)
	}

	probeMoov := buildMoov(0)
	// Include a large trailing free box after moov (matching Apple CDN .m4p layout)
	// so partial prefix reads exercise ReadLoudness on a truncated post-moov box.
	freePad := classicTestBox("free", make([]byte, 300<<10))
	mdatDataStart := len(ftyp) + len(probeMoov) + len(freePad) + 8
	moov := buildMoov(mdatDataStart)
	mdat := classicTestBox("mdat", mdatPayload)
	return bytes.Join([][]byte{ftyp, moov, freePad, mdat}, nil)
}

type classicTestEngine struct {
	m3u8Err      error
	classicDisp  *amcore.ClassicDispatch
	classicErr   error
	classicCalls int
	keyCalls     int
}

func (e *classicTestEngine) Ready() bool                    { return true }
func (e *classicTestEngine) Regions() []string              { return []string{"jp"} }
func (e *classicTestEngine) Accounts() []amcore.AccountInfo { return nil }
func (e *classicTestEngine) MediaUserToken(context.Context, string, bool) (amcore.Token, error) {
	return amcore.Token{}, nil
}
func (e *classicTestEngine) M3U8(context.Context, string) (string, error) { return "", e.m3u8Err }
func (e *classicTestEngine) Key(context.Context, string, string) (*fairplay.Key, error) {
	e.keyCalls++
	return nil, context.Canceled
}
func (e *classicTestEngine) InvalidateKey(string) {}
func (e *classicTestEngine) ClassicDispatch(context.Context, string) (*amcore.ClassicDispatch, error) {
	e.classicCalls++
	if e.classicErr != nil {
		return nil, e.classicErr
	}
	return e.classicDisp.Clone(), nil
}

func TestClassicExplicitAndAACFallbackStreaming(t *testing.T) {
	t.Parallel()

	audioKey := classic.TrackKey{
		Key: bytes.Repeat([]byte{0x13}, 16),
		IV:  bytes.Repeat([]byte{0x21}, 16),
	}
	sinf2 := makeAudioTestSinf2(audioKey.IV)

	hqAsset := classic.ClassicAsset{
		Flavor:        "HQ",
		FileExtension: "m4p",
		Metadata:      map[string]any{"bitRate": 256, "sampleRate": 44100, "duration": 200000},
		Sinfs:         []classic.SinfEntry{{ID: 1, Sinf2: sinf2}},
	}
	lwAsset := classic.ClassicAsset{
		Flavor:        "LW",
		FileExtension: "m4p",
		Metadata:      map[string]any{"bitRate": 128, "sampleRate": 44100, "duration": 200000},
		Sinfs:         []classic.SinfEntry{{ID: 1, Sinf2: sinf2}},
	}

	plainSamples := [][]byte{
		bytes.Repeat([]byte("CLASSIC-SAMPLE-1"), 4),
		bytes.Repeat([]byte("CLASSIC-SAMPLE-2"), 4),
	}
	m4p := buildClassicTestM4P(plainSamples, audioKey.Key, audioKey.IV)

	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "track.m4p", time.Unix(0, 0), bytes.NewReader(m4p))
	}))
	defer cdn.Close()

	hqAsset.URL = cdn.URL + "/hq.m4p"
	lwAsset.URL = cdn.URL + "/lw.m4p"

	eng := &classicTestEngine{
		m3u8Err: amcore.ErrNoHLSPlaylist,
		classicDisp: amcore.NewClassicDispatch(amcore.ClassicDispatchConfig{
			Title:     "Classic Test",
			AccountID: "acc-1",
			Assets:    []classic.ClassicAsset{lwAsset, hqAsset},
			DeriveKeys: func(classic.ClassicAsset, bool) (map[string]classic.TrackKey, error) {
				return map[string]classic.TrackKey{"audio": audioKey}, nil
			},
		}),
	}

	cacheDir := t.TempDir()
	srv, err := StartInProcess(Config{Engine: eng, Cache: cacheDir})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	client := &http.Client{Transport: srv.RoundTripper()}

	// 1. Explicit kind=aac-classic resolves HQ (256k), streams decrypted M4A without calling Key().
	resp, err := client.Get(srv.BaseURL() + "/prepare/1436643507?kind=aac-classic")
	if err != nil {
		t.Fatal(err)
	}
	var prep struct {
		Track
		Timings Timings `json:"timings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&prep); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("prepare status = %d", resp.StatusCode)
	}
	if prep.Codec != "aac" || prep.BitRate != 256000 || prep.SampleRate != 44100 || prep.Timings.Source != "classic" {
		t.Fatalf("unexpected prepare track: %+v timings=%+v", prep.Track, prep.Timings)
	}
	if prep.Loudness == nil || prep.Loudness.LKFS != -16.0 {
		t.Fatalf("expected Classic loudness LKFS=-16.0 from prefix probe, got %+v", prep.Loudness)
	}

	songResp, err := client.Get(srv.BaseURL() + "/song/1436643507.m4a?kind=aac-classic")
	if err != nil {
		t.Fatal(err)
	}
	gotBody, err := io.ReadAll(songResp.Body)
	songResp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if songResp.StatusCode != http.StatusOK {
		t.Fatalf("song status = %d", songResp.StatusCode)
	}
	if eng.keyCalls != 0 {
		t.Fatalf("FairPlay Key() called %d times for Classic track, want 0", eng.keyCalls)
	}
	wantPlain, _, err := classic.DecryptMP4(m4p, map[string]classic.TrackKey{"audio": audioKey}, true)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBody, wantPlain) {
		t.Fatalf("streamed Classic M4A differs from DecryptMP4 output (got %d bytes, want %d bytes)", len(gotBody), len(wantPlain))
	}
	if bytes.Contains(gotBody, []byte("M4P ")) || !bytes.Contains(gotBody, []byte("M4A ")) {
		t.Fatalf("expected M4P -> M4A ftyp patching in streamed output")
	}
	if !bytes.Contains(gotBody, plainSamples[0]) || !bytes.Contains(gotBody, plainSamples[1]) {
		t.Fatalf("expected decrypted audio samples in streamed output")
	}

	// 2. maxBitRate selects LW (128k) or returns 404 audioLimit when below all flavors.
	resp128, err := client.Get(srv.BaseURL() + "/find/1436643507?kind=aac-classic&maxBitRate=128000")
	if err != nil {
		t.Fatal(err)
	}
	var tr128 Track
	_ = json.NewDecoder(resp128.Body).Decode(&tr128)
	resp128.Body.Close()
	if resp128.StatusCode != http.StatusOK || tr128.BitRate != 128000 {
		t.Fatalf("maxBitRate=128000: status=%d bitRate=%d", resp128.StatusCode, tr128.BitRate)
	}

	resp64, err := client.Get(srv.BaseURL() + "/find/1436643507?kind=aac-classic&maxBitRate=64000")
	if err != nil {
		t.Fatal(err)
	}
	var err64 errorBody
	_ = json.NewDecoder(resp64.Body).Decode(&err64)
	resp64.Body.Close()
	if resp64.StatusCode != http.StatusNotFound || err64.Code != "audioLimit" {
		t.Fatalf("maxBitRate=64000: status=%d body=%+v, want 404 audioLimit", resp64.StatusCode, err64)
	}

	// 3. kind=aac falls back to Classic when Enhanced HLS misses.
	respAAC, err := client.Get(srv.BaseURL() + "/prepare/1436643507?kind=aac")
	if err != nil {
		t.Fatal(err)
	}
	var prepAAC struct {
		Track
		Timings Timings `json:"timings"`
	}
	_ = json.NewDecoder(respAAC.Body).Decode(&prepAAC)
	respAAC.Body.Close()
	if respAAC.StatusCode != http.StatusOK || prepAAC.Timings.Source != "classic" || prepAAC.BitRate != 256000 {
		t.Fatalf("kind=aac fallback: status=%d track=%+v timings=%+v", respAAC.StatusCode, prepAAC.Track, prepAAC.Timings)
	}

	// 4. kind=alac does NOT fall back to Classic AAC.
	respALAC, err := client.Get(srv.BaseURL() + "/find/1436643507?kind=alac")
	if err != nil {
		t.Fatal(err)
	}
	respALAC.Body.Close()
	if respALAC.StatusCode != http.StatusNotFound {
		t.Fatalf("kind=alac status=%d, want 404", respALAC.StatusCode)
	}

	// 5. Regional unavailability and cancellation must NOT trigger Classic fallback on kind=aac.
	beforeCalls := eng.classicCalls
	eng.m3u8Err = amcore.ErrRegionalUnavailable
	respReg, err := client.Get(srv.BaseURL() + "/find/999999?kind=aac")
	if err != nil {
		t.Fatal(err)
	}
	respReg.Body.Close()
	if respReg.StatusCode != http.StatusNotFound || eng.classicCalls != beforeCalls {
		t.Fatalf("regional error triggered classic fallback: status=%d calls %d->%d", respReg.StatusCode, beforeCalls, eng.classicCalls)
	}
	eng.m3u8Err = context.Canceled
	respCancel, err := client.Get(srv.BaseURL() + "/find/999998?kind=aac")
	if err != nil {
		t.Fatal(err)
	}
	respCancel.Body.Close()
	if respCancel.StatusCode != http.StatusBadGateway || eng.classicCalls != beforeCalls {
		t.Fatalf("cancellation triggered classic fallback: status=%d calls %d->%d", respCancel.StatusCode, beforeCalls, eng.classicCalls)
	}

	// 6. tracks.json persistence must never serialize Classic entries or keys.
	if raw, rerr := os.ReadFile(filepath.Join(cacheDir, "tracks.json")); rerr == nil && len(raw) > 0 {
		var kept map[string]keptTrack
		if err := json.Unmarshal(raw, &kept); err == nil && len(kept) != 0 {
			t.Fatalf("expected tracks.json to omit Classic entries, got %+v", kept)
		}
	}
}

func TestFindClassicNilOrEmptyDispatchReturnsNotFound(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		disp *amcore.ClassicDispatch
	}{
		{name: "nil_dispatch", disp: nil},
		{name: "empty_assets", disp: amcore.NewClassicDispatch(amcore.ClassicDispatchConfig{Title: "Empty"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := &classicTestEngine{classicDisp: tc.disp}
			srv, err := StartInProcess(Config{Engine: eng})
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()

			client := &http.Client{Transport: srv.RoundTripper()}
			resp, err := client.Get(srv.BaseURL() + "/find/1436643507?kind=aac-classic")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", resp.StatusCode)
			}
		})
	}
}

func TestFindClassicRemoteNotFoundMapsTo404(t *testing.T) {
	t.Parallel()

	remoteNotFound := fmt.Errorf("%w: %w", wrapper.ErrNoClassicAssets, &wrapper.ReplyError{
		Endpoint:   "/classic",
		HTTPStatus: http.StatusNotFound,
		Code:       http.StatusNotFound,
		Msg:        "No Classic assets",
	})
	eng := &classicTestEngine{classicErr: remoteNotFound}
	srv, err := StartInProcess(Config{Engine: eng})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	client := &http.Client{Transport: srv.RoundTripper()}
	resp, err := client.Get(srv.BaseURL() + "/find/1436643507?kind=aac-classic")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("remote Classic 404 status = %d, want 404 (not 502)", resp.StatusCode)
	}
}

func TestFindClassicPreDerivedTrackKeysWithoutSinfs(t *testing.T) {
	t.Parallel()

	audioKey := classic.TrackKey{
		Key: bytes.Repeat([]byte{0x42}, 16),
		IV:  bytes.Repeat([]byte{0x24}, 16),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	asset := classic.ClassicAsset{
		Flavor:        "hq",
		URL:           srv.URL + "/track.m4p",
		FileExtension: "m4p",
		Kind:          "song",
		Metadata:      map[string]any{"bitRate": 256, "sampleRate": 44100},
		TrackKeys:     map[string]classic.TrackKey{"audio": audioKey},
	}
	eng := &classicTestEngine{
		classicDisp: amcore.NewClassicDispatch(amcore.ClassicDispatchConfig{
			Title:  "PreDerived Song",
			Assets: []classic.ClassicAsset{asset},
		}),
	}
	s := &server{classicCDN: srv.Client()}
	tr, err := s.findClassic(context.Background(), eng, trackRequest{id: "1002"}, &resolveCall{}, false)
	if err != nil {
		t.Fatalf("findClassic(TrackKeys): %v", err)
	}
	if !tr.Classic || tr.MediaURL != asset.URL || !bytes.Equal(tr.ClassicKey.Key, audioKey.Key) || !bytes.Equal(tr.ClassicKey.IV, audioKey.IV) {
		t.Fatalf("resolved track mismatch: %+v", tr)
	}
}
