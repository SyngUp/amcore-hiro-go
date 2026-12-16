package fairplay

import (
	"bytes"
	"crypto/aes"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/bits"
	"strings"
)

const (
	KBSyncLength        = 164
	KBSyncContextLength = 12
	KBSyncInnerLength   = 128
	KBSyncMACLength     = 20
	kbsyncFixedMagic    = uint32(0x92DA105C)
)

var (
	kbsyncHeader            = [4]byte{0x00, 0x04, 0x00, 0x04}
	kbsyncPosthashInputMask = [16]byte{0x0e, 0x14, 0x63, 0x5d, 0xc4, 0x26, 0xfc, 0xd7, 0x60, 0xc7, 0x3a, 0x14, 0xde, 0xc4, 0x16, 0xdc}
	kbsyncPosthashKey       = [16]byte{0x9e, 0xa3, 0x84, 0x99, 0x61, 0x02, 0x0c, 0x95, 0xfd, 0x51, 0xe2, 0x96, 0xfe, 0x1b, 0x72, 0x0c}
	kbsyncPacketIV          = [16]byte{0x93, 0x4d, 0xb6, 0x40, 0xfb, 0x20, 0x35, 0xa1, 0x35, 0xf9, 0x8d, 0xd6, 0xbb, 0xdf, 0xb2, 0xab}
	kbsyncMacKeyMask        = [16]byte{0x02, 0xc1, 0x40, 0xa3, 0x9e, 0xaf, 0xbd, 0x1a, 0x71, 0x1d, 0xc4, 0xa7, 0x7e, 0x3d, 0x64, 0x5d}

	kbsyncPrehashTemplate = [255]byte{
		0x18, 0x7c, 0x22, 0x47, 0x32, 0x92, 0xa7, 0x56, 0xc0, 0xe8, 0xe8, 0xd4, 0x96, 0x36, 0x6e, 0xde,
		0x6d, 0x0a, 0x41, 0x88, 0xf6, 0xa0, 0xe4, 0x61, 0xec, 0x3e, 0x03, 0x66, 0x13, 0xa8, 0x91, 0x86,
		0x73, 0xbf, 0x9f, 0xbd, 0x38, 0xa9, 0x86, 0x8c, 0xba, 0x42, 0x5b, 0x4c, 0xf2, 0x3e, 0xc9, 0xe9,
		0x60, 0x75, 0xf8, 0x05, 0x7d, 0xbc, 0xba, 0xff, 0x40, 0x34, 0x4b, 0x48, 0x32, 0xe1, 0x11, 0x89,
		0xad, 0xad, 0x5d, 0x15, 0x2e, 0x4d, 0x46, 0xbe, 0xe0, 0x4e, 0xed, 0x5d, 0x2f, 0x0a, 0xf5, 0xc5,
		0xcf, 0x03, 0x72, 0x59, 0x09, 0xcc, 0x7c, 0xd7, 0x53, 0x5b, 0x28, 0x48, 0xf2, 0xca, 0x28, 0x2a,
		0xdd, 0x00, 0x54, 0x33, 0x41, 0x57, 0xa9, 0xdb, 0x24, 0xbd, 0xde, 0xf3, 0x5a, 0xe1, 0x54, 0xe4,
		0x26, 0xf4, 0xb6, 0x66, 0x5c, 0xcf, 0x28, 0x76, 0x11, 0x72, 0x9c, 0xc5, 0xe5, 0xe0, 0x33, 0x9c,
		0xe5, 0xbe, 0x60, 0x67, 0xec, 0xea, 0x4c, 0x0d, 0xd6, 0x4a, 0x87, 0xbc, 0x0a, 0x94, 0xd3, 0x6a,
		0xa9, 0x95, 0xd3, 0xb8, 0x0c, 0x46, 0x29, 0xc7, 0x89, 0x05, 0x92, 0x74, 0xec, 0x22, 0x7f, 0xce,
		0x20, 0x18, 0x7d, 0xc5, 0xd0, 0xea, 0x92, 0x0c, 0x55, 0xd4, 0xf1, 0xc4, 0x0a, 0xfb, 0x3f, 0xcc,
		0x83, 0x6a, 0xce, 0xe0, 0xa7, 0xb9, 0x7b, 0xe6, 0xb3, 0xdf, 0x72, 0x7c, 0x2c, 0x39, 0xc2, 0x25,
		0x97, 0xdb, 0xb4, 0x90, 0xe1, 0x65, 0xa8, 0x90, 0x76, 0xd7, 0xe2, 0x2d, 0x45, 0x1d, 0x71, 0x1d,
		0x92, 0x5c, 0x46, 0x97, 0xec, 0x24, 0xf2, 0x2f, 0x6d, 0xa9, 0x44, 0x8a, 0xc4, 0x4c, 0x0b, 0x94,
		0x33, 0xde, 0xf6, 0x18, 0x59, 0xcb, 0x6b, 0x15, 0xe0, 0xf8, 0x46, 0xf4, 0x3c, 0xd7, 0x71, 0x85,
		0x79, 0x5d, 0x43, 0x4c, 0x74, 0x4e, 0xf8, 0xbf, 0x82, 0xc9, 0xc7, 0x1b, 0xfa, 0x8f, 0x81,
	}
	kbsyncPrehashTable = [64]byte{
		0x20, 0xdd, 0xa3, 0xb8, 0xb9, 0xf8, 0xdc, 0x2a, 0xab, 0xa4, 0x17, 0xdb, 0x86, 0xa8, 0xb7, 0x31,
		0x63, 0xcf, 0xd3, 0xcf, 0xfc, 0x43, 0xa8, 0x55, 0x99, 0x38, 0xdd, 0xa0, 0x47, 0xce, 0x3d, 0x31,
		0x3c, 0x75, 0x53, 0x87, 0x1d, 0x2f, 0x08, 0xc2, 0x40, 0x49, 0x88, 0xa0, 0x88, 0x3a, 0x61, 0xa3,
		0x6b, 0xb3, 0x29, 0xab, 0xc1, 0x6b, 0xfe, 0x68, 0x59, 0x9e, 0x33, 0x28, 0x99, 0x77, 0x9e, 0xbf,
	}
	kbsyncPrehashPad = [64]byte{
		0xdd, 0x25, 0xbc, 0x38, 0x9d, 0x4f, 0x3e, 0x1e, 0xd4, 0xbc, 0xc4, 0x01, 0x1c, 0x86, 0x66, 0x91,
		0xb6, 0x10, 0x19, 0xb9, 0x72, 0x5f, 0xaf, 0x95, 0xdf, 0x30, 0x7e, 0xc2, 0x1e, 0x3e, 0x35, 0x84,
		0x3d, 0x1d, 0x56, 0x03, 0xc3, 0x0d, 0xa9, 0x89, 0xd1, 0x35, 0x91, 0x41, 0xb1, 0xcc, 0x6d, 0xbd,
		0x24, 0x13, 0x7e, 0x36, 0x53, 0x1a, 0x8b, 0xbe, 0x32, 0x1b, 0x20, 0xe1, 0xac, 0xa2, 0xc0, 0x4c,
	}
	kbsyncKScramble = [28]byte{
		0x3d, 0x35, 0x39, 0x39, 0x3d, 0x35, 0x39, 0x39, 0x3d, 0x55, 0x59, 0x59, 0x5d, 0x55,
		0x59, 0x59, 0x5d, 0x55, 0x59, 0x59, 0x5d, 0x55, 0x59, 0x59, 0x5d, 0x75, 0x79, 0x79,
	}
	kbsyncPrehashFixedTable = [64]byte{
		0x99, 0x3a, 0xe5, 0x4f, 0x4b, 0x74, 0xa3, 0xbf, 0xbe, 0x23, 0x75, 0x3b, 0xd5, 0x27, 0xbf, 0xb5,
		0x0a, 0xb4, 0x8f, 0xcb, 0x71, 0x87, 0x5a, 0x3b, 0x6e, 0x7e, 0x91, 0x30, 0x72, 0x91, 0x83, 0xea,
		0x50, 0xd6, 0x4a, 0xde, 0x7f, 0x0f, 0x54, 0x22, 0x43, 0xd7, 0x71, 0x2e, 0xf3, 0x98, 0x46, 0xce,
		0xfb, 0x6f, 0xff, 0xbd, 0xe1, 0xab, 0x34, 0x52, 0x9b, 0xb0, 0xfd, 0x5f, 0x56, 0x8c, 0x53, 0x5d,
	}
)

