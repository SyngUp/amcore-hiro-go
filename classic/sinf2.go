package classic

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
)

const (
	TrackTypeText  uint32 = 0x23
	TrackTypeAudio uint32 = 0x24
	TrackTypeVideo uint32 = 0x25
)

var (
	ivTag        = []byte{0x04, 0x10}
	sinfBlockTag = []byte{0x04, 0x82, 0x01, 0x5C}
	pkcs7DataOID = []byte{0x2a, 0x86, 0x48, 0x86, 0xf7, 0x0d, 0x01, 0x07, 0x01}

	ttToTrack = map[uint32]string{
		TrackTypeVideo: "video",
		TrackTypeAudio: "audio",
		TrackTypeText:  "subtitle",
	}
)

func readDERTLV(data []byte, pos, end int) (tag byte, valStart, valEnd, next int, ok bool) {
	if pos+2 > end {
		return 0, 0, 0, 0, false
	}
	tag = data[pos]
	lb := data[pos+1]
	off := pos + 2
	var length int
	if lb < 0x80 {
		length = int(lb)
	} else {
		n := int(lb & 0x7F)
		if n == 0 || n > 4 || off+n > end {
			return 0, 0, 0, 0, false
		}
		for i := 0; i < n; i++ {
			length = (length << 8) | int(data[off+i])
		}
		off += n
	}
	valEnd = off + length
	if valEnd > end {
		return 0, 0, 0, 0, false
	}
	return tag, off, valEnd, valEnd, true
}

type derChild struct {
	tag      byte
	valStart int
	valEnd   int
}

func iterDERChildren(data []byte, start, end int) []derChild {
	var items []derChild
	pos := start
	for pos < end {
		tag, vs, ve, next, ok := readDERTLV(data, pos, end)
		if !ok {
			return nil
		}
		items = append(items, derChild{tag, vs, ve})
		pos = next
	}
	return items
}

// parseSinf2DERMetadata extracts (isPKCS7, fourcc, userID, iv16) from a PKCS#7 SignedData sinf2 payload.
func parseSinf2DERMetadata(data []byte) (bool, []byte, *big.Int, []byte) {
	derStart := 0
	if len(data) >= 26 && string(data[4:8]) == "UUID" && data[24] == 0x30 {
		derStart = 24
	} else if len(data) == 0 || data[0] != 0x30 {
		return false, nil, nil, nil
	}
	otag, ovs, ove, _, ook := readDERTLV(data, derStart, len(data))
	if !ook || otag != 0x30 {
		return false, nil, nil, nil
	}
	ciChildren := iterDERChildren(data, ovs, ove)
	if len(ciChildren) < 2 || ciChildren[1].tag != 0xA0 {
		return false, nil, nil, nil
	}
	sdTag, sdVS, sdVE, _, sdOK := readDERTLV(data, ciChildren[1].valStart, ciChildren[1].valEnd)
	if !sdOK || sdTag != 0x30 {
		return false, nil, nil, nil
	}
	innerSetStart, innerSetEnd, haveInner := 0, 0, false
	for _, ec := range iterDERChildren(data, sdVS, sdVE) {
		if ec.tag != 0x30 {
			continue
		}
		ecChildren := iterDERChildren(data, ec.valStart, ec.valEnd)
		if len(ecChildren) >= 2 &&
			ecChildren[0].tag == 0x06 &&
			bytes.Equal(data[ecChildren[0].valStart:ecChildren[0].valEnd], pkcs7DataOID) &&
			ecChildren[1].tag == 0xA0 {
			otag2, ovs2, ove2, _, ok2 := readDERTLV(data, ecChildren[1].valStart, ecChildren[1].valEnd)
			if !ok2 || otag2 != 0x04 {
				continue
			}
			stag, svs, sve, _, sok := readDERTLV(data, ovs2, ove2)
			if sok && stag == 0x31 {
				innerSetStart, innerSetEnd, haveInner = svs, sve, true
				break
			}
		}
	}
	if !haveInner {
		return false, nil, nil, nil
	}
	for _, recBox := range iterDERChildren(data, innerSetStart, innerSetEnd) {
		if recBox.tag != 0x30 {
			continue
		}
		rec := iterDERChildren(data, recBox.valStart, recBox.valEnd)
		if len(rec) < 3 || rec[0].tag != 0x02 || rec[1].tag != 0x02 || rec[2].tag != 0x04 {
			continue
		}
		recType := new(big.Int).SetBytes(data[rec[0].valStart:rec[0].valEnd])
		recVer := new(big.Int).SetBytes(data[rec[1].valStart:rec[1].valEnd])
		if recType.Cmp(big.NewInt(1)) != 0 || recVer.Cmp(big.NewInt(1)) != 0 {
			continue
		}
		mtag, mvs, mve, _, mok := readDERTLV(data, rec[2].valStart, rec[2].valEnd)
		if !mok || mtag != 0x30 {
			return true, nil, nil, nil
		}
		fields := iterDERChildren(data, mvs, mve)
		if len(fields) < 2 || fields[0].tag != 0x02 || fields[1].tag != 0x02 {
			return true, nil, nil, nil
		}
		fourcc := append([]byte(nil), data[fields[0].valStart:fields[0].valEnd]...)
		userID := new(big.Int).SetBytes(data[fields[1].valStart:fields[1].valEnd])
		var iv16 []byte
		for i := len(fields) - 1; i >= 0; i-- {
			if fields[i].tag == 0x04 && fields[i].valEnd-fields[i].valStart == 16 {
				iv16 = append([]byte(nil), data[fields[i].valStart:fields[i].valEnd]...)
				break
			}
		}
		return true, fourcc, userID, iv16
	}
	return true, nil, nil, nil
}

