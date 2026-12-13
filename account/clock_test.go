package account

import (
	"net/http"
	"testing"
	"time"
)

func TestIsClockAuthoritativeResponse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		url  string
		hdr  http.Header
		want bool
	}{
		{"play host uncached", "https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/subPlaybackDispatch", http.Header{"Date": {"Mon, 07 Dec 2026 12:00:00 GMT"}}, true},
		{"buy host age 0", "https://buy.itunes.apple.com/WebObjects/MZBuy.woa/wa/authenticate", http.Header{"Age": {"0"}, "X-Cache": {"MISS"}}, true},
		{"pod play host", "https://p42-play.itunes.apple.com/WebObjects/MZPlay.woa/wa/subPlaybackDispatch", nil, true},
		{"pod buy host uppercase", "https://P7-BUY.ITUNES.APPLE.COM/test", nil, true},
		{"gsas host", "https://gsas.apple.com/grandslam/lookup", nil, true},
		{"gsd host", "https://gsd.apple.com/grandslam/MidService/startMachineProvisioning", nil, true},
		{"cdn media host rejected", "https://audio-ssl.itunes.apple.com/itunes-assets/test.m3u8", nil, false},
		{"mzstatic host rejected", "https://s.mzstatic.com/skdtool_2021_certbundle.bin", nil, false},
		{"music web host rejected", "https://music.apple.com/us/browse", nil, false},
		{"stale age header rejected", "https://play.itunes.apple.com/test", http.Header{"Age": {"15"}}, false},
		{"x-cache hit rejected", "https://init.itunes.apple.com/bag.xml", http.Header{"X-Cache": {"TCP_HIT from akamai"}}, false},
		{"x-cache-lookup hit rejected", "https://init.itunes.apple.com/bag.xml", http.Header{"X-Cache-Lookup": {"HIT from edge"}}, false},
		{"empty url rejected", "", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsClockAuthoritativeResponse(tt.url, tt.hdr); got != tt.want {
				t.Fatalf("IsClockAuthoritativeResponse(%q, %v) = %v, want %v", tt.url, tt.hdr, got, tt.want)
			}
		})
	}
}

func TestStoreClientSyncClockFromResponse(t *testing.T) {
	t.Parallel()
	baseLocal := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	c := &StoreClient{
		nowFn: func() time.Time { return baseLocal },
	}

	// Non-authoritative host must not mutate offset.
	if ok := c.SyncClockFromResponse("https://s.mzstatic.com/cert", http.Header{
		"Date": {baseLocal.Add(-5 * time.Minute).Format(http.TimeFormat)},
	}); ok {
		t.Fatal("expected non-authoritative host to be rejected")
	}
	if got := c.ClockOffset(); got != 0 {
		t.Fatalf("ClockOffset after CDN response = %v, want 0", got)
	}

	// Authoritative host with Age > 0 must not mutate offset.
	if ok := c.SyncClockFromResponse("https://init.itunes.apple.com/bag.xml", http.Header{
		"Date": {baseLocal.Add(-2 * time.Minute).Format(http.TimeFormat)},
		"Age":  {"120"},
	}); ok {
		t.Fatal("expected cached Age>0 response to be rejected")
	}
	if got := c.ClockOffset(); got != 0 {
		t.Fatalf("ClockOffset after cached response = %v, want 0", got)
	}

	// Fresh authoritative store response updates clock offset.
	serverTime := baseLocal.Add(95 * time.Second)
	if ok := c.SyncClockFromResponse("https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/subPlaybackDispatch", http.Header{
		"Date": {serverTime.Format(http.TimeFormat)},
	}); !ok {
		t.Fatal("expected authoritative response to update clock")
	}
	if got := c.ClockOffset(); got != 95*time.Second {
		t.Fatalf("ClockOffset = %v, want 95s", got)
	}
	if got := c.ServerNow(); !got.Equal(serverTime) {
		t.Fatalf("ServerNow = %v, want %v", got, serverTime)
	}

	// Subsequent stale CDN hit must preserve existing authoritative offset.
	if ok := c.SyncClockFromResponse("https://play.itunes.apple.com/test", http.Header{
		"Date":    {baseLocal.Add(-10 * time.Minute).Format(http.TimeFormat)},
		"X-Cache": {"HIT"},
	}); ok {
		t.Fatal("expected X-Cache HIT to be rejected")
	}
	if got := c.ClockOffset(); got != 95*time.Second {
		t.Fatalf("ClockOffset clobbered to %v, want 95s", got)
	}
}
