package amhelper

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/cdnhttp/stream"
	"github.com/SyngUp/amcore-hiro-go/classic"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
	ammp4 "github.com/SyngUp/amcore-hiro-go/mp4"
)

const (
	tracksKept = 2000
	keysKept   = tracksKept
	trackTTL   = 7 * 24 * time.Hour
)

// Loudness re-exports [ammp4.Loudness] so in-process callers (e.g. Ringo) can
// access track and album loudness without an extra import.
type Loudness = ammp4.Loudness

// Track describes a resolved HLS or Classic audio rendition ready for decryption.
type Track struct {
	segments      []stream.MediaSegment
	MediaURL      string           `json:"-"`
	Keys          []string         `json:"-"`
	PrefetchFirst bool             `json:"-"`
	Classic       bool             `json:"-"`
	ClassicKey    classic.TrackKey `json:"-"`
	Codec         string           `json:"codec"`
	SampleRate    int              `json:"sampleRate"`
	BitDepth      int              `json:"bitDepth"`
	Bandwidth     int              `json:"bandwidth"`
	BitRate       int              `json:"bitRate,omitempty"`
	Seconds       float64          `json:"seconds,omitempty"`
	Loudness      *Loudness        `json:"loudness,omitempty"`
}

func (t Track) describe() string {
	if t.Codec == hls.CodecALAC {
		return fmt.Sprintf("%d Hz / %d bit ALAC", t.SampleRate, t.BitDepth)
	}
	if t.BitRate > 0 {
		return fmt.Sprintf("%s at %d kbps", t.Codec, t.BitRate/1000)
	}
	return t.Codec
}

// Timings reports per-step resolution latencies in milliseconds.
type Timings struct {
	M3U8   int64  `json:"m3u8,omitempty"`
	Master int64  `json:"master,omitempty"`
	Media  int64  `json:"media,omitempty"`
	Head   int64  `json:"head,omitempty"`
	Keys   int64  `json:"keys,omitempty"`
	Source string `json:"source,omitempty"`
}

const classicKind = "aac-classic"

func normalizeKind(kind string) (string, bool) {
	if kind == "" {
		return hls.CodecALAC, true
	}
	if low := strings.ToLower(strings.TrimSpace(kind)); low == classicKind || low == "classic" {
		return classicKind, true
	}
	c := hls.NormalizeAudioCodec(kind)
	return c, hls.KnownAudioCodec(c)
}

func trackCodecLabel(hlsCodec string) string {
	switch hlsCodec {
	case hls.CodecALAC:
		return "alac"
	case hls.CodecEC3:
		return "ec3"
	case hls.CodecAC3:
		return "ac3"
	default:
		return "aac"
	}
}

const (
	mediaPrefixBytes = 256 << 10
	mediaPrefixTTL   = 5 * time.Minute
	prefixesKept     = 8
)

type mediaPrefix struct {
	stream.Prefix
	at time.Time
}

func reusablePrefix(res *http.Response, raw []byte, want bool) *mediaPrefix {
	if want {
		if p := stream.ResponsePrefix(res, raw); p != nil {
			return &mediaPrefix{Prefix: *p, at: time.Now()}
		}
	}
	return nil
}

// resolveTrack probes the selected rendition for loudness and a reusable
// byte-0 prefix. Key acquisition overlaps with the probe.
func resolveTrack(
	ctx context.Context,
	client *http.Client,
	best hls.AudioVariant, media hls.MediaPlaylist, hlsCodec string,
	tm *Timings,
	onKeys func([]string, bool),
	onPrefix func(mediaURL string, p mediaPrefix),
) (Track, error) {
	prefetchFirst := len(media.Segments) > 0 && media.Segments[0].KeyURI == hls.PrefetchKey

	if onKeys != nil && len(media.Keys) > 0 {
		onKeys(media.Keys, prefetchFirst)
	}

	codecLabel := trackCodecLabel(hlsCodec)
	tr := Track{
		segments:      playbackSegments(media),
		MediaURL:      media.MediaURI,
		Keys:          media.Keys,
		PrefetchFirst: prefetchFirst,
		Codec:         codecLabel,
		Bandwidth:     best.Bandwidth,
		Seconds:       media.Duration,
	}
	if hlsCodec == hls.CodecALAC {
		tr.SampleRate, tr.BitDepth = best.SampleRate, best.BitDepth
	} else {
		tr.BitRate = hls.GroupBitRate(best.Audio)
	}

	// Best-effort loudness header probe: never fail playback if header read fails.
	start := time.Now()
	var err error
	var prefix *mediaPrefix
	tr.Loudness, prefix, err = fetchLoudness(ctx, client, media.MediaURI, media.HeadLen, onPrefix != nil)
	tm.Head = time.Since(start).Milliseconds()
	if _, blocked := mediahttp.Cooldown(err); blocked {
		return Track{}, err
	}
	if err != nil && ctx.Err() == nil {
		log.Printf("amhelper: loudness probe for %s: %v", best.Audio, errtext.Media(err))
	}
	if prefix != nil && onPrefix != nil {
		onPrefix(media.MediaURI, *prefix)
	}
	return tr, ctx.Err()
}

