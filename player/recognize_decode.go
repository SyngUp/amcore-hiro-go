package player

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/recognize"
	mygoaudio "github.com/egoist/mygo/audio"
	mygoaac "github.com/egoist/mygo/audio/aac"
	mygomp4 "github.com/egoist/mygo/audio/mp4"
	flacpcm "github.com/tphakala/go-flac/pcm"
	"github.com/tphakala/go-mp3"
)

const maxClipDecodeSeconds = 300

// ErrUnsupportedClipFormat reports an audio clip whose container or codec
// cannot be decoded by the local clip decoder.
var ErrUnsupportedClipFormat = errors.New("player: unsupported audio format (supported locally: M4A/ALAC/AAC, MP3, FLAC, WAV)")

// DecodeClipPureGo decodes WAV, FLAC, MP3, M4A/MP4/MOV (ALAC, AAC, HE-AAC),
// and ADTS AAC strictly in pure Go without external tools and resamples to
// 16 kHz mono signed 16-bit PCM suitable for recognize.Generate / SelectWindows.
func DecodeClipPureGo(filename string, data []byte) ([]int16, error) {
	if len(data) == 0 {
		return nil, ErrUnsupportedClipFormat
	}
	if len(data) > recognize.MaxAudioFileBytes {
		return nil, fmt.Errorf("player: audio clip exceeds %d MiB limit", recognize.MaxAudioFileBytes>>20)
	}

	ext := strings.ToLower(filepath.Ext(filename))
	switch {
	case isWAVClip(data) || ext == ".wav":
		if samples, err := decodeWAVClip(data); err == nil {
			return samples, nil
		}
	case isFLACClip(data) || ext == ".flac":
		if samples, err := decodeFLACClip(data); err == nil {
			return samples, nil
		}
	case isMP4Clip(data) || ext == ".m4a" || ext == ".mp4" || ext == ".mov":
		if samples, err := decodeMP4Clip(data); err == nil {
			return samples, nil
		}
	case isMP3Clip(data) || ext == ".mp3":
		if samples, err := decodeMP3Clip(data); err == nil {
			return samples, nil
		}
	case ext == ".aac":
		if samples, err := decodeADTSClip(data); err == nil {
			return samples, nil
		}
	}

	// Content-sniff fallback regardless of extension.
	if samples, err := decodeMP4Clip(data); err == nil {
		return samples, nil
	}
	if samples, err := decodeFLACClip(data); err == nil {
		return samples, nil
	}
	if samples, err := decodeWAVClip(data); err == nil {
		return samples, nil
	}
	if samples, err := decodeMP3Clip(data); err == nil {
		return samples, nil
	}
	if samples, err := decodeADTSClip(data); err == nil {
		return samples, nil
	}
	return nil, ErrUnsupportedClipFormat
}

func isWAVClip(b []byte) bool {
	return len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WAVE"
}

func isFLACClip(b []byte) bool {
	return len(b) >= 4 && string(b[0:4]) == "fLaC"
}

func isMP4Clip(b []byte) bool {
	return len(b) >= 8 && string(b[4:8]) == "ftyp"
}

func isMP3Clip(b []byte) bool {
	if len(b) >= 3 && string(b[0:3]) == "ID3" {
		return true
	}
	return len(b) >= 2 && b[0] == 0xff && (b[1]&0xe0) == 0xe0
}

func decodeMyGoClip(dec mygoaudio.Decoder) ([]int16, error) {
	ch := dec.Channels()
	sr := dec.SampleRate()
	if ch <= 0 || sr <= 0 {
		return nil, ErrUnsupportedClipFormat
	}
	maxSamples := sr * ch * maxClipDecodeSeconds
	buf := make([]float32, 4096*ch)
	var samples []float32
	for len(samples) < maxSamples {
		n, err := dec.Read(buf)
		if n > 0 {
			remain := maxSamples - len(samples)
			if n > remain {
				n = remain
			}
			samples = append(samples, buf[:n]...)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			if len(samples) >= recognize.MinClipSeconds*sr*ch {
				break
			}
			return nil, err
		}
	}
	if len(samples) == 0 {
		return nil, ErrUnsupportedClipFormat
	}
	return recognize.DownmixAndResampleTo16k(samples, ch, sr), nil
}

