package recognize

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"strings"
)

const (
	// TargetSampleRate is the 16 kHz mono sample rate required by Shazam signatures.
	TargetSampleRate = 16000

	// SignatureURIPrefix precedes the base64-encoded binary signature.
	SignatureURIPrefix = "data:audio/vnd.shazam.sig;base64,"

	// MinClipSeconds is the minimum audio duration accepted for recognition.
	MinClipSeconds = 3
	// WindowSeconds is the optimal single-signature duration for Shazam matching.
	WindowSeconds = 12
	// MaxAudioFileBytes bounds local audio clips decoded for recognition (64 MiB).
	MaxAudioFileBytes = 64 << 20

	sigMagic1          uint32 = 0xcafe2580
	sigMagic2          uint32 = 0x94119c00
	sigHeaderBytes            = 48
	sigChunkSizeMarker uint32 = 0x40000000
	sigBandBase        uint32 = 0x60030040
	sigFixedValue      uint32 = (15 << 19) + 0x40000
)

var (
	// ErrInvalidSignature reports a malformed binary or URI-encoded signature.
	ErrInvalidSignature = errors.New("recognize: invalid signature")
	// ErrAudioTooShort reports input shorter than MinClipSeconds.
	ErrAudioTooShort = errors.New("recognize: audio clip is shorter than 3 seconds")
)

// FrequencyPeak is a single constellation peak in a frequency band.
type FrequencyPeak struct {
	FFTPass          uint32
	PeakMagnitude    uint16
	CorrectedFreqBin uint16
}

// Signature holds the decoded Shazam acoustic fingerprint for one audio window.
type Signature struct {
	SampleRateHz  uint32
	NumberSamples uint32
	Bands         [4][]FrequencyPeak
}

// DurationMS returns the clip duration represented by this signature in milliseconds.
func (s Signature) DurationMS() int {
	if s.SampleRateHz == 0 {
		return 0
	}
	return int(float64(s.NumberSamples) / float64(s.SampleRateHz) * 1000.0)
}

// PeakCount returns the total number of extracted constellation peaks across all bands.
func (s Signature) PeakCount() int {
	return len(s.Bands[0]) + len(s.Bands[1]) + len(s.Bands[2]) + len(s.Bands[3])
}

// Window is one selected audio segment ready to be fingerprinted.
type Window struct {
	StartSec float64
	Samples  []int16
}

