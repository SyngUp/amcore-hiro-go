package player

import (
	"context"
	"errors"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"

	coremp4 "github.com/SyngUp/amcore-hiro-go/mp4"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
	"github.com/SyngUp/amcore-hiro-go/player/spatial"
)

// Rebuffer hysteresis after starvation: once a read stalls for at least
// StarvedAfter while a download is still running, wait for rebufferDuration of
// compressed audio ahead of the read point (clamped to [rebufferMinBytes,
// rebufferMaxBytes], bounded by rebufferMaxWait) before resuming decode.
var (
	rebufferDuration = 4 * time.Second
	rebufferMinBytes = int64(128 << 10)
	rebufferMaxBytes = int64(4 << 20)
	rebufferMaxWait  = 6 * time.Second
)

// Stream is a decoded downloadable stream. Source returns the download decoded
// and its spectrum, for progress display and visualizers.
type Stream interface {
	audio.Decoder
	Close() error
	Source() (*Download, *Spectrum)
}

// downloadFile reads a download as a file, for MyGo's decoders: what's asked
// of it that isn't in yet, it waits for. A download whose size isn't known
// says it is as big as can be, so that nothing waits for all of it to come in
// just to know.
type downloadFile struct {
	dl          *Download
	ctx         context.Context
	seeking     bool
	tryCached   bool
	pos         int64
	rebufferBPS int64 // fallback bytes/sec once opened; 0 disables rebuffer during init
	now         func() time.Time
	isStarved   func() bool
	observedBPS func(readOff int64) int64
}

func (f *downloadFile) rebufferAhead(readOff int64) int64 {
	if f.rebufferBPS <= 0 || rebufferDuration <= 0 {
		return 0
	}
	bps := f.rebufferBPS
	if f.observedBPS != nil {
		if obs := f.observedBPS(readOff); obs > 0 {
			bps = obs
		}
	}
	ahead := int64(float64(bps) * rebufferDuration.Seconds())
	return min(max(ahead, rebufferMinBytes), rebufferMaxBytes)
}

func (f *downloadFile) waitNeed(need int64) error {
	f.dl.mu.Lock()
	ready := f.dl.n >= need || f.dl.done
	f.dl.mu.Unlock()
	if ready {
		return nil
	}
	if f.tryCached {
		return errNotBuffered
	}
	ctx := f.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	now := f.now
	if now == nil {
		now = time.Now
	}
	start := now()
	if err := f.dl.waitBytes(ctx, need, 0); err != nil || f.seeking {
		return err
	}

	ahead := f.rebufferAhead(need)
	if ahead <= 0 {
		return nil
	}
	starvedNow := now().Sub(start) >= StarvedAfter || (f.isStarved != nil && f.isStarved())
	if !starvedNow {
		return nil
	}
	return f.dl.waitBytes(ctx, need+ahead, rebufferMaxWait)
}

func (f *downloadFile) ReadAt(b []byte, off int64) (int, error) {
	if err := f.waitNeed(off + int64(len(b))); err != nil {
		return 0, err
	}
	f.dl.mu.Lock()
	defer f.dl.mu.Unlock()
	n, err := f.dl.readAt(b, off)
	if n < len(b) && err == nil {
		err = f.dl.err
		if err == nil {
			err = io.ErrUnexpectedEOF // cut short
		}
	}
	return n, err
}

func (f *downloadFile) Read(b []byte) (int, error) {
	if len(b) > 0 {
		if err := f.waitNeed(f.pos + 1); err != nil {
			return 0, err
		}
	}
	r := downloadReader{d: f.dl, pos: f.pos}
	n, err := r.Read(b)
	f.pos = r.pos
	return n, err
}

func (f *downloadFile) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		off += f.pos
	case io.SeekEnd:
		f.dl.mu.Lock()
		size := f.dl.size
		if f.dl.done {
			size = f.dl.n
		}
		f.dl.mu.Unlock()
		if size <= 0 {
			size = math.MaxInt64
		}
		off += size
	}
	if off < 0 {
		return 0, errors.New("player: seek before the start")
	}
	f.pos = off
	return off, nil
}

// DecodedStream decodes a download and measures the
// spectrum of what it decodes, for visualizers.
type DecodedStream struct {
	audio.Decoder
	header    coremp4.PlaybackHeader
	headerErr error
	dl        *Download
	file      *downloadFile
	jump      *seekWindow
	pos       int64 // the frame Read returns next
	ch        int
	spec      *Spectrum
	drop      func() // lets the download go, as the stream closes
	once      sync.Once
}

func defaultRebufferBPS(sampleRate int) int64 {
	switch {
	case sampleRate >= 176400:
		return 768 << 10 // ~6 Mbps (192/24 ALAC)
	case sampleRate >= 88200:
		return 384 << 10 // ~3 Mbps (96/24 ALAC)
	default:
		return 128 << 10 // ~1 Mbps (44.1/48 ALAC)
	}
}

// openDecoded opens dl with open, which decodes to 1..audio.MaxChannels
// interleaved float32 channels. Its spectrum is measured only where measure asks for it.
func openDecoded(dl *Download, open func(io.ReadSeeker) (audio.Decoder, error), measure bool, active *atomic.Bool) (*DecodedStream, error) {
	f := &downloadFile{dl: dl}
	d, err := open(f)
	if err != nil {
		return nil, err
	}
	if ch := d.Channels(); ch < 1 || ch > audio.MaxChannels {
		return nil, errors.New("player: unsupported channel count")
	}
	var spec *Spectrum
	if measure {
		spec = newSpectrumGated(d.SampleRate(), active)
	}
	s := &DecodedStream{Decoder: d, dl: dl, file: f, ch: d.Channels(), spec: spec, drop: dl.Close}
	f.rebufferBPS = defaultRebufferBPS(d.SampleRate())
	f.observedBPS = func(readOff int64) int64 {
		rate := d.SampleRate()
		if rate <= 0 || readOff <= 0 || s.pos < int64(rate*2) {
			return 0
		}
		return int64(float64(readOff) / (float64(s.pos) / float64(rate)))
	}
	return s, nil
}

