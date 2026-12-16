// Package spatial decodes E-AC-3 joint object coding and renders the resulting
// objects to speakers or headphones. The JOC and OAMD syntax follows ETSI
// TS 103 420 V1.2.1. The renderer is an independent implementation.
package spatial

import (
	"errors"
	"fmt"
)

const (
	// Samples is the number of PCM samples per channel in a JOC access unit.
	Samples = 1536
	// MaxObjects includes speaker-anchored channels and the bypassed LFE.
	MaxObjects = 16
	// MaxUpdates is the maximum number of position changes per access unit.
	MaxUpdates = 8
)

var (
	// ErrNoJOC means no spatial payload was found in the syncframe.
	ErrNoJOC = errors.New("spatial: no JOC metadata")
	// ErrInvalid describes malformed or inconsistent spatial metadata.
	ErrInvalid = errors.New("spatial: invalid bitstream")
	// ErrUnsupported describes a profile or layout the decoder cannot reproduce.
	ErrUnsupported = errors.New("spatial: unsupported configuration")
)

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}
func unsupported(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrUnsupported, fmt.Sprintf(format, a...))
}

// Metadata is a self-contained snapshot of a single access unit. The order of
// objects is the same in every Update and in the decoded PCM. The JOC rows
// correspond to these objects in order, skipping the LFE.
type Metadata struct {
	Sequence   int
	Downmix    int // Table 47 index. 3 and 4 require surround phase correction.
	Inputs     int // full-band downmix channels, excluding LFE
	ClipGain   float32
	Rows       int
	Row        [MaxObjects]Row
	Objects    int
	Beds       int
	ISF        int
	Dynamic    int
	LFE        int                // object index, -1 when absent
	Bed        [MaxObjects]string // speaker label, empty for ISF and dynamic objects
	Distribute bool
	Updates    int
	Update     [MaxUpdates]Update
	Trim       Trim
	// MissingCodecData records a deviation from TS 103 420 table 56 found in
	// otherwise decodable streams. No codec-specific fields are needed by JOC.
	MissingCodecData bool
}

// Row describes the parameters coded for one JOC reconstruction row.
// A zero Points count means the row was not transmitted.
type Row struct {
	Bands, Points       int
	Sparse, Fine, Steep bool
	Offset              [2]int // one-based first QMF slot for each steep transition
}

// Update contains target properties for all objects. Start is the offset
// from the first sample of the access unit, including the EMDF sample offset.
// Ramp is the number of samples over which to move to the new properties.
type Update struct {
	Start, Ramp int
	Object      [MaxObjects]Object
}

// Object describes one OAMD slot. X increases left to right, Y front to back
// (both 0..1), Z floor to ceiling (-1..1), with ear height at zero. Width,
// Depth and Height are normalized extents. Gain is linear, zero means silence.
type Object struct {
	Active                    bool
	Gain, Priority            float32
	X, Y, Z                   float32
	Width, Depth, Height      float32
	Distance                  float32 // 1 at the room boundary, +Inf for a source at infinity
	Divergence                float32
	ScreenFactor, DepthFactor float32
	Zone                      int
	Elevation, Snap           bool
}

// Trim retains the authored downmix adjustments. A reserved Warp value is
// reported, never interpreted as a change to the listener's room.
type Trim struct {
	Warp, Mode int
	Config     [9]TrimConfig
	Disabled   [MaxObjects]bool
}

// TrimConfig holds authored trim and balance data for one reproduction setup.
type TrimConfig struct {
	Default, Disabled              bool
	CenterDB, SurroundDB, HeightDB float32
	HeightBalance, SurroundBalance float32
}

// CheckProfile reports deviations accepted by ParseMetadata for compatibility.
// Invalid lengths, incomplete objects and mismatched payload groups always fail
// during parsing, independently of this check.
func (m *Metadata) CheckProfile() error {
	if m.MissingCodecData {
		return invalid("EMDF codecdatae is unset (table 56)")
	}
	if m.Trim.Warp > 1 {
		return invalid("reserved OAMD warp_mode %d", m.Trim.Warp)
	}
	return nil
}

// ParseMetadata inspects the assembled bytes from eac3.Decoder.AuxData. It
// checks framing, payload sizes, matrices and the mapping to OAMD slots.
// Protection fields are bounded and skipped, not authenticated.
func ParseMetadata(aux []byte) (Metadata, error) {
	var m Metadata
	err := parseMetadata(aux, &m, nil)
	return m, err
}

func parseMetadata(aux []byte, m *Metadata, p *parameters) error {
	*m = Metadata{LFE: -1}
	pair, err := findPayloads(aux)
	if err != nil {
		return err
	}
	m.MissingCodecData = !pair.joc.codec || !pair.oamd.codec
	if err := parseJOC(pair.joc.bits, m, p); err != nil {
		return fmt.Errorf("JOC: %w", err)
	}
	if err := parseOAMD(pair.oamd.bits, pair.oamd.offset, m); err != nil {
		return fmt.Errorf("OAMD: %w", err)
	}
	n := m.Objects
	if m.LFE >= 0 {
		n--
	}
	if m.Rows != n {
		return invalid("%d JOC rows for %d full-band objects", m.Rows, n)
	}
	return nil
}
