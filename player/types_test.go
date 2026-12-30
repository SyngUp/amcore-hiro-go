package player

import (
	"math"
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

func TestLoudnessInfoAndStreamGain(t *testing.T) {
	t.Parallel()

	if got := LoudnessInfo(nil); got != nil {
		t.Fatalf("LoudnessInfo(nil) = %+v, want nil", got)
	}

	// Peak-only album loudness (LKFS == 0, Peak > 0) must not mask track Sound Check
	// gain when album normalization is requested.
	peakOnlyAlbum := LoudnessInfo(&ammp4.Loudness{
		LKFS: -10,
		Peak: 0.9,
		Album: &ammp4.Loudness{
			LKFS: 0,
			Peak: 0.95,
		},
	})
	if peakOnlyAlbum.Gain != -6 || peakOnlyAlbum.Peak != 0.9 {
		t.Fatalf("peak-only album track fields = (gain=%v, peak=%v), want (-6, 0.9)", peakOnlyAlbum.Gain, peakOnlyAlbum.Peak)
	}
	if peakOnlyAlbum.AlbumGain != 0 || peakOnlyAlbum.AlbumPeak != 0 {
		t.Fatalf("peak-only album fields = (albumGain=%v, albumPeak=%v), want (0, 0)", peakOnlyAlbum.AlbumGain, peakOnlyAlbum.AlbumPeak)
	}
	wantTrackGain := NormalizeGain(-6, 0.9)
	if got := StreamGain(peakOnlyAlbum, true); math.Abs(got-wantTrackGain) > 1e-9 {
		t.Fatalf("StreamGain(peakOnlyAlbum, album=true) = %v, want track fallback %v (not 1.0)", got, wantTrackGain)
	}
	if got := StreamGain(peakOnlyAlbum, false); math.Abs(got-wantTrackGain) > 1e-9 {
		t.Fatalf("StreamGain(peakOnlyAlbum, album=false) = %v, want %v", got, wantTrackGain)
	}

	// Peak-only track loudness (LKFS == 0, Peak > 0) with measured album loudness:
	// track fields stay zero, album gain applies when album=true.
	peakOnlyTrack := LoudnessInfo(&ammp4.Loudness{
		LKFS: 0,
		Peak: 0.9,
		Album: &ammp4.Loudness{
			LKFS: -12,
			Peak: 0.8,
		},
	})
	if peakOnlyTrack.Gain != 0 || peakOnlyTrack.Peak != 0 {
		t.Fatalf("peak-only track fields = (gain=%v, peak=%v), want (0, 0)", peakOnlyTrack.Gain, peakOnlyTrack.Peak)
	}
	if peakOnlyTrack.AlbumGain != -4 || peakOnlyTrack.AlbumPeak != 0.8 {
		t.Fatalf("measured album fields = (albumGain=%v, albumPeak=%v), want (-4, 0.8)", peakOnlyTrack.AlbumGain, peakOnlyTrack.AlbumPeak)
	}
	wantAlbumGain := NormalizeGain(-4, 0.8)
	if got := StreamGain(peakOnlyTrack, true); math.Abs(got-wantAlbumGain) > 1e-9 {
		t.Fatalf("StreamGain(peakOnlyTrack, album=true) = %v, want %v", got, wantAlbumGain)
	}
	if got := StreamGain(peakOnlyTrack, false); got != 1 {
		t.Fatalf("StreamGain(peakOnlyTrack, album=false) = %v, want 1", got)
	}
}
