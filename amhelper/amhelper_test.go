package amhelper

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/cdnhttp/stream"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/hls"
	ammp4 "github.com/SyngUp/amcore-hiro-go/mp4"
)

func loadFairPlayGolden(t *testing.T) (fpKey *fairplay.Key, ct, pt []byte) {
	t.Helper()
	keyBytes := bytes.Repeat([]byte{0x3a}, 16)
	ivBytes := bytes.Repeat([]byte{0x7c}, 16)
	var err error
	fpKey, err = fairplay.NewKey(keyBytes, ivBytes)
	if err != nil {
		t.Fatal(err)
	}
	pt = make([]byte, 256+7)
	pt[0] = 0x20
	pt[1] = 0x00
	pt[2] = 0x00
	for i := 3; i < len(pt); i++ {
		pt[i] = byte(i*31 + 7)
	}
	blk, err := aes.NewCipher(keyBytes)
	if err != nil {
		t.Fatal(err)
	}
	ct = bytes.Clone(pt)
	aligned := len(ct) &^ 15
	cipher.NewCBCEncrypter(blk, ivBytes).CryptBlocks(ct[:aligned], ct[:aligned])
	return fpKey, ct, pt
}

type fakeEngine struct {
	ready      bool
	regions    []string
	accounts   []amcore.AccountInfo
	m3u8URL    string
	fpKey      *fairplay.Key
	radioAsset *amcore.RadioAsset
	radioKeys  map[string]*fairplay.Key
	m3u8Hits   atomic.Int32
	keyHits    atomic.Int32
}

func (f *fakeEngine) Ready() bool                    { return f.ready }
func (f *fakeEngine) Regions() []string              { return f.regions }
func (f *fakeEngine) Accounts() []amcore.AccountInfo { return f.accounts }
func (f *fakeEngine) MediaUserToken(_ context.Context, selector string, _ bool) (amcore.Token, error) {
	for _, a := range f.accounts {
		if selector == "" || strings.EqualFold(a.ID, selector) || strings.EqualFold(a.Name, selector) || strings.EqualFold(a.Region, selector) {
			if !a.Ready {
				return amcore.Token{}, amcore.ErrAccountNotFound
			}
			return amcore.Token{
				MusicToken:    "mut-" + a.ID,
				Region:        strings.ToLower(a.Region),
				AccountID:     a.ID,
				AccountName:   a.Name,
				NextRefreshAt: time.Unix(1800000000, 0),
			}, nil
		}
	}
	return amcore.Token{}, amcore.ErrAccountNotFound
}
func (f *fakeEngine) M3U8(_ context.Context, _ string) (string, error) {
	f.m3u8Hits.Add(1)
	return f.m3u8URL, nil
}
func (f *fakeEngine) Key(_ context.Context, _, _ string) (*fairplay.Key, error) {
	f.keyHits.Add(1)
	return f.fpKey, nil
}
func (f *fakeEngine) InvalidateKey(string) {}

func (f *fakeEngine) RadioStation(_ context.Context, _, stationID, storefront string) (*amcore.RadioStationInfo, error) {
	if storefront == "" {
		storefront = "us"
	}
	return &amcore.RadioStationInfo{
		StationID:  stationID,
		Name:       "Apple Music 1",
		Storefront: storefront,
		IsLive:     true,
		PlayParams: map[string]any{"id": stationID, "kind": "radioStation"},
	}, nil
}

func (f *fakeEngine) RadioPlayAsset(_ context.Context, _ string, _ map[string]any) (*amcore.RadioAsset, error) {
	if f.radioAsset == nil {
		return nil, fmt.Errorf("no radio asset")
	}
	return f.radioAsset, nil
}

func (f *fakeEngine) RadioKey(_ context.Context, _, keyURI, _, _, _ string) (*fairplay.Key, error) {
	f.keyHits.Add(1)
	if k, ok := f.radioKeys[keyURI]; ok {
		return k, nil
	}
	return nil, fmt.Errorf("unknown radio key %q", keyURI)
}

func makeLoudnessBox(lkfsCode byte, truePeak uint16) []byte {
	// Version 1, 1 set, eq=0, downmix=0, drc=0, samplePeak=0, truePeak, 1 measurement (programLoudness)
	peaks := uint32(truePeak & 0xfff)
	return []byte{
		1, 0, 0, 0, 1,
		0, 0, 0,
		byte(peaks >> 16), byte(peaks >> 8), byte(peaks),
		0x23, 1, 1, lkfsCode, 0x23,
	}
}

func mp4Box(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func appendLudtToInit(t *testing.T, initBytes []byte, trackLKFS, albumLKFS byte, trackPeak, albumPeak uint16) []byte {
	t.Helper()
	// Decode ftyp + moov, inject raw udta/ludt box into first trak by rebuilding moov/trak sizes.
	ludt := mp4Box("ludt", append(mp4Box("tlou", makeLoudnessBox(trackLKFS, trackPeak)), mp4Box("alou", makeLoudnessBox(albumLKFS, albumPeak))...))
	udta := mp4Box("udta", ludt)

	// Locate moov and first trak inside initBytes.
	ftypSize := int(binary.BigEndian.Uint32(initBytes[0:4]))
	moov := initBytes[ftypSize:]
	moovBody := moov[8:]
	var newMoovBody []byte
	injected := false
	for pos := 0; pos < len(moovBody); {
		sz := int(binary.BigEndian.Uint32(moovBody[pos : pos+4]))
		typ := string(moovBody[pos+4 : pos+8])
		box := moovBody[pos : pos+sz]
		if typ == "trak" && !injected {
			injected = true
			trakBody := append(bytes.Clone(box[8:]), udta...)
			newMoovBody = append(newMoovBody, mp4Box("trak", trakBody)...)
		} else {
			newMoovBody = append(newMoovBody, box...)
		}
		pos += sz
	}
	return append(bytes.Clone(initBytes[:ftypSize]), mp4Box("moov", newMoovBody)...)
}

func buildEncryptedFairPlayMP4(t *testing.T, ct []byte, samples int) (fullMP4 []byte, headLen int) {
	t.Helper()
	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(44100, "audio", "und")
	entry := mp4ff.NewAudioSampleEntryBox("enca")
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
	trak.Mdia.Minf.Stbl.Stsd.AddChild(entry)
	trak.Mdia.Minf.Stbl.Stsd.AddChild(entry)

	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		t.Fatal(err)
	}
	// Track -16 LKFS (167), Album -13.75 LKFS (176), peaks -4.4375 dB (782), -2.71875 dB (727).
	head := appendLudtToInit(t, initBuf.Bytes(), 167, 176, 782, 727)

	var out bytes.Buffer
	out.Write(head)
	frag, err := mp4ff.CreateFragment(1, trak.Tkhd.TrackID)
	if err != nil {
		t.Fatal(err)
	}
	frag.Moof.Traf.Tfhd.Flags |= mp4ff.TfhdSampleDescriptionIndexPresentFlag
	frag.Moof.Traf.Tfhd.SampleDescriptionIndex = 2
	var dt uint64
	for range samples {
		frag.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, 4096, uint32(len(ct)), 0),
			DecodeTime: dt,
			Data:       bytes.Clone(ct),
		})
		dt += 4096
	}
	if err := frag.Encode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), len(head)
}

func TestHealthStatusAccountsTokenAndSetEngine(t *testing.T) {
	fpKey, _, _ := loadFairPlayGolden(t)
	eng := &fakeEngine{
		ready:   true,
		regions: []string{"us", "jp"},
		accounts: []amcore.AccountInfo{
			{ID: "inst-us", Region: "US", Name: "alice@example.com", Ready: true},
			{ID: "inst-jp", Region: "JP", Name: "bob@example.com", Ready: true},
		},
		fpKey: fpKey,
	}

	srv, err := Start(Config{Cache: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// /health works without an engine; /status returns 502 engine error.
	res, err := http.Get(srv.BaseURL() + "/health")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /health = (%v, %v)", res, err)
	}
	res.Body.Close()

	res, err = http.Get(srv.Base() + "/status")
	if err != nil || res.StatusCode != http.StatusBadGateway {
		t.Fatalf("GET /status without engine = (%v, %v)", res, err)
	}
	res.Body.Close()

	// Hot-swap native engine via SetEngine.
	srv.SetEngine(eng)

	// /status
	res, err = http.Get(srv.BaseURL() + "/status")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /status = (%v, %v)", res, err)
	}
	var st struct {
		Ready   bool     `json:"ready"`
		Regions []string `json:"regions"`
	}
	_ = json.NewDecoder(res.Body).Decode(&st)
	res.Body.Close()
	if !st.Ready || len(st.Regions) != 2 {
		t.Fatalf("status = %+v", st)
	}

	// /accounts
	res, err = http.Get(srv.BaseURL() + "/accounts")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /accounts = (%v, %v)", res, err)
	}
	var accs struct {
		Accounts []struct {
			ID     string `json:"id"`
			Region string `json:"region"`
			Name   string `json:"name"`
		} `json:"accounts"`
	}
	_ = json.NewDecoder(res.Body).Decode(&accs)
	res.Body.Close()
	if len(accs.Accounts) != 2 || accs.Accounts[0].Region != "us" || accs.Accounts[1].Region != "jp" {
		t.Fatalf("accounts = %+v", accs.Accounts)
	}

	// /token by Apple ID and unknown account (404).
	res, err = http.Get(srv.BaseURL() + "/token?account=bob@example.com")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /token(bob) = (%v, %v)", res, err)
	}
	var tok tokenResponse
	_ = json.NewDecoder(res.Body).Decode(&tok)
	res.Body.Close()
	if tok.Token != "mut-inst-jp" || tok.Region != "jp" || tok.Account != "bob@example.com" || tok.Instance != "inst-jp" {
		t.Fatalf("token = %+v", tok)
	}

	res, err = http.Get(srv.BaseURL() + "/token?account=nobody")
	if err != nil || res.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /token(nobody) status = %d, want 404", res.StatusCode)
	}
	res.Body.Close()
}

