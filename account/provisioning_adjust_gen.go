// Code generated from Hiro provisioning_adjust.py; DO NOT EDIT.

package account

func provCube(v uint32) uint32 {
	v &= 0xFF
	return (v * v * v) & 0xFF
}

func provMaj(a, b, c uint32) uint32 {
	return (a & b) | (c & (a | b))
}

func provMux(s, t, f uint32) uint32 {
	return (s & t) | ((s ^ 0xFF) & f)
}

func provRotl8(v, count uint32) uint32 {
	v &= 0xFF
	count &= 7
	return ((v << count) | (v >> (8 - count))) & 0xFF
}

func provShiftXor(v, r uint32) uint32 {
	v &= 0xFF
	r &= 7
	return ((v << r) & 0xFF) ^ (v >> ((8 - r) & 7))
}

func provShiftXorInv(v, r uint32) uint32 {
	v &= 0xFF
	r &= 7
	return ((v << ((8 - r) & 7)) & 0xFF) ^ (v >> r)
}

func adjustHardwareSeed(state, output, parameters []byte) {
	initial := append([]byte(nil), state...)
	working := adiProvSeedWorkingBase
	var local, fixed [64]byte
	for index := 0; index < 64; index++ {
		local[index] = parameters[64+index] ^ 0x78
		fixed[index] = byte(parameters[index] + 0xE9)
	}
	u := func(v byte) uint32 { return uint32(v) }
	table26 := u(fixed[initial[90]&0x3F])
	working[26] = byte(((u(initial[75]) * table26) >> 1) & 0xFF)
	state[197] = initial[69] + initial[197]
	working[40] = initial[231] ^ 0xF3
	state[239] = initial[239] + 0xE1
	stateBits := (initial[153] & 0x1A) | (initial[194] & 0xE4)
	local[23] = stateBits >> 1
	local[6] = 0x28
	table5 := u(working[initial[153]&0x3F])
	working[5] = byte((0x55 - (table5 & 0x18)) & 0xFF)
	local[5] = byte(((u(fixed[initial[17]&0x3F]) / 5) * 2) & 0xFF)
	shiftedConstant := provShiftXor(0x77, u(initial[230]))
	working[11] = byte(shiftedConstant & 0x10)
	table22Shift := u(working[initial[112]&0x3F])
	state[64] = working[initial[103]&0x3F] + initial[64]
	state[11] = initial[121] >> 1
	working[32] = 0xE5
	working[52] = 0xFE
	table45 := u(working[initial[59]&0x3F])
	shiftedLookup := ((((u(local[initial[51]&0x3F]) & 0x90) | 0x2A) >> ((table22Shift & 2) | 1)) ^
		((table22Shift << 5) & 0x40))
	local[22] = byte((shiftedLookup + 0x62) & 0xFF)
	working[45] = byte((0x9B - ((table45 >> 1) & 0x1C)) & 0xFF)
	working[53] = 0x5E
	local[12] = 0x84
	output8 := u(local[initial[75]&0x3F])
	table2Left := u(fixed[initial[198]&0x3F])
	table2Right := u(fixed[initial[163]&0x3F])
	working[2] = byte(((((table2Left | table2Right) & 0xC8) |
		((table2Left & table2Right) & 0x04) | (u(initial[65]) & 0x33)) + 0x7C) & 0xFF)
	state[81] = byte(((u(state[239]) * 2) + 0xA4) & 0xFF)
	differenceRight := u(working[initial[83]&0x3F])
	working[41] = byte(((((u(state[64]) ^ 0xFF) * u(initial[151]^0x2D)) & 0xFF) ^ 0xA1) & 0xFF)
	state192Shift := u(working[initial[158]&0x3F])
	state[192] = initial[192] ^ byte(provShiftXor(0x50, state192Shift))
	combinedLeft := u(working[initial[191]&0x3F])
	combinedRight := u(fixed[initial[175]&0x3F])
	state[76] = 0x42
	working[49] = 0xC3
	state[131] = byte((u(initial[131]) + (-((u(fixed[initial[160]&0x3F]) / 3) & 0x76))) & 0xFF)
	state10 := u(local[initial[210]&0x3F])
	state[10] = byte((u(initial[10]) + ((state10 & 0xCA) + 6)) & 0xFF)
	w22 := ((u(working[initial[72]&0x3F]) & u(initial[139])) & 0xA7) ^ (u(initial[139]) & 0x85)
	working[22] = byte((0xE6 - w22) & 0xFF)
	lookupDifference := (((-u(local[initial[130]&0x3F]) + differenceRight) & 0xFF) | 8)
	lookupBias := (0xF3 - lookupDifference) & 0xFF
	l14 := 0xDA - (((u(fixed[lookupBias&0x3F]) ^ 0x94) & (u(working[11]) ^ 0xFF)) ^ 0x94)
	local[14] = byte((u(local[initial[48]&0x3F]) + l14) & 0xFF)
	combinedLookups := (((combinedLeft ^ 0x7D) & (combinedRight ^ 0x7D)) ^ 0x7D)
	foldedBits := provRotl8(combinedLookups, 1)
	working[51] = byte(foldedBits ^ 0xC1)
	output9Shift := u(local[initial[146]&0x3F])
	squareLookup := u(working[initial[247]&0x3F])
	working[32] = byte(u(working[32]) ^ (((u(initial[203]) & 0xE1) + 0xDA) & 0xFF))
	output21 := u(local[initial[211]&0x3F])
	state77Left := u(fixed[initial[180]&0x3F])
	state77Right := u(fixed[initial[194]&0x3F])
	state77Bits := (u(initial[23]) | state77Left) & 0xB9
	state[77] = byte(provMaj((u(initial[23])&state77Left)|state77Bits, (state77Right*3)&0xFF, 0x75))
	working[57] = byte((lookupDifference + 0xBA) & 0xFF)
	local[53] = initial[238]
	local[41] = byte(provCube(u(fixed[lookupBias&0x3F]) & 0x63))
	working[29] = byte((0x9C - u(initial[207])) & 0xFF)
	local[49] = byte(((u(initial[115]) & 0x75) ^ 0x9C) ^ (u(fixed[initial[113]&0x3F]) & 0x8A))
	table36Mask := u(local[initial[242]&0x3F])
	working[36] = byte((u(fixed[working[initial[185]&0x3F]&0x3F]) ^ 0xC5) ^ (table36Mask & 0x7A))
	local[46] = byte((((provShiftXorInv(0xF6, u(initial[128]))) & 0x1C) ^ 0x4B) & 0xFF)
	local[48] = 0xD4
	table10 := u(working[initial[166]&0x3F])
	working[10] = byte((table10 & 0xF6) ^ 0xD8)
	squareInput := (((u(local[6]) ^ 0xFF) & (squareLookup ^ 0x69)) ^ 0x69)
	squaredLookup := (squareInput * squareInput) & 0xFF
	table34Mask := u(working[initial[147]&0x3F])
	working[34] = byte((u(working[(squaredLookup&0x3F)^0x0B]) +
		((((u(initial[53]) ^ 0x33) & (table34Mask ^ 0x33)) ^ 0x33) + 0xD5)) & 0xFF)
	state163Right := u(local[initial[56]&0x3F])
	squareAdjustment := squaredLookup ^ 0xCB
	state[163] = byte((u(initial[163]) - (((u(working[initial[143]&0x3F]) * 3) & 0x26) |
		(provMux(squareAdjustment, u(local[initial[116]&0x3F]), state163Right) & 0xD9))) & 0xFF)
	local[8] = 0x2F
	table7 := u(fixed[state[76]&0x3F])
	working[7] = byte((0xA8 - provMaj(u(working[51]), table7, 0x18)) & 0xFF)
	working[2] = byte(((lookupBias | 0xC3) / 5) & 0xFF)
	working[23] = 0x1A
	output0 := u(fixed[initial[130]&0x3F])
	table11Left := u(local[initial[32]&0x3F])
	table11Right := u(fixed[state[10]&0x3F])
	working[11] = initial[237] & byte(provMaj(table11Left, table11Right, 0xDE))
	state[32] = byte((u(initial[32]) + (-(((u(initial[111]) / 5) & (foldedBits ^ 0x3E)) |
		(u(working[51]) & 0x19)))) & 0xFF)
	outputDelta := (u(initial[180]) & 0xC3) | 0x10
	adjustments := []byte{
		byte((0xE7 - (((output0 & 0x88) | 0x17) * ((output0 & 0x88) | 0x17))) & 0xFF),
		0x78, 0xDD, 0x6F, 0x79, 0xB2,
		byte((0xB3 - lookupDifference) & 0xFF),
		0x88,
		byte(((shiftedConstant & 0x92) + (0x1D - provMaj((output8+0xCF)&0xFF, outputDelta, 0x2D))) & 0xFF),
		byte(provShiftXor(u(fixed[initial[127]&0x3F]), output9Shift+6)),
		0xA7, byte(squareAdjustment), 0x3F, 0x41, 0xB9, 6, 0xE0, 0xBB, working[51], 0xB1, 0x63,
		byte((u(fixed[initial[187]&0x3F]) + ((output21 & 0x61) + 0xC8)) & 0xFF),
		0xC3, 0x3B, 0x7D,
		byte((shiftedLookup + 0x62) & 0xFF),
		0xC3, 0xD3, 0xA5, 0x93, 0x94, 0xDE,
	}
	for index, adj := range adjustments {
		slot := index % len(output)
		output[slot] += adj
	}
	for index := 0; index < 64; index++ {
		slot := index % len(output)
		output[slot] ^= working[index] ^ local[index]
	}
}

