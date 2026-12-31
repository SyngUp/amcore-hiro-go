package cdnhttp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SyngUp/amcore-hiro-go/internal/bufferpool"
	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
	"github.com/SyngUp/amcore-hiro-go/schedule"
)

const (
	// DefaultPerTrackSegments caps concurrent Range streams for one file.
	DefaultPerTrackSegments = 4

	// DefaultMinSegmentedBytes skips segmented Range transfers for payloads
	// smaller than 16 MiB so they complete on the initial GET with zero extra
	// requests or buffering.
	DefaultMinSegmentedBytes int64 = 16 << 20
	// MediumSegmentedBytes switches from 4 MiB chunks (16-32 MiB) to 8 MiB
	// chunks (>= 32 MiB) to amortize per-request RTTs.
	MediumSegmentedBytes     int64 = 32 << 20
	SmallSegmentChunkBytes   int64 = 4 << 20
	DefaultSegmentChunkBytes int64 = 8 << 20

	// DefaultGlobalSegmentBudget bounds total out-of-order buffered segment
	// bytes across all concurrent downloads. Head-of-line chunks bypass this
	// budget so no download can deadlock behind buffered ahead chunks.
	DefaultGlobalSegmentBudget int64 = 64 << 20

	// DefaultMaxGlobalExtraConns caps process-wide extra Range connections
	// shared across downloads beyond each download's primary connection.
	DefaultMaxGlobalExtraConns = 12

	// DefaultMaxGlobalHedges caps process-wide concurrent speculative tail-hedge
	// requests to prevent connection storms on slow links.
	DefaultMaxGlobalHedges = 4

	// DefaultStallTimeout aborts a media download when no body bytes arrive for
	// this duration.
	DefaultStallTimeout = 60 * time.Second

	// DefaultCheckpointSyncBytes is how many bytes a checkpoint download appends
	// between fsyncs.
	DefaultCheckpointSyncBytes int64 = 16 << 20

	// DefaultMaxMemoryDownloadBytes bounds DownloadToMemory when maxBytes <= 0.
	DefaultMaxMemoryDownloadBytes int64 = 512 << 20

	segmentMaxRetries      = 3
	maxSegmentStallTimeout = 30 * time.Second
	transferBufferBytes    = 256 << 10

	// Channel 1 (relative straggler) tail-hedge defaults:
	defaultHedgeMinAge        = 4 * time.Second
	defaultHedgeRateWindow    = 3 * time.Second
	defaultHedgeMinRemaining  = 256 << 10 // 256 KiB
	defaultHedgeSlowRatio     = 0.15
	defaultHedgeMinETA        = 4 * time.Second
	defaultHedgeETAMultiplier = 3.0
	defaultHedgePollInterval  = 500 * time.Millisecond

	// Channel 2 (tail / head-of-line safety net) tail-hedge defaults:
	defaultHedgeSilentGap      = 5 * time.Second
	defaultHedgeTrickleWindow  = 6 * time.Second
	defaultHedgeTrickleMinRate = 16 << 10 // 16 KiB/s
)

var (
	// errHedgeSuperseded cancels the original stream once a speculative hedge
	// finishes the remaining bytes first. Intentionally does NOT wrap
	// ErrTransferStalled so EdgeTransport does not penalize a healthy edge IP.
	errHedgeSuperseded = errors.New("cdnhttp: segment superseded by hedged request")
	// errHedgeCanceled cancels a speculative hedge when the original stream
	// finishes first or the transfer stops.
	errHedgeCanceled = errors.New("cdnhttp: hedged request canceled")
)

// ProgressFunc receives monotonic byte progress (done, total). Total is 0 when
// the upstream size is unknown.
type ProgressFunc func(done, total int64)

// ByteBudget is a context-aware weighted byte semaphore used to bound
// out-of-order segment buffers across concurrent downloads. Head-of-line chunks
// inside [SegmentedDownloader] bypass the budget to prevent deadlocks.
type ByteBudget struct {
	mu           sync.Mutex
	avail        int64
	maxCap       int64
	waiters      []*budgetWaiter
	waiterGrants int64
}

type budgetWaiter struct {
	need  int64
	ready chan struct{}
}

// NewByteBudget creates a [ByteBudget] with the given byte capacity (<= 0
// defaults to [DefaultGlobalSegmentBudget]).
func NewByteBudget(capacity int64) *ByteBudget {
	if capacity <= 0 {
		capacity = DefaultGlobalSegmentBudget
	}
	return &ByteBudget{avail: capacity, maxCap: capacity}
}

// Capacity returns the total byte capacity of b.
func (b *ByteBudget) Capacity() int64 {
	if b == nil {
		return 0
	}
	return b.maxCap
}

// Available returns the currently unreserved byte count in b.
func (b *ByteBudget) Available() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	avail := b.avail
	b.mu.Unlock()
	return avail
}

// Waiting reports the number of outstanding requests queued for bytes.
// It is for admission decisions only. Acquire still enforces the budget.
func (b *ByteBudget) Waiting() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.waiters)
}

// TryAcquire reserves n bytes immediately if capacity is free and no waiter is
// queued ahead. Oversized requests are clamped to b.Capacity().
func (b *ByteBudget) TryAcquire(n int64) (int64, bool) {
	if b == nil || n <= 0 {
		return 0, true
	}
	if n > b.maxCap {
		n = b.maxCap
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.waiters) == 0 && b.avail >= n {
		b.avail -= n
		return n, true
	}
	return 0, false
}