func kbRol8(v byte, r uint32) byte { return bits.RotateLeft8(v, int(r&7)) }
func kbMaj(a, b, c byte) byte      { return (a & b) | (c & (a | b)) }
func kbMux(s, t, f byte) byte      { return (s & t) | ((^s) & f) }

func kbsyncSampleNonzero(n int) ([]byte, error) {
	out := make([]byte, 0, n)
	buf := make([]byte, max(n+8, 16))
	for len(out) < n {
		if _, err := rand.Read(buf); err != nil {
			return nil, err
		}
		for _, b := range buf {
			if b != 0 {
				out = append(out, b)
				if len(out) == n {
					break
				}
			}
		}
	}
	return out, nil
}

// HardwareFromGUID extracts raw hardware bytes (6B, 18B, or 20B) from a dotted or hex GUID string.
func HardwareFromGUID(guid string) ([]byte, error) {
	s := strings.TrimSpace(guid)
	if s == "" {
		return nil, errors.New("kbsync: guid must not be empty")
	}
	head, _, _ := strings.Cut(s, ".")
	raw, err := hex.DecodeString(strings.TrimSpace(head))
	if err != nil {
		return nil, fmt.Errorf("kbsync: guid prefix is not valid hex: %w", err)
	}
	if len(raw) != 6 && len(raw) != 18 && len(raw) != 20 {
		return nil, fmt.Errorf("kbsync: hardware length must be 6, 18, or 20 bytes, got %d", len(raw))
	}
	return raw, nil
}

