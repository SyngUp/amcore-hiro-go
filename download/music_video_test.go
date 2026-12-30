package download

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
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/classic"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/hls"
)

func encryptCBCSPattern(t *testing.T, key, iv, plain []byte, cryptBlocks, skipBlocks int) []byte {
	t.Helper()
	out := bytes.Clone(plain)
	blk, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	if cryptBlocks == 0 || skipBlocks == 0 {
		aligned := len(out) / 16 * 16
		if aligned > 0 {
			cipher.NewCBCEncrypter(blk, iv).CryptBlocks(out[:aligned], out[:aligned])
		}
		return out
	}
	chainIV := bytes.Clone(iv)
	cryptBytes := cryptBlocks * 16
	patternBytes := (cryptBlocks + skipBlocks) * 16
	for idx := 0; idx < len(out); idx += patternBytes {
		cryptEnd := min(idx+cryptBytes, len(out))
		aligned := (cryptEnd - idx) / 16 * 16
		if aligned == 0 {
			break
		}
		cipher.NewCBCEncrypter(blk, chainIV).CryptBlocks(out[idx:idx+aligned], out[idx:idx+aligned])
		chainIV = bytes.Clone(out[idx+aligned-16 : idx+aligned])
	}
	return out
}

type encryptedSyntheticTrack struct {
	init  []byte
	media []byte
	plain []byte
}

func makeEncryptedSyntheticTrack(t *testing.T, video bool, key, iv, tencIV []byte) encryptedSyntheticTrack {
	t.Helper()
	init := mp4ff.CreateEmptyInit()
	cryptBlocks, skipBlocks := byte(0), byte(0)
	timescale := uint32(44100)
	handler := "audio"
	if video {
		handler = "video"
		timescale = 90000
		cryptBlocks, skipBlocks = 1, 9
	}
	trak := init.AddEmptyTrack(timescale, handler, "und")
	tenc := &mp4ff.TencBox{
		Version:                1,
		DefaultCryptByteBlock:  cryptBlocks,
		DefaultSkipByteBlock:   skipBlocks,
		DefaultIsProtected:     1,
		DefaultPerSampleIVSize: 0,
		DefaultKID:             mp4ff.UUID(make([]byte, 16)),
		DefaultConstantIV:      bytes.Clone(tencIV),
	}
	schi := &mp4ff.SchiBox{}
	schi.AddChild(tenc)
	sinf := &mp4ff.SinfBox{}
	if video {
		entry := mp4ff.CreateVisualSampleEntryBox("encv", 320, 180, nil)
		sinf.AddChild(&mp4ff.FrmaBox{DataFormat: "avc1"})
		sinf.AddChild(&mp4ff.SchmBox{SchemeType: "cbcs", SchemeVersion: 0x00010000})
		sinf.AddChild(schi)
		entry.AddChild(sinf)
		trak.Mdia.Minf.Stbl.Stsd.AddChild(entry)
	} else {
		entry := mp4ff.CreateAudioSampleEntryBox("enca", 2, 16, 44100, nil)
		sinf.AddChild(&mp4ff.FrmaBox{DataFormat: "mp4a"})
		sinf.AddChild(&mp4ff.SchmBox{SchemeType: "cbcs", SchemeVersion: 0x00010000})
		sinf.AddChild(schi)
		entry.AddChild(sinf)
		trak.Mdia.Minf.Stbl.Stsd.AddChild(entry)
	}
	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		t.Fatal(err)
	}

	var plain, cipherText []byte
	if video {
		clearPart := []byte{0, 0, 0, 1, 0x65}
		protected := bytes.Repeat([]byte{0x5a}, 160)
		plain = append(bytes.Clone(clearPart), protected...)
		cipherText = append(bytes.Clone(clearPart), encryptCBCSPattern(t, key, iv, protected, 1, 9)...)
	} else {
		plain = bytes.Repeat([]byte{0x21}, 64)
		cipherText = encryptCBCSPattern(t, key, iv, plain, 0, 0)
	}
	frag, err := mp4ff.CreateFragment(1, trak.Tkhd.TrackID)
	if err != nil {
		t.Fatal(err)
	}
	frag.AddFullSample(mp4ff.FullSample{
		Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, timescale/2, uint32(len(cipherText)), 0),
		DecodeTime: 0,
		Data:       cipherText,
	})
	if video {
		senc := mp4ff.CreateSencBox()
		senc.SetPerSampleIVSize(0)
		if err := senc.AddSample(mp4ff.SencSample{
			SubSamples: []mp4ff.SubSamplePattern{{BytesOfClearData: 5, BytesOfProtectedData: 160}},
		}); err != nil {
			t.Fatal(err)
		}
		frag.Moof.Traf.AddChild(senc)
	}
	var segBuf bytes.Buffer
	if err := frag.Encode(&segBuf); err != nil {
		t.Fatal(err)
	}
	return encryptedSyntheticTrack{init: initBuf.Bytes(), media: segBuf.Bytes(), plain: plain}
}

