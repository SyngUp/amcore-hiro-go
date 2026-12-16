package eac3

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"sort"
)

// ErrNoDolbyTrack reports an MP4/fMP4 container with no ec-3 or ac-3 audio track.
var ErrNoDolbyTrack = errors.New("eac3: no ec-3 or ac-3 audio track in MP4")

// A fixed-size run can name many samples without any per-sample bytes.
// Bound each table expansion by the moov memory budget, allowing for three
// 64-bit index entries (offset, size, end) per packet.
const maxPacketTableEntries = (128 << 20) / 24

// MP4Options configures an MP4Decoder opened by OpenMP4.
// Zero values choose uncompressed Hi-Fi discrete multichannel decoding:
// DRC disabled (scale 0), dither enabled, no dialnorm shift, and no downmix.
type MP4Options struct {
	// DRCScale overrides dynamic range compression scaling. When nil, DRC is
	// disabled (0) so music tracks preserve full studio dynamics.
	DRCScale *float32
	// TargetLevel sets dialnorm target dBFS (e.g. -31). Zero disables dialnorm.
	TargetLevel int
	// Dither enables/disables bap=0 and SPX fill noise. When nil, dither is on.
	Dither *bool
	// Downmix optionally folds multichannel output to LayoutStereo or LayoutMono.
	// Nil preserves all discrete channels (5.1 / 7.1).
	Downmix Layout
	// PreservePriming disables edit-list (edts/elst) priming and trailing
	// duration trimming so ReadInterleaved outputs every raw decoded sample
	// (matching ffmpeg elementary/raw decoding).
	PreservePriming bool
}

// MP4Decoder decodes an AC-3 ("ac-3") or Enhanced AC-3 ("ec-3") audio track
// from a progressive (.m4a) or fragmented (fMP4 / CMAF) MP4 stream directly to
// discrete multichannel float32 PCM in canonical SMPTE channel order.
type MP4Decoder struct {
	r      io.ReaderAt
	size   int64
	dec    *Decoder
	codec  string
	cfg    StreamConfig
	rate   int
	layout Layout

	// Sample index (full for progressive; lazily extended per moof for fragmented).
	offs  []int64
	sizes []int
	ends  []int64 // cumulative end frame in sample-rate units

	fragmented  bool
	trackID     uint32
	defaultSize uint32
	defaultDur  uint32
	timescale   int64
	nextBoxOff  int64
	allFound    bool

	prime  int64 // edit-list priming samples to discard
	frames int64 // total duration in frames (-1 if unknown until EOF)
	exact  bool

	nextPkt int
	pos     int64 // frames already delivered
	skip    int64 // frames to drop from decoded output before delivering
	pktBuf  []byte
	interl  []float32 // interleaved SMPTE scratch for current packet
	pend    []float32 // unread tail of interl
}

// OpenMP4 opens the first "ec-3" or "ac-3" audio track in r (progressive or
// fragmented MP4). It decodes the first packet during open to confirm exact
// output layout (including 7.1 dependent substreams) and then resets cleanly.
func OpenMP4(r io.ReadSeeker, opts MP4Options) (*MP4Decoder, error) {
	size, err := r.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, err
	}
	ra, ok := r.(io.ReaderAt)
	if !ok {
		ra = &seekReaderAt{r: r}
	}
	return OpenMP4ReaderAt(ra, size, opts)
}