// PaddedInteger encodes a 1..27-bit unsigned integer into the 32-bit padded kbsync record format.
func PaddedInteger(value, randBits uint32) (uint32, error) {
	width := uint32(1)
	if value != 0 {
		width = uint32(bits.Len32(value))
	}
	if width > 27 {
		return 0, fmt.Errorf("kbsync: padded integer value 0x%x exceeds 27 bits", value)
	}
	return ((randBits << width) & 0x07FFFFFF) | (width << 27) | value, nil
}

// DecodePaddedInteger decodes a 32-bit padded kbsync record integer into (value, randBits).
func DecodePaddedInteger(word uint32) (value, randBits uint32, err error) {
	width := (word >> 27) & 0x1F
	if width == 0 || width > 27 {
		return 0, 0, fmt.Errorf("kbsync: invalid padded integer width %d", width)
	}
	mask := (uint32(1) << width) - 1
	return word & mask, (word & 0x07FFFFFF) >> width, nil
}

func kbsyncPrehashMix319(inp []byte) []byte {
	n := len(inp)
	st := make([]byte, 319)
	for i := 0; i < 319; i++ {
		st[i] = inp[i%n]
	}
	addEnd := byte(((-0x41) * 0xA7) & 0xFF)
	for i := 0; i < 1276; i++ {
		u := uint32(i)
		a := st[i%319]
		b := st[int((u-13)%319)]
		c := st[int((u-57)%319)]
		d := st[int((u-155)%319)]
		st[i%319] = byte(uint32(a^kbsyncRol8(b, 3)) + uint32(kbsyncRol8(c, 5)) + 0x67 -
			uint32(kbsyncRol8(d, 7)) + uint32(addEnd))
	}
	return st
}

func kbsyncRol8(v byte, r uint32) byte {
	r &= 7
	return byte(((uint32(v) << r) | (uint32(v) >> ((8 - r) & 7))) & 0xFF)
}

