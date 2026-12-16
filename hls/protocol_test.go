package hls

import (
	"testing"
)

func TestParseALACAudioGroup(t *testing.T) {
	cases := map[string][2]int{
		"audio-alac-stereo-44100-16":  {44100, 16},
		"audio-alac-44100-16":         {44100, 16},
		"audio-alac-stereo-44-16":     {44100, 16},
		"audio-alac-44.1-16":          {44100, 16},
		"audio-alac-stereo-48-24":     {48000, 24},
		"audio-alac-96-24":            {96000, 24},
		"audio-alac-stereo-96000-24":  {96000, 24},
		"audio-alac-stereo-192000-24": {192000, 24},
		"audio-alac-stereo-48-20":     {48000, 20},
	}
	for group, want := range cases {
		sr, bd, ok := ParseALACAudioGroup(group)
		if !ok || sr != want[0] || bd != want[1] {
			t.Errorf("ParseALACAudioGroup(%q) = (%d,%d,%v), want %v", group, sr, bd, ok, want)
		}
	}
	for _, group := range []string{"audio-alac-stereo-4-16", "audio-alac-stereo-999999-24", "audio-alac-stereo-48-8", "audio-aac-48-24", "", "audio-alac-48"} {
		if sr, bd, ok := ParseALACAudioGroup(group); ok {
			t.Errorf("ParseALACAudioGroup(%q) = (%d,%d,true), want false", group, sr, bd)
		}
	}
}

func TestParseMasterPlaylistVideoAudioRenditionsAndSelection(t *testing.T) {
	const videoMaster = `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-MEDIA:TYPE=AUDIO,LANGUAGE="en",GROUP-ID="audio-stereo-128",NAME="English",DEFAULT=YES,AUTOSELECT=YES,CHANNELS="2",URI="audio_128.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,LANGUAGE="en",GROUP-ID="audio-stereo-256",NAME="English",DEFAULT=YES,AUTOSELECT=YES,CHANNELS="2",URI="audio_256.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=1500000,AVERAGE-BANDWIDTH=1200000,HDCP-LEVEL=NONE,ALLOWED-CPC="com.apple.streamingkeydelivery:Baseline/AppleBaseline",VIDEO-RANGE=SDR,CODECS="avc1.64001f",RESOLUTION=864x486,AUDIO="audio-stereo-128"
video_480p.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=6000000,AVERAGE-BANDWIDTH=5500000,HDCP-LEVEL=TYPE-0,ALLOWED-CPC="com.apple.streamingkeydelivery:Baseline/AppleBaseline",VIDEO-RANGE=SDR,CODECS="avc1.640028",RESOLUTION=1920x1080,AUDIO="audio-stereo-256"
video_1080p_avc.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=5200000,AVERAGE-BANDWIDTH=4800000,HDCP-LEVEL=TYPE-0,ALLOWED-CPC="com.apple.streamingkeydelivery:Baseline/AppleBaseline",VIDEO-RANGE=SDR,CODECS="hvc1.2.20000000.L123.B0",RESOLUTION=1920x1080,AUDIO="audio-stereo-256"
video_1080p_hevc.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=18000000,AVERAGE-BANDWIDTH=16000000,HDCP-LEVEL=TYPE-1,ALLOWED-CPC="com.apple.streamingkeydelivery:Main/AppleMain",VIDEO-RANGE=SDR,CODECS="hvc1.2.20000000.L150.B0",RESOLUTION=3840x2160,AUDIO="audio-stereo-256"
video_4k.m3u8
`
	m, err := ParseMasterPlaylist(videoMaster, "https://example.com/m/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Variants) != 4 || len(m.AudioRenditions("")) != 2 {
		t.Fatalf("variants=%d audio=%d", len(m.Variants), len(m.AudioRenditions("")))
	}
	if m.AudioRenditions("")[1].GroupID != "audio-stereo-256" || m.AudioRenditions("")[1].BitrateHint() != 256 {
		t.Fatalf("unexpected audio rendition: %+v", m.AudioRenditions("")[1])
	}
	vbest, err := m.SelectVideo("best", true)
	if err != nil || vbest.URI != "https://example.com/m/video_4k.m3u8" || vbest.HDCP != "TYPE-1" || vbest.Width != 3840 {
		t.Fatalf("SelectVideo(best) = %+v, %v", vbest, err)
	}
	vhevc, err := m.SelectVideo("1080p", true)
	if err != nil || vhevc.URI != "https://example.com/m/video_1080p_hevc.m3u8" {
		t.Fatalf("SelectVideo(1080p, hevc) = %+v, %v", vhevc, err)
	}
	vavc, err := m.SelectVideo("1080p", false)
	if err != nil || vavc.URI != "https://example.com/m/video_1080p_avc.m3u8" {
		t.Fatalf("SelectVideo(1080p, avc) = %+v, %v", vavc, err)
	}
	v480, err := m.SelectVideo("480p", true)
	if err != nil || v480.URI != "https://example.com/m/video_480p.m3u8" {
		t.Fatalf("SelectVideo(480p) = %+v, %v", v480, err)
	}
	if _, err := m.SelectVideo("8k", true); err == nil {
		t.Fatal("expected error for unknown video quality")
	}
	a1080, ok := m.SelectAudioFor(vavc)
	if !ok || a1080.URI != "https://example.com/m/audio_256.m3u8" {
		t.Fatalf("SelectAudioFor(1080) = %+v, %v", a1080, ok)
	}
	a480, ok := m.SelectAudioFor(v480)
	if !ok || a480.URI != "https://example.com/m/audio_128.m3u8" {
		t.Fatalf("SelectAudioFor(480) = %+v, %v", a480, ok)
	}
}