// OpenMP4ReaderAt opens an MP4/fMP4 AC-3/E-AC-3 track from an io.ReaderAt of
// known size.
func OpenMP4ReaderAt(r io.ReaderAt, size int64, opts MP4Options) (*MP4Decoder, error) {
	tr, err := parseMP4DolbyTrack(r, size)
	if err != nil {
		return nil, err
	}

	dec := NewDecoder()
	if opts.DRCScale != nil {
		dec.SetDRCScale(*opts.DRCScale)
	} else {
		dec.SetDRCScale(0)
	}
	if opts.TargetLevel != 0 {
		dec.SetTargetLevel(opts.TargetLevel)
	}
	if opts.Dither != nil {
		dec.SetDither(*opts.Dither)
	}
	if opts.Downmix != nil {
		if err := dec.SetDownmix(opts.Downmix); err != nil {
			return nil, err
		}
	}

	m := &MP4Decoder{
		r:           r,
		size:        size,
		dec:         dec,
		codec:       tr.codec,
		cfg:         tr.cfg,
		rate:        tr.cfg.SampleRate,
		fragmented:  tr.fragmented,
		trackID:     tr.trackID,
		defaultSize: tr.defaultSize,
		defaultDur:  tr.defaultDur,
		timescale:   tr.timescale,
		nextBoxOff:  tr.nextOff,
		allFound:    !tr.fragmented,
		frames:      -1,
	}

	toFrames := func(v int64) int64 {
		if m.timescale <= 0 || m.rate <= 0 {
			return v
		}
		return v * int64(m.rate) / m.timescale
	}

	if !tr.fragmented {
		m.offs = tr.offs
		m.sizes = tr.sizes
		m.ends = make([]int64, len(tr.ends))
		for i, e := range tr.ends {
			m.ends[i] = toFrames(e)
		}
		if len(m.offs) == 0 {
			return nil, errors.New("eac3: MP4 track has no samples")
		}
		if !opts.PreservePriming {
			m.prime = toFrames(tr.prime)
		}
		m.frames = max(m.ends[len(m.ends)-1]-m.prime, 0)
		m.exact = true
	} else {
		if !opts.PreservePriming {
			m.prime = toFrames(tr.prime)
			if tr.duration > 0 {
				m.frames = max(toFrames(tr.duration)-m.prime, 0)
				m.exact = true
			}
		}
		if err := m.ensurePacket(0); err != nil {
			return nil, err
		}
		if len(m.offs) == 0 {
			return nil, errors.New("eac3: fragmented MP4 has no audio samples")
		}
	}

	// Probe the first packet to determine exact sample rate and discrete output
	// layout (including 7.1 dependent substreams), then reset filter-bank state.
	if err := m.readPacketBytes(0); err != nil {
		return nil, err
	}
	if err := m.dec.DecodeFrame(m.pktBuf); err != nil {
		return nil, fmt.Errorf("eac3: decode initial MP4 packet: %w", err)
	}
	if sr := m.dec.Header().Sync.SampleRate; sr > 0 {
		m.rate = sr
		if m.cfg.SampleRate == 0 {
			m.cfg.SampleRate = sr
		}
	}
	m.layout = m.dec.SMPTELayout()
	m.dec.Reset()
	m.skip = m.prime
	return m, nil
}

// Codec returns the MP4 sample-entry fourcc ("ec-3" or "ac-3").
func (m *MP4Decoder) Codec() string { return m.codec }

// Config returns the parsed dec3/dac3 configuration (including JOC signaling).
func (m *MP4Decoder) Config() StreamConfig { return m.cfg }

// SampleRate returns the audio sample rate in Hz (typically 48000).
func (m *MP4Decoder) SampleRate() int { return m.rate }

// Channels returns the number of decoded output channels (e.g. 6 for 5.1, 8 for 7.1).
func (m *MP4Decoder) Channels() int { return len(m.layout) }

// Layout returns the output channel layout in canonical SMPTE/WAV order.
func (m *MP4Decoder) Layout() Layout { return m.layout }

// Len returns the total audio length in frames (samples per channel), or -1 if
// unknown for an unindexed fragmented stream.
func (m *MP4Decoder) Len() int64 { return m.frames }

// Priming returns the edit-list (edts/elst) priming frames trimmed at start.
func (m *MP4Decoder) Priming() int64 { return m.prime }

// Decoder returns the underlying frame decoder (e.g. to inspect planar samples,
// Header, AuxData/EMDF, or Stats after NextAccessUnit).
func (m *MP4Decoder) Decoder() *Decoder { return m.dec }