func kbsyncPrehashByteKernel(state319, table64, pad64 []byte) (st, tab, pad, out []byte) {
	st = append([]byte(nil), state319...)
	tab = append([]byte(nil), table64...)
	pad = append([]byte(nil), pad64...)
	out = bytes.Repeat([]byte{0xED}, 16)
	u := func(b byte) uint32 { return uint32(b) }
	m := func(a, b, c byte) byte { return kbMaj(a, b, c) }
	mx := func(s, t, f byte) byte { return kbMux(s, t, f) }
	tab[15] = byte(((u(pad64[12]) & 0x90) + (0x2D - u(mx(pad64[4], table64[20], state319[7])))) & 0xFF)
	lk0 := kbsyncPrehashFixedTable[state319[43]&0x3F]
	pad[41] = byte((0x11 - ((u(lk0) << 2) & 0xE0)) & 0xFF)
	pad[14] = byte((u(pad64[14]) + (-((((u(state319[56]) ^ 0x87) & (u(table64[62]) ^ 0xFF)) ^ 0x87) / 3))) & 0xFF)
	lk1 := kbsyncPrehashFixedTable[state319[48]&0x3F]
	pad[43] = pad64[43] + 0xF4
	lk2 := pad[state319[148]&0x3F]
	pad[3] = lk2 ^ pad64[3]
	st[123] = state319[123] + 0xBD
	sc0 := byte(((u(state319[75])*u(state319[75])*u(state319[75]))*3 + 0x7F) & 0xFF)
	pad[23] = pad64[23] + 0xEA
	lk3 := pad[state319[212]&0x3F]
	lk4 := pad[state319[108]&0x3F]
	st[66] = state319[66] + byte((u(table64[20])&0x9D)+u(((lk3|lk4)&0x62)^0x63))
	lk5 := pad[state319[247]&0x3F]
	lk6 := pad[state319[221]&0x3F]
	pad[19] = byte(((u(lk6) / 5) * u(lk5)) & 0xFF)
	sc1 := byte((0x24 - u(state319[232])) & 0xFF)
	lk7 := kbsyncPrehashFixedTable[state319[35]&0x3F]
	pad[55] = lk7 ^ pad64[55]
	lk1Prod := uint64(lk1) * uint64(state319[146])
	lk8 := pad[((lk1Prod*lk1Prod*lk1Prod)+7)&0x3F]
	tab[50] = table64[50] + byte(((((u(lk8)&u(table64[47]))&0x0C)^0xB3)^(u(lk8)&0x0C))^(u(table64[47])&0x91))
	tab[13] = state319[133] + (table64[13] + 0x0A)
	lk9 := pad[state319[69]&0x3F]
	lk10 := pad[state319[144]&0x3F]
	rotSc2 := byte(0)
	if lk10&7 != 0 {
		rotSc2 = kbsyncRol8(0x91, u(lk10)&7)
	}
	sc2 := byte((0x81 - u(mx(pad64[36], m(pad64[53], state319[82], 0x54), rotSc2))) & 0xFF)
	tab[40] = pad64[12]
	lk11 := kbsyncPrehashFixedTable[state319[144]&0x3F]
	lk12 := kbsyncPrehashFixedTable[state319[149]&0x3F]
	st[253] = state319[253] + byte(-(((u(lk11) >> 1) & 0x55) ^ ((u(lk12) * u(lk12)) & 0x28)))
	lk13 := pad[(sc0+0x0D)&0x3F]
	u13 := lk13 + 0x38
	tab[30] = ((table64[7] & u13) & 0x8E) | (u13 & 0x70) | (table64[7] & 0x40)
	lk14 := pad[state319[55]&0x3F]
	tab[11] = table64[11] + byte(((((u(lk14)^0x0C)&(u(pad64[12])^0x0C))^0x0C)/5)&0xFF)
	tab[28] = table64[28] + 0x5E
	lk15 := kbsyncPrehashFixedTable[state319[177]&0x3F]
	tab[62] = ((lk13 & lk15) & 0x4C) ^ 0x22
	lk16 := kbsyncPrehashFixedTable[state319[100]&0x3F]
	tab[55] = byte(-int(u(lk16)/5)) + table64[55]
	lk17 := tab[state319[31]&0x3F]
	lk18 := kbsyncPrehashFixedTable[(sc2+0x0B)&0x3F]
	pad[23] = ((lk17 & 0x43) ^ 0x47) ^ (lk18 & 0xBC)
	tab[30] = byte(((u(state319[75])*u(state319[75])*u(state319[75]))*3 + 0x0C))
	pad[0] = pad64[0] + 0xEF
	lk19 := kbsyncPrehashFixedTable[(sc1+0x0B)&0x3F]
	lk20 := pad[state319[80]&0x3F]
	st[182] = (lk19 >> (lk20 & 7)) ^ (((lk19 << ((-lk20) & 7)) & 0xFF) ^ 0x44)
	lk21 := pad[state319[110]&0x3F]
	lk22 := kbsyncPrehashFixedTable[lk21&0x3F]
	pad[16] = pad64[16] + (((lk22 ^ 0x56) & (pad64[32] ^ 0x56)) ^ 0x56)
	lk23 := tab[state319[6]&0x3F]
	pad[53] = ((pad64[47] * pad64[47]) & 0xFF) ^ pad64[53] ^ m(lk23, tab[11], 0xAA)
	lk24 := pad[state319[38]&0x3F]
	pad[20] = pad64[20] - m(table64[12], m(lk24, table64[20], 0xA2), pad64[33])
	st[30] = state319[60] + 0x7F
	lk25 := tab[state319[145]&0x3F]
	lk26 := tab[state319[119]&0x3F]
	st[36] = state319[36] + (lk26 & 2) + byte((u(lk25)*0x31)&0xFD)
	sc3 := byte(((((u(sc0) + 0x8D) & 0x8A) | 0x54) / 3) ^ 0x16)
	lk27 := tab[(sc3^0x16)&0x3F]
	sc4 := byte((((mx(table64[29], lk27, state319[244]) & pad[0]) | ((^pad[0]) & (state319[12] + 2))) + 0xD7) & 0xFF)
	lk28 := pad[(sc1+0x0B)&0x3F]
	lk29 := tab[state319[142]&0x3F]
	lk30 := kbsyncPrehashFixedTable[lk29&0x3F]
	pad[47] = byte(-int(m(mx(pad64[47], table64[7], lk28), lk30, table64[4]))) + pad64[47]
	lk31 := tab[state319[155]&0x3F]
	lk32 := tab[(sc0+0x0D)&0x3F]
	lk33 := tab[state319[127]&0x3F]
	pad[38] = byte(-int(lk33)) + pad64[38]
	lk1CubeLow := uint64(uint8(lk1Prod)) * uint64(uint8(lk1Prod)) * uint64(uint8(lk1Prod))
	_ = lk1CubeLow
	cube64 := lk1Prod * lk1Prod * lk1Prod
	v200 := (u(table64[10]) & ((u(state319[248]) - u(lk9)) & 0xFF)) ^ (uint32(byte(cube64+7)) ^ 7)
	st[200] = state319[200] + byte((v200&0x91)^0x5E) + 0xDB
	maj31 := m(lk31, lk32, table64[51])
	idx34 := (state319[125] + maj31) & 0x3F
	lk34 := tab[idx34]
	tab[5] = lk34 ^ table64[5]
	lk35 := kbsyncPrehashFixedTable[idx34]
	rot67 := byte((((u(0x67) << (lk35 & 7)) & 0xFF) ^ (u(0x67) >> ((-lk35) & 7))) & 0xFF)
	pad[20] = pad[20] ^ (((^table64[0]) & mx(table64[37], state319[72], table64[47])) | (table64[0] & rot67))
	lk36 := pad[(sc4+0x29)&0x3F]
	tab[3] = byte(-int(lk36)) + table64[3]
	lk37 := kbsyncPrehashFixedTable[state319[210]&0x3F]
	st[173] = lk37
	lk38 := kbsyncPrehashFixedTable[state319[168]&0x3F]
	pad[43] = byte((u(lk38)*0x33)&0xFF) ^ (pad[43] ^ state319[219])
	st[28] = state319[28] + byte(((((u(sc3)&u(table64[51]))&0x15)^4)^(u(sc3)&5))^(u(table64[51])&0x11))
	lk39 := kbsyncPrehashFixedTable[state319[165]&0x3F]
	lk40 := kbsyncPrehashFixedTable[((lk39>>((sc0&7)^3))|(lk39<<((sc0+5)&7)))&0x3F]
	sc5 := byte((u(lk40)*0x17 + 0x62) & 0xFF)
	sc6 := byte(((((u(state319[116]) & 0x8B) | 4) / 3) ^ 0xFA) & 0xFF)
	sc7 := byte(((((u(state319[116]) & 0x8B) | 4) / 3) << 1) & 0x0A)
	lk41 := kbsyncPrehashFixedTable[state319[120]&0x3F]
	lk42 := pad[state319[8]&0x3F]
	sc8 := (lk41 | lk42) + 0x85
	lk43 := pad[(sc1+0x0B)&0x3F]
	pad[34] = pad64[34] ^ m(byte(u(lk43)/3), pad64[49], state319[27])
	tab[7] = 0
	lk44 := pad[(((((u(lk19) & 0xAF) | 0x10) * ((u(lk19) & 0xAF) | 0x10)) & 0x3F) ^ 0x2F)]
	st[221] = (lk44 & 0xEB) * mx(byte(state319[125]+maj31), pad[20], st[253])
	lk45 := pad[state319[70]&0x3F]
	sc9 := state319[125] + maj31 + (0x7E - m(byte(uint64(state319[139])*uint64(state319[139])*uint64(state319[139])), lk45, 0x54))
	tab[12] = table64[12] + (table64[20] * table64[20])
	tab[37] = state319[20]
	pad[6] = pad64[6] + ((state319[183] & 0x25) | 0x50)
	lk46 := kbsyncPrehashFixedTable[state319[128]&0x3F]
	sc10 := ((pad64[47] ^ 0x6F) + 0x92) & 0xFF
	sc11 := (((lk46 ^ 0xEF) & byte(((pad64[47]^0x6F)+0x91)+(state319[119]+0xEF))) ^ 0xDF)
	sc12 := ((lk46 ^ 0xEF) & byte(((pad64[47]^0x6F)+0x91)+(state319[119]+0xEF))) << 1 & 0xBE
	lk47 := kbsyncPrehashFixedTable[(sc4+0x29)&0x3F]
	st[244] = byte((u(lk47) * u(lk47) / 3) & 0xFF)
	lk48 := kbsyncPrehashFixedTable[(sc8+0x3B)&0x3F]
	lk49 := pad[state319[226]&0x3F]
	tab[45] = table64[45] + m(lk49*lk49, lk48, pad64[22])
	lk50 := kbsyncPrehashFixedTable[state319[76]&0x3F]
	sc13 := byte(u(lk50) / 5)
	sc14 := byte(((u(lk50) / 5) * 0xFE) & 0xFF)
	sc15 := byte(((((u(pad[20]) ^ 0xF6) & (u(pad[41]) ^ 0xFF)) << 1) & 0xEE) ^ 0xEC)
	lk51 := tab[state319[164]&0x3F]
	lk52 := tab[state319[186]&0x3F]
	lk53 := tab[(sc1+0x0B)&0x3F]
	sc16 := byte((((u(pad[20]) ^ 0xF6) & (u(pad[41]) ^ 0xFF)) ^ 1))
	pad[29] = ((lk51 & 0x25) ^ (((lk52 >> (lk53 & 7)) & 0xDA) ^ ((lk52 << ((-lk53) & 7)) & 0xDA) ^ 5))
	lk54 := kbsyncPrehashFixedTable[state319[111]&0x3F]
	sc17 := byte((((u(lk54) ^ 0xC0) & (u(tab[7]) ^ 0xC0)) ^ 0xC4))
	sc18 := byte((((((u(lk54) ^ 0xC0) & (u(tab[7]) ^ 0xC0)) << 1) & 0xF6) ^ 0x7F))
	lk19sq := ((u(lk19) & 0xAF) | 0x10) * ((u(lk19) & 0xAF) | 0x10)
	out[0] = out[0] + byte(u(lk19)*u(lk19)*0x58+((lk19sq^0x6F)*0x59)+0x58)
	out[1] = out[1] + (sc8 + 0x7B)
	out[2] = out[2] + (sc10 + 0xEE)
	out[3] = out[3] + 0xEF
	out[4] = out[4] + byte(u(sc5)*0xA7+0x12)
	out[5] = out[5] + (sc1 + 0xCB)
	out[6] = out[6] + 0xEF
	out[7] = out[7] + (byte(sc9) + 0x82)
	out[8] = out[8] + 0x54
	out[9] = out[9] + (sc6 + (0x5A - sc7))
	out[10] = out[10] + 0x54
	out[11] = out[11] + 0x54
	out[12] = out[12] + 0x54
	out[13] = out[13] + 0x54
	out[14] = out[14] + 0x54
	out[15] = out[15] + 0x54
	out[0] = out[0] + 0x0C
	out[1] = out[1] + (sc3 ^ 0x16)
	out[2] = out[2] + (sc2 + 0x8B)
	out[3] = out[3] + 0x0C
	out[4] = out[4] + (sc0 + 0x8D)
	out[5] = out[5] + (sc13 + (sc14 + (sc15 + (sc16 + 0x15))))
	out[6] = out[6] + 0x0C
	out[7] = out[7] + (sc4 + 0x29)
	out[8] = out[8] + 0x87
	out[9] = out[9] + 0x87
	out[10] = out[10] + 0x87
	out[11] = out[11] + 0x87
	out[12] = out[12] + (sc11 + (sc12 + (sc17 + (sc18 + 0x1E))))
	out[13] = out[13] + 0x87
	out[14] = out[14] + 0x87
	out[15] = out[15] + 0x87
	return st, tab, pad, out
}