func adjustHardwareMixer(state, output, parameters []byte) {
	initial := append([]byte(nil), state...)
	working := adiProvMixerWorkingBase
	var local, fixed [64]byte
	for index := 0; index < 64; index++ {
		local[index] = parameters[64+index] ^ 0x7D
		fixed[index] = byte(parameters[index] + 0xBA)
	}
	u := func(v byte) uint32 { return uint32(v) }
	working[26] = initial[54] ^ 0x73
	working[40] = 0xFA
	local[25] = 0x4B
	local[47] = byte((((0x13 - (u(local[initial[144]&0x3F]) & 0xEE)) & 0xFF) ^ 0xCA) & 0xFF)
	local[58] = byte((0xE8 - u(initial[97])) & 0xFF)
	state[227] = initial[63]
	local[26] = byte((0xB1 - ((u(initial[148]) + 0x6B) & 0xED)) & 0xFF)
	state[34] = byte((u(working[initial[28]&0x3F]) + (u(initial[34]) + 0x4B)) & 0xFF)
	local[8] = (fixed[initial[41]&0x3F] & 0x12) ^ 0x12
	rotationSource := u(fixed[initial[191]&0x3F])
	table2Left := u(working[initial[103]&0x3F])
	table2Right := u(working[initial[24]&0x3F])
	working[2] = byte(provMaj((u(initial[80])*table2Left)&0xFF, (table2Right*0x9A)&0xFF, 0x76))
	state[199] = byte((u(initial[199]) + (-(u(initial[178]) & 0xA5) +
		(-((u(initial[114]) * 3) & 0x5A)))) & 0xFF)
	working[38] = byte((u(fixed[initial[29]&0x3F]) + 0x41) & 0xFF)
	state[95] = byte((u(initial[95]) - u(local[initial[5]&0x3F])) & 0xFF)
	working[15] = byte((((u(working[initial[52]&0x3F]) * 2) +
		(0xEB - provCube(u(initial[54])))) & 0xFF))
	working[10] = byte((u(initial[148]) + 0xCD) & 0xFF)
	working[50] = 0x42
	table11Lookup := u(working[initial[184]&0x3F])
	table11Shift := u(working[initial[65]&0x3F])
	local[14] = byte(((((u(local[58]) | 0x92) * (u(local[58]) | 0x92)) + 0x26) & 0xFF))
	local[28] = byte((((-u(initial[51]) + (u(initial[158]) & u(local[initial[37]&0x3F]))) & 0xFF) ^ 0xAD) & 0xFF)
	local[11] = byte(((((table11Lookup & 0x81) << ((table11Shift & 4) ^ 5)) & 0xFF) ^
		((table11Lookup & 0x81) >> ((table11Shift & 4) | 3))) & 0xFF)
	output2Shift := u(working[initial[109]&0x3F])
	majorityLeft := u(fixed[initial[245]&0x3F])
	majorityRight := u(fixed[initial[45]&0x3F])
	local[62] = byte(((u(initial[69]) & 0x10) ^ (((u(initial[112]) << 1) & 0x6C) ^ 0x6B)) & 0xFF)
	rotatedBits := (((u(initial[162]) & provRotl8(rotationSource, 7)) |
		((u(initial[162]) | ((rotationSource >> 1) ^ 0x64)) & 0x18)) ^ 0x63) & 0xFF
	working[42] = 0x96
	state[24] = byte(((u(fixed[rotatedBits&0x3F]) & 0x32) ^ 0x6D) ^ (u(local[initial[24]&0x3F]) & 0x47))
	state95Bits := (((u(initial[95]) & 0x16) ^ 0x31) + 0x63) & 0xFF
	working[3] = byte((state95Bits & 0x8A) | 0x64)
	combinedLeft := u(local[initial[74]&0x3F])
	cubedBits := provCube(((u(initial[200]) ^ 0x7F) & (state95Bits ^ 0xFF)) ^ 0xFF)
	combinedRight := u(local[(0x16-cubedBits)&0x3F])
	local[40] = byte((provCube((u(initial[245])&0x18)|0x63) + 0xAE) & 0xFF)
	state[174] = byte(((-u(fixed[working[initial[92]&0x3F]&0x3F])) +
		((-u(fixed[initial[6]&0x3F])) + u(initial[174]))) & 0xFF)
	state103Lookup := u(working[initial[59]&0x3F])
	majorityBits := provMaj(majorityLeft, majorityRight, state95Bits)
	tableBits := (((u(local[26]) ^ 0x99) & (majorityBits ^ 0x99)) ^ 0x27) & 0xFF
	selectedBits := (((state103Lookup ^ 0x2C) & (tableBits ^ 0x2C)) ^ 0x2C) & 0xFF
	shiftSource := u(initial[21]) | u(fixed[state[34]&0x3F])
	state[103] = initial[103] ^ byte(provShiftXor(selectedBits, shiftSource))
	working[60] = 0x9B
	state23Bits := ((u(initial[45]) & 0xF4) ^ ((u(fixed[initial[173]&0x3F]) / 3) & 9)) & 0xFF
	state[23] = byte((state23Bits ^ 2) & 0xFF)
	shiftedLookup := provShiftXorInv(u(fixed[8]), u(initial[120]))
	scaledBits := ((((rotatedBits * 3) & 0x3D) + rotatedBits) & 0xFF)
	state[235] = initial[235] ^ byte(provMaj(scaledBits, shiftedLookup, 0xDE))
	working[15] = byte((u(working[15]) + 0x32) & 0xFF)
	working[53] = byte(((((u(working[38]) & 0x1C) ^ 0x1C) |
		(((0 - cubedBits) + 0x96) & u(working[38]))) ^ 0x13) & 0xFF)
	state[126] = initial[126] ^ byte((((u(local[initial[74]&0x3F]) * 3) + 0xB1) & 0xFF))
	state[224] = 0xEE
	state[253] = initial[146]
	table36Left := u(local[state[235]&0x3F])
	state[10] = byte((u(initial[10]) + 0x7D) & 0xFF)
	working[36] = byte(((u(initial[99]) * 2) & 0xFF) ^
		(((table36Left & 0x0F) ^ 0xE1) ^ (u(working[initial[111]&0x3F]) & 0xF0)))
	output30Left := u(working[initial[9]&0x3F])
	output30Right := u(local[initial[168]&0x3F])
	combinedLookups := (((combinedLeft ^ 0x2D) & (combinedRight ^ 0x2D)) ^ 0x2C)
	lookupIndex := ((combinedLookups >> 1) ^ 6) & 0xFF
	working[13] = 0x0A
	table2Mask := u(local[initial[53]&0x3F])
	table2Bits := (u(fixed[initial[105]&0x3F]) | 0x48) & 0xFF
	working[2] = byte((((table2Bits ^ 0xE8) & (table2Mask ^ 0x17)) ^ 0xE8) & 0xFF)
	product := ((u(local[initial[22]&0x3F]) * u(fixed[initial[165]&0x3F])) & 0xFF)
	working[55] = byte((product * product) & 0xFF)
	output7Lookup := u(fixed[working[initial[62]&0x3F]&0x3F])
	state[252] = initial[252] ^ 0x5C
	working[51] = byte(((u(initial[210]) | (u(local[58]) + u(local[(output7Lookup/5)^0x34]))) + 0xFA) & 0xFF)
	state[33] = byte((u(initial[33]) + (-((u(working[initial[249]&0x3F]) * 0xA1) >> 1))) & 0xFF)
	local[27] = byte(((u(initial[217]) * u(initial[217])) + 0xDC) & 0xFF)
	state[172] = (initial[172] ^ 0xD5) ^ (initial[40] & 0x51)
	working[56] = byte((((((u(initial[106]) & lookupIndex) ^ 0x83) ^
		((u(initial[22]) & lookupIndex) & 0x24)) ^ (u(initial[106]) & 0x18)) ^
		(u(initial[22]) & 0x24)) ^ (lookupIndex & 0x8B))
	table32Lookup := u(fixed[initial[181]&0x3F])
	working[32] = byte(((((u(local[initial[130]&0x3F]) & 0x32) |
		(u(fixed[initial[213]&0x3F]) & 0xCD)) &
		(((u(local[8]) ^ 0xBA) & (table32Lookup ^ 0xBA)) ^ 0xBA)) + 0xE8) & 0xFF)
	local[1] = local[initial[35]&0x3F] ^ 0x3C
	adjustments := []byte{
		byte(lookupIndex ^ 0xE7),
		0x46,
		byte(provShiftXor((u(fixed[initial[254]&0x3F])*3)&0xFF, output2Shift)),
		0xFA, 0x0F, 0x2C, 0x0C,
		byte((output7Lookup / 5) ^ 0x74),
		0x26,
		byte((u(fixed[initial[136]&0x3F]) + 0x25) & 0xFF),
		0xBC, 0x6B, 0x48, byte(state95Bits), 0x48, 0xA1, 0xD0, byte(scaledBits),
		byte(((u(working[initial[165]&0x3F]) << 1) & 0xA0) ^
			(u(local[initial[85]&0x3F]) & 0x5E)),
		0x3A, byte(tableBits), 0x7B, 0x6B,
		byte((0x96 - cubedBits) & 0xFF),
		0xEE, 0x42, 0x77, initial[105], 0xFA, 2,
		byte(((output30Left & output30Right) & 0x80) | ((output30Left | output30Right) & 0x56)),
		0x67,
	}
	for index, adj := range adjustments {
		slot := index % len(output)
		output[slot] += adj
	}
	for index := 0; index < 64; index++ {
		slot := index % len(output)
		output[slot] ^= working[index] ^ local[index]
	}
}
