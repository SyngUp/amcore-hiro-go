package hls

import (
	"encoding/base64"
	"testing"
)

func TestParseEncryptedMediaPlaylistMultiDRM(t *testing.T) {
	t.Parallel()
	prRaw := []byte("playready-pro-bytes")
	wvRaw := []byte("widevine-pssh-bytes")
	body := `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-TARGETDURATION:6
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/P0001/c2/e1",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="data:text/plain;charset=UTF-16;base64,` + base64.StdEncoding.EncodeToString(prRaw) + `",KEYFORMAT="com.microsoft.playready"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="data:text/plain;base64,` + base64.StdEncoding.EncodeToString(wvRaw) + `",KEYFORMAT="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"
#EXT-X-MAP:URI="init.mp4",BYTERANGE="1024@0"
#EXTINF:6.0,
#EXT-X-BYTERANGE:2048@1024
seg1.m4s
#EXT-X-ENDLIST
`
	pl, err := ParseEncryptedMediaPlaylist(body, "https://mvod.itunes.apple.com/a/b/video.m3u8")
	if err != nil {
		t.Fatalf("ParseEncryptedMediaPlaylist: %v", err)
	}
	if pl.InitURI != "https://mvod.itunes.apple.com/a/b/init.mp4" {
		t.Fatalf("InitURI = %q", pl.InitURI)
	}
	if len(pl.Segments) != 1 || !pl.EndList {
		t.Fatalf("segments=%d endList=%v", len(pl.Segments), pl.EndList)
	}
	prKey, ok := pl.KeyFor(PlayReadyKeyFormat)
	if !ok || string(prKey.InitData) != string(prRaw) {
		t.Fatalf("PlayReady key = %+v, ok=%v", prKey, ok)
	}
	wvKey, ok := pl.KeyFor(WidevineKeyFormat)
	if !ok || string(wvKey.InitData) != string(wvRaw) {
		t.Fatalf("Widevine key = %+v, ok=%v", wvKey, ok)
	}
	if _, ok := pl.KeyFor(FairPlayKeyFormat); !ok {
		t.Fatal("missing FairPlay key")
	}
}

func TestOrderMVVideoVariantsWide4KAndDynamicRange(t *testing.T) {
	t.Parallel()
	variants := []VideoVariant{
		{URI: "https://cdn/avc-1080.m3u8", Width: 1920, Height: 804, Codecs: "avc1.640028", Bandwidth: 8_000_000, VideoRange: "SDR"},
		{URI: "https://cdn/hevc-4k-dv.m3u8", Width: 3832, Height: 1608, Codecs: "dvh1.05.06", Bandwidth: 24_000_000, VideoRange: "PQ", AllowedCPC: "com.microsoft.playready:SL3000"},
		{URI: "https://cdn/hevc-4k-hdr.m3u8", Width: 3832, Height: 1608, Codecs: "hvc1.2.4.L150.B0", Bandwidth: 22_000_000, VideoRange: "PQ", AllowedCPC: "com.microsoft.playready:SL3000"},
		{URI: "https://cdn/hevc-4k-sdr.m3u8", Width: 3832, Height: 1608, Codecs: "hvc1.1.6.L150.B0", Bandwidth: 18_000_000, VideoRange: "SDR", AllowedCPC: "com.microsoft.playready:SL3000"},
	}

	got, err := OrderMVVideoVariants(variants, MVSelectOptions{
		Quality:              "2160p",
		Codec:                VideoCodecHEVC,
		DynamicRange:         VideoRangeHDR,
		Allow4K:              true,
		AllowPlayReadySL3000: true,
	})
	if err != nil {
		t.Fatalf("OrderMVVideoVariants HDR: %v", err)
	}
	if got[0].URI != "https://cdn/hevc-4k-hdr.m3u8" {
		t.Fatalf("expected 4K HDR10 first, got %q", got[0].URI)
	}
	if got[1].URI != "https://cdn/hevc-4k-sdr.m3u8" {
		t.Fatalf("expected 4K SDR second (before DV), got %q", got[1].URI)
	}

	gotDV, err := OrderMVVideoVariants(variants, MVSelectOptions{
		Quality:              "best",
		Codec:                VideoCodecHEVC,
		DynamicRange:         VideoRangeDV,
		Allow4K:              true,
		AllowPlayReadySL3000: true,
	})
	if err != nil || gotDV[0].URI != "https://cdn/hevc-4k-dv.m3u8" {
		t.Fatalf("expected 4K DV first, got %+v err=%v", gotDV, err)
	}

	gotNo4K, err := OrderMVVideoVariants(variants, MVSelectOptions{
		Quality:              "2160p",
		Codec:                VideoCodecHEVC,
		DynamicRange:         VideoRangeHDR,
		Allow4K:              false,
		AllowPlayReadySL3000: false,
	})
	if err != nil || gotNo4K[0].URI != "https://cdn/avc-1080.m3u8" {
		t.Fatalf("expected 1080p fallback without 4K cred, got %+v err=%v", gotNo4K, err)
	}
}

