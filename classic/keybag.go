package classic

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha1"
	"encoding/binary"
	"errors"
)

func keybagD(data []byte) []byte {
	out := make([]byte, len(data))
	for i, v := range data {
		out[i] = byte(0xA7*uint32(v) + 0x12)
	}
	return out
}

func keybagE(data []byte) []byte {
	out := make([]byte, len(data))
	for i, v := range data {
		out[i] = byte(0x17*uint32(v) + 0x62)
	}
	return out
}

func keybagRol8(x, r uint32) uint32 {
	x &= 0xFF
	r &= 7
	return ((x << r) | (x >> ((8 - r) & 7))) & 0xFF
}

func keybagRor8(x, r uint32) uint32 {
	x &= 0xFF
	r &= 7
	return ((x >> r) | (x << ((8 - r) & 7))) & 0xFF
}

func keybagRol8Z(x, r uint32) uint32 {
	r &= 7
	if r == 0 {
		return 0
	}
	return keybagRol8(x, r)
}

func keybagRor8Z(x, r uint32) uint32 {
	r &= 7
	if r == 0 {
		return 0
	}
	return keybagRor8(x, r)
}

func keybagMaj(a, b, c uint32) uint32 { return (a & b) | (c & (a | b)) }
func keybagMux(s, a, b uint32) uint32 { return (s & a) | ((^s) & b) }
func keybagPowU32(x, e uint32) uint32 { return sidsPowU32(x, e) }
func keybagPow8(x, e uint32) uint32   { return keybagPowU32(x, e) & 0xFF }

func keybagAES128EncWords(s0, s1, s2, s3 uint32, rk []uint32) (uint32, uint32, uint32, uint32) {
	te0, te1, te2, te3 := &keybagTE[0], &keybagTE[1], &keybagTE[2], &keybagTE[3]
	sb := keybagAESSBox
	s0 ^= rk[0]
	s1 ^= rk[1]
	s2 ^= rk[2]
	s3 ^= rk[3]
	for r := 4; r < 40; r += 4 {
		t0 := te0[s0>>24] ^ te1[(s1>>16)&0xFF] ^ te2[(s2>>8)&0xFF] ^ te3[s3&0xFF] ^ rk[r]
		t1 := te0[s1>>24] ^ te1[(s2>>16)&0xFF] ^ te2[(s3>>8)&0xFF] ^ te3[s0&0xFF] ^ rk[r+1]
		t2 := te0[s2>>24] ^ te1[(s3>>16)&0xFF] ^ te2[(s0>>8)&0xFF] ^ te3[s1&0xFF] ^ rk[r+2]
		t3 := te0[s3>>24] ^ te1[(s0>>16)&0xFF] ^ te2[(s1>>8)&0xFF] ^ te3[s2&0xFF] ^ rk[r+3]
		s0, s1, s2, s3 = t0, t1, t2, t3
	}
	t0 := uint32(sb[s0>>24])<<24 | uint32(sb[(s1>>16)&0xFF])<<16 | uint32(sb[(s2>>8)&0xFF])<<8 | uint32(sb[s3&0xFF])
	t1 := uint32(sb[s1>>24])<<24 | uint32(sb[(s2>>16)&0xFF])<<16 | uint32(sb[(s3>>8)&0xFF])<<8 | uint32(sb[s0&0xFF])
	t2 := uint32(sb[s2>>24])<<24 | uint32(sb[(s3>>16)&0xFF])<<16 | uint32(sb[(s0>>8)&0xFF])<<8 | uint32(sb[s1&0xFF])
	t3 := uint32(sb[s3>>24])<<24 | uint32(sb[(s0>>16)&0xFF])<<16 | uint32(sb[(s1>>8)&0xFF])<<8 | uint32(sb[s2&0xFF])
	return t0 ^ rk[40], t1 ^ rk[41], t2 ^ rk[42], t3 ^ rk[43]
}

