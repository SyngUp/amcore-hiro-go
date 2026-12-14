package amhelper

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/internal/hlssource"
)

type fallbackEngine struct {
	FairPlayEngine
	url   string
	err   error
	calls int
}

func (f *fallbackEngine) M3U8(context.Context, string) (string, error) { return "", f.err }
func (f *fallbackEngine) WebPlaybackVariants(context.Context, string) ([]hls.AudioVariant, error) {
	f.calls++
	return []hls.AudioVariant{{URI: f.url, Audio: "audio-stereo-256", Bandwidth: 256000}}, nil
}

func TestLegacyFallbackIsLimitedToMissingMasterAndAAC(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/audio.m3u8" {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, `#EXTM3U
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/P000000000/s1/e1",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-MAP:URI="song.mp4",BYTERANGE="100@0"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/42/c22",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:1.67,
#EXT-X-BYTERANGE:200@100
song.mp4
#EXT-X-ENDLIST
`)
	}))
	defer srv.Close()
	s := server{cdn: srv.Client()}
	f := &fallbackEngine{url: srv.URL + "/audio.m3u8", err: context.Canceled}
	req := trackRequest{id: "42", hlsCodec: hls.CodecAAC}
	var call resolveCall
	if _, err := s.find(t.Context(), f, req, &call, false); !errors.Is(err, context.Canceled) || f.calls != 0 {
		t.Fatalf("unexpected fallback on cancellation: %v", err)
	}
	f.err = amcore.ErrNoHLSPlaylist
	// Confirm the missing codec against WebPlayback without consuming AAC.
	req.hlsCodec = hls.CodecALAC
	if _, err := s.find(t.Context(), f, req, &call, false); !errors.Is(err, hlssource.ErrMissing) || f.calls != 1 {
		t.Fatalf("changed the requested codec: %v", err)
	}
	req.hlsCodec = hls.CodecAAC
	tr, err := s.find(t.Context(), f, req, &call, false)
	if err != nil || f.calls != 2 || tr.BitRate != 256000 || len(tr.Keys) != 1 || tr.Keys[0] == hls.PrefetchKey {
		t.Fatalf("legacy AAC: %+v %v", tr, err)
	}
}
