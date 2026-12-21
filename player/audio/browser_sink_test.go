package audio

import (
	"testing"
	"time"
)

func TestIsWebKitBrowser(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		vendor string
		ua     string
		want   bool
	}{
		{
			name:   "macOS Safari",
			vendor: "Apple Computer, Inc.",
			ua:     "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/27.2 Safari/605.1.15",
			want:   true,
		},
		{
			name:   "iPadOS Safari desktop UA",
			vendor: "Apple Computer, Inc.",
			ua:     "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/27.2 Safari/605.1.15",
			want:   true,
		},
		{
			name:   "iOS Safari",
			vendor: "Apple Computer, Inc.",
			ua:     "Mozilla/5.0 (iPhone; CPU iPhone OS 18_3 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.3 Mobile/15E148 Safari/604.1",
			want:   true,
		},
		{
			name:   "iOS Chrome (WebKit)",
			vendor: "Apple Computer, Inc.",
			ua:     "Mozilla/5.0 (iPhone; CPU iPhone OS 18_3 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/135.0.0.0 Mobile/15E148 Safari/604.1",
			want:   true,
		},
		{
			name:   "Safari empty vendor fallback",
			vendor: "",
			ua:     "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/27.2 Safari/605.1.15",
			want:   true,
		},
		{
			name:   "macOS Chrome",
			vendor: "Google Inc.",
			ua:     "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/135.0.0.0 Safari/537.36",
			want:   false,
		},
		{
			name:   "Windows Edge",
			vendor: "Google Inc.",
			ua:     "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/135.0.0.0 Safari/537.36 Edg/135.0.0.0",
			want:   false,
		},
		{
			name:   "Android Chrome",
			vendor: "Google Inc.",
			ua:     "Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/135.0.0.0 Mobile Safari/537.36",
			want:   false,
		},
		{
			name:   "Firefox",
			vendor: "",
			ua:     "Mozilla/5.0 (X11; Linux x86_64; rv:137.0) Gecko/20100101 Firefox/137.0",
			want:   false,
		},
	}
	for _, tc := range cases {
		if got := isWebKitBrowser(tc.vendor, tc.ua); got != tc.want {
			t.Errorf("%s: isWebKitBrowser(%q, %q) = %v, want %v", tc.name, tc.vendor, tc.ua, got, tc.want)
		}
	}
}

type parkingDevice struct {
	*haltingDevice
	parked chan bool
}

func (d *parkingDevice) setParked(paused bool) {
	d.parked <- paused
}

func TestParkerNotifiedOnPauseNotSeek(t *testing.T) {
	devs := make(chan *parkingDevice, 2)
	outputTo(t, func(int) device {
		d := &parkingDevice{newHaltingDevice(), make(chan bool, 8)}
		devs <- d
		return d
	})
	p := NewSound(defaultRate, 1, rising(defaultRate)).NewPlayer()
	t.Cleanup(p.Close)
	p.Play()
	dev := waitFor(t, "the output to open", devs)
	dev.waitWrites(t, 4)

	// SeekAtOnce flushes the device but keeps the voice playing, so park must
	// not be triggered during a seek.
	<-dev.park
	if !p.SeekAtOnce(200 * time.Millisecond) {
		t.Fatal("SeekAtOnce returned false for flushing device")
	}
	dev.resume <- struct{}{}
	waitFor(t, "seek flush", dev.flushed)
	dev.waitWrites(t, dev.count()+2)
	select {
	case v := <-dev.parked:
		t.Fatalf("unexpected setParked(%v) during SeekAtOnce", v)
	default:
	}

	// PauseAtOnce flushes and enters parked wait: setParked(true) fires once.
	<-dev.park
	if !p.PauseAtOnce() {
		t.Fatal("PauseAtOnce returned false for flushing device")
	}
	dev.resume <- struct{}{}
	waitFor(t, "pause flush", dev.flushed)
	if paused := waitFor(t, "setParked(true)", dev.parked); !paused {
		t.Fatal("expected setParked(true) on pause")
	}

	// Resuming exits parked wait: setParked(false) fires once.
	p.Play()
	if paused := waitFor(t, "setParked(false)", dev.parked); paused {
		t.Fatal("expected setParked(false) on resume")
	}
}