// Generate computes a Shazam acoustic signature from 16 kHz mono signed 16-bit PCM.
func Generate(pcm []int16) Signature {
	var (
		ringSamples     [fftSize]int16
		ringSampleIdx   int
		windowed        [fftSize]float32
		fftRe, fftIm    [fftSize]float64
		fftOutputs      [256][fftBins]float32
		fftOutputIdx    uint8
		spreadOutputs   [256][fftBins]float32
		spreadOutputIdx uint8
		numSpreadFFTs   uint32
	)

	sig := Signature{
		SampleRateHz:  TargetSampleRate,
		NumberSamples: uint32(len(pcm)),
	}

	freqNeighborOffsets := [...]int{-10, -7, -4, -3, 1, 2, 5, 8}
	timeNeighborOffsets := [...]int{-53, -45, 165, 172, 179, 186, 193, 200, 214, 221, 228, 235, 242, 249}

	const hop = 128
	for off := 0; off+hop <= len(pcm); off += hop {
		copy(ringSamples[ringSampleIdx:ringSampleIdx+hop], pcm[off:off+hop])
		ringSampleIdx = (ringSampleIdx + hop) & (fftSize - 1)

		for i := range fftSize {
			windowed[i] = float32(ringSamples[(i+ringSampleIdx)&(fftSize-1)]) * hannWindow2048[i]
		}

		dst := &fftOutputs[fftOutputIdx]
		realFFT2048(&windowed, &fftRe, &fftIm, dst)
		fftOutputIdx++

		// Frequency-domain and time-domain spreading.
		realLast := &fftOutputs[fftOutputIdx-1]
		spread := &spreadOutputs[spreadOutputIdx]
		*spread = *realLast
		for p := 0; p <= fftBins-3; p++ {
			v := spread[p]
			if spread[p+1] > v {
				v = spread[p+1]
			}
			if spread[p+2] > v {
				v = spread[p+2]
			}
			spread[p] = v
		}
		spreadCopy := *spread
		for _, back := range [3]uint8{1, 3, 6} {
			prev := &spreadOutputs[spreadOutputIdx-back]
			for p := range fftBins {
				if spreadCopy[p] > prev[p] {
					prev[p] = spreadCopy[p]
				}
			}
		}
		spreadOutputIdx++
		numSpreadFFTs++

		if numSpreadFFTs < 46 {
			continue
		}

		fftMinus46 := &fftOutputs[fftOutputIdx-46]
		fftMinus49 := &spreadOutputs[spreadOutputIdx-49]
		const minPeak = float32(1.0 / 64.0)

		for bin := 10; bin <= 1014; bin++ {
			center := fftMinus46[bin]
			if center < minPeak || center < fftMinus49[bin-1] {
				continue
			}

			var maxFreqNeighbor float32
			for _, delta := range freqNeighborOffsets {
				if v := fftMinus49[bin+delta]; v > maxFreqNeighbor {
					maxFreqNeighbor = v
				}
			}
			if center <= maxFreqNeighbor {
				continue
			}

			maxNeighbor := maxFreqNeighbor
			for _, tDelta := range timeNeighborOffsets {
				other := &spreadOutputs[(int(spreadOutputIdx)+tDelta)&255]
				if v := other[bin-1]; v > maxNeighbor {
					maxNeighbor = v
				}
			}
			if center <= maxNeighbor {
				continue
			}

			peakMag := math.Max(math.Log(float64(center)), 1.0/64.0)*1477.3 + 6144.0
			peakBefore := math.Max(math.Log(float64(fftMinus46[bin-1])), 1.0/64.0)*1477.3 + 6144.0
			peakAfter := math.Max(math.Log(float64(fftMinus46[bin+1])), 1.0/64.0)*1477.3 + 6144.0

			variation1 := peakMag*2.0 - peakBefore - peakAfter
			if variation1 <= 0 {
				continue
			}
			variation2 := (peakAfter - peakBefore) * 32.0 / variation1
			correctedBin := bin*64 + int(variation2)
			if correctedBin < 0 || correctedBin > 65535 {
				continue
			}

			freqHz := int(float64(correctedBin) * (float64(TargetSampleRate) / 2.0 / 1024.0 / 64.0))
			var band int
			switch {
			case freqHz >= 250 && freqHz <= 519:
				band = 0
			case freqHz >= 520 && freqHz <= 1449:
				band = 1
			case freqHz >= 1450 && freqHz <= 3499:
				band = 2
			case freqHz >= 3500 && freqHz <= 5500:
				band = 3
			default:
				continue
			}

			mag := peakMag
			if mag < 0 {
				mag = 0
			} else if mag > 65535 {
				mag = 65535
			}
			sig.Bands[band] = append(sig.Bands[band], FrequencyPeak{
				FFTPass:          numSpreadFFTs - 46,
				PeakMagnitude:    uint16(mag),
				CorrectedFreqBin: uint16(correctedBin),
			})
		}
	}

	return sig
}

