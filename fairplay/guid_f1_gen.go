// Code generated from Kotone _guid_f1.py; DO NOT EDIT.

package fairplay

import (
	"errors"
	"math/bits"
)

var (
	f1K1Init = [64]byte{
		0x9e, 0xfa, 0xd4, 0xbd, 0xc5, 0x0e, 0x2b, 0xf2, 0x73, 0x0d, 0x90, 0x99, 0x7a, 0x60, 0xaa, 0x38,
		0x7d, 0xb9, 0x58, 0xb4, 0x80, 0x71, 0x7c, 0x5e, 0x2d, 0xa8, 0x08, 0x7d, 0x79, 0xf0, 0x3e, 0x8f,
		0xee, 0x7b, 0xf2, 0x09, 0x56, 0xd4, 0xbd, 0xb8, 0x4d, 0xa5, 0x58, 0x4b, 0xbf, 0x38, 0x29, 0xae,
		0xfb, 0xb8, 0xcc, 0xd3, 0x9b, 0x5d, 0xfe, 0x87, 0xf3, 0xb6, 0x50, 0xa7, 0x3c, 0x7d, 0xd5, 0x5e,
	}
	f1Tbl1 = [64]byte{
		0xaa, 0x55, 0xa0, 0x33, 0xff, 0x98, 0xe7, 0xf1, 0x9a, 0xe0, 0x43, 0x81, 0x62, 0x3b, 0x1c, 0x90,
		0xb2, 0xe9, 0x11, 0xa8, 0xbc, 0x70, 0x5b, 0xe1, 0xae, 0xaf, 0x04, 0x25, 0xd6, 0x2a, 0x7d, 0x3d,
		0x67, 0x42, 0xdf, 0x1c, 0xd8, 0xf8, 0xd1, 0x1e, 0xc9, 0xd1, 0x23, 0xc7, 0xed, 0x0e, 0x18, 0x06,
		0xb6, 0x1d, 0x8b, 0x09, 0x14, 0xa1, 0xe3, 0x28, 0x91, 0x1a, 0x9c, 0xe8, 0x90, 0xe3, 0x71, 0x46,
	}
	f1K2Init = [64]byte{
		0xb7, 0x69, 0x22, 0x26, 0x93, 0x2f, 0xcb, 0x35, 0xbe, 0x34, 0xd7, 0x2f, 0x2b, 0x54, 0x27, 0x0e,
		0xd1, 0xf2, 0x07, 0xe6, 0x7b, 0x4e, 0xa1, 0x3a, 0xd1, 0x09, 0x79, 0xbc, 0xff, 0x90, 0x58, 0x25,
		0x63, 0x3f, 0xc6, 0xc1, 0x21, 0xe4, 0xd5, 0x9e, 0x81, 0xbb, 0xe5, 0x99, 0x96, 0x53, 0xb2, 0xf9,
		0x95, 0xf8, 0x9c, 0x45, 0xad, 0x5d, 0x2e, 0x99, 0xe5, 0x44, 0x75, 0xd0, 0xee, 0x9a, 0xb1, 0x66,
	}
	f1Tbl2 = [64]byte{
		0x5c, 0xa3, 0x85, 0xc6, 0x50, 0x29, 0xe7, 0x91, 0x5d, 0x93, 0x3b, 0xce, 0x7d, 0x2a, 0x85, 0x90,
		0xa4, 0xb8, 0x62, 0xa7, 0x3a, 0x54, 0x7d, 0x07, 0x70, 0xe5, 0x41, 0x3f, 0xe4, 0xdf, 0x19, 0xad,
		0xc9, 0xb7, 0xb8, 0x39, 0x74, 0xed, 0xdb, 0xef, 0x28, 0xcb, 0xbb, 0x62, 0xaa, 0xe9, 0x65, 0xe7,
		0x8c, 0x88, 0xb1, 0x7e, 0x8c, 0x7b, 0xde, 0x94, 0xfa, 0x15, 0x56, 0x7f, 0x28, 0x30, 0xe9, 0xf0,
	}
	f1S1Plain = func() [64]byte {
		enc := [...]byte{
			0x2a, 0x17, 0x80, 0x0c, 0x06, 0x9b, 0x21, 0x4f, 0x78, 0x17, 0x4e, 0x11, 0x97, 0x99, 0xab, 0x8b,
			0xd0, 0xda, 0x71, 0x80, 0xd2, 0xcf, 0xf7, 0x61, 0xe7, 0xac, 0x6c, 0x3e, 0x6c, 0xfc, 0x96, 0xdd,
			0x0f, 0x96, 0x54, 0xb6, 0x7f, 0x6d, 0x66, 0xd2, 0x67, 0x00, 0x2d, 0x1f, 0x98, 0xda, 0xc2, 0xfd,
			0x60, 0x8e, 0x38, 0xb6, 0x98, 0x65, 0xb9, 0xd2, 0xd4, 0x19, 0x35, 0x08, 0x56, 0xfc, 0x8f, 0x04,
		}
		var t [64]byte
		for i, v := range enc {
			t[i] = v ^ 0x54
		}
		return t
	}()
	f1S2Plain = func() [64]byte {
		enc := [...]byte{
			0x13, 0x11, 0x09, 0xfc, 0xd6, 0xee, 0x6e, 0x5a, 0xe5, 0xf8, 0x76, 0xc7, 0xce, 0x37, 0xb6, 0x03,
			0x1a, 0xe5, 0x05, 0x5d, 0xdf, 0xa3, 0x1c, 0xcc, 0xa2, 0xb4, 0x0e, 0x1a, 0xec, 0x33, 0xd6, 0x6a,
			0x40, 0x5e, 0xd5, 0x3f, 0xe9, 0xe8, 0x0d, 0xd0, 0xcd, 0x66, 0x40, 0x8e, 0x91, 0xc7, 0xba, 0x32,
			0x74, 0x7a, 0x0f, 0x44, 0xe9, 0xaf, 0xef, 0xf9, 0xa1, 0x0b, 0x5f, 0xe3, 0xe4, 0xfd, 0x0d, 0xc1,
		}
		var t [64]byte
		for i, v := range enc {
			t[i] = v ^ 0x47
		}
		return t
	}()
	f1K1Plain = func() (t [64]byte) {
		for i, v := range f1K1Init {
			t[i] = v ^ 0x54
		}
		return t
	}()
	f1Tbl1Plain = func() (t [64]byte) {
		for i, v := range f1Tbl1 {
			t[i] = v ^ 0x54
		}
		return t
	}()
	f1K2Plain = func() (t [64]byte) {
		for i, v := range f1K2Init {
			t[i] = v ^ 0x47
		}
		return t
	}()
	f1Tbl2Plain = func() (t [64]byte) {
		for i, v := range f1Tbl2 {
			t[i] = v ^ 0x47
		}
		return t
	}()
)