func TestMediaPlaylistKeyIVAndMethodAndMasterDetection(t *testing.T) {
	body := `#EXTM3U
#EXT-X-MAP:URI="init.mp4"
#EXT-X-KEY:METHOD=SAMPLE-AES-CTR,URI="skd://example/p1/c2",IV=0x1a2b,KEYFORMAT="com.apple.streamingkeydelivery",KEYFORMATVERSIONS="2"
seg0.m4s
#EXT-X-KEY:METHOD=NONE
seg1.m4s
`
	pl, err := ParseMediaPlaylist(body, "https://example.com/a/media.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	if len(pl.Segments) != 2 {
		t.Fatalf("segments = %d", len(pl.Segments))
	}
	if pl.Segments[0].KeyURI != "skd://example/p1/c2" || pl.Segments[0].KeyIV != "0x1a2b" || pl.Segments[0].KeyMethod != "SAMPLE-AES-CTR" {
		t.Fatalf("segment 0 key metadata = %+v", pl.Segments[0])
	}
	if pl.Segments[1].KeyURI != "" || pl.Segments[1].KeyIV != "" || pl.Segments[1].KeyMethod != "" {
		t.Fatalf("segment 1 key metadata after METHOD=NONE = %+v", pl.Segments[1])
	}
	if !IsMasterPlaylist("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nm.m3u8\n") {
		t.Fatal("expected master playlist")
	}
	if IsMasterPlaylist(body) {
		t.Fatal("media playlist misidentified as master")
	}
}

func TestAudioMasterShortALACGroupSelection(t *testing.T) {
	body := `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=900000,CODECS="alac",AUDIO="audio-alac-stereo-44-16"
low.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=3000000,CODECS="alac",AUDIO="audio-alac-stereo-96-24"
high.m3u8
`
	variants := ParseAudioMaster(body, "https://example.com/m/master.m3u8")
	got, err := SelectAudioVariant(variants, CodecALAC, SelectOptions{})
	if err != nil || got.URI != "https://example.com/m/high.m3u8" || got.SampleRate != 96000 || got.BitDepth != 24 {
		t.Fatalf("SelectAudioVariant = %+v, %v", got, err)
	}
	if variants[0].SampleRate != 44100 || variants[0].BitDepth != 16 {
		t.Fatalf("short ALAC variant parse = %+v", variants[0])
	}
	if got, err := SelectAudioVariant(variants, CodecALAC, SelectOptions{MaxSampleRate: 48000, MaxBitDepth: 16}); err != nil || got.URI != "https://example.com/m/low.m3u8" {
		t.Fatalf("capped SelectAudioVariant = %+v, %v", got, err)
	}
}

func TestValidateAudioGroupName(t *testing.T) {
	valid := []string{
		"audio-alac-stereo-44100-16",
		"audio-alac-mono-44100-16",
		"audio-HE-stereo-64",
		"audio-atmos-256",
		"audio-stereo-256",
		"audio-stereo-256-downmix",
	}
	for _, g := range valid {
		if got, err := ValidateAudioGroupName(g); err != nil || got != g {
			t.Errorf("ValidateAudioGroupName(%q) = %q, %v", g, got, err)
		}
	}
	for _, g := range []string{"", "audio-", "audio-alac-stereo-48-8", "audio-stereo-999999", "audio-bogus-128"} {
		if _, err := ValidateAudioGroupName(g); err == nil {
			t.Errorf("ValidateAudioGroupName(%q) succeeded, want error", g)
		}
	}
}

