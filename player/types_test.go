package player

import (
	"net/http"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/amhelper"
	ammp4 "github.com/SyngUp/amcore-hiro-go/mp4"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

func TestTrackRequestFromStream(t *testing.T) {
	hdr := http.Header{"X-Test": []string{"1"}}
	st := &playback.Stream{
		URL:        "http://amhelper.internal/abc/song/123.m4a",
		Headers:    hdr,
		Type:       "m4a",
		Duration:   3*time.Minute + 20*time.Second,
		Codec:      "alac",
		SampleRate: 96000,
		BitDepth:   24,
		BitRate:    3200000,
		Quality:    "hires",
		NoAtmos:    true,
		Size:       42000000,
		Loudness: &amhelper.Loudness{
			LKFS: -10.0,
			Peak: 0.95,
			Album: &ammp4.Loudness{
				LKFS: -12.0,
				Peak: 0.90,
			},
		},
	}

	req := TrackRequestFromStream("k1", "123", st)
	if req.Key != "k1" || req.TrackID != "123" || req.CacheID != "123" {
		t.Fatalf("unexpected identifiers: %+v", req)
	}
	if req.URL != st.URL || req.Quality != "hires" || req.ExpectedDuration != st.Duration {
		t.Fatalf("unexpected stream fields: %+v", req)
	}
	if req.Format.Codec != "alac" || req.Format.SampleRate != 96000 || req.Format.BitDepth != 24 || req.Format.BitRate != 3200000 {
		t.Fatalf("unexpected format: %+v", req.Format)
	}
	if req.Info == nil || req.Info.Gain != -6.0 || req.Info.AlbumGain != -4.0 || !req.Info.NoAtmos || req.Info.Size != 42000000 {
		t.Fatalf("unexpected StreamInfo: %+v", req.Info)
	}
	// Headers must be cloned so caller mutation does not alias the source stream.
	req.Headers.Set("X-Test", "2")
	if st.Headers.Get("X-Test") != "1" {
		t.Fatalf("expected Headers to be cloned")
	}

	if got := StreamInfoFromPlayback(nil); got != nil {
		t.Fatalf("expected nil StreamInfo for nil stream, got %+v", got)
	}
	if empty := TrackRequestFromStream("k0", "t0", nil); empty.Key != "k0" || empty.TrackID != "t0" || empty.Info != nil {
		t.Fatalf("unexpected empty TrackRequest: %+v", empty)
	}
}
