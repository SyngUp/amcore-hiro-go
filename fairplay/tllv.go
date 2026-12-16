package fairplay

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
)

// Semantic SPC v2 TLLV tags in exact emission order.
const (
	TagSecurityLevelReport       uint64 = 0xB18EE16EA50F6C02
	TagAntiReplaySeed            uint64 = 0x89C90F12204106B2
	TagAssetID                   uint64 = 0x1BF7F53F5D5D5A1F
	TagTransactionID             uint64 = 0x47AA7AD3440577DE
	TagProtocolVersionUsed       uint64 = 0x5D81BCBCC7F61703
	TagProtocolVersionsSupported uint64 = 0x67B8FB79ECCE1A13
	TagExtClientVersion          uint64 = 0x90AC153DACFF0416
	TagExtDeviceAuthBlock        uint64 = 0x82C2A59E989CD817
	TagReturnRequest             uint64 = 0x19F9D4E5AB7609CB
	TagStreamingIndicator        uint64 = 0xABB0256A31843974
	TagExtBuildCapability        uint64 = 0xA8F47E43AF7E84E8
	TagMediaPlaybackState        uint64 = 0xEB8EFDF2B25AB3A0
	TagExtSessionNonce           uint64 = 0xC392EC5891EFA7D0
	TagOfflineSync               uint64 = 0x77966DE1DC1083AD
	TagClientCapabilities        uint64 = 0x9C02AF3253C07FB2
	TagDeviceInfo                uint64 = 0xD43FC6ABC596AAE7
	TagSessionKeyR1Integrity     uint64 = 0xB349D4809E910687
	TagSessionKeyR1              uint64 = 0x3D1A10B8BFFAC2EC
	TagR2                        uint64 = 0x71B5595AC1521133

	// Extended / client-profile semantic tags (Kotone 0.2.0 / SPC v3).
	TagSupportedKeyFormats     uint64 = 0x8D8E84FA6CC35EB7
	TagKextDenyList            uint64 = 0x70ECA6573388E329
	TagDeviceIdentity          uint64 = 0x94C17CD676C69B59
	TagSKR1V3                  uint64 = 0x697AF6213858562F
	TagR2V3                    uint64 = 0xDB30B89DCB5834B3
	TagWindowsExtContext       uint64 = 0xC7C67FDBAF10FB7E
	TagWindowsExtFlags         uint64 = 0xCDE1413EB749A58C
	TagMacOSPlatformExt        uint64 = 0x44D4A37A8E2A749E
	TagAppleSiliconAttestation uint64 = 0x43EFAE046D5449A5
	TagAppleSiliconChipID      uint64 = 0x756440E240499F70

	PlaybackStateReadyToStart uint32 = 0xF4DEE5A2
	PlaybackStateUnregistered uint32 = 0x5991BF20
)

// allSemanticTags lists all 19 SPC v2 semantic tags in exact emission order.
var allSemanticTags = [19]uint64{
	TagSecurityLevelReport,
	TagAntiReplaySeed,
	TagAssetID,
	TagTransactionID,
	TagProtocolVersionUsed,
	TagProtocolVersionsSupported,
	TagExtClientVersion,
	TagExtDeviceAuthBlock,
	TagReturnRequest,
	TagStreamingIndicator,
	TagExtBuildCapability,
	TagMediaPlaybackState,
	TagExtSessionNonce,
	TagOfflineSync,
	TagClientCapabilities,
	TagDeviceInfo,
	TagSessionKeyR1Integrity,
	TagSessionKeyR1,
	TagR2,
}