type fakeMusicVideoClient struct {
	hc           *http.Client
	manifest     ampapi.WebPlaybackVideo
	manifestErr  error
	keys         map[string]musicVideoKeyMaterial
	keyErrs      map[string]error
	keyURIs      []string
	classicDisp  *amcore.ClassicDispatch
	classicErr   error
	classicCalls int
}

func (c *fakeMusicVideoClient) WebPlaybackMusicVideo(context.Context, string) (ampapi.WebPlaybackVideo, error) {
	if c.manifestErr != nil {
		return ampapi.WebPlaybackVideo{}, c.manifestErr
	}
	return c.manifest, nil
}

func (c *fakeMusicVideoClient) FetchRadioKeyWithOptions(_ context.Context, keyURI string, _ []byte, opts amcore.RadioKeyOptions) (*amcore.KeyMaterial, error) {
	c.keyURIs = append(c.keyURIs, keyURI)
	if err, ok := c.keyErrs[keyURI]; ok {
		return nil, err
	}
	mat, ok := c.keys[keyURI]
	if !ok {
		return nil, fmt.Errorf("missing key %q", keyURI)
	}
	k, err := fairplay.NewKey(mat.key, mat.iv)
	if err != nil {
		return nil, err
	}
	return &amcore.KeyMaterial{Key: k, KeyURI: keyURI, ContentIV: mat.iv}, nil
}

func (c *fakeMusicVideoClient) FPSCertificate(context.Context) ([]byte, error) {
	return []byte("cert"), nil
}

func (c *fakeMusicVideoClient) CDNHeaders() map[string]string {
	return map[string]string{"User-Agent": "mv-test"}
}

func (c *fakeMusicVideoClient) HTTPClient() *http.Client { return c.hc }

func (c *fakeMusicVideoClient) ClassicDispatch(context.Context, string) (*amcore.ClassicDispatch, error) {
	c.classicCalls++
	if c.classicErr != nil {
		return nil, c.classicErr
	}
	return c.classicDisp, nil
}

func TestNativeMusicVideoExtendedHLSFlow(t *testing.T) {
	videoKey := bytes.Repeat([]byte{0x11}, 16)
	videoIV := bytes.Repeat([]byte{0x22}, 16)
	audioKey := bytes.Repeat([]byte{0x33}, 16)
	audioIV := bytes.Repeat([]byte{0x44}, 16)
	// Intentionally wrong tenc default IVs; decrypt must use CKC content IVs.
	wrongIV := bytes.Repeat([]byte{0xee}, 16)
	video := makeEncryptedSyntheticTrack(t, true, videoKey, videoIV, wrongIV)
	audio := makeEncryptedSyntheticTrack(t, false, audioKey, audioIV, wrongIV)

	const videoKeyURI = "skd://itunes.apple.com/P000000001/c0/e1"
	const audioKeyURI = "skd://itunes.apple.com/P000000001/c1/e1"
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			fmt.Fprintf(w, `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-128",NAME="Stereo",DEFAULT=YES,URI="audio.m3u8?accessKey=audio-token"
#EXT-X-STREAM-INF:BANDWIDTH=1000000,RESOLUTION=1024x576,CODECS="avc1.64001f,mp4a.40.2",AUDIO="audio-stereo-128"
video.m3u8?accessKey=video-token
`)
		case "/video.m3u8":
			fmt.Fprintf(w, `#EXTM3U
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="%s",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-MAP:URI="v_init.mp4"
#EXTINF:0.5,
v_seg.m4s
#EXT-X-ENDLIST
`, videoKeyURI)
		case "/audio.m3u8":
			fmt.Fprintf(w, `#EXTM3U
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="%s",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-MAP:URI="a_init.mp4"
#EXTINF:0.5,
a_seg.m4s
#EXT-X-ENDLIST
`, audioKeyURI)
		case "/v_init.mp4":
			if r.URL.Query().Get("accessKey") != "video-token" {
				http.Error(w, "missing video accessKey", http.StatusForbidden)
				return
			}
			_, _ = w.Write(video.init)
		case "/v_seg.m4s":
			if r.URL.Query().Get("accessKey") != "video-token" {
				http.Error(w, "missing video accessKey", http.StatusForbidden)
				return
			}
			_, _ = w.Write(video.media)
		case "/a_init.mp4":
			if r.URL.Query().Get("accessKey") != "audio-token" {
				http.Error(w, "missing audio accessKey", http.StatusForbidden)
				return
			}
			_, _ = w.Write(audio.init)
		case "/a_seg.m4s":
			if r.URL.Query().Get("accessKey") != "audio-token" {
				http.Error(w, "missing audio accessKey", http.StatusForbidden)
				return
			}
			_, _ = w.Write(audio.media)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := &fakeMusicVideoClient{
		hc: srv.Client(),
		manifest: ampapi.WebPlaybackVideo{
			HLSPlaylistURL: srv.URL + "/master.m3u8",
			KeyServerURL:   "https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense",
		},
		keys: map[string]musicVideoKeyMaterial{
			videoKeyURI: {key: videoKey, iv: videoIV},
			audioKeyURI: {key: audioKey, iv: audioIV},
		},
	}
	dst := File{Path: filepath.Join(t.TempDir(), "mv.m4v"), Overwrite: true}
	res, err := NativeMusicVideo(t.Context(), client, "12345", MusicVideoOptions{
		VideoQuality: "480p",
		CertDER:      []byte("cert"),
	}, dst)
	if err != nil {
		t.Fatalf("NativeMusicVideo: %v", err)
	}
	if res.Video.Resolution != "1024x576" || res.Audio.GroupID != "audio-stereo-128" {
		t.Fatalf("selection = %+v + %+v", res.Video, res.Audio)
	}
	if len(client.keyURIs) != 2 || res.Bytes <= 0 {
		t.Fatalf("keys=%v bytes=%d", client.keyURIs, res.Bytes)
	}
	raw, err := os.ReadFile(dst.Path)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := mp4ff.DecodeFile(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("decode muxed output: %v", err)
	}
	if decoded.Moov == nil || len(decoded.Moov.Traks) != 2 {
		t.Fatalf("moov = %+v, want 2 tracks", decoded.Moov)
	}
	if strings.Contains(string(raw), "sinf") || strings.Contains(string(raw), "senc") {
		t.Fatal("muxed output retained encryption boxes")
	}
	if !bytes.Contains(raw, video.plain) {
		t.Fatal("decrypted video plaintext not found in muxed output")
	}
	if !bytes.Contains(raw, audio.plain) {
		t.Fatal("decrypted audio plaintext not found in muxed output")
	}
}

