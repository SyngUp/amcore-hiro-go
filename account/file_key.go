package account

import (
	"crypto/md5"
	"encoding/hex"
	"errors"
	"math/bits"
)

func fileKeyHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

var (
	fileKeyFixedTable          = fileKeyHex("267f672273672473672321677f7e67237067727467747e4d77777173247277672571677426672324672276677e75672576672271677770677025677676677371")
	fileKeyInitialTables       = fileKeyHex("1ac696ae43632c2598390182bf8ac8f7732e1ecef1a81704c5e81d777c26e47bbd9c404b00ce7f5ed21a3dcad6e2ab1c19ea7dd9356052d9cdb14fd97f17af0b2032642038632034392035352032312036382033302066332031382037372035302030622061390a303036346164302034302063342065612066652037322039")
	fileKeyPreparationBase     = fileKeyHex("89869fd3d597d4d99fdddbd7cfc5d7c7cfdfcc92d7c2c5dfcccddf94302034382031662036632038362032332030620a303036353134302062302062332032352033622066642036332065662030622035312065392062302032372062632033342036392036350a303036353135302064312034332039322034382064652062642032622030612062392064662065392031312036322038332037642035380a303036353136302063632031642065612066342063332039652061322065392033342061612030642066372032632032652031392064610a303036353137302061312030322064392066322065312065352063382031302033312037362065")
	fileKeyInputToHashMask     = fileKeyHex("00000000000000000000000000000000")
	fileKeyReductionToHashMask = fileKeyHex("00000000000000000000000000000000")
)

const (
	fileKeyStateSize = 319
	fileKeyTableSize = 128
)

func fkRotl8(value byte, shift uint32) byte {
	shift &= 7
	return bits.RotateLeft8(value, int(shift))
}

func fkWrapped(step, offset, size int) int {
	u := uint32(step) - uint32(offset)
	return int(u % uint32(size))
}

func prepareFileKeyBuffer(hardwareDigest, prefix []byte, bindingWord *uint32) ([]byte, error) {
	if len(hardwareDigest) != 20 {
		return nil, errors.New("file-key: hardware digest must be 20 bytes")
	}
	if len(prefix) > 227 {
		return nil, errors.New("file-key: prefix exceeds prepared buffer capacity")
	}
	prepared := append([]byte(nil), fileKeyPreparationBase...)
	for i, v := range hardwareDigest {
		prepared[i] ^= v
	}
	for i, v := range prefix {
		prepared[20+i] ^= v
	}
	if bindingWord != nil {
		binding := *bindingWord*0x01000193 + 0x5FD5F5E1
		for i := 0; i < 4; i++ {
			prepared[i] ^= byte(binding >> (24 - 8*i))
		}
	}
	return prepared, nil
}

func prepareFileKeyInput(hardwareDigest, prefix []byte, bindingWord *uint32) ([]byte, error) {
	prepared, err := prepareFileKeyBuffer(hardwareDigest, prefix, bindingWord)
	if err != nil {
		return nil, err
	}
	return prepared[:28+len(prefix)], nil
}

func assembleFileKeyMD5Message(hardwareDigest, prefix, reduced []byte, bindingWord *uint32) ([]byte, error) {
	message, err := prepareFileKeyBuffer(hardwareDigest, prefix, bindingWord)
	if err != nil {
		return nil, err
	}
	for i := range message {
		message[i] ^= fileKeyInputToHashMask[i%16]
	}
	for i := 0; i < 16 && i < len(reduced); i++ {
		message[i] = reduced[i] ^ fileKeyReductionToHashMask[i]
	}
	return message, nil
}

func mixFileKeyState(state []byte, steps int) error {
	if steps > 4*fileKeyStateSize {
		return errors.New("file-key: diffusion step count exceeds four passes")
	}
	for step := 0; step < steps; step++ {
		slot := step % fileKeyStateSize
		first := state[slot] ^ fkRotl8(state[fkWrapped(step, 13, fileKeyStateSize)], 3)
		second := fkRotl8(state[fkWrapped(step, 57, fileKeyStateSize)], 5)
		third := fkRotl8(state[fkWrapped(step, 155, fileKeyStateSize)], 7)
		state[slot] = byte(uint32(first) + uint32(second) - uint32(third))
	}
	return nil
}

