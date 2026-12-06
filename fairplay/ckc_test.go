package fairplay

import (
	"encoding/binary"
	"errors"
)

// buildCKCForTest constructs a synthetic CKC blob mirroring server-side wrapping.
func buildCKCForTest(r1, antiReplaySeed, sk, contentKey, contentIV, ivSeed []byte) ([]byte, error) {
	if len(contentKey) != 16 || len(contentIV) != 16 || len(ivSeed) != 16 {
		return nil, errors.New("kotone: test CKC inputs must be 16 bytes each")
	}
	encParcel, err := aesECBEncrypt(sk, contentKey)
	if err != nil {
		return nil, err
	}
	encCK := append(append([]byte(nil), contentIV...), encParcel...)
	payload := append(ckcSlabBytes(CKCTagR1, r1), ckcSlabBytes(CKCTagEncryptedCK, encCK)...)
	wrapKey, err := ckcWrapKey(r1, antiReplaySeed)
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
