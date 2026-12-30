package player

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
	"sync/atomic"

	flac "github.com/tphakala/go-flac"
	flacpcm "github.com/tphakala/go-flac/pcm"

	coremp4 "github.com/SyngUp/amcore-hiro-go/mp4"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
)

const (
	// replayGainToSoundCheckDB shifts ReplayGain 2.0 (-18 LUFS) to Apple Music's
	// Sound Check reference (-16 LKFS).
	replayGainToSoundCheckDB = 2.0

	// flacInt32Scale converts 32-bit signed integer PCM from go-flac/pcm into
	// normalized float32 samples in [-1, 1).
	flacInt32Scale = float32(1.0 / 2147483648.0)

	// maxFLACCommentBytes bounds VORBIS_COMMENT reads during lightweight probing.
	maxFLACCommentBytes = 256 << 10

	// flacReadFrames caps per-Read scratch allocation to 4096 stereo frames (~32 KiB).
	flacReadFrames = 4096
)

var errUnknownStreamSize = errors.New("player: stream size unknown")

// ProbeFile inspects a local MP4 audio, FLAC, or MP3 file via ReadAt without
// reading audio frames or large artwork blocks into memory. It returns
// populated StreamInfo metadata (Type, Codec, SampleRate, BitDepth, Size, and
// Sound Check / ReplayGain loudness) or an error wrapping [audio.ErrFormat]
// when the file is not a supported playable format.
func ProbeFile(r io.ReaderAt, size int64) (*StreamInfo, error) {
	if r == nil || size < 16 {
		return nil, audio.ErrFormat
	}
	var magic [10]byte
	if _, err := r.ReadAt(magic[:], 0); err != nil {
		return nil, err
	}
	if string(magic[:4]) == "fLaC" {
		return probeFLAC(r, size)
	}
	if isMP3Header(magic[:]) {
		return probeMP3(r, size)
	}
	header, err := coremp4.ProbePlaybackHeader(r, size)
	if err != nil {
		return nil, audio.ErrFormat
	}
	codec := mp4CodecName(header.Codec)
	if codec == "" {
		return nil, audio.ErrFormat
	}
	loudness, _ := coremp4.ReadLoudnessAt(r, size)
	info := LoudnessInfo(&loudness)
	info.Type = "m4a"
	info.Codec = codec
	info.Size = size
	info.BitDepth = header.BitDepth
	info.SampleRate = header.SampleRate
	return info, nil
}

// probeFLAC parses STREAMINFO and VORBIS_COMMENT metadata blocks via ReadAt
// and validates that the first audio frame starts with a legal FLAC sync code.
func probeFLAC(r io.ReaderAt, fileSize int64) (*StreamInfo, error) {
	off := int64(4)
	var (
		sawStreamInfo bool
		sampleRate    int
		channels      int
		bitDepth      int
		trackGain     float64
		trackPeak     float64
		albumGain     float64
		albumPeak     float64
	)
	for off+4 <= fileSize {
		var hdr [4]byte
		if _, err := r.ReadAt(hdr[:], off); err != nil {
			return nil, audio.ErrFormat
		}
		isLast := (hdr[0] & 0x80) != 0
		blockType := hdr[0] & 0x7F
		length := int64(hdr[1])<<16 | int64(hdr[2])<<8 | int64(hdr[3])
		payloadOff := off + 4
		if payloadOff+length > fileSize {
			return nil, audio.ErrFormat
		}
		switch blockType {
		case 0: // STREAMINFO
			if length != 34 {
				return nil, audio.ErrFormat
			}
			var body [34]byte
			if _, err := r.ReadAt(body[:], payloadOff); err != nil {
				return nil, audio.ErrFormat
			}
			packed := binary.BigEndian.Uint64(body[10:18])
			sampleRate = int((packed >> 44) & 0xFFFFF)
			channels = int((packed>>41)&0x7) + 1
			bitDepth = int((packed>>36)&0x1F) + 1
			if sampleRate <= 0 || channels < 1 || channels > 2 || bitDepth < 4 || bitDepth > 32 {
				return nil, audio.ErrFormat
			}
			sawStreamInfo = true
		case 4: // VORBIS_COMMENT
			if length > 0 && length <= maxFLACCommentBytes {
				raw := make([]byte, length)
				if _, err := r.ReadAt(raw, payloadOff); err == nil {
					tg, tp, ag, ap := parseFLACReplayGain(raw)
					if tg != 0 || tp != 0 {
						trackGain, trackPeak = tg, tp
					}
					if ag != 0 || ap != 0 {
						albumGain, albumPeak = ag, ap
					}
				}
			}
		}
		off = payloadOff + length
		if isLast {
			break
		}
	}
	if !sawStreamInfo || off+2 > fileSize {
		return nil, audio.ErrFormat
	}
	var syncHdr [2]byte
	if _, err := r.ReadAt(syncHdr[:], off); err != nil {
		return nil, audio.ErrFormat
	}
	if syncHdr[0] != 0xFF || (syncHdr[1]&0xFE) != 0xF8 {
		return nil, audio.ErrFormat
	}
	return &StreamInfo{
		Type:       "flac",
		Codec:      "flac",
		Size:       fileSize,
		SampleRate: sampleRate,
		BitDepth:   bitDepth,
		Gain:       trackGain,
		Peak:       trackPeak,
		AlbumGain:  albumGain,
		AlbumPeak:  albumPeak,
	}, nil
}

