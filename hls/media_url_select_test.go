package hls

import "testing"

func TestResolveMediaURLPreservesBaseQuery(t *testing.T) {
	t.Parallel()
	base := "https://mvod.example/a/video.m3u8?accessKey=token&expires=99"
	if got := ResolveMediaURL(base, "seg.m4s"); got != "https://mvod.example/a/seg.m4s?accessKey=token&expires=99" {
		t.Fatalf("relative media URL = %q", got)
	}
	if got := ResolveMediaURL(base, "seg.m4s?own=1"); got != "https://mvod.example/a/seg.m4s?own=1" {
		t.Fatalf("own query = %q", got)
	}
	if got := ResolveMediaURL(base, "https://cdn.example/abs.m4s"); got != "https://cdn.example/abs.m4s" {
		t.Fatalf("absolute = %q", got)
	}
	if got := ResolveMediaURL(base, "//cdn.other/seg.m4s"); got != "https://cdn.other/seg.m4s" {
		t.Fatalf("network-path ref leaked base query = %q", got)
	}
	if got := ResolveMediaURL(base, "seg.m4s?"); got != "https://mvod.example/a/seg.m4s?" {
		t.Fatalf("explicit empty query inherited base query = %q", got)
	}
	body := `#EXTM3U
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://k/1",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-MAP:URI="init.mp4"
#EXTINF:1.0,
seg.m4s
#EXT-X-ENDLIST
`
	pl, err := ParseEncryptedMediaPlaylist(body, base)
	if err != nil {
		t.Fatal(err)
	}
	if pl.InitURI != "https://mvod.example/a/init.mp4?accessKey=token&expires=99" ||
		len(pl.Segments) != 1 || pl.Segments[0].URI != "https://mvod.example/a/seg.m4s?accessKey=token&expires=99" {
		t.Fatalf("parsed playlist URIs: init=%q segments=%+v", pl.InitURI, pl.Segments)
	}
}

func TestSelectVideoSDTierPrefersSmallestAVC(t *testing.T) {
	t.Parallel()
	variants := []VideoVariant{
		{URI: "h270", Width: 480, Height: 270, Codecs: "hvc1", Bandwidth: 900},
		{URI: "a270", Width: 480, Height: 270, Codecs: "avc1", Bandwidth: 500},
		{URI: "a576", Width: 1024, Height: 576, Codecs: "avc1", Bandwidth: 1500},
		{URI: "a400", Width: 720, Height: 400, Codecs: "avc1", Bandwidth: 700},
	}
	got, err := SelectVideoByQuality(variants, "sd", true)
	if err != nil || got.URI != "a270" {
		t.Fatalf("sd = %+v, %v; want a270", got, err)
	}
	got, err = SelectVideoByQuality(variants, "480p", true)
	if err != nil || got.URI != "a576" {
		t.Fatalf("480p = %+v, %v; want a576", got, err)
	}
	onlyHD := []VideoVariant{{URI: "hd", Width: 1920, Height: 1080, Codecs: "avc1"}}
	if _, err := SelectVideoByQuality(onlyHD, "sd", true); err == nil {
		t.Fatal("expected sd to fail when only >480p variants exist")
	}
}