// IVFromSinf2 extracts the 16-byte plaintext IV from a Classic sinf2 payload.
func IVFromSinf2(sinf2 []byte) ([]byte, error) {
	data := append([]byte(nil), sinf2...)
	isPKCS7, _, _, derIV := parseSinf2DERMetadata(data)
	if isPKCS7 {
		if derIV != nil {
			return derIV, nil
		}
		return nil, errors.New("classic: sinf2 PKCS#7 metadata does not contain a 16-byte IV")
	}
	pos, _, _ := findSinfBlock(data)
	var last int
	if pos >= 0 {
		last = bytes.LastIndex(data[:pos], ivTag)
	} else {
		last = bytes.LastIndex(data, ivTag)
	}
	if last < 0 {
		return nil, errors.New("classic: sinf2 does not contain a 16-byte IV marker (04 10)")
	}
	if last+2+16 > len(data) {
		return nil, fmt.Errorf("classic: sinf2 IV block is shorter than 16 bytes (%d)", len(data)-(last+2))
	}
	return append([]byte(nil), data[last+2:last+18]...), nil
}

func findSinfBlock(data []byte) (pos int, trackType uint32, hasTT bool) {
	firstValid := -1
	start := 0
	for {
		rel := bytes.Index(data[start:], sinfBlockTag)
		if rel < 0 {
			break
		}
		p := start + rel
		if p+352 > len(data) {
			break
		}
		if firstValid < 0 {
			firstValid = p
		}
		if !bytes.Equal(data[p+8:p+12], []byte{0, 0, 0, 0}) {
			start = p + 1
			continue
		}
		tt := binary.BigEndian.Uint32(data[p+4 : p+8])
		if _, ok := ttToTrack[tt]; ok {
			return p, tt, true
		}
		start = p + 1
	}
	return firstValid, 0, false
}

// Sinf2KeyID returns the 4-byte FairPlay key id carried by the sinf2 block preamble, if present.
func Sinf2KeyID(sinf2 []byte) []byte {
	pos, _, _ := findSinfBlock(sinf2)
	if pos < 0 || pos+352 > len(sinf2) {
		return nil
	}
	return append([]byte(nil), sinf2[pos+12:pos+16]...)
}

// Sinf2TrackType returns the Classic sinf2 track type (0x25=video, 0x24=audio, 0x23=text/subtitle).
func Sinf2TrackType(sinf2 []byte) (uint32, bool) {
	_, tt, ok := findSinfBlock(sinf2)
	return tt, ok
}

// ParseVideoSinf2 extracts (sinfIV, sinfBody) inputs for the Classic video sinf2 VM.
func ParseVideoSinf2(sinf2 []byte) (sinfIV, sinfBody []byte, err error) {
	data := append([]byte(nil), sinf2...)
	pos, _, _ := findSinfBlock(data)
	if pos >= 0 && pos+352 <= len(data) {
		return append([]byte(nil), data[pos+16:pos+32]...), append([]byte(nil), data[pos+32:pos+352]...), nil
	}
	if len(data) < 0x3B9 {
		return nil, nil, fmt.Errorf("classic: video sinf2 payload is too short (%d)", len(data))
	}
	return append([]byte(nil), data[0x399:0x3A9]...), append([]byte(nil), data[0x3A9:]...), nil
}

// ParseAudioSinf2 extracts (iv, sinfIV, sinfBody) inputs for the Classic audio/subtitle sinf2 VM.
func ParseAudioSinf2(sinf2 []byte) (iv, sinfIV, sinfBody []byte, err error) {
	data := append([]byte(nil), sinf2...)
	iv, err = IVFromSinf2(data)
	if err != nil {
		return nil, nil, nil, err
	}
	pos, _, _ := findSinfBlock(data)
	if pos < 0 || pos+352 > len(data) {
		return nil, nil, nil, errors.New("classic: audio sinf2 does not contain a complete 04 82 01 5c block")
	}
	return iv, append([]byte(nil), data[pos+16:pos+32]...), append([]byte(nil), data[pos+32:pos+352]...), nil
}