// Acquire blocks until n bytes (clamped to b.Capacity()) are reserved or ctx is
// canceled. Waiters are served in FIFO order.
func (b *ByteBudget) Acquire(ctx context.Context, n int64) (int64, error) {
	if b == nil || n <= 0 {
		return 0, nil
	}
	if n > b.maxCap {
		n = b.maxCap
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	b.mu.Lock()
	if len(b.waiters) == 0 && b.avail >= n {
		b.avail -= n
		b.mu.Unlock()
		return n, nil
	}
	w := &budgetWaiter{need: n, ready: make(chan struct{})}
	b.waiters = append(b.waiters, w)
	b.mu.Unlock()

	select {
	case <-w.ready:
		if err := ctx.Err(); err != nil {
			b.Release(n)
			return 0, err
		}
		return n, nil
	case <-ctx.Done():
		b.mu.Lock()
		removed := false
		for i, cur := range b.waiters {
			if cur == w {
				copy(b.waiters[i:], b.waiters[i+1:])
				b.waiters[len(b.waiters)-1] = nil
				b.waiters = b.waiters[:len(b.waiters)-1]
				removed = true
				break
			}
		}
		if removed {
			b.notifyLocked()
			b.mu.Unlock()
			return 0, ctx.Err()
		}
		// Granted concurrently while ctx expired; return bytes immediately.
		b.avail = min(b.avail+n, b.maxCap)
		b.notifyLocked()
		b.mu.Unlock()
		return 0, ctx.Err()
	}
}

// Release returns n previously acquired bytes to b and wakes queued waiters.
func (b *ByteBudget) Release(n int64) {
	if b == nil || n <= 0 {
		return
	}
	b.mu.Lock()
	b.avail = min(b.avail+n, b.maxCap)
	b.notifyLocked()
	b.mu.Unlock()
}

func (b *ByteBudget) notifyLocked() {
	for len(b.waiters) > 0 {
		head := b.waiters[0]
		if b.avail < head.need {
			break
		}
		b.avail -= head.need
		b.waiters[0] = nil
		b.waiters = b.waiters[1:]
		b.waiterGrants++
		close(head.ready)
	}
	if len(b.waiters) == 0 {
		b.waiters = nil
	}
}

// HedgePolicy configures dual-channel non-destructive tail hedging for
// [SegmentedDownloader]. Zero fields fall back to production defaults unless
// Disabled is true.
type HedgePolicy struct {
	Disabled       bool
	MinAge         time.Duration
	RateWindow     time.Duration
	MinRemaining   int64
	SlowRatio      float64
	MinETA         time.Duration
	ETAMultiplier  float64
	PollInterval   time.Duration
	SilentGap      time.Duration
	TrickleWindow  time.Duration
	TrickleMinRate float64
}

func (p HedgePolicy) withDefaults() HedgePolicy {
	if p.Disabled {
		return p
	}
	if p.MinAge <= 0 {
		p.MinAge = defaultHedgeMinAge
	}
	if p.RateWindow <= 0 {
		p.RateWindow = defaultHedgeRateWindow
	}
	if p.MinRemaining <= 0 {
		p.MinRemaining = defaultHedgeMinRemaining
	}
	if p.SlowRatio <= 0 {
		p.SlowRatio = defaultHedgeSlowRatio
	}
	if p.MinETA <= 0 {
		p.MinETA = defaultHedgeMinETA
	}
	if p.ETAMultiplier <= 0 {
		p.ETAMultiplier = defaultHedgeETAMultiplier
	}
	if p.PollInterval <= 0 {
		p.PollInterval = defaultHedgePollInterval
	}
	if p.SilentGap <= 0 {
		p.SilentGap = defaultHedgeSilentGap
	}
	if p.TrickleWindow <= 0 {
		p.TrickleWindow = defaultHedgeTrickleWindow
	}
	if p.TrickleMinRate <= 0 {
		p.TrickleMinRate = defaultHedgeTrickleMinRate
	}
	return p
}

// SegmentedOptions configures [NewSegmentedDownloader].
type SegmentedOptions struct {
	// Client is the HTTP client used for transfers. When nil, Edge.Client() is
	// used if Edge is set; otherwise a new default EdgeTransport client is created.
	Client *http.Client
	// Edge optionally provides the EdgeTransport when Client is nil.
	Edge *EdgeTransport
	// PerTrack caps concurrent Range streams per file (<= 0 defaults to 4;
	// 1 disables multi-segment Range splitting).
	PerTrack int
	// MinBytes is the minimum remaining payload size eligible for segmentation
	// (<= 0 defaults to 16 MiB). Smaller payloads stay on a single stream.
	MinBytes int64
	// ChunkBytes overrides adaptive chunk sizing (0 uses 4 MiB for 16-32 MiB
	// and 8 MiB for >= 32 MiB).
	ChunkBytes int64
	// StallTimeout bounds idle time without body bytes (0 defaults to 60s;
	// negative disables stall detection).
	StallTimeout time.Duration
	// SyncEvery fsyncs the checkpoint every N appended bytes (0 defaults to
	// 16 MiB; negative syncs only on close).
	SyncEvery int64
	// ExtraConns is the global extra Range connection semaphore shared across
	// concurrent downloads (nil allocates one with DefaultMaxGlobalExtraConns).
	ExtraConns *schedule.Semaphore
	// HedgeConns is the global speculative tail-hedge connection semaphore
	// (nil allocates one with DefaultMaxGlobalHedges).
	HedgeConns *schedule.Semaphore
	// ByteBudget is the global out-of-order segment memory budget shared across
	// concurrent downloads (nil allocates one with DefaultGlobalSegmentBudget).
	ByteBudget *ByteBudget
	// Hedge configures dual-channel non-destructive tail hedging.
	Hedge HedgePolicy
	// Logger optionally logs debug summaries of segmented transfers.
	Logger *slog.Logger
	// RetryBackoff optionally overrides per-chunk retry backoff delay.
	RetryBackoff func(attempt int, retryAfter time.Duration) time.Duration
}

// DownloadOptions configures a single [SegmentedDownloader.DownloadToFile] call.
type DownloadOptions struct {
	// TryParallel optionally admits a group of extra Range workers. Called
	// without locks at chunk boundaries and on slow primary progress.
	// Return nil without blocking to keep streaming the primary and retry at
	// a later opportunity. Remaining includes the current chunk. A non-nil
	// release runs once after workers drain, including on error or
	// cancellation. Nil policy admits immediately.
	TryParallel func(remaining, chunkBytes int64, workers int) (release func())
	// AllowEarlyTailHedge optionally allows an earlier relative-rate check
	// when one chunk remains after at least three clean sibling transfers.
	// Called without locks from a watcher. Return promptly. Nil keeps the
	// normal timings. The shared hedge limit and backpressure still apply.
	AllowEarlyTailHedge func() bool
	// MetaPath overrides the sidecar ResumeState JSON path (defaults to destPath+".json").
	MetaPath string
	// OnProgress optionally receives monotonic byte progress updates.
	OnProgress ProgressFunc
	// OnStreamReady is optionally called once response headers are validated and
	// the checkpoint file is opened, before the first body byte is written.
	// SegmentedDownloader publishes bytes to the stream as they are written to
	// the OS file descriptor and calls MarkEOF() before the final fsync.
	OnStreamReady func(stream *CheckpointStream)
}

// DownloadResult summarizes a completed [SegmentedDownloader.DownloadToFile].
type DownloadResult struct {
	Path          string
	Written       int64
	Total         int64
	ResumedFrom   int64
	Segmented     bool
	HedgesStarted int
	HedgesWon     int
	HedgesFailed  int
	ChunkRetries  int
	PeerIPs       []string
}

// SegmentedDownloader downloads media payloads with adaptive single-stream /
// multi-segment Range splitting, dual-channel non-destructive tail hedging,
// strong If-Range/Content-Range validation, global connection and memory
// backpressure, and crash-safe fsync resume checkpoints.
type SegmentedDownloader struct {
	client       *http.Client
	perTrack     int
	minBytes     int64
	chunkBytes   int64
	stallTimeout time.Duration
	syncEvery    int64
	extraConns   *schedule.Semaphore
	hedgeConns   *schedule.Semaphore
	byteBudget   *ByteBudget
	hedge        HedgePolicy
	logger       *slog.Logger
	retryBackoff func(attempt int, retryAfter time.Duration) time.Duration
}

// NewSegmentedDownloader creates a [SegmentedDownloader] from opts.
func NewSegmentedDownloader(opts SegmentedOptions) *SegmentedDownloader {
	client := opts.Client
	if client == nil {
		if opts.Edge != nil {
			client = opts.Edge.Client()
		} else {
			client = NewEdgeTransport(EdgeTransportOptions{}).Client()
		}
	}
	perTrack := opts.PerTrack
	if perTrack <= 0 {
		perTrack = DefaultPerTrackSegments
	}
	minBytes := opts.MinBytes
	if minBytes <= 0 {
		minBytes = DefaultMinSegmentedBytes
	}
	stall := opts.StallTimeout
	if stall == 0 {
		stall = DefaultStallTimeout
	} else if stall < 0 {
		stall = 0
	}
	syncEvery := opts.SyncEvery
	if syncEvery == 0 {
		syncEvery = DefaultCheckpointSyncBytes
	} else if syncEvery < 0 {
		syncEvery = 0
	}
	extraConns := opts.ExtraConns
	if extraConns == nil {
		extraConns = schedule.NewSemaphore(DefaultMaxGlobalExtraConns)
	}
	hedgeConns := opts.HedgeConns
	if hedgeConns == nil {
		hedgeConns = schedule.NewSemaphore(DefaultMaxGlobalHedges)
	}
	budget := opts.ByteBudget
	if budget == nil {
		budget = NewByteBudget(DefaultGlobalSegmentBudget)
	}
	return &SegmentedDownloader{
		client:       client,
		perTrack:     perTrack,
		minBytes:     minBytes,
		chunkBytes:   opts.ChunkBytes,
		stallTimeout: stall,
		syncEvery:    syncEvery,
		extraConns:   extraConns,
		hedgeConns:   hedgeConns,
		byteBudget:   budget,
		hedge:        opts.Hedge,
		logger:       opts.Logger,
		retryBackoff: opts.RetryBackoff,
	}
}

func (d *SegmentedDownloader) chunkSizeFor(remaining int64) int64 {
	if d.chunkBytes > 0 {
		return d.chunkBytes
	}
	if remaining < MediumSegmentedBytes {
		return SmallSegmentChunkBytes
	}
	return DefaultSegmentChunkBytes
}

// DownloadToMemory fetches rawURL into memory in a single bounded request
// without disk checkpoints.
func (d *SegmentedDownloader) DownloadToMemory(ctx context.Context, rawURL string, maxBytes int64, onProgress ProgressFunc) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxMemoryDownloadBytes
	}
	sink := &memorySink{uri: rawURL, limit: maxBytes}
	transfer := &rangeTransfer{
		dl:         d,
		client:     d.client,
		uri:        rawURL,
		stall:      d.stallTimeout,
		sink:       sink,
		maxTotal:   maxBytes,
		onProgress: onProgress,
		beforeBody: func(meta ResumeState) error {
			sink.reserve(meta.Total)
			return nil
		},
	}
	err := transfer.attempt(ctx)
	var body *bodyError
	if errors.As(err, &body) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, body.err
	}
	if err != nil {
		return nil, err
	}
	return sink.buf.Bytes(), nil
}

// DownloadToFile downloads rawURL to destPath with crash-safe fsync checkpoint
// resume, adaptive multi-segment Range splitting, dual-channel non-destructive
// tail hedging, and optional overlapped [CheckpointStream] delivery.
func (d *SegmentedDownloader) DownloadToFile(ctx context.Context, rawURL, destPath string, opts DownloadOptions) (DownloadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	metaPath := defaultMetaPath(destPath, opts.MetaPath)
	offset, state := LoadResumeState(destPath, metaPath, rawURL)
	sink := &fileSink{
		path:      destPath,
		metaPath:  metaPath,
		n:         offset,
		syncEvery: d.syncEvery,
	}
	defer sink.close()

	buildState := func(meta ResumeState, synced int64, complete bool) ResumeState {
		return ResumeState{
			Version:      ResumeStateVersion,
			SourceHash:   SourceFingerprint(rawURL),
			ETag:         meta.ETag,
			LastModified: meta.LastModified,
			Total:        meta.Total,
			Complete:     complete,
			Synced:       synced,
		}
	}

	transfer := &rangeTransfer{
		dl:              d,
		client:          d.client,
		uri:             rawURL,
		stall:           d.stallTimeout,
		sink:            sink,
		meta:            state,
		requireComplete: true,
		onProgress:      opts.OnProgress,
		allowSegments:   d.perTrack > 1,
		tryParallel:     opts.TryParallel,
		allowEarly:      opts.AllowEarlyTailHedge,
		beforeBody: func(meta ResumeState) error {
			if err := sink.open(); err != nil {
				return err
			}
			if err := SaveResumeState(metaPath, buildState(meta, sink.Len(), false)); err != nil {
				return err
			}
			if opts.OnStreamReady != nil {
				stream := NewCheckpointStream(destPath, sink.Len(), meta.Total)
				sink.attachStream(stream)
				opts.OnStreamReady(stream)
			}
			return nil
		},
	}
	sink.onSynced = func(synced int64) {
		_ = SaveResumeState(metaPath, buildState(transfer.meta, synced, false))
	}

	snapshotResult := func(total int64) DownloadResult {
		res := DownloadResult{
			Path:        destPath,
			Written:     sink.written,
			Total:       total,
			ResumedFrom: offset,
			Segmented:   transfer.usedSegments,
		}
		if transfer.lastStats != nil {
			transfer.lastStats.mu.Lock()
			res.HedgesStarted = transfer.lastStats.hedgesStarted
			res.HedgesWon = transfer.lastStats.hedgesWon
			res.HedgesFailed = transfer.lastStats.hedgesFailed
			res.ChunkRetries = transfer.lastStats.chunkRetries
			res.PeerIPs = append([]string(nil), transfer.lastStats.peerIPs...)
			transfer.lastStats.mu.Unlock()
		}
		return res
	}

	// One restart handles stale or invalid Range responses cleanly.
	for restart := 0; restart < 2; restart++ {
		err := transfer.attempt(ctx)
		var rejected *resumeRejectedError
		if errors.As(err, &rejected) {
			sink.discard()
			transfer.meta = ResumeState{}
			continue
		}
		var segRejected *segmentRejectedError
		if errors.As(err, &segRejected) {
			sink.discard()
			transfer.meta = ResumeState{}
			if segRejected.disableSegmentation {
				transfer.allowSegments = false
			}
			continue
		}
		if err == nil {
			sink.onSynced = nil
			if flushErr := sink.flush(); flushErr != nil {
				sink.abortStream(flushErr)
				_ = sink.close()
				return snapshotResult(0), flushErr
			}
			sink.finishStream()
		} else {
			sink.abortStream(unwrapBodyError(err))
		}
		closeErr := sink.close()
		if err != nil {
			return snapshotResult(0), unwrapBodyError(err)
		}
		if closeErr != nil {
			return snapshotResult(0), closeErr
		}
		done := buildState(transfer.meta, sink.Len(), true)
		if done.Total <= 0 {
			done.Total = sink.Len()
		}
		if err := SaveResumeState(metaPath, done); err != nil {
			return snapshotResult(done.Total), err
		}
		return snapshotResult(done.Total), nil
	}
	sink.abortStream(ErrStreamReset)
	return snapshotResult(0), fmt.Errorf("cdnhttp: download %s returned an invalid range response", errorHostLabel(rawURL))
}

