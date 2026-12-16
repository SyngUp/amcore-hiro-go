package classic

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
)

const (
	sidsHdrXor = uint64(0xA06D8D50D48250F2)
	sidsHdrMul = uint64(0xB07141D9DCE065A1)
	sidsHdrAdd = uint64(0x1EAEDF5EEEF9BFD7 + 0x7359D66DEF3DF332)
)

// AccountFields holds record2 (x16, C384) Classic account fields.
type AccountFields struct {
	X16  []byte
	C384 []byte
}

func sidsRol8(x, n uint32) uint32 {
	n &= 7
	return ((x << n) | (x >> ((8 - n) & 7))) & 0xFF
}

func sidsRor8(x, n uint32) uint32 {
	n &= 7
	return ((x >> n) | (x << ((8 - n) & 7))) & 0xFF
}

func sidsRol8Z(x, r uint32) uint32 {
	r &= 7
	if r == 0 {
		return 0
	}
	return sidsRol8(x, r)
}

func sidsRor8Z(x, r uint32) uint32 {
	r &= 7
	if r == 0 {
		return 0
	}
	return sidsRor8(x, r)
}

func sidsPosMod(v, m int) int {
	r := v % m
	if r < 0 {
		r += m
	}
	return r
}

func sidsDecodeBytes(data []byte) []byte {
	out := make([]byte, len(data))
	for i, v := range data {
		out[i] = byte((167*uint32(v) + 18) & 0xFF)
	}
	return out
}

func sidsEncodeBytes(data []byte) []byte {
	out := make([]byte, len(data))
	for i, v := range data {
		out[i] = byte((23*uint32(v) + 98) & 0xFF)
	}
	return out
}

func sidsMixRing328(seed []byte) []byte {
	p := len(seed)
	ring := make([]byte, 328)
	for i := 0; i < 328; i++ {
		ring[i] = seed[i%p]
	}
	for i := 0; i < 1312; i++ {
		j := i % 328
		ring[j] = byte((uint32(ring[j]^byte(sidsRol8(uint32(ring[sidsPosMod(j-13, 328)]), 3))) +
			sidsRor8(uint32(ring[sidsPosMod(j-57, 328)]), 3) -
			sidsRor8(uint32(ring[sidsPosMod(j-155, 328)]), 1)) & 0xFF)
	}
	return ring
}

func sidsAESECBEncrypt(key, block []byte) ([]byte, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(block)%aes.BlockSize != 0 {
		return nil, errors.New("classic: ECB block must be multiple of 16")
	}
	out := make([]byte, len(block))
	for off := 0; off < len(block); off += aes.BlockSize {
		blk.Encrypt(out[off:off+aes.BlockSize], block[off:off+aes.BlockSize])
	}
	return out, nil
}

func sidsAESCBCEncrypt(key, iv, plain []byte) ([]byte, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(iv) != aes.BlockSize || len(plain)%aes.BlockSize != 0 {
		return nil, errors.New("classic: invalid CBC parameters")
	}
	out := make([]byte, len(plain))
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(out, plain)
	return out, nil
}

func sidsAESCBCDecrypt(key, iv, ct []byte) ([]byte, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(iv) != aes.BlockSize || len(ct)%aes.BlockSize != 0 {
		return nil, errors.New("classic: invalid CBC parameters")
	}
	out := make([]byte, len(ct))
	cipher.NewCBCDecrypter(blk, iv).CryptBlocks(out, ct)
	return out, nil
}