func TestSelectMVAudioRendition(t *testing.T) {
	t.Parallel()
	master := &MasterPlaylist{
		Media: []MediaRendition{
			{Type: "AUDIO", GroupID: "audio-stereo-256", URI: "https://cdn/aac.m3u8", Channels: "2", Default: true},
			{Type: "AUDIO", GroupID: "audio-ac3-384", URI: "https://cdn/ac3.m3u8", Channels: "6"},
			{Type: "AUDIO", GroupID: "audio-atmos-768", URI: "https://cdn/atmos.m3u8", Channels: "16/JOC"},
		},
	}
	v := VideoVariant{Audio: "audio-stereo-256"}
	if r, ok := SelectMVAudioRendition(master, v, VideoAudioAtmos); !ok || r.URI != "https://cdn/atmos.m3u8" {
		t.Fatalf("atmos = %+v ok=%v", r, ok)
	}
	if r, ok := SelectMVAudioRendition(master, v, VideoAudioAC3); !ok || r.URI != "https://cdn/ac3.m3u8" {
		t.Fatalf("ac3 = %+v ok=%v", r, ok)
	}
	if r, ok := SelectMVAudioRendition(master, v, VideoAudioAAC); !ok || r.URI != "https://cdn/aac.m3u8" {
		t.Fatalf("aac = %+v ok=%v", r, ok)
	}
	if _, ok := SelectMVAudioRendition(nil, v, VideoAudioAAC); ok {
		t.Fatal("expected false for nil master")
	}
}

func TestParseEncryptedMediaPlaylistEdgeCases(t *testing.T) {
	t.Parallel()
	prRaw := []byte("pr-init")
	wvRaw := []byte("wv-init")
	body := `#EXTM3U
#EXT-X-MEDIA-SEQUENCE:10
#EXT-X-KEY:METHOD=NONE
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="DATA:text/plain;charset=UTF-16;BASE64,` + base64.StdEncoding.EncodeToString(prRaw) + `"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="data:text/plain;base64,` + base64.StdEncoding.EncodeToString(wvRaw) + `"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="data:text/plain;base64,` + base64.StdEncoding.EncodeToString(wvRaw) + `"
#EXT-X-MAP:URI="video.mp4",BYTERANGE="512@0"
#EXTINF:4.0,
#EXT-X-BYTERANGE:1024
video.mp4
#EXTINF:4.0,
#EXT-X-BYTERANGE:2048
video.mp4
`
	pl, err := ParseEncryptedMediaPlaylist(body, "https://mvod.example/v/media.m3u8")
	if err != nil {
		t.Fatalf("ParseEncryptedMediaPlaylist: %v", err)
	}
	if len(pl.Keys) != 2 {
		t.Fatalf("Keys count = %d, want 2 (deduplicated): %+v", len(pl.Keys), pl.Keys)
	}
	if k, ok := pl.KeyFor(PlayReadyKeyFormat); !ok || string(k.InitData) != string(prRaw) {
		t.Fatalf("PlayReady inferred key = %+v ok=%v", k, ok)
	}
	if k, ok := pl.KeyFor(WidevineKeyFormat); !ok || string(k.InitData) != string(wvRaw) {
		t.Fatalf("Widevine inferred key = %+v ok=%v", k, ok)
	}
	if len(pl.Segments) != 2 || pl.Segments[0].MediaSequence != 10 || pl.Segments[1].MediaSequence != 11 {
		t.Fatalf("Segments = %+v", pl.Segments)
	}
	if pl.Segments[0].ByteRange == nil || pl.Segments[0].ByteRange.Offset != 512 || pl.Segments[1].ByteRange.Offset != 1536 {
		t.Fatalf("implicit byte ranges = %+v / %+v", pl.Segments[0].ByteRange, pl.Segments[1].ByteRange)
	}
	if _, err := ParseEncryptedMediaPlaylist("#EXTM3U\n", "https://mvod.example/empty.m3u8"); err != ErrNoSegments {
		t.Fatalf("empty playlist err = %v, want ErrNoSegments", err)
	}
}