type rangeSink interface {
	io.Writer
	Len() int64
	Truncate() error
}

type rangeTransfer struct {
	dl              *SegmentedDownloader
	client          *http.Client
	uri             string
	stall           time.Duration
	sink            rangeSink
	meta            ResumeState
	maxTotal        int64
	requireComplete bool
	onProgress      ProgressFunc
	allowSegments   bool
	allowEarly      func() bool
	requestStart    time.Time
	tryParallel     func(remaining, chunkBytes int64, workers int) func()
	beforeBody      func(ResumeState) error
	usedSegments    bool
	lastStats       *segmentTransferStats
}

type resumeRejectedError struct{ message string }

func (e *resumeRejectedError) Error() string { return e.message }

type segmentRejectedError struct {
	disableSegmentation bool
	message             string
}

func (e *segmentRejectedError) Error() string { return e.message }

type bodyError struct {
	err       error
	resumable bool
}

func (e *bodyError) Error() string { return e.err.Error() }
func (e *bodyError) Unwrap() error { return e.err }

func unwrapBodyError(err error) error {
	var body *bodyError
	if errors.As(err, &body) {
		return body.err
	}
	return err
}

func (t *rangeTransfer) progress(done, total int64) {
	if t.onProgress == nil {
		return
	}
	t.onProgress(done, max(total, 0))
}

func acceptsByteRanges(h http.Header) bool {
	for _, v := range h.Values("Accept-Ranges") {
		for _, token := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "bytes") {
				return true
			}
		}
	}
	return false
}

func (t *rangeTransfer) shouldSegment(resp *http.Response, offset, total, rangeEnd int64) bool {
	if !t.allowSegments || t.dl == nil || t.dl.perTrack <= 1 {
		return false
	}
	if total <= 0 || offset < 0 || offset >= total {
		return false
	}
	if rangeEnd >= 0 && rangeEnd != total-1 {
		return false
	}
	remaining := total - offset
	if remaining < t.dl.minBytes {
		return false
	}
	if resp.StatusCode != http.StatusPartialContent && !acceptsByteRanges(resp.Header) {
		return false
	}
	if t.meta.Validator() == "" {
		return false
	}
	return true
}

func (t *rangeTransfer) attempt(ctx context.Context) error {
	offset := t.sink.Len()
	reqCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, t.uri, nil)
	if err != nil {
		return err
	}
	var primaryPeerIP atomic.Pointer[string]
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if info.Conn != nil && info.Conn.RemoteAddr() != nil {
				if ip := remoteAddrIP(info.Conn.RemoteAddr().String()); ip != "" {
					primaryPeerIP.Store(&ip)
				}
			}
		},
	}))
	req.Header.Set("Accept-Encoding", "identity")
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		if validator := t.meta.Validator(); validator != "" {
			req.Header.Set("If-Range", validator)
		}
	}

	if t.tryParallel != nil {
		t.requestStart = time.Now()
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return errtext.Media(err)
	}
	defer resp.Body.Close()

	var total int64
	rangeStart, rangeEnd := int64(0), int64(-1)
	switch {
	case offset > 0 && resp.StatusCode == http.StatusPartialContent:
		start, end, parsedTotal, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || start != offset || (resp.ContentLength >= 0 && resp.ContentLength != end-start+1) ||
			(t.meta.Total > 0 && t.meta.Total != parsedTotal) || t.meta.ObjectChanged(resp.Header) {
			return &resumeRejectedError{fmt.Sprintf("cdnhttp: download %s returned invalid resume range %q", errorHostLabel(t.uri), resp.Header.Get("Content-Range"))}
		}
		total = parsedTotal
		rangeStart, rangeEnd = start, end
	case offset > 0 && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		drainResponseBody(resp.Body)
		parsedTotal, ok := parseUnsatisfiedContentRange(resp.Header.Get("Content-Range"))
		if ok && parsedTotal == offset && (t.meta.Total <= 0 || t.meta.Total == parsedTotal) &&
			(!t.requireComplete || t.meta.Complete) && !t.meta.ObjectChanged(resp.Header) {
			t.meta.Total = parsedTotal
			if t.onProgress != nil {
				t.onProgress(parsedTotal, parsedTotal)
			}
			return nil
		}
		return &resumeRejectedError{fmt.Sprintf("cdnhttp: download %s could not resume at byte %d", errorHostLabel(t.uri), offset)}
	case offset > 0 && resp.StatusCode == http.StatusOK:
		if err := t.sink.Truncate(); err != nil {
			return err
		}
		offset = 0
		t.meta = ResumeState{}
		total = responseContentLength(resp.Header)
	case offset > 0:
		drainResponseBody(resp.Body)
		return NewHTTPError("cdnhttp: range", t.uri, resp, offset, -1)
	case resp.StatusCode == http.StatusPartialContent:
		start, end, parsedTotal, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || start != 0 || (resp.ContentLength >= 0 && resp.ContentLength != end-start+1) {
			return fmt.Errorf("cdnhttp: download %s returned invalid Content-Range %q", errorHostLabel(t.uri), resp.Header.Get("Content-Range"))
		}
		total = parsedTotal
		rangeStart, rangeEnd = start, end
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		drainResponseBody(resp.Body)
		return NewHTTPError("cdnhttp: download", t.uri, resp, -1, -1)
	default:
		total = responseContentLength(resp.Header)
	}

	if t.maxTotal > 0 && total > t.maxTotal {
		return fmt.Errorf("cdnhttp: download %s exceeds max size: %d bytes (max %d)", errorHostLabel(t.uri), total, t.maxTotal)
	}
	t.meta = ResumeState{
		Version:      ResumeStateVersion,
		SourceHash:   SourceFingerprint(t.uri),
		ETag:         firstNonEmpty(resp.Header.Get("ETag"), t.meta.ETag),
		LastModified: firstNonEmpty(resp.Header.Get("Last-Modified"), t.meta.LastModified),
		Total:        total,
	}
	if t.beforeBody != nil {
		if err := t.beforeBody(t.meta); err != nil {
			return err
		}
	}
	t.progress(offset, total)

	var (
		resumable   bool
		transferErr error
	)
	if t.shouldSegment(resp, offset, total, rangeEnd) {
		resumable, transferErr = t.readSegmented(ctx, reqCtx, cancel, resp.Body, offset, total, loadAtomicString(&primaryPeerIP))
		var segRejected *segmentRejectedError
		if errors.As(transferErr, &segRejected) {
			return transferErr
		}
	} else {
		resumable, transferErr = t.readBody(reqCtx, cancel, resp.Body, total)
	}
	if transferErr == nil && rangeEnd >= 0 && t.sink.Len()-offset != rangeEnd-rangeStart+1 {
		transferErr = fmt.Errorf("cdnhttp: download %s returned %d range bytes, want %d", errorHostLabel(t.uri), t.sink.Len()-offset, rangeEnd-rangeStart+1)
	}
	if transferErr == nil && total > 0 && t.sink.Len() != total {
		transferErr = fmt.Errorf("cdnhttp: download %s ended at %d of %d bytes", errorHostLabel(t.uri), t.sink.Len(), total)
	}
	if transferErr != nil {
		return &bodyError{err: transferErr, resumable: resumable}
	}
	return nil
}

func (t *rangeTransfer) readBody(reqCtx context.Context, cancel context.CancelCauseFunc, body io.Reader, total int64) (resumable bool, err error) {
	var stallTimer *time.Timer
	var resetInterval time.Duration
	var lastReset time.Time
	if t.stall > 0 {
		stallTimer = time.AfterFunc(t.stall, func() { cancel(ErrTransferStalled) })
		defer stallTimer.Stop()
		resetInterval = min(t.stall/4, time.Second)
		lastReset = time.Now()
	}
	chunk := make([]byte, transferBufferBytes)
	for {
		n, readErr := body.Read(chunk)
		if n > 0 {
			if stallTimer != nil {
				if now := time.Now(); resetInterval <= 0 || now.Sub(lastReset) >= resetInterval {
					stallTimer.Reset(t.stall)
					lastReset = now
				}
			}
			if _, err := t.sink.Write(chunk[:n]); err != nil {
				return false, err
			}
			if t.onProgress != nil && total > 0 {
				t.onProgress(t.sink.Len(), total)
			}
		}
		if readErr == io.EOF {
			return true, nil
		}
		if readErr != nil {
			if errors.Is(context.Cause(reqCtx), ErrTransferStalled) {
				return true, fmt.Errorf("cdnhttp: download %s stalled (no data for %s): %w", errorHostLabel(t.uri), t.stall, ErrTransferStalled)
			}
			return true, readErr
		}
	}
}