func TestPrepareFindAndSongFairPlayGoldenDecrypt(t *testing.T) {
	fpKey, ct, pt := loadFairPlayGolden(t)
	const nSamples = 18
	mp4Data, headLen := buildEncryptedFairPlayMP4(t, ct, nSamples)

	eng := &fakeEngine{
		ready:   true,
		regions: []string{"us"},
		m3u8URL: "https://aod.itunes.apple.com/master_device.m3u8",
		fpKey:   fpKey,
	}

	masterDevice := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-48000-24",NAME="ALAC48",SAMPLE-RATE=48000,BIT-DEPTH=24
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-96000-24",NAME="ALAC96",SAMPLE-RATE=96000,BIT-DEPTH=24
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-256-binaural",NAME="Binaural"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-256",NAME="AAC256"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-HE-stereo-64",NAME="HE"
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=1500000,BANDWIDTH=1600000,AUDIO="audio-alac-stereo-48000-24"
alac48.m3u8
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=3200000,BANDWIDTH=3500000,AUDIO="audio-alac-stereo-96000-24"
alac96.m3u8
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=260000,BANDWIDTH=270000,AUDIO="audio-stereo-256-binaural"
binaural.m3u8
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=256000,BANDWIDTH=262000,AUDIO="audio-stereo-256"
aac256.m3u8
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=64000,BANDWIDTH=68000,AUDIO="audio-HE-stereo-64"
he.m3u8
`
	mediaM3U8 := fmt.Sprintf(`#EXTM3U
#EXT-X-TARGETDURATION:15
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/P000000000/s1/e1",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-MAP:URI="song.mp4",BYTERANGE="%d@0"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/1720704575/c23",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:1.67,
#EXT-X-BYTERANGE:%d@%d
song.mp4
#EXT-X-ENDLIST
`, headLen, len(mp4Data)-headLen, headLen)

	// Simulate one mid-stream drop on the first full GET to exercise resumingBody.
	var droppedOnce atomic.Bool
	mockCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master_device.m3u8":
			_, _ = w.Write([]byte(masterDevice))
		case "/alac48.m3u8", "/alac96.m3u8", "/binaural.m3u8", "/aac256.m3u8", "/he.m3u8":
			_, _ = w.Write([]byte(mediaM3U8))
		case "/song.mp4":
			w.Header().Set("ETag", `"v1"`)
			if r.Header.Get("Range") == "" && droppedOnce.CompareAndSwap(false, true) {
				// Announce full Content-Length, send only half, then close connection cleanly (unexpected EOF).
				w.Header().Set("Content-Length", strconv.Itoa(len(mp4Data)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(mp4Data[:len(mp4Data)/2])
				return
			}
			http.ServeContent(w, r, "song.mp4", time.Time{}, bytes.NewReader(mp4Data))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCDN.Close()

	srv, err := Start(Config{
		Engine: eng,
		Cache:  t.TempDir(),
		Apple:  mockCDN.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// 1. /find with maxRate=48000 -> resolves ALAC48 + loudness via native M3U8, does NOT hit /key.
	res, err := http.Get(srv.BaseURL() + "/find/1720704575?maxRate=48000")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /find = (%v, %v)", res, err)
	}
	var findResp struct {
		Track
		Timings Timings `json:"timings"`
	}
	_ = json.NewDecoder(res.Body).Decode(&findResp)
	res.Body.Close()
	if findResp.Codec != "alac" || findResp.SampleRate != 48000 || findResp.BitDepth != 24 || findResp.Timings.Source != "native" {
		t.Fatalf("findResp = %+v", findResp)
	}
	if findResp.Loudness == nil || findResp.Loudness.LKFS != -16 || findResp.Loudness.Album == nil || findResp.Loudness.Album.LKFS != -13.75 {
		t.Fatalf("findResp loudness = %+v", findResp.Loudness)
	}
	if eng.keyHits.Load() != 0 {
		t.Fatalf("/find unexpectedly hit Key %d times", eng.keyHits.Load())
	}

	// 2. /find for binaural, aac, and unavailable downmix (404 noAudio).
	res, err = http.Get(srv.BaseURL() + "/find/1720704575?kind=binaural")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /find(binaural) = (%v, %v)", res, err)
	}
	var binResp Track
	_ = json.NewDecoder(res.Body).Decode(&binResp)
	res.Body.Close()
	if binResp.Codec != "aac" || binResp.BitRate != 256000 {
		t.Fatalf("binaural track = %+v", binResp)
	}

	res, err = http.Get(srv.BaseURL() + "/find/1720704575?kind=aac")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /find(aac) = (%v, %v)", res, err)
	}
	var aacResp Track
	_ = json.NewDecoder(res.Body).Decode(&aacResp)
	res.Body.Close()
	if aacResp.Codec != "aac" || aacResp.BitRate != 256000 {
		t.Fatalf("aac track = %+v", aacResp)
	}

	res, err = http.Get(srv.BaseURL() + "/find/1720704575?kind=downmix")
	if err != nil || res.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /find(downmix) status = %d, want 404", res.StatusCode)
	}
	res.Body.Close()

	// 3. /prepare without maxRate -> picks 96kHz Hi-Res from native M3U8 and warms keys.
	res, err = http.Get(srv.BaseURL() + "/prepare/1720704575")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /prepare = (%v, %v)", res, err)
	}
	var prepResp struct {
		Track
		Timings Timings `json:"timings"`
	}
	_ = json.NewDecoder(res.Body).Decode(&prepResp)
	res.Body.Close()
	if prepResp.SampleRate != 96000 || prepResp.Timings.Source != "native" || eng.m3u8Hits.Load() < 1 {
		t.Fatalf("prepResp = %+v, m3u8Hits=%d", prepResp, eng.m3u8Hits.Load())
	}

	// 4. /song/{id}.m4a -> streams decrypted FairPlay golden vector with mid-stream Range recovery!
	res, err = http.Get(srv.BaseURL() + "/song/1720704575.m4a")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /song = (%v, %v)", res, err)
	}
	if res.Header.Get("X-Sample-Rate") != "96000" || res.Header.Get("X-Bit-Depth") != "24" {
		t.Fatalf("song headers = (%q, %q)", res.Header.Get("X-Sample-Rate"), res.Header.Get("X-Bit-Depth"))
	}
	streamed, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		t.Fatalf("read /song body: %v", err)
	}
	decoded, err := mp4ff.DecodeFile(bytes.NewReader(streamed))
	if err != nil {
		t.Fatalf("DecodeFile(/song): %v", err)
	}
	gotSamples := 0
	for _, seg := range decoded.Segments {
		for _, frag := range seg.Fragments {
			ss, err := frag.GetFullSamples(decoded.Init.Moov.Mvex.Trex)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range ss {
				if !bytes.Equal(s.Data, pt) {
					t.Fatalf("sample %d mismatch vs FairPlay golden plaintext", gotSamples)
				}
				gotSamples++
			}
		}
	}
	if gotSamples != nSamples {
		t.Fatalf("decoded %d samples, want %d", gotSamples, nSamples)
	}
}

func encryptCBCS(t *testing.T, keyBytes, ivBytes, plain []byte) (*fairplay.Key, []byte) {
	t.Helper()
	k, err := fairplay.NewKey(keyBytes, ivBytes)
	if err != nil {
		t.Fatal(err)
	}
	blk, err := aes.NewCipher(keyBytes)
	if err != nil {
		t.Fatal(err)
	}
	ct := bytes.Clone(plain)
	aligned := len(ct) &^ 15
	cipher.NewCBCEncrypter(blk, ivBytes).CryptBlocks(ct[:aligned], ct[:aligned])
	return k, ct
}

func buildCMAFInitAndSegment(t *testing.T, ct []byte, baseDecodeTime uint64, samples int) (initBytes, segBytes []byte) {
	t.Helper()
	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(44100, "audio", "und")
	entry := mp4ff.NewAudioSampleEntryBox("enca")
	sinf := &mp4ff.SinfBox{}
	sinf.AddChild(&mp4ff.FrmaBox{DataFormat: "mp4a"})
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
	trak.Mdia.Minf.Stbl.Stsd.AddChild(entry)

	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		t.Fatal(err)
	}
	frag, err := mp4ff.CreateFragment(77, trak.Tkhd.TrackID)
	if err != nil {
		t.Fatal(err)
	}
	dt := baseDecodeTime
	for range samples {
		frag.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, 1024, uint32(len(ct)), 0),
			DecodeTime: dt,
			Data:       bytes.Clone(ct),
		})
		dt += 1024
	}
	var segBuf bytes.Buffer
	if err := frag.Encode(&segBuf); err != nil {
		t.Fatal(err)
	}
	return initBuf.Bytes(), segBuf.Bytes()
}

func TestRadioStreamMultiKeyRotation(t *testing.T) {
	pt1 := bytes.Repeat([]byte{0x21}, 64)
	pt2 := bytes.Repeat([]byte{0x42}, 64)
	key1, ct1 := encryptCBCS(t, bytes.Repeat([]byte{0x11}, 16), bytes.Repeat([]byte{0x22}, 16), pt1)
	key2, ct2 := encryptCBCS(t, bytes.Repeat([]byte{0x33}, 16), bytes.Repeat([]byte{0x44}, 16), pt2)

	initBytes, seg1Bytes := buildCMAFInitAndSegment(t, ct1, 9_000_000, 4)
	_, seg2Bytes := buildCMAFInitAndSegment(t, ct2, 9_004_096, 4)

	master := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-256",NAME="AAC256"
#EXT-X-STREAM-INF:BANDWIDTH=260000,AUDIO="audio-stereo-256"
live_aac.m3u8
`
	var mediaPolls atomic.Int32
	mockCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/radio/master.m3u8":
			_, _ = w.Write([]byte(master))
		case "/radio/live_aac.m3u8":
			if mediaPolls.Add(1) == 1 {
				_, _ = w.Write([]byte(`#EXTM3U
#EXT-X-TARGETDURATION:1
#EXT-X-MEDIA-SEQUENCE:10
#EXT-X-MAP:URI="init.mp4"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://linear/k1",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:0.1,
seg1.m4s
`))
				return
			}
			_, _ = w.Write([]byte(`#EXTM3U
#EXT-X-TARGETDURATION:1
#EXT-X-MEDIA-SEQUENCE:10
#EXT-X-MAP:URI="init.mp4"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://linear/k1",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:0.1,
seg1.m4s
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://linear/k2",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:0.1,
seg2.m4s
#EXT-X-ENDLIST
`))
		case "/radio/init.mp4":
			_, _ = w.Write(initBytes)
		case "/radio/seg1.m4s":
			_, _ = w.Write(seg1Bytes)
		case "/radio/seg2.m4s":
			_, _ = w.Write(seg2Bytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCDN.Close()

	eng := &fakeEngine{
		ready:   true,
		regions: []string{"us"},
		radioAsset: &amcore.RadioAsset{
			HLSURL:       "https://linear.apple.com/radio/master.m3u8",
			KeyServerURL: amcore.RadioFPSURL,
			CertURL:      "https://linear.apple.com/cert.der",
		},
		radioKeys: map[string]*fairplay.Key{
			"skd://linear/k1": key1,
			"skd://linear/k2": key2,
		},
	}

	srv, err := Start(Config{
		Engine: eng,
		Apple:  mockCDN.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	res, err := http.Get(srv.BaseURL() + "/radio/ra.978194965.m4a?storefront=us")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /radio = (%v, %v)", res, err)
	}
	raw, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := mp4ff.DecodeFile(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("DecodeFile(/radio): %v", err)
	}
	var got [][]byte
	var dts []uint64
	for _, seg := range decoded.Segments {
		for _, frag := range seg.Fragments {
			ss, err := frag.GetFullSamples(decoded.Init.Moov.Mvex.Trex)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range ss {
				got = append(got, s.Data)
				dts = append(dts, s.DecodeTime)
			}
		}
	}
	if len(got) != 8 {
		t.Fatalf("got %d radio samples, want 8", len(got))
	}
	for i := 0; i < 4; i++ {
		if !bytes.Equal(got[i], pt1) {
			t.Fatalf("epoch-1 sample %d mismatch", i)
		}
		if dts[i] != uint64(i*1024) {
			t.Fatalf("sample %d decodeTime = %d, want %d", i, dts[i], i*1024)
		}
	}
	for i := 4; i < 8; i++ {
		if !bytes.Equal(got[i], pt2) {
			t.Fatalf("epoch-2 sample %d mismatch", i)
		}
		if dts[i] != uint64(i*1024) {
			t.Fatalf("sample %d decodeTime = %d, want %d", i, dts[i], i*1024)
		}
	}
	if eng.keyHits.Load() != 2 {
		t.Fatalf("radio keyHits = %d, want 2", eng.keyHits.Load())
	}
}

func TestUploadRangeAndCoverDownscale(t *testing.T) {
	// Prepare a 400 KiB upload payload and a 1200x1200 PNG cover.
	uploadData := make([]byte, 400<<10)
	for i := range uploadData {
		uploadData[i] = byte(i * 31)
	}
	var pngBuf bytes.Buffer
	bigImg := image.NewRGBA(image.Rect(0, 0, 1200, 1200))
	for y := range 1200 {
		for x := range 1200 {
			bigImg.Set(x, y, color.RGBA{R: 120, G: 80, B: 200, A: 255})
		}
	}
	if err := png.Encode(&pngBuf, bigImg); err != nil {
		t.Fatal(err)
	}

	mockBlob := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/up.m4a":
			http.ServeContent(w, r, "up.m4a", time.Time{}, bytes.NewReader(uploadData))
		case "/cov.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBuf.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockBlob.Close()

	coversDir := t.TempDir()
	uploadsDir := t.TempDir()
	srv, err := Start(Config{Covers: coversDir, Uploads: uploadsDir, Apple: mockBlob.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// POST /upload/{id} + GET /upload/{id}.m4a (Range + full + 416).
	res, err := http.Post(srv.BaseURL()+"/upload/i.testSong1", "application/json",
		strings.NewReader(`{"url":"https://us.blobstore.apple.com/up.m4a"}`))
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("POST /upload = (%v, %v)", res, err)
	}
	var upResp struct{ Size int64 }
	_ = json.NewDecoder(res.Body).Decode(&upResp)
	res.Body.Close()
	if upResp.Size != int64(len(uploadData)) {
		t.Fatalf("upload size = %d, want %d", upResp.Size, len(uploadData))
	}

	req, _ := http.NewRequest(http.MethodGet, srv.BaseURL()+"/upload/i.testSong1.m4a", nil)
	req.Header.Set("Range", "bytes=100-1099")
	res, err = http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != http.StatusPartialContent {
		t.Fatalf("GET /upload range = (%v, %v)", res, err)
	}
	chunk, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !bytes.Equal(chunk, uploadData[100:1100]) {
		t.Fatal("upload range bytes mismatch")
	}

	res, err = http.Get(srv.BaseURL() + "/upload/i.testSong1.m4a")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /upload full = (%v, %v)", res, err)
	}
	full, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !bytes.Equal(full, uploadData) {
		t.Fatal("upload full bytes mismatch")
	}

	// POST /cover/{uuid} downscales 1200x1200 -> 600x600 JPEG.
	coverUUID := "12345678-1234-5678-9abc-123456789abc"
	res, err = http.Post(srv.BaseURL()+"/cover/"+coverUUID, "application/json",
		strings.NewReader(`{"url":"https://us.blobstore.apple.com/cov.png"}`))
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("POST /cover = (%v, %v)", res, err)
	}
	res.Body.Close()
	f, err := os.Open(filepath.Join(coversDir, "cover-"+coverUUID+".jpg"))
	if err != nil {
		t.Fatalf("open saved cover: %v", err)
	}
	defer f.Close()
	img, err := jpeg.Decode(f)
	if err != nil {
		t.Fatalf("decode saved JPEG cover: %v", err)
	}
	if img.Bounds().Dx() != coverWidth || img.Bounds().Dy() != coverWidth {
		t.Fatalf("saved cover dimensions = %v, want %dx%d", img.Bounds(), coverWidth, coverWidth)
	}
}

func TestCLIBinaryStdinHandshakeAndCleanExit(t *testing.T) {
	buildCtx, buildCancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer buildCancel()

	bin := filepath.Join(t.TempDir(), "amhelper")
	build := exec.CommandContext(buildCtx, "go", "build", "-o", bin, "../cmd/amhelper")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build cmd/amhelper: %v\n%s", err, out)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(stdin, "{}\n"); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read handshake line: %v", err)
	}
	var hello struct {
		Port   int    `json:"port"`
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal([]byte(line), &hello); err != nil {
		t.Fatalf("unmarshal handshake %q: %v", line, err)
	}
	if hello.Port <= 0 || len(hello.Secret) != 32 {
		t.Fatalf("unexpected handshake = %+v", hello)
	}

	res, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/%s/health", hello.Port, hello.Secret))
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("CLI GET /health = (%v, %v)", res, err)
	}
	res.Body.Close()

	// Closing stdin shuts down cmd/amhelper cleanly with exit code 0.
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("cmd/amhelper exit error: %v", err)
	}
}