func diffuseFileKeyInput(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("file-key: diffusion needs a nonempty input")
	}
	state := make([]byte, fileKeyStateSize)
	for i := range state {
		state[i] = data[i%len(data)]
	}
	if err := mixFileKeyState(state, 1276); err != nil {
		return nil, err
	}
	return state, nil
}

func foldFileKeyBytes(data, values []byte) error {
	if len(data) == 0 {
		return errors.New("file-key: folding needs a nonempty input")
	}
	for i, v := range values {
		data[i%len(data)] ^= v
	}
	return nil
}

func mixFileKeyInput(data []byte, steps int) error {
	size := len(data)
	if size == 0 || steps > 256 {
		return errors.New("file-key: invalid input size or mixing step count")
	}
	for step := 0; step < steps; step++ {
		slot := step % size
		first := fkRotl8(data[fkWrapped(step, 7, size)], 1)
		second := fkRotl8(data[fkWrapped(step, 37, size)], 6)
		third := fkRotl8(data[fkWrapped(step, 177, size)], 5)
		data[slot] ^= first ^ second ^ third
	}
	return nil
}

func fileKeyReductionInput(bias []byte) []byte {
	out := make([]byte, 16)
	u := func(v byte) uint32 { return uint32(v) }
	out[0] = byte(u(bias[7]) + u(bias[6]) + 0x97)
	out[1] = 0x27
	out[2] = byte((u(fkRotl8(bias[12], 6)) ^ 0x61) + 0x87)
	out[3] = byte(u(bias[5]) + u(bias[8]) + 0xA9)
	out[4] = 0xD5
	out[5] = 0x0F
	out[6] = byte((u(bias[1]) ^ 0x70) + 0xB9)
	out[7] = byte((u(bias[2]) ^ 0xDA) + 0x47)
	out[8] = bias[11] + 3
	out[9] = 0x25
	out[10] = byte(uint32(0x0E) - u(bias[3]))
	out[11] = 0x23
	out[12] = byte(uint32(0xEB) - u(bias[0]))
	out[13] = byte(u(bias[4]) + (u(bias[10]) ^ 0x34) + 0x0B)
	out[14] = 0x93
	out[15] = byte((u(bias[9]) ^ 0x24) + 0xCD)
	return out
}