var knownTagNames = func() map[uint64]string {
	return map[uint64]string{
		TagSecurityLevelReport:       "SecurityLevelReport",
		TagAntiReplaySeed:            "AntiReplaySeed",
		TagAssetID:                   "AssetID",
		TagTransactionID:             "TransactionID",
		TagProtocolVersionUsed:       "ProtocolVersionUsed",
		TagProtocolVersionsSupported: "ProtocolVersionsSupported",
		TagExtClientVersion:          "ExtClientVersion",
		TagExtDeviceAuthBlock:        "ExtDeviceAuthBlock",
		TagReturnRequest:             "ReturnRequest",
		TagStreamingIndicator:        "StreamingIndicator",
		TagExtBuildCapability:        "ExtBuildCapability",
		TagMediaPlaybackState:        "MediaPlaybackState",
		TagExtSessionNonce:           "ExtSessionNonce",
		TagOfflineSync:               "OfflineSync",
		TagClientCapabilities:        "ClientCapabilities",
		TagDeviceInfo:                "DeviceInfo",
		TagSessionKeyR1Integrity:     "SessionKeyR1Integrity",
		TagSessionKeyR1:              "SessionKeyR1",
		TagR2:                        "R2",
		TagSupportedKeyFormats:       "SupportedKeyFormats",
		TagKextDenyList:              "KextDenyList",
		TagDeviceIdentity:            "DeviceIdentity",
		TagSKR1V3:                    "SessionKeyR1V3",
		TagR2V3:                      "R2V3",
		TagWindowsExtContext:         "WindowsExtContext",
		TagWindowsExtFlags:           "WindowsExtFlags",
		TagMacOSPlatformExt:          "MacosPlatformExt",
		TagAppleSiliconAttestation:   "AppleSiliconAttestation",
		TagAppleSiliconChipID:        "AppleSiliconChipId",
	}
}()

var semanticTagSet = func() map[uint64]struct{} {
	m := make(map[uint64]struct{}, len(allSemanticTags))
	for _, tag := range allSemanticTags {
		m[tag] = struct{}{}
	}
	return m
}()

var (
	constSecurityLevelReport = func() []byte {
		b := make([]byte, 20)
		binary.BigEndian.PutUint32(b[0:4], 1)
		binary.BigEndian.PutUint32(b[4:8], 0)
		binary.BigEndian.PutUint64(b[8:16], 0x32F0004966A5C4F8)
		binary.BigEndian.PutUint32(b[16:20], 0)
		return b
	}()
	constProtocolVersionUsed       = []byte{0, 0, 0, 1}
	constProtocolVersionsSupported = []byte{0, 0, 0, 1}
	constExtClientVersion          = func() []byte {
		b := make([]byte, 16)
		binary.BigEndian.PutUint64(b[0:8], 1)
		binary.BigEndian.PutUint64(b[8:16], 10)
		return b
	}()
	constExtDeviceAuthHeader = []byte{0, 0, 0, 2, 0, 0, 0, 0x50}
	constReturnRequestFixed  = func() []byte {
		b := make([]byte, 24)
		binary.BigEndian.PutUint64(b[0:8], TagAssetID)
		binary.BigEndian.PutUint64(b[8:16], TagTransactionID)
		binary.BigEndian.PutUint64(b[16:24], TagExtSessionNonce)
		return b
	}()
	constExtBuildCapability = func() []byte {
		b := make([]byte, 8)
		binary.BigEndian.PutUint64(b[0:8], 0x000000018A447B20)
		return b
	}()
	constOfflineSyncVersion = []byte{0, 0, 0, 0}
	constClientCapabilities = func() []byte {
		b := make([]byte, 16)
		binary.BigEndian.PutUint64(b[0:8], 0)
		binary.BigEndian.PutUint64(b[8:16], 0x5F)
		return b
	}()
	constDeviceInfo = func() []byte {
		b := make([]byte, 16)
		binary.BigEndian.PutUint64(b[0:8], 0x61F568A4799CEF9B)
		binary.BigEndian.PutUint64(b[8:16], 1)
		return b
	}()
)

// paddingBlockSpec defines the geometry of one padding/decoy TLLV block.
type paddingBlockSpec struct {
	Total int
	VLen  int
	Tag   uint64 // 0 -> random tag
}

// streamLayout controls block total lengths and inter-semantic padding blocks.
type streamLayout struct {
	SemanticTotals          map[uint64]int
	GapsBefore              [][]paddingBlockSpec
	TailGap                 []paddingBlockSpec
	ReturnRequestDecoyCount int
}

