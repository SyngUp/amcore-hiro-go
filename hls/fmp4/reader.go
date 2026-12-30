package fmp4

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/mp4"
	"github.com/SyngUp/amcore-hiro-go/subtitles"
)

const (
	// DefaultMaxPieceBytes caps a single fetched init or media fragment (64 MiB).
	DefaultMaxPieceBytes int64 = 64 << 20
	// DefaultPieceTimeout is the default per-piece fetch deadline (30s).
	DefaultPieceTimeout = 30 * time.Second
)

// ErrDiscontinuousPlaylist is returned by [NewTrack] when an HLS media playlist
// declares discontinuities or mid-playlist EXT-X-MAP changes.
var ErrDiscontinuousPlaylist = errors.New("hls/fmp4: discontinuous rendition")

// Piece identifies one initialization or media fragment by URL, optional byte
// range, and nominal segment duration in seconds.
type Piece struct {
	URL      string
	Range    *hls.ByteRange
	Duration float64
}

// Track describes one continuous fMP4 rendition (video or audio), its optional
// decryption key/IV, initialization map, and ordered media segments.
type Track struct {
	Codec    string
	Key      []byte
	IV       []byte
	Init     Piece
	Segments []Piece
}

// Plan pairs a video Track and an audio Track for dual-track fMP4 reading.
type Plan struct {
	Video     Track
	Audio     Track
	Bandwidth int
}

// SegmentInfo describes one entry on a merged dual-track timeline.
type SegmentInfo struct {
	Index int
	Start time.Duration
}

// OpenOptions configures [OpenTrack] and [OpenWithOptions].
type OpenOptions struct {
	// HTTPClient performs CDN init/segment requests. Defaults to http.DefaultClient.
	HTTPClient *http.Client
	// Headers are copied onto every CDN request (except Range).
	Headers http.Header
	// InitCache optionally caches unmodified init segments across decoder opens.
	InitCache *InitCache
	// MaxPieceBytes caps one init or segment response (<= 0 uses DefaultMaxPieceBytes).
	MaxPieceBytes int64
	// PieceTimeout sets a per-piece fetch timeout (<= 0 uses DefaultPieceTimeout).
	PieceTimeout time.Duration
}

func (o OpenOptions) maxPieceBytes() int64 {
	if o.MaxPieceBytes > 0 {
		return o.MaxPieceBytes
	}
	return DefaultMaxPieceBytes
}

func (o OpenOptions) pieceTimeout() time.Duration {
	if o.PieceTimeout > 0 {
		return o.PieceTimeout
	}
	return DefaultPieceTimeout
}

func cloneByteRange(br *hls.ByteRange) *hls.ByteRange {
	if br == nil {
		return nil
	}
	cp := *br
	return &cp
}

func newPiece(playlistURL, uri string, br *hls.ByteRange, duration float64) (Piece, error) {
	var r *hls.ByteRange
	if br != nil {
		if br.Length <= 0 || br.Offset < 0 || br.Offset > math.MaxInt64-br.Length {
			return Piece{}, fmt.Errorf("hls/fmp4: invalid byte range (%d@%d)", br.Length, br.Offset)
		}
		r = &hls.ByteRange{Offset: br.Offset, Length: br.Length, HasOffset: true}
	}
	return Piece{
		URL:      hls.ResourceURL(playlistURL, uri),
		Range:    r,
		Duration: duration,
	}, nil
}

// NewTrack builds a validated continuous [Track] from a parsed encrypted HLS
// media playlist, preserving same-origin signed query parameters from
// playlistURL on the init map and all media segments.
func NewTrack(playlistURL, codec string, pl hls.EncryptedMediaPlaylist, key, iv []byte) (Track, error) {
	if !pl.IsContinuous() {
		return Track{}, ErrDiscontinuousPlaylist
	}
	initPiece, err := newPiece(playlistURL, pl.InitURI, pl.InitRange, 0)
	if err != nil {
		return Track{}, err
	}
	t := Track{
		Codec:    codec,
		Key:      append([]byte(nil), key...),
		IV:       append([]byte(nil), iv...),
		Init:     initPiece,
		Segments: make([]Piece, 0, len(pl.Segments)),
	}
	for _, s := range pl.Segments {
		segPiece, err := newPiece(playlistURL, s.URI, s.ByteRange, s.Duration)
		if err != nil {
			return Track{}, err
		}
		t.Segments = append(t.Segments, segPiece)
	}
	if err := ValidateTrack(t); err != nil {
		return Track{}, err
	}
	return t, nil
}