// PrepareKBSyncKeyBody derives the 255-byte MD5 body from hardware (6/18/20B) and context (12B).
func PrepareKBSyncKeyBody(hardware, context []byte) ([]byte, error) {
	hlen := len(hardware)
	if hlen != 6 && hlen != 18 && hlen != 20 {
		return nil, fmt.Errorf("kbsync: hardware must be 6, 18, or 20 bytes, got %d", hlen)
	}
	if len(context) != KBSyncContextLength {
		return nil, fmt.Errorf("kbsync: context must be %d bytes, got %d", KBSyncContextLength, len(context))
	}
	body := kbsyncPrehashTemplate
	for i := 0; i < hlen; i++ {
		body[i] ^= hardware[i]
	}
	for i := 0; i < KBSyncContextLength; i++ {
		body[hlen+i] ^= context[i]
	}
	for i := 0; i < hlen+8; i++ {
		body[i] += kbsyncKScramble[i]
	}
	st := kbsyncPrehashMix319(body[:hlen+20])
	st2, tab2, pad2, out := kbsyncPrehashByteKernel(st, kbsyncPrehashTable[:], kbsyncPrehashPad[:])
	acc := append([]byte(nil), out...)
	for i := 0; i < 64; i++ {
		acc[i&15] ^= pad2[i]
	}
	for i := 0; i < 64; i++ {
		acc[i&15] ^= tab2[i]
	}
	for i := 0; i < 319; i++ {
		acc[i&15] ^= st2[i]
	}
	for i := 0; i < 256; i++ {
		acc[i&15] ^= kbsyncRol8(acc[(i-7)&15], 1) ^
			kbsyncRol8(acc[(i-37)&15], 6) ^ kbsyncRol8(acc[(i-177)&15], 5)
	}
	copy(body[:16], acc[:])
	return body[:], nil
}

