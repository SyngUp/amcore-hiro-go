// Package videoloop serves decrypted HLS fMP4 and Classic MP4 music videos
// on ephemeral 127.0.0.1 loopback URLs for native system video players.
// On js targets, ServeHLS and ServeClassic return errors.ErrUnsupported.
package videoloop

import (
	"net/http"
	"time"

	"github.com/SyngUp/amcore-hiro-go/classic"
	"github.com/SyngUp/amcore-hiro-go/hls/fmp4"
	"github.com/SyngUp/amcore-hiro-go/subtitles"
)

// HLSOptions configures [ServeHLS].
type HLSOptions struct {
	HTTPClient *http.Client
	InitCache  *fmp4.InitCache
	StartAt    time.Duration
	// OnCaptions receives monotonically updated CEA-608 CC1 cue snapshots.
	// Callbacks are serialized and never invoked after stop returns.
	// Callers must not invoke stop synchronously from inside OnCaptions.
	OnCaptions func([]subtitles.Cue)
	// OnMediaOrigin receives the observed media-track presentation origin.
	// Callbacks are serialized and never invoked after stop returns.
	// Callers must not invoke stop synchronously from inside OnMediaOrigin.
	OnMediaOrigin func(time.Duration)
}

// ClassicOptions configures [ServeClassic].
type ClassicOptions struct {
	MediaURL   string
	FileSize   int64
	Keys       map[string]classic.TrackKey
	HTTPClient *http.Client
	InitCache  *fmp4.InitCache
}
