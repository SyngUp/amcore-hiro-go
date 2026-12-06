// Code generated from Hiro provisioning_adjust.py; DO NOT EDIT.

package account

func negU32(x uint32) uint32 {
	return ^x + 1
}

func provCube(v uint32) uint32 {
	v &= 0xFF
	return (v * v * v) & 0xFF
}

func provXorShifts(v, left, right uint32) uint32 {
	return ((v << left) ^ (v >> right)) & 0xFF
}

func provRotl8(v, count uint32) uint32 {
	v &= 0xFF
	c := count & 7
	return ((v << c) | (v >> (8 - c))) & 0xFF
}


func adjustHardwareSeed(state, output, parameters []byte) {
	initial := append([]byte(nil), state...)
	working := adiProvSeedWorkingBase
	var local, fixed [64]byte
	for index := 0; index < 64; index++ {
		local[index] = parameters[64+index] ^ 0x78
		fixed[index] = parameters[index] + 0xe9
	}
	table_26_lookup := uint32(fixed[(uint32(initial[uint32(90)]) & uint32(63))])
	working[uint32(26)] = byte((((((((((uint32(initial[uint32(75)])) * table_26_lookup) >> uint32(1)) & 0xFF) - (((uint32(initial[uint32(75)])) * table_26_lookup) & uint32(242))) + uint32(121)) ^ uint32(121)) & 0xFF) & 0xFF))
	state[uint32(197)] = byte((((uint32(initial[uint32(69)]) + uint32(initial[uint32(197)])) & 0xFF) & 0xFF))
	working[uint32(40)] = byte((((uint32(initial[uint32(231)]) ^ uint32(243)) & 0xFF) & 0xFF))
	state[uint32(239)] = byte((((uint32(initial[uint32(239)]) + uint32(225)) & 0xFF) & 0xFF))
	state_bits := (((uint32(initial[uint32(153)]) & uint32(26)) | (uint32(initial[uint32(194)]) & uint32(228))) & 0xFF)
	local[uint32(23)] = byte((((((((state_bits) >> uint32(1)) - (state_bits & uint32(240))) + uint32(120)) ^ uint32(120)) & 0xFF) & 0xFF))
	local[uint32(6)] = byte((uint32(40) & 0xFF))
	table_5_lookup := uint32(working[(uint32(initial[uint32(153)]) & uint32(63))])
	working[uint32(5)] = byte(((((((uint32(119) + ((table_5_lookup & uint32(24)) ^ uint32(222))) - (((uint32(2) * uint32(119)) + (uint32(254) * ((table_5_lookup & uint32(24)) ^ uint32(34)))) & uint32(242))) + uint32(121)) ^ uint32(121)) & 0xFF) & 0xFF))
	local[uint32(5)] = byte((((uint32(2) * (uint32(fixed[(uint32(initial[uint32(17)]) & uint32(63))]) / uint32(5))) & 0xFF) & 0xFF))
	shifted_constant := (provXorShifts(uint32(119), (uint32(initial[uint32(230)]) & uint32(7)), ((uint32(0) - uint32(initial[uint32(230)])) & uint32(7))) & 0xFF)
	output_mask := ((shifted_constant & uint32(146)) & 0xFF)
	working[uint32(11)] = byte((((shifted_constant & uint32(16)) & 0xFF) & 0xFF))
	table_22_lookup := uint32(local[(uint32(initial[uint32(51)]) & uint32(63))])
	table_22_shift := uint32(working[(uint32(initial[uint32(112)]) & uint32(63))])
	state[uint32(64)] = byte((((uint32(working[(uint32(initial[uint32(103)]) & uint32(63))]) + uint32(initial[uint32(64)])) & 0xFF) & 0xFF))
	state[uint32(11)] = byte(((((uint32(initial[uint32(121)])) >> uint32(1)) & 0xFF) & 0xFF))
	working[uint32(32)] = byte(((((uint32(26) + uint32(75)) ^ uint32(128)) & 0xFF) & 0xFF))
	working[uint32(52)] = byte((((uint32(220) ^ ((((uint32(57) & uint32(173)) ^ uint32(131)) & 0xFF) / uint32(5))) & 0xFF) & 0xFF))
	table_45_lookup := uint32(working[(uint32(initial[uint32(59)]) & uint32(63))])
	shifted_lookup := (provXorShifts(((table_22_lookup & uint32(144)) ^ uint32(42)), ((table_22_shift & uint32(2)) ^ uint32(7)), ((table_22_shift & uint32(2)) ^ uint32(1))) & 0xFF)
	local[uint32(22)] = byte((((shifted_lookup + uint32(98)) & 0xFF) & 0xFF))
	working[uint32(45)] = byte(((((((uint32(253) + ((((((table_45_lookup ^ uint32(121)) & 0xFF)) >> uint32(1)) & uint32(28)) ^ uint32(130))) - (((uint32(2) * uint32(253)) + ((table_45_lookup & uint32(56)) ^ uint32(60))) & uint32(242))) + uint32(121)) ^ uint32(121)) & 0xFF) & 0xFF))
	working[uint32(53)] = byte((uint32(94) & 0xFF))
	local[uint32(12)] = byte((uint32(132) & 0xFF))
	output_8_lookup := uint32(local[(uint32(initial[uint32(75)]) & uint32(63))])
	table_2_left := uint32(fixed[(uint32(initial[uint32(198)]) & uint32(63))])
	table_2_right := uint32(fixed[(uint32(initial[uint32(163)]) & uint32(63))])
	working[uint32(2)] = byte((((uint32(124) + (((uint32(initial[uint32(65)]) & uint32(51)) | ((table_2_right & table_2_left) & uint32(204))) | ((table_2_right | table_2_left) & uint32(200)))) & 0xFF) & 0xFF))
	state[uint32(81)] = byte(((((uint32(2) * uint32(state[uint32(239)])) + uint32(164)) & 0xFF) & 0xFF))
	difference_left := uint32(local[(uint32(initial[uint32(130)]) & uint32(63))])
	difference_right := uint32(working[(uint32(initial[uint32(83)]) & uint32(63))])
	working[uint32(41)] = byte((((uint32(161) ^ ((((uint32(state[uint32(64)]) ^ uint32(255)) & 0xFF)) * (uint32(initial[uint32(151)]) ^ uint32(45)))) & 0xFF) & 0xFF))
	state_192_shift := uint32(working[(uint32(initial[uint32(158)]) & uint32(63))])
	state[uint32(192)] = byte(((((uint32(initial[uint32(192)]) ^ ((uint32(80) << (state_192_shift & uint32(7))) & 0xFF)) ^ ((uint32(80) >> ((uint32(0) - state_192_shift) & uint32(7))) & 0xFF)) & 0xFF) & 0xFF))
	combined_left := uint32(working[(uint32(initial[uint32(191)]) & uint32(63))])
	combined_right := uint32(fixed[(uint32(initial[uint32(175)]) & uint32(63))])
	state[uint32(76)] = byte(((((uint32(198) & uint32(221)) ^ uint32(134)) & 0xFF) & 0xFF))
	working[uint32(49)] = byte((((uint32(128) + uint32(67)) & 0xFF) & 0xFF))
	state[uint32(131)] = byte((((uint32(initial[uint32(131)]) - ((uint32(fixed[(uint32(initial[uint32(160)]) & uint32(63))]) / uint32(3)) & uint32(118))) & 0xFF) & 0xFF))
	state_10_lookup := uint32(local[(uint32(initial[uint32(210)]) & uint32(63))])
	state[uint32(10)] = byte((((uint32(initial[uint32(10)]) - (^(((state_10_lookup & uint32(15)) | (uint32(197) & ((state_10_lookup & uint32(240)) ^ uint32(15))))))) & 0xFF) & 0xFF))
	working[uint32(22)] = byte((((uint32(230) - (((uint32(working[(uint32(initial[uint32(72)]) & uint32(63))]) ^ uint32(221)) & uint32(initial[uint32(139)])) & uint32(167))) & 0xFF) & 0xFF))
	lookup_difference := (((difference_right - difference_left) | uint32(8)) & 0xFF)
	lookup_bias := (((uint32(0) - lookup_difference) - uint32(13)) & 0xFF)
	local[uint32(14)] = byte(((((uint32(local[(uint32(initial[uint32(48)]) & uint32(63))]) - ((uint32(fixed[(lookup_bias & uint32(63))]) & (uint32(working[uint32(11)]) ^ uint32(255))) | (uint32(working[uint32(11)]) & uint32(148)))) + uint32(218)) & 0xFF) & 0xFF))
	combined_lookups := (((combined_left & combined_right) | ((combined_left | combined_right) & uint32(125))) & 0xFF)
	folded_bits := provRotl8(combined_lookups, uint32(1))
	working[uint32(51)] = byte((((folded_bits ^ uint32(193)) & 0xFF) & 0xFF))
	output_9_shift := uint32(local[(uint32(initial[uint32(146)]) & uint32(63))])
	square_lookup := uint32(working[(uint32(initial[uint32(247)]) & uint32(63))])
	working[uint32(32)] = byte((((uint32(working[uint32(32)]) ^ ((((uint32(225) & uint32(226)) ^ uint32(226)) | (uint32(initial[uint32(203)]) & uint32(225))) + uint32(216))) & 0xFF) & 0xFF))
	output_21_lookup := uint32(local[(uint32(initial[uint32(211)]) & uint32(63))])
	state_77_left := uint32(fixed[(uint32(initial[uint32(180)]) & uint32(63))])
	state_77_right := uint32(fixed[(uint32(initial[uint32(194)]) & uint32(63))])
	state_77_bits := ((((uint32(initial[uint32(23)]) ^ uint32(64)) | state_77_left) & uint32(185)) & 0xFF)
	state[uint32(77)] = byte(((((((uint32(initial[uint32(23)]) & state_77_left) | state_77_bits) & ((state_77_right) * uint32(3))) | (((((uint32(3) * state_77_right) + uint32(128)) | (uint32(initial[uint32(23)]) & state_77_left)) | state_77_bits) & uint32(117))) & 0xFF) & 0xFF))
	working[uint32(57)] = byte(((((lookup_difference + uint32(109)) + uint32(77)) & 0xFF) & 0xFF))
	local[uint32(53)] = byte((uint32(initial[uint32(238)]) & 0xFF))
	local[uint32(41)] = byte(((provCube(((uint32(fixed[(lookup_bias & uint32(63))]) + uint32(128)) & uint32(99))) & 0xFF) & 0xFF))
	working[uint32(29)] = byte((((uint32(156) - uint32(initial[uint32(207)])) & 0xFF) & 0xFF))
	local[uint32(49)] = byte(((((^((((uint32(initial[uint32(115)]) & uint32(117)) | (uint32(fixed[(uint32(initial[uint32(113)]) & uint32(63))]) & uint32(138))) ^ uint32(27)))) ^ uint32(120)) & 0xFF) & 0xFF))
	table_36_lookup := uint32(working[(uint32(initial[uint32(185)]) & uint32(63))])
	table_36_mask := uint32(local[(uint32(initial[uint32(242)]) & uint32(63))])
	working[uint32(36)] = byte(((((uint32(fixed[(table_36_lookup & uint32(63))]) ^ uint32(196)) ^ ((table_36_mask & uint32(67)) | (uint32(57) & (table_36_mask | uint32(67))))) & 0xFF) & 0xFF))
	local[uint32(46)] = byte(((((((uint32(28) & uint32(193)) ^ uint32(193)) | (provXorShifts(uint32(246), ((uint32(0) - uint32(initial[uint32(128)])) & uint32(7)), (uint32(initial[uint32(128)]) & uint32(7))) & uint32(28))) ^ uint32(138)) & 0xFF) & 0xFF))
	local[uint32(48)] = byte((uint32(212) & 0xFF))
	table_10_lookup := uint32(working[(uint32(initial[uint32(166)]) & uint32(63))])
	working[uint32(10)] = byte((((uint32(89) ^ ((uint32(167) & (table_10_lookup ^ uint32(136))) | (((^((uint32(167) ^ uint32(121)))) | (^((table_10_lookup ^ uint32(121))))) & uint32(81)))) & 0xFF) & 0xFF))
	square_input := (((square_lookup & (uint32(local[uint32(6)]) ^ uint32(255))) | (uint32(local[uint32(6)]) & uint32(105))) & 0xFF)
	squared_lookup := (((square_input) * square_input) & 0xFF)
	table_34_lookup := uint32(working[((squared_lookup & uint32(63)) ^ uint32(11))])
	table_34_mask := uint32(working[(uint32(initial[uint32(147)]) & uint32(63))])
	working[uint32(34)] = byte(((((uint32(213) + table_34_lookup) + ((uint32(initial[uint32(53)]) & table_34_mask) | ((uint32(initial[uint32(53)]) | table_34_mask) & uint32(51)))) & 0xFF) & 0xFF))
	state_163_left := uint32(local[(uint32(initial[uint32(116)]) & uint32(63))])
	state_163_right := uint32(local[(uint32(initial[uint32(56)]) & uint32(63))])
	state_163_lookup := uint32(working[(uint32(initial[uint32(143)]) & uint32(63))])
	square_adjustment := ((squared_lookup ^ uint32(203)) & 0xFF)
	state[uint32(163)] = byte((((uint32(initial[uint32(163)]) - ((((state_163_lookup) * uint32(3)) & (uint32(217) ^ uint32(255))) | (uint32(217) & ((state_163_right & (square_adjustment ^ uint32(255))) | (square_adjustment & state_163_left))))) & 0xFF) & 0xFF))
	local[uint32(8)] = byte(((((uint32(140) & uint32(203)) ^ uint32(167)) & 0xFF) & 0xFF))
	table_7_lookup := uint32(fixed[(uint32(state[uint32(76)]) & uint32(63))])
	working[uint32(7)] = byte((((uint32(168) - ((table_7_lookup & uint32(24)) | (uint32(working[uint32(51)]) & (table_7_lookup | uint32(24))))) & 0xFF) & 0xFF))
	working[uint32(2)] = byte(((((((((((((lookup_bias | uint32(195)) & 0xFF)) * uint32(205)) & uint32(64512)) >> uint32(10)) & 0xFF) ^ uint32(57)) + uint32(64)) ^ uint32(121)) & 0xFF) & 0xFF))
	working[uint32(23)] = byte((((uint32(21) + uint32(5)) & 0xFF) & 0xFF))
	output_0_lookup := uint32(fixed[(uint32(initial[uint32(130)]) & uint32(63))])
	table_11_left := uint32(local[(uint32(initial[uint32(32)]) & uint32(63))])
	table_11_right := uint32(fixed[(uint32(state[uint32(10)]) & uint32(63))])
	working[uint32(11)] = byte((((uint32(initial[uint32(237)]) & ((table_11_left & table_11_right) | (((table_11_left ^ uint32(32)) | table_11_right) & uint32(222)))) & 0xFF) & 0xFF))
	state[uint32(32)] = byte((((uint32(initial[uint32(32)]) - (((uint32(initial[uint32(111)]) / uint32(5)) & (folded_bits ^ uint32(62))) | (uint32(working[uint32(51)]) & uint32(25)))) & 0xFF) & 0xFF))
	output_delta := (((uint32(initial[uint32(180)]) & uint32(195)) | uint32(16)) & 0xFF)
	adjustments := []byte{byte((((uint32(0) - (((((output_0_lookup & uint32(136)) | uint32(23)) & 0xFF)) * ((output_0_lookup & uint32(136)) | uint32(23)))) + uint32(231)) & 0xFF)), byte(uint32(120)), byte(uint32(221)), byte(uint32(111)), byte(uint32(121)), byte(uint32(178)), byte((((uint32(0) - lookup_difference) + uint32(179)) & 0xFF)), byte(uint32(136)), byte((((output_mask - ((((output_8_lookup + uint32(207)) & output_delta) | (((output_8_lookup ^ uint32(64)) + uint32(15)) & uint32(45))) | (output_delta & uint32(45)))) + uint32(29)) & 0xFF)), byte(provXorShifts(uint32(fixed[(uint32(initial[uint32(127)]) & uint32(63))]), ((output_9_shift + uint32(182)) & uint32(7)), (((output_9_shift ^ uint32(255)) + uint32(83)) & uint32(7)))), byte(uint32(167)), byte(square_adjustment), byte(uint32(63)), byte(uint32(65)), byte(uint32(185)), byte(uint32(6)), byte(uint32(224)), byte(uint32(187)), byte(uint32(working[uint32(51)])), byte(uint32(177)), byte(uint32(99)), byte((((((output_21_lookup ^ uint32(24)) | uint32(158)) + uint32(fixed[(uint32(initial[uint32(187)]) & uint32(63))])) + uint32(42)) & 0xFF)), byte(uint32(195)), byte(uint32(59)), byte(uint32(125)), byte(((shifted_lookup + uint32(98)) & 0xFF)), byte(uint32(195)), byte(uint32(211)), byte(uint32(165)), byte(uint32(147)), byte(uint32(148)), byte(uint32(222))}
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
		local[index] = parameters[64+index] ^ 0x7d
		fixed[index] = parameters[index] + 0xba
	}
	working[uint32(26)] = byte((((uint32(initial[uint32(54)]) ^ uint32(115)) & 0xFF) & 0xFF))
	working[uint32(40)] = byte((uint32(250) & 0xFF))
	local[uint32(25)] = byte((uint32(75) & 0xFF))
	local[uint32(47)] = byte(((((((uint32(local[(uint32(initial[uint32(144)]) & uint32(63))]) & uint32(238)) ^ uint32(254)) + uint32(21)) ^ uint32(202)) & 0xFF) & 0xFF))
	local[uint32(58)] = byte(((((uint32(0) - uint32(initial[uint32(97)])) + uint32(232)) & 0xFF) & 0xFF))
	state[uint32(227)] = byte((uint32(initial[uint32(63)]) & 0xFF))
	local[uint32(26)] = byte((((((((uint32(0) - (((uint32(237) ^ uint32(255)) & uint32(201)) | (uint32(237) & (uint32(initial[uint32(148)]) + uint32(107))))) + uint32(49)) ^ uint32(125)) + uint32(128)) ^ uint32(125)) & 0xFF) & 0xFF))
	state[uint32(34)] = byte(((((uint32(working[(uint32(initial[uint32(28)]) & uint32(63))]) + uint32(initial[uint32(34)])) + uint32(75)) & 0xFF) & 0xFF))
	local[uint32(8)] = byte(((((^((uint32(fixed[(uint32(initial[uint32(41)]) & uint32(63))]) | uint32(237)))) | (((uint32(142) * uint32(253)) + uint32(186)) & uint32(236))) & 0xFF) & 0xFF))
	rotation_source := uint32(fixed[(uint32(initial[uint32(191)]) & uint32(63))])
	table_2_left := uint32(working[(uint32(initial[uint32(103)]) & uint32(63))])
	table_2_right := uint32(working[(uint32(initial[uint32(24)]) & uint32(63))])
	working[uint32(2)] = byte((((((((uint32(initial[uint32(80)])) * table_2_left) & ((table_2_right) * uint32(154))) | (((table_2_right) * uint32(154)) & uint32(118))) | (((uint32(initial[uint32(80)])) * table_2_left) & uint32(118))) & 0xFF) & 0xFF))
	state[uint32(199)] = byte((((uint32(initial[uint32(199)]) - ((uint32(initial[uint32(178)]) & uint32(165)) | (((uint32(initial[uint32(114)])) * uint32(3)) & uint32(90)))) & 0xFF) & 0xFF))
	working[uint32(38)] = byte((((uint32(65) + uint32(fixed[(uint32(initial[uint32(29)]) & uint32(63))])) & 0xFF) & 0xFF))
	state[uint32(95)] = byte((((uint32(initial[uint32(95)]) - uint32(local[(uint32(initial[uint32(5)]) & uint32(63))])) & 0xFF) & 0xFF))
	working[uint32(15)] = byte(((((uint32(235) + (uint32(2) * uint32(working[(uint32(initial[uint32(52)]) & uint32(63))]))) - provCube(uint32(initial[uint32(54)]))) & 0xFF) & 0xFF))
	working[uint32(10)] = byte(((((uint32(initial[uint32(148)]) + uint32(77)) ^ uint32(128)) & 0xFF) & 0xFF))
	working[uint32(50)] = byte((uint32(66) & 0xFF))
	table_11_lookup := uint32(working[(uint32(initial[uint32(184)]) & uint32(63))])
	table_11_shift := uint32(working[(uint32(initial[uint32(65)]) & uint32(63))])
	local[uint32(14)] = byte(((((((((uint32(local[uint32(58)]) & uint32(109)) ^ uint32(146)) & 0xFF)) * ((uint32(local[uint32(58)]) & uint32(109)) ^ uint32(146))) + uint32(38)) & 0xFF) & 0xFF))
	local[uint32(28)] = byte((((((uint32(initial[uint32(158)]) & uint32(local[(uint32(initial[uint32(37)]) & uint32(63))])) - uint32(initial[uint32(51)])) ^ uint32(173)) & 0xFF) & 0xFF))
	local[uint32(11)] = byte((provXorShifts((table_11_lookup & uint32(129)), ((table_11_shift & uint32(4)) ^ uint32(5)), ((table_11_shift & uint32(4)) ^ uint32(3))) & 0xFF))
	output_2_shift := uint32(working[(uint32(initial[uint32(109)]) & uint32(63))])
	majority_left := uint32(fixed[(uint32(initial[uint32(245)]) & uint32(63))])
	majority_right := uint32(fixed[(uint32(initial[uint32(45)]) & uint32(63))])
	local[uint32(62)] = byte(((((((uint32(initial[uint32(69)]) + uint32(128)) & uint32(16)) | (((uint32(initial[uint32(112)])) * uint32(2)) & uint32(108))) ^ uint32(107)) & 0xFF) & 0xFF))
	state_24_mask := uint32(local[(uint32(initial[uint32(24)]) & uint32(63))])
	lookup_bias := ((((uint32(0) - ((rotation_source) >> uint32(1))) + (rotation_source & uint32(54))) + uint32(100)) & 0xFF)
	rotated_bits := ((((uint32(initial[uint32(162)]) & provRotl8(rotation_source, uint32(7))) | ((uint32(initial[uint32(162)]) | lookup_bias) & uint32(24))) ^ uint32(99)) & 0xFF)
	state_24_lookup := uint32(fixed[(rotated_bits & uint32(63))])
	working[uint32(42)] = byte((uint32(150) & 0xFF))
	state[uint32(24)] = byte((((((state_24_lookup | uint32(205)) ^ ((state_24_mask ^ uint32(125)) & uint32(71))) ^ uint32(229)) & 0xFF) & 0xFF))
	state_95_bits := ((((uint32(initial[uint32(95)]) & uint32(22)) ^ uint32(49)) + uint32(99)) & 0xFF)
	working[uint32(3)] = byte(((((state_95_bits & uint32(138)) ^ uint32(100)) & 0xFF) & 0xFF))
	combined_left := uint32(local[(uint32(initial[uint32(74)]) & uint32(63))])
	cubed_bits := provCube(((state_95_bits | (uint32(initial[uint32(200)]) + uint32(128))) & 0xFF))
	combined_right := uint32(local[(((uint32(0) - cubed_bits) + uint32(22)) & uint32(63))])
	local[uint32(40)] = byte((((provCube((((uint32(initial[uint32(245)]) & uint32(24)) ^ uint32(99)) & 0xFF)) + uint32(174)) & 0xFF) & 0xFF))
	state[uint32(174)] = byte((((((uint32(0) - uint32(fixed[(uint32(working[(uint32(initial[uint32(92)]) & uint32(63))]) & uint32(63))])) - uint32(fixed[(uint32(initial[uint32(6)]) & uint32(63))])) + uint32(initial[uint32(174)])) & 0xFF) & 0xFF))
	state_103_lookup := uint32(working[(uint32(initial[uint32(59)]) & uint32(63))])
	majority_bits := (((majority_right & majority_left) | ((majority_right | majority_left) & state_95_bits)) & 0xFF)
	table_bits := ((((majority_bits & uint32(153)) | (uint32(local[uint32(26)]) & ((majority_bits ^ uint32(25)) | uint32(153)))) ^ uint32(190)) & 0xFF)
	selected_bits := (((state_103_lookup & uint32(44)) | (table_bits & ((state_103_lookup & uint32(211)) ^ uint32(44)))) & 0xFF)
	shift_source := ((uint32(initial[uint32(21)]) | uint32(fixed[(uint32(state[uint32(34)]) & uint32(63))])) & 0xFF)
	state[uint32(103)] = byte((((uint32(initial[uint32(103)]) ^ provXorShifts(selected_bits, (shift_source & uint32(7)), ((uint32(0) - shift_source) & uint32(7)))) & 0xFF) & 0xFF))
	working[uint32(60)] = byte((((uint32(151) + uint32(4)) & 0xFF) & 0xFF))
	state_23_bits := (((uint32(initial[uint32(45)]) & uint32(244)) | ((uint32(fixed[(uint32(initial[uint32(173)]) & uint32(63))]) / uint32(3)) & uint32(9))) & 0xFF)
	state[uint32(23)] = byte((((state_23_bits ^ uint32(2)) & 0xFF) & 0xFF))
	shifted_lookup := (provXorShifts(uint32(fixed[(((uint32(253) ^ uint32(127)) + uint32(198)) & uint32(63))]), ((uint32(0) - uint32(initial[uint32(120)])) & uint32(7)), (uint32(initial[uint32(120)]) & uint32(7))) & 0xFF)
	scaled_bits := ((((uint32(3) * rotated_bits) & uint32(61)) + rotated_bits) & 0xFF)
	state[uint32(235)] = byte((((uint32(initial[uint32(235)]) ^ ((shifted_lookup & scaled_bits) | ((shifted_lookup | scaled_bits) & uint32(222)))) & 0xFF) & 0xFF))
	working[uint32(15)] = byte((((uint32(working[uint32(15)]) + uint32(50)) & 0xFF) & 0xFF))
	working[uint32(53)] = byte((((uint32(19) ^ ((((uint32(225) & uint32(188)) ^ uint32(188)) & (uint32(working[uint32(38)]) ^ uint32(255))) | (((uint32(0) - cubed_bits) + uint32(150)) & uint32(working[uint32(38)])))) & 0xFF) & 0xFF))
	state[uint32(126)] = byte((((uint32(initial[uint32(126)]) ^ ((((uint32(local[(uint32(initial[uint32(74)]) & uint32(63))]) + uint32(59)) & 0xFF)) * uint32(3))) & 0xFF) & 0xFF))
	state[uint32(224)] = byte((uint32(238) & 0xFF))
	state[uint32(253)] = byte((uint32(initial[uint32(146)]) & 0xFF))
	table_36_left := uint32(local[(uint32(state[uint32(235)]) & uint32(63))])
	table_36_right := uint32(working[(uint32(initial[uint32(111)]) & uint32(63))])
	state[uint32(10)] = byte((((uint32(initial[uint32(10)]) + uint32(125)) & 0xFF) & 0xFF))
	working[uint32(36)] = byte((((((((uint32(initial[uint32(99)])) * uint32(2)) ^ (((table_36_right ^ uint32(90)) & uint32(240)) | ((table_36_left ^ uint32(125)) & uint32(15)))) ^ uint32(225)) ^ uint32(93)) & 0xFF) & 0xFF))
	output_30_left := uint32(working[(uint32(initial[uint32(9)]) & uint32(63))])
	output_30_right := uint32(local[(uint32(initial[uint32(168)]) & uint32(63))])
	combined_lookups := ((((combined_right ^ uint32(1)) & (combined_left ^ uint32(1))) | (uint32(44) & ((combined_right ^ uint32(1)) | (combined_left ^ uint32(1))))) & 0xFF)
	lookup_index := (((((combined_lookups) >> uint32(1)) - (combined_lookups & uint32(12))) + uint32(6)) & 0xFF)
	working[uint32(13)] = byte((uint32(10) & 0xFF))
	table_2_mask := uint32(local[(uint32(initial[uint32(53)]) & uint32(63))])
	table_2_bits := ((uint32(fixed[(uint32(initial[uint32(105)]) & uint32(63))]) | uint32(72)) & 0xFF)
	working[uint32(2)] = byte(((((table_2_bits & (table_2_mask ^ uint32(255))) | ((table_2_bits | (table_2_mask ^ uint32(255))) & uint32(232))) & 0xFF) & 0xFF))
	product := (((uint32(local[(uint32(initial[uint32(22)]) & uint32(63))])) * uint32(fixed[(uint32(initial[uint32(165)]) & uint32(63))])) & 0xFF)
	working[uint32(55)] = byte(((((product) * product) & 0xFF) & 0xFF))
	output_7_lookup := uint32(fixed[(uint32(working[(uint32(initial[uint32(62)]) & uint32(63))]) & uint32(63))])
	state[uint32(252)] = byte((((uint32(initial[uint32(252)]) ^ uint32(92)) & 0xFF) & 0xFF))
	working[uint32(51)] = byte((((uint32(250) + (uint32(initial[uint32(210)]) | (uint32(local[uint32(58)]) + uint32(local[((output_7_lookup / uint32(5)) ^ uint32(52))])))) & 0xFF) & 0xFF))
	state[uint32(33)] = byte((((uint32(initial[uint32(33)]) - ((((uint32(working[(uint32(initial[uint32(249)]) & uint32(63))])) * uint32(161)) >> uint32(1)) & 0xFF)) & 0xFF) & 0xFF))
	local[uint32(27)] = byte((((((uint32(initial[uint32(217)])) * uint32(initial[uint32(217)])) + uint32(220)) & 0xFF) & 0xFF))
	state[uint32(172)] = byte(((((uint32(initial[uint32(172)]) ^ (uint32(initial[uint32(40)]) & uint32(81))) ^ uint32(213)) & 0xFF) & 0xFF))
	working[uint32(56)] = byte(((((uint32(initial[uint32(106)]) & (lookup_index ^ uint32(24))) | ((lookup_index ^ uint32(167)) & ((uint32(initial[uint32(22)]) & uint32(36)) ^ uint32(139)))) & 0xFF) & 0xFF))
	table_32_lookup := uint32(fixed[(uint32(initial[uint32(181)]) & uint32(63))])
	working[uint32(32)] = byte((((uint32(232) + (((((uint32(local[(uint32(initial[uint32(130)]) & uint32(63))]) ^ uint32(125)) & uint32(50)) | (uint32(fixed[(uint32(initial[uint32(213)]) & uint32(63))]) & uint32(205))) ^ uint32(48)) & ((table_32_lookup & uint32(local[uint32(8)])) | (uint32(186) & (table_32_lookup | uint32(local[uint32(8)])))))) & 0xFF) & 0xFF))
	output_18_left := uint32(working[(uint32(initial[uint32(165)]) & uint32(63))])
	local[uint32(1)] = byte((((uint32(local[(uint32(initial[uint32(35)]) & uint32(63))]) ^ uint32(60)) & 0xFF) & 0xFF))
	output_18_right := uint32(local[(uint32(initial[uint32(85)]) & uint32(63))])
	adjustments := []byte{byte(((lookup_index ^ uint32(231)) & 0xFF)), byte(uint32(70)), byte(provXorShifts((((uint32(fixed[(uint32(initial[uint32(254)]) & uint32(63))])) * uint32(3)) & 0xFF), (output_2_shift & uint32(7)), ((uint32(0) - output_2_shift) & uint32(7)))), byte(uint32(250)), byte(uint32(15)), byte(uint32(44)), byte(uint32(12)), byte((((output_7_lookup / uint32(5)) ^ uint32(116)) & 0xFF)), byte(uint32(38)), byte(((uint32(fixed[(uint32(initial[uint32(136)]) & uint32(63))]) + uint32(37)) & 0xFF)), byte(uint32(188)), byte(uint32(107)), byte(uint32(72)), byte(state_95_bits), byte(uint32(72)), byte(uint32(161)), byte(uint32(208)), byte(scaled_bits), byte((((((output_18_right ^ uint32(125)) & uint32(94)) | (((((output_18_left ^ uint32(90)) & 0xFF)) * uint32(2)) & uint32(160))) ^ uint32(252)) & 0xFF)), byte(uint32(58)), byte(table_bits), byte(uint32(123)), byte(uint32(107)), byte((((uint32(0) - cubed_bits) + uint32(150)) & 0xFF)), byte(uint32(238)), byte(uint32(66)), byte(uint32(119)), byte(uint32(initial[uint32(105)])), byte(uint32(250)), byte(uint32(2)), byte(((((output_30_left & output_30_right) | (((output_30_left ^ uint32(8)) | (output_30_right ^ uint32(9))) & uint32(118))) & uint32(214)) & 0xFF)), byte(uint32(103))}
	for index, adj := range adjustments {
		slot := index % len(output)
		output[slot] += adj
	}
	for index := 0; index < 64; index++ {
		slot := index % len(output)
		output[slot] ^= working[index] ^ local[index]
	}
}