// DeriveKBSyncKeys derives (innerKey, macKey) for a 00040004 kbsync packet.
func DeriveKBSyncKeys(dsid uint64, hardware, context []byte) (innerKey, macKey []byte, err error) {
	if dsid == 0 {
		return nil, nil, errors.New("kbsync: dsid must be non-zero")
	}
	body, err := PrepareKBSyncKeyBody(hardware, context)
	if err != nil {
		return nil, nil, err
	}
	var dsidBE [8]byte
	binary.BigEndian.PutUint64(dsidBE[:], dsid)
	h := md5.New()
	h.Write(dsidBE[:])
	h.Write(body)
	digest := h.Sum(nil)
	var masked [16]byte
	for i := 0; i < 16; i++ {
		masked[i] = digest[i] ^ kbsyncPosthashInputMask[i]
	}
	blk, err := aes.NewCipher(kbsyncPosthashKey[:])
	if err != nil {
		return nil, nil, err
	}
	innerKey = make([]byte, 16)
	blk.Encrypt(innerKey, masked[:])
	macKey = make([]byte, 16)
	for i := 0; i < 16; i++ {
		macKey[i] = innerKey[i] ^ kbsyncMacKeyMask[i]
	}
	return innerKey, macKey, nil
}

// KBSyncOptions customizes GenerateKBSync (nil/zero fields are randomly generated).
type KBSyncOptions struct {
	Context   []byte
	TxType    uint32
	Rand1     *uint32
	Rand52    *uint32
	Nonce31   *uint32
	Payload48 []byte
	Trailer16 []byte
}