func f1Rol(x byte, r uint32) byte {
	return bits.RotateLeft8(x, int(r&7))
}

func f1Ror(x byte, r uint32) byte {
	return bits.RotateLeft8(x, -int(r&7))
}

func f1RolNZ(x byte, r uint32) byte {
	r &= 7
	if r == 0 {
		return 0
	}
	return bits.RotateLeft8(x, int(r))
}

func f1RorNZ(x byte, r uint32) byte {
	r &= 7
	if r == 0 {
		return 0
	}
	return bits.RotateLeft8(x, -int(r))
}

func f1Maj(a, b, c byte) byte { return (a & b) | (c & (a | b)) }

func f1Mux(sel, a, b byte) byte { return (sel & a) | ((^sel) & b) }

func f1Cube(x byte) uint32 {
	v := uint32(x)
	return v * v * v
}

func f1CalcN(aidBytes []byte) int {
	total := 0
	for i := 0; i < 371; i++ {
		total += int(aidBytes[i%len(aidBytes)])
	}
	rem := (5 - total) % 121
	if rem < 0 {
		rem += 121
	}
	return 80 + rem
}

func f1Mix1312(inp []byte, xorMask byte) [328]byte {
	var b [328]byte
	n := len(inp)
	for i := 0; i < 328; i++ {
		b[i] = inp[i%n]
	}
	for i := 0; i < 1312; i++ {
		idx := i % 328
		a := f1Rol(b[(idx+315)%328], 3)
		c := f1Rol(b[(idx+271)%328], 5)
		d := f1Ror(b[(idx+173)%328], 1)
		b[idx] = byte(uint32(a^b[idx]) + uint32(c) - uint32(d))
	}
	for i := range b {
		b[i] ^= xorMask
	}
	return b
}