func TestOrderMVVideoVariantsMixedCPC(t *testing.T) {
	t.Parallel()
	hd := VideoVariant{URI: "hd", Width: 1912, Height: 804, AllowedCPC: PlayReadyKeyFormat + ":SL2000," + WidevineKeyFormat + ":WIDEVINE_HARDWARE"}
	sd := VideoVariant{URI: "sd", Width: 862, Height: 362}
	got, err := OrderMVVideoVariants([]VideoVariant{sd, hd}, MVSelectOptions{AllowPlayReadySL3000: true})
	if err != nil || len(got) != 2 || got[0].URI != "hd" {
		t.Fatalf("Widevine hardware restriction hid PlayReady HD: %+v, %v", got, err)
	}
	for _, tc := range []struct {
		name   string
		cpc    string
		hdcp   string
		width  int
		height int
		opts   MVSelectOptions
		allow  bool
	}{
		{"standard PlayReady", hd.AllowedCPC, "TYPE-0", 1912, 804, MVSelectOptions{AllowPlayReadySL2000: true}, true},
		{"software Widevine 1080p TYPE-0", hd.AllowedCPC, "TYPE-0", 1912, 804, MVSelectOptions{AllowWidevineL3: true}, true},
		{"software Widevine 1080p TYPE-1", hd.AllowedCPC, "TYPE-1", 1912, 804, MVSelectOptions{AllowWidevineL3: true}, false},
		{"software Widevine 1080p SL3000", PlayReadyKeyFormat + ":SL3000," + WidevineKeyFormat + ":WIDEVINE_HARDWARE", "TYPE-0", 1912, 804, MVSelectOptions{AllowWidevineL3: true}, false},
		{"software Widevine 1440p hardware", WidevineKeyFormat + ":WIDEVINE_HARDWARE", "", 2560, 1440, MVSelectOptions{AllowWidevineL3: true}, false},
		{"software Widevine 4K hardware", WidevineKeyFormat + ":WIDEVINE_HARDWARE", "", 3840, 2160, MVSelectOptions{AllowWidevineL3: true, Allow4K: true}, false},
		{"hardware Widevine", hd.AllowedCPC, "TYPE-0", 1912, 804, MVSelectOptions{AllowWidevineL1: true}, true},
		{"multiple labels", WidevineKeyFormat + ":WIDEVINE_HARDWARE/WIDEVINE_SOFTWARE," + PlayReadyKeyFormat + ":SL3000", "TYPE-0", 1912, 804, MVSelectOptions{AllowWidevineL3: true}, true},
		{"unknown PlayReady label", PlayReadyKeyFormat + ":SL20000", "TYPE-0", 1912, 804, MVSelectOptions{AllowPlayReadySL2000: true}, false},
		{"unknown Widevine label", WidevineKeyFormat + ":WIDEVINE_UNKNOWN", "TYPE-0", 1912, 804, MVSelectOptions{AllowWidevineL3: true}, false},
		{"unlisted format", PlayReadyKeyFormat + ":SL3000", "TYPE-0", 1912, 804, MVSelectOptions{AllowWidevineL3: true}, true},
	} {
		v := hd
		v.AllowedCPC = tc.cpc
		v.HDCP = tc.hdcp
		v.Width = tc.width
		v.Height = tc.height
		got, err := OrderMVVideoVariants([]VideoVariant{sd, v}, tc.opts)
		if err != nil || (len(got) == 2) != tc.allow {
			t.Errorf("%s: got %+v, %v", tc.name, got, err)
		}
	}
	hd.HDCP = "TYPE-1"
	if hd.AllowsDRM(PlayReadyKeyFormat, false) {
		t.Error("ignored output protection requirement")
	}
	if hd.AllowsDRM(WidevineKeyFormat, false) {
		t.Error("Widevine L3 ignored HDCP TYPE-1 output protection requirement")
	}
}