func (s *DecodedStream) setRebufferBitRate(bitRate int) {
	if s.file != nil && bitRate > 0 {
		s.file.rebufferBPS = int64(bitRate / 8)
	}
}

func (s *DecodedStream) setStarved(fn func() bool) {
	if s.file != nil {
		s.file.isStarved = fn
	}
}

// mp4CodecName maps a recognized audio sample entry to a player codec.
// An EC-3 header alone cannot establish that the stream carries JOC.
func mp4CodecName(entry string) string {
	switch entry {
	case "alac":
		return "alac"
	case "mp4a":
		return "aac"
	case "ec-3":
		return "ec3"
	case "ac-3":
		return "ac3"
	}
	return ""
}

// openAudioStream dispatches dl to the live, FLAC, MP3, or MP4 decoder based on
// stream metadata and container magic.
func openAudioStream(dl *Download, st *StreamInfo, measure bool, active *atomic.Bool, layout spatial.Layout, binaural spatial.BinauralOptions) (*DecodedStream, error) {
	if dl.live != nil {
		return openLiveStream(dl, measure, active)
	}
	if isFLACStream(dl, st) {
		return openFLACStream(dl, measure, active)
	}
	if isMP3Stream(dl, st) {
		return openMP3Stream(dl, measure, active)
	}
	return openMP4Stream(dl, measure, active, layout, binaural)
}

// openMP4Stream opens an .m4a as OpenMP4Stream does, measuring its spectrum
// only where measure asks for it.
func openMP4Stream(dl *Download, measure bool, active *atomic.Bool, layout spatial.Layout, binaural spatial.BinauralOptions) (*DecodedStream, error) {
	if layout != "" && layout.Channels() == 0 {
		return nil, spatial.ErrUnsupported
	}
	if dl.live != nil {
		return openLiveStream(dl, measure, active)
	}
	s, err := openDecoded(dl, func(r io.ReadSeeker) (audio.Decoder, error) {
		return openMP4Decoder(r, layout, binaural)
	}, measure, active)
	if err != nil {
		return nil, err
	}
	if err := s.readPlaybackHeader(); err != nil {
		return nil, err
	}
	return s, nil
}

// OpenMP4Stream opens ALAC, AAC, AC-3 or EC-3 in MP4 and measures its
// decoded spectrum. Fragmented tracks can play as their fragments arrive.
func OpenMP4Stream(dl *Download) (*DecodedStream, error) {
	return openMP4Stream(dl, true, nil, "", spatial.BinauralOptions{})
}

// OpenSpatialMP4Stream requires an EC-3 JOC stream. As with OpenMP4Stream,
// the caller retains the download on failure and the stream owns it on success.
func OpenSpatialMP4Stream(dl *Download, layout spatial.Layout) (*DecodedStream, error) {
	return OpenSpatialMP4StreamWithOptions(dl, layout, spatial.BinauralOptions{})
}

// OpenSpatialMP4StreamWithOptions is like OpenSpatialMP4Stream with custom
// binaural head model, room externalization, and dynamics options.
func OpenSpatialMP4StreamWithOptions(dl *Download, layout spatial.Layout, opts spatial.BinauralOptions) (*DecodedStream, error) {
	if dl.live != nil || layout.Channels() == 0 {
		return nil, spatial.ErrUnsupported
	}
	s, err := openDecoded(dl, func(r io.ReadSeeker) (audio.Decoder, error) {
		return spatial.OpenMP4WithOptions(r, layout, opts)
	}, true, nil)
	if err != nil {
		return nil, err
	}
	if err = s.readPlaybackHeader(); err != nil {
		return nil, err
	}
	return s, nil
}

// ChannelMask preserves speaker positions through the spectrum wrapper.
func (s *DecodedStream) ChannelMask() uint32 { return audio.ChannelMask(s.Decoder) }

func (s *DecodedStream) Read(dst []float32) (int, error) {
	n, err := s.readAudio(dst)
	// A decoder may turn a truncated final fragment into a clean EOF.
	// Preserve the transfer failure before the mixer considers a handoff.
	if (err != nil || n == 0) && s.dl != nil {
		if cause := s.dl.Err(); cause != nil {
			err = cause
		}
	}
	if s.spec != nil && n > 0 {
		s.spec.feedSamples(s.pos, dst[:n], s.ch)
	}
	s.pos += int64(n / s.ch)
	return n, err
}

// SetReadContext scopes blocking reads to a single mixer generation.
func (s *DecodedStream) SetReadContext(ctx context.Context) {
	if s.file != nil {
		s.file.ctx = ctx
	}
}

func (s *DecodedStream) SetPosition(frame int64) error {
	s.pos = max(frame, 0)
	if n := s.Len(); n >= 0 {
		s.pos = min(s.pos, n)
	}
	if s.file != nil {
		s.file.seeking = true
		defer func() { s.file.seeking = false }()
		if s.header.Codec == "alac" || s.header.Codec == "mp4a" {
			return s.seekIndexed(s.pos)
		}
	}
	return s.Decoder.SetPosition(frame)
}

func (s *DecodedStream) Close() error {
	s.once.Do(s.drop)
	return nil
}

// Source returns the download decoded, and its spectrum.
func (s *DecodedStream) Source() (*Download, *Spectrum) { return s.dl, s.spec }
