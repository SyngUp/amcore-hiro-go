package eac3

import (
	"errors"
	"fmt"
)

// ErrBadConfig reports a truncated or malformed MP4 dec3/dac3 configuration box.
var ErrBadConfig = errors.New("eac3: malformed dec3/dac3 configuration")

// SubstreamConfig describes one independent substream declared inside an MP4
// EC3SpecificBox (dec3, ETSI TS 102 366 clause F.6) or AC3SpecificBox (dac3,
// clause F.4).
type SubstreamConfig struct {
	SampleRate          int
	BSID                uint8
	ASVC                bool
	BSMod               uint8
	Acmod               uint8
	LFEOn               bool
	NumDependentSub     uint8
	DependentChannelLoc uint16 // 9-bit chan_loc mask when NumDependentSub > 0
}

// Channels returns the channel count contributed by this substream, including
// standard 7.1 dependent channel locations when present.
func (s SubstreamConfig) Channels() int {
	n := acmodChannelCount(s.Acmod)
	if s.LFEOn {
		n++
	}
	if s.NumDependentSub > 0 {
		n += dec3ChanLocExtraChannels(s.DependentChannelLoc)
	}
	return n
}

// StreamConfig summarizes an MP4 AC-3 (dac3) or E-AC-3 (dec3) sample entry
// configuration box, including Dolby Atmos JOC signaling (ETSI TS 103 420 B.2).
type StreamConfig struct {
	Codec              string // "ec-3" or "ac-3"
	DataRateKbps       int
	SampleRate         int
	Channels           int
	Substreams         []SubstreamConfig
	HasJOC             bool  // flag_ec3_extension_type_a == 1
	JOCComplexityIndex uint8 // complexity_index_type_a (JOC decoding complexity index, e.g. 16)
}

var dac3BitRatesKbps = [32]int{
	32, 40, 48, 56, 64, 80, 96, 112,
	128, 160, 192, 224, 256, 320, 384, 448,
	512, 576, 640,
}

func fscodSampleRate(fscod uint8) int {
	switch fscod {
	case 0:
		return 48000
	case 1:
		return 44100
	case 2:
		return 32000
	default:
		return 0
	}
}

func acmodChannelCount(acmod uint8) int {
	switch acmod {
	case AcmodMono:
		return 1
	case AcmodDualMono, AcmodStereo:
		return 2
	case Acmod3F, Acmod2F1R:
		return 3
	case Acmod3F1R, Acmod2F2R:
		return 4
	case Acmod3F2R:
		return 5
	default:
		return 0
	}
}

// dec3ChanLocExtraChannels counts channels carried by a dependent substream's
// 9-bit chan_loc field (ETSI TS 102 366 Table F.3):
//
//	bit 8 (0x100): Lc/Rc pair (+2)
//	bit 7 (0x080): Lrs/Rrs pair (+2)
//	bit 6 (0x040): Cs (+1)
//	bit 5 (0x020): Ts (+1)
//	bit 4 (0x010): Lsd/Rsd pair (+2)
//	bit 3 (0x008): Lw/Rw pair (+2)
//	bit 2 (0x004): Lvh/Rvh pair (+2)
//	bit 1 (0x002): Cvh (+1)
//	bit 0 (0x001): LFE2 (+1)
func dec3ChanLocExtraChannels(chanLoc uint16) int {
	pairs := [5]uint16{0x100, 0x080, 0x010, 0x008, 0x004}
	singles := [4]uint16{0x040, 0x020, 0x002, 0x001}
	n := 0
	for _, mask := range pairs {
		if chanLoc&mask != 0 {
			n += 2
		}
	}
	for _, mask := range singles {
		if chanLoc&mask != 0 {
			n++
		}
	}
	return n
}