type segmentProgressTracker struct {
	mu        sync.Mutex
	reporting bool
	done      int64
	total     int64
	perChunk  []int64
	report    ProgressFunc
}

func newSegmentProgressTracker(offset, total int64, numChunks int, report ProgressFunc) *segmentProgressTracker {
	return &segmentProgressTracker{
		done:     offset,
		total:    total,
		perChunk: make([]int64, numChunks),
		report:   report,
	}
}

func (p *segmentProgressTracker) advance(idx int, chunkBytes int64) {
	if p == nil || p.report == nil || p.total <= 0 {
		return
	}
	p.mu.Lock()
	if chunkBytes <= p.perChunk[idx] || p.done == p.total {
		p.mu.Unlock()
		return
	}
	delta := chunkBytes - p.perChunk[idx]
	p.perChunk[idx] = chunkBytes
	p.done += min(delta, p.total-p.done)
	if p.reporting {
		p.mu.Unlock()
		return
	}

	// One caller drains the latest watermark. Check for a pending update
	// and relinquish dispatch under the same lock so none can be stranded.
	p.reporting = true
	for {
		done := p.done
		p.mu.Unlock()
		p.report(done, p.total)
		p.mu.Lock()
		if done == p.done {
			p.reporting = false
			p.mu.Unlock()
			return
		}
	}
}

type segmentTransferStats struct {
	mu              sync.Mutex
	chunkRates      []float64
	chunkDurations  []time.Duration
	slowestChunkIdx int
	slowestChunkDur time.Duration
	chunkRetries    int
	hedgesStarted   int
	earlyHedges     int
	hedgesWon       int
	hedgesFailed    int
	peerIPs         []string
	peerIPSeen      map[string]struct{}
}

func newSegmentTransferStats() *segmentTransferStats {
	return &segmentTransferStats{
		slowestChunkIdx: -1,
		peerIPSeen:      make(map[string]struct{}),
	}
}

func (s *segmentTransferStats) recordChunkDone(idx int, size int64, dur time.Duration, hedged bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if dur > s.slowestChunkDur || s.slowestChunkIdx < 0 {
		s.slowestChunkDur = dur
		s.slowestChunkIdx = idx
	}
	if !hedged && size > 0 && dur > 0 {
		s.chunkRates = append(s.chunkRates, float64(size)/dur.Seconds())
		s.chunkDurations = append(s.chunkDurations, dur)
	}
	s.mu.Unlock()
}

// For early speculation require three clean samples and exactly one
// unfinished chunk. The straggler may precede already buffered chunks.
func (s *segmentTransferStats) baseline(lastOf int) (medianRate float64, medianDur time.Duration, ok bool) {
	if s == nil {
		return 0, 0, false
	}
	s.mu.Lock()
	n := len(s.chunkRates)
	if n == 0 || (lastOf > 0 && (n < 3 || n != lastOf-1 || s.chunkRetries > 0 || s.hedgesStarted > 0)) {
		s.mu.Unlock()
		return 0, 0, false
	}
	rates := append([]float64(nil), s.chunkRates...)
	durs := append([]time.Duration(nil), s.chunkDurations...)
	s.mu.Unlock()

	slices.Sort(rates)
	slices.Sort(durs)
	return rates[n/2], durs[n/2], true
}

func (s *segmentTransferStats) recordRetry() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.chunkRetries++
	s.mu.Unlock()
}

func (s *segmentTransferStats) recordHedgeStarted(early bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.hedgesStarted++
	if early {
		s.earlyHedges++
	}
	s.mu.Unlock()
}

func (s *segmentTransferStats) recordHedgeWon() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.hedgesWon++
	s.mu.Unlock()
}

func (s *segmentTransferStats) recordHedgeFailed() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.hedgesFailed++
	s.mu.Unlock()
}

func (s *segmentTransferStats) recordPeerIP(ip string) {
	if s == nil {
		return
	}
	ip = normalizeIPString(ip)
	if ip == "" {
		return
	}
	s.mu.Lock()
	if _, exists := s.peerIPSeen[ip]; !exists && len(s.peerIPs) < 16 {
		s.peerIPSeen[ip] = struct{}{}
		s.peerIPs = append(s.peerIPs, ip)
	}
	s.mu.Unlock()
}

type rateSample struct {
	at    time.Time
	bytes int64
}

func rateOverWindow(samples []rateSample, now time.Time, window time.Duration, curBytes int64) (float64, bool) {
	for i := len(samples) - 1; i >= 0; i-- {
		dt := now.Sub(samples[i].at)
		if dt >= window {
			delta := curBytes - samples[i].bytes
			if delta < 0 {
				delta = 0
			}
			return float64(delta) / dt.Seconds(), true
		}
	}
	return 0, false
}

// At the end of a batch the host may have spare bandwidth. Halve only
// the observation time, keeping both the rate and ETA tests intact.
func (env *segmentHedgeEnv) slowRelativeToSiblings(samples []rateSample, now time.Time, age time.Duration, got, rem int64) bool {
	p := env.policy
	window := p.RateWindow
	lastOf := 0
	if age < p.MinAge {
		if env.allowEarly == nil || age < p.MinAge/2 || env.numChunks < 4 {
			return false
		}
		lastOf = env.numChunks
		window /= 2
	}
	refRate, refDur, ok := env.stats.baseline(lastOf)
	if !ok || (lastOf != 0 && age < refDur) {
		return false
	}
	rate, ok := rateOverWindow(samples, now, window, got)
	if !ok || rate >= refRate*p.SlowRatio {
		return false
	}
	minETA := max(p.MinETA, time.Duration(float64(refDur)*p.ETAMultiplier))
	return float64(rem) > rate*minETA.Seconds() && (lastOf == 0 || env.allowEarly())
}

func (env *segmentHedgeEnv) shouldTriggerHedge(
	samples []rateSample,
	now, startedAt, lastData time.Time,
	got, want int64,
	isTailOrHead func() bool,
) bool {
	policy := env.policy
	if policy.Disabled || want <= 0 || got >= want {
		return false
	}

	// Channel 1: relative straggler compared to completed sibling chunks.
	if rem := want - got; rem >= policy.MinRemaining && env.slowRelativeToSiblings(samples, now, now.Sub(startedAt), got, rem) {
		return true
	}

	// Channel 2: tail / head-of-line safety net when a chunk has gone silent
	// or collapsed to extreme trickle while blocking completion or holding
	// out-of-order chunks in memory.
	if isTailOrHead != nil && isTailOrHead() {
		if now.Sub(lastData) >= policy.SilentGap {
			return true
		}
		if winRate, haveWin := rateOverWindow(samples, now, policy.TrickleWindow, got); haveWin && winRate < policy.TrickleMinRate {
			return true
		}
	}
	return false
}

type segmentHedgeEnv struct {
	numChunks    int
	allowEarly   func() bool
	policy       HedgePolicy
	stats        *segmentTransferStats
	suppress     *atomic.Bool
	acquireHedge func() (func(), bool)
	isTailOrHead func(idx int) bool
}

type rangeFetchResult struct {
	retryable  bool
	retryAfter time.Duration
	err        error
}

type hedgeFetchResult struct {
	split int64
	tail  []byte
	res   rangeFetchResult
}

// Pool only exact power-of-two segments (64 KiB through the 8 MiB default).
// Rounding up arbitrary tails would reserve fewer budget bytes than we hold.
var segmentBuffers = bufferpool.New[*segmentBuffer](32 << 20)

func poolableSegment(size int64) bool {
	return size >= 64<<10 && size <= DefaultSegmentChunkBytes && size&(size-1) == 0
}

// The worker transfers both the buffer and its reservation to the ordered
// writer. Until then a failed attempt owns only the buffer, not the budget.
type segmentBuffer struct {
	data []byte
	held int64
}

func acquireSegment(size int64) *segmentBuffer {
	if poolableSegment(size) {
		if b := segmentBuffers.Get(int(size)); b != nil {
			return b
		}
	}
	return &segmentBuffer{data: make([]byte, size)}
}

func (b *segmentBuffer) release(budget *ByteBudget) {
	if b.held > 0 {
		budget.Release(b.held)
		b.held = 0
	}
	if poolableSegment(int64(cap(b.data))) {
		segmentBuffers.Put(cap(b.data), b)
	}
}