// tllvBlock is one parsed TLLV entry from a plaintext SPC stream.
type tllvBlock struct {
	Index      int
	Offset     int
	Tag        uint64
	Name       string
	IsSemantic bool
	Total      int
	VLen       int
	Value      []byte
	Pad        []byte
}

func align16Min(vlen int) int {
	if vlen == 0 {
		return 16
	}
	return (vlen + 15) &^ 15
}

func randU32(r io.Reader) (uint32, error) {
	var b [4]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(b[:]), nil
}

func randU64(r io.Reader) (uint64, error) {
	var b [8]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(b[:]), nil
}

func randIntRange(r io.Reader, lo, hi int) (int, error) {
	span := hi - lo + 1
	if span <= 1 {
		return lo, nil
	}
	u, err := randU32(r)
	if err != nil {
		return 0, err
	}
	return lo + int(u%uint32(span)), nil
}

func randDecoyTag(r io.Reader, used map[uint64]struct{}) (uint64, error) {
	for attempt := 0; attempt < 16; attempt++ {
		t, err := randU64(r)
		if err != nil {
			return 0, err
		}
		if attempt > 0 {
			t ^= uint64(attempt) * 0x9E3779B97F4A7C15
		}
		if t == 0 {
			continue
		}
		if _, known := semanticTagSet[t]; known {
			continue
		}
		if _, dup := used[t]; dup {
			continue
		}
		used[t] = struct{}{}
		return t, nil
	}
	t := uint64(0x5A5A5A5A5A5A5A5A) ^ uint64(len(used))
	for {
		_, known := semanticTagSet[t]
		_, dup := used[t]
		if t != 0 && !known && !dup {
			used[t] = struct{}{}
			return t, nil
		}
		t++
	}
}