func f1AbsorbXor(out, S, K, B []byte) {
	n := len(out)
	for _, arr := range [][]byte{S, K, B} {
		for i, v := range arr {
			out[i%n] ^= v
		}
	}
}

func f1Diffuse256Stage1(mIn []byte) []byte {
	n := len(mIn)
	m := append([]byte(nil), mIn...)
	for i := 0; i < 256; i++ {
		j := i % n
		a := f1Rol(m[(i+n-(7%n))%n], 1)
		b := f1Rol(m[(i+n-(37%n))%n], 6)
		c := f1Rol(m[(i+n-(177%n))%n], 5)
		m[j] ^= a ^ b ^ c
	}
	return m
}

func f1Diffuse256Stage2(out []byte) []byte {
	for i := 0; i < 256; i++ {
		j := i % 20
		c := uint32(20 + i)
		a := f1Rol(out[((c-7)&0xFFFFFFFF)%20], 1)
		b := f1Rol(out[((c-37)&0xFFFFFFFF)%20], 6)
		d := f1Rol(out[((c-177)&0xFFFFFFFF)%20], 5)
		out[j] ^= a ^ b ^ d
	}
	return out
}

func f1Stage1Core(b328 []byte, nOut int, k64 [64]byte) (B []byte, K []byte, S []byte, M []byte) {
	B = append([]byte(nil), b328...)
	K = append([]byte(nil), k64[:]...)
	S = append([]byte(nil), f1S1Plain[:]...)
	M = make([]byte, nOut)
	for i := range M {
		M[i] = 0x35
	}

	lk0 := S[b328[63]&0x3F]
	B[69] = 0xB4
	lk1 := K[b328[114]&0x3F]
	S[58] = (b328[92] >> 1) ^ byte((uint32(lk1)*3)&0xFF) ^ 0x61
	lk2 := S[b328[247]&0x3F]
	K[30] = k64[30] ^ byte((f1Cube(lk2)*uint32(k64[40]))&0xFF)
	lk3 := f1Tbl1Plain[b328[17]&0x3F]
	t18 := uint32((uint32(k64[34]&0xCF) * uint32(k64[34]&0xCF)) & 0xFF)
	sc0 := byte(uint32(0x36) - t18)
	lk4 := f1Tbl1Plain[b328[235]&0x3F]
	K[4] = k64[4] + f1Mux(byte(t18+0xC9), k64[20]/3, 0xAC)
	t25 := byte(uint32(lk4/5) + uint32(((((k64[3] ^ 0x0C) & (k64[6] ^ 0x60)) ^ 0x0C) ^ (((k64[3] ^ k64[6]) & lk3) & 3))))
	lk5 := S[t25&0x3F]
	lk6 := S[b328[78]&0x3F]
	v15 := byte(uint32(0xB7) - uint32(f1Maj((k64[3]&0xB3)|4, k64[42], f1Rol(b328[106], 6))))
	lk7 := f1Tbl1Plain[v15&0x3F]
	lk8 := K[b328[147]&0x3F]
	lk9 := f1Tbl1Plain[b328[138]&0x3F]
	K[21] = (lk8 & 0x42) ^ byte((uint32(lk9)*0x67)&0xB1)
	lk10 := S[b328[92]&0x3F]
	lk11 := f1Tbl1Plain[b328[208]&0x3F]
	S[60] = f1RolNZ(f1RorNZ(0xCE, uint32(lk10)), uint32(lk11)) ^ 2
	lk12 := K[b328[43]&0x3F]
	lk13 := S[b328[59]&0x3F]
	lk14 := f1Tbl1Plain[b328[176]&0x3F]
	S[26] = ((f1Mux(0x8E, lk13, lk14) ^ 0xD4) & ((k64[43] & (lk12 ^ 0x42)) ^ 0x96)) ^ (0x2B) + 0x39
	B[105] = b328[105] + 0xC0 - (b328[44] & 0x0B)
	B[109] = b328[109] - b328[160]
	S[48] = 0x00
	lk15 := K[b328[247]&0x3F]
	B[119] = b328[119] + byte(f1Cube(b328[223]|lk15))
	lk16 := K[b328[219]&0x3F]
	S[21] = f1Tbl1Plain[lk16&0x17] ^ 0x9B
	lk18 := K[v15&0x3F]
	S[25] = (b328[176] & 0xF4) - lk18 + 2
	B[248] = 0x49
	lk19 := f1Tbl1Plain[sc0&0x3F]
	B[149] = b328[149] + lk19 + 1
	lk20 := f1Tbl1Plain[b328[158]&0x3F]
	S[18] = f1Maj(lk20, K[21]>>1, v15)
	lk21 := K[b328[120]&0x3F]
	B[108] = b328[108] ^ f1Rol(f1Maj(k64[43], lk21, 0x26), 1)
	lk22 := S[b328[168]&0x3F]
	lk23 := S[v15&0x3F]
	sc4 := byte(uint32(0xBC) - uint32(f1Maj(k64[32]^0x8D, f1Maj(k64[54], lk0, 0xB8), 0x72)))
	lk24 := K[b328[184]&0x3F]
	B[180] = b328[180] - f1Mux(v15, 0xC2, lk23>>1)
	K[45] = k64[45] ^ f1Tbl1Plain[b328[32]&0x3F]
	B[222] = f1Tbl1Plain[b328[187]&0x2B]
	S[63] = 0xD6
	lk27 := f1Tbl1Plain[b328[63]&0x3F]
	c9 := byte(uint32(0x62) - (uint32(uint64(sc4)*uint64(sc4)*uint64(sc4)) >> 1))
	K[10] = k64[10] + (f1Mux(0xC4, lk19, lk27) ^ (c9 ^ 0xFF)) + 1
	B[177] = S[b328[130]&0x3F]
	u29 := f1Maj(k64[17], byte((lk5&0x8E)|0x11), byte((uint32(lk7)*uint32(lk6))&0xFF)) ^ 0x75
	lk29 := f1Tbl1Plain[u29&0x3F]
	K[36] = lk29 ^ 0xFF
	lk30 := f1Tbl1Plain[b328[73]&0x3F]
	lk31 := K[b328[147]&0x3F]
	S[53] = (((lk31 / 5) & 0x0C) + (lk30 & 0x33) + 0x31)
	lk32 := K[b328[241]&0x3F]
	lk33 := f1Tbl1Plain[f1Maj(lk32, sc4, 3)&0x3F]
	K[0] = k64[0] ^ (k64[56] & 0xC8) ^ (lk7 & 0x37)
	K[62] = lk29
	K[20] = B[109] ^ k64[20]
	lk34 := K[b328[94]&0x3F]
	B[238] = byte(f1Cube(f1Rol(lk34, 6)) & 0xFF)
	lk35 := K[b328[192]&0x3F]
	lk36 := S[sc0&0x3F]
	S[21] = S[21] + f1Maj(B[149], k64[57], lk36)
	B[234] = b328[234] ^ S[b328[46]&0x3F]
	K[27] = k64[27] + f1Maj((lk35<<1), k64[55], 0x42)
	lk39 := S[b328[221]&0x3F]
	lk40 := K[b328[224]&0x3F]
	lk41 := f1Tbl1Plain[b328[104]&0x3F]
	sc12 := lk24 ^ 0x0D
	t24 := f1Mux(k64[63], b328[41]+lk41, sc12)
	lk42 := f1Tbl1Plain[b328[113]&0x3F]
	S[31] = byte(uint32(0x89) - uint32(f1Ror(lk42^sc0, 4+uint32(b328[103]&3))))
	lk43 := f1Tbl1Plain[b328[12]&0x3F]
	lk44 := K[b328[33]&0x3F]
	lk45 := f1Tbl1Plain[b328[162]&0x3F]
	lk46 := K[(lk24&0x3F)^0x0D]
	sc15 := lk43 + 0x8C
	K[31] = k64[31] + (f1Maj(sc15, t25, 0x70) ^ 0x50) + 1
	B[115] = (k64[60] & 0xC8) | 0x17
	lk47 := K[b328[171]&0x3F]
	K[26] = byte((4 * uint32(K[31]) * uint32(K[31])) & 0xFF)
	lk48 := K[(lk24&0x3F)^0x0D]
	lk49 := K[b328[23]&0x3F]
	t26 := byte((uint32(lk45)*uint32(k64[31]))&0x33) | byte((uint32(k64[7]|lk44))&0xC8) | byte((uint32(^k64[7]&lk44))&4)
	B[200] = b328[200] ^ f1Mux(k64[17], byte((uint32(lk48)*0x79)&0xFF), byte((uint32(lk49)*uint32(lk49))&0xFF))
	K[5] = b328[81] + k64[5]

	M[0] = 0xB8
	M[1] = sc15 + 0x35
	M[2] = 0x6C
	M[3] = 0x49
	M[4] = sc12 + 0x35
	M[5] = sc0 + 0x35
	M[6] = lk46 + 0x35
	M[7] = t25 + 0x35
	M[8] = f1Maj(B[238], k64[16], 0x18)*(lk47&0xB3) + 0x35
	M[9] = c9 + 0x35
	M[10] = 0xA1
	M[11] = 0xED
	M[12] = (lk33 ^ 0x78) + 0x35
	M[13] = 0xDD
	M[14] = 0xBA
	M[15] = k64[55]/15 + 0x35
	M[16] = 0x57
	M[17] = 0x19
	M[18] = byte((f1Cube(byte(^lk22)) + 0xEE) & 0xFF)
	M[19] = (B[105] ^ sc4) - f1Mux(0x39, b328[58], f1Maj(k64[57], lk39, lk40)) + 0x4B
	M[20] = t26 + 0x35
	M[21] = sc4 + 0x35
	M[22] = 0x54
	M[23] = 0x98
	M[24] = 0xA6
	M[25] = v15 + 0x35
	M[26] = 0x33
	M[27] = 0x4D
	M[28] = 0x05
	M[29] = ((b328[171] >> 1) ^ 0x57) + (b328[171] & 0xAE) + 0xF3
	M[30] = 0xBB - t24
	M[31] = u29 + 0x35
	return B, K, S, M
}