// ValidateTrack checks that t carries a safe codec string, an init URL, valid
// byte ranges (when present), and at least one positive-duration media segment.
func ValidateTrack(t Track) error {
	if t.Codec == "" || strings.ContainsAny(t.Codec, "\"\r\n,") || t.Init.URL == "" || len(t.Segments) == 0 {
		return errors.New("hls/fmp4: missing codec, initialization or media segments")
	}
	if t.Init.Range != nil && (t.Init.Range.Length <= 0 || t.Init.Range.Offset < 0 || t.Init.Range.Offset > math.MaxInt64-t.Init.Range.Length) {
		return errors.New("hls/fmp4: invalid init byte range")
	}
	for _, s := range t.Segments {
		if s.URL == "" || s.Duration <= 0 || math.IsNaN(s.Duration) || math.IsInf(s.Duration, 0) {
			return errors.New("hls/fmp4: invalid media segment")
		}
		if s.Range != nil && (s.Range.Length <= 0 || s.Range.Offset < 0 || s.Range.Offset > math.MaxInt64-s.Range.Length) {
			return errors.New("hls/fmp4: invalid media byte range")
		}
	}
	return nil
}

// TrackDuration returns the rounded total EXTINF duration of t.
func TrackDuration(t Track) time.Duration {
	var d float64
	for _, s := range t.Segments {
		d += s.Duration
	}
	return time.Duration(math.Round(d * float64(time.Second)))
}

// TrackReader fetches and decrypts fMP4 media fragments for one HLS track while
// keeping only its initialization segment resident in memory.
type TrackReader struct {
	opts    OpenOptions
	track   Track
	rawInit []byte
	init    []byte
	initSeg *mp4ff.InitSegment
	dec     mp4.SampleDecrypter
}

// OpenTrack validates t, fetches and parses its initialization segment (using
// opts.InitCache when supplied), and prepares its sample decrypter if encrypted.
func OpenTrack(ctx context.Context, t Track, opts OpenOptions) (*TrackReader, error) {
	if err := ValidateTrack(t); err != nil {
		return nil, err
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = http.DefaultClient
	}
	raw, err := opts.InitCache.Read(ctx, t.Init.URL, t.Init.Range, func() ([]byte, error) {
		return fetchPiece(ctx, opts, t.Init)
	})
	if err != nil {
		return nil, err
	}
	initSeg, _, err := mp4.ReadInitSegment(bytes.NewReader(raw), 0)
	if err != nil {
		return nil, err
	}
	r := &TrackReader{
		opts:    opts,
		track:   t,
		rawInit: raw,
		init:    raw,
		initSeg: initSeg,
	}
	if enc := mp4.InspectInitEncryption(initSeg); enc.Scheme != "" {
		r.dec, err = mp4.NewSampleDecrypterWithIV(enc, t.Key, t.IV)
		if err != nil {
			return nil, err
		}
		if _, err := mp4.PrepareInit(initSeg); err != nil {
			return nil, err
		}
		var b bytes.Buffer
		if err := initSeg.Encode(&b); err != nil {
			return nil, err
		}
		r.init = b.Bytes()
	}
	return r, nil
}

// Init returns the prepared (plaintext) initialization segment bytes.
func (r *TrackReader) Init() []byte {
	if r == nil {
		return nil
	}
	return r.init
}

// InitSegment returns the parsed mp4ff InitSegment for this track.
func (r *TrackReader) InitSegment() *mp4ff.InitSegment {
	if r == nil {
		return nil
	}
	return r.initSeg
}

// SegmentCount returns the number of media segments in this track.
func (r *TrackReader) SegmentCount() int {
	if r == nil {
		return 0
	}
	return len(r.track.Segments)
}

// SegmentStart returns the nominal HLS playlist start offset of segment i.
func (r *TrackReader) SegmentStart(i int) time.Duration {
	if r == nil || i <= 0 {
		return 0
	}
	limit := min(i, len(r.track.Segments))
	var sec float64
	for j := range limit {
		sec += r.track.Segments[j].Duration
	}
	return time.Duration(sec * float64(time.Second))
}

// SegmentDuration returns the nominal HLS playlist duration of segment i, or 0
// when r is nil or i is out of range.
func (r *TrackReader) SegmentDuration(i int) time.Duration {
	if r == nil || i < 0 || i >= len(r.track.Segments) {
		return 0
	}
	return time.Duration(r.track.Segments[i].Duration * float64(time.Second))
}

// SegmentOrigin returns the earliest media-track tfdt presentation origin
// recorded in decryptedSeg.
func (r *TrackReader) SegmentOrigin(decryptedSeg []byte) (time.Duration, bool) {
	if r == nil || r.initSeg == nil || len(decryptedSeg) == 0 {
		return 0, false
	}
	return subtitles.FragmentMediaOrigin(r.initSeg, decryptedSeg)
}