func packTLLV(tag uint64, val []byte, total int, r io.Reader) ([]byte, error) {
	vlen := len(val)
	if total%16 != 0 {
		return nil, fmt.Errorf("kotone: TLLV 0x%016x total=%d not multiple of 16", tag, total)
	}
	if total < vlen {
		return nil, fmt.Errorf("kotone: TLLV 0x%016x total=%d < vlen=%d", tag, total, vlen)
	}
	out := make([]byte, 16+total)
	binary.BigEndian.PutUint64(out[0:8], tag)
	binary.BigEndian.PutUint32(out[8:12], uint32(total))
	binary.BigEndian.PutUint32(out[12:16], uint32(vlen))
	copy(out[16:16+vlen], val)
	if total > vlen {
		if _, err := io.ReadFull(r, out[16+vlen:]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// tllvStreamParams holds inputs for buildTLLVStream.
type tllvStreamParams struct {
	KeyURI                string
	AdamID                uint64
	MovieID               uint64
	Now                   uint32
	Rand                  io.Reader
	Layout                *streamLayout
	ExtDeviceAuthBody     []byte
	SessionKeyR1Integrity []byte
	SessionKeyR1          []byte
	R2                    []byte
	PlaybackState         uint32
}

// buildTLLVStream builds an SPC plaintext TLLV stream.
func buildTLLVStream(p tllvStreamParams) ([]byte, error) {
	r := p.Rand
	if r == nil {
		r = rand.Reader
	}
	layout := p.Layout
	if layout == nil {
		var err error
		layout, err = sampleDefaultLayout(len(p.KeyURI), r)
		if err != nil {
			return nil, err
		}
	}
	rrDecoyCnt := layout.ReturnRequestDecoyCount
	if rrDecoyCnt <= 0 {
		rrDecoyCnt = 5
	}
	playbackState := p.PlaybackState
	if playbackState == 0 {
		playbackState = PlaybackStateReadyToStart
	}

	usedTags := make(map[uint64]struct{}, 64)
	for _, t := range allSemanticTags {
		usedTags[t] = struct{}{}
	}

	rrPos := 8 // index of TagReturnRequest in allSemanticTags
	renderedGaps := make([][]byte, len(allSemanticTags))
	var decoyTagsBeforeRR []uint64

	for i := range allSemanticTags {
		if i >= len(layout.GapsBefore) {
			continue
		}
		var buf []byte
		for _, spec := range layout.GapsBefore[i] {
			dtag := spec.Tag
			if dtag == 0 {
				var err error
				dtag, err = randDecoyTag(r, usedTags)
				if err != nil {
					return nil, err
				}
			} else {
				usedTags[dtag] = struct{}{}
			}
			if i <= rrPos {
				decoyTagsBeforeRR = append(decoyTagsBeforeRR, dtag)
			}
			var dval []byte
			if spec.VLen > 0 {
				var err error
				dval, err = fillRandom(r, spec.VLen)
				if err != nil {
					return nil, err
				}
			}
			blk, err := packTLLV(dtag, dval, spec.Total, r)
			if err != nil {
				return nil, err
			}
			buf = append(buf, blk...)
		}
		renderedGaps[i] = buf
	}

	var rrDecoys []uint64
	pool := append([]uint64(nil), decoyTagsBeforeRR...)
	for len(rrDecoys) < rrDecoyCnt && len(pool) > 0 {
		pick, err := randIntRange(r, 0, len(pool)-1)
		if err != nil {
			return nil, err
		}
		rrDecoys = append(rrDecoys, pool[pick])
		pool = append(pool[:pick], pool[pick+1:]...)
	}
	for len(rrDecoys) < rrDecoyCnt {
		dtag, err := randDecoyTag(r, usedTags)
		if err != nil {
			return nil, err
		}
		rrDecoys = append(rrDecoys, dtag)
	}

	ext80 := p.ExtDeviceAuthBody
	if ext80 == nil {
		var err error
		ext80, err = fillRandom(r, 80)
		if err != nil {
			return nil, err
		}
	}
	if len(ext80) != 80 {
		return nil, fmt.Errorf("kotone: ext_device_auth_body must be 80 bytes, got %d", len(ext80))
	}

	r1Int := p.SessionKeyR1Integrity
	if r1Int == nil {
		var err error
		r1Int, err = fillRandom(r, 16)
		if err != nil {
			return nil, err
		}
	}
	if len(r1Int) != 16 {
		return nil, fmt.Errorf("kotone: session_key_r1_integrity must be 16 bytes, got %d", len(r1Int))
	}

	r1Val := p.SessionKeyR1
	if r1Val == nil {
		var err error
		r1Val, err = fillRandom(r, 112)
		if err != nil {
			return nil, err
		}
	}
	if len(r1Val) != 112 {
		return nil, fmt.Errorf("kotone: session_key_r1 must be 112 bytes, got %d", len(r1Val))
	}

	r2Val := p.R2
	if r2Val == nil {
		var err error
		r2Val, err = fillRandom(r, 21)
		if err != nil {
			return nil, err
		}
	}
	if len(r2Val) != 21 {
		return nil, fmt.Errorf("kotone: r2 must be 21 bytes, got %d", len(r2Val))
	}

	antiReplay, err := fillRandom(r, 16)
	if err != nil {
		return nil, err
	}
	txID, err := fillRandom(r, 8)
	if err != nil {
		return nil, err
	}
	streamInd, err := fillRandom(r, 8)
	if err != nil {
		return nil, err
	}
	extNonce, err := fillRandom(r, 8)
	if err != nil {
		return nil, err
	}
	offlineRand, err := fillRandom(r, 36)
	if err != nil {
		return nil, err
	}

	extAuthBlock := make([]byte, 88)
	copy(extAuthBlock[0:8], constExtDeviceAuthHeader)
	copy(extAuthBlock[8:88], ext80)

	rrVal := make([]byte, 24+len(rrDecoys)*8)
	copy(rrVal[0:24], constReturnRequestFixed)
	for i, t := range rrDecoys {
		binary.BigEndian.PutUint64(rrVal[24+i*8:32+i*8], t)
	}

	mediaPlayback := make([]byte, 16)
	binary.BigEndian.PutUint32(mediaPlayback[0:4], p.Now)
	binary.BigEndian.PutUint32(mediaPlayback[4:8], playbackState)
	binary.BigEndian.PutUint64(mediaPlayback[8:16], p.MovieID)

	offlineSync := make([]byte, 40)
	copy(offlineSync[0:4], constOfflineSyncVersion)
	copy(offlineSync[4:40], offlineRand)

	semValues := map[uint64][]byte{
		TagSecurityLevelReport:       constSecurityLevelReport,
		TagAntiReplaySeed:            antiReplay,
		TagAssetID:                   []byte(p.KeyURI),
		TagTransactionID:             txID,
		TagProtocolVersionUsed:       constProtocolVersionUsed,
		TagProtocolVersionsSupported: constProtocolVersionsSupported,
		TagExtClientVersion:          constExtClientVersion,
		TagExtDeviceAuthBlock:        extAuthBlock,
		TagReturnRequest:             rrVal,
		TagStreamingIndicator:        streamInd,
		TagExtBuildCapability:        constExtBuildCapability,
		TagMediaPlaybackState:        mediaPlayback,
		TagExtSessionNonce:           extNonce,
		TagOfflineSync:               offlineSync,
		TagClientCapabilities:        constClientCapabilities,
		TagDeviceInfo:                constDeviceInfo,
		TagSessionKeyR1Integrity:     r1Int,
		TagSessionKeyR1:              r1Val,
		TagR2:                        r2Val,
	}

	var out []byte
	for i, tag := range allSemanticTags {
		out = append(out, renderedGaps[i]...)
		val := semValues[tag]
		total, ok := layout.SemanticTotals[tag]
		if !ok {
			extra, err := randIntRange(r, 0, 10)
			if err != nil {
				return nil, err
			}
			total = align16Min(len(val)) + extra*16
		}
		blk, err := packTLLV(tag, val, total, r)
		if err != nil {
			return nil, err
		}
		out = append(out, blk...)
	}

	for _, spec := range layout.TailGap {
		dtag := spec.Tag
		if dtag == 0 {
			dtag, err = randDecoyTag(r, usedTags)
			if err != nil {
				return nil, err
			}
		} else {
			usedTags[dtag] = struct{}{}
		}
		var dval []byte
		if spec.VLen > 0 {
			dval, err = fillRandom(r, spec.VLen)
			if err != nil {
				return nil, err
			}
		}
		blk, err := packTLLV(dtag, dval, spec.Total, r)
		if err != nil {
			return nil, err
		}
		out = append(out, blk...)
	}

	return out, nil
}

// parseTLLVStream parses a plaintext SPC TLLV stream into blocks.
func parseTLLVStream(data []byte) ([]tllvBlock, error) {
	var blocks []tllvBlock
	off := 0
	idx := 0
	for off < len(data) {
		if off+16 > len(data) {
			return nil, fmt.Errorf("kotone: truncated TLLV header at offset %d", off)
		}
		tag := binary.BigEndian.Uint64(data[off : off+8])
		total := int(binary.BigEndian.Uint32(data[off+8 : off+12]))
		vlen := int(binary.BigEndian.Uint32(data[off+12 : off+16]))
		if total%16 != 0 || total < vlen || off+16+total > len(data) {
			return nil, fmt.Errorf("kotone: invalid TLLV at offset %d: tag=0x%016x total=%d vlen=%d len=%d",
				off, tag, total, vlen, len(data))
		}
		name, named := knownTagNames[tag]
		if !named {
			name = "PaddingDecoy"
		}
		_, isSem := semanticTagSet[tag]
		val := append([]byte(nil), data[off+16:off+16+vlen]...)
		pad := append([]byte(nil), data[off+16+vlen:off+16+total]...)
		blocks = append(blocks, tllvBlock{
			Index:      idx,
			Offset:     off,
			Tag:        tag,
			Name:       name,
			IsSemantic: isSem,
			Total:      total,
			VLen:       vlen,
			Value:      val,
			Pad:        pad,
		})
		off += 16 + total
		idx++
	}
	return blocks, nil
}
