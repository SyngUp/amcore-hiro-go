package hls

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
)

func FuzzParseMasterPlaylist(f *testing.F) {
	f.Add("")
	f.Add("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio-alac-stereo-96000-24\",NAME=\"Lossless\",SAMPLE-RATE=96000,BIT-DEPTH=24,CHANNELS=\"2\"\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=3500000,AVERAGE-BANDWIDTH=3200000,CODECS=\"alac\",AUDIO=\"audio-alac-stereo-96000-24\"\n" +
		"alac96.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=265000,CODECS=\"mp4a.40.2\",AUDIO=\"audio-stereo-256\"\n" +
		"aac256.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=768000,CODECS=\"ec-3\",AUDIO=\"audio-atmos-2768\"\n" +
		"atmos.m3u8\n")
	f.Add("#EXTM3U\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio-aac-256\",NAME=\"English\",LANGUAGE=\"en\",DEFAULT=YES,AUTOSELECT=YES,CHANNELS=\"2\",URI=\"a.m3u8\"\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio-atmos-768\",NAME=\"Atmos\",CHANNELS=\"16/JOC\",URI=\"atmos.m3u8\"\n" +
		"#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",NAME=\"English\",LANGUAGE=\"en\",URI=\"en.m3u8\"\n" +
		"#EXT-X-MEDIA:TYPE=CLOSED-CAPTIONS,GROUP-ID=\"cc\",NAME=\"CC1\",INSTREAM-ID=\"CC1\"\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=18000000,RESOLUTION=3840x2160,FRAME-RATE=23.976,CODECS=\"dvh1.05.06,mp4a.40.2\",VIDEO-RANGE=PQ,HDCP-LEVEL=TYPE-1,ALLOWED-CPC=\"com.microsoft.playready:SL3000,urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed:WIDEVINE_HARDWARE\",AUDIO=\"audio-aac-256\",SUBTITLES=\"subs\",CLOSED-CAPTIONS=\"cc\"\n" +
		"4k_dv.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=6000000,RESOLUTION=1920x1080,FRAME-RATE=29.97,CODECS=\"avc1.640028,mp4a.40.2\",VIDEO-RANGE=SDR,HDCP-LEVEL=TYPE-0,AUDIO=\"audio-aac-256\"\n" +
		"1080p.m3u8\n")
	f.Add("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=-2147483648,RESOLUTION=-1920x-1080,FRAME-RATE=NaN,CODECS=\"avc1\"\na.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=2147483647,RESOLUTION=1920x1080,FRAME-RATE=NaN,CODECS=\"avc1\"\nb.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=100,RESOLUTION=1920x1080,FRAME-RATE=+Inf,CODECS=\"avc1\"\nc.m3u8\n")
	f.Add("#EXT-X-STREAM-INF:KEY=\"unterminated,quote=1,A=B")

	const baseURL = "https://cdn.example.com/hls/master.m3u8?accessKey=secret"

	f.Fuzz(func(t *testing.T, body string) {
		_ = IsMasterPlaylist(body)
		_ = ParseAttrs(body)
		if sr, bd, ok := ParseALACAudioGroup(body); ok {
			if sr < 8000 || sr > 384000 {
				t.Fatalf("ParseALACAudioGroup(%q) sampleRate=%d out of range", body, sr)
			}
			if bd != 16 && bd != 20 && bd != 24 && bd != 32 {
				t.Fatalf("ParseALACAudioGroup(%q) bitDepth=%d invalid", body, bd)
			}
			if _, err := ValidateAudioGroupName(body); err != nil {
				t.Fatalf("ValidateAudioGroupName rejected valid ALAC group %q: %v", body, err)
			}
		} else {
			_, _ = ValidateAudioGroupName(body)
		}

		audioVars := ParseAudioMaster(body, baseURL)
		for _, codec := range []string{CodecALAC, CodecAAC, CodecHE, CodecXHE, CodecEC3, CodecAC3, CodecAACBinaural} {
			opts := SelectOptions{MaxSampleRate: 48000, MaxBitDepth: 24, MaxBitRate: 2_000_000}
			if v, err := SelectAudioVariant(audioVars, codec, opts); err == nil {
				if codec == CodecALAC {
					if v.SampleRate > opts.MaxSampleRate || v.BitDepth > opts.MaxBitDepth {
						t.Fatalf("SelectAudioVariant(%s) violated caps: sr=%d bd=%d", codec, v.SampleRate, v.BitDepth)
					}
				}
				if rate := v.BitRate(); rate <= 0 || rate > opts.MaxBitRate {
					t.Fatalf("SelectAudioVariant(%s) violated MaxBitRate: rate=%d > %d", codec, rate, opts.MaxBitRate)
				}
			}
		}
		_ = MasterSatisfiesALAC(audioVars, 48000, 24)
		_ = MasterSatisfiesALAC(audioVars, 0, 0)

		mp, err := ParseMasterPlaylist(body, baseURL)
		if err != nil {
			return
		}
		for i, v := range mp.Variants {
			if math.IsNaN(v.FrameRate) || math.IsInf(v.FrameRate, 0) || v.FrameRate < 0 {
				t.Fatalf("variant[%d] invalid FrameRate=%v", i, v.FrameRate)
			}
			if v.Width < 0 || v.Height < 0 {
				t.Fatalf("variant[%d] negative dimensions %dx%d", i, v.Width, v.Height)
			}
		}
		for _, q := range []string{"best", "4k", "1080p", "720p", "480p", "sd"} {
			_, _ = mp.SelectVideo(q, true)
			_, _ = mp.SelectVideo(q, false)
			opts := MVSelectOptions{
				Quality:              q,
				Allow4K:              true,
				AllowFairPlay:        true,
				AllowPlayReadySL3000: true,
				AllowWidevineL1:      true,
			}
			ord1, err1 := OrderMVVideoVariants(mp.Variants, opts)
			ord2, err2 := OrderMVVideoVariants(mp.Variants, opts)
			if (err1 == nil) != (err2 == nil) || !slices.Equal(ord1, ord2) {
				t.Fatalf("OrderMVVideoVariants(%s) non-deterministic", q)
			}
			for _, v := range ord1 {
				if !v.IsVideo() || v.URI == "" {
					t.Fatalf("OrderMVVideoVariants(%s) returned invalid variant %+v", q, v)
				}
				_, _ = SelectMVAudioRendition(mp, v, VideoAudioAtmos)
				_, _ = SelectMVAudioRendition(mp, v, VideoAudioAAC)
				_, _ = mp.SelectAudioFor(v)
			}
		}
		_, _ = PickVideoByShortSide(mp.Variants, 720)
		_, _ = PickVideoByBounds(mp.Variants, 1280, 720, 1920, 1080)
		_, _ = mp.ByQuality("auto", 96000)
	})
}

