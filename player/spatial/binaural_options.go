package spatial

import (
	"embed"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
)

// DefaultHeadModel is the default SADIE II dummy head (KEMAR).
const DefaultHeadModel = "D2"

// CustomHRIRLen is the exact number of float32 taps required by
// BinauralOptions.CustomIR: 11 virtual 7.1.4 directions (excluding LFE)
// times 2 ears times 256 taps at 48 kHz.
const CustomHRIRLen = len(virtualSpeakers) * 2 * taps

// BinauralRoom selects clean-room room externalization for headphone output.
type BinauralRoom string

const (
	// RoomDry applies measured HRIRs only with no room reflections (default).
	RoomDry BinauralRoom = ""
	// RoomNear adds tight studio early reflections and a subtle diffuse tail.
	RoomNear BinauralRoom = "near"
	// RoomMid adds balanced listening-room reflections for natural externalization.
	RoomMid BinauralRoom = "mid"
	// RoomFar adds wider room reflections and a richer diffuse tail.
	RoomFar BinauralRoom = "far"
)

// HeadModelInfo describes a built-in SADIE II head model.
type HeadModelInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"` // "dummy" or "human"
}

// BinauralOptions configures the headphone renderer's HRTF head model, room
// externalization, and optional loudness/true-peak dynamics stage. The zero
// value selects SADIE II D2 (KEMAR), dry anechoic HRIRs, and unclipped output.
type BinauralOptions struct {
	Head     string       `json:"head,omitempty"`
	CustomIR []float32    `json:"-"`
	Room     BinauralRoom `json:"room,omitempty"`
	Dynamics bool         `json:"dynamics,omitempty"`
}

//go:embed hrir/*.f32
var hrirFS embed.FS

//go:embed hrir/d2.f32
var impulseData []byte

var builtinHeadModels = []HeadModelInfo{
	{ID: "D2", Name: "KEMAR (SADIE II D2)", Kind: "dummy"},
	{ID: "D1", Name: "Neumann KU100 (SADIE II D1)", Kind: "dummy"},
	{ID: "H3", Name: "Human Subject H3 (SADIE II)", Kind: "human"},
	{ID: "H4", Name: "Human Subject H4 (SADIE II)", Kind: "human"},
	{ID: "H5", Name: "Human Subject H5 (SADIE II)", Kind: "human"},
	{ID: "H6", Name: "Human Subject H6 (SADIE II)", Kind: "human"},
	{ID: "H7", Name: "Human Subject H7 (SADIE II)", Kind: "human"},
	{ID: "H8", Name: "Human Subject H8 (SADIE II)", Kind: "human"},
	{ID: "H9", Name: "Human Subject H9 (SADIE II)", Kind: "human"},
	{ID: "H10", Name: "Human Subject H10 (SADIE II)", Kind: "human"},
	{ID: "H11", Name: "Human Subject H11 (SADIE II)", Kind: "human"},
	{ID: "H12", Name: "Human Subject H12 (SADIE II)", Kind: "human"},
	{ID: "H13", Name: "Human Subject H13 (SADIE II)", Kind: "human"},
	{ID: "H14", Name: "Human Subject H14 (SADIE II)", Kind: "human"},
	{ID: "H15", Name: "Human Subject H15 (SADIE II)", Kind: "human"},
	{ID: "H16", Name: "Human Subject H16 (SADIE II)", Kind: "human"},
	{ID: "H17", Name: "Human Subject H17 (SADIE II)", Kind: "human"},
	{ID: "H18", Name: "Human Subject H18 (SADIE II)", Kind: "human"},
	{ID: "H19", Name: "Human Subject H19 (SADIE II)", Kind: "human"},
	{ID: "H20", Name: "Human Subject H20 (SADIE II)", Kind: "human"},
}

var headBankCache sync.Map // map[string]*filterBank

// HeadModels returns metadata for all 20 built-in Apache-2.0 SADIE II head
// models (KEMAR D2, Neumann KU100 D1, and human subjects H3 through H20).
func HeadModels() []HeadModelInfo {
	return slices.Clone(builtinHeadModels)
}

func canonicalHeadID(id string) (string, bool) {
	s := strings.ToUpper(strings.TrimSpace(id))
	if s == "" || s == "KEMAR" {
		return DefaultHeadModel, true
	}
	if s == "KU100" {
		return "D1", true
	}
	for _, m := range builtinHeadModels {
		if m.ID == s {
			return m.ID, true
		}
	}
	return "", false
}

// Validate checks Head, CustomIR, and Room and returns a normalized copy.
func (o BinauralOptions) Validate() (BinauralOptions, error) {
	out := o
	if len(o.CustomIR) > 0 {
		if len(o.CustomIR) != CustomHRIRLen {
			return BinauralOptions{}, unsupported("custom HRIR requires %d float32 taps, got %d", CustomHRIRLen, len(o.CustomIR))
		}
		for _, v := range o.CustomIR {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				return BinauralOptions{}, invalid("custom HRIR contains non-finite tap")
			}
		}
		out.CustomIR = slices.Clone(o.CustomIR)
	} else {
		id, ok := canonicalHeadID(o.Head)
		if !ok {
			return BinauralOptions{}, unsupported("unknown head model %q", o.Head)
		}
		out.Head = id
	}
	switch strings.ToLower(strings.TrimSpace(string(o.Room))) {
	case "", "dry":
		out.Room = RoomDry
	case "near":
		out.Room = RoomNear
	case "mid":
		out.Room = RoomMid
	case "far":
		out.Room = RoomFar
	default:
		return BinauralOptions{}, unsupported("unknown binaural room %q", o.Room)
	}
	return out, nil
}

func loadHeadFilterBank(id string) (*filterBank, error) {
	canon, ok := canonicalHeadID(id)
	if !ok {
		return nil, unsupported("unknown head model %q", id)
	}
	if cached, ok := headBankCache.Load(canon); ok {
		return cached.(*filterBank), nil
	}
	raw, err := hrirFS.ReadFile("hrir/" + strings.ToLower(canon) + ".f32")
	if err != nil {
		return nil, fmt.Errorf("spatial: load head model %s: %w", canon, err)
	}
	h := compileFilterBankBytes(raw)
	actual, _ := headBankCache.LoadOrStore(canon, h)
	return actual.(*filterBank), nil
}

func compileFilterBankBytes(raw []byte) *filterBank {
	if len(raw) != CustomHRIRLen*4 {
		panic("spatial: invalid embedded HRIR dimensions")
	}
	h := new(filterBank)
	at := 0
	for ch := range h {
		for ear := range h[ch] {
			for p := range partitions {
				var f spectrum
				for i := range subbands {
					f[i] = complex(math.Float32frombits(binary.LittleEndian.Uint32(raw[at:])), 0)
					at += 4
				}
				f.transform()
				copy(h[ch][ear][p][:], f[:])
			}
		}
	}
	return h
}

func compileFilterBankFloats(tapsData []float32) *filterBank {
	h := new(filterBank)
	at := 0
	for ch := range h {
		for ear := range h[ch] {
			for p := range partitions {
				var f spectrum
				for i := range subbands {
					f[i] = complex(tapsData[at], 0)
					at++
				}
				f.transform()
				copy(h[ch][ear][p][:], f[:])
			}
		}
	}
	return h
}