// ExtractCC1 extracts timestamped CEA-608 CC1 packets from a decrypted media
// segment using the track's parsed init segment (preferring embedded clcp/c608
// tracks and falling back to H.264/HEVC SEI payloads).
func (r *TrackReader) ExtractCC1(decryptedSeg []byte) ([]subtitles.CEA608Packet, error) {
	if r == nil || r.initSeg == nil || len(decryptedSeg) == 0 {
		return nil, nil
	}
	return subtitles.ExtractFragmentCC1Packets(r.initSeg, decryptedSeg)
}

// DecryptSegment decrypts one raw media fragment using the track's parsed init
// segment and sample decrypter, returning the decrypted fragment without the
// repeated initialization segment prefix. Clear tracks return rawSeg unchanged.
func (r *TrackReader) DecryptSegment(ctx context.Context, rawSeg []byte) ([]byte, error) {
	if r == nil {
		return nil, errors.New("hls/fmp4: nil TrackReader")
	}
	if r.dec == nil {
		return rawSeg, nil
	}
	var out bytes.Buffer
	out.Grow(len(r.init) + len(rawSeg))
	src := io.MultiReader(bytes.NewReader(r.rawInit), bytes.NewReader(rawSeg))
	keyFn := func(int, bool) (mp4.SampleDecrypter, error) { return r.dec, nil }
	if err := mp4.DecryptStream(ctx, src, &out, keyFn, mp4.StreamOptions{}); err != nil {
		return nil, err
	}
	frag, ok := bytes.CutPrefix(out.Bytes(), r.init)
	if !ok || len(frag) == 0 {
		return nil, errors.New("hls/fmp4: inconsistent fragment initialization")
	}
	return frag, nil
}

// Read fetches and decrypts segment i.
func (r *TrackReader) Read(ctx context.Context, i int) ([]byte, error) {
	if r == nil || i < 0 || i >= len(r.track.Segments) {
		return nil, errors.New("hls/fmp4: invalid segment index")
	}
	data, err := fetchPiece(ctx, r.opts, r.track.Segments[i])
	if err != nil {
		return nil, err
	}
	return r.DecryptSegment(ctx, data)
}

func fetchPiece(ctx context.Context, opts OpenOptions, p Piece) ([]byte, error) {
	limit := opts.maxPieceBytes()
	var br *hls.ByteRange
	if p.Range != nil {
		if p.Range.Length <= 0 || p.Range.Length > limit || p.Range.Offset < 0 {
			return nil, errors.New("hls/fmp4: invalid playback range")
		}
		br = cloneByteRange(p.Range)
	}
	reqCtx, cancel := context.WithTimeout(ctx, opts.pieceTimeout())
	defer cancel()
	return hls.FetchResourceWithOptions(reqCtx, p.URL, br, hls.ResourceOptions{
		HTTPClient: opts.HTTPClient,
		Headers:    opts.Headers,
		MaxBytes:   limit,
	})
}

type timelineEntry struct {
	start        time.Duration
	video, audio int // -1 when only the other track starts at this entry
}

// Reader pairs a video [TrackReader] and an audio [TrackReader] over a merged
// presentation timeline so random seeks and sequential reads never need to
// fetch the stream prefix.
type Reader struct {
	Video, Audio *TrackReader
	timeline     []timelineEntry
	firstAudioMu sync.Mutex
	firstAudio   []byte
}

// Open concurrently initializes both tracks of plan using hc.
func Open(ctx context.Context, hc *http.Client, plan *Plan) (*Reader, error) {
	return OpenWithOptions(ctx, plan, OpenOptions{HTTPClient: hc})
}

// OpenWithOptions concurrently initializes both tracks of plan using opts.
func OpenWithOptions(ctx context.Context, plan *Plan, opts OpenOptions) (*Reader, error) {
	if plan == nil {
		return nil, errors.New("hls/fmp4: missing HLS plan")
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = http.DefaultClient
	}
	openCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		a        *TrackReader
		audioErr error
		done     = make(chan struct{})
	)
	go func() {
		defer close(done)
		a, audioErr = OpenTrack(openCtx, plan.Audio, opts)
		if audioErr != nil {
			cancel()
		}
	}()
	v, err := OpenTrack(openCtx, plan.Video, opts)
	if err != nil {
		cancel()
	}
	<-done
	if audioErr != nil && (err == nil || errors.Is(err, context.Canceled)) {
		return nil, fmt.Errorf("hls/fmp4: audio init: %w", audioErr)
	}
	if err != nil {
		return nil, fmt.Errorf("hls/fmp4: video init: %w", err)
	}
	return &Reader{
		Video:    v,
		Audio:    a,
		timeline: mergeTimeline(plan.Video, plan.Audio),
	}, nil
}