func buildDamagedALACEscapePacketForTest(t *testing.T, sampleBits, channels int, left, right []int32, tail4 []byte) []byte {
	t.Helper()
	n := len(left)
	totalBits := 23 + n*channels*sampleBits + 3
	pkt := make([]byte, (totalBits+7)/8)
	writeBits := func(bitPos int, val uint32, width int) {
		for i := 0; i < width; i++ {
			if (val>>uint(width-1-i))&1 != 0 {
				p := bitPos + i
				pkt[p>>3] |= 1 << uint(7-(p&7))
			}
		}
	}
	elem := uint32(0)
	if channels == 2 {
		elem = 1
	}
	writeBits(0, (elem<<20)|1, 23)
	mask := uint32((1 << uint(sampleBits)) - 1)
	pos := 23
	for i := 0; i < n; i++ {
		writeBits(pos, uint32(left[i])&mask, sampleBits)
		pos += sampleBits
		if channels == 2 {
			writeBits(pos, uint32(right[i])&mask, sampleBits)
			pos += sampleBits
		}
	}
	writeBits(pos, 0b111, 3)
	if len(tail4) > 0 {
		copy(pkt[len(pkt)-len(tail4):], tail4)
	}
	return pkt
}

func TestSongDefaultALACRepairConcealsDamagedEscape(t *testing.T) {
	const fl = 4096
	const rate = 44100
	params := ammp4.ALACParams{
		MaxSamplesPerFrame: fl,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
	}

	makeWave := func(startIdx int) (l, r []int32) {
		l = make([]int32, fl)
		r = make([]int32, fl)
		amp := float64(1<<15) * 0.45
		for i := 0; i < fl; i++ {
			x := float64(startIdx + i)
			l[i] = int32(math.Round(amp * (0.6*math.Sin(2*math.Pi*x/47.0) + 0.35*math.Cos(2*math.Pi*x/19.3))))
			r[i] = int32(math.Round(amp * (0.55*math.Cos(2*math.Pi*x/53.0+0.4) + 0.4*math.Sin(2*math.Pi*x/23.7))))
		}
		return l, r
	}

	l0, r0 := makeWave(0)
	l1, r1 := makeWave(fl)
	pktDamaged := buildDamagedALACEscapePacketForTest(t, 16, 2, l0, r0, []byte{0x10, 0x40, 0x00, 0x00})
	pktClean := buildDamagedALACEscapePacketForTest(t, 16, 2, l1, r1, nil)

	wantConcealed := bytes.Clone(pktDamaged)
	if !ammp4.ConcealALACEscapePacket(wantConcealed, pktClean, params) {
		t.Fatalf("reference ConcealALACEscapePacket failed")
	}

	keyBytes := bytes.Repeat([]byte{0x3a}, 16)
	ivBytes := bytes.Repeat([]byte{0x7c}, 16)
	fpKey, err := fairplay.NewKey(keyBytes, ivBytes)
	if err != nil {
		t.Fatal(err)
	}
	encryptSample := func(plain []byte) []byte {
		out := bytes.Clone(plain)
		n := len(out) &^ (aes.BlockSize - 1)
		blk, err := aes.NewCipher(keyBytes)
		if err != nil {
			t.Fatal(err)
		}
		cipher.NewCBCEncrypter(blk, ivBytes).CryptBlocks(out[:n], out[:n])
		return out
	}

	// Build encrypted ALAC fMP4 with an AlacBox magic cookie.
	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(rate, "audio", "und")
	entry := mp4ff.NewAudioSampleEntryBox("enca")
	entry.AddChild(&mp4ff.AlacBox{
		FrameLength: fl,
		BitDepth:    16,
		Pb:          40,
		Mb:          10,
		Kb:          14,
		NumChannels: 2,
		MaxRun:      255,
		SampleRate:  rate,
	})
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
	trak.Mdia.Minf.Stbl.Stsd.AddChild(entry)

	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		t.Fatal(err)
	}
	headLen := initBuf.Len()
	var fullBuf bytes.Buffer
	fullBuf.Write(initBuf.Bytes())
	frag, err := mp4ff.CreateFragment(1, trak.Tkhd.TrackID)
	if err != nil {
		t.Fatal(err)
	}
	for i, pkt := range [][]byte{pktDamaged, pktClean} {
		ct := encryptSample(pkt)
		frag.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, fl, uint32(len(ct)), 0),
			DecodeTime: uint64(i) * fl,
			Data:       ct,
		})
	}
	if err := frag.Encode(&fullBuf); err != nil {
		t.Fatal(err)
	}
	mp4Data := fullBuf.Bytes()

	masterDevice := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-44100-16",NAME="ALAC44",SAMPLE-RATE=44100,BIT-DEPTH=16
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=1000000,BANDWIDTH=1100000,AUDIO="audio-alac-stereo-44100-16"
alac44.m3u8
`
	mediaM3U8 := fmt.Sprintf(`#EXTM3U
