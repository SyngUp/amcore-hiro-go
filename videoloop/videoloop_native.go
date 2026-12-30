//go:build !js

package videoloop

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/classic"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/hls/fmp4"
	"github.com/SyngUp/amcore-hiro-go/schedule"
	"github.com/SyngUp/amcore-hiro-go/subtitles"
)

const (
	videoPrerollBudget      = 16 << 20
	audioPrerollBudget      = 2 << 20
	prerollMaxParts         = 8
	prerollTTL              = 8 * time.Second
	maxConcurrentCDNReads   = 4
	classicPrefixCacheLimit = 1 << 20
)

// ServeHLS serves decrypted dual-track fMP4 HLS VOD playlists and media
// segments on an ephemeral 127.0.0.1 loopback URL under an unguessable random
// prefix so a native system video player owns A/V sync and seeking.
func ServeHLS(ctx context.Context, plan *fmp4.Plan, opts HLSOptions) (string, func(), error) {
	if plan == nil {
		return "", nil, errors.New("videoloop: missing HLS plan")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}

	srvCtx, srvCancel := context.WithCancel(ctx)
	reader, err := fmp4.OpenWithOptions(srvCtx, plan, fmp4.OpenOptions{
		HTTPClient: opts.HTTPClient,
		InitCache:  opts.InitCache,
	})
	if err != nil {
		srvCancel()
		return "", nil, err
	}

	var startSec float64
	if total := reader.Duration(); opts.StartAt > 2*time.Second && total > 2*time.Second {
		clamped := min(opts.StartAt, total-time.Second)
		if clamped > 2*time.Second {
			startSec = clamped.Seconds()
		}
	}

	var startTag string
	if startSec > 0 {
		startTag = fmt.Sprintf("#EXT-X-START:TIME-OFFSET=%.3f,PRECISE=YES\n", startSec)
	}
	master := fmt.Sprintf(`#EXTM3U
#EXT-X-VERSION:7
%s#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="Default",DEFAULT=YES,AUTOSELECT=YES,URI="audio/index.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=%d,CODECS="%s,%s",AUDIO="audio"
video/index.m3u8
`, startTag, max(1, plan.Bandwidth), plan.Video.Codec, plan.Audio.Codec)

	mux := http.NewServeMux()
	servePlaylist := func(route, body string) {
		mux.HandleFunc("GET "+route, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			http.ServeContent(w, r, "index.m3u8", time.Time{}, strings.NewReader(body))
		})
	}
	servePlaylist("/master.m3u8", master)

	slots := make(chan struct{}, maxConcurrentCDNReads)
	emitter := &captionEmitter{
		video:         reader.Video,
		onCaptions:    opts.OnCaptions,
		onMediaOrigin: opts.OnMediaOrigin,
	}

	readSegment := func(src *fmp4.TrackReader, rctx context.Context, i int) ([]byte, error) {
		select {
		case slots <- struct{}{}:
		case <-rctx.Done():
			return nil, rctx.Err()
		}
		defer func() { <-slots }()
		if err := srvCtx.Err(); err != nil {
			return nil, err
		}
		return src.Read(rctx, i)
	}

	guardedRead := func(name string, src *fmp4.TrackReader) func(context.Context, int) ([]byte, error) {
		return func(rctx context.Context, i int) ([]byte, error) {
			data, rerr := readSegment(src, rctx, i)
			if rerr != nil {
				return nil, rerr
			}
			if name == "video" {
				emitter.collect(i, data)
			}
			return data, nil
		}
	}

	serveTrack := func(name string, track fmp4.Track, src *fmp4.TrackReader, window *prerollWindow) {
		root := "/" + name + "/"
		read := guardedRead(name, src)
		servePlaylist(root+"index.m3u8", vodPlaylist(track, startSec))
		mux.HandleFunc("GET "+root+"init.mp4", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", name+"/mp4")
			http.ServeContent(w, r, "init.mp4", time.Time{}, bytes.NewReader(src.Init()))
		})
		mux.HandleFunc("GET "+root+"{segment}", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			n, ok := strings.CutSuffix(r.PathValue("segment"), ".m4s")
			i, err := strconv.Atoi(n)
			if !ok || err != nil || i < 0 || i >= len(track.Segments) {
				http.NotFound(w, r)
				return
			}
			data, err := window.read(r.Context(), i, read)
			if err != nil {
				http.Error(w, "media segment unavailable", http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", name+"/mp4")
			http.ServeContent(w, r, n+".m4s", time.Time{}, bytes.NewReader(data))
		})
	}

	videoWin := &prerollWindow{srvCtx: srvCtx, budget: videoPrerollBudget}
	audioWin := &prerollWindow{srvCtx: srvCtx, budget: audioPrerollBudget}
	serveTrack("video", plan.Video, reader.Video, videoWin)
	serveTrack("audio", plan.Audio, reader.Audio, audioWin)

	url, closeServer, err := startLoopbackServer(srvCtx, mux, "master.m3u8")
	if err != nil {
		srvCancel()
		return "", nil, err
	}

	expire := func() {
		videoWin.expire()
		audioWin.expire()
	}
	timer := time.AfterFunc(prerollTTL, expire)

	var prefetchWG sync.WaitGroup
	shutdown := sync.OnceFunc(func() {
		emitter.close()
		srvCancel()
		timer.Stop()
		expire()
		closeServer()
	})
	unregister := context.AfterFunc(ctx, shutdown)
	stop := sync.OnceFunc(func() {
		unregister()
		shutdown()
		prefetchWG.Wait()
		videoWin.wait()
		audioWin.wait()
		emitter.waitClosed()
	})
	if err := ctx.Err(); err != nil {
		stop()
		return "", nil, err
	}

	if startSec > 0 {
		prefetch := func(name string, track fmp4.Track, src *fmp4.TrackReader, window *prerollWindow) {
			idx := trackSegmentAt(track, startSec)
			if idx < 0 || idx >= len(track.Segments) {
				return
			}
			read := guardedRead(name, src)
			prefetchWG.Go(func() {
				_, _ = window.read(srvCtx, idx, read)
			})
		}
		prefetch("video", plan.Video, reader.Video, videoWin)
		prefetch("audio", plan.Audio, reader.Audio, audioWin)
	}

	return url, stop, nil
}