// SelectWindows picks up to maxWindows representative 12-second clips from
// 16 kHz mono PCM, favoring high-energy middle regions so long silent intros
// do not cause missed matches.
func SelectWindows(pcm []int16, maxWindows int) ([]Window, error) {
	if len(pcm) < MinClipSeconds*TargetSampleRate {
		return nil, ErrAudioTooShort
	}
	if maxWindows <= 0 {
		maxWindows = 3
	}

	winLen := WindowSeconds * TargetSampleRate
	if len(pcm) <= winLen {
		return []Window{{StartSec: 0, Samples: pcm}}, nil
	}

	// Score candidate 12s windows every 2 seconds by RMS energy, gently
	// preferring windows away from the very beginning/end.
	step := 2 * TargetSampleRate
	type candidate struct {
		start int
		rms   float64
		score float64
	}
	var cands []candidate
	totalRange := float64(len(pcm) - winLen)
	for start := 0; start+winLen <= len(pcm); start += step {
		rms := windowRMS(pcm[start : start+winLen])
		pos := float64(start) / totalRange // 0..1
		// Gentle center weighting: 1.0 at middle, 0.75 at edges.
		centerWeight := 1.0 - 0.5*math.Abs(pos-0.5)
		cands = append(cands, candidate{start: start, rms: rms, score: rms * centerWeight})
	}
	if len(cands) == 0 {
		mid := (len(pcm) - winLen) / 2
		return []Window{{StartSec: float64(mid) / TargetSampleRate, Samples: pcm[mid : mid+winLen]}}, nil
	}

	// Pick non-overlapping highest-scoring windows (at least 8s apart).
	minGap := 8 * TargetSampleRate
	var picked []Window
	used := make([]bool, len(cands))
	for len(picked) < maxWindows {
		bestIdx := -1
		bestScore := -1.0
		for i, c := range cands {
			if used[i] {
				continue
			}
			if c.score > bestScore {
				bestScore = c.score
				bestIdx = i
			}
		}
		if bestIdx < 0 {
			break
		}
		chosen := cands[bestIdx]
		picked = append(picked, Window{
			StartSec: float64(chosen.start) / TargetSampleRate,
			Samples:  pcm[chosen.start : chosen.start+winLen],
		})
		for i, c := range cands {
			diff := c.start - chosen.start
			if diff < 0 {
				diff = -diff
			}
			if diff < minGap {
				used[i] = true
			}
		}
	}
	return picked, nil
}

// EncodeWindows selects up to maxWindows representative windows from 16 kHz
// mono PCM and returns wire-ready EncodedSignature entries.
func EncodeWindows(pcm []int16, maxWindows int) ([]EncodedSignature, error) {
	wins, err := SelectWindows(pcm, maxWindows)
	if err != nil {
		return nil, err
	}
	out := make([]EncodedSignature, 0, len(wins))
	for _, w := range wins {
		sig := Generate(w.Samples)
		uri, err := sig.EncodeURI()
		if err != nil {
			return nil, err
		}
		out = append(out, EncodedSignature{
			URI:      uri,
			SampleMS: sig.DurationMS(),
			StartSec: w.StartSec,
		})
	}
	return out, nil
}

func windowRMS(samples []int16) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	// Stride by 8 samples for fast energy estimation.
	count := 0
	for i := 0; i < len(samples); i += 8 {
		v := float64(samples[i])
		sum += v * v
		count++
	}
	if count == 0 {
		return 0
	}
	return math.Sqrt(sum / float64(count))
}

func sampleRateID(hz uint32) (uint32, bool) {
	switch hz {
	case 8000:
		return 1, true
	case 11025:
		return 2, true
	case 16000:
		return 3, true
	case 32000:
		return 4, true
	case 44100:
		return 5, true
	case 48000:
		return 6, true
	default:
		return 0, false
	}
}

func sampleRateFromID(id uint32) (uint32, bool) {
	switch id {
	case 1:
		return 8000, true
	case 2:
		return 11025, true
	case 3:
		return 16000, true
	case 4:
		return 32000, true
	case 5:
		return 44100, true
	case 6:
		return 48000, true
	default:
		return 0, false
	}
}