func sidsComputeH1(salt, src18 []byte) []byte {
	n := len(salt) + 1
	md5In := append([]byte(nil), sidsS2MBase...)
	for i := 0; i < 18; i++ {
		md5In[i] ^= src18[i]
	}
	md5In[18] ^= byte(n)
	for i, b := range salt {
		md5In[19+i] ^= b
	}
	period := 27 + len(salt)
	ring := make([]byte, 319)
	for i := 0; i < 319; i++ {
		ring[i] = md5In[i%period]
	}
	for i := 0; i < 1276; i++ {
		j := i % 319
		a := ring[j]
		b := ring[int((uint32(i)-13)%319)]
		c := ring[int((uint32(i)-57)%319)]
		d := ring[int((uint32(i)-155)%319)]
		ring[j] = byte((uint32(a^byte(sidsRol8(uint32(b), 3))) + sidsRor8(uint32(c), 3) - sidsRor8(uint32(d), 1)) & 0xFF)
	}
	rsi := append([]byte(nil), sidsS2RSIInit...)
	r9 := append([]byte(nil), sidsS2R9Init...)
	dst := sidsS2MBA(ring, rsi, r9)
	for i := 0; i < 64; i++ {
		dst[i&15] ^= rsi[i]
	}
	for i := 0; i < 64; i++ {
		dst[i&15] ^= r9[i]
	}
	for i := 0; i < 319; i++ {
		dst[i&15] ^= ring[i]
	}
	for i := 0; i < 256; i++ {
		j := i & 15
		a := dst[j]
		b := dst[int(((uint32(i)-7)&0xFFFFFFFF)&15)]
		c := dst[int(((uint32(i)-37)&0xFFFFFFFF)&15)]
		d := dst[int(((uint32(i)-177)&0xFFFFFFFF)&15)]
		dst[j] = byte((uint32(a) ^ sidsRol8(uint32(b), 1) ^ sidsRor8(uint32(c), 2) ^ sidsRor8(uint32(d), 3)) & 0xFF)
	}
	copy(md5In[:16], dst)
	sum := md5.Sum(md5In)
	return sum[:]
}

func sidsDeriveHMACKeyFromH1(h1 []byte) []byte {
	mid := make([]byte, len(h1))
	for i := range h1 {
		mid[i] = h1[i] ^ sidsPrePostXor[i]
	}
	h := md5.New()
	h.Write(sidsPrefix)
	h.Write(mid)
	h.Write(sidsSuffix)
	return h.Sum(nil)
}

func sidsDeviceSource(androidID string) ([]byte, error) {
	data := []byte(androidID)
	if len(data) != 16 && len(data) != 40 {
		return nil, errors.New("classic: android_id must contain 16 or 40 hexadecimal ASCII characters")
	}
	for _, c := range data {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return nil, errors.New("classic: android_id must contain 16 or 40 hexadecimal ASCII characters")
		}
	}
	total := 0
	for i := 0; i < 355+len(data); i++ {
		total += int(data[i%len(data)])
	}
	rem := (5 - total) % 121
	if rem < 0 {
		rem += 121
	}
	l1 := 80 + rem

	ring1 := sidsMixRing328(data)
	rsi1 := append([]byte(nil), sidsS1RSI1...)
	r91 := append([]byte(nil), sidsS1R91...)
	dst1 := bytes.Repeat([]byte{0x35}, l1)
	sidsS1MBA1(ring1, rsi1, r91, dst1)
	for i := 0; i < 64; i++ {
		dst1[i%l1] ^= rsi1[i]
	}
	for i := 0; i < 64; i++ {
		dst1[i%l1] ^= r91[i]
	}
	for i := 0; i < 328; i++ {
		dst1[i%l1] ^= ring1[i]
	}
	for i := 0; i < 256; i++ {
		j := i % l1
		dst1[j] = byte(uint32(dst1[j]) ^ sidsRol8(uint32(dst1[sidsPosMod(j-7, l1)]), 1) ^
			sidsRor8(uint32(dst1[sidsPosMod(j-37, l1)]), 2) ^
			sidsRor8(uint32(dst1[sidsPosMod(j-177, l1)]), 3))
	}
	ring2 := sidsMixRing328(dst1)
	rsi2 := append([]byte(nil), sidsS1RSI2Dec...)
	r92 := append([]byte(nil), sidsS1R92Dec...)
	dst2 := bytes.Repeat([]byte{0xC5}, 20)
	sidsS1MBA2(ring2, rsi2, r92, dst2)
	for i := 0; i < 64; i++ {
		dst2[i%20] ^= rsi2[i] ^ r92[i]
	}
	for i := 0; i < 328; i++ {
		dst2[i%20] ^= ring2[i]
	}
	for i := 0; i < 256; i++ {
		j := i % 20
		u := uint32(i) + 20
		dst2[j] = byte(uint32(dst2[j]) ^ sidsRol8(uint32(dst2[(u-7)%20]), 1) ^
			sidsRor8(uint32(dst2[(u-37)%20]), 2) ^
			sidsRor8(uint32(dst2[(u-177)%20]), 3))
	}
	return append([]byte(nil), dst2[:18]...), nil
}