// ServeClassic serves an on-demand decrypted Classic MP4 stream over HTTP 206
// Range responses on an ephemeral 127.0.0.1 loopback URL under an unguessable
// random prefix.
func ServeClassic(ctx context.Context, opts ClassicOptions) (string, func(), error) {
	if strings.TrimSpace(opts.MediaURL) == "" || opts.FileSize <= 0 || len(opts.Keys) == 0 {
		return "", nil, errors.New("videoloop: classic loopback requires MediaURL, FileSize, and Keys")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}

	srvCtx, srvCancel := context.WithCancel(ctx)
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 0}
	}

	var src classic.RangeSource = classic.HTTPRangeSource{
		Client: hc,
		URL:    opts.MediaURL,
	}
	if opts.InitCache != nil {
		src = cachedPrefixRangeSource{
			base:  src,
			url:   opts.MediaURL,
			cache: opts.InitCache,
		}
	}

	rar, err := classic.OpenRandomAccess(srvCtx, src, opts.FileSize, opts.Keys, classic.RandomAccessOptions{})
	if err != nil {
		srvCancel()
		return "", nil, err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /mv.mp4", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "mv.mp4", time.Time{}, rar.NewReadSeeker(r.Context()))
	})

	url, closeServer, err := startLoopbackServer(srvCtx, mux, "mv.mp4")
	if err != nil {
		srvCancel()
		return "", nil, err
	}

	shutdown := sync.OnceFunc(func() {
		srvCancel()
		closeServer()
	})
	unregister := context.AfterFunc(ctx, shutdown)
	stop := sync.OnceFunc(func() {
		unregister()
		shutdown()
	})
	if err := ctx.Err(); err != nil {
		stop()
		return "", nil, err
	}
	return url, stop, nil
}

type cachedPrefixRangeSource struct {
	base  classic.RangeSource
	url   string
	cache *fmp4.InitCache
}