func FuzzParseMediaPlaylists(f *testing.F) {
	f.Add("")
	f.Add("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:10\n#EXT-X-MEDIA-SEQUENCE:0\n" +
		"#EXT-X-MAP:URI=\"track.mp4\",BYTERANGE=\"1024@0\"\n" +
		"#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"skd://itunes.apple.com/P123/s1/c23\",KEYFORMAT=\"com.apple.streamingkeydelivery\"\n" +
		"#EXT-X-KEY:METHOD=SAMPLE-AES-CTR,URI=\"data:text/plain;base64,AQIDBA==\",KEYFORMAT=\"urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed\"\n" +
		"#EXTINF:6.0,\n#EXT-X-BYTERANGE:4096@1024\ntrack.mp4\n" +
		"#EXTINF:6.0,\n#EXT-X-BYTERANGE:4096\ntrack.mp4\n" +
		"#EXT-X-KEY:METHOD=NONE\n" +
		"#EXTINF:4.5,\n#EXT-X-BYTERANGE:2048\ntrack.mp4\n#EXT-X-ENDLIST\n")
	f.Add("#EXTM3U\n#EXT-X-MAP:URI=\"cover.mp4\",BYTERANGE=\"512@0\"\n" +
		"#EXTINF:2.0,\n#EXT-X-BYTERANGE:1024@512\ncover.mp4\n" +
		"#EXTINF:2.0,\n#EXT-X-BYTERANGE:1024\ncover.mp4\n#EXT-X-ENDLIST\n")
	f.Add("#EXTM3U\n#EXT-X-MAP:URI=\"a.mp4\",BYTERANGE=\"9223372036854775807@9223372036854775807\"\n" +
		"#EXTINF:1e308,\n#EXT-X-BYTERANGE:9223372036854775807\na.mp4\n" +
		"#EXTINF:1e308,\n#EXT-X-BYTERANGE:9223372036854775807\na.mp4\n")

	const baseURL = "https://cdn.example.com/hls/media.m3u8?accessKey=tok"

	f.Fuzz(func(t *testing.T, body string) {
		if br, err := ParseByteRange(body); err == nil {
			if br.Length < 0 || br.Offset < 0 {
				t.Fatalf("ParseByteRange(%q) returned negative range %+v", body, br)
			}
			if br.Offset > math.MaxInt64-br.Length {
				t.Fatalf("ParseByteRange(%q) returned overflowing range %+v", body, br)
			}
		}

		if pl, err := ParseMediaPlaylist(body, baseURL); err == nil {
			if len(pl.Keys) == 0 || pl.Keys[0] != PrefetchKey {
				t.Fatalf("ParseMediaPlaylist Keys missing PrefetchKey: %v", pl.Keys)
			}
			if math.IsNaN(pl.Duration) || math.IsInf(pl.Duration, 0) || pl.Duration < 0 {
				t.Fatalf("ParseMediaPlaylist invalid Duration=%v", pl.Duration)
			}
			if math.IsNaN(pl.TargetDuration) || math.IsInf(pl.TargetDuration, 0) || pl.TargetDuration < 0 {
				t.Fatalf("ParseMediaPlaylist invalid TargetDuration=%v", pl.TargetDuration)
			}
			if pl.HeadLen < 0 {
				t.Fatalf("ParseMediaPlaylist negative HeadLen=%d", pl.HeadLen)
			}
			for i, seg := range pl.Segments {
				if seg.MediaSequence < 0 {
					t.Fatalf("ParseMediaPlaylist seg[%d] negative MediaSequence=%d", i, seg.MediaSequence)
				}
				if seg.ByteRange != nil {
					if seg.ByteRange.Length < 0 || seg.ByteRange.Offset < 0 || seg.ByteRange.Offset > math.MaxInt64-seg.ByteRange.Length {
						t.Fatalf("ParseMediaPlaylist seg[%d] invalid ByteRange %+v", i, *seg.ByteRange)
					}
				}
			}
			_ = FilterKeysForCodec(pl.Keys, CodecALAC)
			_ = FilterKeysForCodec(pl.Keys, CodecAAC)
			_ = FilterKeysForCodec(pl.Keys, CodecEC3)
		}

		if epl, err := ParseEncryptedMediaPlaylist(body, baseURL); err == nil {
			if math.IsNaN(epl.Duration) || math.IsInf(epl.Duration, 0) || epl.Duration < 0 {
				t.Fatalf("ParseEncryptedMediaPlaylist invalid Duration=%v", epl.Duration)
			}
			for i, seg := range epl.Segments {
				if seg.MediaSequence < 0 {
					t.Fatalf("ParseEncryptedMediaPlaylist seg[%d] negative MediaSequence=%d", i, seg.MediaSequence)
				}
				if seg.ByteRange != nil {
					if seg.ByteRange.Length < 0 || seg.ByteRange.Offset < 0 || seg.ByteRange.Offset > math.MaxInt64-seg.ByteRange.Length {
						t.Fatalf("ParseEncryptedMediaPlaylist seg[%d] invalid ByteRange %+v", i, *seg.ByteRange)
					}
				}
			}
			if est := epl.EstimatedBytes(); est < 0 {
				t.Fatalf("EstimatedBytes() returned negative %d", est)
			}
			if spec, ok := epl.ContiguousSingleFile(baseURL, 0); ok {
				if spec.InitLen < 0 || spec.TotalSize < spec.InitLen {
					t.Fatalf("ContiguousSingleFile invalid spec %+v", spec)
				}
			}
			_ = epl.IsContinuous()
			_, _ = epl.KeyFor(FairPlayKeyFormat)
			_, _ = epl.KeyFor(WidevineKeyFormat)
			_, _ = epl.KeyFor(PlayReadyKeyFormat)
		}

		if vpl, err := ParseVideoMedia(body, baseURL); err == nil {
			for i, p := range vpl.Pieces {
				if p.Offset < 0 {
					t.Fatalf("ParseVideoMedia piece[%d] negative Offset=%d", i, p.Offset)
				}
				if p.Length < -1 {
					t.Fatalf("ParseVideoMedia piece[%d] corrupted Length=%d", i, p.Length)
				}
				if p.Length >= 0 && p.Offset > math.MaxInt64-p.Length {
					t.Fatalf("ParseVideoMedia piece[%d] overflowing range %+v", i, p)
				}
			}
		}
	})
}

