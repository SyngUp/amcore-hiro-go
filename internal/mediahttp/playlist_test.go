package mediahttp

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPlaylistRejectsTruncationAndPreservesCooldown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/busy" {
			w.Header().Set("Retry-After", "12")
			http.Error(w, "private", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("#EXTM3U"))
	}))
	defer srv.Close()
	if body, err := Playlist(t.Context(), srv.Client(), srv.URL, nil, 7); err != nil || body != "#EXTM3U" {
		t.Fatalf("at limit: %q, %v", body, err)
	}
	if body, err := Playlist(t.Context(), srv.Client(), srv.URL, nil, 6); err == nil || body != "" {
		t.Fatalf("partial playlist returned: %q, %v", body, err)
	}
	_, err := Playlist(t.Context(), srv.Client(), srv.URL+"/busy", nil, 7)
	if status, ok := Cooldown(err); !ok || status.StatusCode != 503 || status.RetryAfter != 12*time.Second || status.Body != "" {
		t.Fatalf("unexpected cooldown: %v", err)
	}
}