func sidsDecryptPlaintext(ciphertext, h1 []byte) ([]byte, error) {
	h1Pre := make([]byte, len(h1))
	for i := range h1 {
		h1Pre[i] = h1[i] ^ sidsPreCipherXor[i]
	}
	kAES, err := sidsAESECBEncrypt(sidsS3KEnc1, h1Pre)
	if err != nil {
		return nil, err
	}
	return sidsAESCBCDecrypt(kAES, sidsS3CBCIV, ciphertext)
}

func sidsDeriveParserKeystream(src18, salt []byte, stride int) ([]byte, error) {
	hdrSalt := append([]byte{byte(len(salt) + 1)}, salt...)
	b4 := append([]byte(nil), sidsKSInit4B0...)
	be := append([]byte(nil), sidsKSInitED0...)
	sbox := sidsKSSbox
	const m32 = uint32(0xFFFFFFFF)
	for i := 0; i < 246; i++ {
		edxLoop := (0xEBB20E39 + 0x93AB*uint32(i)) & m32
		choice := (((uint32(sbox[i])^1)*edxLoop + 0xA0295871) & m32) % 5
		j := (9*i + 15) & 0xF
		switch choice {
		case 0:
			a := uint32(src18[(8+5*i)%18])
			b := uint32(be[j])
			poly := ((11*a*a*a*b*b+a*a+0x75*b*b)*b+0xE7*a*a)*b + (a % (b | 1))
			poly &= m32
			be[j] = sbox[(129*(poly%0x31D)+0xC9)&0xFF] ^ 1
		case 1:
			x := (uint32(be[j]) << 8) | uint32(be[(j+3)&0xF])
			y := (uint32(src18[(j+5)%18]) << 8) | uint32(be[(j+9)&0xF])
			esi := (0xF707 * sidsPowU32(y, 5) * x) & m32
			edi := (0xA14B * sidsPowU32(x, 5) * y) & m32
			be[j] = byte((((edi + esi + 0x7E0D) & m32) % 0xF6EB) & 0xFF)
		default:
			if choice == 2 {
				c := byte((0-3*(uint32(sbox[be[j]])^1)+0x1D)&0xFF) ^ src18[(i+j+11)%18]
				be[j] = c
				b4[j] = c + 1
			}
			if choice == 2 || choice == 3 {
				b4[j] = b4[j] + 1
			}
			u32 := (uint32(be[j]) << 24) | (uint32(src18[(j+17)%18]) << 16) |
				(uint32(be[(2*j)&0xF]) << 8) | uint32(be[(j*j+1)&0xF])
			base := ((u32 + 0x5B94D2DD) * 0xED120A) & m32
			sb := hdrSalt[((base+0xC79C4148)&m32)%uint32(hdrSalt[0])]
			z := (base + uint32(sb) + 0x479C4148) & m32
			u0 := byte(z)
			u1 := byte(z >> 8)
			u2 := byte(z >> 16)
			be[j] = byte((sidsPow8(uint32(u0), 3) + sidsPow8(uint32(u1), 5) + sidsPow8(uint32(u2), 7) + uint32(u2)) & 0xFF)
		}
	}
	in48 := make([]byte, 0, 48)
	in48 = append(in48, b4...)
	in48 = append(in48, be...)
	in48 = append(in48, sidsKSConst630...)
	out48, err := sidsAESCBCEncrypt(sidsKSKey, sidsKSIV, in48)
	if err != nil {
		return nil, err
	}
	ksLen := 662 + 10*stride*stride
	ks := make([]byte, ksLen)
	copy(ks[:48], out48)
	for i := 48; i < ksLen; i++ {
		ks[i] = ks[i-28] ^ byte((uint32(ks[i-48])+1)*uint32(i)+1)
	}
	return ks, nil
}