func (t *rangeTransfer) readSegmented(
	parentCtx context.Context,
	primaryCtx context.Context,
	cancelPrimary context.CancelCauseFunc,
	primaryBody io.ReadCloser,
	offset, total int64,
	primaryPeerIP string,
) (resumable bool, err error) {
	remaining := total - offset
	chunkSize := t.dl.chunkSizeFor(remaining)
	numChunks := int((remaining + chunkSize - 1) / chunkSize)
	if numChunks < 2 {
		return t.readBody(primaryCtx, cancelPrimary, primaryBody, total)
	}

	t.usedSegments = true
	segStart := time.Now()
	stats := newSegmentTransferStats()
	stats.recordPeerIP(primaryPeerIP)
	t.lastStats = stats

	extraConns := t.dl.extraConns
	hedgeConns := t.dl.hedgeConns
	memBudget := t.dl.byteBudget
	logger := t.dl.logger
	policy := t.dl.hedge.withDefaults()
	parallelFrom := -1
	var releaseParallel func()
	var connWait, budgetWait, retiredWaiters atomic.Int64
	var writerWait time.Duration
	var peakReady int
	trace := logger != nil && logger.Enabled(parentCtx, slog.LevelDebug)
	defer func() {
		if releaseParallel != nil {
			releaseParallel()
		}
	}()

	defer func() {
		if trace {
			stats.mu.Lock()
			slowestIdx := stats.slowestChunkIdx
			slowestMS := stats.slowestChunkDur.Milliseconds()
			retries := stats.chunkRetries
			hedgesStarted := stats.hedgesStarted
			earlyHedges := stats.earlyHedges
			hedgesWon := stats.hedgesWon
			hedgesFailed := stats.hedgesFailed
			ips := append([]string(nil), stats.peerIPs...)
			stats.mu.Unlock()
			logger.Debug("segmented transfer summary",
				"bytes", remaining,
				"chunks", numChunks,
				"chunk_bytes", chunkSize,
				"parallel_from_chunk", parallelFrom,
				"worker_conn_wait_ms", time.Duration(connWait.Load()).Milliseconds(),
				"worker_budget_wait_ms", time.Duration(budgetWait.Load()).Milliseconds(),
				"retired_waiters", retiredWaiters.Load(),
				"writer_wait_ms", writerWait.Milliseconds(),
				"peak_ready_chunks", peakReady,
				"duration_ms", time.Since(segStart).Milliseconds(),
				"slowest_chunk_idx", slowestIdx,
				"slowest_chunk_ms", slowestMS,
				"chunk_retries", retries,
				"hedges_started", hedgesStarted,
				"hedges_before_min_age", earlyHedges,
				"hedges_won", hedgesWon,
				"hedges_failed", hedgesFailed,
				"peer_ips", ips,
				"err", err,
			)
		}
	}()

	chunkBounds := func(idx int) (start, end int64) {
		start = offset + int64(idx)*chunkSize
		end = min(start+chunkSize-1, total-1)
		return start, end
	}

	segCtx, segCancel := context.WithCancelCause(parentCtx)
	defer segCancel(nil)

	// Cancel only optional workers still looking for a chunk. Claimed
	// requests and the primary keep their original transfer lifetime.
	claimCtx, stopClaiming := context.WithCancel(segCtx)
	defer stopClaiming()
	retired := func() {
		if trace && segCtx.Err() == nil {
			retiredWaiters.Add(1)
		}
	}

	var (
		mu             sync.Mutex
		cond           = sync.NewCond(&mu)
		nextWrite      = 0
		claimed        = make([]bool, numChunks)
		nextClaim      = 1
		primaryDone    = false
		ready          = make(map[int]*segmentBuffer)
		budgetCancels  = make(map[int]context.CancelFunc)
		fatalErr       error
		fatalResumable = true
	)
	claimed[0] = true

	maxWindow := max(t.dl.perTrack*2, 4)
	progress := newSegmentProgressTracker(offset, total, numChunks, t.onProgress)

	var suppressHedge atomic.Bool
	hedgeEnv := &segmentHedgeEnv{
		numChunks:  numChunks,
		allowEarly: t.allowEarly,
		policy:     policy,
		stats:      stats,
		suppress:   &suppressHedge,
		acquireHedge: func() (func(), bool) {
			if hedgeConns != nil {
				return hedgeConns.TryAcquire()
			}
			return func() {}, true
		},
		isTailOrHead: func(idx int) bool {
			mu.Lock()
			tail := nextClaim >= numChunks
			headBlocking := idx == nextWrite && len(ready) > 0
			mu.Unlock()
			return tail || headBlocking
		},
	}

	fail := func(err error, isResumable bool) {
		if err == nil {
			return
		}
		mu.Lock()
		if fatalErr == nil {
			fatalErr = err
			fatalResumable = isResumable
		} else if !isResumable {
			fatalResumable = false
		}
		cond.Broadcast()
		mu.Unlock()
		segCancel(err)
		cancelPrimary(err)
	}

	stopWatch := context.AfterFunc(segCtx, func() {
		mu.Lock()
		if fatalErr == nil {
			if cause := context.Cause(segCtx); cause != nil {
				fatalErr = cause
			} else {
				fatalErr = segCtx.Err()
			}
		}
		cond.Broadcast()
		mu.Unlock()
		cancelPrimary(context.Cause(segCtx))
	})
	defer stopWatch()

	var wg sync.WaitGroup
	defer func() {
		segCancel(nil)
		mu.Lock()
		cond.Broadcast()
		mu.Unlock()
		wg.Wait()
		mu.Lock()
		for _, chunk := range ready {
			chunk.release(memBudget)
		}
		clear(ready)
		mu.Unlock()
	}()

	// These are cumulative worker waits. They can overlap one another and
	// the primary stream, so keep them separate from transfer wall time.
	waitBudget := func(ctx context.Context, n int64) (int64, error) {
		if !trace {
			return memBudget.Acquire(ctx, n)
		}
		start := time.Now()
		held, err := memBudget.Acquire(ctx, n)
		budgetWait.Add(int64(time.Since(start)))
		return held, err
	}
	runWorker := func(needsExtraConn bool) {
		defer wg.Done()
		var carriedBudget int64
		releaseCarried := func() {
			if carriedBudget > 0 && memBudget != nil {
				memBudget.Release(carriedBudget)
				carriedBudget = 0
			}
		}
		defer releaseCarried()

		for {
			if !needsExtraConn {
				mu.Lock()
				for !primaryDone && fatalErr == nil && nextClaim < numChunks {
					cond.Wait()
				}
				done := fatalErr != nil || nextClaim >= numChunks
				mu.Unlock()
				if done {
					return
				}
			} else {
				mu.Lock()
				if fatalErr != nil || nextClaim >= numChunks {
					mu.Unlock()
					releaseCarried()
					return
				}
				if nextClaim >= nextWrite+maxWindow {
					if carriedBudget > 0 {
						mu.Unlock()
						releaseCarried()
						mu.Lock()
					}
					for fatalErr == nil && nextClaim < numChunks && nextClaim >= nextWrite+maxWindow {
						cond.Wait()
					}
					done := fatalErr != nil || nextClaim >= numChunks
					mu.Unlock()
					if done {
						return
					}
					continue
				}
				mu.Unlock()
			}

			var releaseConn func()
			if needsExtraConn && extraConns != nil {
				var acqErr error
				var start time.Time
				if trace {
					start = time.Now()
				}
				releaseConn, acqErr = extraConns.Acquire(claimCtx)
				if trace {
					connWait.Add(int64(time.Since(start)))
				}
				if acqErr != nil {
					retired()
					releaseCarried()
					return
				}
			}

			mu.Lock()
			if fatalErr != nil || nextClaim >= numChunks {
				mu.Unlock()
				if releaseConn != nil {
					releaseConn()
				}
				releaseCarried()
				return
			}
			if nextClaim >= nextWrite+maxWindow {
				mu.Unlock()
				if releaseConn != nil {
					releaseConn()
				}
				releaseCarried()
				mu.Lock()
				for fatalErr == nil && nextClaim < numChunks && nextClaim >= nextWrite+maxWindow {
					cond.Wait()
				}
				mu.Unlock()
				continue
			}
			probeStart, probeEnd := chunkBounds(nextClaim)
			probeLen := probeEnd - probeStart + 1
			probeIsHead := nextClaim == nextWrite
			var budgetHeld int64
			var excessBudget int64
			if needsExtraConn && memBudget != nil {
				if probeIsHead {
					excessBudget = carriedBudget
					carriedBudget = 0
				} else {
					needBudget := min(probeLen, memBudget.maxCap)
					switch {
					case carriedBudget == 0:
						held, ok := memBudget.TryAcquire(probeLen)
						if !ok {
							mu.Unlock()
							if releaseConn != nil {
								releaseConn()
							}
							waitHeld, acqErr := waitBudget(claimCtx, probeLen)
							if acqErr != nil {
								retired()
								return
							}
							carriedBudget = waitHeld
							continue
						}
						budgetHeld = held
					case carriedBudget >= needBudget:
						budgetHeld = needBudget
						excessBudget = carriedBudget - needBudget
						carriedBudget = 0
					default:
						shortfall := needBudget - carriedBudget
						more, ok := memBudget.TryAcquire(shortfall)
						if !ok {
							mu.Unlock()
							if releaseConn != nil {
								releaseConn()
							}
							releaseCarried()
							waitHeld, acqErr := waitBudget(claimCtx, probeLen)
							if acqErr != nil {
								retired()
								return
							}
							carriedBudget = waitHeld
							continue
						}
						budgetHeld = carriedBudget + more
						carriedBudget = 0
					}
				}
			}
			idx := nextClaim
			claimed[idx] = true
			nextClaim++
			if nextClaim == numChunks {
				stopClaiming()
				cond.Broadcast()
			}
			isHead := idx == nextWrite
			mu.Unlock()
			if excessBudget > 0 && memBudget != nil {
				memBudget.Release(excessBudget)
			}

			start, end := chunkBounds(idx)
			expectedLen := end - start + 1

			if !needsExtraConn && !isHead && memBudget != nil {
				waitCtx, cancelWait := context.WithCancel(segCtx)
				mu.Lock()
				if idx == nextWrite {
					isHead = true
				} else {
					budgetCancels[idx] = cancelWait
				}
				mu.Unlock()
				if !isHead {
					held, acqErr := waitBudget(waitCtx, expectedLen)
					mu.Lock()
					delete(budgetCancels, idx)
					promoted := idx == nextWrite
					mu.Unlock()
					cancelWait()
					if acqErr != nil {
						if !promoted || segCtx.Err() != nil {
							return
						}
						budgetHeld = 0
					} else {
						budgetHeld = held
					}
				} else {
					cancelWait()
				}
			}

			chunkStart := time.Now()
			data, hedgedWin, fetchErr := t.fetchSegmentWithRetry(segCtx, idx, start, end, total, hedgeEnv, func(n int64) {
				progress.advance(idx, n)
			})
			if releaseConn != nil {
				releaseConn()
			}
			if fetchErr != nil {
				if budgetHeld > 0 && memBudget != nil {
					memBudget.Release(budgetHeld)
				}
				if segCtx.Err() == nil {
					fail(fetchErr, true)
				}
				return
			}
			stats.recordChunkDone(idx, expectedLen, time.Since(chunkStart), hedgedWin)

			data.held = budgetHeld
			mu.Lock()
			if fatalErr != nil {
				mu.Unlock()
				data.release(memBudget)
				return
			}
			ready[idx] = data
			if trace {
				peakReady = max(peakReady, len(ready))
			}
			cond.Broadcast()
			mu.Unlock()
		}
	}

	wg.Add(1)
	go runWorker(false)

	// Phase 1: stream leading unclaimed chunks directly from primaryBody into
	// t.sink without intermediate chunk buffering.
	primaryStall := t.stall
	if primaryStall > maxSegmentStallTimeout {
		primaryStall = maxSegmentStallTimeout
	}
	var stallTimer *time.Timer
	var resetInterval time.Duration
	var lastReset time.Time
	if primaryStall > 0 {
		stallTimer = time.AfterFunc(primaryStall, func() { cancelPrimary(ErrTransferStalled) })
		resetInterval = min(primaryStall/4, time.Second)
		lastReset = time.Now()
	}
	stopPrimaryStall := func() {
		if stallTimer != nil {
			stallTimer.Stop()
		}
	}

	buf := make([]byte, transferBufferBytes)
	primaryIdx := 0
	tryParallel := func(remaining int64) {
		if parallelFrom >= 0 || primaryIdx+1 >= numChunks {
			return
		}
		workers := min(t.dl.perTrack-1, numChunks-primaryIdx-1)
		if t.tryParallel != nil {
			releaseParallel = t.tryParallel(remaining, chunkSize, workers)
			if releaseParallel == nil {
				return
			}
		}
		parallelFrom = primaryIdx
		for range workers {
			wg.Add(1)
			go runWorker(true)
		}
	}
	// The host samples bandwidth across the entire request. Fast chunks
	// can each finish inside a single sample window, so boundary probes
	// must not reset the progress clock. Skip ticks missed during headers.
	const probeInterval = 500 * time.Millisecond
	lastProbe := t.requestStart
	if lastProbe.IsZero() || segStart.Sub(lastProbe) >= probeInterval {
		lastProbe = segStart
	}
	reachedEOF := false
	for {
		start, end := chunkBounds(primaryIdx)
		tryParallel(total - start)
		want := end - start + 1
		chunkStart := time.Now()
		var got int64
		var written atomic.Int64
		var lastData atomic.Int64
		lastData.Store(chunkStart.UnixNano())

		var primaryHedge *chunkHedgeHandle
		if !policy.Disabled {
			pIdx := primaryIdx
			primaryHedge = t.startChunkHedgeWatcher(
				segCtx, pIdx, start, end, total, hedgeEnv,
				&written, &lastData,
				func() string { return primaryPeerIP },
				func(n int64) { progress.advance(pIdx, n) },
				func(hr hedgeFetchResult) {
					if hr.res.err == nil {
						cancelPrimary(errHedgeSuperseded)
					} else if errors.As(hr.res.err, new(*segmentRejectedError)) {
						cancelPrimary(hr.res.err)
					}
				},
			)
		}

		primaryHedgedWin := false
		for got < want {
			toRead := int64(len(buf))
			if rem := want - got; rem < toRead {
				toRead = rem
			}
			n, readErr := primaryBody.Read(buf[:toRead])
			if n > 0 {
				now := time.Now()
				if stallTimer != nil && (resetInterval <= 0 || now.Sub(lastReset) >= resetInterval) {
					stallTimer.Reset(primaryStall)
					lastReset = now
				}
				if _, wErr := t.sink.Write(buf[:n]); wErr != nil {
					if primaryHedge != nil {
						primaryHedge.stopAndCancel(errHedgeCanceled)
						primaryHedge.wait()
					}
					stopPrimaryStall()
					fail(wErr, false)
					return false, wErr
				}
				got += int64(n)
				written.Store(got)
				lastData.Store(now.UnixNano())
				progress.advance(primaryIdx, got)
				if parallelFrom < 0 && got < want && now.Sub(lastProbe) >= probeInterval {
					lastProbe = now
					tryParallel(total - start)
				}
			}
			if readErr == io.EOF {
				reachedEOF = true
				if got < want {
					if primaryHedge != nil && primaryHedge.stopNoCancel() {
						primaryHedge.wait()
						if hr, ok := <-primaryHedge.resCh; ok {
							if hr.res.err == nil {
								stats.recordHedgeWon()
								if remOff := got - hr.split; remOff < int64(len(hr.tail)) {
									if _, wErr := t.sink.Write(hr.tail[remOff:]); wErr != nil {
										stopPrimaryStall()
										fail(wErr, false)
										return false, wErr
									}
								}
								progress.advance(primaryIdx, want)
								primaryHedgedWin = true
								break
							}
							if errors.As(hr.res.err, new(*segmentRejectedError)) {
								stopPrimaryStall()
								fail(hr.res.err, true)
								return true, hr.res.err
							}
						}
					} else if primaryHedge != nil {
						primaryHedge.wait()
					}
					stopPrimaryStall()
					truncErr := fmt.Errorf("cdnhttp: download %s ended at %d of %d bytes", errorHostLabel(t.uri), offset+int64(primaryIdx)*chunkSize+got, total)
					fail(truncErr, true)
					return true, truncErr
				}
				break
			}
			if readErr != nil {
				if primaryHedge != nil {
					if segCtx.Err() == nil && primaryHedge.stopNoCancel() {
						primaryHedge.wait()
						if hr, ok := <-primaryHedge.resCh; ok {
							if hr.res.err == nil {
								stats.recordHedgeWon()
								if remOff := got - hr.split; remOff < int64(len(hr.tail)) {
									if _, wErr := t.sink.Write(hr.tail[remOff:]); wErr != nil {
										stopPrimaryStall()
										fail(wErr, false)
										return false, wErr
									}
								}
								progress.advance(primaryIdx, want)
								primaryHedgedWin = true
								break
							}
							if errors.As(hr.res.err, new(*segmentRejectedError)) {
								stopPrimaryStall()
								fail(hr.res.err, true)
								return true, hr.res.err
							}
						}
					} else {
						primaryHedge.stopAndCancel(errHedgeCanceled)
						primaryHedge.wait()
					}
				}
				stopPrimaryStall()
				if errors.Is(context.Cause(primaryCtx), ErrTransferStalled) {
					stallErr := fmt.Errorf("cdnhttp: download %s stalled (no data for %s): %w", errorHostLabel(t.uri), primaryStall, ErrTransferStalled)
					fail(stallErr, true)
					return true, stallErr
				}
				mu.Lock()
				existing := fatalErr
				existingResumable := fatalResumable
				mu.Unlock()
				if existing != nil {
					return existingResumable, existing
				}
				fail(readErr, true)
				return true, readErr
			}
		}

		if primaryHedge != nil {
			primaryHedge.stopAndCancel(errHedgeCanceled)
			primaryHedge.wait()
		}
		stats.recordChunkDone(primaryIdx, want, time.Since(chunkStart), primaryHedgedWin)

		mu.Lock()
		nextWrite = primaryIdx + 1
		if cw, ok := budgetCancels[nextWrite]; ok {
			cw()
		}
		cond.Broadcast()
		if nextWrite >= numChunks {
			primaryDone = true
			mu.Unlock()
			stopPrimaryStall()
			if !reachedEOF && !primaryHedgedWin && primaryCtx.Err() == nil {
				var extra [1]byte
				if n, rErr := primaryBody.Read(extra[:]); n > 0 {
					overErr := fmt.Errorf("cdnhttp: download %s returned more than %d bytes", errorHostLabel(t.uri), total)
					fail(overErr, true)
					return true, overErr
				} else if rErr != nil && rErr != io.EOF {
					fail(rErr, true)
					return true, rErr
				}
			}
			segCancel(nil)
			return true, nil
		}
		if fatalErr == nil && !primaryHedgedWin && primaryCtx.Err() == nil && !claimed[nextWrite] {
			claimed[nextWrite] = true
			if nextClaim <= nextWrite {
				nextClaim = nextWrite + 1
				if nextClaim == numChunks {
					stopClaiming()
				}
			}
			primaryIdx = nextWrite
			mu.Unlock()
			continue
		}
		primaryDone = true
		cond.Broadcast()
		mu.Unlock()
		break
	}
	stopPrimaryStall()
	_ = primaryBody.Close()

	// Phase 2: drain completed trailing chunks into t.sink in strict byte order.
	for {
		mu.Lock()
		var blocked time.Time
		for fatalErr == nil && nextWrite < numChunks && ready[nextWrite] == nil {
			if trace && blocked.IsZero() {
				blocked = time.Now()
			}
			cond.Wait()
		}
		if !blocked.IsZero() {
			writerWait += time.Since(blocked)
		}
		if fatalErr != nil {
			err := fatalErr
			res := fatalResumable
			mu.Unlock()
			return res, err
		}
		if nextWrite >= numChunks {
			mu.Unlock()
			return true, nil
		}
		idx := nextWrite
		chunk := ready[idx]
		delete(ready, idx)
		mu.Unlock()

		_, wErr := t.sink.Write(chunk.data)
		chunk.release(memBudget)
		if wErr != nil {
			fail(wErr, false)
			return false, wErr
		}

		mu.Lock()
		nextWrite = idx + 1
		if cw, ok := budgetCancels[nextWrite]; ok {
			cw()
		}
		cond.Broadcast()
		mu.Unlock()
	}
}

