package amhelper

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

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