func mutateFileKeyState(initial, tables []byte) (st, out, reduced []byte, err error) {
	if len(initial) != fileKeyStateSize || len(tables) != fileKeyTableSize {
		return nil, nil, nil, errors.New("file-key: mutation needs 319-byte state and 128-byte tables")
	}
	st = append([]byte(nil), initial...)
	src := append([]byte(nil), tables...)
	out = append([]byte(nil), tables...)
	fixed := fileKeyFixedTable
	u := func(v byte) uint32 { return uint32(v) }
	maj := func(a, b, c byte) byte { return (a & b) | (c & (a | b)) }
	mux := func(s, t, f byte) byte { return (s & t) | ((^s) & f) }
	cube := func(v byte) byte { x := u(v); return byte(x * x * x) }
	shiftXor := func(v byte, r uint32) byte {
		r &= 7
		return byte(((u(v) << r) & 0xFF) ^ (u(v) >> ((8 - r) & 7)))
	}
	shiftXorInv := func(v byte, r uint32) byte {
		r &= 7
		return byte(((u(v) << ((8 - r) & 7)) & 0xFF) ^ (u(v) >> r))
	}

	state94Mask := out[((initial[52] & 0x3F) + 0x40)]
	selectedBits := (((src[33] & 0x8A) ^ 0x73) ^ (out[initial[40]&0x3F] & 0x75))
	t94 := (((((src[36] & selectedBits) & state94Mask) ^ 0x23) ^ ((src[36] & selectedBits) & 0x20)) ^
		((src[36] & state94Mask) & 0x58)) ^ (selectedBits & 0x0B)
	st[94] = byte(u(initial[94]) - u(t94))
	st[64] = (initial[64] ^ 0x22) ^ (fixed[initial[85]&0x3F] & 0x0A)
	bias2 := out[initial[157]&0x3F]
	bias6 := out[initial[104]&0x3F]
	out[8] = 0xFC
	st[175] = byte(u(initial[175]) - u(initial[52]))
	bias1 := out[(initial[44]&0x3F)+0x40]
	st[100] = initial[100] + 0xFD
	out[67] = out[initial[17]&0x3F] + src[67]
	t101 := ((src[96] & 0x8C) ^ 0x43) ^ (fixed[initial[57]&0x3F] & 0x73)
	st[101] = byte(u(initial[101]) - (u(t101) / 3))
	state249 := fixed[initial[217]&0x3F]
	t249 := ((initial[7] >> 1) | ((state249 & 0x36) ^ 6)) |
		(((src[79] & state249) & 0xC9) ^ (src[79] & 0x77))
	st[249] = byte(u(initial[249]) - u(t249))
	st[30] = initial[30] ^ 0x58
	st[215] = cube((out[initial[241]&0x3F] & 0xC8) | (src[64] & 0x37))
	cubedBits := cube(((initial[21] ^ 0x73) & (initial[109] ^ 0x73)) ^ 0x73)
	out[127] = out[byte(-int(cubedBits))&0x3F]
	table62 := out[initial[13]&0x3F]
	cube146 := cube(initial[146])
	out[62] = shiftXor(table62&0x2C, u(cube146))
	table11Shift := out[(initial[220]&0x3F)+0x40]
	majorityBits := maj(src[74], initial[131], src[81])
	out[11] = src[11] + shiftXorInv(majorityBits, u(table11Shift))
	state67Shift := out[(initial[27]&0x3F)+0x40]
	sq67 := u(state67Shift) * u(state67Shift)
	t67 := (u(initial[10]>>1) << ((-sq67) & 7)) ^ (u(initial[10]>>1) >> (sq67 & 5))
	st[67] = byte(u(initial[67]) - u(byte(t67)))
	st[195] = initial[195] + ((fixed[initial[136]&0x3F] & 0xAC) ^ 0x16)
	bias4 := out[initial[182]&0x3F]
	table104Left := out[initial[196]&0x3F]
	table104Right := out[(initial[21]&0x3F)+0x40]
	out[104] = src[104] + (out[(initial[127]&0x3F)+0x40] - maj(table104Left, table104Right, 0x49))
	out[50] = ((initial[140] & out[(initial[65]&0x3F)+0x40]) & 2) ^ (initial[140] & 0x24)
	st[151] = 0
	out[2] = ((initial[134] & 0x89) | 0x74) / 5
	out[11] = out[11] + (((src[20] / 3) & 0x4D) ^ (((out[initial[39]&0x3F] ^ 0x40) + 0x32) & 0x32))
	st[237] = initial[237] + (fixed[initial[201]&0x3F] ^ 0xB8)
	bias0 := out[(initial[120]&0x3F)+0x40]
	out[16] = src[16] + byte(((uint32(initial[208])+0x2B)&uint32(out[8]^0xFF))|(uint32(out[8])&(uint32(out[(bias4+0x0D)&0x3F])>>1)))
	table75 := out[(initial[162]&0x3F)+0x40]
	out[75] = src[75] ^ ((((src[4] ^ 0x7F) & (table75 ^ 0x7F)) ^ 0x7E) >> 1)
	out[37] = (((out[initial[65]&0x3F] + 0x31) & 0xFF) ^ 0x31) ^ (src[37] ^ 0x23)
	out[117] = byte(-int(initial[103])) + src[117]
	st[227] = initial[227] + out[(initial[173]&0x3F)+0x40]*0xFE
	scaledLookup := (fixed[initial[56]&0x3F] ^ 0xA1) / 3
	out[64] = out[((scaledLookup&0x3F)+0x40)] ^ src[64]
	out[31] = byte(u(src[31]) - u(initial[26])*u(initial[26]))
	table39Lookup := out[initial[136]&0x3F]
	table39Bits := maj(src[66], src[59], table39Lookup)
	out[39] = ((src[55] >> 1) & table39Bits) | ((src[55] >> 1) & 0x3D) | (table39Bits & 0xBD)
	shiftedBits := (((initial[92] ^ 0x8A) & (src[103] ^ 0xFF)) ^ 0x8A)
	out[76] = byte(u(src[76]) - u(shiftXor(shiftedBits, u(initial[155]/5))))
	out[26] = src[26] ^ 0xFD
	out[24] = src[24] + byte(u(src[47])*u(src[47])*0x53+u(src[47])*0x80)
	bias11 := out[initial[116]&0x3F]
	st[96] = out[(initial[85]&0x3F)+0x40]*0xFE + 0xFF
	state39Bits := (initial[39] >> 1) & 0x33
	out[54] = (out[(state39Bits+0x26)&0x3F] & fixed[initial[33]&0x3F]) ^ src[54] ^ (out[(state39Bits+0x26)&0x3F] & 0x47)
	table52Left := out[(initial[239]&0x3F)+0x40]
	bias9 := out[(initial[105]&0x3F)+0x40]
	out[122] = (initial[142] & 0x80) | (mux(src[35], initial[221], src[20]) & 0x7F)
	st[44] = initial[44] ^ byte((u(out[initial[171]&0x3F])/5)+u(initial[24]))
	out[104] = ((initial[137] >> 1) & 0x5F) ^ ((src[10] & 0x20) ^ out[104])
	out[25] = src[25] ^ byte((((u(st[67])&0x4F)|0x20)*3)&0xFF)
	out[51] = 0xB5
	out[100] = src[100] ^ 0xBD
	st[188] = byte(u(src[81])&0xA1) + byte(u(initial[188])+u((out[initial[37]&0x3F]&0x5E)^0x0E))
	table38Lookup := fixed[initial[193]&0x3F]
	out[38] = byte(u(src[38]) - u(maj(initial[61], src[84], table38Lookup^0x47)))
	table52Right := out[initial[159]&0x3F]
	table52Or := initial[148] | table52Left
	out[52] = src[52] ^ (0x20 | ((table52Or | table52Right) & 2) | (table52Right & (((table52Or ^ 0xFF) & 4) | 0x11)))
	state39Bias := (state39Bits + 0x66)
	table28Bits := maj(src[97], initial[116], src[30])
	out[28] = maj(out[2], state39Bias>>1, table28Bits)
	table35Lookup := out[(initial[41]&0x3F)+0x40]
	bias12 := out[(st[188]&0x3F)+0x40]
	table35Bits := maj(initial[247], src[96], table35Lookup)
	shiftedTable := shiftXor(src[111], u(initial[4]))
	out[35] = src[35] + maj(out[62], shiftedTable, table35Bits)
	squareInput := (((src[53] ^ 0x23) & (src[123] ^ 0xFF)) ^ 0x23)
	out[20] = squareInput * squareInput
	out[42] = src[42] + (src[3] + (0xF6 - (src[125] & 0x25)))
	biasBits := maj(src[81], src[73], bias0)
	shiftedConstant := shiftXor(0x37, u(src[3]))
	reduced = fileKeyReductionInput([]byte{
		((src[117] ^ 0x4F) & (biasBits ^ 0x4F)) ^ 0x4F,
		bias1 / 5,
		(initial[125] & 0xC9) ^ ((bias2 + 2) ^ 0xFD),
		cubedBits ^ 0x80,
		bias4 + 0x1A,
		byte(scaledLookup + 0x6F),
		(((src[68] & 0x9F) ^ 0x3E) & byte(u(bias6)*u(bias6))) ^ 0x4B,
		((src[82] ^ 0x2D) & (shiftedConstant ^ 0x2D)) ^ 0x2D,
		state39Bias,
		(((initial[148] | table52Left) & 0xC6) ^ 0x24) ^ (bias9 & 0x20),
		fixed[initial[239]&0x3F] ^ 0x73,
		(((initial[69] & 0x55) | 0x22) * (bias11 ^ 0xFF)) & 0xFF,
		bias12 ^ 0x73,
	})
	return st, out, reduced, nil
}

// DeriveFileKeyDigest derives the 16-byte bound state-file first-stage MD5 digest.
func DeriveFileKeyDigest(hardwareDigest, prefix []byte, bindingWord *uint32) ([]byte, error) {
	prepared, err := prepareFileKeyInput(hardwareDigest, prefix, bindingWord)
	if err != nil {
		return nil, err
	}
	diffused, err := diffuseFileKeyInput(prepared)
	if err != nil {
		return nil, err
	}
	state, tables, reduced, err := mutateFileKeyState(diffused, fileKeyInitialTables)
	if err != nil {
		return nil, err
	}
	if err := foldFileKeyBytes(reduced, tables[:64]); err != nil {
		return nil, err
	}
	if err := foldFileKeyBytes(reduced, tables[64:]); err != nil {
		return nil, err
	}
	if err := foldFileKeyBytes(reduced, state); err != nil {
		return nil, err
	}
	if err := mixFileKeyInput(reduced, 256); err != nil {
		return nil, err
	}
	message, err := assembleFileKeyMD5Message(hardwareDigest, prefix, reduced, bindingWord)
	if err != nil {
		return nil, err
	}
	sum := md5.Sum(message)
	return sum[:], nil
}