type chunkHedgeHandle struct {
	mu      sync.Mutex
	stopped bool
	started bool
	cancel  context.CancelCauseFunc
	stopCh  chan struct{}
	done    chan struct{}
	resCh   chan hedgeFetchResult
}

func (h *chunkHedgeHandle) stopAndCancel(cause error) {
	if h == nil {
		return
	}
	h.mu.Lock()
	if !h.stopped {
		h.stopped = true
		close(h.stopCh)
	}
	cancel := h.cancel
	h.mu.Unlock()
	if cancel != nil {
		cancel(cause)
	}
}

func (h *chunkHedgeHandle) stopNoCancel() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	if !h.stopped {
		h.stopped = true
		close(h.stopCh)
	}
	running := h.started
	h.mu.Unlock()
	return running
}

func (h *chunkHedgeHandle) wait() {
	if h == nil {
		return
	}
	<-h.done
}

func (t *rangeTransfer) startChunkHedgeWatcher(
	ctx context.Context,
	idx int,
	start, end, total int64,
	env *segmentHedgeEnv,
	bytesRead *atomic.Int64,
	lastDataUnixNano *atomic.Int64,
	origPeerIP func() string,
	onChunkProgress func(int64),
	onResult func(hedgeFetchResult),
) *chunkHedgeHandle {
	h := &chunkHedgeHandle{
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
		resCh:  make(chan hedgeFetchResult, 1),
	}
	policy := env.policy
	want := end - start + 1
	startedAt := time.Now()
	maxKeep := max(policy.RateWindow, policy.TrickleWindow) + 2*policy.PollInterval

	go func() {
		defer close(h.done)
		defer close(h.resCh)

		samples := []rateSample{{at: startedAt, bytes: bytesRead.Load()}}
		ticker := time.NewTicker(policy.PollInterval)
		defer ticker.Stop()

		var (
			releaseHedge func()
			split        int64
		)
		for {
			select {
			case <-h.stopCh:
				return
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				got := bytesRead.Load()
				if got >= want {
					return
				}
				samples = append(samples, rateSample{at: now, bytes: got})
				cutoff := now.Add(-maxKeep)
				trim := 0
				for trim+1 < len(samples) && samples[trim+1].at.Before(cutoff) {
					trim++
				}
				if trim > 0 {
					samples = samples[trim:]
				}

				if env.suppress != nil && env.suppress.Load() {
					continue
				}
				lastData := time.Unix(0, lastDataUnixNano.Load())
				isTailOrHead := func() bool {
					return env.isTailOrHead != nil && env.isTailOrHead(idx)
				}
				if !env.shouldTriggerHedge(samples, now, startedAt, lastData, got, want, isTailOrHead) {
					continue
				}
				rel, ok := env.acquireHedge()
				if !ok {
					continue
				}
				split = bytesRead.Load()
				if split >= want {
					rel()
					return
				}
				releaseHedge = rel
				goto launch
			}
		}

	launch:
		defer releaseHedge()
		if env.suppress != nil && env.suppress.Load() {
			return
		}
		hedgeCtx, cancelHedge := context.WithCancelCause(ctx)
		defer cancelHedge(nil)

		h.mu.Lock()
		if h.stopped {
			h.mu.Unlock()
			return
		}
		h.started = true
		h.cancel = cancelHedge
		h.mu.Unlock()

		env.stats.recordHedgeStarted(time.Since(startedAt) < policy.MinAge)
		avoidIP := ""
		if origPeerIP != nil {
			avoidIP = origPeerIP()
		}
		tail := make([]byte, want-split)
		res := t.fetchRangeSlice(
			WithHedgeDial(hedgeCtx, avoidIP),
			start+split, end, total, tail,
			func(n int64) {
				if onChunkProgress != nil {
					onChunkProgress(split + n)
				}
			},
			env.stats.recordPeerIP,
			func() {
				if env.suppress != nil {
					env.suppress.Store(true)
				}
			},
		)
		if res.err != nil && hedgeCtx.Err() == nil {
			env.stats.recordHedgeFailed()
		}
		hr := hedgeFetchResult{split: split, tail: tail, res: res}
		h.resCh <- hr
		if onResult != nil {
			h.mu.Lock()
			stopped := h.stopped
			h.mu.Unlock()
			if !stopped {
				onResult(hr)
			}
		}
	}()

	return h
}