func keybagX408DeriveEffKeyWords(key []byte) [4]uint32 {
	h0, h1, h2, h3 := keybagX408H[0], keybagX408H[1], keybagX408H[2], keybagX408H[3]
	wa := uint32(h0[key[2]])<<24 | uint32(h1[key[10]])<<16 | uint32(h2[key[9]])<<8 | uint32(h3[key[5]])
	wb := uint32(h0[key[15]])<<24 | uint32(h1[key[8]])<<16 | uint32(h2[key[3]])<<8 | uint32(h3[key[1]])
	wc := uint32(h0[key[13]])<<24 | uint32(h1[key[6]])<<16 | uint32(h2[key[12]])<<8 | uint32(h3[key[7]])
	wd := uint32(h0[key[11]])<<24 | uint32(h1[key[4]])<<16 | uint32(h2[key[0]])<<8 | uint32(h3[key[14]])
	c := keybagX408CPre
	s0 := wa ^ wc ^ wd ^ c[0]
	s1 := wa ^ c[1]
	s2 := wb ^ wc ^ wd ^ c[2]
	s3 := wa ^ wb ^ wc ^ c[3]
	td0, td1, td2, td3 := &keybagTD[0], &keybagTD[1], &keybagTD[2], &keybagTD[3]
	for r := 0; r < 9; r++ {
		rk := keybagX408RKB[r]
		t0 := td0[s0>>24] ^ td1[(s3>>16)&0xFF] ^ td2[(s2>>8)&0xFF] ^ td3[s1&0xFF] ^ rk[0]
		t1 := td0[s1>>24] ^ td1[(s0>>16)&0xFF] ^ td2[(s3>>8)&0xFF] ^ td3[s2&0xFF] ^ rk[1]
		t2 := td0[s2>>24] ^ td1[(s1>>16)&0xFF] ^ td2[(s0>>8)&0xFF] ^ td3[s3&0xFF] ^ rk[2]
		t3 := td0[s3>>24] ^ td1[(s2>>16)&0xFF] ^ td2[(s1>>8)&0xFF] ^ td3[s0&0xFF] ^ rk[3]
		s0, s1, s2, s3 = t0, t1, t2, t3
	}
	isb := keybagAESISBox
	rk := keybagX408RKB[9]
	y0 := (uint32(isb[s0>>24])<<24 | uint32(isb[(s3>>16)&0xFF])<<16 | uint32(isb[(s2>>8)&0xFF])<<8 | uint32(isb[s1&0xFF])) ^ rk[0]
	y1 := (uint32(isb[s1>>24])<<24 | uint32(isb[(s0>>16)&0xFF])<<16 | uint32(isb[(s3>>8)&0xFF])<<8 | uint32(isb[s2&0xFF])) ^ rk[1]
	y2 := (uint32(isb[s2>>24])<<24 | uint32(isb[(s1>>16)&0xFF])<<16 | uint32(isb[(s0>>8)&0xFF])<<8 | uint32(isb[s3&0xFF])) ^ rk[2]
	y3 := (uint32(isb[s3>>24])<<24 | uint32(isb[(s2>>16)&0xFF])<<16 | uint32(isb[(s1>>8)&0xFF])<<8 | uint32(isb[s0&0xFF])) ^ rk[3]
	return [4]uint32{y0, y1 ^ y2 ^ y3, y0 ^ y2 ^ y3, y0 ^ y1 ^ y2}
}

// ParseSBSyncTLVs parses a 16-byte-aligned sbsync plaintext into its TLV value list.
func ParseSBSyncTLVs(sbsyncPlain []byte) ([][]byte, error) {
	pt := sbsyncPlain
	if len(pt) < 16 || len(pt)%16 != 0 {
		return nil, errors.New("classic: expected 16-byte-aligned sbsync plaintext")
	}
	var out [][]byte
	off := 0
	for off < len(pt) {
		if off+16 > len(pt) {
			return nil, errors.New("classic: truncated sbsync TLV")
		}
		plen := int(binary.BigEndian.Uint32(pt[off+8 : off+12]))
		vlen := int(binary.BigEndian.Uint32(pt[off+12 : off+16]))
		if off+16+plen > len(pt) || vlen > plen {
			return nil, errors.New("classic: invalid sbsync TLV lengths")
		}
		out = append(out, append([]byte(nil), pt[off+16:off+16+vlen]...))
		off += 16 + plen
	}
	if off != len(pt) || len(out) < 9 {
		return nil, errors.New("classic: invalid sbsync TLV layout")
	}
	return out, nil
}