func sidsDecodeAffineBytes(data []byte) []byte {
	out := make([]byte, len(data))
	for i, b := range data {
		out[i] = byte((int(b) - i) * int(sidsAffineInvEnc[i&127]))
	}
	return out
}

func sidsInvMod32(a uint32) uint32 {
	inv := uint32(1)
	for i := 0; i < 5; i++ {
		inv *= 2 - a*inv
	}
	return inv
}

// ValidateSIDSFraming validates the outer 0x000a0002 IC-Info.sids framing.
func ValidateSIDSFraming(sids []byte) error {
	if len(sids) < 42 || len(sids) > 0x100000 {
		return errors.New("classic: invalid sids length")
	}
	if !bytes.Equal(sids[:4], []byte{0x00, 0x0a, 0x00, 0x02}) {
		return errors.New("classic: unsupported sids format; expected 0x000a0002")
	}
	n := int(sids[4])
	if n < 1 || n > 16 {
		return errors.New("classic: sids header length must be between 1 and 16")
	}
	cipherLen := len(sids) - 20 - (4 + n) - 1
	pad := sids[len(sids)-21]
	if cipherLen <= 0 || cipherLen%16 != 0 || pad < 1 || pad > 16 {
		return errors.New("classic: invalid sids ciphertext framing")
	}
	return nil
}

func sidsReadTLV(rawPt []byte, ptBase, ksLen, stride int, ks []byte, off, limit int, addLen, invMulLen, xorLen uint32, perm [8]int) (tid int, bs int, be int, err error) {
	pos := ptBase + off
	tagLen := 4 + int(ks[pos%ksLen]%5)
	pad2 := int(ks[(0x137*pos)%ksLen] % 13)
	pad3 := int((ks[(0xD3*pos)%ksLen] ^ 0x77) % 13)
	hdrOff := off + tagLen + pad2
	hdrSize := tagLen + pad2 + 8 + pad3
	if hdrOff+8 > limit {
		return -1, 0, 0, errors.New("classic: authenticated sids record decoding failed")
	}
	hdrSrc := rawPt[hdrOff : hdrOff+8]
	var hdrUnshuf [8]byte
	for i, p := range perm {
		hdrUnshuf[i] = hdrSrc[p]
	}
	rawLen := binary.BigEndian.Uint32(hdrUnshuf[4:8])
	bodyLen := (((rawLen - addLen) * invMulLen) & 0xFFFFFFFF) ^ xorLen
	total := hdrSize + int(bodyLen)
	if total == 0 || off+total > limit || stride == 0 {
		return -1, 0, 0, errors.New("classic: authenticated sids record decoding failed")
	}
	tagBytes := rawPt[off : off+tagLen]
	row := stride * (pos % (10 * stride))
	res := -1
	for cand := 0; cand < 17; cand++ {
		toff := cand + row
		if toff+tagLen <= ksLen && bytes.Equal(ks[toff:toff+tagLen], tagBytes) {
			res = cand
			break
		}
	}
	return res, off + hdrSize, off + total, nil
}