// ParseDAC3 parses the 3-byte payload of an MP4 AC3SpecificBox ("dac3",
// ETSI TS 102 366 clause F.4).
func ParseDAC3(payload []byte) (StreamConfig, error) {
	if len(payload) < 3 {
		return StreamConfig{}, fmt.Errorf("%w: dac3 requires 3 bytes, got %d", ErrBadConfig, len(payload))
	}
	r := newBitReader(payload)
	fscod := uint8(r.Uint32(2))
	bsid := uint8(r.Uint32(5))
	bsmod := uint8(r.Uint32(3))
	acmod := uint8(r.Uint32(3))
	lfeon := r.Bool()
	bitRateCode := r.Uint32(5)
	r.Skip(5) // reserved
	if err := r.Err(); err != nil {
		return StreamConfig{}, fmt.Errorf("%w: %v", ErrBadConfig, err)
	}
	sr := fscodSampleRate(fscod)
	if sr == 0 {
		return StreamConfig{}, fmt.Errorf("%w: invalid dac3 fscod %d", ErrBadConfig, fscod)
	}
	sub := SubstreamConfig{
		SampleRate: sr,
		BSID:       bsid,
		BSMod:      bsmod,
		Acmod:      acmod,
		LFEOn:      lfeon,
	}
	kbps := 0
	if int(bitRateCode) < len(dac3BitRatesKbps) {
		kbps = dac3BitRatesKbps[bitRateCode]
	}
	return StreamConfig{
		Codec:        "ac-3",
		DataRateKbps: kbps,
		SampleRate:   sr,
		Channels:     sub.Channels(),
		Substreams:   []SubstreamConfig{sub},
	}, nil
}

// ParseDEC3 parses the payload of an MP4 EC3SpecificBox ("dec3", ETSI TS 102 366
// clause F.6) including optional Dolby Atmos JOC signaling (ETSI TS 103 420 B.2).
func ParseDEC3(payload []byte) (StreamConfig, error) {
	if len(payload) < 5 {
		return StreamConfig{}, fmt.Errorf("%w: dec3 requires at least 5 bytes, got %d", ErrBadConfig, len(payload))
	}
	r := newBitReader(payload)
	dataRate := int(r.Uint32(13))
	numIndSub := int(r.Uint32(3)) + 1

	subs := make([]SubstreamConfig, 0, numIndSub)
	for i := range numIndSub {
		fscod := uint8(r.Uint32(2))
		bsid := uint8(r.Uint32(5))
		r.Skip(1) // reserved
		asvc := r.Bool()
		bsmod := uint8(r.Uint32(3))
		acmod := uint8(r.Uint32(3))
		lfeon := r.Bool()
		r.Skip(3) // reserved
		numDepSub := uint8(r.Uint32(4))
		var chanLoc uint16
		if numDepSub > 0 {
			chanLoc = uint16(r.Uint32(9))
		} else {
			r.Skip(1) // reserved
		}
		if err := r.Err(); err != nil {
			return StreamConfig{}, fmt.Errorf("%w: substream %d truncated: %v", ErrBadConfig, i, err)
		}
		sr := fscodSampleRate(fscod)
		if sr == 0 {
			return StreamConfig{}, fmt.Errorf("%w: substream %d invalid fscod %d", ErrBadConfig, i, fscod)
		}
		subs = append(subs, SubstreamConfig{
			SampleRate:          sr,
			BSID:                bsid,
			ASVC:                asvc,
			BSMod:               bsmod,
			Acmod:               acmod,
			LFEOn:               lfeon,
			NumDependentSub:     numDepSub,
			DependentChannelLoc: chanLoc,
		})
	}

	cfg := StreamConfig{
		Codec:        "ec-3",
		DataRateKbps: dataRate,
		SampleRate:   subs[0].SampleRate,
		Channels:     subs[0].Channels(),
		Substreams:   subs,
	}

	// Optional Dolby Atmos JOC extension (ETSI TS 103 420 Annex B.2):
	// 7 bits reserved + 1 bit flag_ec3_extension_type_a, followed by
	// 8 bits complexity_index_type_a when the flag is set.
	if r.BitsRemaining() >= 8 {
		r.Skip(7)
		if r.Bool() {
			cfg.HasJOC = true
			if r.BitsRemaining() >= 8 {
				cfg.JOCComplexityIndex = uint8(r.Uint32(8))
			}
		}
	}

	return cfg, nil
}
