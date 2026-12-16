package amhelper

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

type optionsRadioEngine struct {
	station     *amcore.RadioStationInfo
	asset       *amcore.RadioAsset
	legacyCalls int
	gotOpts     amcore.RadioKeyOptions
}

func (e *optionsRadioEngine) RadioStation(context.Context, string, string, string) (*amcore.RadioStationInfo, error) {
	return e.station, nil
}

func (e *optionsRadioEngine) RadioPlayAsset(context.Context, string, map[string]any) (*amcore.RadioAsset, error) {
	return e.asset, nil
}

func (e *optionsRadioEngine) RadioKey(context.Context, string, string, string, string, string) (*fairplay.Key, error) {
	e.legacyCalls++
	return fairplay.NewKey(make([]byte, 16), make([]byte, 16))
}

func (e *optionsRadioEngine) RadioKeyWithOptions(_ context.Context, _, _, _ string, opts amcore.RadioKeyOptions) (*fairplay.Key, error) {
	e.gotOpts = opts
	return fairplay.NewKey(make([]byte, 16), make([]byte, 16))
}

func TestStreamRadioForwardsRadioKeyOptions(t *testing.T) {
	initSeg := mp4ff.CreateEmptyInit()
	track := initSeg.AddEmptyTrack(44100, "audio", "und")
	if err := track.SetAACDescriptor(2, 44100); err != nil {
		t.Fatal(err)
	}
	var initBuf bytes.Buffer
	if err := initSeg.Encode(&initBuf); err != nil {
		t.Fatal(err)
	}
	frag, err := mp4ff.CreateFragment(1, track.Tkhd.TrackID)
	if err != nil {
		t.Fatal(err)
	}
	frag.AddFullSample(mp4ff.FullSample{
		Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, 1024, 16, 0),
		DecodeTime: 0,
		Data:       make([]byte, 16),
	})
	var segBuf bytes.Buffer
	if err := frag.Encode(&segBuf); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media.m3u8":
			_, _ = w.Write([]byte(`#EXTM3U
#EXT-X-VERSION:7
#EXT-X-TARGETDURATION:6
#EXT-X-MAP:URI="/init.mp4"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://hls/station-key"
#EXTINF:1.0,
/seg0.m4s
#EXT-X-ENDLIST
`))
		case "/init.mp4":
			_, _ = w.Write(initBuf.Bytes())
		case "/seg0.m4s":
			_, _ = w.Write(segBuf.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := &optionsRadioEngine{
		station: &amcore.RadioStationInfo{
			StationID:  "ra.12345",
			PlayParams: map[string]any{"id": "ra.12345"},
		},
		asset: &amcore.RadioAsset{
			HLSURL:                   srv.URL + "/media.m3u8",
			KeyServerURL:             "https://play.itunes.apple.com/v1/hls/streaming-key-delivery",
			CertURL:                  "https://static.apple.com/fps.cer",
			HasDRM:                   true,
			KeyServerQueryParameters: map[string]any{"asset-id": "station-123"},
		},
	}

	var out bytes.Buffer
	res, err := StreamRadio(context.Background(), eng, "ra.12345", &out, RadioStreamOptions{
		HTTPClient: srv.Client(),
		Event:      "custom-event",
	})
	if err != nil || res.Segments != 1 {
		t.Fatalf("StreamRadio = %+v, %v", res, err)
	}
	if eng.legacyCalls != 0 {
		t.Fatalf("expected RadioKeyWithOptions, got %d legacy RadioKey calls", eng.legacyCalls)
	}
	if eng.gotOpts.StationID != "ra.12345" || eng.gotOpts.KeyServerQueryParameters["asset-id"] != "station-123" || eng.gotOpts.Event != "custom-event" {
		t.Fatalf("unexpected forwarded options: %+v", eng.gotOpts)
	}
}

