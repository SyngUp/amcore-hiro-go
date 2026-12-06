package fairplay

import (
	"bytes"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
)

// CKC slab tags.
const (
	CKCTagR1          uint64 = 0xEA74C4645D5EFEE9
	CKCTagEncryptedCK uint64 = 0x58B38165AF0E3D5A
	CKCTagDurationCK  uint64 = 0x47ACF6A418CD091A
	CKCTagHDCP        uint64 = 0x2E52F1530D8DDB4A

	ckcHeaderLen     = 28
	ckcSlabHeaderLen = 16
)

// CKCMessage is a parsed FairPlay Streaming CKC response container.
type CKCMessage struct {
	Version  uint32
	Reserved uint32
	IV       []byte
	Payload  []byte
}

// CKCSlab is one TLV block inside a decrypted CKC payload.
type CKCSlab struct {
	Tag   uint64
	Value []byte
	Total uint32
}

// CKCKey holds the unwrapped AES-128 content key and IV from a CKC.
type CKCKey struct {
	Key   []byte
	IV    []byte
	R1    []byte
	Slabs []CKCSlab
}

// ParseCKC parses a raw CKC binary message.
func ParseCKC(data []byte) (*CKCMessage, error) {
	if len(data) < ckcHeaderLen {
		return nil, fmt.Errorf("kotone: CKC shorter than header (%d < %d)", len(data), ckcHeaderLen)
	}
	version := binary.BigEndian.Uint32(data[0:4])
	reserved := binary.BigEndian.Uint32(data[4:8])
	iv := append([]byte(nil), data[8:24]...)
	payloadLen := binary.BigEndian.Uint32(data[24:28])
	if payloadLen%16 != 0 {
		return nil, fmt.Errorf("kotone: CKC payload length %d not 16-byte aligned", payloadLen)
	}
	if int(ckcHeaderLen+payloadLen) != len(data) {
		return nil, fmt.Errorf("kotone: CKC declared %d bytes, got %d", ckcHeaderLen+payloadLen, len(data))
	}
	return &CKCMessage{
		Version:  version,
		Reserved: reserved,
		IV:       iv,
		Payload:  append([]byte(nil), data[ckcHeaderLen:]...),
	}, nil
}

// ParseCKCSlabs parses a decrypted CKC TLV stream.
func ParseCKCSlabs(buf []byte) ([]CKCSlab, error) {
	var slabs []CKCSlab
	off := 0
	for off < len(buf) {
		if len(buf)-off < ckcSlabHeaderLen {
			return nil, fmt.Errorf("kotone: truncated CKC TLV header at offset %d", off)
		}
		tag := binary.BigEndian.Uint64(buf[off : off+8])
		total := binary.BigEndian.Uint32(buf[off+8 : off+12])
		vlen := binary.BigEndian.Uint32(buf[off+12 : off+16])
		if total%16 != 0 {
			return nil, fmt.Errorf("kotone: CKC TLV 0x%016x total %d not 16-byte aligned", tag, total)
		}
		if vlen > total {
			return nil, fmt.Errorf("kotone: CKC TLV 0x%016x vlen %d > total %d", tag, vlen, total)
		}
		end := off + ckcSlabHeaderLen + int(total)
		if end > len(buf) {
			return nil, fmt.Errorf("kotone: CKC TLV 0x%016x overruns buffer at offset %d", tag, off)
		}
		slabs = append(slabs, CKCSlab{
			Tag:   tag,
			Value: append([]byte(nil), buf[off+ckcSlabHeaderLen:off+ckcSlabHeaderLen+int(vlen)]...),
			Total: total,
		})
		off = end
	}
	return slabs, nil
}

// CKCWrapKey computes AES-128-ECB(SHA1(R1)[:16], antiReplaySeed).
func CKCWrapKey(r1, antiReplaySeed []byte) ([]byte, error) {
	if len(antiReplaySeed) != 16 {
		return nil, fmt.Errorf("kotone: anti-replay seed must be 16 bytes, got %d", len(antiReplaySeed))
	}
	if len(r1) == 0 {
		return nil, errors.New("kotone: R1 is empty")
	}
	sum := sha1.Sum(r1)
	return aesECBEncrypt(sum[:16], antiReplaySeed)
}