// NextAccessUnit reads and decodes the next MP4 packet (access unit) into
// m.Decoder(). It returns the raw packet bytes (valid until the next call) and
// the number of decoded samples per channel, or io.EOF at end of track.
//
// Unlike ReadInterleaved, NextAccessUnit does not apply edit-list priming trim
// so callers inspecting frame-aligned EMDF/JOC metadata see every access unit.
func (m *MP4Decoder) NextAccessUnit() (packet []byte, samplesPerCh int, err error) {
	if err := m.ensurePacket(m.nextPkt); err != nil {
		return nil, 0, err
	}
	if m.nextPkt >= len(m.offs) {
		return nil, 0, io.EOF
	}
	if err := m.readPacketBytes(m.nextPkt); err != nil {
		return nil, 0, err
	}
	m.nextPkt++
	if err := m.dec.DecodeFrame(m.pktBuf); err != nil {
		return nil, 0, err
	}
	return m.pktBuf, len(m.dec.Samples(0)), nil
}

// ReadInterleaved decodes interleaved float32 samples in canonical SMPTE
// channel order into dst, applying edit-list priming and end padding trim.
// It returns the number of float32 values written (always a multiple of Channels()).
func (m *MP4Decoder) ReadInterleaved(dst []float32) (int, error) {
	ch := len(m.layout)
	if ch == 0 || len(dst) < ch {
		return 0, nil
	}
	for len(m.pend) == 0 {
		if err := m.ensurePacket(m.nextPkt); err != nil {
			return 0, err
		}
		if m.nextPkt >= len(m.offs) {
			return 0, io.EOF
		}
		if err := m.readPacketBytes(m.nextPkt); err != nil {
			return 0, err
		}
		m.nextPkt++
		if err := m.dec.DecodeFrame(m.pktBuf); err != nil {
			return 0, err
		}
		m.interl = m.dec.AppendInterleavedSMPTE(m.interl[:0])
		frames := int64(len(m.interl) / ch)
		drop := min(m.skip, frames)
		m.skip -= drop
		m.pend = m.interl[int(drop)*ch:]
	}
	want := len(dst) / ch * ch
	n := copy(dst[:want], m.pend)
	if m.exact {
		rem := (m.frames - m.pos) * int64(ch)
		if rem <= 0 {
			m.pend = nil
			return 0, io.EOF
		}
		if int64(n) > rem {
			n = int(rem)
		}
	}
	m.pend = m.pend[n:]
	m.pos += int64(n / ch)
	return n, nil
}

// SeekFrame seeks to frame (in samples per channel from start of audio),
// resetting filter-bank state and prerolling 1 packet for IMDCT overlap-add.
func (m *MP4Decoder) SeekFrame(frame int64) error {
	_, err := m.SeekAccessUnit(frame, 1)
	return err
}

// SeekAccessUnit positions NextAccessUnit at most preroll packets before the
// packet containing frame. The target is in presentation samples per channel,
// after priming. It returns the number of raw samples per channel to discard
// from the subsequent access units, including any priming and preroll. This
// lets a renderer warm its filters before trimming the reconstructed output.
// ReadInterleaved applies the same skip itself. Use one read mode per seek.
func (m *MP4Decoder) SeekAccessUnit(frame int64, preroll int) (skip int64, err error) {
	if preroll < 0 {
		return 0, errors.New("eac3: negative preroll")
	}
	frame = max(0, min(frame, math.MaxInt64-m.prime))
	if m.frames >= 0 {
		frame = min(frame, m.frames)
	}
	at := frame + m.prime
	for !m.allFound && (len(m.ends) == 0 || m.ends[len(m.ends)-1] <= at) {
		if err := m.scanNextFragment(); err != nil {
			return 0, err
		}
	}
	i := sort.Search(len(m.ends), func(k int) bool { return m.ends[k] > at })
	m.dec.Reset()
	m.pend = nil
	if m.frames >= 0 && frame >= m.frames || i >= len(m.offs) {
		m.nextPkt = len(m.offs)
		m.pos = m.frames
		m.skip = 0
		return 0, nil
	}
	m.nextPkt = max(0, i-preroll)
	m.pos = frame
	m.skip = at
	if m.nextPkt > 0 {
		m.skip -= m.ends[m.nextPkt-1]
	}
	return m.skip, nil
}