#EXT-X-TARGETDURATION:10
#EXT-X-MAP:URI="song.mp4",BYTERANGE="%d@0"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/1720704575/c23",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:0.19,
#EXT-X-BYTERANGE:%d@%d
song.mp4
#EXT-X-ENDLIST
`, headLen, len(mp4Data)-headLen, headLen)

	mockCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master_device.m3u8":
			_, _ = w.Write([]byte(masterDevice))
		case "/alac44.m3u8":
			_, _ = w.Write([]byte(mediaM3U8))
		case "/song.mp4":
			http.ServeContent(w, r, "song.mp4", time.Time{}, bytes.NewReader(mp4Data))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCDN.Close()

	fetchSamples := func(disableRepair bool) [][]byte {
		eng := &fakeEngine{
			ready:   true,
			regions: []string{"us"},
			m3u8URL: "https://aod.itunes.apple.com/master_device.m3u8",
			fpKey:   fpKey,
		}
		srv, err := StartInProcess(Config{
			Engine:            eng,
			Apple:             mockCDN.URL,
			DisableALACRepair: disableRepair,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		client := &http.Client{Transport: srv.RoundTripper()}
		res, err := client.Get(srv.BaseURL() + "/song/1720704575.m4a")
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("GET /song (disableRepair=%v) = (%v, %v)", disableRepair, res, err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatalf("read /song body: %v", err)
		}
		decoded, err := mp4ff.DecodeFile(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("DecodeFile: %v", err)
		}
		var trex *mp4ff.TrexBox
		if decoded.Init != nil && decoded.Init.Moov != nil && decoded.Init.Moov.Mvex != nil && len(decoded.Init.Moov.Mvex.Trexs) > 0 {
			trex = decoded.Init.Moov.Mvex.Trexs[0]
		}
		var out [][]byte
		for _, seg := range decoded.Segments {
			for _, f := range seg.Fragments {
				full, err := f.GetFullSamples(trex)
				if err != nil {
					t.Fatalf("GetFullSamples: %v", err)
				}
				for _, s := range full {
					out = append(out, s.Data)
				}
			}
		}
		return out
	}

	// Default config: ALAC escape concealment is enabled automatically.
	repaired := fetchSamples(false)
	if len(repaired) != 2 {
		t.Fatalf("repaired sample count = %d, want 2", len(repaired))
	}
	if !bytes.Equal(repaired[0], wantConcealed) {
		t.Fatalf("amhelper default did not conceal damaged ALAC escape frame")
	}
	if !bytes.Equal(repaired[1], pktClean) {
		t.Fatalf("amhelper default altered clean ALAC frame")
	}
	if !ammp4.InspectALACPacket(repaired[0], params).CleanTerminator() {
		t.Fatalf("repaired packet lacks clean terminator")
	}

	// Explicit opt-out: DisableALACRepair leaves damaged frame untouched.
	rawOut := fetchSamples(true)
	if len(rawOut) != 2 {
		t.Fatalf("raw sample count = %d, want 2", len(rawOut))
	}
	if !bytes.Equal(rawOut[0], pktDamaged) {
		t.Fatalf("DisableALACRepair unexpectedly modified damaged frame")
	}
}

func TestHelperDoesNotEchoSignedMediaURLs(t *testing.T) {
	r := httptest.NewRecorder()
	fail(r, fmt.Errorf("fetch https://cdn.invalid/token-in-path?signature=private: %w", io.ErrUnexpectedEOF))
	var got errorBody
	if r.Code != http.StatusBadGateway || json.Unmarshal(r.Body.Bytes(), &got) != nil || got.Code != "failed" ||
		strings.Contains(got.Message, "token-in-path") || strings.Contains(got.Message, "private") || !strings.Contains(got.Message, "unexpected EOF") {
		t.Fatal("unsafe or unclassified helper error")
	}
}

func TestCatalogMasterFastPathAndDeviceFallback(t *testing.T) {
	fpKey, ct, _ := loadFairPlayGolden(t)
	mp4Data, headLen := buildEncryptedFairPlayMP4(t, ct, 4)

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
	master192 := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-192000-24",NAME="ALAC192",SAMPLE-RATE=192000,BIT-DEPTH=24
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=6200000,BANDWIDTH=6500000,AUDIO="audio-alac-stereo-192000-24"
alac192.m3u8
`
	mediaM3U8 := fmt.Sprintf(`#EXTM3U
#EXT-X-TARGETDURATION:15
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="%s",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-MAP:URI="song.mp4",BYTERANGE="%d@0"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/1720704575/c23",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:1.0,
#EXT-X-BYTERANGE:%d@%d
song.mp4
#EXT-X-ENDLIST
`, hls.PrefetchKey, headLen, len(mp4Data)-headLen, headLen)

	mockCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cat48.m3u8":
			_, _ = w.Write([]byte(master48))
		case "/dev96.m3u8":
			_, _ = w.Write([]byte(master96))
		case "/cat192.m3u8":
			_, _ = w.Write([]byte(master192))
		case "/alac48.m3u8", "/alac96.m3u8", "/alac192.m3u8":
			_, _ = w.Write([]byte(mediaM3U8))
		case "/song.mp4":
			http.ServeContent(w, r, "song.mp4", time.Time{}, bytes.NewReader(mp4Data))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCDN.Close()

	eng := &fakeEngine{
		ready:   true,
		regions: []string{"us"},
		m3u8URL: "https://aod.itunes.apple.com/dev96.m3u8",
		fpKey:   fpKey,
	}
	srv, err := StartInProcess(Config{Engine: eng, Apple: mockCDN.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	client := &http.Client{Transport: srv.RoundTripper()}

	type prepResp struct {
		Track
		Timings Timings `json:"timings"`
	}
	getPrep := func(path string) prepResp {
		t.Helper()
		res, err := client.Get(srv.BaseURL() + path)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = (%v, %v)", path, res, err)
		}
		defer res.Body.Close()
		var out prepResp
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// 1. Non-Hi-Res catalog master skips M3U8 completely.
	p1 := getPrep("/prepare/101?maxRate=192000&maxBits=24&master=" + url.QueryEscape("https://aod.itunes.apple.com/cat48.m3u8"))
	if p1.SampleRate != 48000 || p1.Timings.Source != "catalog" || eng.m3u8Hits.Load() != 0 {
		t.Fatalf("catalog fast path = %+v, m3u8Hits=%d", p1, eng.m3u8Hits.Load())
	}

	// 2. device=1 with catalog 48kHz falls back to M3U8 and upgrades to 96kHz.
	p2 := getPrep("/prepare/102?maxRate=192000&maxBits=24&device=1&master=" + url.QueryEscape("https://aod.itunes.apple.com/cat48.m3u8"))
	if p2.SampleRate != 96000 || p2.Timings.Source != "native" || eng.m3u8Hits.Load() != 1 {
		t.Fatalf("device fallback = %+v, m3u8Hits=%d", p2, eng.m3u8Hits.Load())
	}

	// 3. device=1 with catalog 192kHz/24-bit satisfies ceiling and skips M3U8.
	p3 := getPrep("/prepare/103?maxRate=192000&maxBits=24&device=1&master=" + url.QueryEscape("https://aod.itunes.apple.com/cat192.m3u8"))
	if p3.SampleRate != 192000 || p3.Timings.Source != "catalog" || eng.m3u8Hits.Load() != 1 {
		t.Fatalf("catalog 192kHz fast path = %+v, m3u8Hits=%d", p3, eng.m3u8Hits.Load())
	}

	// 4. Stale 404 catalog master falls back cleanly to M3U8.
	p4 := getPrep("/prepare/104?maxRate=192000&maxBits=24&master=" + url.QueryEscape("https://aod.itunes.apple.com/missing.m3u8"))
	if p4.SampleRate != 96000 || p4.Timings.Source != "native" || eng.m3u8Hits.Load() != 2 {
		t.Fatalf("stale master fallback = %+v, m3u8Hits=%d", p4, eng.m3u8Hits.Load())
	}
}

func buildTwoKeyFairPlayMP4(t *testing.T, ct1, ct2 []byte, samplesPerFrag int) (fullMP4 []byte, headLen int) {
	t.Helper()
	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(44100, "audio", "und")
	entry := mp4ff.NewAudioSampleEntryBox("enca")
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
	trak.Mdia.Minf.Stbl.Stsd.AddChild(entry)
	trak.Mdia.Minf.Stbl.Stsd.AddChild(entry)

	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		t.Fatal(err)
	}
	head := appendLudtToInit(t, initBuf.Bytes(), 167, 176, 782, 727)

	var out bytes.Buffer
	out.Write(head)
	var dt uint64
	for fragIdx, spec := range []struct {
		sdIndex uint32
		ct      []byte
	}{
		{1, ct1},
		{2, ct2},
	} {
		frag, err := mp4ff.CreateFragment(uint32(fragIdx+1), trak.Tkhd.TrackID)
		if err != nil {
			t.Fatal(err)
		}
		frag.Moof.Traf.Tfhd.Flags |= mp4ff.TfhdSampleDescriptionIndexPresentFlag
		frag.Moof.Traf.Tfhd.SampleDescriptionIndex = spec.sdIndex
		for range samplesPerFrag {
			frag.AddFullSample(mp4ff.FullSample{
				Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, 4096, uint32(len(spec.ct)), 0),
				DecodeTime: dt,
				Data:       bytes.Clone(spec.ct),
			})
			dt += 4096
		}
		if err := frag.Encode(&out); err != nil {
			t.Fatal(err)
		}
	}
	return out.Bytes(), len(head)
}