// EncodeBinary serializes the signature into Shazam's binary wire format.
func (s Signature) EncodeBinary() ([]byte, error) {
	srID, ok := sampleRateID(s.SampleRateHz)
	if !ok {
		return nil, fmt.Errorf("%w: unsupported sample rate %d", ErrInvalidSignature, s.SampleRateHz)
	}

	var buf bytes.Buffer
	buf.Grow(512)
	writeU32 := func(v uint32) {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], v)
		buf.Write(b[:])
	}

	// 48-byte fixed header.
	writeU32(sigMagic1)
	writeU32(0) // crc32 placeholder
	writeU32(0) // size_minus_header placeholder
	writeU32(sigMagic2)
	writeU32(0)
	writeU32(0)
	writeU32(0)
	writeU32(srID << 27)
	writeU32(0)
	writeU32(0)
	writeU32(s.NumberSamples + uint32(float32(s.SampleRateHz)*0.24))
	writeU32(sigFixedValue)

	// First chunk repeats size_minus_header.
	writeU32(sigChunkSizeMarker)
	writeU32(0) // size_minus_header placeholder

	var peaksBuf bytes.Buffer
	for band, peaks := range s.Bands {
		if len(peaks) == 0 {
			continue
		}
		peaksBuf.Reset()
		var prevPass uint32
		for _, p := range peaks {
			if p.FFTPass < prevPass {
				return nil, fmt.Errorf("%w: non-monotonic peak pass %d < %d", ErrInvalidSignature, p.FFTPass, prevPass)
			}
			if p.FFTPass-prevPass >= 255 {
				peaksBuf.WriteByte(0xff)
				var b [4]byte
				binary.LittleEndian.PutUint32(b[:], p.FFTPass)
				peaksBuf.Write(b[:])
				prevPass = p.FFTPass
			}
			peaksBuf.WriteByte(byte(p.FFTPass - prevPass))
			var b [4]byte
			binary.LittleEndian.PutUint16(b[0:2], p.PeakMagnitude)
			binary.LittleEndian.PutUint16(b[2:4], p.CorrectedFreqBin)
			peaksBuf.Write(b[:])
			prevPass = p.FFTPass
		}

		writeU32(sigBandBase + uint32(band))
		writeU32(uint32(peaksBuf.Len()))
		buf.Write(peaksBuf.Bytes())
		if pad := (4 - peaksBuf.Len()%4) % 4; pad > 0 {
			var zeros [3]byte
			buf.Write(zeros[:pad])
		}
	}

	out := buf.Bytes()
	sizeMinusHeader := uint32(len(out) - sigHeaderBytes)
	binary.LittleEndian.PutUint32(out[8:12], sizeMinusHeader)
	binary.LittleEndian.PutUint32(out[sigHeaderBytes+4:sigHeaderBytes+8], sizeMinusHeader)
	binary.LittleEndian.PutUint32(out[4:8], crc32.ChecksumIEEE(out[8:]))
	return out, nil
}

// EncodeURI encodes the signature as a Shazam data URI.
func (s Signature) EncodeURI() (string, error) {
	raw, err := s.EncodeBinary()
	if err != nil {
		return "", err
	}
	return SignatureURIPrefix + base64.StdEncoding.EncodeToString(raw), nil
}