func kbsyncRandomU32() (uint32, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(b[:]), nil
}

// BuildKBSyncInnerPlaintext constructs the 128-byte inner record plaintext for a 00040004 kbsync packet.
func BuildKBSyncInnerPlaintext(opts *KBSyncOptions) ([]byte, error) {
	var o KBSyncOptions
	if opts != nil {
		o = *opts
	}
	txType := o.TxType
	if txType == 0 {
		txType = 1
	}
	var r1, r52, u31 uint32
	var err error
	if o.Rand1 != nil {
		r1 = *o.Rand1
	} else if r1, err = kbsyncRandomU32(); err != nil {
		return nil, err
	}
	if o.Rand52 != nil {
		r52 = *o.Rand52
	} else if r52, err = kbsyncRandomU32(); err != nil {
		return nil, err
	}
	if o.Nonce31 != nil {
		u31 = *o.Nonce31 & 0x7FFFFFFF
	} else {
		if u31, err = kbsyncRandomU32(); err != nil {
			return nil, err
		}
		u31 &= 0x7FFFFFFF
	}
	p48 := o.Payload48
	if len(p48) == 0 {
		if p48, err = kbsyncSampleNonzero(48); err != nil {
			return nil, err
		}
	}
	if len(p48) != 48 {
		return nil, fmt.Errorf("kbsync: payload48 must be 48 bytes, got %d", len(p48))
	}
	t16 := o.Trailer16
	if len(t16) == 0 {
		if t16, err = kbsyncSampleNonzero(16); err != nil {
			return nil, err
		}
	}
	if len(t16) != 16 {
		return nil, fmt.Errorf("kbsync: trailer16 must be 16 bytes, got %d", len(t16))
	}
	w1, err := PaddedInteger(1, r1)
	if err != nil {
		return nil, err
	}
	w52, err := PaddedInteger(52, r52)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, KBSyncInnerLength)
	binary.BigEndian.PutUint32(buf[0:4], 0x00000069)
	binary.BigEndian.PutUint16(buf[4:6], 0x0149)
	binary.BigEndian.PutUint16(buf[14:16], 0x0042)
	binary.BigEndian.PutUint16(buf[16:18], 0x0006)
	binary.BigEndian.PutUint16(buf[18:20], 0x0004)
	binary.BigEndian.PutUint32(buf[20:24], txType)
	binary.BigEndian.PutUint32(buf[24:28], 0x00000041)
	buf[28] = 0x01
	binary.BigEndian.PutUint32(buf[29:33], w1)
	binary.BigEndian.PutUint32(buf[33:37], kbsyncFixedMagic)
	binary.BigEndian.PutUint32(buf[37:41], w52)
	binary.BigEndian.PutUint32(buf[41:45], u31)
	copy(buf[45:93], p48)
	copy(buf[93:109], t16)
	return buf, nil
}

// AssembleKBSyncPacket encrypts a 128B plaintext and assembles the 164B 00040004 kbsync packet.
func AssembleKBSyncPacket(dsid uint64, hardware, context, plaintext128 []byte) ([]byte, error) {
	if len(plaintext128) != KBSyncInnerLength {
		return nil, fmt.Errorf("kbsync: plaintext128 must be %d bytes, got %d", KBSyncInnerLength, len(plaintext128))
	}
	innerKey, macKey, err := DeriveKBSyncKeys(dsid, hardware, context)
	if err != nil {
		return nil, err
	}
	ct, err := aesCBCEncrypt(innerKey, kbsyncPacketIV[:], plaintext128)
	if err != nil {
		return nil, err
	}
	pkt := make([]byte, 0, KBSyncLength)
	pkt = append(pkt, kbsyncHeader[:]...)
	pkt = append(pkt, context...)
	pkt = append(pkt, ct...)
	m := hmac.New(sha1.New, macKey)
	m.Write(pkt)
	pkt = append(pkt, m.Sum(nil)...)
	return pkt, nil
}

// GenerateKBSync generates a fresh 164-byte 00040004 kbsync packet.
func GenerateKBSync(dsid uint64, hardware []byte, opts *KBSyncOptions) ([]byte, error) {
	var ctx []byte
	var err error
	if opts != nil && len(opts.Context) > 0 {
		ctx = opts.Context
	} else {
		if ctx, err = kbsyncSampleNonzero(KBSyncContextLength); err != nil {
			return nil, err
		}
	}
	pt, err := BuildKBSyncInnerPlaintext(opts)
	if err != nil {
		return nil, err
	}
	return AssembleKBSyncPacket(dsid, hardware, ctx, pt)
}