func TestOrderMVVideoVariantsHardwareDRMAndPolicies(t *testing.T) {
	t.Parallel()
	variants := []VideoVariant{
		{URI: "https://cdn/avc3-720.m3u8", Width: 1280, Height: 720, Codecs: "avc3.64001F", Bandwidth: 4_000_000, VideoRange: "SDR"},
		{URI: "https://cdn/hevc-1080-sdr.m3u8", Width: 1920, Height: 1080, Codecs: "hvc1.1.6.L120.B0", Bandwidth: 9_000_000, VideoRange: "SDR"},
		{URI: "https://cdn/dvhe-4k-hdcp.m3u8", Width: 3840, Height: 2160, Codecs: "dvhe.05.06", Bandwidth: 24_000_000, VideoRange: "PQ", HDCP: "TYPE-1"},
		{URI: "https://cdn/hevc-4k-wv.m3u8", Width: 3840, Height: 2160, Codecs: "hvc1.2.4.L150.B0", Bandwidth: 20_000_000, VideoRange: "PQ", AllowedCPC: "urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed:widevine_hardware"},
	}

	if _, err := OrderMVVideoVariants(variants, MVSelectOptions{Quality: "8k"}); err == nil {
		t.Fatal("expected error for unknown quality tier")
	}

	// Widevine L1 allows both Widevine hardware CPC and generic HDCP TYPE-1 without CPC.
	gotWV, err := OrderMVVideoVariants(variants, MVSelectOptions{
		Quality:         "2160p",
		Codec:           VideoCodecHEVC,
		DynamicRange:    VideoRangeHDR,
		Allow4K:         true,
		AllowWidevineL1: true,
	})
	if err != nil || len(gotWV) != 4 || gotWV[0].URI != "https://cdn/hevc-4k-wv.m3u8" || gotWV[1].URI != "https://cdn/dvhe-4k-hdcp.m3u8" {
		t.Fatalf("Widevine L1 order = %+v, err=%v", gotWV, err)
	}

	// H.264 preference picks avc3 within tier; SDR preference ranks SDR ahead of HDR.
	gotAVC, err := OrderMVVideoVariants(variants, MVSelectOptions{
		Quality:      "720p",
		Codec:        VideoCodecH264,
		DynamicRange: VideoRangeSDR,
	})
	if err != nil || len(gotAVC) != 1 || gotAVC[0].URI != "https://cdn/avc3-720.m3u8" {
		t.Fatalf("720p H.264 order = %+v, err=%v", gotAVC, err)
	}
}

func TestOrderMVVideoVariantsEnforcesCapsStrictly(t *testing.T) {
	t.Parallel()
	only4K := []VideoVariant{
		{URI: "https://cdn/hevc-4k.m3u8", Width: 3832, Height: 1608, Codecs: "hvc1.1.6.L150.B0", Bandwidth: 18_000_000, VideoRange: "SDR"},
	}
	if got, err := OrderMVVideoVariants(only4K, MVSelectOptions{
		Quality: "best",
		Allow4K: false,
	}); err != ErrNoVariants || len(got) != 0 {
		t.Fatalf("Allow4K=false with 4K-only returned (%+v, %v), want (nil, ErrNoVariants)", got, err)
	}

	only1080 := []VideoVariant{
		{URI: "https://cdn/avc-1080.m3u8", Width: 1920, Height: 1080, Codecs: "avc1.640028", Bandwidth: 8_000_000, VideoRange: "SDR"},
	}
	if got, err := OrderMVVideoVariants(only1080, MVSelectOptions{
		Quality: "720p",
	}); err != ErrNoVariants || len(got) != 0 {
		t.Fatalf("Quality=720p with 1080p-only returned (%+v, %v), want (nil, ErrNoVariants)", got, err)
	}
}

