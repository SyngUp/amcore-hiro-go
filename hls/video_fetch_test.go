package hls

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFilterKeysForCodec(t *testing.T) {
	kC23 := "skd://itunes.apple.com/P123/s1/c23"
	kC22 := "skd://itunes.apple.com/P123/s1/c22"
	kC24 := "skd://itunes.apple.com/P123/s1/c24"
	kC6 := "skd://itunes.apple.com/P123/s1/c6"
	mixed := []string{PrefetchKey, kC22, kC23, kC24, kC6, kC23}
	origCopy := slices.Clone(mixed)

	cases := []struct {
		codec string
		keys  []string
		want  []string
	}{
		{"alac", mixed, []string{PrefetchKey, kC23}},
		{"aac", mixed, []string{PrefetchKey, kC22}},
		{"aac-lc", mixed, []string{PrefetchKey, kC22}},
		{"he", mixed, []string{PrefetchKey, kC22}},
		{"aac-he", mixed, []string{PrefetchKey, kC22}},
		{"he-aac", mixed, []string{PrefetchKey, kC22}},
		{"xhe", mixed, []string{PrefetchKey, kC22}},
		{"usac", mixed, []string{PrefetchKey, kC22}},
		{"ec3", mixed, []string{PrefetchKey, kC24}},
		{"ac3", mixed, []string{PrefetchKey, kC24}},
		{"atmos", mixed, []string{PrefetchKey, kC24}},
		{"binaural", mixed, []string{PrefetchKey, kC24}},
		{"downmix", mixed, []string{PrefetchKey, kC24}},
		{"aac-binaural", mixed, []string{PrefetchKey, kC24}},
		{"he-downmix", mixed, []string{PrefetchKey, kC24}},
		// Fallback to c6 when codec-specific suffix absent.
		{"alac", []string{PrefetchKey, kC22, kC6}, []string{PrefetchKey, kC6}},
		// Fallback to deduplicated original slice when neither primary nor c6 matches.
		{"alac", []string{PrefetchKey, "skd://itunes.apple.com/P123/s1/e1", "skd://itunes.apple.com/P123/s1/abc6", "skd://itunes.apple.com/P123/s1/e1"}, []string{PrefetchKey, "skd://itunes.apple.com/P123/s1/e1", "skd://itunes.apple.com/P123/s1/abc6"}},
		// Without PrefetchKey, preserves order and deduplicates.
		{"alac", []string{kC22, kC23, kC23}, []string{kC23}},
		// Unknown codec falls back to c6, then original.
		{"unknown", []string{PrefetchKey, kC22, kC6}, []string{PrefetchKey, kC6}},
		{"unknown", []string{kC22, kC24}, []string{kC22, kC24}},
		// Empty input.
		{"alac", nil, nil},
	}

	for _, tc := range cases {
		got := FilterKeysForCodec(tc.keys, tc.codec)
		if !slices.Equal(got, tc.want) {
			t.Errorf("FilterKeysForCodec(%v, %q) = %v, want %v", tc.keys, tc.codec, got, tc.want)
		}
	}
	if !slices.Equal(mixed, origCopy) {
		t.Fatal("FilterKeysForCodec mutated input slice")
	}
}