// parseFLACReplayGain extracts track and album ReplayGain fields from a
// VORBIS_COMMENT block and shifts gain values from -18 LUFS to Apple Music's
// -16 LKFS Sound Check reference.
func parseFLACReplayGain(raw []byte) (trackGain, trackPeak, albumGain, albumPeak float64) {
	if len(raw) < 8 {
		return 0, 0, 0, 0
	}
	vendorLen := int(binary.LittleEndian.Uint32(raw[0:4]))
	pos := 4 + vendorLen
	if vendorLen < 0 || pos+4 > len(raw) {
		return 0, 0, 0, 0
	}
	count := int(binary.LittleEndian.Uint32(raw[pos : pos+4]))
	pos += 4
	var hasTrackGain, hasAlbumGain bool
	for range count {
		if pos+4 > len(raw) {
			break
		}
		n := int(binary.LittleEndian.Uint32(raw[pos : pos+4]))
		pos += 4
		if n < 0 || pos+n > len(raw) {
			break
		}
		entry := string(raw[pos : pos+n])
		pos += n
		k, v, found := strings.Cut(entry, "=")
		if !found {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(k)) {
		case "REPLAYGAIN_TRACK_GAIN":
			if g, ok := parseReplayGainDB(v); ok {
				trackGain = g + replayGainToSoundCheckDB
				hasTrackGain = true
			}
		case "REPLAYGAIN_TRACK_PEAK":
			if p, ok := parseReplayGainPeak(v); ok {
				trackPeak = p
			}
		case "REPLAYGAIN_ALBUM_GAIN":
			if g, ok := parseReplayGainDB(v); ok {
				albumGain = g + replayGainToSoundCheckDB
				hasAlbumGain = true
			}
		case "REPLAYGAIN_ALBUM_PEAK":
			if p, ok := parseReplayGainPeak(v); ok {
				albumPeak = p
			}
		}
	}
	if !hasTrackGain {
		trackGain, trackPeak = 0, 0
	}
	if !hasAlbumGain {
		albumGain, albumPeak = 0, 0
	}
	return trackGain, trackPeak, albumGain, albumPeak
}

func parseReplayGainDB(raw string) (float64, bool) {
	s := strings.TrimSpace(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), "db"))
	g, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(g) || math.IsInf(g, 0) {
		return 0, false
	}
	return g, true
}

func parseReplayGainPeak(raw string) (float64, bool) {
	p, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || p <= 0 || math.IsNaN(p) || math.IsInf(p, 0) {
		return 0, false
	}
	return p, true
}

// flacSeekReader adapts downloadFile for go-flac/pcm so streams without a
// known Content-Length fail SeekEnd cleanly and decode forward-only instead of
// binary-searching up to math.MaxInt64.
type flacSeekReader struct {
	*downloadFile
}

func (r flacSeekReader) knownSize() bool {
	r.dl.mu.Lock()
	known := r.dl.done.Load() || r.dl.size > 0
	r.dl.mu.Unlock()
	return known
}