func TestParseEncryptedMediaPlaylistPerSegmentKeyScope(t *testing.T) {
	t.Parallel()
	prRaw := []byte("playready-pro")
	wvRaw := []byte("widevine-pssh")
	prURI := "data:text/plain;charset=UTF-16;base64," + base64.StdEncoding.EncodeToString(prRaw)
	wvURI := "data:text/plain;base64," + base64.StdEncoding.EncodeToString(wvRaw)
	body := `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="` + prURI + `",IV=0x00000000000000000000000000000001,KEYFORMAT="com.microsoft.playready"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="` + wvURI + `",IV=0x00000000000000000000000000000011,KEYFORMAT="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"
#EXT-X-MAP:URI="init.mp4"
#EXTINF:6.0,
seg1.m4s
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="` + prURI + `",IV=0x00000000000000000000000000000002,KEYFORMAT="com.microsoft.playready"
#EXTINF:6.0,
seg2.m4s
#EXT-X-KEY:METHOD=NONE
#EXTINF:6.0,
seg3.m4s
`
	pl, err := ParseEncryptedMediaPlaylist(body, "https://mvod.example/v/media.m3u8")
	if err != nil {
		t.Fatalf("ParseEncryptedMediaPlaylist: %v", err)
	}
	if len(pl.Segments) != 3 {
		t.Fatalf("segments = %d, want 3", len(pl.Segments))
	}
	if len(pl.Keys) != 3 {
		t.Fatalf("playlist keys = %d, want 3 (same PlayReady URI with rotated IV must be retained): %+v", len(pl.Keys), pl.Keys)
	}
	if pl.Segments[0].KeyURI != prURI || pl.Segments[0].KeyIV != "0x00000000000000000000000000000001" || pl.Segments[0].KeyMethod != "SAMPLE-AES" {
		t.Fatalf("seg1 key = (%q, %q, %q)", pl.Segments[0].KeyURI, pl.Segments[0].KeyIV, pl.Segments[0].KeyMethod)
	}
	if k, ok := pl.Segments[0].KeyFor(PlayReadyKeyFormat); !ok || k.IV != "0x00000000000000000000000000000001" {
		t.Fatalf("seg1 PlayReady key = %+v ok=%v", k, ok)
	}
	if k, ok := pl.Segments[0].KeyFor(WidevineKeyFormat); !ok || k.IV != "0x00000000000000000000000000000011" {
		t.Fatalf("seg1 Widevine key = %+v ok=%v", k, ok)
	}
	if pl.Segments[1].KeyURI != prURI || pl.Segments[1].KeyIV != "0x00000000000000000000000000000002" {
		t.Fatalf("seg2 key = (%q, %q), want rotated IV", pl.Segments[1].KeyURI, pl.Segments[1].KeyIV)
	}
	if k, ok := pl.Segments[1].KeyFor(PlayReadyKeyFormat); !ok || k.IV != "0x00000000000000000000000000000002" {
		t.Fatalf("seg2 PlayReady key = %+v ok=%v", k, ok)
	}
	if k, ok := pl.Segments[1].KeyFor(WidevineKeyFormat); !ok || k.IV != "0x00000000000000000000000000000011" {
		t.Fatalf("seg2 Widevine key should remain active = %+v ok=%v", k, ok)
	}
	if pl.Segments[2].KeyURI != "" || pl.Segments[2].KeyIV != "" || pl.Segments[2].KeyMethod != "" || len(pl.Segments[2].DRMKeys) != 0 {
		t.Fatalf("seg3 after METHOD=NONE still has key = (%q, %q, %q, %+v)", pl.Segments[2].KeyURI, pl.Segments[2].KeyIV, pl.Segments[2].KeyMethod, pl.Segments[2].DRMKeys)
	}
	if _, ok := pl.Segments[2].KeyFor(PlayReadyKeyFormat); ok {
		t.Fatal("seg3 after METHOD=NONE must not have PlayReady key")
	}
	if _, ok := pl.Segments[2].KeyFor(WidevineKeyFormat); ok {
		t.Fatal("seg3 after METHOD=NONE must not have Widevine key")
	}
}

func TestSelectMVAudioRenditionGenericGroupIDsUseCodecsAndChannels(t *testing.T) {
	t.Parallel()
	master := &MasterPlaylist{
		Media: []MediaRendition{
			{Type: "AUDIO", GroupID: "audio-1", Name: "Surround", URI: "https://cdn/ac3.m3u8", Channels: "6", Default: true},
			{Type: "AUDIO", GroupID: "audio-2", Name: "Stereo", URI: "https://cdn/aac.m3u8", Channels: "2"},
			{Type: "AUDIO", GroupID: "audio-3", Name: "Spatial", URI: "https://cdn/atmos.m3u8", Channels: "16/JOC"},
		},
		Variants: []VideoVariant{
			{URI: "https://cdn/v1.m3u8", Width: 1920, Height: 1080, Codecs: "hvc1.1.6.L120.B0,ac-3", Audio: "audio-1"},
			{URI: "https://cdn/v2.m3u8", Width: 1920, Height: 1080, Codecs: "hvc1.1.6.L120.B0,mp4a.40.2", Audio: "audio-2"},
			{URI: "https://cdn/v3.m3u8", Width: 1920, Height: 1080, Codecs: "hvc1.1.6.L120.B0,ec-3", Audio: "audio-3"},
		},
	}

	// Even when the chosen video variant references audio-1 (ac-3), AAC policy must pick audio-2.
	if r, ok := SelectMVAudioRendition(master, master.Variants[0], VideoAudioAAC); !ok || r.URI != "https://cdn/aac.m3u8" {
		t.Fatalf("AAC policy with generic groups = %+v ok=%v, want aac.m3u8", r, ok)
	}
	// Even when the chosen video variant references audio-2 (mp4a), AC-3 policy must pick audio-1.
	if r, ok := SelectMVAudioRendition(master, master.Variants[1], VideoAudioAC3); !ok || r.URI != "https://cdn/ac3.m3u8" {
		t.Fatalf("AC3 policy with generic groups = %+v ok=%v, want ac3.m3u8", r, ok)
	}
	if r, ok := SelectMVAudioRendition(master, master.Variants[1], VideoAudioAtmos); !ok || r.URI != "https://cdn/atmos.m3u8" {
		t.Fatalf("Atmos policy with generic groups = %+v ok=%v, want atmos.m3u8", r, ok)
	}
}