func TestSelectVideoVariant(t *testing.T) {
	variants := []VideoVariant{
		{URI: "", Width: 2160, Height: 2160, Codecs: "hvc1.2.4.L150", Bandwidth: 9_000_000}, // invalid empty URI
		{URI: "https://cdn/avc-480.m3u8", Width: 480, Height: 480, Codecs: "avc1.640028", Bandwidth: 1_000_000, FrameRate: 30},
		{URI: "https://cdn/avc-768.m3u8", Width: 768, Height: 768, Codecs: "avc1.640028", Bandwidth: 2_500_000, FrameRate: 30},
		{URI: "https://cdn/avc-1080-low.m3u8", Width: 1080, Height: 1080, Codecs: "avc1.640028", Bandwidth: 4_000_000, FrameRate: 30},
		{URI: "https://cdn/avc-1080-high.m3u8", Width: 1080, Height: 1080, Codecs: "avc3.640028", Bandwidth: 5_000_000, FrameRate: 60},
		{URI: "https://cdn/hevc-1080.m3u8", Width: 1080, Height: 1080, Codecs: "hvc1.2.4.L120", Bandwidth: 4_500_000, FrameRate: 30},
		{URI: "https://cdn/hevc-2160-30.m3u8", Width: 2160, Height: 2160, Codecs: "hev1.2.4.L150", Bandwidth: 8_000_000, FrameRate: 30},
		{URI: "https://cdn/hevc-2160-60.m3u8", Width: 2160, Height: 2160, Codecs: "hvc1.2.4.L150", Bandwidth: 8_000_000, FrameRate: 60},
	}

	got, ok := SelectVideoVariant(variants, VideoPreferHEVC)
	if !ok || got.URI != "https://cdn/hevc-2160-60.m3u8" {
		t.Fatalf("VideoPreferHEVC = (%v, %v), want hevc-2160-60", got.URI, ok)
	}

	// Prefer hvc1 over higher-resolution/bitrate hev1 for Apple QuickTime/Safari/iOS compatibility.
	hvc1VsHev1 := []VideoVariant{
		{URI: "https://cdn/hev1-2160.m3u8", Width: 2160, Height: 2160, Codecs: "hev1.2.4.L150", Bandwidth: 9_000_000, FrameRate: 60},
		{URI: "https://cdn/hvc1-1080.m3u8", Width: 1080, Height: 1080, Codecs: "hvc1.2.4.L120", Bandwidth: 4_000_000, FrameRate: 30},
	}
	got, ok = SelectVideoVariant(hvc1VsHev1, VideoPreferHEVC)
	if !ok || got.URI != "https://cdn/hvc1-1080.m3u8" {
		t.Fatalf("VideoPreferHEVC(hvc1 vs hev1) = (%v, %v), want hvc1-1080", got.URI, ok)
	}

	got, ok = SelectVideoVariant(variants, VideoPreferH264)
	if !ok || got.URI != "https://cdn/avc-1080-high.m3u8" {
		t.Fatalf("VideoPreferH264 = (%v, %v), want avc-1080-high", got.URI, ok)
	}

	got, ok = SelectVideoVariant(variants, VideoPreferBalanced)
	if !ok || got.URI != "https://cdn/avc-768.m3u8" {
		t.Fatalf("VideoPreferBalanced = (%v, %v), want avc-768", got.URI, ok)
	}

	// HEVC falls back to AVC when no HEVC stream exists.
	avcOnly := variants[1:5]
	got, ok = SelectVideoVariant(avcOnly, VideoPreferHEVC)
	if !ok || got.URI != "https://cdn/avc-1080-high.m3u8" {
		t.Fatalf("VideoPreferHEVC fallback = (%v, %v), want avc-1080-high", got.URI, ok)
	}

	// H264 / Balanced return false when only HEVC streams exist.
	hevcOnly := variants[5:]
	if _, ok := SelectVideoVariant(hevcOnly, VideoPreferH264); ok {
		t.Fatal("VideoPreferH264 should return false when no AVC exists")
	}
	if _, ok := SelectVideoVariant(hevcOnly, VideoPreferBalanced); ok {
		t.Fatal("VideoPreferBalanced should return false when no AVC exists")
	}
}