// mergeTimeline aligns audio and video segment start timestamps even when
// EXTINF durations, segment counts, or final partial segments differ.
func mergeTimeline(v, a Track) []timelineEntry {
	var out []timelineEntry
	var vt, at time.Duration
	for vi, ai := 0, 0; vi < len(v.Segments) || ai < len(a.Segments); {
		e := timelineEntry{video: -1, audio: -1}
		takeVideo := vi < len(v.Segments) && (ai == len(a.Segments) || vt <= at)
		takeAudio := ai < len(a.Segments) && (vi == len(v.Segments) || at <= vt)
		if takeVideo {
			e.start, e.video = vt, vi
			vt += time.Duration(v.Segments[vi].Duration * float64(time.Second))
			vi++
		}
		if takeAudio {
			e.start, e.audio = at, ai
			at += time.Duration(a.Segments[ai].Duration * float64(time.Second))
			ai++
		}
		out = append(out, e)
	}
	return out
}

func (r *Reader) Duration() time.Duration { return TrackDuration(r.Video.track) }
func (r *Reader) HasAudio() bool          { return r != nil && r.Audio != nil }
func (r *Reader) VideoMIMEType() string   { return `video/mp4; codecs="` + r.Video.track.Codec + `"` }
func (r *Reader) AudioMIMEType() string   { return `audio/mp4; codecs="` + r.Audio.track.Codec + `"` }
func (r *Reader) VideoInit() []byte       { return r.Video.Init() }
func (r *Reader) AudioInit() []byte       { return r.Audio.Init() }
func (r *Reader) SegmentCount() int       { return len(r.timeline) }

// SegmentInfo returns the merged timeline start offset for index i.
func (r *Reader) SegmentInfo(i int) (SegmentInfo, bool) {
	if r == nil || i < 0 || i >= len(r.timeline) {
		return SegmentInfo{}, false
	}
	return SegmentInfo{Index: i, Start: r.timeline[i].start}, true
}

// VideoSegmentAtTimeline maps a merged timeline index to its underlying video
// segment index and nominal HLS playlist start offset.
func (r *Reader) VideoSegmentAtTimeline(i int) (int, time.Duration, bool) {
	if r == nil || r.Video == nil || i < 0 || i >= len(r.timeline) {
		return -1, 0, false
	}
	vi := r.timeline[i].video
	if vi < 0 {
		return -1, 0, false
	}
	return vi, r.Video.SegmentStart(vi), true
}

// SegmentIndexForTime returns the merged timeline index covering seek time t,
// backing up until both video and audio fragments cover t.
func (r *Reader) SegmentIndexForTime(t time.Duration) int {
	if r == nil || len(r.timeline) == 0 {
		return 0
	}
	i := sort.Search(len(r.timeline), func(i int) bool { return r.timeline[i].start > t }) - 1
	var video, audio bool
	for ; i > 0; i-- {
		video = video || r.timeline[i].video >= 0
		audio = audio || r.timeline[i].audio >= 0
		if video && audio {
			return i
		}
	}
	return 0
}

// PrimeAudio fetches and caches audio segment 0 so callers can inspect the
// presentation origin before reading the first timeline entry.
func (r *Reader) PrimeAudio(ctx context.Context) ([]byte, error) {
	a, err := r.Audio.Read(ctx, 0)
	if err == nil {
		r.firstAudioMu.Lock()
		r.firstAudio = a
		r.firstAudioMu.Unlock()
	}
	return a, err
}

// ReadSegmentPair reads the video and/or audio fragment(s) scheduled at merged
// timeline index i. Safe for concurrent calls across distinct timeline indices.
func (r *Reader) ReadSegmentPair(ctx context.Context, i int) (video, audio []byte, err error) {
	if r == nil || i < 0 || i >= len(r.timeline) {
		return nil, nil, errors.New("hls/fmp4: invalid timeline index")
	}
	e := r.timeline[i]
	if e.video >= 0 {
		video, err = r.Video.Read(ctx, e.video)
	}
	if err == nil && e.audio >= 0 {
		if e.audio == 0 {
			r.firstAudioMu.Lock()
			audio = r.firstAudio
			r.firstAudio = nil
			r.firstAudioMu.Unlock()
		}
		if audio == nil {
			audio, err = r.Audio.Read(ctx, e.audio)
		}
	}
	return video, audio, err
}