func TestOrderMVVideoVariantsBuiltInFairPlay(t *testing.T) {
	t.Parallel()
	const (
		cpcBaseline = FairPlayKeyFormat + ":Baseline/AppleBaseline," + PlayReadyKeyFormat + ":SL2000," + WidevineKeyFormat + ":WIDEVINE_HARDWARE"
		cpcMain     = FairPlayKeyFormat + ":Main/AppleMain," + PlayReadyKeyFormat + ":SL3000," + WidevineKeyFormat + ":WIDEVINE_HARDWARE"
	)
	variants := []VideoVariant{
		{URI: "sd480", Width: 864, Height: 486, Codecs: "avc1.64001f", Bandwidth: 1_500_000, VideoRange: "SDR", HDCP: "NONE", AllowedCPC: FairPlayKeyFormat + ":Baseline/AppleBaseline"},
		{URI: "hd720", Width: 1280, Height: 720, Codecs: "avc1.64001f", Bandwidth: 3_000_000, VideoRange: "SDR", HDCP: "TYPE-0", AllowedCPC: cpcBaseline},
		{URI: "hd1080-avc", Width: 1920, Height: 1080, Codecs: "avc1.640028", Bandwidth: 6_000_000, VideoRange: "SDR", HDCP: "TYPE-0", AllowedCPC: cpcBaseline},
		{URI: "hd1080-hevc", Width: 1920, Height: 1080, Codecs: "hvc1.2.20000000.L123.B0", Bandwidth: 5_200_000, VideoRange: "PQ", HDCP: "TYPE-0", AllowedCPC: cpcBaseline},
		{URI: "qhd1440", Width: 2560, Height: 1440, Codecs: "hvc1.2.20000000.H150.B0", Bandwidth: 12_000_000, VideoRange: "SDR", HDCP: "TYPE-1", AllowedCPC: cpcMain},
		{URI: "uhd4k", Width: 3840, Height: 2160, Codecs: "hvc1.2.20000000.H150.B0", Bandwidth: 18_000_000, VideoRange: "PQ", HDCP: "TYPE-1", AllowedCPC: cpcMain},
	}

	// Built-in FairPlay unlocks up to 1080p HEVC/HDR (HDCP=TYPE-0, Baseline)
	// even when ALLOWED-CPC also lists WIDEVINE_HARDWARE, while excluding
	// 1440p/4K Main/TYPE-1 variants.
	got, err := OrderMVVideoVariants(variants, MVSelectOptions{
		Quality:       "best",
		Codec:         VideoCodecHEVC,
		DynamicRange:  VideoRangeHDR,
		AllowFairPlay: true,
	})
	if err != nil {
		t.Fatalf("OrderMVVideoVariants AllowFairPlay: %v", err)
	}
	if len(got) != 4 || got[0].URI != "hd1080-hevc" || got[1].URI != "hd1080-avc" {
		t.Fatalf("FairPlay variants = %+v", got)
	}
	for _, v := range got {
		if v.URI == "qhd1440" || v.URI == "uhd4k" {
			t.Fatalf("built-in FairPlay must not include hardware variant %q", v.URI)
		}
	}

	// Combining PlayReady SL3000 + built-in FairPlay admits 4K via SL3000 while
	// keeping 1080p/720p/480p available for either device.
	gotBoth, err := OrderMVVideoVariants(variants, MVSelectOptions{
		Quality:              "2160p",
		Codec:                VideoCodecHEVC,
		DynamicRange:         VideoRangeHDR,
		Allow4K:              true,
		AllowPlayReadySL3000: true,
		AllowFairPlay:        true,
	})
	if err != nil || len(gotBoth) != 6 || gotBoth[0].URI != "uhd4k" {
		t.Fatalf("SL3000+FairPlay = %+v, err=%v", gotBoth, err)
	}

	// Direct AllowsDRM checks for FairPlay CPC/HDCP matrix.
	for _, tc := range []struct {
		name     string
		v        VideoVariant
		hardware bool
		want     bool
	}{
		{"baseline TYPE-0 software", variants[3], false, true},
		{"main TYPE-1 software", variants[5], false, false},
		{"main TYPE-1 hardware", variants[5], true, true},
		{"main without HDCP software", VideoVariant{Width: 1920, Height: 1080, AllowedCPC: FairPlayKeyFormat + ":Main/AppleMain"}, false, false},
		{"unknown FairPlay label", VideoVariant{Width: 1920, Height: 1080, AllowedCPC: FairPlayKeyFormat + ":Unknown"}, false, false},
		{"unlisted CPC 1080p software", VideoVariant{Width: 1920, Height: 1080}, false, true},
		{"unlisted CPC SL3000 1080p software", VideoVariant{Width: 1920, Height: 1080, AllowedCPC: PlayReadyKeyFormat + ":SL3000"}, false, false},
		{"unlisted CPC 1440p software", VideoVariant{Width: 2560, Height: 1440}, false, false},
	} {
		if got := tc.v.AllowsDRM(FairPlayKeyFormat, tc.hardware); got != tc.want {
			t.Errorf("%s: AllowsDRM(FairPlay, %v) = %v, want %v", tc.name, tc.hardware, got, tc.want)
		}
	}
}

