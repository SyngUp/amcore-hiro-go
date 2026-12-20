package hls

import "testing"

func TestParseMasterPlaylistClosedCaptions(t *testing.T) {
	t.Parallel()
	raw := `#EXTM3U
#EXT-X-MEDIA:TYPE=CLOSED-CAPTIONS,GROUP-ID="cc",NAME="English",LANGUAGE="en",AUTOSELECT=YES,INSTREAM-ID="CC1",CHARACTERISTICS="public.accessibility.transcribes-spoken-dialog"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-256",NAME="English",LANGUAGE="en",DEFAULT=YES,URI="audio.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=9000000,RESOLUTION=1912x1072,CODECS="avc1.640028,mp4a.40.2",AUDIO="audio-stereo-256",CLOSED-CAPTIONS="cc"
video_1080p.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1024x574,CODECS="avc1.64001f,mp4a.40.2",AUDIO="audio-stereo-256",CLOSED-CAPTIONS=NONE
video_574p.m3u8
`
	mp, err := ParseMasterPlaylist(raw, "https://mvod.itunes.apple.com/a/master.m3u8")
	if err != nil {
		t.Fatalf("ParseMasterPlaylist: %v", err)
	}
	if len(mp.Variants) != 2 {
		t.Fatalf("variants = %d, want 2", len(mp.Variants))
	}
	if mp.Variants[0].ClosedCaptions != "cc" {
		t.Fatalf("variant[0].ClosedCaptions = %q, want cc", mp.Variants[0].ClosedCaptions)
	}
	if mp.Variants[1].ClosedCaptions != "NONE" {
		t.Fatalf("variant[1].ClosedCaptions = %q, want NONE", mp.Variants[1].ClosedCaptions)
	}
	ccs := mp.ClosedCaptionRenditions("cc")
	if len(ccs) != 1 || !ccs[0].IsClosedCaptions() || ccs[0].InstreamID != "CC1" || ccs[0].Language != "en" || ccs[0].Name != "English" {
		t.Fatalf("ClosedCaptionRenditions(cc) = %+v", ccs)
	}
	if none := mp.ClosedCaptionRenditions("NONE"); len(none) != 0 {
		t.Fatalf("ClosedCaptionRenditions(NONE) = %+v, want empty", none)
	}
	if subs := mp.SubtitleRenditions(""); len(subs) != 0 {
		t.Fatalf("SubtitleRenditions should not include CLOSED-CAPTIONS: %+v", subs)
	}
}