func TestNativeMusicVideoBuiltInFairPlaySelects1080pOverMixedCPCAndStepsDown(t *testing.T) {
	videoKey := bytes.Repeat([]byte{0x11}, 16)
	videoIV := bytes.Repeat([]byte{0x22}, 16)
	audioKey := bytes.Repeat([]byte{0x33}, 16)
	audioIV := bytes.Repeat([]byte{0x44}, 16)
	video := makeEncryptedSyntheticTrack(t, true, videoKey, videoIV, bytes.Repeat([]byte{0xee}, 16))
	audio := makeEncryptedSyntheticTrack(t, false, audioKey, audioIV, bytes.Repeat([]byte{0xee}, 16))

	const (
		keyC1    = "skd://itunes.apple.com/P1/c1"
		keyC0    = "skd://itunes.apple.com/P1/c0"
		keyAudio = "skd://itunes.apple.com/P1/a1"
	)
	const cpc1080 = hls.FairPlayKeyFormat + ":Baseline/AppleBaseline," + hls.PlayReadyKeyFormat + ":SL2000," + hls.WidevineKeyFormat + ":WIDEVINE_HARDWARE"
	const cpc4K = hls.FairPlayKeyFormat + ":Main/AppleMain," + hls.PlayReadyKeyFormat + ":SL3000," + hls.WidevineKeyFormat + ":WIDEVINE_HARDWARE"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			fmt.Fprintf(w, `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-256",NAME="Stereo",DEFAULT=YES,URI="audio.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=18000000,RESOLUTION=3840x2160,CODECS="hvc1.2.4.L150.B0,mp4a.40.2",VIDEO-RANGE=PQ,HDCP-LEVEL=TYPE-1,ALLOWED-CPC="%s",AUDIO="audio-stereo-256"
v4k.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=6000000,RESOLUTION=1920x1080,CODECS="hvc1.2.20000000.L123.B0,mp4a.40.2",VIDEO-RANGE=SDR,HDCP-LEVEL=TYPE-0,ALLOWED-CPC="%s",AUDIO="audio-stereo-256"
v1080.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=1500000,RESOLUTION=864x486,CODECS="avc1.64001f,mp4a.40.2",VIDEO-RANGE=SDR,HDCP-LEVEL=NONE,ALLOWED-CPC="%s:Baseline/AppleBaseline",AUDIO="audio-stereo-256"
v480.m3u8
`, cpc4K, cpc1080, hls.FairPlayKeyFormat)
		case "/v1080.m3u8":
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"%s\",KEYFORMAT=\"%s\"\n#EXT-X-MAP:URI=\"v_init.mp4\"\n#EXTINF:0.5,\nv_seg.m4s\n#EXT-X-ENDLIST\n", keyC1, hls.FairPlayKeyFormat)
		case "/v480.m3u8":
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"%s\",KEYFORMAT=\"%s\"\n#EXT-X-MAP:URI=\"v_init.mp4\"\n#EXTINF:0.5,\nv_seg.m4s\n#EXT-X-ENDLIST\n", keyC0, hls.FairPlayKeyFormat)
		case "/audio.m3u8":
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"%s\",KEYFORMAT=\"%s\"\n#EXT-X-MAP:URI=\"a_init.mp4\"\n#EXTINF:0.5,\na_seg.m4s\n#EXT-X-ENDLIST\n", keyAudio, hls.FairPlayKeyFormat)
		case "/v_init.mp4":
			_, _ = w.Write(video.init)
		case "/v_seg.m4s":
			_, _ = w.Write(video.media)
		case "/a_init.mp4":
			_, _ = w.Write(audio.init)
		case "/a_seg.m4s":
			_, _ = w.Write(audio.media)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1) Default options (built-in FairPlay) must select 1080p HEVC even though
	// ALLOWED-CPC also lists WIDEVINE_HARDWARE, and must not dispatch Classic.
	cl := &fakeMusicVideoClient{
		hc:       srv.Client(),
		manifest: ampapi.WebPlaybackVideo{HLSPlaylistURL: srv.URL + "/master.m3u8"},
		keys: map[string]musicVideoKeyMaterial{
			keyC1:    {key: videoKey, iv: videoIV},
			keyC0:    {key: videoKey, iv: videoIV},
			keyAudio: {key: audioKey, iv: audioIV},
		},
	}
	res, err := NativeMusicVideo(t.Context(), cl, "1877321021", MusicVideoOptions{}, File{Path: filepath.Join(t.TempDir(), "1080.mp4"), Overwrite: true})
	if err != nil {
		t.Fatalf("NativeMusicVideo 1080p: %v", err)
	}
	if res.Video.Resolution != "1920x1080" || res.Source != "enhanced-hls" || res.Fallback || cl.classicCalls != 0 {
		t.Fatalf("got res=%+v classicCalls=%d", res, cl.classicCalls)
	}

	// 2) If 1080p key is rejected, step down within HLS to 480p before Classic.
	clStep := &fakeMusicVideoClient{
		hc:       srv.Client(),
		manifest: ampapi.WebPlaybackVideo{HLSPlaylistURL: srv.URL + "/master.m3u8"},
		keys: map[string]musicVideoKeyMaterial{
			keyC0:    {key: videoKey, iv: videoIV},
			keyAudio: {key: audioKey, iv: audioIV},
		},
		keyErrs: map[string]error{
			keyC1: ampapi.LicenseError{KeySystem: ampapi.KeySystemFairPlay, Status: -1021},
		},
	}
	res2, err := NativeMusicVideo(t.Context(), clStep, "1877321021", MusicVideoOptions{}, File{Path: filepath.Join(t.TempDir(), "step.mp4"), Overwrite: true})
	if err != nil {
		t.Fatalf("NativeMusicVideo step-down: %v", err)
	}
	if res2.Video.Resolution != "864x486" || res2.Source != "enhanced-hls" || res2.Fallback || clStep.classicCalls != 0 {
		t.Fatalf("step-down res=%+v classicCalls=%d", res2, clStep.classicCalls)
	}
}