func sidsDecodeRecords(sids []byte, androidID string) ([][]AccountFields, error) {
	if err := ValidateSIDSFraming(sids); err != nil {
		return nil, err
	}
	n := int(sids[4])
	padByte := int(sids[len(sids)-21])
	source, err := sidsDeviceSource(androidID)
	if err != nil {
		return nil, err
	}
	salt := sids[5 : 4+n]
	h1 := sidsComputeH1(salt, source)
	key := sidsDeriveHMACKeyFromH1(h1)
	mac := hmac.New(sha1.New, key)
	mac.Write(sids[:len(sids)-20])
	if !hmac.Equal(mac.Sum(nil), sids[len(sids)-20:]) {
		return nil, errors.New("classic: sids authentication failed: wrong Android ID or modified snapshot")
	}
	rawPt, err := sidsDecryptPlaintext(sids[4+n:len(sids)-21], h1)
	if err != nil {
		return nil, err
	}
	ptEnd := len(rawPt) - padByte
	if ptEnd < 12 {
		return nil, errors.New("classic: authenticated sids record decoding failed")
	}
	hdrX := binary.BigEndian.Uint64(rawPt[0:8])
	hdrH := (hdrX^sidsHdrXor)*sidsHdrMul + sidsHdrAdd
	version := ((hdrH >> 48) & 0xFF << 8) | ((hdrH >> 24) & 0xFF)
	if version < 0x0201 || version > 0x0206 {
		return nil, errors.New("classic: authenticated sids record decoding failed")
	}
	vRaw := binary.BigEndian.Uint32(rawPt[8:12])
	shift := (-(vRaw >> 27)) & 31
	stride := int(((vRaw << shift) & 0xFFFFFFFF) >> shift)
	if 48*(8+10*stride*stride) > 0x100000 {
		return nil, errors.New("classic: decoded allocation exceeds the supported format bound")
	}
	ks, err := sidsDeriveParserKeystream(source, salt, stride)
	if err != nil {
		return nil, err
	}
	ksLen := len(ks)
	divKs := ksLen - 5
	ksU32 := func(offset int) uint32 {
		pos := offset % divKs
		return binary.BigEndian.Uint32(ks[pos : pos+4])
	}
	invMulLen := sidsInvMod32(ksU32(0x14) | 1)
	addLen := ksU32(0x226)
	xorLen := ksU32(0x1BBC)
	invMulC384 := sidsInvMod32(ksU32(0x0C) | 1)
	addC384 := ksU32(0x14A)
	xorC384 := ksU32(0x9FC)
	invMulID := sidsInvMod32(ksU32(0x11E3) | 1)
	addIDBase := ksU32(0x2746)
	xorID := ksU32(0x193D)

	var perm [8]int
	for i := range perm {
		perm[i] = i
	}
	for k := 15; k >= 0; k-- {
		a := int(ks[(k+17)%ksLen] & 7)
		b := int(ks[(2*k+15)%ksLen] & 7)
		if a != b {
			perm[a], perm[b] = perm[b], perm[a]
		}
	}
	ptBase := 4 + n
	decodeRecID := func(bodyOff int) uint64 {
		posBody := ptBase + bodyOff
		addID := (addIDBase * ((2*uint32(posBody) + 1) & 0xFFFFFFFF)) & 0xFFFFFFFF
		hiIn := binary.BigEndian.Uint32(rawPt[bodyOff : bodyOff+4])
		loIn := binary.BigEndian.Uint32(rawPt[bodyOff+4 : bodyOff+8])
		lo := (((loIn - addID) * invMulID) & 0xFFFFFFFF) ^ xorID
		hi := (((hiIn - xorID) * invMulID) & 0xFFFFFFFF) ^ addID
		return (uint64(hi) << 32) | uint64(lo)
	}
	defaultX16 := sidsEncodeBytes(make([]byte, 16))
	off := 12 + int(ks[0]%35)
	var records [][]AccountFields
	seen := map[uint64]bool{}
	for off < ptEnd {
		tid, bs, be, err := sidsReadTLV(rawPt, ptBase, ksLen, stride, ks, off, ptEnd, addLen, invMulLen, xorLen, perm)
		if err != nil {
			return nil, err
		}
		if tid == 0 {
			var recID uint64
			var fields []AccountFields
			rOff := bs
			for rOff < be {
				rtid, rbs, rbe, err := sidsReadTLV(rawPt, ptBase, ksLen, stride, ks, rOff, be, addLen, invMulLen, xorLen, perm)
				if err != nil {
					return nil, err
				}
				if rtid == 1 {
					if rbe-rbs < 8 {
						return nil, errors.New("classic: authenticated sids record decoding failed")
					}
					recID = decodeRecID(rbs)
				} else if rtid == 2 {
					x16 := defaultX16
					var c384 []byte
					dOff := rbs
					for dOff < rbe {
						dtid, dbs, dbe, err := sidsReadTLV(rawPt, ptBase, ksLen, stride, ks, dOff, rbe, addLen, invMulLen, xorLen, perm)
						if err != nil {
							return nil, err
						}
						if dtid == 12 {
							if dbe-dbs < 4 {
								return nil, errors.New("classic: authenticated sids record decoding failed")
							}
							rawClen := binary.BigEndian.Uint32(rawPt[dbs : dbs+4])
							clen := (((rawClen - addC384) * invMulC384) & 0xFFFFFFFF) ^ xorC384
							if int(clen)+4 > dbe-dbs {
								return nil, errors.New("classic: authenticated sids record decoding failed")
							}
							if clen != 384 {
								return nil, errors.New("classic: expect 384 context bytes")
							}
							c384 = sidsDecodeAffineBytes(rawPt[dbs+4 : dbs+4+int(clen)])
						} else if dtid == 13 {
							if dbe-dbs < 16 {
								return nil, errors.New("classic: authenticated sids record decoding failed")
							}
							x16 = sidsEncodeBytes(sidsDecodeAffineBytes(rawPt[dbs : dbs+16]))
						}
						dOff = dbe
					}
					if c384 == nil {
						return nil, errors.New("classic: authenticated sids record decoding failed")
					}
					fields = append([]AccountFields{{X16: x16, C384: c384}}, fields...)
				}
				rOff = rbe
			}
			if !seen[recID] {
				seen[recID] = true
				records = append([][]AccountFields{fields}, records...)
			}
		}
		off = be
	}
	return records, nil
}