func f1Stage2Core(b328 []byte, k64 [64]byte) (B []byte, K []byte, S []byte, out []byte) {
	B = append([]byte(nil), b328...)
	K = append([]byte(nil), k64[:]...)
	S = append([]byte(nil), f1S2Plain[:]...)

	lk0 := f1Tbl2Plain[b328[250]&0x3F]
	lk1 := f1Tbl2Plain[lk0&0x3F]
	B[233] = b328[233] + f1Mux(k64[49], lk1, f1Maj(b328[249], k64[0]^0x51, 0x51))
	lk2 := f1Tbl2Plain[b328[168]&0x3F]
	lk3 := f1Tbl2Plain[b328[38]&0x3F]
	B[103] = b328[103] ^ byte(uint32(lk2&0xBE)+uint32((lk2>>1)^0x5F)-uint32(lk3)+0xA0)
	K[58] = k64[58] + 0x99
	lk4 := K[b328[46]&0x3F]
	lk5 := S[b328[153]&0x3F]
	lk6 := f1Tbl2Plain[b328[151]&0x3F]
	B[154] = b328[154] ^ f1Tbl2Plain[(^b328[251])&0x3F]
	lk8 := S[b328[114]&0x3F]
	B[34] = lk8
	K[8] = k64[8] ^ 0x42
	lk9 := S[lk8&0x3F]
	lk10 := f1Tbl2Plain[b328[108]&0x3F]
	K[28] = k64[28] + (f1Maj(k64[34], lk10, lk9) & 0x10) + 0xAF
	K[61] = k64[23] ^ k64[61]
	sc0 := ((lk5 ^ 1) & (lk6 ^ 1) & 0x11) ^ 0x19
	S[49] = (b328[124] & sc0) ^ 0x3D
	lk11 := f1Tbl2Plain[b328[61]&0x3F]
	B[3] = b328[3] - f1Maj(k64[31]&0xBD, byte((uint32(lk11)*0xD5)&0xFF), 0x33)
	lk12 := K[b328[164]&0x3F]
	B[107] = b328[107] - (f1Mux(k64[31], lk12, b328[71]) & 0x2F) - 0x40
	B[214] = (b328[111] & 0x5D) ^ 0xA2 ^ b328[214]
	K[16] = k64[16] + f1Tbl2Plain[sc0]
	lk14 := S[b328[70]&0x3F]
	lk15 := S[b328[7]&0x3F]
	K[4] = f1Tbl2Plain[b328[75]&0x3F]
	K[40] = k64[40] + f1RorNZ((lk14&0xAD)^0x42, uint32(lk15&3))
	K[35] = k64[35] - (f1Tbl2Plain[b328[111]&0x3F] & 0x6B) + 0x80
	lk18 := S[b328[202]&0x3F]
	K[11] = k64[11] - ((f1Mux(k64[39], lk18^0x2A, 0x67) & k64[54]) ^ 0x2A)
	sc1 := (((b328[131] & 0x84) | ((b328[131] >> 1) & 0x62)) ^ 0x24) + 0xE6
	lk19 := S[b328[101]&0x3F]
	lk20 := K[b328[164]&0x3F]
	K[21] = b328[102]
	lk21 := K[b328[83]&0x3F]
	S[51] = 0x59 - (lk21 & 0x55)
	K[12] = k64[12] + S[b328[188]&0x3F]
	B[17] = b328[148] + b328[17]
	lk23 := K[b328[243]&0x3F]
	S[6] = f1RolNZ(byte(f1Cube(k64[42])&0xFF), uint32(lk23/3))
	B[142] = b328[142] ^ 0xF7
	lk24 := K[b328[23]&0x3F]
	B[176] = b328[176] + 0xAC - (lk24 & 0x28)
	B[147] = 0x18
	lk25 := f1Tbl2Plain[((((((lk19 >> 1) ^ 0x3B) & (lk20 ^ 0x3B)) ^ 0x24) + 0x36) & 0x3F)]
	B[242] = 0x2D
	lk26 := f1Tbl2Plain[B[103]&0x3F]
	K[59] = k64[59] + byte((uint32(lk25)*0x6E)&0x9E) + 0x61
	K[57] = k64[57] + f1RorNZ(0xAF, uint32(f1RorNZ(lk26, uint32(b328[115]))&7)) + 0x10
	S[15] = S[b328[151]&0x3F] ^ 0x44
	K[17] = k64[17] + 0xD3
	K[15] = k64[15] - b328[173]*b328[173]
	lk28 := S[b328[67]&0x3F]
	B[119] = b328[119] ^ f1Tbl2Plain[b328[0]&0x3F]
	sc4 := (((k64[42] << 1) & 0x74) | ((lk28 << 1) & 0x8A)) + 0x3B
	K[46] = k64[46] ^ f1Maj(b328[125]&0xF7, k64[54], 0xCE)
	B[171] = 0xA2
	K[40] ^= f1Tbl2Plain[(sc4+0x17)&0x3E]
	lk31 := K[(sc1+0x3A)&0x26]
	K[29] = k64[29] + lk31*2
	lk32 := f1Tbl2Plain[b328[51]&0x3F]
	K[15] = K[15] + ((lk10 / 3) & f1Mux(0x19, b328[61], lk32))
	K[41] = k64[41] - k64[23]
	lk34 := K[b328[45]&0x3F]
	lk35 := K[b328[46]&0x3F]
	K[5] = (lk34 + 0xE7) * (lk35 >> 1)
	lk36 := K[b328[193]&0x3F]
	sc5 := f1Maj(byte(uint32(0x19)-uint32(lk36)), f1Mux(6, K[40], k64[6]), 0xF6) ^ 0x3D
	K[36] = (k64[31] & 3) ^ (sc5 & 0x78) ^ 0xEC
	B[73] = byte(-(uint32(S[b328[97]&0x3F]/3) * 4))
	S[59] = b328[32]
	lk38 := f1Tbl2Plain[b328[100]&0x3F]
	S[50] = 0xC2 - (((b328[248] & 1) ^ 0x68) & f1RorNZ(b328[29], uint32(lk38)))
	K[39] = k64[39] ^ f1Tbl2Plain[b328[229]&0x3F]
	lk40 := S[b328[237]&0x3F]
	lk41 := S[b328[35]&0x3F]
	B[61] = b328[61] ^ (f1Maj(lk40, lk41|6, 0x18) | 0x60)
	S[8] = 0x6A
	rotA9 := f1RorNZ(0xA9, uint32(lk4/5))
	sc7 := rotA9 ^ 0xDA
	K[6] = k64[6] + (((rotA9 & 0x52) ^ 0xFF) * 0x91)
	lk42 := S[(b328[248]&0x11)^0x0A]
	lk43 := f1Tbl2Plain[b328[120]&0x3F]
	S[52] = 0xAE - f1Mux(k64[23], lk42-b328[88], f1Mux(k64[33], lk43, b328[63]))
	K[43] = (b328[27] & 0x10) | 0xC0

	out = []byte{
		byte(uint32(f1Cube(sc7-b328[6])) + 0x57),
		0xE0,
		sc7 + 0x33,
		0x3F,
		0xC7,
		(b328[248] & 0x51) + 0x7F,
		0xD6,
		0xB1,
		sc1 - (b328[226] & 0x1B) + 0x19,
		sc4 + 0xC6,
		(sc5 ^ 0x6A) - 1,
		sc0 + 0x2D,
		0x98,
		0xDE,
		0xBE,
		0x59,
		0xC1,
		0x08,
		0xB9,
		0x24,
	}
	return B, K, S, out
}