func TestOrderMVVideoVariantsStrictSDRAndRequireHEVC4K(t *testing.T) {
	t.Parallel()
	variants := []VideoVariant{
		{URI: "4k-avc", Width: 3840, Height: 2160, Codecs: "avc1.640033", VideoRange: "SDR", Bandwidth: 25_000_000, AllowedCPC: PlayReadyKeyFormat + ":SL3000"},
		{URI: "4k-hdr", Width: 3832, Height: 1608, Codecs: "hvc1.2.4.L150.B0", VideoRange: "PQ", Bandwidth: 20_000_000, AllowedCPC: PlayReadyKeyFormat + ":SL3000"},
		{URI: "4k-dv", Width: 3832, Height: 1608, Codecs: "dvh1.05.06", VideoRange: "PQ", Bandwidth: 22_000_000, AllowedCPC: PlayReadyKeyFormat + ":SL3000"},
		{URI: "1080-sdr-hevc", Width: 1920, Height: 1080, Codecs: "hvc1.1.6.L120.90", VideoRange: "SDR", Bandwidth: 8_000_000},
		{URI: "1080-sdr-avc", Width: 1920, Height: 1080, Codecs: "avc1.640028", VideoRange: "SDR", Bandwidth: 9_000_000},
	}

	// Strict SDR excludes HDR/DV and RequireHEVC4K excludes 4k-avc.
	gotSDR, err := OrderMVVideoVariants(variants, MVSelectOptions{
		Quality:              "best",
		Codec:                VideoCodecHEVC,
		DynamicRange:         VideoRangeSDR,
		Allow4K:              true,
		AllowPlayReadySL3000: true,
		StrictDynamicRange:   true,
		RequireHEVC4K:        true,
	})
	if err != nil {
		t.Fatalf("OrderMVVideoVariants(strict sdr): %v", err)
	}
	if len(gotSDR) != 2 || gotSDR[0].URI != "1080-sdr-hevc" || gotSDR[1].URI != "1080-sdr-avc" {
		t.Fatalf("strict SDR got %+v", gotSDR)
	}

	// Strict SDR on HDR-only list returns ErrNoVariants.
	hdrOnly := []VideoVariant{variants[1], variants[2]}
	if _, err := OrderMVVideoVariants(hdrOnly, MVSelectOptions{
		Quality:              "best",
		DynamicRange:         VideoRangeSDR,
		Allow4K:              true,
		AllowPlayReadySL3000: true,
		StrictDynamicRange:   true,
	}); err != ErrNoVariants {
		t.Fatalf("strict SDR on HDR-only err = %v, want ErrNoVariants", err)
	}

	// RequireHEVC4K prefers HEVC 4K even if caller passed VideoCodecH264.
	got4K, err := OrderMVVideoVariants(variants, MVSelectOptions{
		Quality:              "2160p",
		Codec:                VideoCodecH264,
		DynamicRange:         VideoRangeHDR,
		Allow4K:              true,
		AllowPlayReadySL3000: true,
		RequireHEVC4K:        true,
	})
	if err != nil {
		t.Fatalf("OrderMVVideoVariants(RequireHEVC4K): %v", err)
	}
	if got4K[0].URI != "4k-hdr" {
		t.Fatalf("RequireHEVC4K top = %q, want 4k-hdr", got4K[0].URI)
	}
	for _, v := range got4K {
		if v.URI == "4k-avc" {
			t.Fatal("RequireHEVC4K must exclude non-HEVC 4K variant")
		}
	}

	// VideoQualityTier helper.
	if got := VideoQualityTier(3832, 1608); got != "2160p" {
		t.Fatalf("VideoQualityTier(3832, 1608) = %q, want 2160p", got)
	}
	if got := (VideoVariant{Width: 640, Height: 480}).QualityTier(); got != "480p" {
		t.Fatalf("QualityTier(640x480) = %q, want 480p", got)
	}
	if got := VideoQualityTier(320, 180); got != "sd" {
		t.Fatalf("VideoQualityTier(320, 180) = %q, want sd", got)
	}
}