type hookEngine struct {
	fakeEngine
	m3u8Fn func(context.Context, string) (string, error)
	keyFn  func(context.Context, string, string) (*fairplay.Key, error)
}

func (h *hookEngine) M3U8(ctx context.Context, id string) (string, error) {
	if h.m3u8Fn != nil {
		return h.m3u8Fn(ctx, id)
	}
	return h.fakeEngine.M3U8(ctx, id)
}

func (h *hookEngine) Key(ctx context.Context, id, uri string) (*fairplay.Key, error) {
	if h.keyFn != nil {
		return h.keyFn(ctx, id, uri)
	}
	return h.fakeEngine.Key(ctx, id, uri)
}

func TestPrefetchKeyFirstStreamsBeforeTrackKeyAndMarksFailure(t *testing.T) {
	pt1 := make([]byte, 256+7)
	pt1[0] = 0x20
	for i := 3; i < len(pt1); i++ {
		pt1[i] = byte(i*17 + 3)
	}
	pt2 := make([]byte, 256+7)
	pt2[0] = 0x20
	for i := 3; i < len(pt2); i++ {
		pt2[i] = byte(i*29 + 11)
	}
	prefKey, ct1 := encryptCBCS(t, bytes.Repeat([]byte{0x12}, 16), bytes.Repeat([]byte{0x34}, 16), pt1)
	trackKey, ct2 := encryptCBCS(t, bytes.Repeat([]byte{0x56}, 16), bytes.Repeat([]byte{0x78}, 16), pt2)

	// 12 samples at 44100/4096 (>1s) ensures OutputRefragment flushes moof #0 before moof #1 is needed.
	mp4Data, headLen := buildTwoKeyFairPlayMP4(t, ct1, ct2, 12)
	master := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-44100-16",NAME="ALAC44",SAMPLE-RATE=44100,BIT-DEPTH=16
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=1000000,BANDWIDTH=1100000,AUDIO="audio-alac-stereo-44100-16"
alac44.m3u8
`
	mediaM3U8 := fmt.Sprintf(`#EXTM3U
#EXT-X-TARGETDURATION:15
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="%s",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-MAP:URI="song.mp4",BYTERANGE="%d@0"
#EXTINF:1.1,
#EXT-X-BYTERANGE:%d@%d
song.mp4
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/1001/c23",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:1.1,
#EXT-X-BYTERANGE:%d@%d
song.mp4
#EXT-X-ENDLIST
`, hls.PrefetchKey, headLen, (len(mp4Data)-headLen)/2, headLen, len(mp4Data)-headLen-(len(mp4Data)-headLen)/2, headLen+(len(mp4Data)-headLen)/2)

	mockCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			_, _ = w.Write([]byte(master))
		case "/alac44.m3u8":
			_, _ = w.Write([]byte(mediaM3U8))
		case "/song.mp4":
			// Make the probe return just the init. A full-file probe would
			// correctly bypass the network scheduler for this tiny fixture.
			if r.Header.Get("Range") == "bytes=0-262143" {
				r.Header.Set("Range", fmt.Sprintf("bytes=0-%d", headLen-1))
			}
			http.ServeContent(w, r, "song.mp4", time.Time{}, bytes.NewReader(mp4Data))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCDN.Close()

	releaseTrackKey := make(chan struct{})
	var failTrackKey atomic.Bool
	eng := &hookEngine{
		fakeEngine: fakeEngine{
			ready:   true,
			regions: []string{"us"},
			m3u8URL: "https://aod.itunes.apple.com/master.m3u8",
		},
		keyFn: func(ctx context.Context, id, uri string) (*fairplay.Key, error) {
			if uri == hls.PrefetchKey {
				return prefKey, nil
			}
			if failTrackKey.Load() {
				return nil, amcore.ErrRegionalUnavailable
			}
			select {
			case <-releaseTrackKey:
				return trackKey, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}

	srv, err := StartInProcess(Config{Engine: eng, Apple: mockCDN.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	client := &http.Client{Transport: srv.RoundTripper()}

	// 1. /prepare must return immediately while TrackKey is still blocked.
	prepRes, err := client.Get(srv.BaseURL() + "/prepare/1001")
	if err != nil || prepRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /prepare/1001 while TrackKey blocked = (%v, %v)", prepRes, err)
	}
	prepRes.Body.Close()

	// 2. /song must send headers and flush moof #0 BEFORE TrackKey unblocks!
	songRes, err := client.Get(srv.BaseURL() + "/song/1001.m4a")
	if err != nil || songRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /song/1001.m4a = (%v, %v)", songRes, err)
	}
	defer songRes.Body.Close()

	indexed, ok := songRes.Body.(interface{ PlaybackIndex() *stream.Index })
	if !ok || indexed.PlaybackIndex() == nil {
		t.Fatal("in-process playback lost its segment index")
	}
	offset, base := indexed.PlaybackIndex().Locate(60000, 0, 44100)
	if offset != int64(headLen+(len(mp4Data)-headLen)/2) || base != 48510 {
		t.Fatalf("wrong native seek target: %d @ %d", offset, base)
	}

	var buf bytes.Buffer
	firstChunkDone := make(chan error, 1)
	go func() {
		tmp := make([]byte, 4096)
		for buf.Len() < headLen+len(pt1)*6 {
			n, rerr := songRes.Body.Read(tmp)
			if n > 0 {
				buf.Write(tmp[:n])
			}
			if rerr != nil {
				firstChunkDone <- rerr
				return
			}
		}
		firstChunkDone <- nil
	}()
	select {
	case rerr := <-firstChunkDone:
		if rerr != nil {
			t.Fatalf("failed to stream moof #0 before TrackKey unblocked: %v", rerr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for moof #0 to flush before TrackKey unblocked")
	}

	// 3. Unblock TrackKey and verify both fragments decrypt to exact plaintext.
	close(releaseTrackKey)
	rest, err := io.ReadAll(songRes.Body)
	if err != nil {
		t.Fatalf("read remainder of /song: %v", err)
	}
	buf.Write(rest)
	decoded, err := mp4ff.DecodeFile(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("DecodeFile: %v", err)
	}
	var samples [][]byte
	for _, seg := range decoded.Segments {
		for _, frag := range seg.Fragments {
			ss, err := frag.GetFullSamples(decoded.Init.Moov.Mvex.Trex)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range ss {
				samples = append(samples, s.Data)
			}
		}
	}
	if len(samples) != 24 {
		t.Fatalf("decoded %d samples, want 24", len(samples))
	}
	for i := 0; i < 12; i++ {
		if !bytes.Equal(samples[i], pt1) {
			t.Fatalf("moof #0 sample %d mismatch", i)
		}
	}
	for i := 12; i < 24; i++ {
		if !bytes.Equal(samples[i], pt2) {
			t.Fatalf("moof #1 sample %d mismatch", i)
		}
	}

	// 4. Failure guard: when deferred TrackKey fails on /song, needsFullKeys is
	// marked so the retry /prepare fails synchronously with HTTP 404 region.
	failTrackKey.Store(true)
	songFail, err := client.Get(srv.BaseURL() + "/song/1002.m4a")
	if err == nil {
		_, readErr := io.ReadAll(songFail.Body)
		songFail.Body.Close()
		if songFail.StatusCode == http.StatusOK && readErr == nil {
			t.Fatal("expected /song/1002.m4a to fail when TrackKey returns regional error")
		}
	}
	retryPrep, err := client.Get(srv.BaseURL() + "/prepare/1002")
	if err != nil {
		t.Fatalf("retry /prepare/1002 error: %v", err)
	}
	defer retryPrep.Body.Close()
	if retryPrep.StatusCode != http.StatusNotFound {
		t.Fatalf("retry /prepare/1002 status = %d, want 404 region", retryPrep.StatusCode)
	}
	var eb errorBody
	_ = json.NewDecoder(retryPrep.Body).Decode(&eb)
	if eb.Code != "region" {
		t.Fatalf("retry /prepare/1002 body = %+v, want code=region", eb)
	}
}

func TestAheadPriorityPromotionAndWaiterCancellation(t *testing.T) {
	fpKey, ct, _ := loadFairPlayGolden(t)
	mp4Data, headLen := buildEncryptedFairPlayMP4(t, ct, 4)
	master := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-48000-24",NAME="ALAC48",SAMPLE-RATE=48000,BIT-DEPTH=24
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=1500000,BANDWIDTH=1600000,AUDIO="audio-alac-stereo-48000-24"
alac48.m3u8
`
	mediaM3U8 := fmt.Sprintf(`#EXTM3U
#EXT-X-TARGETDURATION:15
#EXT-X-MAP:URI="song.mp4",BYTERANGE="%d@0"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/2001/c23",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:1.0,
#EXT-X-BYTERANGE:%d@%d
song.mp4
#EXT-X-ENDLIST
`, headLen, len(mp4Data)-headLen, headLen)

	mockCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			_, _ = w.Write([]byte(master))
		case "/alac48.m3u8":
			_, _ = w.Write([]byte(mediaM3U8))
		case "/song.mp4":
			http.ServeContent(w, r, "song.mp4", time.Time{}, bytes.NewReader(mp4Data))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCDN.Close()

	sem := ampapi.NewSemaphore(1)
	hold, ok := sem.TryAcquire()
	if !ok {
		t.Fatal("TryAcquire failed")
	}

	var gotPriority atomic.Int64
	var hasPriority atomic.Bool
	aheadQueued := make(chan struct{})
	cancelObserved := make(chan struct{})
	var mu sync.Mutex
	var order []string

	eng := &hookEngine{
		fakeEngine: fakeEngine{
			ready:   true,
			regions: []string{"us"},
			fpKey:   fpKey,
		},
		m3u8Fn: func(ctx context.Context, id string) (string, error) {
			if id == "2002" {
				close(aheadQueued)
				<-ctx.Done()
				close(cancelObserved)
				return "", ctx.Err()
			}
			if p, ok := ampapi.PriorityFromContext(ctx); ok {
				hasPriority.Store(true)
				gotPriority.Store(p)
			}
			rel, err := sem.Acquire(ctx)
			if err != nil {
				return "", err
			}
			mu.Lock()
			order = append(order, "promoted-resolve")
			mu.Unlock()
			rel()
			return "https://aod.itunes.apple.com/master.m3u8", nil
		},
	}

	srv, err := StartInProcess(Config{Engine: eng, Apple: mockCDN.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	client := &http.Client{Transport: srv.RoundTripper()}

	// 1. Sole waiter cancel on /prepare/2002?ahead=1 cancels in-flight s.find!
	cctx, cancel := context.WithCancel(context.Background())
	reqCancel, _ := http.NewRequestWithContext(cctx, http.MethodGet, srv.BaseURL()+"/prepare/2002?ahead=1", nil)
	go func() {
		if res, err := client.Do(reqCancel); err == nil {
			res.Body.Close()
		}
	}()
	<-aheadQueued
	cancel()
	select {
	case <-cancelObserved:
	case <-time.After(2 * time.Second):
		t.Fatal("canceling sole waiter did not cancel in-flight s.find")
	}

	// 2. Start /prepare/2001?ahead=1 (BackgroundPriority), queue a priority-1 waiter,
	// then join with foreground /prepare/2001 -> must promote ahead of priority-1 waiter!
	aheadDone := make(chan int, 1)
	go func() {
		res, err := client.Get(srv.BaseURL() + "/prepare/2001?ahead=1")
		if err != nil {
			aheadDone <- 0
			return
		}
		res.Body.Close()
		aheadDone <- res.StatusCode
	}()
	// Wait until ahead has entered sem.Acquire.
	deadline := time.Now().Add(2 * time.Second)
	for sem.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !hasPriority.Load() || gotPriority.Load() != ampapi.BackgroundPriority {
		t.Fatalf("ahead request priority = (%v, %d), want BackgroundPriority", hasPriority.Load(), gotPriority.Load())
	}

	otherDone := make(chan struct{})
	go func() {
		rel, err := sem.Acquire(ampapi.WithPriority(context.Background(), 1))
		if err == nil {
			mu.Lock()
			order = append(order, "prio-1")
			mu.Unlock()
			rel()
		}
		close(otherDone)
	}()
	for sem.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	fgDone := make(chan int, 1)
	go func() {
		res, err := client.Get(srv.BaseURL() + "/prepare/2001")
		if err != nil {
			fgDone <- 0
			return
		}
		res.Body.Close()
		fgDone <- res.StatusCode
	}()
	// Give fg a moment to join s.resolving and call PromoteFromContext before releasing hold.
	time.Sleep(30 * time.Millisecond)
	hold()

	if code := <-fgDone; code != http.StatusOK {
		t.Fatalf("fg /prepare/2001 status = %d", code)
	}
	if code := <-aheadDone; code != http.StatusOK {
		t.Fatalf("ahead /prepare/2001 status = %d", code)
	}
	<-otherDone
	mu.Lock()
	defer mu.Unlock()
	if len(order) != 2 || order[0] != "promoted-resolve" {
		t.Fatalf("semaphore grant order = %v, want promoted-resolve before prio-1", order)
	}
}

func TestAmhelperReviewRegressions(t *testing.T) {
	fpKey, ct, _ := loadFairPlayGolden(t)
	mp4Data, headLen := buildEncryptedFairPlayMP4(t, ct, 4)

	masterCat48 := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-48000-24",NAME="ALAC48",SAMPLE-RATE=48000,BIT-DEPTH=24
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=1000000,BANDWIDTH=1100000,AUDIO="audio-alac-stereo-48000-24"
alac48.m3u8
`
	masterCat192And48 := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-48000-24",NAME="ALAC48",SAMPLE-RATE=48000,BIT-DEPTH=24
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-192000-24",NAME="ALAC192",SAMPLE-RATE=192000,BIT-DEPTH=24
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=1000000,BANDWIDTH=1100000,AUDIO="audio-alac-stereo-48000-24"
alac48.m3u8
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=6000000,BANDWIDTH=6200000,AUDIO="audio-alac-stereo-192000-24"
alac192.m3u8
`
	masterDev96 := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-96000-24",NAME="ALAC96",SAMPLE-RATE=96000,BIT-DEPTH=24
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=2500000,BANDWIDTH=2600000,AUDIO="audio-alac-stereo-96000-24"
alac96.m3u8
`
	mediaPrefetchFirst := fmt.Sprintf(`#EXTM3U
#EXT-X-TARGETDURATION:15
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="%s",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-MAP:URI="song.mp4",BYTERANGE="%d@0"
#EXTINF:1.0,
#EXT-X-BYTERANGE:%d@%d
song.mp4
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/5000/c23",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:1.0,
#EXT-X-BYTERANGE:%d@%d
song.mp4
#EXT-X-ENDLIST
`, hls.PrefetchKey, headLen, (len(mp4Data)-headLen)/2, headLen, len(mp4Data)-headLen-(len(mp4Data)-headLen)/2, headLen+(len(mp4Data)-headLen)/2)

	mediaDirectTrackKey := fmt.Sprintf(`#EXTM3U
#EXT-X-TARGETDURATION:15
#EXT-X-MAP:URI="song.mp4",BYTERANGE="%d@0"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/5001/c23",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:1.0,
#EXT-X-BYTERANGE:%d@%d
song.mp4
#EXT-X-ENDLIST
`, headLen, len(mp4Data)-headLen, headLen)

	mediaExpiring := fmt.Sprintf(`#EXTM3U
#EXT-X-TARGETDURATION:15
#EXT-X-MAP:URI="expiring.mp4",BYTERANGE="%d@0"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/5002/c23",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:1.0,
#EXT-X-BYTERANGE:%d@%d
expiring.mp4
#EXT-X-ENDLIST
`, headLen, len(mp4Data)-headLen, headLen)

	evilServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(masterCat48))
	}))
	defer evilServer.Close()

	var expiring404 atomic.Bool
	mockCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cat48.m3u8":
			_, _ = w.Write([]byte(masterCat48))
		case "/cat192_48.m3u8":
			_, _ = w.Write([]byte(masterCat192And48))
		case "/dev96.m3u8":
			_, _ = w.Write([]byte(masterDev96))
		case "/alac48.m3u8", "/alac96.m3u8", "/alac192.m3u8":
			_, _ = w.Write([]byte(mediaPrefetchFirst))
		case "/direct_key.m3u8":
			_, _ = w.Write([]byte(mediaDirectTrackKey))
		case "/cat_direct.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio-alac-stereo-48000-24\",NAME=\"ALAC48\",SAMPLE-RATE=48000,BIT-DEPTH=24\n#EXT-X-STREAM-INF:BANDWIDTH=1100000,AUDIO=\"audio-alac-stereo-48000-24\"\ndirect_key.m3u8\n"))
		case "/cat_expiring.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio-alac-stereo-48000-24\",NAME=\"ALAC48\",SAMPLE-RATE=48000,BIT-DEPTH=24\n#EXT-X-STREAM-INF:BANDWIDTH=1100000,AUDIO=\"audio-alac-stereo-48000-24\"\nexpiring.m3u8\n"))
		case "/expiring.m3u8":
			_, _ = w.Write([]byte(mediaExpiring))
		case "/redir_evil.m3u8":
			http.Redirect(w, r, evilServer.URL+"/evil.m3u8", http.StatusFound)
		case "/redir_m4p.m3u8":
			http.Redirect(w, r, "https://aod.itunes.apple.com/legacy.m4p", http.StatusFound)
		case "/song.mp4":
			http.ServeContent(w, r, "song.mp4", time.Time{}, bytes.NewReader(mp4Data))
		case "/expiring.mp4":
			if expiring404.Load() {
				http.NotFound(w, r)
				return
			}
			http.ServeContent(w, r, "expiring.mp4", time.Time{}, bytes.NewReader(mp4Data))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCDN.Close()

	var keyCalls atomic.Int32
	keyMode := atomic.Int32{} // 0=ok, 1=region error for non-prefetch, 2=429 cooldown for non-prefetch
	cooldownRecorded := make(chan struct{}, 1)
	eng := &hookEngine{
		fakeEngine: fakeEngine{
			ready:   true,
			regions: []string{"us"},
			m3u8URL: "https://aod.itunes.apple.com/dev96.m3u8",
			fpKey:   fpKey,
		},
		keyFn: func(ctx context.Context, id, uri string) (*fairplay.Key, error) {
			if uri == hls.PrefetchKey {
				return fpKey, nil
			}
			keyCalls.Add(1)
			switch keyMode.Load() {
			case 1:
				return nil, amcore.ErrRegionalUnavailable
			case 2:
				select {
				case cooldownRecorded <- struct{}{}:
				default:
				}
				return nil, ampapi.RequestError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Minute}
			default:
				return fpKey, nil
			}
		},
	}

	srv, err := StartInProcess(Config{Engine: eng, Apple: mockCDN.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	client := &http.Client{Transport: srv.RoundTripper()}

	// Finding 1: Catalog 48kHz entry must NOT poison Strict (no master) or device=1.
	res, err := client.Get(srv.BaseURL() + "/prepare/5101?maxRate=192000&maxBits=24&master=" + url.QueryEscape("https://aod.itunes.apple.com/cat48.m3u8"))
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("catalog prepare = (%v, %v)", res, err)
	}
	var p1 Track
	_ = json.NewDecoder(res.Body).Decode(&p1)
	res.Body.Close()
	if p1.SampleRate != 48000 || eng.m3u8Hits.Load() != 0 {
		t.Fatalf("catalog prepare got rate=%d m3u8=%d", p1.SampleRate, eng.m3u8Hits.Load())
	}
	res, err = client.Get(srv.BaseURL() + "/prepare/5101?maxRate=192000&maxBits=24")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("strict prepare = (%v, %v)", res, err)
	}
	var pStrict Track
	_ = json.NewDecoder(res.Body).Decode(&pStrict)
	res.Body.Close()
	if pStrict.SampleRate != 96000 || eng.m3u8Hits.Load() != 1 {
		t.Fatalf("strict prepare poisoned by catalog cache: rate=%d m3u8=%d", pStrict.SampleRate, eng.m3u8Hits.Load())
	}

	// Finding 6: device=1 with MaxBitRate must not treat an out-of-budget 192kHz catalog entry as satisfying ALAC ceiling.
	res, err = client.Get(srv.BaseURL() + "/prepare/5102?maxRate=192000&maxBits=24&maxBitRate=3000000&device=1&master=" + url.QueryEscape("https://aod.itunes.apple.com/cat192_48.m3u8"))
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("maxBitRate prepare = (%v, %v)", res, err)
	}
	var pBps Track
	_ = json.NewDecoder(res.Body).Decode(&pBps)
	res.Body.Close()
	if pBps.SampleRate != 96000 {
		t.Fatalf("maxBitRate device fallback picked %d Hz, want 96000 Hz", pBps.SampleRate)
	}

	// Finding 3: Expired cached catalog URL on /song must NOT silently upgrade 48kHz -> 96kHz.
	res, err = client.Get(srv.BaseURL() + "/prepare/5103?maxRate=192000&maxBits=24&master=" + url.QueryEscape("https://aod.itunes.apple.com/cat_expiring.m3u8"))
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("expiring prepare = (%v, %v)", res, err)
	}
	res.Body.Close()
	// Drop cached byte-0 prefix so /song hits /expiring.mp4 directly and receives 404.
	srv.inner.mu.Lock()
	srv.inner.prefixes = newLRU[mediaPrefix](prefixesKept)
	srv.inner.mu.Unlock()
	expiring404.Store(true)
	res, err = client.Get(srv.BaseURL() + "/song/5103.m4a?maxRate=192000&maxBits=24&master=" + url.QueryEscape("https://aod.itunes.apple.com/cat_expiring.m3u8"))
	if err != nil {
		t.Fatalf("expiring /song err = %v", err)
	}
	res.Body.Close()
	if res.StatusCode == http.StatusOK {
		t.Fatalf("expired /song silently switched rendition from 48kHz to 96kHz with HTTP 200")
	}
	expiring404.Store(false)

	// Finding 5: Segment 0 using TrackKey directly (PrefetchFirst=false) must fail synchronously in /prepare.
	keyMode.Store(1)
	res, err = client.Get(srv.BaseURL() + "/prepare/5104?master=" + url.QueryEscape("https://aod.itunes.apple.com/cat_direct.m3u8"))
	if err != nil {
		t.Fatalf("direct-key prepare err = %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("direct-key /prepare status = %d, want 404 region", res.StatusCode)
	}

	// Finding 4: Async TrackKey 429 Retry-After must block subsequent /song without re-calling eng.Key.
	keyMode.Store(2)
	keyCalls.Store(0)
	res, err = client.Get(srv.BaseURL() + "/prepare/5105?master=" + url.QueryEscape("https://aod.itunes.apple.com/cat48.m3u8"))
	if err != nil {
		t.Fatalf("cooldown prepare err = %v", err)
	}
	res.Body.Close()
	select {
	case <-cooldownRecorded:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async warmKeysAsync 429")
	}
	// Give warmKeysAsync goroutine a brief moment to store the cooldown after returning from keyFn.
	deadline := time.Now().Add(2 * time.Second)
	for srv.inner.activeKeyCooldown("5105") == nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	beforeSong := keyCalls.Load()
	res, err = client.Get(srv.BaseURL() + "/song/5105.m4a?master=" + url.QueryEscape("https://aod.itunes.apple.com/cat48.m3u8"))
	if err != nil {
		t.Fatalf("cooldown /song err = %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusTooManyRequests || res.Header.Get("Retry-After") == "" || keyCalls.Load() != beforeSong {
		t.Fatalf("cooldown /song = status %d retry-after=%q keyCalls=%d (before=%d)", res.StatusCode, res.Header.Get("Retry-After"), keyCalls.Load(), beforeSong)
	}
	keyMode.Store(0)

	// Finding 8: Redirects off Apple CDN or to .m4p must be rejected by CheckRedirect.
	if _, err := getText(context.Background(), srv.inner.cdn, "https://aod.itunes.apple.com/redir_evil.m3u8"); err == nil {
		t.Fatal("redirect off Apple CDN was unexpectedly followed")
	}
	if _, err := getText(context.Background(), srv.inner.cdn, "https://aod.itunes.apple.com/redir_m4p.m3u8"); err == nil {
		t.Fatal("redirect to .m4p was unexpectedly followed")
	}
}

func TestCachedTrackPersistsSegmentsAndBindsIndexWithoutPrefix(t *testing.T) {
	t.Parallel()
	pt1 := make([]byte, 256+7)
	pt1[0] = 0x20
	for i := 3; i < len(pt1); i++ {
		pt1[i] = byte(i*17 + 3)
	}
	pt2 := make([]byte, 256+7)
	pt2[0] = 0x20
	for i := 3; i < len(pt2); i++ {
		pt2[i] = byte(i*29 + 11)
	}
	prefKey, ct1 := encryptCBCS(t, bytes.Repeat([]byte{0x12}, 16), bytes.Repeat([]byte{0x34}, 16), pt1)
	trackKey, ct2 := encryptCBCS(t, bytes.Repeat([]byte{0x56}, 16), bytes.Repeat([]byte{0x78}, 16), pt2)
	mp4Data, headLen := buildTwoKeyFairPlayMP4(t, ct1, ct2, 12)
	seg1Len := (len(mp4Data) - headLen) / 2
	seg2Off := headLen + seg1Len
	seg2Len := len(mp4Data) - seg2Off

	master := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-44100-16",NAME="ALAC44",SAMPLE-RATE=44100,BIT-DEPTH=16
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=1000000,BANDWIDTH=1100000,AUDIO="audio-alac-stereo-44100-16"
alac44.m3u8
`
	mediaM3U8 := fmt.Sprintf(`#EXTM3U
#EXT-X-TARGETDURATION:15
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="%s",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-MAP:URI="song.mp4",BYTERANGE="%d@0"
#EXTINF:1.1,
#EXT-X-BYTERANGE:%d@%d
song.mp4
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/2001/c23",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:1.1,
#EXT-X-BYTERANGE:%d@%d
song.mp4
#EXT-X-ENDLIST
`, hls.PrefetchKey, headLen, seg1Len, headLen, seg2Len, seg2Off)

	mockCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			_, _ = w.Write([]byte(master))
		case "/alac44.m3u8":
			_, _ = w.Write([]byte(mediaM3U8))
		case "/song.mp4":
			w.Header().Set("ETag", `"S1"`)
			// Return a partial leading chunk so stream.Open(..., nil) uses parallelRangeBody.
			if r.Header.Get("Range") == "bytes=0-1048575" || r.Header.Get("Range") == "bytes=0-262143" {
				r.Header.Set("Range", fmt.Sprintf("bytes=0-%d", headLen+seg1Len-1))
			}
			http.ServeContent(w, r, "song.mp4", time.Time{}, bytes.NewReader(mp4Data))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCDN.Close()

	eng := &hookEngine{
		fakeEngine: fakeEngine{
			ready:   true,
			regions: []string{"us"},
			m3u8URL: "https://aod.itunes.apple.com/master.m3u8",
		},
		keyFn: func(_ context.Context, _, uri string) (*fairplay.Key, error) {
			if uri == hls.PrefetchKey {
				return prefKey, nil
			}
			return trackKey, nil
		},
	}

	// Verify trackStore persists segments and drops legacy entries missing segments.
	cacheDir := t.TempDir()
	now := time.Now()
	legacy := map[string]keptTrack{
		"legacy": {
			MediaURL: "https://aod.itunes.apple.com/song.mp4",
			Keys:     []string{hls.PrefetchKey},
			Codec:    "alac",
			Loudness: &Loudness{Album: &Loudness{LKFS: -14}},
			At:       now,
		},
		"2001/0/0": {
			Segments: []stream.MediaSegment{
				{Offset: int64(headLen), Length: int64(seg1Len), Duration: 1.1},
				{Offset: int64(seg2Off), Length: int64(seg2Len), Duration: 1.1},
			},
			MediaURL:      "https://aod.itunes.apple.com/song.mp4",
			Keys:          []string{hls.PrefetchKey, "skd://itunes.apple.com/2001/c23"},
			PrefetchFirst: true,
			Verified:      true,
			Codec:         "alac",
			SampleRate:    44100,
			BitDepth:      16,
			Seconds:       2.2,
			Loudness:      &Loudness{Album: &Loudness{LKFS: -14}},
			At:            now,
		},
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, "tracks.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	srv, err := StartInProcess(Config{Engine: eng, Cache: cacheDir, Apple: mockCDN.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	if _, ok := srv.inner.tracks.get("legacy"); ok {
		t.Fatal("legacy tracks.json entry without segments should not be loaded")
	}

	// Serve /song directly from disk-loaded tracks.json with an empty in-memory prefix cache.
	client := &http.Client{Transport: srv.RoundTripper()}
	songRes, err := client.Get(srv.BaseURL() + "/song/2001.m4a")
	if err != nil || songRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /song/2001.m4a = (%v, %v)", songRes, err)
	}
	defer songRes.Body.Close()

	indexed, ok := songRes.Body.(interface{ PlaybackIndex() *stream.Index })
	if !ok || indexed.PlaybackIndex() == nil {
		t.Fatal("disk-cached /song without in-memory prefix lost its segment index")
	}
	offset, base := indexed.PlaybackIndex().Locate(60000, 0, 44100)
	if offset != int64(seg2Off) || base != 48510 {
		t.Fatalf("Locate(60000) = (%d, %d), want (%d, 48510)", offset, base, seg2Off)
	}
	preview, err := indexed.PlaybackIndex().OpenPreview(t.Context(), offset)
	if err != nil {
		t.Fatalf("OpenPreview: %v", err)
	}
	previewBytes, err := io.ReadAll(preview)
	_ = preview.Close()
	if err != nil || len(previewBytes) == 0 {
		t.Fatalf("OpenPreview read = %d bytes, err=%v", len(previewBytes), err)
	}
	if _, err := mp4ff.DecodeFile(bytes.NewReader(previewBytes)); err != nil {
		t.Fatalf("OpenPreview produced invalid fMP4: %v", err)
	}
	primaryBytes, err := io.ReadAll(songRes.Body)
	if err != nil || len(primaryBytes) == 0 {
		t.Fatalf("primary read = %d bytes, err=%v", len(primaryBytes), err)
	}
	if _, err := mp4ff.DecodeFile(bytes.NewReader(primaryBytes)); err != nil {
		t.Fatalf("primary stream produced invalid fMP4: %v", err)
	}
}