func (m *MP4Decoder) readPacketBytes(idx int) error {
	sz := m.sizes[idx]
	// One packet can carry multiple short enhanced syncframes.
	if sz <= 0 || sz > MaxAnyFrameSize*maxAccessUnitFrames*BlocksPerFrame {
		return errors.New("eac3: invalid MP4 packet size")
	}
	if m.offs[idx] < 0 || m.offs[idx] > m.size-int64(sz) {
		return io.ErrUnexpectedEOF
	}
	if cap(m.pktBuf) < sz {
		m.pktBuf = make([]byte, sz)
	}
	m.pktBuf = m.pktBuf[:sz]
	if n, err := m.r.ReadAt(m.pktBuf, m.offs[idx]); n != sz {
		if err == nil || errors.Is(err, io.EOF) {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	return nil
}

func (m *MP4Decoder) ensurePacket(idx int) error {
	for idx >= len(m.offs) && !m.allFound {
		if err := m.scanNextFragment(); err != nil {
			return err
		}
	}
	return nil
}

func (m *MP4Decoder) scanNextFragment() error {
	var hdr [16]byte
	for m.nextBoxOff <= m.size-8 {
		boxOff := m.nextBoxOff
		if n, err := m.r.ReadAt(hdr[:8], boxOff); err != nil {
			// Streaming readers use MaxInt64 until the download completes.
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				if n == 0 && m.size == math.MaxInt64 {
					m.finishFragments()
					return nil
				}
				return io.ErrUnexpectedEOF
			}
			return err
		}
		sz, hlen := int64(binary.BigEndian.Uint32(hdr[0:4])), int64(8)
		typ := string(hdr[4:8])
		switch sz {
		case 0:
			sz = m.size - boxOff
		case 1:
			if boxOff > m.size-16 {
				return io.ErrUnexpectedEOF
			}
			if _, err := m.r.ReadAt(hdr[8:16], boxOff+8); err != nil {
				if errors.Is(err, io.EOF) {
					return io.ErrUnexpectedEOF
				}
				return err
			}
			sz, hlen = int64(binary.BigEndian.Uint64(hdr[8:16])), 16
		}
		if sz < hlen || sz > m.size-boxOff {
			return io.ErrUnexpectedEOF
		}
		if typ != "moof" {
			m.nextBoxOff = boxOff + sz
			continue
		}
		if sz > 32<<20 {
			return errors.New("eac3: oversized moof box")
		}
		moof := make([]byte, sz-hlen)
		if _, err := m.r.ReadAt(moof, boxOff+hlen); err != nil {
			return err
		}
		before := len(m.offs)
		if err := m.parseMoof(moof, boxOff); err != nil {
			m.offs, m.sizes, m.ends = m.offs[:before], m.sizes[:before], m.ends[:before]
			return err
		}
		m.nextBoxOff = boxOff + sz
		if len(m.offs) > before {
			return nil
		}
	}
	if m.nextBoxOff != m.size {
		return io.ErrUnexpectedEOF
	}
	m.finishFragments()
	return nil
}

func (m *MP4Decoder) finishFragments() {
	m.allFound = true
	if len(m.ends) > 0 {
		actual := max(m.ends[len(m.ends)-1]-m.prime, 0)
		if m.frames < 0 || actual < m.frames {
			m.frames = actual
		}
		m.exact = true
	}
}

func (m *MP4Decoder) parseMoof(moof []byte, moofOff int64) error {
	var parseErr error
	var curEnd int64
	if len(m.ends) > 0 {
		curEnd = m.ends[len(m.ends)-1]
	}
	err := forEachBox(moof, func(typ string, body []byte) bool {
		if typ != "traf" {
			return true
		}
		tfhd := findChildBox(body, "tfhd")
		if len(tfhd) < 8 {
			parseErr = io.ErrUnexpectedEOF
			return false
		}
		flags := uint32(tfhd[1])<<16 | uint32(tfhd[2])<<8 | uint32(tfhd[3])
		tid := binary.BigEndian.Uint32(tfhd[4:8])
		if m.trackID != 0 && tid != m.trackID {
			return true
		}
		headerBytes := 8 + 4*bits.OnesCount32(flags&0x3a)
		if flags&1 != 0 {
			headerBytes += 8
		}
		if headerBytes > len(tfhd) {
			parseErr = io.ErrUnexpectedEOF
			return false
		}
		p := 8
		baseOff := moofOff
		if flags&0x000001 != 0 { // base-data-offset-present
			baseOff = int64(binary.BigEndian.Uint64(tfhd[p : p+8]))
			p += 8
		}
		if flags&0x000002 != 0 { // sample-description-index-present
			p += 4
		}
		defDur := m.defaultDur
		if flags&0x000008 != 0 { // default-sample-duration-present
			defDur = binary.BigEndian.Uint32(tfhd[p : p+4])
			p += 4
		}
		defSize := m.defaultSize
		if flags&0x000010 != 0 { // default-sample-size-present
			defSize = binary.BigEndian.Uint32(tfhd[p : p+4])
		}

		dataOff := baseOff
		err := forEachBox(body, func(t2 string, trun []byte) bool {
			if t2 != "trun" {
				return true
			}
			if len(trun) < 8 {
				parseErr = io.ErrUnexpectedEOF
				return false
			}
			tf := uint32(trun[1])<<16 | uint32(trun[2])<<8 | uint32(trun[3])
			count := int(binary.BigEndian.Uint32(trun[4:8]))
			// Check all optional fields before appending the first packet.
			// A short table must not look like an earlier end of programme.
			head := 8 + 4*bits.OnesCount32(tf&0x5)
			stride := 4 * bits.OnesCount32(tf&0xf00)
			if count < 0 || count > maxPacketTableEntries {
				parseErr = errors.New("eac3: invalid trun sample count")
				return false
			}
			if head > len(trun) || stride > 0 && count > (len(trun)-head)/stride {
				parseErr = io.ErrUnexpectedEOF
				return false
			}
			q := 8
			runOff := dataOff
			if tf&0x000001 != 0 { // data-offset-present
				runOff = baseOff + int64(int32(binary.BigEndian.Uint32(trun[q:q+4])))
				q += 4
			}
			if tf&0x000004 != 0 { // first-sample-flags-present
				q += 4
			}
			for range count {
				dur := defDur
				if tf&0x000100 != 0 {
					dur = binary.BigEndian.Uint32(trun[q : q+4])
					q += 4
				}
				sz := defSize
				if tf&0x000200 != 0 {
					sz = binary.BigEndian.Uint32(trun[q : q+4])
					q += 4
				}
				if tf&0x000400 != 0 {
					q += 4 // sample-flags
				}
				if tf&0x000800 != 0 {
					q += 4 // sample-composition-time-offset
				}
				if sz == 0 || runOff < 0 || runOff > m.size-int64(sz) {
					parseErr = io.ErrUnexpectedEOF
					return false
				}
				m.offs = append(m.offs, runOff)
				m.sizes = append(m.sizes, int(sz))
				durFrames := int64(dur)
				if m.timescale > 0 && m.rate > 0 {
					durFrames = int64(dur) * int64(m.rate) / m.timescale
				}
				if durFrames <= 0 {
					durFrames = SamplesPerFrame
				}
				curEnd += durFrames
				m.ends = append(m.ends, curEnd)
				runOff += int64(sz)
			}
			dataOff = runOff
			return true
		})
		if err != nil {
			parseErr = err
		}
		return parseErr == nil
	})
	if err != nil {
		return err
	}
	return parseErr
}

type mp4DolbyTrack struct {
	codec       string
	cfg         StreamConfig
	timescale   int64
	duration    int64
	prime       int64
	fragmented  bool
	trackID     uint32
	defaultDur  uint32
	defaultSize uint32
	nextOff     int64
	offs        []int64
	sizes       []int
	ends        []int64
}

func parseMP4DolbyTrack(r io.ReaderAt, size int64) (*mp4DolbyTrack, error) {
	var hdr [16]byte
	if size < 8 {
		return nil, ErrNoDolbyTrack
	}
	for off := int64(0); off <= size-8; {
		if _, err := r.ReadAt(hdr[:8], off); err != nil {
			return nil, ErrNoDolbyTrack
		}
		sz, hlen := int64(binary.BigEndian.Uint32(hdr[0:4])), int64(8)
		typ := string(hdr[4:8])
		switch sz {
		case 0:
			sz = size - off
		case 1:
			if off > size-16 {
				return nil, ErrNoDolbyTrack
			}
			if _, err := r.ReadAt(hdr[8:16], off+8); err != nil {
				return nil, ErrNoDolbyTrack
			}
			sz, hlen = int64(binary.BigEndian.Uint64(hdr[8:16])), 16
		}
		if sz < hlen || sz > size-off {
			return nil, errors.New("eac3: malformed MP4 top-level box")
		}
		if typ == "moov" {
			if sz > 128<<20 {
				return nil, errors.New("eac3: moov box too large")
			}
			moov := make([]byte, sz-hlen)
			if _, err := r.ReadAt(moov, off+hlen); err != nil {
				return nil, err
			}
			tr, err := parseMoovDolby(moov)
			if err != nil {
				return nil, err
			}
			tr.nextOff = off + sz
			return tr, nil
		}
		off += sz
	}
	return nil, ErrNoDolbyTrack
}

func parseMoovDolby(moov []byte) (*mp4DolbyTrack, error) {
	mvex := findChildBox(moov, "mvex")
	var found *mp4DolbyTrack
	var parseErr error
	err := forEachBox(moov, func(typ string, trak []byte) bool {
		if typ != "trak" {
			return true
		}
		mdia := findChildBox(trak, "mdia")
		hdlr := findChildBox(mdia, "hdlr")
		if len(hdlr) < 12 || string(hdlr[8:12]) != "soun" {
			return true
		}
		tr, err := parseTrakDolby(trak, mdia, mvex)
		if err != nil {
			if !errors.Is(err, ErrNoDolbyTrack) {
				parseErr = err
				return false
			}
			return true
		}
		found = tr
		return false
	})
	if err != nil {
		return nil, err
	}
	if parseErr != nil {
		return nil, parseErr
	}
	if found == nil {
		return nil, ErrNoDolbyTrack
	}
	return found, nil
}

func parseTrakDolby(trak, mdia, mvex []byte) (*mp4DolbyTrack, error) {
	tr := &mp4DolbyTrack{}
	mdhd := findChildBox(mdia, "mdhd")
	switch {
	case len(mdhd) >= 32 && mdhd[0] == 1:
		tr.timescale = int64(binary.BigEndian.Uint32(mdhd[20:24]))
		tr.duration = int64(binary.BigEndian.Uint64(mdhd[24:32]))
	case len(mdhd) >= 20:
		tr.timescale = int64(binary.BigEndian.Uint32(mdhd[12:16]))
		tr.duration = int64(binary.BigEndian.Uint32(mdhd[16:20]))
	}
	if tr.timescale <= 0 {
		return nil, errors.New("eac3: MP4 track missing mdhd timescale")
	}
	stbl := findChildBox(mdia, "minf", "stbl")
	stsd := findChildBox(stbl, "stsd")
	if err := parseDolbySTSD(stsd, tr); err != nil {
		return nil, err
	}

	// Track ID from tkhd.
	if tkhd := findChildBox(trak, "tkhd"); len(tkhd) >= 16 {
		at := 12
		if tkhd[0] == 1 && len(tkhd) >= 24 {
			at = 20
		}
		tr.trackID = binary.BigEndian.Uint32(tkhd[at : at+4])
	}

	// Edit list priming (edts/elst).
	if elst := findChildBox(trak, "edts", "elst"); len(elst) >= 8 {
		n := binary.BigEndian.Uint32(elst[4:8])
		b := elst[8:]
		for range n {
			var mediaTime int64
			if elst[0] == 1 {
				if len(b) < 20 {
					break
				}
				mediaTime = int64(binary.BigEndian.Uint64(b[8:16]))
				b = b[20:]
			} else {
				if len(b) < 12 {
					break
				}
				mediaTime = int64(int32(binary.BigEndian.Uint32(b[4:8])))
				b = b[12:]
			}
			if mediaTime >= 0 {
				tr.prime = mediaTime
				if tr.duration > 0 && tr.prime > tr.duration {
					tr.prime = tr.duration
				}
				break
			}
		}
	}

	// Progressive sample table vs fragmented moof/mdat.
	stsz := findChildBox(stbl, "stsz")
	hasStszSamples := len(stsz) >= 12 && binary.BigEndian.Uint32(stsz[8:12]) > 0
	if mvex != nil && !hasStszSamples {
		tr.fragmented = true
		err := forEachBox(mvex, func(typ string, body []byte) bool {
			if typ == "trex" && len(body) >= 24 && binary.BigEndian.Uint32(body[4:8]) == tr.trackID {
				tr.defaultDur = binary.BigEndian.Uint32(body[12:16])
				tr.defaultSize = binary.BigEndian.Uint32(body[16:20])
			}
			return true
		})
		return tr, err
	}
	if err := parseProgressiveTables(stbl, tr); err != nil {
		return nil, err
	}
	return tr, nil
}

func parseDolbySTSD(stsd []byte, tr *mp4DolbyTrack) error {
	if len(stsd) < 8+36 {
		return ErrNoDolbyTrack
	}
	entryCount := binary.BigEndian.Uint32(stsd[4:8])
	b := stsd[8:]
	for range entryCount {
		if len(b) < 36 {
			break
		}
		sz := int(binary.BigEndian.Uint32(b[0:4]))
		if sz < 36 || sz > len(b) {
			return errors.New("eac3: malformed stsd sample entry")
		}
		entry := b[:sz]
		b = b[sz:]
		fourcc := string(entry[4:8])
		if fourcc != "ec-3" && fourcc != "ac-3" {
			continue
		}
		tr.codec = fourcc
		sr := int(binary.BigEndian.Uint16(entry[32:34]))
		ch := int(binary.BigEndian.Uint16(entry[24:26]))
		inner := entry[36:]
		switch binary.BigEndian.Uint16(entry[16:18]) {
		case 1:
			inner = inner[min(16, len(inner)):]
		case 2:
			inner = inner[min(36, len(inner)):]
		}
		if wave := findChildBox(inner, "wave"); wave != nil {
			inner = wave
		}
		if fourcc == "ec-3" {
			if dec3 := findChildBox(inner, "dec3"); dec3 != nil {
				cfg, err := ParseDEC3(dec3)
				if err != nil {
					return err
				}
				tr.cfg = cfg
				return nil
			}
		} else {
			if dac3 := findChildBox(inner, "dac3"); dac3 != nil {
				cfg, err := ParseDAC3(dac3)
				if err != nil {
					return err
				}
				tr.cfg = cfg
				return nil
			}
		}
		// Fallback when dec3/dac3 child box is omitted: populate from sample entry.
		tr.cfg = StreamConfig{
			Codec:      fourcc,
			SampleRate: sr,
			Channels:   ch,
		}
		return nil
	}
	return ErrNoDolbyTrack
}

func parseProgressiveTables(stbl []byte, tr *mp4DolbyTrack) error {
	stsz := findChildBox(stbl, "stsz")
	if len(stsz) < 12 {
		return errors.New("eac3: missing stsz box")
	}
	fixedSize := binary.BigEndian.Uint32(stsz[4:8])
	count := int(binary.BigEndian.Uint32(stsz[8:12]))
	if count <= 0 {
		return errors.New("eac3: empty stsz table")
	}
	if count > maxPacketTableEntries || fixedSize == 0 && count > (len(stsz)-12)/4 {
		return errors.New("eac3: invalid stsz sample count")
	}
	sizes := make([]int, count)
	if fixedSize != 0 {
		for i := range sizes {
			sizes[i] = int(fixedSize)
		}
	} else {
		for i := range sizes {
			sizes[i] = int(binary.BigEndian.Uint32(stsz[12+i*4 : 16+i*4]))
		}
	}

	// Chunk offsets (stco or co64).
	var chunkOffs []int64
	if stco := findChildBox(stbl, "stco"); len(stco) >= 8 {
		n := int(binary.BigEndian.Uint32(stco[4:8]))
		if n < 0 || n > count || n > (len(stco)-8)/4 {
			return errors.New("eac3: truncated stco table")
		}
		chunkOffs = make([]int64, n)
		for i := range n {
			chunkOffs[i] = int64(binary.BigEndian.Uint32(stco[8+i*4 : 12+i*4]))
		}
	} else if co64 := findChildBox(stbl, "co64"); len(co64) >= 8 {
		n := int(binary.BigEndian.Uint32(co64[4:8]))
		if n < 0 || n > count || n > (len(co64)-8)/8 {
			return errors.New("eac3: truncated co64 table")
		}
		chunkOffs = make([]int64, n)
		for i := range n {
			chunkOffs[i] = int64(binary.BigEndian.Uint64(co64[8+i*8 : 16+i*8]))
		}
	} else {
		return errors.New("eac3: missing stco/co64 box")
	}

	// Sample-to-chunk (stsc).
	stsc := findChildBox(stbl, "stsc")
	if len(stsc) < 8 {
		return errors.New("eac3: missing stsc box")
	}
	stscN := int(binary.BigEndian.Uint32(stsc[4:8]))
	if stscN <= 0 || stscN > len(chunkOffs) || stscN > (len(stsc)-8)/12 {
		return errors.New("eac3: truncated stsc table")
	}
	type stscEntry struct {
		firstChunk, perChunk int
	}
	runs := make([]stscEntry, stscN)
	for i := range stscN {
		off := 8 + i*12
		runs[i] = stscEntry{
			firstChunk: int(binary.BigEndian.Uint32(stsc[off : off+4])),
			perChunk:   int(binary.BigEndian.Uint32(stsc[off+4 : off+8])),
		}
	}

	offs := make([]int64, 0, count)
	sampleIdx := 0
	for rIdx, run := range runs {
		endChunk := len(chunkOffs)
		if rIdx+1 < len(runs) && runs[rIdx+1].firstChunk-1 < endChunk {
			endChunk = runs[rIdx+1].firstChunk - 1
		}
		for c := run.firstChunk - 1; c < endChunk && sampleIdx < count; c++ {
			if c < 0 || c >= len(chunkOffs) {
				return errors.New("eac3: stsc chunk index out of range")
			}
			pos := chunkOffs[c]
			for range run.perChunk {
				if sampleIdx >= count {
					break
				}
				offs = append(offs, pos)
				pos += int64(sizes[sampleIdx])
				sampleIdx++
			}
		}
	}
	if len(offs) != count {
		return errors.New("eac3: stsc/stco sample count mismatch")
	}

	// Sample durations (stts).
	ends := make([]int64, 0, count)
	var cur int64
	if stts := findChildBox(stbl, "stts"); len(stts) >= 8 {
		n := int(binary.BigEndian.Uint32(stts[4:8]))
		if n < 0 || n > (len(stts)-8)/8 {
			return io.ErrUnexpectedEOF
		}
		for i := range n {
			sc := int(binary.BigEndian.Uint32(stts[8+i*8 : 12+i*8]))
			sd := int64(binary.BigEndian.Uint32(stts[12+i*8 : 16+i*8]))
			for range sc {
				if len(ends) >= count {
					break
				}
				cur += sd
				ends = append(ends, cur)
			}
		}
	}
	for len(ends) < count {
		cur += SamplesPerFrame
		ends = append(ends, cur)
	}

	tr.offs = offs
	tr.sizes = sizes
	tr.ends = ends
	return nil
}

// A search can stop at the requested child. Indexing walks every child and
// must distinguish a malformed extent from the end of a complete sequence.
func forEachBox(b []byte, fn func(typ string, body []byte) bool) error {
	for len(b) >= 8 {
		sz := uint64(binary.BigEndian.Uint32(b[0:4]))
		hlen := uint64(8)
		typ := string(b[4:8])
		switch sz {
		case 0:
			sz = uint64(len(b))
		case 1:
			if len(b) < 16 {
				return io.ErrUnexpectedEOF
			}
			sz = binary.BigEndian.Uint64(b[8:16])
			hlen = 16
		}
		if sz < hlen || sz > uint64(len(b)) {
			return io.ErrUnexpectedEOF
		}
		if !fn(typ, b[hlen:sz]) {
			return nil
		}
		b = b[sz:]
	}
	if len(b) != 0 {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func findChildBox(b []byte, path ...string) []byte {
	for _, want := range path {
		var found []byte
		forEachBox(b, func(typ string, body []byte) bool {
			if typ == want {
				found = body
				return false
			}
			return true
		})
		if found == nil {
			return nil
		}
		b = found
	}
	return b
}

type seekReaderAt struct {
	r io.ReadSeeker
}

func (s *seekReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if _, err := s.r.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	return io.ReadFull(s.r, p)
}