func (t *rangeTransfer) fetchSegmentWithRetry(
	ctx context.Context,
	idx int,
	start, end, total int64,
	env *segmentHedgeEnv,
	onChunkProgress func(int64),
) (*segmentBuffer, bool, error) {
	var lastErr error
	maxRetries := schedule.EffectiveMaxRetries(ctx, segmentMaxRetries)
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if attempt > 0 && env != nil {
			env.stats.recordRetry()
		}
		data, hedgedWin, retryable, retryAfter, err := t.fetchSegmentOnce(ctx, idx, start, end, total, env, onChunkProgress)
		if err == nil {
			return data, hedgedWin, nil
		}
		lastErr = err
		if !retryable || attempt == maxRetries || ctx.Err() != nil {
			return nil, false, err
		}
		backoff := segmentRetryBackoff
		if t.dl != nil && t.dl.retryBackoff != nil {
			backoff = t.dl.retryBackoff
		}
		delay := backoff(attempt, retryAfter)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return nil, false, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, false, lastErr
}

func segmentRetryBackoff(attempt int, retryAfter time.Duration) time.Duration {
	base := 250 * time.Millisecond * time.Duration(1<<min(attempt, 3))
	jitter := time.Duration(rand.Int64N(int64(base/2) + 1))
	delay := base + jitter
	if retryAfter > delay {
		delay = min(retryAfter, 10*time.Second)
	}
	return delay
}

func (t *rangeTransfer) fetchSegmentOnce(
	ctx context.Context,
	idx int,
	start, end, total int64,
	env *segmentHedgeEnv,
	onChunkProgress func(int64),
) (data *segmentBuffer, hedgedWin bool, retryable bool, retryAfter time.Duration, err error) {
	expectedLen := end - start + 1
	chunk := acquireSegment(expectedLen)
	buf := chunk.data
	// All exits below join any original reader before transferring ownership
	// or recycling the buffer. A hedge writes only to its private tail.
	defer func() {
		if err != nil {
			chunk.release(nil)
		}
	}()

	var stats *segmentTransferStats
	var suppress *atomic.Bool
	if env != nil {
		stats = env.stats
		suppress = env.suppress
	}
	onBackpressure := func() {
		if suppress != nil {
			suppress.Store(true)
		}
	}

	if env == nil || env.policy.Disabled {
		res := t.fetchRangeSlice(ctx, start, end, total, buf, onChunkProgress, stats.recordPeerIP, onBackpressure)
		if res.err != nil {
			return nil, false, res.retryable, res.retryAfter, res.err
		}
		return chunk, false, false, 0, nil
	}

	origCtx, cancelOrig := context.WithCancelCause(ctx)
	defer cancelOrig(nil)

	var (
		origGot    atomic.Int64
		lastData   atomic.Int64
		origPeerIP atomic.Pointer[string]
	)
	lastData.Store(time.Now().UnixNano())

	origDone := make(chan rangeFetchResult, 1)
	go func() {
		res := t.fetchRangeSlice(
			origCtx, start, end, total, buf,
			func(n int64) {
				origGot.Store(n)
				lastData.Store(time.Now().UnixNano())
				if onChunkProgress != nil {
					onChunkProgress(n)
				}
			},
			func(ip string) {
				if ip != "" {
					ipCopy := ip
					origPeerIP.Store(&ipCopy)
				}
				stats.recordPeerIP(ip)
			},
			onBackpressure,
		)
		origDone <- res
	}()

	hedge := t.startChunkHedgeWatcher(
		ctx, idx, start, end, total, env,
		&origGot, &lastData,
		func() string { return loadAtomicString(&origPeerIP) },
		onChunkProgress,
		nil,
	)

	hedgeCh := hedge.resCh
	for {
		select {
		case origRes := <-origDone:
			if origRes.err == nil {
				hedge.stopAndCancel(errHedgeCanceled)
				hedge.wait()
				return chunk, false, false, 0, nil
			}
			if ctx.Err() == nil && !errors.As(origRes.err, new(*segmentRejectedError)) && hedgeCh != nil && hedge.stopNoCancel() {
				hr, ok := <-hedgeCh
				hedge.wait()
				if ok && hr.res.err == nil {
					stats.recordHedgeWon()
					copy(buf[hr.split:], hr.tail)
					if onChunkProgress != nil {
						onChunkProgress(expectedLen)
					}
					return chunk, true, false, 0, nil
				}
				if ok && errors.As(hr.res.err, new(*segmentRejectedError)) {
					return nil, false, false, 0, hr.res.err
				}
				return nil, false, origRes.retryable, origRes.retryAfter, origRes.err
			}
			hedge.stopAndCancel(errHedgeCanceled)
			hedge.wait()
			return nil, false, origRes.retryable, origRes.retryAfter, origRes.err

		case hr, ok := <-hedgeCh:
			if !ok {
				hedgeCh = nil
				continue
			}
			if hr.res.err == nil {
				stats.recordHedgeWon()
				cancelOrig(errHedgeSuperseded)
				<-origDone
				hedge.wait()
				copy(buf[hr.split:], hr.tail)
				if onChunkProgress != nil {
					onChunkProgress(expectedLen)
				}
				return chunk, true, false, 0, nil
			}
			if errors.As(hr.res.err, new(*segmentRejectedError)) {
				cancelOrig(hr.res.err)
				<-origDone
				hedge.wait()
				return nil, false, false, 0, hr.res.err
			}
			// Transient hedge failure leaves the original stream undisturbed.
			hedgeCh = nil
		}
	}
}