// GenerateKBSyncForGUID extracts hardware bytes from guid and generates a 164B kbsync packet.
func GenerateKBSyncForGUID(dsid uint64, guid string, opts *KBSyncOptions) ([]byte, error) {
	hw, err := HardwareFromGUID(guid)
	if err != nil {
		return nil, err
	}
	return GenerateKBSync(dsid, hw, opts)
}

// VerifyKBSync verifies header, length, and 20-byte HMAC-SHA1 MAC of a 164B kbsync packet.
func VerifyKBSync(packet []byte, dsid uint64, hardware []byte) bool {
	if len(packet) != KBSyncLength || !bytes.Equal(packet[:4], kbsyncHeader[:]) {
		return false
	}
	_, macKey, err := DeriveKBSyncKeys(dsid, hardware, packet[4:16])
	if err != nil {
		return false
	}
	m := hmac.New(sha1.New, macKey)
	m.Write(packet[:144])
	return subtle.ConstantTimeCompare(packet[144:164], m.Sum(nil)) == 1
}

// DecodedKBSync holds the verified and decrypted fields of a 164B kbsync packet.
type DecodedKBSync struct {
	Header       []byte
	Context      []byte
	InnerKey     []byte
	MACKey       []byte
	RecordLength uint32
	MagicHi      uint16
	Zero8        []byte
	Field42      uint16
	TLVTag       uint16
	TLVLen       uint16
	TxType       uint32
	SubLen       uint32
	SubVersion   byte
	Padded1Val   uint32
	Padded1Rand  uint32
	FixedMagic   uint32
	Padded52Val  uint32
	Padded52Rand uint32
	Nonce31      uint32
	Payload48    []byte
	Trailer16    []byte
	Padding19    []byte
	Plaintext128 []byte
}

// DecryptKBSync verifies MAC and decrypts a 164B 00040004 kbsync packet.
func DecryptKBSync(packet []byte, dsid uint64, hardware []byte) (*DecodedKBSync, error) {
	if len(packet) != KBSyncLength {
		return nil, fmt.Errorf("kbsync: expected %dB packet, got %dB", KBSyncLength, len(packet))
	}
	if !bytes.Equal(packet[:4], kbsyncHeader[:]) {
		return nil, fmt.Errorf("kbsync: unexpected header %x", packet[:4])
	}
	ctx := append([]byte(nil), packet[4:16]...)
	innerKey, macKey, err := DeriveKBSyncKeys(dsid, hardware, ctx)
	if err != nil {
		return nil, err
	}
	m := hmac.New(sha1.New, macKey)
	m.Write(packet[:144])
	if subtle.ConstantTimeCompare(packet[144:164], m.Sum(nil)) != 1 {
		return nil, errors.New("kbsync: HMAC-SHA1 verification failed")
	}
	pt, err := aesCBCDecrypt(innerKey, kbsyncPacketIV[:], packet[16:144])
	if err != nil {
		return nil, err
	}
	p1Val, p1Rand, err := DecodePaddedInteger(binary.BigEndian.Uint32(pt[29:33]))
	if err != nil {
		return nil, err
	}
	p52Val, p52Rand, err := DecodePaddedInteger(binary.BigEndian.Uint32(pt[37:41]))
	if err != nil {
		return nil, err
	}
	return &DecodedKBSync{
		Header:       append([]byte(nil), packet[:4]...),
		Context:      ctx,
		InnerKey:     innerKey,
		MACKey:       macKey,
		RecordLength: binary.BigEndian.Uint32(pt[0:4]),
		MagicHi:      binary.BigEndian.Uint16(pt[4:6]),
		Zero8:        append([]byte(nil), pt[6:14]...),
		Field42:      binary.BigEndian.Uint16(pt[14:16]),
		TLVTag:       binary.BigEndian.Uint16(pt[16:18]),
		TLVLen:       binary.BigEndian.Uint16(pt[18:20]),
		TxType:       binary.BigEndian.Uint32(pt[20:24]),
		SubLen:       binary.BigEndian.Uint32(pt[24:28]),
		SubVersion:   pt[28],
		Padded1Val:   p1Val,
		Padded1Rand:  p1Rand,
		FixedMagic:   binary.BigEndian.Uint32(pt[33:37]),
		Padded52Val:  p52Val,
		Padded52Rand: p52Rand,
		Nonce31:      binary.BigEndian.Uint32(pt[41:45]),
		Payload48:    append([]byte(nil), pt[45:93]...),
		Trailer16:    append([]byte(nil), pt[93:109]...),
		Padding19:    append([]byte(nil), pt[109:128]...),
		Plaintext128: pt,
	}, nil
}