// DeriveAccountRecords returns per-record descriptor field lists from a sids-format snapshot.
func DeriveAccountRecords(sids []byte, androidID string) ([][]AccountFields, error) {
	return sidsDecodeRecords(sids, androidID)
}

// DeriveH3AccountFields returns record2 (x16, C384) from a decrypted h3 payload, or nil for partial bags.
func DeriveH3AccountFields(h3 []byte, androidID string) (*AccountFields, error) {
	records, err := sidsDecodeRecords(h3, androidID)
	if err != nil {
		return nil, err
	}
	var selected []AccountFields
	if len(records) < 2 {
		if len(records) > 0 {
			selected = records[0]
		}
	} else {
		selected = records[1]
	}
	if len(selected) == 0 {
		return nil, nil
	}
	if len(selected) != 1 {
		return nil, fmt.Errorf("classic: expected one field set in h3 record2, found %d", len(selected))
	}
	f := selected[0]
	return &AccountFields{X16: append([]byte(nil), f.X16...), C384: append([]byte(nil), f.C384...)}, nil
}

// DeriveAccountFields returns the unique (x16, C384) derived from an IC-Info.sids snapshot and Android ID.
func DeriveAccountFields(sids []byte, androidID string) ([]byte, []byte, error) {
	records, err := sidsDecodeRecords(sids, androidID)
	if err != nil {
		return nil, nil, err
	}
	var uniq []AccountFields
	for _, rec := range records {
		for _, f := range rec {
			dup := false
			for _, u := range uniq {
				if bytes.Equal(u.X16, f.X16) && bytes.Equal(u.C384, f.C384) {
					dup = true
					break
				}
			}
			if !dup {
				uniq = append(uniq, f)
			}
		}
	}
	if len(uniq) != 1 {
		return nil, nil, fmt.Errorf("classic: expected one account field set, found %d", len(uniq))
	}
	return append([]byte(nil), uniq[0].X16...), append([]byte(nil), uniq[0].C384...), nil
}

// DeriveX16 returns the account's encoded 16-byte x16 from a stable sids snapshot.
func DeriveX16(sids, _ []byte, androidID string) ([]byte, error) {
	x16, _, err := DeriveAccountFields(sids, androidID)
	return x16, err
}

var _ hash.Hash