func TestDownloadVideoVariantRangeAndFallbacks(t *testing.T) {
	// Full underlying asset: 100 bytes where piece 1 is [0..19] and piece 2 is [50..79].
	asset := make([]byte, 100)
	for i := range asset {
		asset[i] = byte(i)
	}
	wantCombined := append(slices.Clone(asset[0:20]), asset[50:80]...)

	var sawUA, sawRange1, sawRange2 string
	mode := "206" // "206", "200", "bad206", "truncate206", "truncate200"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawUA = r.Header.Get("User-Agent")
		switch r.URL.Path {
		case "/master.m3u8":
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=3000000,RESOLUTION=1080x1080,CODECS=\"avc1.640028\"\nmedia.m3u8\n")
		case "/media.m3u8":
			_, _ = io.WriteString(w, strings.Join([]string{
				"#EXTM3U",
				`#EXT-X-MAP:URI="video.mp4",BYTERANGE="10@0"`,
				"#EXT-X-BYTERANGE:10@10",
				"video.mp4",
				"#EXT-X-BYTERANGE:30@50",
				"video.mp4",
				"#EXT-X-ENDLIST",
			}, "\n"))
		case "/video.mp4":
			rng := r.Header.Get("Range")
			if sawRange1 == "" {
				sawRange1 = rng
			} else {
				sawRange2 = rng
			}
			switch mode {
			case "206":
				if rng == "bytes=0-19" {
					w.Header().Set("Content-Range", "bytes 0-19/100")
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(asset[0:20])
					return
				}
				if rng == "bytes=50-79" {
					w.Header().Set("Content-Range", "bytes 50-79/100")
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(asset[50:80])
					return
				}
				http.Error(w, "unexpected range "+rng, http.StatusBadRequest)
			case "200":
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(asset)
			case "bad206":
				w.Header().Set("Content-Range", "bytes 0-18/100")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(asset[0:19])
			case "truncate206":
				w.Header().Set("Content-Range", "bytes 0-19/100")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(asset[0:10])
			case "truncate200":
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(asset[0:25]) // second piece at offset 50 truncates before offset
			}
		case "/full.m3u8":
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"full.mp4\"\n#EXT-X-ENDLIST\n")
		case "/full.mp4":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(asset)
		case "/big.m3u8":
			_, _ = io.WriteString(w, strings.Repeat("#", 256))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	opts := VideoDownloadOptions{
		HTTPClient: srv.Client(),
		Headers:    http.Header{"User-Agent": {"TestAgent/1.0"}},
	}

	// 1. FetchVideoMaster + SelectVideoVariant + DownloadVideoVariant (206).
	variants, err := FetchVideoMaster(context.Background(), srv.URL+"/master.m3u8", opts)
	if err != nil {
		t.Fatalf("FetchVideoMaster: %v", err)
	}
	v, ok := SelectVideoVariant(variants, VideoPreferH264)
	if !ok {
		t.Fatal("SelectVideoVariant failed")
	}
	var buf bytes.Buffer
	n, err := DownloadVideoVariant(context.Background(), v, &buf, opts)
	if err != nil {
		t.Fatalf("DownloadVideoVariant(206): %v", err)
	}
	if n != int64(len(wantCombined)) || !bytes.Equal(buf.Bytes(), wantCombined) {
		t.Fatalf("206 payload mismatch: n=%d got=%v want=%v", n, buf.Bytes(), wantCombined)
	}
	if sawUA != "TestAgent/1.0" || sawRange1 != "bytes=0-19" || sawRange2 != "bytes=50-79" {
		t.Fatalf("headers mismatch: ua=%q r1=%q r2=%q", sawUA, sawRange1, sawRange2)
	}

	// 2. Origin ignores Range and returns 200 OK -> offset skip + limit works!
	mode = "200"
	buf.Reset()
	n, err = DownloadVideoVariant(context.Background(), v, &buf, opts)
	if err != nil {
		t.Fatalf("DownloadVideoVariant(200 fallback): %v", err)
	}
	if n != int64(len(wantCombined)) || !bytes.Equal(buf.Bytes(), wantCombined) {
		t.Fatalf("200 fallback mismatch: n=%d got=%v want=%v", n, buf.Bytes(), wantCombined)
	}

	// 3. 206 with mismatched Content-Range fails strictly.
	mode = "bad206"
	buf.Reset()
	if _, err := DownloadVideoVariant(context.Background(), v, &buf, opts); err == nil {
		t.Fatal("expected error for mismatched 206 Content-Range")
	}

	// 4. Truncated 206 returns io.ErrUnexpectedEOF.
	mode = "truncate206"
	buf.Reset()
	if _, err := DownloadVideoVariant(context.Background(), v, &buf, opts); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated 206 err = %v, want io.ErrUnexpectedEOF", err)
	}

	// 5. Truncated 200 before offset returns io.ErrUnexpectedEOF.
	mode = "truncate200"
	buf.Reset()
	if _, err := DownloadVideoVariant(context.Background(), v, &buf, opts); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated 200 err = %v, want io.ErrUnexpectedEOF", err)
	}

	// 6. MaxPlaylistBytes enforced.
	smallPlOpts := opts
	smallPlOpts.MaxPlaylistBytes = 64
	if _, err := FetchVideoMedia(context.Background(), srv.URL+"/big.m3u8", smallPlOpts); !errors.Is(err, ErrVideoPlaylistTooLarge) {
		t.Fatalf("oversized playlist err = %v, want ErrVideoPlaylistTooLarge", err)
	}

	// 7. MaxFileBytes enforced on both ranged pieces and unbounded full files without over-writing w.
	mode = "206"
	smallFileOpts := opts
	smallFileOpts.MaxFileBytes = 40
	buf.Reset()
	if _, err := DownloadVideoVariant(context.Background(), v, &buf, smallFileOpts); !errors.Is(err, ErrVideoTooLarge) {
		t.Fatalf("ranged budget exceeded err = %v, want ErrVideoTooLarge", err)
	}
	buf.Reset()
	fullMedia, err := FetchVideoMedia(context.Background(), srv.URL+"/full.m3u8", opts)
	if err != nil {
		t.Fatalf("FetchVideoMedia full: %v", err)
	}
	if _, err := DownloadVideoMedia(context.Background(), fullMedia, &buf, smallFileOpts); !errors.Is(err, ErrVideoTooLarge) {
		t.Fatalf("full-file budget exceeded err = %v, want ErrVideoTooLarge", err)
	}
	if int64(buf.Len()) > smallFileOpts.MaxFileBytes {
		t.Fatalf("wrote %d bytes past MaxFileBytes %d", buf.Len(), smallFileOpts.MaxFileBytes)
	}
}

func TestDownloadVideoMediaStallTimeout(t *testing.T) {
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "partial")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(unblock)
		srv.Close()
	}()

	media := VideoMediaPlaylist{
		Pieces: []VideoPiece{{URI: srv.URL + "/stall.mp4", Length: -1}},
		Files:  []string{srv.URL + "/stall.mp4"},
	}
	var buf bytes.Buffer
	_, err := DownloadVideoMedia(context.Background(), media, &buf, VideoDownloadOptions{
		HTTPClient:   srv.Client(),
		StallTimeout: 60 * time.Millisecond,
	})
	if !errors.Is(err, ErrVideoStalled) {
		t.Fatalf("stalled transfer err = %v, want ErrVideoStalled", err)
	}
}