func (t *rangeTransfer) fetchRangeSlice(
	ctx context.Context,
	start, end, total int64,
	buf []byte,
	onBytes func(int64),
	onPeerIP func(string),
	onBackpressure func(),
) rangeFetchResult {
	expectedLen := end - start + 1
	reqCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, t.uri, nil)
	if err != nil {
		return rangeFetchResult{err: err}
	}
	if onPeerIP != nil {
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				if info.Conn != nil && info.Conn.RemoteAddr() != nil {
					if ip := remoteAddrIP(info.Conn.RemoteAddr().String()); ip != "" {
						onPeerIP(ip)
					}
				}
			},
		}))
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	if validator := t.meta.Validator(); validator != "" {
		req.Header.Set("If-Range", validator)
	}

	resp, err := t.client.Do(req)
	if err != nil {
		return rangeFetchResult{retryable: ctx.Err() == nil, err: errtext.Media(err)}
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusPartialContent:
		rStart, rEnd, rTotal, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || rStart != start || rEnd != end || rTotal != total ||
			(resp.ContentLength >= 0 && resp.ContentLength != expectedLen) {
			drainResponseBody(resp.Body)
			return rangeFetchResult{
				err: &segmentRejectedError{
					disableSegmentation: true,
					message:             fmt.Sprintf("cdnhttp: download %s returned invalid segment Content-Range %q (want bytes %d-%d/%d)", errorHostLabel(t.uri), resp.Header.Get("Content-Range"), start, end, total),
				},
			}
		}
		if t.meta.ObjectChanged(resp.Header) {
			drainResponseBody(resp.Body)
			return rangeFetchResult{
				err: &segmentRejectedError{
					disableSegmentation: false,
					message:             fmt.Sprintf("cdnhttp: download %s representation changed during segmented transfer", errorHostLabel(t.uri)),
				},
			}
		}
	case http.StatusOK:
		changed := t.meta.ObjectChanged(resp.Header)
		return rangeFetchResult{
			err: &segmentRejectedError{
				disableSegmentation: !changed,
				message:             fmt.Sprintf("cdnhttp: download %s returned 200 OK for segment range bytes=%d-%d", errorHostLabel(t.uri), start, end),
			},
		}
	default:
		if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) && onBackpressure != nil {
			onBackpressure()
		}
		he := NewHTTPError("cdnhttp: segment", t.uri, resp, start, end)
		drainResponseBody(resp.Body)
		return rangeFetchResult{
			retryable:  he.Retryable(),
			retryAfter: he.RetryAfter,
			err:        he,
		}
	}

	chunkStall := t.stall
	if chunkStall > maxSegmentStallTimeout {
		chunkStall = maxSegmentStallTimeout
	}
	var stallTimer *time.Timer
	var resetInterval time.Duration
	var lastReset time.Time
	if chunkStall > 0 {
		stallTimer = time.AfterFunc(chunkStall, func() { cancel(ErrTransferStalled) })
		defer stallTimer.Stop()
		resetInterval = min(chunkStall/4, time.Second)
		lastReset = time.Now()
	}

	var got int64
	for got < expectedLen {
		readLimit := min(got+transferBufferBytes, expectedLen)
		n, readErr := resp.Body.Read(buf[got:readLimit])
		if n > 0 {
			if stallTimer != nil {
				if now := time.Now(); resetInterval <= 0 || now.Sub(lastReset) >= resetInterval {
					stallTimer.Reset(chunkStall)
					lastReset = now
				}
			}
			got += int64(n)
			if onBytes != nil {
				onBytes(got)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			if errors.Is(context.Cause(reqCtx), ErrTransferStalled) {
				return rangeFetchResult{
					retryable: true,
					err:       fmt.Errorf("cdnhttp: download %s segment %d-%d stalled (no data for %s): %w", errorHostLabel(t.uri), start, end, chunkStall, ErrTransferStalled),
				}
			}
			return rangeFetchResult{retryable: ctx.Err() == nil, err: readErr}
		}
	}
	if got != expectedLen {
		return rangeFetchResult{
			retryable: true,
			err:       fmt.Errorf("cdnhttp: download %s segment %d-%d truncated at %d of %d bytes", errorHostLabel(t.uri), start, end, got, expectedLen),
		}
	}
	var extra [1]byte
	if n, rErr := resp.Body.Read(extra[:]); n > 0 {
		return rangeFetchResult{
			retryable: true,
			err:       fmt.Errorf("cdnhttp: download %s segment %d-%d returned extra bytes past %d", errorHostLabel(t.uri), start, end, expectedLen),
		}
	} else if rErr != nil && rErr != io.EOF {
		return rangeFetchResult{retryable: true, err: rErr}
	}
	return rangeFetchResult{}
}

type memorySink struct {
	uri   string
	limit int64
	buf   bytes.Buffer
}

func (s *memorySink) Write(p []byte) (int, error) {
	if s.limit > 0 && int64(s.buf.Len())+int64(len(p)) > s.limit {
		return 0, fmt.Errorf("cdnhttp: download %s exceeded in-memory limit of %d bytes", errorHostLabel(s.uri), s.limit)
	}
	return s.buf.Write(p)
}

func (s *memorySink) Len() int64 { return int64(s.buf.Len()) }

func (s *memorySink) Truncate() error {
	s.buf.Reset()
	return nil
}

func (s *memorySink) reserve(total int64) {
	if total > int64(s.buf.Cap()) {
		s.buf.Grow(int(total) - s.buf.Len())
	}
}

type fileSink struct {
	path       string
	metaPath   string
	f          *os.File
	bw         *bufio.Writer
	n          int64
	syncEvery  int64
	unsynced   int64
	written    int64
	syncFailed bool
	onSynced   func(int64)
	stream     *CheckpointStream
}

type fileSinkWriter struct {
	f *os.File
	s *fileSink
}

func (w fileSinkWriter) Write(p []byte) (int, error) {
	n, err := w.f.Write(p)
	if n > 0 && w.s.stream != nil {
		w.s.stream.Publish(int64(n))
	}
	return n, err
}

func (s *fileSink) attachStream(stream *CheckpointStream) {
	s.stream = stream
}

func (s *fileSink) flush() error {
	if s.bw == nil {
		return nil
	}
	return s.bw.Flush()
}

func (s *fileSink) finishStream() {
	stream := s.stream
	s.stream = nil
	if stream != nil {
		stream.MarkEOF()
	}
}

func (s *fileSink) abortStream(err error) {
	stream := s.stream
	s.stream = nil
	if stream != nil {
		stream.Abort(err)
	}
}

func (s *fileSink) open() error {
	if s.f != nil {
		return nil
	}
	flags := os.O_CREATE | os.O_WRONLY
	if s.n > 0 {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	if dir := filepath.Dir(s.path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(s.path, flags, 0o600)
	if err != nil {
		return err
	}
	s.f = f
	s.bw = bufio.NewWriterSize(fileSinkWriter{f: f, s: s}, transferBufferBytes)
	return nil
}

func (s *fileSink) Write(p []byte) (int, error) {
	if err := s.open(); err != nil {
		return 0, err
	}
	n, err := s.bw.Write(p)
	s.n += int64(n)
	s.written += int64(n)
	s.unsynced += int64(n)
	if err == nil && s.syncEvery > 0 && s.unsynced >= s.syncEvery {
		if err = s.bw.Flush(); err == nil {
			if err = s.f.Sync(); err == nil {
				s.synced()
			} else {
				s.syncFailed = true
			}
		}
	}
	return n, err
}

func (s *fileSink) synced() {
	s.unsynced = 0
	if s.onSynced != nil && !s.syncFailed {
		s.onSynced(s.n)
	}
}

func (s *fileSink) Len() int64 { return s.n }

func (s *fileSink) Truncate() error {
	s.abortStream(ErrStreamReset)
	s.n, s.unsynced = 0, 0
	if s.f == nil {
		return nil
	}
	if s.bw != nil {
		s.bw.Reset(fileSinkWriter{f: s.f, s: s})
	}
	return s.f.Truncate(0)
}

func (s *fileSink) discard() {
	s.abortStream(ErrStreamReset)
	if s.f != nil {
		_ = s.f.Close()
		s.f = nil
		s.bw = nil
	}
	s.n, s.unsynced = 0, 0
	CleanupResumeState(s.path, s.metaPath)
}

func (s *fileSink) close() error {
	s.abortStream(context.Canceled)
	if s.f == nil {
		return nil
	}
	f := s.f
	bw := s.bw
	s.f = nil
	s.bw = nil
	var flushErr error
	if bw != nil {
		flushErr = bw.Flush()
	}
	var syncErr error
	if flushErr == nil {
		syncErr = f.Sync()
	}
	closeErr := f.Close()
	if flushErr != nil {
		return flushErr
	}
	if syncErr != nil {
		return syncErr
	}
	if closeErr == nil {
		s.synced()
	}
	return closeErr
}

func responseContentLength(header http.Header) int64 {
	total, _ := strconv.ParseInt(header.Get("Content-Length"), 10, 64)
	if total <= 0 {
		total, _ = strconv.ParseInt(header.Get("X-Apple-MS-Content-Length"), 10, 64)
	}
	return total
}

func parseContentRange(value string) (start, end, total int64, ok bool) {
	if _, err := fmt.Sscanf(value, "bytes %d-%d/%d", &start, &end, &total); err != nil || start < 0 || end < start || total <= end {
		return 0, 0, 0, false
	}
	return start, end, total, true
}

func parseUnsatisfiedContentRange(value string) (int64, bool) {
	var total int64
	if _, err := fmt.Sscanf(value, "bytes */%d", &total); err != nil || total < 0 {
		return 0, false
	}
	return total, true
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