// TrawFromSBSync builds the 256-byte Traw table from sbsync plaintext and mid18.
func TrawFromSBSync(sbsyncPlain, mid18 []byte) ([]byte, error) {
	if len(mid18) != 18 {
		return nil, errors.New("classic: mid18 must be 18 bytes")
	}
	tlvs, err := ParseSBSyncTLVs(sbsyncPlain)
	if err != nil {
		return nil, err
	}
	tlv8 := tlvs[8]
	if len(tlv8) < 48 {
		return nil, errors.New("classic: sbsync TLV#8 too short")
	}
	table := append([]byte(nil), keybagP0Raw...)
	for i := 0; i < 18; i++ {
		table[i] = keybagE([]byte{keybagD(table[i : i+1])[0] ^ mid18[i]})[0]
	}
	for i := 0; i < 26; i++ {
		table[i] += keybagK26[i]
	}
	for i := 0; i < 48; i++ {
		table[i] = keybagE([]byte{keybagD(table[i : i+1])[0] ^ tlv8[i]})[0]
	}
	return table, nil
}

// X16FromTraw runs the lifted X16 preparation slice on a 256-byte Traw table.
func X16FromTraw(traw []byte) ([]byte, error) {
	data := traw
	if len(data) != 256 {
		return nil, errors.New("classic: traw must be 256 bytes")
	}
	head26 := make([]uint32, 26)
	for i := 0; i < 26; i++ {
		head26[i] = uint32(keybagX16Dec[data[i]])
	}
	A := make([]uint32, 319)
	for i := 0; i < 319; i++ {
		A[i] = head26[i%26]
	}
	for i := 0; i < 1276; i++ {
		i0 := i % 319
		i1 := int(((uint32(i) - 13) & 0xFFFFFFFF) % 319)
		i2 := int(((uint32(i) - 57) & 0xFFFFFFFF) % 319)
		i3 := int(((uint32(i) - 155) & 0xFFFFFFFF) % 319)
		A[i0] = ((A[i0] ^ uint32(keybagX16Rol3[A[i1]])) + uint32(keybagX16Ror3[A[i2]]) - uint32(keybagX16Ror1[A[i3]])) & 0xFF
	}
	B := make([]uint32, 64)
	C := make([]uint32, 64)
	T := make([]uint32, 64)
	for i := 0; i < 64; i++ {
		B[i] = uint32(keybagX16BInit[i])
		C[i] = uint32(keybagX16CInit[i])
		T[i] = uint32(keybagX16TDec[i])
	}
	l0 := uint32(C[(A[102] & 63)])
	C[14] = uint32(((C[14] ^ keybagMaj(C[12], ((l0*l0)&255), (((^uint32(C[24]))&60)|(C[24]&107)))) & 255))
	B[59] = uint32(((B[59] - keybagMaj(keybagMaj(C[33], B[5], 59), B[27], 17)) & 255))
	l1 := uint32(B[(A[152] & 63)])
	l2 := uint32(T[(A[38] & 63)])
	A[117] = uint32(((A[117] ^ (((l2 * 60) + keybagPow8(l1, 3)) & 255)) & 255))
	C[20] = uint32(((C[20] + B[15]) & 255))
	A[190] = uint32(((A[190] ^ 41) & 255))
	B[60] = uint32(((B[60] - keybagMux(B[14], A[108], keybagMaj(B[33], C[6], 1))) & 255))
	A[2] = uint32(keybagPow8(C[25], 4))
	C[56] = uint32(((C[56] + 60) & 255))
	B[37] = uint32(131)
	l3 := uint32(B[(A[102] & 63)])
	B[18] = uint32((((B[18] ^ (C[25] & 30)) ^ (keybagMux(C[11], l3, A[152]) & 225)) & 255))
	l4 := uint32(T[(A[254] & 63)])
	B[62] = uint32((((B[62] - ((l4 + 4) & 60)) + 192) & 255))
	C[15] = uint32(A[45])
	A[186] = uint32((keybagMux(B[12], (B[33]^210), keybagRol8Z(72, A[116])) & 255))
	C[1] = uint32(keybagPow8(keybagRor8Z(89, A[254]), 3))
	l5 := uint32(B[(A[69] & 63)])
	C[60] = uint32(((C[60] + (keybagRor8Z(l5, C[60]) | 40)) & 255))
	B[30] = uint32(6)
	l6 := uint32(T[(A[82] & 63)])
	B[59] = uint32(((B[59] ^ C[33]) & 255))
	l7 := uint32(T[(B[60] & 63)])
	C[59] = uint32(((C[59] ^ ((l7 * l7) & 255)) & 255))
	l8 := uint32(B[(A[236] & 63)])
	l9 := uint32(C[(A[117] & 63)])
	l10 := uint32(T[(l9 & 63)])
	l11 := uint32(C[(A[233] & 63)])
	B[55] = uint32(((B[55] + (153 * l11)) & 255))
	l12 := uint32(T[(A[157] & 63)])
	l13 := uint32(B[(A[185] & 63)])
	B[2] = uint32(((((l13 & 55) | (A[155] & 200)) * keybagRor8Z(97, l12)) & 255))
	l14 := uint32(T[(A[26] & 63)])
	C[54] = uint32(((C[54] ^ ((keybagMaj(l14, B[42], 180) | (A[199] & 246)) | 8)) & 255))
	l15 := uint32(B[(A[36] & 63)])
	C[58] = uint32(((((l15 ^ 6) & 6) + 98) & 255))
	l16 := uint32(B[(A[21] & 63)])
	A[115] = uint32(((A[115] ^ l16) & 255))
	l17 := uint32(B[(A[125] & 63)])
	A[57] = uint32(((A[57] ^ ((keybagMaj(A[32], l17, 207) + 60) & 255)) & 255))
	l18 := uint32(C[(A[190] & 63)])
	A[108] = uint32(((A[108] ^ keybagRol8(l18, 4)) & 255))
	l19 := uint32(B[(A[149] & 63)])
	C[7] = uint32((((A[141] | keybagRol8Z(207, l19)) | 123) & 255))
	C[20] = uint32((((C[20] ^ ((A[244] + 41) & 90)) ^ 33) & 255))
	l20 := uint32(B[(A[82] & 63)])
	m218 := uint32(keybagMaj(A[218], B[28], 142))
	A[234] = uint32(((A[234] - keybagMaj(((l20&80)|(C[15]&175)), keybagMaj(m218, B[16], (l6^225)), 220)) & 255))
	l21 := uint32(C[(A[215] & 63)])
	B[42] = uint32(((B[42] ^ ((keybagMaj((l21|128), B[15], 84) & 244) | 9)) & 255))
	l22 := uint32(C[(A[16] & 63)])
	C[0] = uint32(60)
	l23 := uint32(C[(((l6 ^ 66) & 63) ^ 35)])
	B[20] = uint32((keybagMaj(l23, (C[15]^207), 246) & 255))
	B[32] = uint32((C[33] / 5))
	l24 := uint32(B[(A[104] & 63)])
	B[24] = uint32(((B[24] ^ (l24 >> 1)) & 255))
	l25 := uint32(C[(A[32] & 63)])
	l26 := uint32(C[(A[232] & 63)])
	B[13] = uint32(((B[13] - ((C[15] / 3) | l26)) & 255))
	A[211] = uint32(((A[211] ^ A[251]) & 255))
	l27 := uint32(C[(A[158] & 63)])
	m10 := uint32((keybagMaj(l10, C[21], ((A[100]&204)^17)) ^ 60))
	m29 := uint32(keybagMaj(A[29], ((A[216] << 1) & 255), m10))
	l28 := uint32(T[((m29 + 60) & 63)])
	l29 := uint32(B[(A[123] & 63)])
	l30 := uint32(B[(A[113] & 63)])
	l31 := uint32(T[(((l8 & 246) ^ 25) & 55)])
	C[23] = uint32(((C[23] - ((l31 | l30) / 3)) & 255))
	l32 := uint32(B[(A[241] & 63)])
	l33 := uint32(T[(A[1] & 63)])
	l34 := uint32(B[(A[26] & 63)])
	C[31] = uint32(((C[31] - keybagMux(B[49], keybagMaj(l33, l32, 18), ((l34*3)&255))) & 255))
	m8 := uint32(((l8 & 246) ^ 81))
	B[50] = uint32(((B[50] ^ keybagPow8(keybagMaj(A[183], m8, 89), 2)) & 255))
	l35 := uint32(B[((C[15] ^ 15) & 63)])
	A[217] = uint32((l35 / 5))
	A[253] = uint32(((A[253] - (A[98] / 10)) & 255))
	A[94] = uint32(((A[94] ^ (C[15] & 32)) & 255))
	l36 := uint32(T[(A[62] & 63)])
	l37 := uint32(T[(A[229] & 63)])
	l38 := uint32(C[((C[15] ^ 15) & 15)])
	t_s10 := uint32((((l28 * 3) & 130) | (keybagRol8(l27, 5) & 125)))
	S := []uint32{(((l6 ^ 225) + 151) & 255), ((keybagMux(B[44], 180, l22) + 120) & 255), ((((A[156] + C[25]) - keybagPow8(A[168], 3)) + 151) & 255), 102, 120, (((((0 - l36) + keybagRol8Z((((A[55]+240)&10)|(m8&245)), (B[33]-l29))) + 169) + (C[15] ^ 207)) & 255), ((A[215] + 120) & 255), ((m218 + 205) & 255), ((((keybagMaj(((l38<<1)&255), m8, 192) + (((A[229] ^ 255) / 5) ^ 89)) + (l25 & 70)) + 120) & 255), (((m29 + 4) + m8) & 255), ((34 - t_s10) & 255), (((((l37 & 185) | (keybagRol8Z(239, m218) & 70)) ^ 60) + 33) & 255), 93, ((4 + ((^uint32(C[15])) & 207)) & 255), 93, ((m10 + 33) & 255)}

	for i := 0; i < 64; i++ {
		S[i&15] ^= B[i] ^ C[i]
	}
	for i := 0; i < 319; i++ {
		S[i&15] ^= A[i]
	}
	for i := 0; i < 256; i++ {
		S[i&15] ^= uint32(keybagX16Rol1[S[(i-7)&15]]) ^ uint32(keybagX16Ror2[S[(i-37)&15]]) ^ uint32(keybagX16Ror3[S[(i-177)&15]])
	}
	out := make([]byte, 16)
	for i, x := range S {
		out[i] = keybagX16Enc[x&0xFF]
	}
	return out, nil
}