// A byte range is only meaningful within its own representation. Do not
// project multi-file playlists or timeline discontinuities onto one file.
func playbackSegments(m hls.MediaPlaylist) []stream.MediaSegment {
	if m.MapRange == nil || m.MapRange.Offset != 0 {
		return nil
	}
	out := make([]stream.MediaSegment, 0, len(m.Segments))
	for _, s := range m.Segments {
		if s.URI != m.MediaURI || s.ByteRange == nil || s.Discontinuity || s.MapURI != m.MediaURI || s.MapRange == nil ||
			s.MapRange.Offset != 0 || s.MapRange.Length != m.MapRange.Length {
			return nil
		}
		out = append(out, stream.MediaSegment{Offset: s.ByteRange.Offset, Length: s.ByteRange.Length, Duration: s.Duration})
	}
	return out
}

const maxHelperPlaylistBytes = 1 << 20

func getText(ctx context.Context, client *http.Client, rawURL string) (string, error) {
	body, _, err := getTextWithURL(ctx, client, rawURL)
	return body, err
}

func getTextWithURL(ctx context.Context, client *http.Client, rawURL string) (body, finalURL string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", "", err
	}
	res, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", "", mediahttp.Failure(res)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxHelperPlaylistBytes+1))
	if err != nil {
		return "", "", err
	}
	if len(b) > maxHelperPlaylistBytes {
		return "", "", fmt.Errorf("amhelper: playlist response exceeded %d bytes", maxHelperPlaylistBytes)
	}
	finalURL = rawURL
	if res.Request != nil && res.Request.URL != nil && res.Request.URL.String() != "" {
		finalURL = res.Request.URL.String()
	}
	return string(b), finalURL, nil
}

func fetchLoudness(ctx context.Context, client *http.Client, mediaURL string, headLen int, wantPrefix bool) (*Loudness, *mediaPrefix, error) {
	if headLen <= 0 || headLen > ammp4.MaxHeaderBytes {
		headLen = ammp4.MaxHeaderBytes
	}
	probeLen := headLen
	if wantPrefix && probeLen < mediaPrefixBytes {
		probeLen = mediaPrefixBytes
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", probeLen-1))
	res, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusPartialContent && res.StatusCode != http.StatusOK {
		return nil, nil, mediahttp.Failure(res)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, int64(probeLen)))
	if err != nil {
		return nil, nil, err
	}
	head, err := ammp4.ReadHeader(bytes.NewReader(raw))
	if err != nil {
		return nil, nil, err
	}
	l, _ := ammp4.ReadLoudness(head)

	return &l, reusablePrefix(res, raw, wantPrefix), nil
}

func fetchClassicLoudness(ctx context.Context, client *http.Client, mediaURL string, wantPrefix bool) (*Loudness, *mediaPrefix, error) {
	probeLen := mediaPrefixBytes
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", probeLen-1))
	res, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusPartialContent && res.StatusCode != http.StatusOK {
		return nil, nil, mediahttp.Failure(res)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, int64(probeLen)))
	if err != nil {
		return nil, nil, err
	}
	var loudness *Loudness
	if l, ok := ammp4.ReadLoudness(raw); ok {
		loudness = &l
	}
	return loudness, reusablePrefix(res, raw, wantPrefix), nil
}

// trackStore persists resolved tracks in <dir>/tracks.json with debounced
// atomic writes. FairPlay key persistence is handled by amcore.KeyStore.
type trackStore struct {
	dir string

	mu     sync.Mutex
	dirty  bool
	closed bool
	timer  *time.Timer
}

type keptTrack struct {
	Segments      []stream.MediaSegment `json:"segments,omitempty"`
	MediaURL      string                `json:"media"`
	Keys          []string              `json:"keys"`
	PrefetchFirst bool                  `json:"prefetchFirst,omitempty"`
	Verified      bool                  `json:"verified,omitempty"`
	Codec         string                `json:"codec,omitempty"`
	BitRate       int                   `json:"bitRate,omitempty"`
	SampleRate    int                   `json:"rate"`
	BitDepth      int                   `json:"bits"`
	Bandwidth     int                   `json:"bandwidth"`
	Seconds       float64               `json:"seconds,omitempty"`
	Loudness      *Loudness             `json:"loudness,omitempty"`
	At            time.Time             `json:"at"`
}

