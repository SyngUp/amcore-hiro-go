package ampapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWebPlaybackMusicVideoDataAndMPHLSManifest(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/webPlayback" {
			http.NotFound(w, r)
			return
		}
		id := r.Header.Get("X-Apple-Music-User-Token")
		switch id {
		case "data-hls":
			_, _ = w.Write([]byte(`{"data":[{"attributes":{"hls":"https://mvod.example/data/master.m3u8"}}]}`))
		case "data-asset":
			_, _ = w.Write([]byte(`{"data":[{"attributes":{"assets":[{"flavor":"28:ctrp256","URL":"https://mvod.example/asset/master.m3u8"}]}}]}`))
		case "mp-hls":
			_, _ = w.Write([]byte(`{"songList":[{"mp-hls-playlist-url":"https://mvod.example/mp/master.m3u8","hls-key-server-url":"https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense","hls-key-cert-url":"https://s.mzstatic.com/cert.bin"}]}`))
		}
	}))
	defer srv.Close()
	c := NewClient(Config{
		HTTPClient:            srv.Client(),
		APIBase:               srv.URL,
		WebPlaybackURL:        srv.URL + "/webPlayback",
		WebPlaybackLicenseURL: srv.URL + "/acquireWebPlaybackLicense",
		AllowInsecureHTTP:     true,
	})
	for _, tc := range []struct {
		token, want, keyServer string
	}{
		{"data-hls", "https://mvod.example/data/master.m3u8", ""},
		{"data-asset", "https://mvod.example/asset/master.m3u8", ""},
		{"mp-hls", "https://mvod.example/mp/master.m3u8", "https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense"},
	} {
		mv, err := c.WebPlaybackMusicVideo(context.Background(), tc.token, "12345")
		if err != nil || mv.HLSPlaylistURL != tc.want || mv.KeyServerURL != tc.keyServer {
			t.Fatalf("%s: mv=%+v err=%v", tc.token, mv, err)
		}
	}
}