func makeBox(boxType string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], boxType)
	copy(out[8:], payload)
	return out
}

func makeEncryptedClassicMP4(t *testing.T, key, iv, plainSample []byte) []byte {
	t.Helper()
	encSample := bytes.Clone(plainSample)
	if len(encSample) >= 48 {
		blk, err := aes.NewCipher(key)
		if err != nil {
			t.Fatal(err)
		}
		cipher.NewCBCEncrypter(blk, iv).CryptBlocks(encSample[16:48], encSample[16:48])
	}
	ftyp := makeBox("ftyp", []byte("M4V \x00\x00\x00\x00M4V mp42"))
	mdatStart := len(ftyp) + 8
	hdlrP := make([]byte, 16)
	copy(hdlrP[8:12], "vide")
	hdlr := makeBox("hdlr", hdlrP)
	sinf := makeBox("sinf", makeBox("frma", []byte("avc1")))
	entry := makeBox("drmi", append(make([]byte, 8), sinf...))
	stsdP := make([]byte, 8)
	binary.BigEndian.PutUint32(stsdP[4:8], 1)
	stsd := makeBox("stsd", append(stsdP, entry...))
	stszP := make([]byte, 16)
	binary.BigEndian.PutUint32(stszP[8:12], 1)
	binary.BigEndian.PutUint32(stszP[12:16], uint32(len(encSample)))
	stsz := makeBox("stsz", stszP)
	stscP := make([]byte, 20)
	binary.BigEndian.PutUint32(stscP[4:8], 1)
	binary.BigEndian.PutUint32(stscP[8:12], 1)
	binary.BigEndian.PutUint32(stscP[12:16], 1)
	binary.BigEndian.PutUint32(stscP[16:20], 1)
	stsc := makeBox("stsc", stscP)
	stcoP := make([]byte, 12)
	binary.BigEndian.PutUint32(stcoP[4:8], 1)
	binary.BigEndian.PutUint32(stcoP[8:12], uint32(mdatStart))
	stco := makeBox("stco", stcoP)
	stbl := makeBox("stbl", append(append(append(stsd, stsz...), stsc...), stco...))
	moov := makeBox("moov", makeBox("trak", makeBox("mdia", append(hdlr, makeBox("minf", stbl)...))))
	mdat := makeBox("mdat", encSample)
	return append(append(ftyp, mdat...), moov...)
}

