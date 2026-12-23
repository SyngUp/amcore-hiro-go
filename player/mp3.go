package player

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"sync/atomic"

	mp3pcm "github.com/tphakala/go-mp3/pcm"

	coremp4 "github.com/SyngUp/amcore-hiro-go/mp4"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
)

const mp3ReadFrames = 4096

var errMP3SeekUnsupported = errors.New("player: mp3 stream is not seekable")

// parseID3v2Size validates a 10-byte ID3v2 header and returns the total byte
// length (header + tag body + optional v2.4 footer). ok is false when b is not
// a structurally valid ID3v2 header.
func parseID3v2Size(b []byte) (int64, bool) {
	if len(b) < 10 || b[0] != 'I' || b[1] != 'D' || b[2] != '3' {
		return 0, false
	}
	if b[3] < 2 || b[3] > 4 || b[4] != 0 {
		return 0, false
	}
	if (b[6]|b[7]|b[8]|b[9])&0x80 != 0 {
		return 0, false
	}
	sz := int64(b[6])<<21 | int64(b[7])<<14 | int64(b[8])<<7 | int64(b[9])
	total := int64(10) + sz
	if b[3] == 4 && (b[5]&0x10) != 0 {
		total += 10
	}
	return total, true
}

// isMP3FrameSync reports whether b begins with a valid MPEG Audio Layer III
// frame sync header (rejecting AAC ADTS 0xFF 0xF1/0xF9 where layer == 0).
func isMP3FrameSync(b []byte) bool {
	if len(b) < 4 {
		return false
	}
	if b[0] != 0xFF || (b[1]&0xE0) != 0xE0 {
		return false
	}
	version := (b[1] >> 3) & 0x03
	layer := (b[1] >> 1) & 0x03
	bitrateIdx := (b[2] >> 4) & 0x0F
	sampleRateIdx := (b[2] >> 2) & 0x03
	return version != 0x01 && layer == 0x01 && bitrateIdx != 0x0F && sampleRateIdx != 0x03
}

// isMP3Header reports whether b begins with a structurally valid ID3v2 tag or
// a valid MPEG Audio Layer III frame sync header.
func isMP3Header(b []byte) bool {
	if len(b) >= 10 && b[0] == 'I' && b[1] == 'D' && b[2] == '3' {
		_, ok := parseID3v2Size(b)
		return ok
	}
	return isMP3FrameSync(b)
}

// probeMP3 inspects an MP3 file via ReadAt without decoding the whole file.
func probeMP3(r io.ReaderAt, fileSize int64) (*StreamInfo, error) {
	if r == nil || fileSize < 16 {
		return nil, audio.ErrFormat
	}
	var hdr [10]byte
	if _, err := r.ReadAt(hdr[:], 0); err != nil {
		return nil, audio.ErrFormat
	}
	if hdr[0] == 'I' && hdr[1] == 'D' && hdr[2] == '3' {
		tagEnd, ok := parseID3v2Size(hdr[:])
		if !ok || tagEnd >= fileSize {
			return nil, audio.ErrFormat
		}
	} else if !isMP3FrameSync(hdr[:4]) {
		return nil, audio.ErrFormat
	}
	sr := io.NewSectionReader(r, 0, fileSize)
	dec, err := mp3pcm.NewDecoder(sr, mp3pcm.WithF32())
	if err != nil {
		return nil, audio.ErrFormat
	}
	info := dec.Info()
	if info.SampleRate <= 0 || info.Channels < 1 || info.Channels > 2 {
		return nil, audio.ErrFormat
	}
	return &StreamInfo{
		Type:       "mp3",
		Codec:      "mp3",
		SampleRate: info.SampleRate,
		Size:       fileSize,
	}, nil
}

// mp3SeekReader adapts *downloadFile for go-mp3/pcm so decoder initialization
// never blocks waiting for unbuffered tail bytes (e.g. go-mp3's ID3v1 / CBR
// duration probe via SeekEnd on tagless streams), while preserving normal
// seeks once initialization finishes.
type mp3SeekReader struct {
	*downloadFile
	initPhase bool
}

func (r *mp3SeekReader) knownSize() bool {
	r.dl.mu.Lock()
	known := r.dl.done || r.dl.size > 0
	r.dl.mu.Unlock()
	return known
}

func (r *mp3SeekReader) downloadedDone() bool {
	r.dl.mu.Lock()
	done := r.dl.done
	r.dl.mu.Unlock()
	return done
}