func TestResolveRadioMediaPlaylistAndByteRangeDedup(t *testing.T) {
	initSeg := mp4ff.CreateEmptyInit()
	track := initSeg.AddEmptyTrack(44100, "audio", "und")
	if err := track.SetAACDescriptor(2, 44100); err != nil {
		t.Fatal(err)
	}
	var initBuf bytes.Buffer
	if err := initSeg.Encode(&initBuf); err != nil {
		t.Fatal(err)
	}
	mkFrag := func(seq uint32, b byte) []byte {
		frag, err := mp4ff.CreateFragment(seq, track.Tkhd.TrackID)
		if err != nil {
			t.Fatal(err)
		}
		frag.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, 1024, 16, 0),
			DecodeTime: uint64(seq-1) * 1024,
			Data:       bytes.Repeat([]byte{b}, 16),
		})
		var bbuf bytes.Buffer
		if err := frag.Encode(&bbuf); err != nil {
			t.Fatal(err)
		}
		return bbuf.Bytes()
	}
	frag1 := mkFrag(1, 0x11)
	frag2 := mkFrag(2, 0x22)
	combined := append(append(bytes.Clone(initBuf.Bytes()), frag1...), frag2...)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/seq.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-MEDIA-SEQUENCE:10\n#EXT-X-TARGETDURATION:6\n#EXTINF:1.0,\nseg.m4s\n#EXT-X-ENDLIST\n"))
		case "/mixed.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=6000000,RESOLUTION=1920x1080,CODECS=\"avc1.640028,mp4a.40.2\",AUDIO=\"audio-stereo-256\"\n/video.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=256000,CODECS=\"mp4a.40.2\",AUDIO=\"audio-stereo-256\"\n/audio.m3u8\n"))
		case "/audio.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-ENDLIST\n"))
		case "/redir":
			http.Redirect(w, r, "/cdn/master.m3u8", http.StatusFound)
		case "/cdn/master.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=256000,CODECS=\"mp4a.40.2\",AUDIO=\"audio-stereo-256\"\naudio.m3u8\n"))
		case "/cdn/audio.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-ENDLIST\n"))
		case "/large.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n" + strings.Repeat("#padding\n", (maxHelperPlaylistBytes/9)+20)))
		case "/byterange.m3u8":
			off1 := initBuf.Len()
			off2 := off1 + len(frag1)
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:6\n#EXT-X-MAP:URI=\"/stream.mp4\",BYTERANGE=\"%d@0\"\n#EXTINF:1.0,\n#EXT-X-BYTERANGE:%d@%d\n/stream.mp4\n#EXTINF:1.0,\n#EXT-X-BYTERANGE:%d@%d\n/stream.mp4\n#EXT-X-ENDLIST\n",
				initBuf.Len(), len(frag1), off1, len(frag2), off2)
		case "/stream.mp4":
			http.ServeContent(w, r, "stream.mp4", time.Time{}, bytes.NewReader(combined))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1) #EXT-X-MEDIA-SEQUENCE must not be misidentified as a master playlist.
	u, body, err := resolveRadioMediaPlaylist(context.Background(), srv.Client(), srv.URL+"/seq.m3u8")
	if err != nil || !strings.HasSuffix(u, "/seq.m3u8") || !strings.Contains(body, "#EXT-X-MEDIA-SEQUENCE:10") {
		t.Fatalf("seq.m3u8 failed: url=%q err=%v", u, err)
	}
	// 2) Mixed video+audio master must select audio variant, not high-bandwidth video.
	u, _, err = resolveRadioMediaPlaylist(context.Background(), srv.Client(), srv.URL+"/mixed.m3u8")
	if err != nil || !strings.HasSuffix(u, "/audio.m3u8") {
		t.Fatalf("mixed.m3u8 picked %q, err=%v; want /audio.m3u8", u, err)
	}
	// 3) Redirected master must resolve relative URI against redirected base URL.
	u, _, err = resolveRadioMediaPlaylist(context.Background(), srv.Client(), srv.URL+"/redir")
	if err != nil || !strings.HasSuffix(u, "/cdn/audio.m3u8") {
		t.Fatalf("redir picked %q, err=%v; want /cdn/audio.m3u8", u, err)
	}
	// 4) Oversized (>1 MiB) playlist must error instead of silently truncating.
	if _, _, err := resolveRadioMediaPlaylist(context.Background(), srv.Client(), srv.URL+"/large.m3u8"); err == nil {
		t.Fatal("expected error for oversized radio playlist")
	}
	// 5) Two different ByteRange segments sharing one URI must both be delivered.
	eng := &optionsRadioEngine{
		station: &amcore.RadioStationInfo{StationID: "ra.999", PlayParams: map[string]any{"id": "ra.999"}},
		asset:   &amcore.RadioAsset{HLSURL: srv.URL + "/byterange.m3u8", HasDRM: false},
	}
	var out bytes.Buffer
	res, err := StreamRadio(context.Background(), eng, "ra.999", &out, RadioStreamOptions{HTTPClient: srv.Client()})
	if err != nil || res.Segments != 2 {
		t.Fatalf("ByteRange StreamRadio = %+v, err=%v; want 2 segments", res, err)
	}
}