func decodeMP4Clip(data []byte) ([]int16, error) {
	dec, err := mygomp4.NewDecoder(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return decodeMyGoClip(dec)
}

func decodeADTSClip(data []byte) ([]int16, error) {
	dec, err := mygoaac.NewADTSDecoder(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return decodeMyGoClip(dec)
}

func decodeWAVClip(data []byte) ([]int16, error) {
	if !isWAVClip(data) {
		return nil, ErrUnsupportedClipFormat
	}
	var (
		audioFormat   uint16
		channels      uint16
		sampleRate    uint32
		bitsPerSample uint16
		pcmBytes      []byte
	)
	pos := 12
	for pos+8 <= len(data) {
		id := string(data[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		pos += 8
		if size < 0 || pos+size > len(data) {
			size = len(data) - pos
		}
		chunk := data[pos : pos+size]
		switch id {
		case "fmt ":
			if len(chunk) >= 16 {
				audioFormat = binary.LittleEndian.Uint16(chunk[0:2])
				channels = binary.LittleEndian.Uint16(chunk[2:4])
				sampleRate = binary.LittleEndian.Uint32(chunk[4:8])
				bitsPerSample = binary.LittleEndian.Uint16(chunk[14:16])
				if audioFormat == 0xfffe && len(chunk) >= 26 {
					audioFormat = binary.LittleEndian.Uint16(chunk[24:26])
				}
			}
		case "data":
			pcmBytes = chunk
		}
		pos += size
		if size%2 == 1 && pos < len(data) {
			pos++
		}
	}
	if channels == 0 || sampleRate == 0 || len(pcmBytes) == 0 {
		return nil, ErrUnsupportedClipFormat
	}
	bytesPerSample := int(bitsPerSample) / 8
	if bytesPerSample <= 0 {
		return nil, ErrUnsupportedClipFormat
	}
	frameBytes := bytesPerSample * int(channels)
	totalFrames := len(pcmBytes) / frameBytes
	maxFrames := int(sampleRate) * maxClipDecodeSeconds
	if totalFrames > maxFrames {
		totalFrames = maxFrames
	}
	samples := make([]float32, totalFrames*int(channels))
	switch {
	case audioFormat == 1 && bitsPerSample == 8:
		for i := range samples {
			samples[i] = (float32(pcmBytes[i]) - 128.0) / 128.0
		}
	case audioFormat == 1 && bitsPerSample == 16:
		for i := range samples {
			v := int16(binary.LittleEndian.Uint16(pcmBytes[i*2 : i*2+2]))
			samples[i] = float32(v) / 32768.0
		}
	case audioFormat == 1 && bitsPerSample == 24:
		for i := range samples {
			o := i * 3
			v := int32(pcmBytes[o]) | int32(pcmBytes[o+1])<<8 | int32(int8(pcmBytes[o+2]))<<16
			samples[i] = float32(v) / 8388608.0
		}
	case audioFormat == 1 && bitsPerSample == 32:
		for i := range samples {
			v := int32(binary.LittleEndian.Uint32(pcmBytes[i*4 : i*4+4]))
			samples[i] = float32(v) / 2147483648.0
		}
	case audioFormat == 3 && bitsPerSample == 32:
		for i := range samples {
			samples[i] = math.Float32frombits(binary.LittleEndian.Uint32(pcmBytes[i*4 : i*4+4]))
		}
	default:
		return nil, ErrUnsupportedClipFormat
	}
	return recognize.DownmixAndResampleTo16k(samples, int(channels), int(sampleRate)), nil
}

func decodeFLACClip(data []byte) ([]int16, error) {
	dec, err := flacpcm.NewDecoder(bytes.NewReader(data), flacpcm.WithConvertTo(16))
	if err != nil {
		return nil, err
	}
	info := dec.Info()
	ch := int(info.Channels)
	sr := int(info.SampleRate)
	if ch <= 0 || sr <= 0 {
		return nil, ErrUnsupportedClipFormat
	}
	maxSamples := sr * ch * maxClipDecodeSeconds
	buf := make([]byte, 32768)
	var samples []float32
	for len(samples) < maxSamples {
		n, err := dec.Read(buf)
		if n > 0 {
			pairs := n / 2
			if len(samples)+pairs > maxSamples {
				pairs = maxSamples - len(samples)
			}
			for i := range pairs {
				v := int16(binary.LittleEndian.Uint16(buf[i*2 : i*2+2]))
				samples = append(samples, float32(v)/32768.0)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	if len(samples) == 0 {
		return nil, ErrUnsupportedClipFormat
	}
	return recognize.DownmixAndResampleTo16k(samples, ch, sr), nil
}

func decodeMP3Clip(data []byte) ([]int16, error) {
	dec := mp3.NewDecoder()
	frameBuf := make([]float32, mp3.FrameSize*2)
	var (
		samples    []float32
		channels   int
		sampleRate int
		pos        int
	)
	for pos < len(data) {
		n, info, err := dec.DecodeFrame(data[pos:], frameBuf)
		if info.FrameBytes <= 0 {
			if err != nil {
				break
			}
			pos++
			continue
		}
		pos += info.FrameBytes
		if err != nil || n <= 0 || info.Channels <= 0 || info.SampleRate <= 0 {
			continue
		}
		if channels == 0 {
			channels = info.Channels
			sampleRate = info.SampleRate
		}
		if info.Channels != channels || info.SampleRate != sampleRate {
			continue
		}
		samples = append(samples, frameBuf[:n*channels]...)
		if len(samples) >= sampleRate*channels*maxClipDecodeSeconds {
			break
		}
	}
	if channels == 0 || sampleRate == 0 || len(samples) == 0 {
		return nil, ErrUnsupportedClipFormat
	}
	return recognize.DownmixAndResampleTo16k(samples, channels, sampleRate), nil
}