func TestMonoALACGroupAndAACStandardStereoPreference(t *testing.T) {
	if sr, bd, ok := ParseALACAudioGroup("audio-alac-mono-44100-16"); !ok || sr != 44100 || bd != 16 {
		t.Fatalf("ParseALACAudioGroup(mono) = (%d,%d,%v), want (44100,16,true)", sr, bd, ok)
	}
	monoMaster := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000,CODECS=\"alac\",AUDIO=\"audio-alac-mono-44100-16\"\nmono.m3u8\n"
	monoVars := ParseAudioMaster(monoMaster, "https://example.com/master.m3u8")
	gotMono, err := SelectAudioVariant(monoVars, CodecALAC, SelectOptions{})
	if err != nil || gotMono.BitRate() != 800000 {
		t.Fatalf("mono ALAC selection = %+v, err=%v", gotMono, err)
	}

	const aacMaster = `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-256",NAME="Stereo",CHANNELS="2",URI="stereo.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-256-downmix",NAME="Downmix",CHANNELS="2/DOWNMIX",URI="downmix.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-binaural-256",NAME="Binaural",CHANNELS="2/BINAURAL",URI="binaural.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=256000,CODECS="mp4a.40.2",AUDIO="audio-stereo-256"
stereo.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=320000,CODECS="mp4a.40.2",AUDIO="audio-stereo-256-downmix"
downmix.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=320000,CODECS="mp4a.40.2",AUDIO="audio-binaural-256"
binaural.m3u8
`
	mp, err := ParseMasterPlaylist(aacMaster, "https://example.com/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	chosen, ok := mp.ByQuality("aac", 192000)
	if !ok || chosen.Audio != "audio-stereo-256" {
		t.Fatalf("ByQuality(aac) = %+v, ok=%v; want standard stereo", chosen, ok)
	}

	const videoFallbackMaster = `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-128",NAME="Stereo",CHANNELS="2",URI="stereo.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-256-downmix",NAME="Downmix",CHANNELS="2/DOWNMIX",URI="downmix.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=5000000,RESOLUTION=1920x1080,CODECS="avc1.640028"
video.m3u8
`
	mp2, err := ParseMasterPlaylist(videoFallbackMaster, "https://example.com/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	rend, ok := mp2.SelectAudioFor(mp2.Variants[0])
	if !ok || rend.GroupID != "audio-stereo-128" {
		t.Fatalf("SelectAudioFor = %+v, ok=%v; want audio-stereo-128", rend, ok)
	}
}

func TestByQualityPreservesExplicitGroupCaseAndALACRanking(t *testing.T) {
	const master = `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=64000,CODECS="mp4a.40.5",AUDIO="audio-HE-stereo-64"
he64.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=1500000,CODECS="alac",AUDIO="audio-alac-stereo-48000-24"
alac48.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=3500000,CODECS="alac",AUDIO="audio-alac-stereo-96000-24"
alac96.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=7000000,CODECS="alac",AUDIO="audio-alac-stereo-192000-24"
alac192.m3u8
`
	mp, err := ParseMasterPlaylist(master, "https://example.com/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	he, ok := mp.ByQuality("audio-HE-stereo-64", 192000)
	if !ok || he.Audio != "audio-HE-stereo-64" {
		t.Fatalf("ByQuality(audio-HE-stereo-64) = %+v, ok=%v", he, ok)
	}
	hi, ok := mp.ByQuality("alac", 192000)
	if !ok || hi.SampleRate() != 192000 {
		t.Fatalf("ByQuality(alac) = %+v, ok=%v; want 192000 Hz", hi, ok)
	}

	const mixedMaster = `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=8000000,RESOLUTION=1920x1080,CODECS="avc1.640028,mp4a.40.2",AUDIO="audio-stereo-256"
video.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=256000,CODECS="mp4a.40.2",AUDIO="audio-stereo-256"
audio.m3u8
`
	mpm, err := ParseMasterPlaylist(mixedMaster, "https://example.com/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"aac", "auto", "audio-stereo-256"} {
		got, ok := mpm.ByQuality(q, 192000)
		if !ok || got.IsVideo() || got.URI != "https://example.com/audio.m3u8" {
			t.Fatalf("ByQuality(%q) on mixed master = %+v (ok=%v), want audio.m3u8", q, got, ok)
		}
	}
}