func (s *trackStore) load() map[string]cachedTrack {
	out := map[string]cachedTrack{}
	if s.dir == "" {
		return out
	}
	raw, err := os.ReadFile(filepath.Join(s.dir, "tracks.json"))
	if err != nil {
		return out
	}
	var kept map[string]keptTrack
	if json.Unmarshal(raw, &kept) != nil {
		return out
	}
	for k, t := range kept {
		if time.Since(t.At) < trackTTL && t.MediaURL != "" && len(t.Keys) > 0 && t.Loudness != nil && t.Loudness.Album != nil && len(t.Segments) > 0 {
			codec := t.Codec
			if codec == "" {
				codec = "alac"
			}
			out[k] = cachedTrack{
				t: Track{
					segments:      t.Segments,
					MediaURL:      t.MediaURL,
					Keys:          t.Keys,
					PrefetchFirst: t.PrefetchFirst,
					Codec:         codec,
					BitRate:       t.BitRate,
					SampleRate:    t.SampleRate,
					BitDepth:      t.BitDepth,
					Bandwidth:     t.Bandwidth,
					Seconds:       t.Seconds,
					Loudness:      t.Loudness,
				},
				at:       t.At,
				verified: t.Verified,
			}
		}
	}
	return out
}

func (s *trackStore) save(all func() map[string]cachedTrack) {
	if s.dir == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dirty || s.closed {
		return
	}
	s.dirty = true
	s.timer = time.AfterFunc(3*time.Second, func() {
		s.mu.Lock()
		if s.closed {
			s.dirty = false
			s.mu.Unlock()
			return
		}
		s.dirty = false
		s.mu.Unlock()
		kept := map[string]keptTrack{}
		for k, c := range all() {
			if c.t.Classic {
				// Never persist raw Classic AES keys or signed .m4p URLs to disk.
				continue
			}
			kept[k] = keptTrack{
				Segments:      c.t.segments,
				MediaURL:      c.t.MediaURL,
				Keys:          c.t.Keys,
				PrefetchFirst: c.t.PrefetchFirst,
				Verified:      c.verified,
				Codec:         c.t.Codec,
				BitRate:       c.t.BitRate,
				SampleRate:    c.t.SampleRate,
				BitDepth:      c.t.BitDepth,
				Bandwidth:     c.t.Bandwidth,
				Seconds:       c.t.Seconds,
				Loudness:      c.t.Loudness,
				At:            c.at,
			}
		}
		raw, err := json.Marshal(kept)
		// A purge closes the store before deleting its file. A timer which
		// took its snapshot before close must not republish it afterwards.
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return
		}
		if err == nil {
			err = atomicWriteFile(filepath.Join(s.dir, "tracks.json"), raw)
		}
		if err != nil {
			log.Printf("amhelper: persist tracks.json: %v", err)
		}
	})
}

func (s *trackStore) close() {
	s.mu.Lock()
	s.closed = true
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.mu.Unlock()
}

func atomicWriteFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tracks-*.part")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(data)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// lru keeps the n most recently used values. Not safe for concurrent use.
type lru[V any] struct {
	n     int
	order *list.List
	items map[string]*list.Element
}

type lruEntry[V any] struct {
	key string
	v   V
}

func newLRU[V any](n int) *lru[V] {
	return &lru[V]{n: n, order: list.New(), items: map[string]*list.Element{}}
}

func (c *lru[V]) get(key string) (V, bool) {
	if e, ok := c.items[key]; ok {
		c.order.MoveToFront(e)
		return e.Value.(lruEntry[V]).v, true
	}
	var zero V
	return zero, false
}

func (c *lru[V]) remove(key string) {
	if e, ok := c.items[key]; ok {
		c.order.Remove(e)
		delete(c.items, key)
	}
}

func (c *lru[V]) all() map[string]V {
	out := make(map[string]V, len(c.items))
	for e := c.order.Front(); e != nil; e = e.Next() {
		ent := e.Value.(lruEntry[V])
		out[ent.key] = ent.v
	}
	return out
}

func (c *lru[V]) put(key string, v V) {
	if e, ok := c.items[key]; ok {
		e.Value = lruEntry[V]{key, v}
		c.order.MoveToFront(e)
		return
	}
	c.items[key] = c.order.PushFront(lruEntry[V]{key, v})
	for c.order.Len() > c.n {
		last := c.order.Back()
		c.order.Remove(last)
		delete(c.items, last.Value.(lruEntry[V]).key)
	}
}