// Run439 runs the lifted 439570 key transform on a 16-byte inr value.
func Run439(inr []byte) ([]byte, error) {
	data := inr
	if len(data) != 16 {
		return nil, errors.New("classic: inr must be 16 bytes")
	}
	enc, err := sidsAESECBEncrypt(keybagX439Key1, data)
	if err != nil {
		return nil, err
	}
	w0 := binary.BigEndian.Uint32(enc[0:4])
	w1 := binary.BigEndian.Uint32(enc[4:8])
	w2 := binary.BigEndian.Uint32(enc[8:12])
	w3 := binary.BigEndian.Uint32(enc[12:16])
	b0 := w0
	b1 := w0 ^ w1 ^ w2
	b2 := w1 ^ w2 ^ w3
	b3 := w0 ^ w1 ^ w3
	c0, c1, c2, c3 := keybagAES128EncWords(b0, b1, b2, b3, keybagX439RK2[:])
	y0 := c1
	y1 := c1 ^ c2 ^ c3
	y2 := c0 ^ c2 ^ c3
	y3 := c0 ^ c1 ^ c2
	t0, t1, t2, t3 := keybagX439OutTab[0], keybagX439OutTab[1], keybagX439OutTab[2], keybagX439OutTab[3]
	return []byte{
		t1[(y1>>8)&0xFF],
		t0[y3&0xFF],
		t3[y0>>24],
		t1[(y3>>8)&0xFF],
		t2[(y1>>16)&0xFF],
		t0[y0&0xFF],
		t2[(y2>>16)&0xFF],
		t0[y2&0xFF],
		t2[(y3>>16)&0xFF],
		t1[(y0>>8)&0xFF],
		t2[(y0>>16)&0xFF],
		t3[y1>>24],
		t1[(y2>>8)&0xFF],
		t3[y2>>24],
		t0[y1&0xFF],
		t3[y3>>24],
	}, nil
}