func (r *mp3SeekReader) Seek(off int64, whence int) (int64, error) {
	if whence == io.SeekEnd {
		if !r.knownSize() || (r.initPhase && !r.downloadedDone()) {
			return 0, errUnknownStreamSize
		}
	}
	return r.downloadFile.Seek(off, whence)
}

type mp3Decoder struct {
	dec      *mp3pcm.Decoder
	info     mp3pcm.Info
	seekable bool
	raw      []byte
	rem      [8]byte // at most 2ch * 4 bytes - 1 trailing partial frame bytes
	remLen   int
}

func newMP3Decoder(r io.ReadSeeker) (*mp3Decoder, error) {
	seekable := true
	var sr *mp3SeekReader
	if df, ok := r.(*downloadFile); ok {
		sr = &mp3SeekReader{downloadFile: df, initPhase: true}
		seekable = sr.knownSize()
		r = sr
	}
	dec, err := mp3pcm.NewDecoder(r, mp3pcm.WithF32())
	if sr != nil {
		sr.initPhase = false
	}
	if err != nil {
		return nil, err
	}
	info := dec.Info()
	if info.SampleRate <= 0 || info.Channels < 1 || info.Channels > 2 {
		return nil, errors.New("player: unsupported mp3 stream format")
	}
	return &mp3Decoder{
		dec:      dec,
		info:     info,
		seekable: seekable,
	}, nil
}

func (d *mp3Decoder) SampleRate() int { return d.info.SampleRate }
func (d *mp3Decoder) Channels() int   { return d.info.Channels }
func (d *mp3Decoder) Seekable() bool  { return d.seekable }

func (d *mp3Decoder) Len() int64 {
	if d.info.TotalSamples == 0 || d.info.TotalSamples > math.MaxInt64 {
		return -1
	}
	return int64(d.info.TotalSamples)
}

func (d *mp3Decoder) SetPosition(frame int64) error {
	if !d.seekable {
		return errMP3SeekUnsupported
	}
	d.remLen = 0
	_, err := d.dec.SeekToSample(max(frame, 0))
	return err
}

func (d *mp3Decoder) Read(dst []float32) (int, error) {
	ch := d.info.Channels
	maxFrames := len(dst) / ch
	if maxFrames == 0 {
		return 0, nil
	}
	frames := min(maxFrames, mp3ReadFrames)
	frameBytes := ch * 4
	needBytes := frames * frameBytes
	if cap(d.raw) < needBytes {
		d.raw = make([]byte, needBytes)
	}
	buf := d.raw[:needBytes]

	filled := 0
	if d.remLen > 0 {
		copy(buf, d.rem[:d.remLen])
		filled = d.remLen
		d.remLen = 0
	}

	var readErr error
	for filled < frameBytes {
		n, err := d.dec.Read(buf[filled:])
		filled += n
		if err != nil {
			readErr = err
			break
		}
		if n == 0 {
			break
		}
	}

	completeFrames := filled / frameBytes
	completeBytes := completeFrames * frameBytes
	if leftover := filled - completeBytes; leftover > 0 {
		copy(d.rem[:], buf[completeBytes:filled])
		d.remLen = leftover
	}

	samples := completeFrames * ch
	if samples > 0 {
		_ = dst[samples-1]
		_ = buf[completeBytes-1]
		for i := range samples {
			dst[i] = math.Float32frombits(binary.LittleEndian.Uint32(buf[i*4 : i*4+4]))
		}
		return samples, nil
	}
	if readErr != nil {
		if errors.Is(readErr, io.ErrUnexpectedEOF) {
			return 0, io.EOF
		}
		return 0, readErr
	}
	return 0, io.EOF
}

func isMP3Stream(dl *Download, st *StreamInfo) bool {
	if st != nil && normalizeStreamType(st.Type) == "mp3" {
		return true
	}
	var magic [10]byte
	n, _ := (&downloadFile{dl: dl}).ReadAt(magic[:], 0)
	return n >= 4 && isMP3Header(magic[:n])
}

func openMP3Stream(dl *Download, measure bool, active *atomic.Bool) (*DecodedStream, error) {
	var md *mp3Decoder
	s, err := openDecoded(dl, func(r io.ReadSeeker) (audio.Decoder, error) {
		var derr error
		md, derr = newMP3Decoder(r)
		if derr != nil {
			return nil, derr
		}
		return md, nil
	}, measure, active)
	if err != nil {
		return nil, err
	}
	s.header = coremp4.PlaybackHeader{
		Codec:      "mp3",
		SampleRate: md.info.SampleRate,
		Channels:   md.info.Channels,
	}
	return s, nil
}