func (r flacSeekReader) Seek(off int64, whence int) (int64, error) {
	if whence == io.SeekEnd && !r.knownSize() {
		return 0, errUnknownStreamSize
	}
	return r.downloadFile.Seek(off, whence)
}

type flacDecoder struct {
	dec      *flacpcm.Decoder
	info     flac.StreamInfo
	seekable bool
	raw      []byte
	rem      [audio.MaxChannels * 4]byte // trailing partial PCM frame
	remLen   int
}

func newFLACDecoder(r io.ReadSeeker) (*flacDecoder, error) {
	return newFLACDecoderWithLimit(r, 2)
}

// Playback accepts mono and stereo. File recognition mixes all channels down.
func newFLACDecoderWithLimit(r io.ReadSeeker, maxChannels int) (*flacDecoder, error) {
	seekable := true
	if df, ok := r.(*downloadFile); ok {
		sr := flacSeekReader{downloadFile: df}
		seekable = sr.knownSize()
		r = sr
	}
	dec, err := flacpcm.NewDecoder(r, flacpcm.SkipMD5Verification(), flacpcm.WithConvertTo(32))
	if err != nil {
		return nil, err
	}
	info := dec.Info()
	if info.SampleRate <= 0 || info.Channels < 1 || info.Channels > maxChannels {
		return nil, errors.New("player: unsupported flac stream format")
	}
	return &flacDecoder{
		dec:      dec,
		info:     info,
		seekable: seekable,
	}, nil
}

func (d *flacDecoder) SampleRate() int { return d.info.SampleRate }
func (d *flacDecoder) Channels() int   { return d.info.Channels }
func (d *flacDecoder) Seekable() bool  { return d.seekable }

func (d *flacDecoder) Len() int64 {
	if d.info.TotalSamples == 0 {
		return -1
	}
	return int64(d.info.TotalSamples)
}

func (d *flacDecoder) SetPosition(frame int64) error {
	if !d.seekable {
		return flac.ErrSeekUnsupported
	}
	d.remLen = 0
	_, err := d.dec.SeekToSample(max(frame, 0))
	return err
}

func (d *flacDecoder) Read(dst []float32) (int, error) {
	ch := d.info.Channels
	maxFrames := len(dst) / ch
	if maxFrames == 0 {
		return 0, nil
	}
	frames := min(maxFrames, flacReadFrames)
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
			s := int32(binary.LittleEndian.Uint32(buf[i*4 : i*4+4]))
			dst[i] = float32(s) * flacInt32Scale
		}
		// Deliver complete samples first; pcm.Decoder keeps any error sticky for the next Read.
		return samples, nil
	}
	if readErr != nil {
		return 0, readErr
	}
	return 0, io.EOF
}

func normalizeStreamType(typ string) string {
	switch strings.ToLower(strings.TrimSpace(typ)) {
	case "flac", "audio/flac":
		return "flac"
	case "mp3", "audio/mpeg":
		return "mp3"
	case "", "m4a", "audio/mp4", "audio/x-m4a":
		return "m4a"
	default:
		return typ
	}
}

func isFLACStream(dl *Download, st *StreamInfo) bool {
	if st != nil && normalizeStreamType(st.Type) == "flac" {
		return true
	}
	var magic [4]byte
	n, _ := (&downloadFile{dl: dl}).ReadAt(magic[:], 0)
	return n == 4 && string(magic[:]) == "fLaC"
}

func openFLACStream(dl *Download, measure bool, active *atomic.Bool) (*DecodedStream, error) {
	var fd *flacDecoder
	s, err := openDecoded(dl, func(r io.ReadSeeker) (audio.Decoder, error) {
		var derr error
		fd, derr = newFLACDecoder(r)
		if derr != nil {
			return nil, derr
		}
		return fd, nil
	}, measure, active)
	if err != nil {
		return nil, err
	}
	s.header = coremp4.PlaybackHeader{
		Codec:      "flac",
		SampleRate: fd.info.SampleRate,
		Channels:   fd.info.Channels,
		BitDepth:   fd.info.BitDepth,
	}
	return s, nil
}