func (s cachedPrefixRangeSource) ReadRange(ctx context.Context, offset, length int64) ([]byte, error) {
	if s.cache != nil && offset >= 0 && offset < classicPrefixCacheLimit && length > 0 && length <= classicPrefixCacheLimit {
		return s.cache.Read(ctx, s.url, &hls.ByteRange{
			Offset:    offset,
			Length:    length,
			HasOffset: true,
		}, func() ([]byte, error) {
			return s.base.ReadRange(ctx, offset, length)
		})
	}
	return s.base.ReadRange(ctx, offset, length)
}

func startLoopbackServer(srvCtx context.Context, handler http.Handler, name string) (string, func(), error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	prefix := "/" + rand.Text()
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		handler.ServeHTTP(w, r)
	})
	mux := http.NewServeMux()
	mux.Handle(prefix+"/", http.StripPrefix(prefix, wrapped))
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return srvCtx },
	}
	go srv.Serve(ln)

	closeServer := sync.OnceFunc(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return "http://" + ln.Addr().String() + prefix + "/" + name, closeServer, nil
}

func vodPlaylist(track fmp4.Track, startSec float64) string {
	var maxDur float64
	for _, seg := range track.Segments {
		dur := seg.Duration
		if dur <= 0 {
			dur = 6
		}
		if dur > maxDur {
			maxDur = dur
		}
	}
	target := max(1, int(math.Ceil(maxDur)))
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", target)
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n")
	if startSec > 0 {
		fmt.Fprintf(&b, "#EXT-X-START:TIME-OFFSET=%.3f,PRECISE=YES\n", startSec)
	}
	b.WriteString("#EXT-X-MAP:URI=\"init.mp4\"\n")
	for i, seg := range track.Segments {
		dur := seg.Duration
		if dur <= 0 {
			dur = 6
		}
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n%d.m4s\n", dur, i)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

func trackSegmentAt(track fmp4.Track, sec float64) int {
	if len(track.Segments) == 0 || sec <= 0 {
		return 0
	}
	var elapsed float64
	for i, seg := range track.Segments {
		next := elapsed + seg.Duration
		if sec < next {
			return i
		}
		elapsed = next
	}
	return len(track.Segments) - 1
}

type prerollWindow struct {
	srvCtx  context.Context
	budget  int
	flights schedule.FlightGroup[int, []byte]

	mu      sync.Mutex
	expired bool
	used    int
	parts   []prerollPart
}

type prerollPart struct {
	index int
	data  []byte
}

func (w *prerollWindow) expire() {
	w.mu.Lock()
	w.expired = true
	w.parts = nil
	w.used = 0
	w.mu.Unlock()
}

func (w *prerollWindow) wait() {
	w.flights.Wait()
}

func (w *prerollWindow) lookup(i int) ([]byte, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.expired {
		return nil, false
	}
	for _, p := range w.parts {
		if p.index == i {
			return p.data, true
		}
	}
	return nil, false
}

func (w *prerollWindow) store(i int, data []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.expired || len(data) == 0 || cap(data) > w.budget {
		return
	}
	if slices.ContainsFunc(w.parts, func(p prerollPart) bool { return p.index == i }) {
		return
	}
	for len(w.parts) >= prerollMaxParts || (len(w.parts) > 0 && w.used+cap(data) > w.budget) {
		w.used -= cap(w.parts[0].data)
		w.parts = slices.Delete(w.parts, 0, 1)
	}
	if w.used+cap(data) > w.budget {
		return
	}
	w.parts = append(w.parts, prerollPart{index: i, data: data})
	w.used += cap(data)
}

func (w *prerollWindow) read(ctx context.Context, i int, fetch func(context.Context, int) ([]byte, error)) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if w.srvCtx != nil {
		if err := w.srvCtx.Err(); err != nil {
			return nil, err
		}
	}
	if data, ok := w.lookup(i); ok {
		return data, nil
	}
	return w.flights.Do(ctx, i, func(flightCtx context.Context) ([]byte, error) {
		if data, ok := w.lookup(i); ok {
			return data, nil
		}
		reqCtx := flightCtx
		if w.srvCtx != nil {
			if err := w.srvCtx.Err(); err != nil {
				return nil, err
			}
			var reqCancel context.CancelFunc
			reqCtx, reqCancel = context.WithCancel(flightCtx)
			stopWatch := context.AfterFunc(w.srvCtx, reqCancel)
			defer stopWatch()
			defer reqCancel()
		}
		data, err := fetch(reqCtx, i)
		if err == nil && len(data) > 0 && cap(data) <= w.budget && reqCtx.Err() == nil {
			w.store(i, data)
		}
		return data, err
	})
}

type captionEmitter struct {
	video         *fmp4.TrackReader
	onCaptions    func([]subtitles.Cue)
	onMediaOrigin func(time.Duration)

	mu             sync.Mutex
	closed         bool
	collector      subtitles.CC1Collector
	lastOriginSent bool
	lastOrigin     time.Duration
	pendingOrigin  time.Duration
	originDirty    bool
	pendingCues    []subtitles.Cue
	cuesDirty      bool

	deliverMu sync.Mutex
}

func (e *captionEmitter) close() {
	e.mu.Lock()
	e.closed = true
	e.originDirty = false
	e.cuesDirty = false
	e.pendingCues = nil
	e.mu.Unlock()
}

func (e *captionEmitter) waitClosed() {
	e.deliverMu.Lock()
	e.deliverMu.Unlock()
}

func (e *captionEmitter) collect(segIdx int, decrypted []byte) {
	if (e.onCaptions == nil && e.onMediaOrigin == nil) || len(decrypted) == 0 {
		return
	}
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if closed {
		return
	}

	fragOrigin, hasFragOrigin := e.video.SegmentOrigin(decrypted)
	var pkts []subtitles.CEA608Packet
	if e.onCaptions != nil {
		if extracted, err := e.video.ExtractCC1(decrypted); err == nil && len(extracted) > 0 {
			pkts = extracted
		}
	}
	if !hasFragOrigin && len(pkts) == 0 {
		return
	}

	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	var cues []subtitles.Cue
	if hasFragOrigin {
		cues = e.collector.ObserveOriginWithDuration(
			segIdx,
			e.video.SegmentStart(segIdx),
			e.video.SegmentDuration(segIdx),
			fragOrigin,
		)
		if e.onMediaOrigin != nil {
			if origin, has := e.collector.Origin(); has {
				if !e.lastOriginSent || origin != e.lastOrigin {
					e.pendingOrigin = origin
					e.originDirty = true
				} else {
					e.originDirty = false
				}
			}
		}
	}
	if e.onCaptions != nil {
		if len(pkts) > 0 {
			cues = e.collector.Add(segIdx, pkts)
		}
		if len(cues) > 0 {
			e.pendingCues = cues
			e.cuesDirty = true
		}
	}
	shouldDeliver := e.originDirty || e.cuesDirty
	e.mu.Unlock()

	if !shouldDeliver {
		return
	}
	e.deliver()
}

func (e *captionEmitter) deliver() {
	e.deliverMu.Lock()
	defer e.deliverMu.Unlock()

	for {
		e.mu.Lock()
		if e.closed {
			e.mu.Unlock()
			return
		}
		var (
			sendOrigin bool
			origin     time.Duration
			sendCues   bool
			cues       []subtitles.Cue
		)
		if e.originDirty {
			origin = e.pendingOrigin
			e.originDirty = false
			e.lastOriginSent = true
			e.lastOrigin = origin
			sendOrigin = true
		}
		if e.cuesDirty {
			cues = e.pendingCues
			e.pendingCues = nil
			e.cuesDirty = false
			sendCues = true
		}
		e.mu.Unlock()

		if !sendOrigin && !sendCues {
			return
		}
		if sendOrigin && e.onMediaOrigin != nil {
			e.onMediaOrigin(origin)
		}
		if sendCues && e.onCaptions != nil {
			if sendOrigin {
				e.mu.Lock()
				if e.closed {
					e.mu.Unlock()
					return
				}
				if e.cuesDirty {
					cues = e.pendingCues
					e.pendingCues = nil
					e.cuesDirty = false
				}
				e.mu.Unlock()
			}
			e.onCaptions(cues)
		}
	}
}