func TestEncryptedMediaPlaylistContiguousSingleFileAndContinuity(t *testing.T) {
	t.Parallel()
	const plURL = "https://mvod.itunes.apple.com/mv/v.m3u8?accessKey=tok123"
	body := `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-MAP:URI="track.mp4",BYTERANGE="1000@0"
#EXTINF:6.0,
#EXT-X-BYTERANGE:4000@1000
track.mp4
#EXTINF:6.0,
#EXT-X-BYTERANGE:5000@5000
track.mp4
#EXT-X-ENDLIST
`
	pl, err := ParseEncryptedMediaPlaylist(body, plURL)
	if err != nil {
		t.Fatalf("ParseEncryptedMediaPlaylist: %v", err)
	}
	if !pl.IsContinuous() {
		t.Fatal("expected continuous playlist")
	}
	if est := pl.EstimatedBytes(); est != 10000 {
		t.Fatalf("EstimatedBytes = %d, want 10000", est)
	}
	spec, ok := pl.ContiguousSingleFile(plURL, 5000)
	if !ok {
		t.Fatal("expected ContiguousSingleFile ok=true")
	}
	if spec.URL != "https://mvod.itunes.apple.com/mv/track.mp4?accessKey=tok123" || spec.InitLen != 1000 || spec.TotalSize != 10000 {
		t.Fatalf("unexpected spec = %+v", spec)
	}
	// Below minByteRangeTotal returns false.
	if _, ok := pl.ContiguousSingleFile(plURL, 20000); ok {
		t.Fatal("expected ok=false when below minByteRangeTotal")
	}

	// Gap in byte ranges returns false.
	gapped := pl
	gapped.Segments = append([]Segment(nil), pl.Segments...)
	br := *gapped.Segments[1].ByteRange
	br.Offset = 6000
	gapped.Segments[1].ByteRange = &br
	if _, ok := gapped.ContiguousSingleFile(plURL, 0); ok {
		t.Fatal("gapped byte ranges must not be treated as contiguous single file")
	}

	// Discontinuity marks IsContinuous() == false.
	disc := pl
	disc.Segments = append([]Segment(nil), pl.Segments...)
	disc.Segments[1].Discontinuity = true
	if disc.IsContinuous() {
		t.Fatal("discontinuous playlist must report IsContinuous=false")
	}
	if _, ok := disc.ContiguousSingleFile(plURL, 0); ok {
		t.Fatal("discontinuous playlist must not match ContiguousSingleFile")
	}

	// Dropping BYTERANGE on a subsequent EXT-X-MAP with the same URI must report IsContinuous=false.
	droppedRangeBody := `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-MAP:URI="track.mp4",BYTERANGE="1000@0"
#EXTINF:6.0,
#EXT-X-BYTERANGE:4000@1000
track.mp4
#EXT-X-MAP:URI="track.mp4"
#EXTINF:6.0,
seg2.m4s
#EXT-X-ENDLIST
`
	droppedPL, err := ParseEncryptedMediaPlaylist(droppedRangeBody, plURL)
	if err != nil {
		t.Fatalf("ParseEncryptedMediaPlaylist(dropped map range): %v", err)
	}
	if droppedPL.IsContinuous() {
		t.Fatal("EXT-X-MAP dropping BYTERANGE on same URI must report IsContinuous=false")
	}

	// Introducing EXT-X-MAP mid-playlist (after segment 0 had no MAP) must report IsContinuous=false.
	midMapBody := `#EXTM3U
#EXT-X-VERSION:7
#EXTINF:6.0,
seg0.m4s
#EXT-X-MAP:URI="init.mp4"
#EXTINF:6.0,
seg1.m4s
#EXT-X-ENDLIST
`
	midMapPL, err := ParseEncryptedMediaPlaylist(midMapBody, plURL)
	if err != nil {
		t.Fatalf("ParseEncryptedMediaPlaylist(mid map): %v", err)
	}
	if midMapPL.IsContinuous() {
		t.Fatal("introducing EXT-X-MAP mid-playlist must report IsContinuous=false")
	}

	// Single segment with non-nil zero-length BYTERANGE (0@120) must NOT match ContiguousSingleFile.
	zeroRangeBody := `#EXTM3U
#EXT-X-VERSION:7
#EXTINF:6.0,
#EXT-X-BYTERANGE:0@120
seg0.m4s
#EXT-X-ENDLIST
`
	zeroRangePL, err := ParseEncryptedMediaPlaylist(zeroRangeBody, plURL)
	if err != nil {
		t.Fatalf("ParseEncryptedMediaPlaylist(zero range): %v", err)
	}
	if _, ok := zeroRangePL.ContiguousSingleFile(plURL, 0); ok {
		t.Fatal("non-nil zero-length BYTERANGE must not match ContiguousSingleFile")
	}
}