func TestNativeMusicVideoFallsBackToClassicAndGuardsFatalErrors(t *testing.T) {
	classicKey := bytes.Repeat([]byte{0x11}, 16)
	classicIV := bytes.Repeat([]byte{0x22}, 16)
	classicPlain := append(bytes.Repeat([]byte("H"), 16), bytes.Repeat([]byte("V"), 64)...)
	classicBytes := makeEncryptedClassicMP4(t, classicKey, classicIV, classicPlain)
	var requestedFlavor string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/classic-1080.m4v":
			requestedFlavor = "1080p"
			_, _ = w.Write(classicBytes)
		case "/classic-720.m4v":
			requestedFlavor = "720p"
			_, _ = w.Write(classicBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	disp := amcore.NewClassicDispatch(amcore.ClassicDispatchConfig{
		Title: "Fallback MV",
		Assets: []classic.ClassicAsset{
			{Flavor: "1080p", URL: srv.URL + "/classic-1080.m4v", FileSize: int64(len(classicBytes)), Sinfs: []classic.SinfEntry{{ID: 1, Sinf2: []byte{1}}}},
			{Flavor: "720p", URL: srv.URL + "/classic-720.m4v", FileSize: int64(len(classicBytes)), Sinfs: []classic.SinfEntry{{ID: 2, Sinf2: []byte{2}}}},
		},
		DeriveKeys: func(classic.ClassicAsset, bool) (map[string]classic.TrackKey, error) {
			return map[string]classic.TrackKey{
				"video": {Key: classicKey, IV: classicIV},
			}, nil
		},
	})

	// 1) Non-fatal HLS failure falls back to Classic, honoring VideoQuality cap.
	cl := &fakeMusicVideoClient{
		hc:          srv.Client(),
		manifestErr: errors.New("webPlayback returned no HLS playlist"),
		classicDisp: disp,
	}
	dst := File{Path: filepath.Join(t.TempDir(), "fb.m4v"), Overwrite: true}
	res, err := NativeMusicVideo(t.Context(), cl, "1547282192", MusicVideoOptions{VideoQuality: "720p"}, dst)
	if err != nil {
		t.Fatalf("Classic fallback failed: %v", err)
	}
	if !res.Fallback || res.Source != "classic" || res.Title != "Fallback MV" || requestedFlavor != "720p" || cl.classicCalls != 1 {
		t.Fatalf("fallback res=%+v flavor=%q classicCalls=%d", res, requestedFlavor, cl.classicCalls)
	}
	gotClassic, err := os.ReadFile(dst.Path)
	if err != nil || !bytes.Contains(gotClassic, classicPlain) {
		t.Fatalf("decrypted Classic fallback missing expected plaintext (err=%v)", err)
	}

	// 2) DisableClassicFallback prevents Classic dispatch.
	clNoFB := &fakeMusicVideoClient{
		hc:          srv.Client(),
		manifestErr: errors.New("webPlayback returned no HLS playlist"),
		classicDisp: disp,
	}
	if _, err := NativeMusicVideo(t.Context(), clNoFB, "1547282192", MusicVideoOptions{DisableClassicFallback: true}, File{Path: filepath.Join(t.TempDir(), "nofb.mp4"), Overwrite: true}); err == nil || clNoFB.classicCalls != 0 {
		t.Fatalf("DisableClassicFallback: err=%v classicCalls=%d", err, clNoFB.classicCalls)
	}

	// 3) Fatal ErrSessionExpired and PlaybackError(2002) must abort immediately without Classic fallback.
	clExpired := &fakeMusicVideoClient{
		hc:          srv.Client(),
		manifestErr: amcore.ErrSessionExpired,
		classicDisp: disp,
	}
	if _, err := NativeMusicVideo(t.Context(), clExpired, "1547282192", MusicVideoOptions{}, File{Path: filepath.Join(t.TempDir(), "exp.mp4"), Overwrite: true}); !errors.Is(err, amcore.ErrSessionExpired) || clExpired.classicCalls != 0 {
		t.Fatalf("session expired: err=%v classicCalls=%d", err, clExpired.classicCalls)
	}

	clToken2002 := &fakeMusicVideoClient{
		hc:          srv.Client(),
		manifestErr: ampapi.PlaybackError{Endpoint: "webPlayback", FailureType: "2002"},
		classicDisp: disp,
	}
	if _, err := NativeMusicVideo(t.Context(), clToken2002, "1547282192", MusicVideoOptions{}, File{Path: filepath.Join(t.TempDir(), "tok2002.mp4"), Overwrite: true}); !ampapi.IsUserTokenRejected(err) || clToken2002.classicCalls != 0 {
		t.Fatalf("PlaybackError(2002): err=%v classicCalls=%d", err, clToken2002.classicCalls)
	}
}

type nativeHLSFirstMVClient struct {
	*classicReviewClient
	*fakeMusicVideoClient
}

func (c *nativeHLSFirstMVClient) HTTPClient() *http.Client {
	return c.fakeMusicVideoClient.HTTPClient()
}
func (c *nativeHLSFirstMVClient) CDNHeaders() map[string]string {
	return c.fakeMusicVideoClient.CDNHeaders()
}

func TestNativeMusicVideoPrefersHLSBeforeClassic(t *testing.T) {
	videoKey := bytes.Repeat([]byte{0x11}, 16)
	videoIV := bytes.Repeat([]byte{0x22}, 16)
	audioKey := bytes.Repeat([]byte{0x33}, 16)
	audioIV := bytes.Repeat([]byte{0x44}, 16)
	video := makeEncryptedSyntheticTrack(t, true, videoKey, videoIV, bytes.Repeat([]byte{0xee}, 16))
	audio := makeEncryptedSyntheticTrack(t, false, audioKey, audioIV, bytes.Repeat([]byte{0xee}, 16))
	classicBytes := makeEncryptedClassicMP4(t, videoKey, videoIV, append(bytes.Repeat([]byte("H"), 16), bytes.Repeat([]byte("V"), 64)...))

	const videoKeyURI = "skd://itunes.apple.com/P9/c1"
	const audioKeyURI = "skd://itunes.apple.com/P9/a1"
	classicFetched := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			fmt.Fprintf(w, `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-256",NAME="Stereo",DEFAULT=YES,URI="audio.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=6000000,RESOLUTION=1920x1080,CODECS="hvc1.2.20000000.L123.B0,mp4a.40.2",HDCP-LEVEL=TYPE-0,ALLOWED-CPC="%s:Baseline/AppleBaseline",AUDIO="audio-stereo-256"
video.m3u8
`, hls.FairPlayKeyFormat)
		case "/video.m3u8":
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"%s\",KEYFORMAT=\"%s\"\n#EXT-X-MAP:URI=\"v_init.mp4\"\n#EXTINF:0.5,\nv_seg.m4s\n#EXT-X-ENDLIST\n", videoKeyURI, hls.FairPlayKeyFormat)
		case "/audio.m3u8":
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"%s\",KEYFORMAT=\"%s\"\n#EXT-X-MAP:URI=\"a_init.mp4\"\n#EXTINF:0.5,\na_seg.m4s\n#EXT-X-ENDLIST\n", audioKeyURI, hls.FairPlayKeyFormat)
		case "/v_init.mp4":
			_, _ = w.Write(video.init)
		case "/v_seg.m4s":
			_, _ = w.Write(video.media)
		case "/a_init.mp4":
			_, _ = w.Write(audio.init)
		case "/a_seg.m4s":
			_, _ = w.Write(audio.media)
		case "/classic.m4v":
			classicFetched++
			_, _ = w.Write(classicBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	seed, _ := classic.NewClassicSeedContext(classic.SeedContextOptions{FallbackSeed: make([]byte, 384)})
	classicAsset := []classic.ClassicAsset{{
		Flavor:   "1080p",
		URL:      srv.URL + "/classic.m4v",
		FileSize: int64(len(classicBytes)),
		Sinfs:    []classic.SinfEntry{{ID: 1, Sinf2: []byte{1}}},
	}}
	cl := &nativeHLSFirstMVClient{
		classicReviewClient: &classicReviewClient{
			nativeTestClient: &nativeTestClient{Client: srv.Client()},
			seed:             seed,
			first:            &amcore.DispatchResult{Title: "MV Title", ClassicAssets: classicAsset},
		},
		fakeMusicVideoClient: &fakeMusicVideoClient{
			hc:       srv.Client(),
			manifest: ampapi.WebPlaybackVideo{HLSPlaylistURL: srv.URL + "/master.m3u8"},
			keys: map[string]musicVideoKeyMaterial{
				videoKeyURI: {key: videoKey, iv: videoIV},
				audioKeyURI: {key: audioKey, iv: audioIV},
			},
		},
	}

	res, err := native(t.Context(), cl, "1877321021", "alac", File{Path: filepath.Join(t.TempDir(), "mv.mp4"), Overwrite: true})
	if err != nil {
		t.Fatalf("native MV HLS-first: %v", err)
	}
	if res.Selection.ActualQuality != "enhanced-hls" || res.Selection.Codec != "hevc" || res.Title != "MV Title" || classicFetched != 0 {
		t.Fatalf("res=%+v classicFetched=%d", res, classicFetched)
	}
}