// f1Digest20 computes the full 20-byte digest produced by the key engine routine
// for a non-empty ASCII android_id.
func f1Digest20(androidID string) ([]byte, error) {
	if len(androidID) == 0 {
		return nil, errors.New("kotone: android_id must be a non-empty ASCII string")
	}
	aidBytes := []byte(androidID)

	nOut := f1CalcN(aidBytes)
	b1In := f1Mix1312(aidBytes, 0)
	b1, k1, s1, mRaw := f1Stage1Core(b1In[:], nOut, f1K1Plain)
	m := append([]byte(nil), mRaw...)
	f1AbsorbXor(m, s1, k1, b1)
	mPlain := f1Diffuse256Stage1(m)

	b2In := f1Mix1312(mPlain, 0)
	b2, k2, s2, outRaw := f1Stage2Core(b2In[:], f1K2Plain)
	out := append([]byte(nil), outRaw...)
	f1AbsorbXor(out, s2, k2, b2)
	return f1Diffuse256Stage2(out), nil
}

// f1 returns the 18-byte f1 (GUID segment 1) for a 16-hex ASCII android_id.
func f1(androidID string) ([]byte, error) {
	d, err := f1Digest20(androidID)
	if err != nil {
		return nil, err
	}
	return d[:18], nil
}