func TestRegressionNaNFrameRateAndNegativeResolution(t *testing.T) {
	t.Parallel()
	body := "#EXTM3U\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=-2147483648,RESOLUTION=-1920x-1080,FRAME-RATE=NaN,CODECS=\"avc1\"\na.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=2147483647,RESOLUTION=1920x1080,FRAME-RATE=NaN,CODECS=\"avc1\"\nb.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=100,RESOLUTION=1920x1080,FRAME-RATE=+Inf,CODECS=\"avc1\"\nc.m3u8\n"
	mp, err := ParseMasterPlaylist(body, "https://cdn.example.com/master.m3u8")
	if err != nil {
		t.Fatalf("ParseMasterPlaylist: %v", err)
	}
	for i, v := range mp.Variants {
		if math.IsNaN(v.FrameRate) || math.IsInf(v.FrameRate, 0) || v.FrameRate < 0 {
			t.Fatalf("variant[%d] invalid FrameRate=%v", i, v.FrameRate)
		}
		if v.Width < 0 || v.Height < 0 {
			t.Fatalf("variant[%d] negative dimensions %dx%d", i, v.Width, v.Height)
		}
	}
	ordered, err := OrderMVVideoVariants(mp.Variants, MVSelectOptions{Quality: "best", AllowFairPlay: true})
	if err != nil || len(ordered) == 0 {
		t.Fatalf("OrderMVVideoVariants failed: len=%d err=%v", len(ordered), err)
	}
}