func TestNativeMusicVideoHLSBodyClearsClientTimeoutAndClassicErrDecrypt(t *testing.T) {
	t.Parallel()

	videoKey := bytes.Repeat([]byte{0x11}, 16)
	videoIV := bytes.Repeat([]byte{0x22}, 16)
	audioKey := bytes.Repeat([]byte{0x33}, 16)
	audioIV := bytes.Repeat([]byte{0x44}, 16)
	video := makeEncryptedSyntheticTrack(t, true, videoKey, videoIV, bytes.Repeat([]byte{0xee}, 16))
	audio := makeEncryptedSyntheticTrack(t, false, audioKey, audioIV, bytes.Repeat([]byte{0xee}, 16))

	const (
		videoKeyURI = "skd://itunes.apple.com/P7/c1"
		audioKeyURI = "skd://itunes.apple.com/P7/a1"
	)

	var slowPlaylist atomic.Bool
	var segDelayMS atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			if slowPlaylist.Load() {
				select {
				case <-time.After(300 * time.Millisecond):
				case <-r.Context().Done():
					return
				}
			}
			fmt.Fprintf(w, `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-256",NAME="Stereo",DEFAULT=YES,URI="audio.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=6000000,RESOLUTION=1920x1080,CODECS="hvc1.2.20000000.L123.B0,mp4a.40.2",HDCP-LEVEL=TYPE-0,ALLOWED-CPC="%s:Baseline/AppleBaseline",AUDIO="audio-stereo-256"
video.m3u8
`, hls.FairPlayKeyFormat)
		case "/video.m3u8":
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"%s\",KEYFORMAT=\"%s\"\n#EXT-X-MAP:URI=\"v_init.mp4\"\n#EXTINF:0.5,\nv_seg.m4s\n#EXT-X-ENDLIST\n", videoKeyURI, hls.FairPlayKeyFormat)
		case "/audio.m3u8":
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"%s\",KEYFORMAT=\"%s\"\n#EXT-X-MAP:URI=\"a_init.mp4\"\n#EXTINF:0.5,\na_seg.m4s\n#EXT-X-ENDLIST\n", audioKeyURI, hls.FairPlayKeyFormat)
		case "/v_init.mp4":
			_, _ = w.Write(video.init)
		case "/v_seg.m4s":
			w.WriteHeader(http.StatusOK)
			half := len(video.media) / 2
			_, _ = w.Write(video.media[:half])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if d := time.Duration(segDelayMS.Load()) * time.Millisecond; d > 0 {
				select {
				case <-time.After(d):
				case <-r.Context().Done():
					return
				}
			}
			_, _ = w.Write(video.media[half:])
		case "/a_init.mp4":
			_, _ = w.Write(audio.init)
		case "/a_seg.m4s":
			_, _ = w.Write(audio.media)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	hc := srv.Client()
	hc.Timeout = 80 * time.Millisecond

	cl := &fakeMusicVideoClient{
		hc:       hc,
		manifest: ampapi.WebPlaybackVideo{HLSPlaylistURL: srv.URL + "/master.m3u8"},
		keys: map[string]musicVideoKeyMaterial{
			videoKeyURI: {key: videoKey, iv: videoIV},
			audioKeyURI: {key: audioKey, iv: audioIV},
		},
	}

	// 1) Slow MV segment body (160ms > Client.Timeout 80ms) must SUCCEED.
	segDelayMS.Store(160)
	dst := File{Path: filepath.Join(t.TempDir(), "mv-slow.mp4"), Overwrite: true}
	if res, err := NativeMusicVideo(t.Context(), cl, "123", MusicVideoOptions{DisableClassicFallback: true}, dst); err != nil || res.Bytes == 0 {
		t.Fatalf("slow MV body failed despite Timeout=0: res=%+v err=%v", res, err)
	}

	// 2) Caller ctx deadline (50ms) still aborts slow MV body cleanly.
	segDelayMS.Store(400)
	ctxShort, cancelShort := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancelShort()
	if _, err := NativeMusicVideo(ctxShort, cl, "123", MusicVideoOptions{DisableClassicFallback: true}, File{Path: filepath.Join(t.TempDir(), "mv-ctx.mp4"), Overwrite: true}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("MV caller ctx deadline err = %v, want context.DeadlineExceeded", err)
	}

	// 3) Playlist fetch keeps bounded Client.Timeout (80ms).
	slowPlaylist.Store(true)
	segDelayMS.Store(0)
	if _, err := NativeMusicVideo(t.Context(), cl, "123", MusicVideoOptions{DisableClassicFallback: true}, File{Path: filepath.Join(t.TempDir(), "mv-pl.mp4"), Overwrite: true}); err == nil {
		t.Fatal("expected slow MV playlist fetch to hit Client.Timeout")
	}

	// 4) Classic fallback retries next flavor on classic.ErrDecrypt,
	//    and aborts immediately on non-decrypt file I/O error even when path contains "classic:".
	classicPlain := append(bytes.Repeat([]byte("H"), 16), bytes.Repeat([]byte("V"), 64)...)
	validMP4 := makeEncryptedClassicMP4(t, videoKey, videoIV, classicPlain)
	corruptMP4 := []byte("corrupt-classic-payload")

	var hits1080, hits720 atomic.Int32
	classicSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad-1080.m4v":
			hits1080.Add(1)
			_, _ = w.Write(corruptMP4)
		case "/good-720.m4v":
			hits720.Add(1)
			_, _ = w.Write(validMP4)
		default:
			http.NotFound(w, r)
		}
	}))
	defer classicSrv.Close()

	disp := amcore.NewClassicDispatch(amcore.ClassicDispatchConfig{
		Title: "ErrDecrypt MV",
		Assets: []classic.ClassicAsset{
			{Flavor: "1080p", URL: classicSrv.URL + "/bad-1080.m4v", FileSize: int64(len(corruptMP4)), Sinfs: []classic.SinfEntry{{ID: 1, Sinf2: []byte{1}}}},
			{Flavor: "720p", URL: classicSrv.URL + "/good-720.m4v", FileSize: int64(len(validMP4)), Sinfs: []classic.SinfEntry{{ID: 2, Sinf2: []byte{2}}}},
		},
		DeriveKeys: func(classic.ClassicAsset, bool) (map[string]classic.TrackKey, error) {
			return map[string]classic.TrackKey{"video": {Key: videoKey, IV: videoIV}}, nil
		},
	})
	clFallback := &fakeMusicVideoClient{
		hc:          classicSrv.Client(),
		manifestErr: errors.New("no hls"),
		classicDisp: disp,
	}

	// 1080p fails with classic.ErrDecrypt -> falls through to 720p and succeeds.
	fbPath := filepath.Join(t.TempDir(), "fb-decrypt.m4v")
	res, err := NativeMusicVideo(t.Context(), clFallback, "999", MusicVideoOptions{}, File{Path: fbPath})
	if err != nil || !res.Fallback || hits1080.Load() != 1 || hits720.Load() != 1 {
		t.Fatalf("ErrDecrypt fallback: res=%+v err=%v hits=(%d,%d)", res, err, hits1080.Load(), hits720.Load())
	}

	// File already exists at a path whose directory name contains "classic:" -> must NOT fall back to 720p!
	hits1080.Store(0)
	hits720.Store(0)
	dispTwoValid := amcore.NewClassicDispatch(amcore.ClassicDispatchConfig{
		Title: "Exist MV",
		Assets: []classic.ClassicAsset{
			{Flavor: "1080p", URL: classicSrv.URL + "/good-720.m4v", FileSize: int64(len(validMP4)), Sinfs: []classic.SinfEntry{{ID: 1, Sinf2: []byte{1}}}},
			{Flavor: "720p", URL: classicSrv.URL + "/bad-1080.m4v", FileSize: int64(len(corruptMP4)), Sinfs: []classic.SinfEntry{{ID: 2, Sinf2: []byte{2}}}},
		},
		DeriveKeys: func(classic.ClassicAsset, bool) (map[string]classic.TrackKey, error) {
			return map[string]classic.TrackKey{"video": {Key: videoKey, IV: videoIV}}, nil
		},
	})
	clExist := &fakeMusicVideoClient{
		hc:          classicSrv.Client(),
		manifestErr: errors.New("no hls"),
		classicDisp: dispTwoValid,
	}
	subDir := "classic:"
	if runtime.GOOS == "windows" {
		subDir = "classic-dir"
	}
	classicDir := filepath.Join(t.TempDir(), subDir)
	if err := os.MkdirAll(classicDir, 0o700); err != nil {
		t.Fatal(err)
	}
	existingFile := filepath.Join(classicDir, "out.m4v")
	if err := os.WriteFile(existingFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NativeMusicVideo(t.Context(), clExist, "999", MusicVideoOptions{}, File{Path: existingFile}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing file err = %v, want os.ErrExist", err)
	}
	if hits720.Load() != 1 || hits1080.Load() != 0 {
		t.Fatalf("file error must abort without trying fallback flavor: hits720=%d hits1080=%d", hits720.Load(), hits1080.Load())
	}
}