// DecodeBinary parses and validates a binary Shazam signature.
func DecodeBinary(data []byte) (Signature, error) {
	if len(data) < sigHeaderBytes+8 {
		return Signature{}, fmt.Errorf("%w: too short", ErrInvalidSignature)
	}
	magic1 := binary.LittleEndian.Uint32(data[0:4])
	wantCRC := binary.LittleEndian.Uint32(data[4:8])
	sizeMinusHeader := binary.LittleEndian.Uint32(data[8:12])
	magic2 := binary.LittleEndian.Uint32(data[12:16])
	shiftedSR := binary.LittleEndian.Uint32(data[28:32])
	samplesPlus := binary.LittleEndian.Uint32(data[40:44])

	if magic1 != sigMagic1 || magic2 != sigMagic2 {
		return Signature{}, fmt.Errorf("%w: bad magic", ErrInvalidSignature)
	}
	if uint64(sizeMinusHeader) != uint64(len(data)-sigHeaderBytes) {
		return Signature{}, fmt.Errorf("%w: size mismatch", ErrInvalidSignature)
	}
	if crc32.ChecksumIEEE(data[8:]) != wantCRC {
		return Signature{}, fmt.Errorf("%w: crc mismatch", ErrInvalidSignature)
	}

	sr, ok := sampleRateFromID(shiftedSR >> 27)
	if !ok {
		return Signature{}, fmt.Errorf("%w: invalid sample rate id", ErrInvalidSignature)
	}
	offset := uint32(float32(sr) * 0.24)
	if samplesPlus < offset {
		return Signature{}, fmt.Errorf("%w: invalid sample count", ErrInvalidSignature)
	}

	chunk0Type := binary.LittleEndian.Uint32(data[48:52])
	chunk0Size := binary.LittleEndian.Uint32(data[52:56])
	if chunk0Type != sigChunkSizeMarker || uint64(chunk0Size) != uint64(len(data)-sigHeaderBytes) {
		return Signature{}, fmt.Errorf("%w: invalid root chunk", ErrInvalidSignature)
	}

	sig := Signature{
		SampleRateHz:  sr,
		NumberSamples: samplesPlus - offset,
	}

	pos := sigHeaderBytes + 8
	for pos < len(data) {
		if pos+8 > len(data) {
			return Signature{}, fmt.Errorf("%w: truncated band header", ErrInvalidSignature)
		}
		bandID := binary.LittleEndian.Uint32(data[pos : pos+4])
		bandSizeU32 := binary.LittleEndian.Uint32(data[pos+4 : pos+8])
		pos += 8
		if bandID < sigBandBase || bandID-sigBandBase >= 4 {
			return Signature{}, fmt.Errorf("%w: invalid band id 0x%x", ErrInvalidSignature, bandID)
		}
		if uint64(bandSizeU32) > uint64(len(data)-pos) {
			return Signature{}, fmt.Errorf("%w: truncated band payload", ErrInvalidSignature)
		}
		bandSize := int(bandSizeU32)

		band := int(bandID - sigBandBase)
		chunk := data[pos : pos+bandSize]
		var fftPass uint32
		for i := 0; i < len(chunk); {
			delta := chunk[i]
			i++
			if delta == 0xff {
				if i+4 > len(chunk) {
					return Signature{}, fmt.Errorf("%w: truncated pass jump", ErrInvalidSignature)
				}
				fftPass = binary.LittleEndian.Uint32(chunk[i : i+4])
				i += 4
				continue
			}
			if i+4 > len(chunk) {
				return Signature{}, fmt.Errorf("%w: truncated peak", ErrInvalidSignature)
			}
			if uint32(delta) > math.MaxUint32-fftPass {
				return Signature{}, fmt.Errorf("%w: fft pass overflow", ErrInvalidSignature)
			}
			fftPass += uint32(delta)
			sig.Bands[band] = append(sig.Bands[band], FrequencyPeak{
				FFTPass:          fftPass,
				PeakMagnitude:    binary.LittleEndian.Uint16(chunk[i : i+2]),
				CorrectedFreqBin: binary.LittleEndian.Uint16(chunk[i+2 : i+4]),
			})
			i += 4
		}
		pad := (4 - bandSize%4) % 4
		if pos+bandSize+pad > len(data) {
			return Signature{}, fmt.Errorf("%w: truncated padding", ErrInvalidSignature)
		}
		pos += bandSize + pad
	}

	return sig, nil
}

// DecodeURI decodes and validates a Shazam data URI signature.
func DecodeURI(uri string) (Signature, error) {
	encoded, ok := strings.CutPrefix(strings.TrimSpace(uri), SignatureURIPrefix)
	if !ok {
		return Signature{}, fmt.Errorf("%w: missing data URI prefix", ErrInvalidSignature)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return Signature{}, fmt.Errorf("%w: %v", ErrInvalidSignature, err)
	}
	return DecodeBinary(raw)
}
