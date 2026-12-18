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