func TestRegressionByteRangeAndDurationOverflow(t *testing.T) {
	t.Parallel()
	if _, err := ParseByteRange("9223372036854775807@9223372036854775807"); err == nil {
		t.Fatal("expected ParseByteRange to reject int64 offset+length overflow")
	}
	// Overflowing implicit range merge in ParseVideoMedia must fail instead of wrapping Length negative.
	videoBody := "#EXTM3U\n#EXT-X-MAP:URI=\"v.mp4\",BYTERANGE=\"5000000000000000000@0\"\n" +
		"#EXTINF:1.0,\n#EXT-X-BYTERANGE:5000000000000000000\nv.mp4\n"
	if _, err := ParseVideoMedia(videoBody, "https://cdn.example.com/v.m3u8"); err == nil {
		t.Fatal("expected ParseVideoMedia to reject overflowing implicit byte range")
	}
	// Huge EXTINF floats must not overflow Duration to +Inf.
	mediaBody := "#EXTM3U\n#EXT-X-MAP:URI=\"a.mp4\",BYTERANGE=\"100@0\"\n" +
		"#EXTINF:1e308,\na.mp4\n#EXTINF:1e308,\na.mp4\n"
	pl, err := ParseMediaPlaylist(mediaBody, "https://cdn.example.com/a.m3u8")
	if err != nil {
		t.Fatalf("ParseMediaPlaylist: %v", err)
	}
	if math.IsInf(pl.Duration, 0) || math.IsNaN(pl.Duration) {
		t.Fatalf("ParseMediaPlaylist Duration overflowed to %v", pl.Duration)
	}
	epl, err := ParseEncryptedMediaPlaylist(mediaBody, "https://cdn.example.com/a.m3u8")
	if err != nil {
		t.Fatalf("ParseEncryptedMediaPlaylist: %v", err)
	}
	if math.IsInf(epl.Duration, 0) || math.IsNaN(epl.Duration) {
		t.Fatalf("ParseEncryptedMediaPlaylist Duration overflowed to %v", epl.Duration)
	}
}