// UnwrapCKC decrypts a CKC message using the SPC session materials (r1, antiReplaySeed, sk).
func UnwrapCKC(msg *CKCMessage, r1, antiReplaySeed, sk []byte) (*CKCKey, error) {
	if msg == nil {
		return nil, errors.New("kotone: nil CKC message")
	}
	if len(sk) != 16 {
		return nil, fmt.Errorf("kotone: session key must be 16 bytes, got %d", len(sk))
	}
	wrapKey, err := CKCWrapKey(r1, antiReplaySeed)
	if err != nil {
		return nil, err
	}
	plain, err := aesCBCDecrypt(wrapKey, msg.IV, msg.Payload)
	if err != nil {
		return nil, err
	}
	slabs, err := ParseCKCSlabs(plain)
	if err != nil {
		return nil, err
	}
	byTag := make(map[uint64]CKCSlab, len(slabs))
	for _, s := range slabs {
		byTag[s.Tag] = s
	}
	encSlab, ok := byTag[CKCTagEncryptedCK]
	if !ok {
		return nil, errors.New("kotone: CKC has no EncryptedCK block")
	}
	if r1Slab, hasR1 := byTag[CKCTagR1]; hasR1 && !bytes.Equal(r1Slab.Value, r1) {
		return nil, errors.New("kotone: CKC R1 does not echo the SPC R1")
	}
	if len(encSlab.Value) != 32 {
		return nil, fmt.Errorf("kotone: EncryptedCK must be 32 bytes, got %d", len(encSlab.Value))
	}
	contentIV := append([]byte(nil), encSlab.Value[0:16]...)
	contentKey, err := aesECBDecrypt(sk, encSlab.Value[16:32])
	if err != nil {
		return nil, err
	}
	return &CKCKey{
		Key:   contentKey,
		IV:    contentIV,
		R1:    append([]byte(nil), r1...),
		Slabs: slabs,
	}, nil
}

// BuildCKCForTest constructs a synthetic CKC blob mirroring server-side wrapping.
func BuildCKCForTest(r1, antiReplaySeed, sk, contentKey, contentIV, ivSeed []byte) ([]byte, error) {
	if len(contentKey) != 16 || len(contentIV) != 16 || len(ivSeed) != 16 {
		return nil, errors.New("kotone: test CKC inputs must be 16 bytes each")
	}
	encParcel, err := aesECBEncrypt(sk, contentKey)
	if err != nil {
		return nil, err
	}
	encCK := append(append([]byte(nil), contentIV...), encParcel...)
	payload := append(ckcSlabBytes(CKCTagR1, r1), ckcSlabBytes(CKCTagEncryptedCK, encCK)...)
	wrapKey, err := CKCWrapKey(r1, antiReplaySeed)
	if err != nil {
		return nil, err
	}
	ct, err := aesCBCEncrypt(wrapKey, ivSeed, payload)
	if err != nil {
		return nil, err
	}
	out := make([]byte, ckcHeaderLen+len(ct))
	binary.BigEndian.PutUint32(out[0:4], 1)
	binary.BigEndian.PutUint32(out[4:8], 0)
	copy(out[8:24], ivSeed)
	binary.BigEndian.PutUint32(out[24:28], uint32(len(ct)))
	copy(out[28:], ct)
	return out, nil
}

func ckcSlabBytes(tag uint64, val []byte) []byte {
	total := ((len(val) / 16) + 1) * 16
	out := make([]byte, ckcSlabHeaderLen+total)
	binary.BigEndian.PutUint64(out[0:8], tag)
	binary.BigEndian.PutUint32(out[8:12], uint32(total))
	binary.BigEndian.PutUint32(out[12:16], uint32(len(val)))
	copy(out[16:16+len(val)], val)
	return out
}