// Decrypt408 runs the lifted 408230 block transform on ciphertext with a 16-byte key.
func Decrypt408(ciphertext, keyY []byte) ([]byte, error) {
	if len(keyY) != 16 {
		return nil, errors.New("classic: Y must be 16 bytes")
	}
	if len(ciphertext)%16 != 0 {
		return nil, errors.New("classic: ciphertext length must be a multiple of 16")
	}
	if len(ciphertext) == 0 {
		return []byte{}, nil
	}
	words := keybagX408DeriveEffKeyWords(keyY)
	eff := make([]byte, 16)
	binary.BigEndian.PutUint32(eff[0:4], words[0])
	binary.BigEndian.PutUint32(eff[4:8], words[1])
	binary.BigEndian.PutUint32(eff[8:12], words[2])
	binary.BigEndian.PutUint32(eff[12:16], words[3])
	return sidsAESCBCDecrypt(eff, keybagXIV, ciphertext)
}

// SubKeyBagResult holds decoded subKeyBag material.
type SubKeyBagResult struct {
	H2   []byte
	H3   []byte
	INR  []byte
	Y    []byte
	Xraw []byte
}

// DecryptSubKeyBag decrypts a 00080009 subKeyBag using sbsync plaintext and account ids.
func DecryptSubKeyBag(subkeybag, sbsyncPlain []byte, dsid uint64, mid18 []byte) (*SubKeyBagResult, error) {
	bag := subkeybag
	if len(bag) < 8 || string(bag[:4]) != "\x00\x08\x00\x09" || (len(bag)-8)%16 != 0 {
		return nil, errors.New("classic: invalid subKeyBag framing")
	}
	traw, err := TrawFromSBSync(sbsyncPlain, mid18)
	if err != nil {
		return nil, err
	}
	xraw, err := X16FromTraw(traw)
	if err != nil {
		return nil, err
	}
	tPlain := keybagD(traw)
	sPlain := make([]byte, 0, 255)
	sPlain = append(sPlain, keybagD(xraw)...)
	sPlain = append(sPlain, tPlain[16:255]...)
	h := md5.New()
	var dsidBuf [8]byte
	binary.BigEndian.PutUint64(dsidBuf[:], dsid)
	h.Write(dsidBuf[:])
	h.Write(sPlain)
	digest := h.Sum(nil)
	inr := make([]byte, 16)
	for i := 0; i < 16; i++ {
		inr[i] = digest[i] ^ keybagINRMask[i]
	}
	keyY, err := Run439(inr)
	if err != nil {
		return nil, err
	}
	plaintext, err := Decrypt408(bag[8:], keyY)
	if err != nil {
		return nil, err
	}
	if len(plaintext) == 0 {
		return nil, errors.New("classic: empty subKeyBag plaintext")
	}
	pad := int(plaintext[0])
	if pad < 1 || pad > len(plaintext)-1 {
		return nil, errors.New("classic: invalid 408230 padding length")
	}
	h2Len := len(plaintext) - 1 - pad
	h2 := plaintext[1 : 1+h2Len]
	if len(h2) < 4 || string(h2[:4]) != "\x00\x08\x00\x09" {
		return nil, errors.New("classic: decrypted h2 header mismatch")
	}
	if len(h2) < 20 {
		return nil, errors.New("classic: h2 too short")
	}
	mac := hmac.New(sha1.New, keybagH2MacKey)
	mac.Write(h2[:len(h2)-20])
	if !hmac.Equal(mac.Sum(nil), h2[len(h2)-20:]) {
		return nil, errors.New("classic: h2 HMAC verification failed")
	}
	h3 := append([]byte(nil), h2[4:len(h2)-20]...)
	return &SubKeyBagResult{H2: h2, H3: h3, INR: inr, Y: keyY, Xraw: xraw}, nil
}
