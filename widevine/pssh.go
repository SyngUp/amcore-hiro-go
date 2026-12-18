package widevine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

// PSSH holds the parsed Widevine PSSH payload and extracted key identifiers.
type PSSH struct {
	Version   uint8
	SystemID  [16]byte
	InitData  []byte   // raw WidevinePsshData protobuf bytes
	KIDs      [][]byte // deduplicated key IDs from payload and/or v1 box header
	Provider  string   // optional WidevinePsshData.provider (field 3)
	ContentID []byte   // optional WidevinePsshData.content_id (field 4)
}

// BuildPSSHBox constructs a version-0 ISO BMFF Widevine "pssh" box whose
// WidevinePsshData payload lists kids.
func BuildPSSHBox(kids ...[]byte) []byte {
	fs := make([]field, 0, len(kids))
	for _, kid := range kids {
		if len(kid) > 16 {
			kid = kid[len(kid)-16:]
		}
		fs = append(fs, field{2, kid})
	}
	data := encode(fs...)
	box := make([]byte, 32+len(data))
	binary.BigEndian.PutUint32(box[0:4], uint32(len(box)))
	copy(box[4:8], "pssh")
	// bytes 8..11: version=0, flags=0
	copy(box[12:28], SystemID[:])
	binary.BigEndian.PutUint32(box[28:32], uint32(len(data)))
	copy(box[32:], data)
	return box
}

// ParsePSSH extracts the Widevine initData and KIDs from input.
//
// input may be:
//   - a single ISO BMFF "pssh" box (version 0 or version 1) with Widevine's
//     [SystemID],
//   - a sequence of concatenated ISO BMFF "pssh" boxes (in which case the
//     Widevine box is selected), or
//   - raw WidevinePsshData protobuf bytes directly.
//
// For a version-1 "pssh" box with an empty data payload and one or more KIDs,
// ParsePSSH synthesizes a WidevinePsshData message carrying those KIDs.
func ParsePSSH(input []byte) (*PSSH, error) {
	if len(input) == 0 {
		return nil, errors.New("widevine: empty PSSH data")
	}
	if len(input) >= 8 && string(input[4:8]) == "pssh" {
		return parsePSSHBoxes(input)
	}
	return parseRawPSSHData(input, 0, nil)
}

func parsePSSHBoxes(data []byte) (*PSSH, error) {
	at := 0
	var lastNonWV []byte
	for at < len(data) {
		if len(data)-at < 8 {
			return nil, errors.New("widevine: truncated PSSH box header")
		}
		if string(data[at+4:at+8]) != "pssh" {
			return nil, fmt.Errorf("widevine: unexpected box type %q", data[at+4:at+8])
		}
		size := int(binary.BigEndian.Uint32(data[at : at+4]))
		if size == 0 {
			size = len(data) - at
		}
		if size < 32 || at+size > len(data) {
			return nil, fmt.Errorf("widevine: invalid PSSH box size %d (have %d)", size, len(data)-at)
		}
		box := data[at : at+size]
		at += size
		if !bytes.Equal(box[12:28], SystemID[:]) {
			lastNonWV = box[12:28]
			continue
		}
		return parseSinglePSSHBox(box)
	}
	if len(lastNonWV) > 0 {
		return nil, fmt.Errorf("widevine: PSSH system ID %x is not Widevine", lastNonWV)
	}
	return nil, errors.New("widevine: no Widevine PSSH box found")
}

func parseSinglePSSHBox(box []byte) (*PSSH, error) {
	version := box[8]
	at := 28
	var v1Kids [][]byte
	if version == 1 {
		if at+4 > len(box) {
			return nil, errors.New("widevine: truncated v1 PSSH KID count")
		}
		kidCount := int(binary.BigEndian.Uint32(box[at : at+4]))
		at += 4
		if kidCount < 0 || at+kidCount*16 > len(box) {
			return nil, errors.New("widevine: truncated v1 PSSH KID list")
		}
		for i := 0; i < kidCount; i++ {
			v1Kids = append(v1Kids, bytes.Clone(box[at:at+16]))
			at += 16
		}
	} else if version != 0 {
		return nil, fmt.Errorf("widevine: unsupported PSSH version %d", version)
	}
	if at+4 > len(box) {
		return nil, errors.New("widevine: truncated PSSH data length")
	}
	dataLen := int(binary.BigEndian.Uint32(box[at : at+4]))
	at += 4
	if at+dataLen > len(box) {
		return nil, errors.New("widevine: truncated PSSH payload")
	}
	if dataLen > 0 {
		return parseRawPSSHData(box[at:at+dataLen], version, v1Kids)
	}
	if len(v1Kids) > 0 {
		fs := make([]field, 0, len(v1Kids))
		for _, kid := range v1Kids {
			fs = append(fs, field{2, kid})
		}
		synthesized := encode(fs...)
		return &PSSH{
			Version:  version,
			SystemID: SystemID,
			InitData: synthesized,
			KIDs:     dedupBytes(v1Kids),
		}, nil
	}
	return nil, errors.New("widevine: PSSH box has no data or KIDs")
}

func parseRawPSSHData(payload []byte, version uint8, extraKids [][]byte) (*PSSH, error) {
	fs, err := decode(payload)
	if err != nil {
		return nil, fmt.Errorf("widevine: invalid WidevinePsshData payload: %w", err)
	}
	var kids [][]byte
	for _, k := range fs.allBytesOf(2) {
		if len(k) > 0 {
			kids = append(kids, bytes.Clone(k))
		}
	}
	kids = append(kids, extraKids...)
	providerRaw, _ := fs.bytesOf(3)
	contentIDRaw, _ := fs.bytesOf(4)
	return &PSSH{
		Version:   version,
		SystemID:  SystemID,
		InitData:  bytes.Clone(payload),
		KIDs:      dedupBytes(kids),
		Provider:  string(providerRaw),
		ContentID: bytes.Clone(contentIDRaw),
	}, nil
}

func dedupBytes(in [][]byte) [][]byte {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([][]byte, 0, len(in))
	for _, item := range in {
		k := string(item)
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, item)
	}
	return out
}