func TestRegressionByteRangeOverflowReturnsError(t *testing.T) {
	t.Parallel()
	const base = "https://cdn.example.com/a.m3u8"
	cases := []struct {
		name string
		body string
	}{
		{
			name: "explicit_map_byterange_overflow",
			body: "#EXTM3U\n#EXT-X-MAP:URI=\"a.mp4\",BYTERANGE=\"9223372036854775807@9223372036854775807\"\n#EXTINF:1.0,\na.mp4\n",
		},
		{
			name: "explicit_segment_byterange_overflow",
			body: "#EXTM3U\n#EXT-X-MAP:URI=\"a.mp4\",BYTERANGE=\"100@0\"\n#EXTINF:1.0,\n#EXT-X-BYTERANGE:9223372036854775807@9223372036854775807\na.mp4\n",
		},
		{
			name: "implicit_segment_overflow_after_map",
			body: "#EXTM3U\n#EXT-X-MAP:URI=\"a.mp4\",BYTERANGE=\"5000000000000000000@0\"\n#EXTINF:1.0,\n#EXT-X-BYTERANGE:5000000000000000000\na.mp4\n",
		},
		{
			name: "implicit_segment_overflow_after_prev_segment",
			body: "#EXTM3U\n#EXT-X-MAP:URI=\"a.mp4\",BYTERANGE=\"100@0\"\n#EXTINF:1.0,\n#EXT-X-BYTERANGE:5000000000000000000@100\na.mp4\n#EXTINF:1.0,\n#EXT-X-BYTERANGE:5000000000000000000\na.mp4\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if pl, err := ParseMediaPlaylist(tc.body, base); err == nil {
				t.Fatalf("ParseMediaPlaylist(%s) unexpectedly succeeded (MapRange=%+v, segs=%+v)", tc.name, pl.MapRange, pl.Segments)
			}
			if epl, err := ParseEncryptedMediaPlaylist(tc.body, base); err == nil {
				t.Fatalf("ParseEncryptedMediaPlaylist(%s) unexpectedly succeeded (InitRange=%+v, segs=%+v)", tc.name, epl.InitRange, epl.Segments)
			}
			if vpl, err := ParseVideoMedia(tc.body, base); err == nil {
				t.Fatalf("ParseVideoMedia(%s) unexpectedly succeeded (pieces=%+v)", tc.name, vpl.Pieces)
			}
		})
	}
}

func TestRegressionDRMKeySnapshotReuseAndFormatCap(t *testing.T) {
	t.Parallel()
	const base = "https://cdn.example.com/v.m3u8"

	// Part A: unchanged active key set must reuse an immutable snapshot slice.
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n")
	sb.WriteString("#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"skd://itunes.apple.com/P1\",KEYFORMAT=\"com.apple.streamingkeydelivery\"\n")
	sb.WriteString("#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"data:text/plain;base64,AQID\",KEYFORMAT=\"urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed\"\n")
	sb.WriteString("#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"data:text/plain;charset=UTF-16;base64,BAUG\",KEYFORMAT=\"com.microsoft.playready\"\n")
	sb.WriteString("#EXT-X-MAP:URI=\"init.mp4\"\n")
	for i := range 32 {
		fmt.Fprintf(&sb, "#EXTINF:6.0,\nseg%d.m4s\n", i)
	}
	// Rotate FairPlay key -> new snapshot, earlier segments unaffected.
	sb.WriteString("#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"skd://itunes.apple.com/P2\",KEYFORMAT=\"com.apple.streamingkeydelivery\"\n")
	sb.WriteString("#EXTINF:6.0,\nseg32.m4s\n#EXTINF:6.0,\nseg33.m4s\n")
	// Clear keys -> empty snapshot, earlier segments unaffected.
	sb.WriteString("#EXT-X-KEY:METHOD=NONE\n#EXTINF:6.0,\nseg34.m4s\n")

	pl, err := ParseEncryptedMediaPlaylist(sb.String(), base)
	if err != nil {
		t.Fatalf("ParseEncryptedMediaPlaylist: %v", err)
	}
	if len(pl.Segments) != 35 {
		t.Fatalf("segments = %d, want 35", len(pl.Segments))
	}
	if len(pl.Segments[0].DRMKeys) != 3 || cap(pl.Segments[0].DRMKeys) != 3 {
		t.Fatalf("seg[0].DRMKeys len=%d cap=%d, want 3/3", len(pl.Segments[0].DRMKeys), cap(pl.Segments[0].DRMKeys))
	}
	if &pl.Segments[0].DRMKeys[0] != &pl.Segments[31].DRMKeys[0] {
		t.Fatal("segments with unchanged active key set did not reuse shared DRMKey snapshot")
	}
	if &pl.Segments[0].DRMKeys[0] == &pl.Segments[32].DRMKeys[0] {
		t.Fatal("rotated key segment aliased pre-rotation DRMKey snapshot")
	}
	if &pl.Segments[32].DRMKeys[0] != &pl.Segments[33].DRMKeys[0] {
		t.Fatal("post-rotation unchanged segments did not reuse shared DRMKey snapshot")
	}
	if k, ok := pl.Segments[0].KeyFor(FairPlayKeyFormat); !ok || k.URI != "skd://itunes.apple.com/P1" {
		t.Fatalf("seg[0] FairPlay key mutated: %+v", k)
	}
	if k, ok := pl.Segments[32].KeyFor(FairPlayKeyFormat); !ok || k.URI != "skd://itunes.apple.com/P2" {
		t.Fatalf("seg[32] FairPlay key = %+v, want P2", k)
	}
	if len(pl.Segments[34].DRMKeys) != 0 {
		t.Fatalf("seg[34] after METHOD=NONE has %d keys, want 0", len(pl.Segments[34].DRMKeys))
	}

	// Part B: excessive distinct active KEYFORMAT values must fail instead of amplifying memory.
	var flood strings.Builder
	flood.WriteString("#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n")
	for i := range 64 {
		fmt.Fprintf(&flood, "#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"https://cdn/k%d\",KEYFORMAT=\"urn:test:fmt-%d\"\n", i, i)
	}
	flood.WriteString("#EXTINF:6.0,\nseg0.m4s\n")
	if _, err := ParseEncryptedMediaPlaylist(flood.String(), base); err == nil {
		t.Fatal("ParseEncryptedMediaPlaylist accepted 64 distinct active KEYFORMAT entries, want error")
	}
}

func TestRegressionMediaSequenceOverflow(t *testing.T) {
	t.Parallel()
	const base = "https://cdn.example.com/live.m3u8"

	// Single segment at MaxInt64 is valid.
	oneSeg := "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:9223372036854775807\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2.0,\nseg0.m4s\n"
	pl, err := ParseMediaPlaylist(oneSeg, base)
	if err != nil || len(pl.Segments) != 1 || pl.Segments[0].MediaSequence != math.MaxInt64 {
		t.Fatalf("ParseMediaPlaylist(1 seg @ MaxInt64) = (%+v, %v)", pl.Segments, err)
	}
	epl, err := ParseEncryptedMediaPlaylist(oneSeg, base)
	if err != nil || len(epl.Segments) != 1 || epl.Segments[0].MediaSequence != math.MaxInt64 {
		t.Fatalf("ParseEncryptedMediaPlaylist(1 seg @ MaxInt64) = (%+v, %v)", epl.Segments, err)
	}

	// Second segment would wrap MaxInt64+1 -> MinInt64 and must fail.
	twoSegs := oneSeg + "#EXTINF:2.0,\nseg1.m4s\n"
	if got, err := ParseMediaPlaylist(twoSegs, base); err == nil {
		t.Fatalf("ParseMediaPlaylist wrapped MediaSequence: %+v", got.Segments)
	}
	if got, err := ParseEncryptedMediaPlaylist(twoSegs, base); err == nil {
		t.Fatalf("ParseEncryptedMediaPlaylist wrapped MediaSequence: %+v", got.Segments)
	}
}

func TestRegressionVideoResolutionAreaOverflow(t *testing.T) {
	t.Parallel()
	small := VideoVariant{URI: "https://cdn/4k.m3u8", Width: 3840, Height: 2160, Codecs: "hvc1.1.6.L150.B0", VideoRange: "SDR", Bandwidth: 20_000_000}
	hugeNeg := VideoVariant{URI: "https://cdn/huge-neg.m3u8", Width: 3037000500, Height: 3037000500, Codecs: "hvc1.1.6.L150.B0", VideoRange: "SDR", Bandwidth: 20_000_000}
	hugeZero := VideoVariant{URI: "https://cdn/huge-zero.m3u8", Width: 4294967296, Height: 4294967296, Codecs: "hvc1.1.6.L150.B0", VideoRange: "SDR", Bandwidth: 20_000_000}

	ordered, err := OrderMVVideoVariants([]VideoVariant{small, hugeNeg, hugeZero}, MVSelectOptions{
		Quality:      "best",
		Allow4K:      true,
		DynamicRange: VideoRangeSDR,
	})
	if err != nil {
		t.Fatalf("OrderMVVideoVariants: %v", err)
	}
	if len(ordered) != 3 || ordered[0].URI != hugeZero.URI || ordered[1].URI != hugeNeg.URI || ordered[2].URI != small.URI {
		t.Fatalf("OrderMVVideoVariants area order = [%s, %s, %s], want [%s, %s, %s]",
			ordered[0].URI, ordered[1].URI, ordered[2].URI, hugeZero.URI, hugeNeg.URI, small.URI)
	}

	avcSmall := VideoVariant{URI: "avc-small", Width: 3840, Height: 2160, Codecs: "avc1.640028"}
	avcHugeZero := VideoVariant{URI: "avc-huge", Width: 4294967296, Height: 4294967296, Codecs: "avc1.640028"}
	if got, ok := PickVideoByBounds([]VideoVariant{avcHugeZero, avcSmall}, 1920, 1080, 0, 0); !ok || got.URI != avcSmall.URI {
		t.Fatalf("PickVideoByBounds picked %+v (ok=%v), want %s (smallest covering target)", got, ok, avcSmall.URI)
	}
	if got := pickHighestVideoVariant([]VideoVariant{avcSmall, avcHugeZero}); got.URI != avcHugeZero.URI {
		t.Fatalf("pickHighestVideoVariant picked %s, want %s", got.URI, avcHugeZero.URI)
	}
}
