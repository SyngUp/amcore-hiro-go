package account

import (
	"errors"
	"math/bits"
)

const wrapperVStateSize = 328

var (
	wrapperTableWork = [64]byte{
		0xb2, 0xd6, 0xf8, 0x91, 0xe9, 0x22, 0x07, 0xde, 0x5f, 0x21, 0xbc, 0xb5, 0x56, 0x4c, 0x86, 0x14,
		0x51, 0x95, 0x74, 0x98, 0xac, 0x5d, 0x50, 0x72, 0x01, 0x84, 0x24, 0x51, 0x55, 0xdc, 0x12, 0xa3,
		0xc2, 0x57, 0xde, 0x25, 0x7a, 0xf8, 0x91, 0x94, 0x61, 0x89, 0x74, 0x67, 0x93, 0x14, 0x05, 0x82,
		0xd7, 0x94, 0xe0, 0xff, 0xb7, 0x71, 0xd2, 0xab, 0xdf, 0x9a, 0x7c, 0x8b, 0x10, 0x51, 0xf9, 0x72,
	}
	wrapperTableOutput = [64]byte{
		0x3e, 0x7c, 0xb3, 0xaf, 0x22, 0xb6, 0xda, 0xc0, 0x47, 0xc1, 0xde, 0xb6, 0xba, 0x61, 0xae, 0x97,
		0xe4, 0x03, 0x8e, 0xef, 0x8a, 0x57, 0x34, 0xcb, 0xe4, 0x9c, 0x8c, 0x49, 0x06, 0x25, 0x6d, 0xb0,
		0x72, 0xc6, 0xcf, 0xd4, 0xb4, 0xf1, 0xe0, 0x27, 0x14, 0x4a, 0xf0, 0x2c, 0x1f, 0x62, 0x43, 0x0c,
		0x20, 0x0d, 0x29, 0x50, 0x38, 0x68, 0xb7, 0x2c, 0xf0, 0x51, 0x80, 0xe5, 0xf7, 0x2b, 0x44, 0x6f,
	}
	wrapperVTables = [11][64]byte{
		{
			0xb2, 0xd6, 0xf8, 0x91, 0xe9, 0x22, 0x07, 0xde, 0x5f, 0x21, 0xbc, 0xb5, 0x56, 0x4c, 0x86, 0x14,
			0x51, 0x95, 0x74, 0x98, 0xac, 0x5d, 0x50, 0x72, 0x01, 0x84, 0x24, 0x51, 0x55, 0xdc, 0x12, 0xa3,
			0xc2, 0x57, 0xde, 0x25, 0x7a, 0xf8, 0x91, 0x94, 0x61, 0x89, 0x74, 0x67, 0x93, 0x14, 0x05, 0x82,
			0xd7, 0x94, 0xe0, 0xff, 0xb7, 0x71, 0xd2, 0xab, 0xdf, 0x9a, 0x7c, 0x8b, 0x10, 0x51, 0xf9, 0x72,
		},
		{
			0x06, 0x3b, 0xac, 0x20, 0x2a, 0xb7, 0x0d, 0x63, 0x54, 0x3b, 0x62, 0x3d, 0xbb, 0xb5, 0x87, 0xa7,
			0xfc, 0xf6, 0x5d, 0xac, 0xfe, 0xe3, 0xdb, 0x4d, 0xcb, 0x80, 0x40, 0x12, 0x40, 0xd0, 0xba, 0xf1,
			0x23, 0xba, 0x78, 0x9a, 0x53, 0x41, 0x4a, 0xfe, 0x4b, 0x2c, 0x01, 0x33, 0xb4, 0xf6, 0xee, 0xd1,
			0x4c, 0xa2, 0x14, 0x9a, 0xb4, 0x49, 0x95, 0xfe, 0xf8, 0x35, 0x00, 0x24, 0x7a, 0xd0, 0xa3, 0x28,
		},
		{
			0x86, 0x79, 0x8c, 0x1f, 0xd3, 0xb4, 0xcb, 0xdd, 0xb6, 0xcc, 0x6f, 0xad, 0x4e, 0x17, 0x30, 0xbc,
			0x9e, 0xc5, 0x3d, 0x84, 0x90, 0x5c, 0x77, 0xcd, 0x82, 0x83, 0x28, 0x09, 0xfa, 0x06, 0x51, 0x11,
			0x4b, 0x6e, 0xf3, 0x30, 0xf4, 0xd4, 0xfd, 0x32, 0xe5, 0xfd, 0x0f, 0xeb, 0xc1, 0x22, 0x34, 0x2a,
			0x9a, 0x31, 0xa7, 0x25, 0x38, 0x8d, 0xcf, 0x04, 0xbd, 0x36, 0xb0, 0xc4, 0xbc, 0xcf, 0x5d, 0x6a,
		},
		{
			0x69, 0x32, 0x10, 0xcf, 0x65, 0xbc, 0xee, 0x24, 0x68, 0x22, 0xca, 0xd7, 0x88, 0xbb, 0x10, 0x25,
			0x31, 0x4d, 0x73, 0x2e, 0xcb, 0x61, 0x88, 0x8e, 0x85, 0xf0, 0x54, 0xc6, 0xf1, 0xe6, 0xac, 0x38,
			0xdc, 0x3e, 0x4d, 0xcc, 0x81, 0xf8, 0xea, 0xf6, 0xbd, 0xda, 0x4a, 0x73, 0x3b, 0xfc, 0x70, 0xee,
			0x19, 0x1d, 0x44, 0x87, 0x19, 0x8a, 0xe7, 0x21, 0x0b, 0xa0, 0x5f, 0x86, 0xbd, 0xc5, 0xfc, 0x05,
		},
		{
			0x3e, 0x7c, 0xb3, 0xaf, 0x22, 0xb6, 0xda, 0xc0, 0x47, 0xc1, 0xde, 0xb6, 0xba, 0x61, 0xae, 0x97,
			0xe4, 0x03, 0x8e, 0xef, 0x8a, 0x57, 0x34, 0xcb, 0xe4, 0x9c, 0x8c, 0x49, 0x06, 0x25, 0x6d, 0xb0,
			0x72, 0xc6, 0xcf, 0xd4, 0xb4, 0xf1, 0xe0, 0x27, 0x14, 0x4a, 0xf0, 0x2c, 0x1f, 0x62, 0x43, 0x0c,
			0x20, 0x0d, 0x29, 0x50, 0x38, 0x68, 0xb7, 0x2c, 0xf0, 0x51, 0x19, 0xe5, 0xf7, 0x2b, 0x44, 0x6f,
		},
		{
			0xa2, 0xa4, 0x9c, 0x09, 0xdf, 0xf7, 0x77, 0x6b, 0xf0, 0x0d, 0x7f, 0xce, 0xd7, 0xbe, 0x3f, 0x92,
			0xab, 0xf0, 0x90, 0x68, 0xe6, 0x32, 0xa9, 0xd9, 0x33, 0x41, 0x97, 0xab, 0xf9, 0xc2, 0xdf, 0x7b,
			0x55, 0x67, 0xe0, 0xc6, 0xfc, 0xfd, 0x98, 0xe5, 0xd8, 0x6f, 0x55, 0x17, 0x24, 0xce, 0x4b, 0xc3,
			0x81, 0x8b, 0x96, 0x51, 0xfc, 0x36, 0xf6, 0x0c, 0x34, 0x9a, 0x66, 0xf2, 0xf1, 0x08, 0x98, 0xd4,
		},
		{
			0x3e, 0x7c, 0xb3, 0xaf, 0x00, 0xb6, 0xda, 0xc0, 0x09, 0xc1, 0xde, 0x00, 0x00, 0x61, 0xae, 0x00,
			0x00, 0xd6, 0x8e, 0xef, 0x8a, 0x00, 0x34, 0xcb, 0xe4, 0x9c, 0x8c, 0x49, 0x00, 0x25, 0x6d, 0xb0,
			0x72, 0xc6, 0xcf, 0x00, 0xb4, 0xf1, 0xe0, 0x27, 0x00, 0x4a, 0xf0, 0x2c, 0x1f, 0x62, 0x00, 0x0c,
			0x20, 0x0d, 0x29, 0x50, 0x38, 0x68, 0xb7, 0x2c, 0xf0, 0x00, 0x19, 0x00, 0xf7, 0xee, 0x44, 0x6f,
		},
		{
			0x3e, 0x7c, 0xb3, 0xaf, 0x00, 0xb6, 0xda, 0xc0, 0x09, 0xc1, 0xde, 0x00, 0x00, 0x61, 0xae, 0x00,
			0x00, 0xd6, 0x8e, 0xef, 0x8a, 0x00, 0x34, 0xcb, 0xe4, 0x9c, 0x8c, 0x49, 0x00, 0x00, 0x6d, 0xb0,
			0x72, 0xc6, 0xcf, 0x00, 0xb4, 0xf1, 0xe0, 0x27, 0x00, 0xcd, 0xf0, 0x2c, 0x1f, 0x62, 0x00, 0x0c,
			0x20, 0x0d, 0x29, 0x50, 0x38, 0x68, 0xb7, 0x2c, 0xf0, 0x00, 0x19, 0x00, 0xf7, 0xee, 0x44, 0x6f,
		},
		{
			0x3e, 0x7c, 0xb3, 0xaf, 0x00, 0xb6, 0xda, 0xc0, 0x09, 0xc1, 0xde, 0x00, 0x00, 0x61, 0xae, 0x00,
			0x00, 0xd6, 0x8e, 0xef, 0x8a, 0x00, 0x34, 0xcb, 0xe4, 0x9c, 0x8c, 0x49, 0x00, 0x00, 0x6d, 0xb0,
			0x72, 0xc6, 0xcf, 0x00, 0xb4, 0xf1, 0xe0, 0x27, 0x00, 0xcd, 0xf0, 0x2c, 0x1f, 0x62, 0x00, 0x0c,
			0x20, 0x0d, 0x29, 0x50, 0x38, 0x68, 0xb7, 0x2c, 0xf0, 0x00, 0x19, 0x00, 0xf7, 0xee, 0x44, 0x6f,
		},
		{
			0x3e, 0x7c, 0xb3, 0xaf, 0x00, 0x00, 0xda, 0xc0, 0x09, 0xc1, 0xde, 0x00, 0x00, 0x61, 0xae, 0x00,
			0x00, 0xd6, 0x8e, 0xef, 0x8a, 0x00, 0x34, 0xcb, 0xe4, 0x9c, 0x8c, 0x49, 0x00, 0x00, 0x6d, 0xb0,
			0x72, 0xc6, 0xcf, 0x00, 0xb4, 0xf1, 0xe0, 0x27, 0x00, 0xcd, 0xf0, 0x2c, 0x1f, 0x62, 0x00, 0x0c,
			0x20, 0x0d, 0x29, 0x50, 0x38, 0x68, 0xb7, 0x2c, 0xf0, 0x00, 0x19, 0x00, 0xf7, 0xee, 0x44, 0x6f,
		},
		{
			0x3e, 0x7c, 0xb3, 0xaf, 0x22, 0xb6, 0xda, 0xc0, 0x47, 0xc1, 0xde, 0xb6, 0xba, 0x61, 0xae, 0x97,
			0xe4, 0x03, 0x8e, 0xef, 0x8a, 0x57, 0x34, 0xcb, 0xe4, 0x9c, 0x8c, 0x49, 0x06, 0x25, 0x6d, 0xb0,
			0x72, 0xc6, 0xcf, 0xd4, 0xb4, 0xf1, 0xe0, 0x27, 0x14, 0x4a, 0xf0, 0x2c, 0x1f, 0x62, 0x43, 0x0c,
			0x20, 0x0d, 0x29, 0x50, 0x38, 0x68, 0xb7, 0x2c, 0xf0, 0x51, 0x80, 0xe5, 0xf7, 0x2b, 0x44, 0x6f,
		},
	}
	wrapperMixFirstTableBInit = [64]byte{
		0x06, 0x3b, 0xac, 0x20, 0x2a, 0xb7, 0x0d, 0x63, 0x54, 0x3b, 0x62, 0x3d, 0xbb, 0xb5, 0x87, 0xa7,
		0xfc, 0xf6, 0x00, 0xac, 0xfe, 0x00, 0xdb, 0x4d, 0xcb, 0x00, 0x00, 0x12, 0x40, 0xd0, 0xba, 0x00,
		0x23, 0xba, 0x78, 0x9a, 0x53, 0x41, 0x4a, 0xfe, 0x4b, 0x2c, 0x01, 0x33, 0xb4, 0xf6, 0xee, 0xd1,
		0x78, 0xa2, 0x14, 0x9a, 0xb4, 0x00, 0x95, 0xfe, 0xf8, 0x35, 0x00, 0x24, 0x00, 0xd0, 0xa3, 0xae,
	}
	wrapperMixSecondTableAInit = [64]byte{
		0xa2, 0xa4, 0x9c, 0x09, 0xdf, 0xf7, 0x00, 0x6b, 0xb8, 0x0d, 0x7f, 0xce, 0xd7, 0xbe, 0x3f, 0x00,
		0xab, 0xf0, 0x90, 0x68, 0xe6, 0x32, 0xa9, 0xd9, 0x33, 0x41, 0x97, 0xab, 0xf9, 0xc2, 0xdf, 0x7b,
		0x55, 0x67, 0xe0, 0xc6, 0xfc, 0xfd, 0x98, 0xe5, 0xd8, 0x6f, 0x55, 0x17, 0x24, 0xce, 0x4b, 0xc3,
		0x81, 0x00, 0x00, 0x00, 0x00, 0x36, 0xf6, 0x0c, 0x34, 0x9a, 0x66, 0x00, 0xf1, 0x08, 0x98, 0xd4,
	}
	wrapperSeedWorkPrefix = [32]byte{
		0x06, 0x00, 0xba, 0x97, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xef, 0x3b, 0x00, 0x2b, 0x08, 0x00,
		0xa5, 0x67, 0x00, 0x00, 0x00, 0x00, 0xa2, 0x00, 0xf4, 0x00, 0x81, 0x9b, 0x53, 0x00, 0x00, 0x00,
	}
	wrapperSeedOutputPrefix = [20]byte{
		0x00, 0xe0, 0x00, 0x3f, 0xc7, 0x00, 0xd6, 0xb1, 0x00, 0x00,
		0x00, 0x00, 0x98, 0xde, 0xbe, 0x59, 0xc1, 0x08, 0xb9, 0x24,
	}
)

func wrapperRotl8(v byte, s uint) byte {
	return bits.RotateLeft8(v, int(s&7))
}

func wrapperRotl8I64(v, s int64) int64 {
	return int64(bits.RotateLeft8(byte(v), int(s&7)))
}

func wrapperPow2(v int64) int64 {
	return v * v
}

func wrapperPow3(v int64) int64 {
	return v * v * v
}

func wrapperFloorDiv(a, b int64) int64 {
	q := a / b
	if (a^b) < 0 && a%b != 0 {
		q--
	}
	return q
}

func wrapperCond(cond bool, a, b int64) int64 {
	if cond {
		return a
	}
	return b
}

func wrapperM199(a, b int64) int64 {
	s := (b + 2) & 7
	if s == 0 {
		return 97
	}
	u := uint32(a - 78)
	t := int64(((u >> uint(s)) ^ (u << uint(8-s))) & 7)
	if t != 0 {
		return (wrapperRotl8I64(175, -t) + 97) & 255
	}
	return 97
}

func wrapperWorkLength(data []byte) int {
	sumAll := 0
	for _, b := range data {
		sumAll += int(b)
	}
	sum3 := int(data[0]) + int(data[1]) + int(data[2])
	r := (5 - 23*sumAll - sum3) % 121
	if r < 0 {
		r += 121
	}
	return 80 + r
}

func wrapperDiffuseV(stored []byte, first bool) []byte {
	state := make([]byte, len(stored))
	if first {
		for i, v := range stored {
			state[i] = v ^ 0x78
		}
	} else {
		for i, v := range stored {
			state[i] = v + 0xb2
		}
	}
	delays := [3]int{13, 57, 155}
	for step := 0; step < 4*wrapperVStateSize; step++ {
		slot := step % wrapperVStateSize
		var idx [3]int
		for k, delay := range delays {
			if first {
				d := (slot - delay) % wrapperVStateSize
				if d < 0 {
					d += wrapperVStateSize
				}
				idx[k] = d
			} else {
				idx[k] = int(uint32(step-delay) % wrapperVStateSize)
			}
		}
		state[slot] = byte((int(state[slot]^wrapperRotl8(state[idx[0]], 3)) + int(wrapperRotl8(state[idx[1]], 5)) - int(wrapperRotl8(state[idx[2]], 7))) & 0xFF)
	}
	if first {
		for i, v := range state {
			state[i] = v ^ 0x78
		}
	} else {
		for i, v := range state {
			state[i] = v + 0x4e
		}
	}
	return state
}

func wrapperMixFirst(stateIn []byte) ([]byte, []byte, []byte, []byte) {
	state := append([]byte(nil), stateIn...)
	table_a := append([]byte(nil), wrapperTableWork[:]...)
	table_b := append([]byte(nil), wrapperMixFirstTableBInit[:]...)
	seed := make([]byte, 26)
	mix0 := int64(state[int64(41)])
	mix1 := int64(state[int64(44)])
	mix2 := int64(state[int64(58)])
	mix3 := int64(state[int64(81)])
	mix4 := int64(state[int64(92)])
	mix5 := int64(state[int64(103)])
	mix6 := int64(state[int64(105)])
	mix7 := int64(state[int64(106)])
	mix8 := int64(state[int64(109)])
	mix9 := int64(state[int64(119)])
	mix10 := int64(state[int64(147)])
	mix11 := int64(state[int64(149)])
	mix12 := int64(state[int64(160)])
	mix13 := int64(state[int64(171)])
	mix14 := int64(state[int64(176)])
	mix15 := int64(state[int64(180)])
	mix16 := int64(state[int64(223)])
	mix17 := int64(state[int64(247)])
	mix18 := int64(wrapperVTables[int64(0)][(((int64(state[int64(114)])) & (int64(63))) ^ (int64(56)))])
	mix23 := (((((mix4) & (int64(254))) >> uint(int64(1))) ^ (((((int64(253)) * ((mix18) ^ (int64(120)))) + (int64(127))) & (int64(255))) ^ (int64(23)))) ^ (int64(77)))
	T1 := wrapperVTables[int64(1)]
	T1[int64(58)] = byte(mix23)
	mix24 := int64(T1[(((mix17) & (int64(63))) ^ (int64(56)))])
	mix29 := int64(wrapperVTables[int64(2)][(((int64(state[int64(235)])) & (int64(63))) ^ (int64(56)))])
	mix32 := int64(wrapperVTables[int64(2)][(((int64(state[int64(17)])) & (int64(63))) ^ (int64(56)))])
	mix42 := ((((((wrapperFloorDiv(((mix29) ^ (int64(120))), int64(5))) + (int64(232))) & (int64(255))) + ((mix32) & (int64(2)))) + (int64(33))) & (int64(255)))
	mix43 := int64(T1[mix42])
	mix44 := int64(T1[(((int64(state[int64(78)])) & (int64(63))) ^ (int64(56)))])
	mix45 := int64(wrapperVTables[int64(2)][(((((mix7) & (int64(164))) >> uint(int64(2))) | (((mix7) & (int64(32))) >> uint(int64(1)))) ^ (int64(43)))])
	mix59 := ((((((mix43) & ((((mix44) ^ (int64(120))) * ((mix45) ^ (int64(120)))) & (int64(255)))) & (int64(142))) ^ ((mix43) & (int64(140)))) ^ (((((mix44) ^ (int64(120))) * ((mix45) ^ (int64(120)))) & (int64(255))) & (int64(244)))) ^ (int64(26)))
	mix60 := ((((int64(25)) * (wrapperPow3(((mix24) ^ (int64(120)))))) & (int64(255))) ^ (int64(18)))
	T0 := wrapperVTables[int64(0)]
	T0[int64(4)] = byte(int64(173))
	T0[int64(30)] = byte(mix60)
	mix61 := int64(T0[(((mix10) & (int64(63))) ^ (int64(56)))])
	mix62 := int64(wrapperVTables[int64(2)][(((int64(state[int64(138)])) & (int64(63))) ^ (int64(56)))])
	mix66 := ((((mix61) & (int64(66))) ^ (((int64(103)) * ((mix62) ^ (int64(120)))) & (int64(177)))) ^ (int64(64)))
	mix67 := int64(T1[(((mix4) & (int64(63))) ^ (int64(56)))])
	mix71 := ((((int64(206)) >> uint(((mix67) & (int64(7))))) ^ ((int64(206)) << uint(((-(mix67)) & (int64(7)))))) & (int64(255)))
	mix72 := int64(wrapperVTables[int64(2)][(((int64(state[int64(208)])) & (int64(63))) ^ (int64(56)))])
	mix78 := ((wrapperCond(((mix72)&(int64(7))) != 0, wrapperRotl8I64(mix71, ((mix72)&(int64(7)))), int64(0))) ^ (int64(122)))
	T0[int64(21)] = byte((((mix66) & (int64(255))) ^ (int64(120))))
	mix79 := int64(T0[(((int64(state[int64(43)])) & (int64(63))) ^ (int64(56)))])
	mix80 := int64(wrapperVTables[int64(2)][(((mix14) & (int64(63))) ^ (int64(56)))])
	T1[int64(60)] = byte(mix78)
	mix81 := int64(T1[(((int64(state[int64(59)])) & (int64(63))) ^ (int64(56)))])
	mix90 := ((((int64(248)) - ((((((((mix79) ^ (int64(120))) & ((mix80) ^ (int64(120)))) & (int64(1))) | ((((mix79) ^ (int64(120))) & ((mix81) ^ (int64(120)))) & (int64(10)))) | ((((mix79) ^ (int64(120))) | ((mix81) ^ (int64(120)))) & (int64(4)))) | ((((mix79) ^ (int64(120))) | ((mix80) ^ (int64(120)))) & (int64(16)))) | (((mix81) ^ (int64(120))) & (int64(128))))) & (int64(255))) ^ (int64(120)))
	mix93 := int64(T0[(((mix17) & (int64(63))) ^ (int64(56)))])
	mix103 := ((int64(155)) ^ (int64(wrapperVTables[int64(2)][(((int64(T0[(((int64(state[int64(219)])) & (int64(63))) ^ (int64(56)))])) & (int64(23))) ^ (int64(16)))])))
	mix104 := int64(T0[(((((mix7) & (int64(164))) >> uint(int64(2))) | (((mix7) & (int64(32))) >> uint(int64(1)))) ^ (int64(43)))])
	mix105 := (((((((((mix104) ^ (int64(120))) + (int64(137))) & (int64(255))) ^ (int64(1))) + ((((int64(12)) + (((mix14) ^ (int64(120))) & (int64(244)))) & (int64(255))) ^ (int64(124)))) + (int64(132))) & (int64(255))) ^ (int64(6)))
	mix107 := int64(wrapperVTables[int64(2)][(((int64(state[int64(158)])) & (int64(63))) ^ (int64(56)))])
	mix119 := (((((((int64(40)) ^ ((((((((mix7) & (int64(4))) >> uint(int64(2))) | (((mix7) & (int64(32))) >> uint(int64(2)))) | (((mix7) & (int64(32))) >> uint(int64(1)))) | (((mix7) & (int64(128))) >> uint(int64(2)))) | (((mix7) & (int64(2))) << uint(int64(6)))) & (int64(56)))) ^ ((mix107) & (int64(171)))) ^ (((mix107) & (((((((mix7) & (int64(4))) >> uint(int64(2))) | (((mix7) & (int64(32))) >> uint(int64(2)))) | (((mix7) & (int64(32))) >> uint(int64(1)))) | (((mix7) & (int64(128))) >> uint(int64(2)))) | (((mix7) & (int64(2))) << uint(int64(6))))) & (int64(185)))) ^ (((mix66) >> uint(int64(1))) & (int64(83)))) ^ ((((mix66) >> uint(int64(1))) & (((((((mix7) & (int64(4))) >> uint(int64(2))) | (((mix7) & (int64(32))) >> uint(int64(2)))) | (((mix7) & (int64(32))) >> uint(int64(1)))) | (((mix7) & (int64(128))) >> uint(int64(2)))) | (((mix7) & (int64(2))) << uint(int64(6))))) & (int64(57)))) ^ ((((mix66) >> uint(int64(1))) & (mix107)) & (int64(127))))
	T1[int64(18)] = byte((((mix119) & (int64(255))) ^ (int64(120))))
	T1[int64(21)] = byte(mix103)
	T1[int64(25)] = byte(mix105)
	T1[int64(26)] = byte(mix90)
	T1[int64(48)] = byte(int64(120))
	mix121 := int64(T1[(((int64(state[int64(168)])) & (int64(63))) ^ (int64(56)))])
	mix128 := int64(T1[(((((mix7) & (int64(164))) >> uint(int64(2))) | (((mix7) & (int64(32))) >> uint(int64(1)))) ^ (int64(43)))])
	mix129 := int64(T1[int64(35)])
	mix138 := ((int64(108)) ^ (int64(wrapperVTables[int64(2)][(((int64(state[int64(32)])) & (int64(63))) ^ (int64(56)))])))
	mix140 := ((((((((int64(119)) + (((mix1) ^ (int64(120))) & (int64(11)))) & (int64(255))) ^ (int64(127))) + (((((int64(255)) * (mix6)) + (int64(7))) & (int64(255))) ^ (int64(7)))) + (int64(176))) & (int64(255))) ^ (int64(10)))
	mix141 := (((((mix1) - (mix6)) + (int64(1))) & (int64(3))) ^ (int64(3)))
	mix142 := ((((((((int64(119)) + (((mix1) ^ (int64(120))) & (int64(11)))) & (int64(255))) ^ (int64(127))) + (((((int64(255)) * (mix6)) + (int64(7))) & (int64(255))) ^ (int64(7)))) + (int64(176))) & (int64(255))) ^ (int64(10)))
	mix143 := int64(wrapperVTables[int64(2)][(((int64(state[int64(63)])) & (int64(63))) ^ (int64(56)))])
	mix145 := (((mix143) & (int64(59))) ^ (int64(18)))
	mix146 := ((((int64(196)) - (mix145)) & (int64(255))) ^ (int64(120)))
	T1[int64(63)] = byte(int64(174))
	mix147 := int64(T1[(((int64(state[int64(130)])) & (int64(63))) ^ (int64(56)))])
	mix148 := int64(wrapperVTables[int64(2)][(((mix59) & (int64(63))) ^ (int64(38)))])
	T0[int64(10)] = byte(mix146)
	T0[int64(36)] = byte(((int64(255)) - (mix148)))
	T0[int64(45)] = byte(mix138)
	mix149 := int64(T0[(((mix10) & (int64(63))) ^ (int64(56)))])
	mix151 := int64(wrapperVTables[int64(2)][(((int64(state[int64(73)])) & (int64(63))) ^ (int64(56)))])
	mix157 := ((((((wrapperFloorDiv(((mix149) ^ (int64(120))), int64(5))) & (int64(12))) | (((mix151) ^ (int64(120))) & (int64(51)))) + (int64(49))) & (int64(255))) ^ (int64(120)))
	mix158 := int64(T0[(((int64(state[int64(241)])) & (int64(63))) ^ (int64(56)))])
	mix161 := (((mix45) & (int64(55))) ^ (int64(2)))
	mix162 := ((((((mix12) ^ (int64(120))) - ((mix8) ^ (int64(120)))) + (int64(127))) & (int64(255))) ^ (int64(211)))
	T0[int64(0)] = byte(mix161)
	T0[int64(20)] = byte(mix162)
	T0[int64(62)] = byte(mix148)
	mix163 := int64(T0[(((int64(state[int64(94)])) & (int64(63))) ^ (int64(56)))])
	mix172 := (((wrapperPow3(wrapperRotl8I64(((mix163) ^ (int64(120))), int64(6)))) & (int64(255))) ^ (int64(120)))
	mix173 := ((mix103) ^ (int64(120)))
	T1[int64(53)] = byte(mix157)
	mix174 := int64(T1[int64(18)])
	mix186 := ((((mix173) + (((((((mix11) ^ (int64(120))) + (int64(70))) & (int64(255))) & ((mix174) ^ (int64(120)))) & (int64(29))) | ((((((mix11) ^ (int64(120))) + (int64(70))) & (int64(255))) | ((mix174) ^ (int64(120)))) & (int64(226))))) & (int64(255))) ^ (int64(120)))
	mix187 := int64(T0[(((int64(state[int64(192)])) & (int64(63))) ^ (int64(56)))])
	T1_1 := wrapperVTables[int64(1)]
	T1_1[int64(18)] = byte((((mix119) & (int64(255))) ^ (int64(120))))
	T1_1[int64(21)] = byte(mix186)
	T1_1[int64(25)] = byte(mix105)
	T1_1[int64(26)] = byte(mix90)
	T1_1[int64(48)] = byte(int64(120))
	T1_1[int64(53)] = byte(mix157)
	T1_1[int64(58)] = byte(mix23)
	T1_1[int64(60)] = byte(mix78)
	T1_1[int64(63)] = byte(int64(174))
	mix188 := int64(T1_1[(((int64(state[int64(46)])) & (int64(63))) ^ (int64(56)))])
	T0_1 := wrapperVTables[int64(0)]
	T0_1[int64(4)] = byte(int64(173))
	T0_1[int64(21)] = byte((((mix66) & (int64(255))) ^ (int64(120))))
	T0_1[int64(30)] = byte(mix60)
	mix189 := int64(T0_1[(((int64(state[int64(184)])) & (int64(63))) ^ (int64(56)))])
	T0[int64(27)] = byte(((((mix187) & (int64(72))) << uint(int64(1))) ^ (int64(131))))
	mix190 := int64(T0[(((mix189) & (int64(63))) ^ (int64(53)))])
	mix193 := (((mix2) & (int64(57))) ^ (int64(117)))
	mix194 := int64(T1_1[(((int64(state[int64(221)])) & (int64(63))) ^ (int64(56)))])
	mix195 := int64(T0[(((int64(state[int64(224)])) & (int64(63))) ^ (int64(56)))])
	mix198 := (((((mix194) & (mix195)) ^ ((mix194) & (int64(154)))) ^ ((mix195) & (int64(154)))) ^ (int64(120)))
	mix200 := int64(wrapperVTables[int64(2)][(((int64(state[int64(104)])) & (int64(63))) ^ (int64(56)))])
	mix204 := (((mix0) + (mix200)) & (int64(10)))
	mix205 := int64(wrapperVTables[int64(2)][(((int64(state[int64(113)])) & (int64(63))) ^ (int64(56)))])
	mix208 := ((mix205) ^ (int64(106)))
	mix214 := int64(wrapperVTables[int64(2)][(((int64(state[int64(12)])) & (int64(63))) ^ (int64(56)))])
	mix234 := ((((int64(219)) - ((((int64(159)) ^ (((mix42) ^ (int64(120))) & (int64(48)))) ^ (((((mix214) ^ (int64(120))) + (int64(12))) & (int64(255))) & (int64(72)))) ^ ((((((mix214) ^ (int64(120))) + (int64(12))) & (int64(255))) & ((mix42) ^ (int64(120)))) & (int64(63))))) & (int64(255))) ^ (int64(120)))
	mix235 := int64(wrapperVTables[int64(2)][(((int64(state[int64(162)])) & (int64(63))) ^ (int64(56)))])
	mix238 := int64(T0[(((int64(state[int64(33)])) & (int64(63))) ^ (int64(56)))])
	T0[int64(31)] = byte(mix234)
	mix239 := int64(T0[(((mix13) & (int64(63))) ^ (int64(56)))])
	mix240 := (((((mix239) & (int64(179))) ^ (int64(48))) * (((((mix163) & (int64(4))) >> uint(int64(2))) | (int64(8))) | (((mix172) ^ (int64(48))) & (int64(48))))) & (int64(255)))
	mix260 := ((((int64(4)) * (wrapperPow2(((mix234) ^ (int64(120)))))) & (int64(255))) ^ (int64(120)))
	T0[int64(26)] = byte(mix260)
	mix261 := int64(T0[(((int64(state[int64(23)])) & (int64(63))) ^ (int64(56)))])
	mix263 := int64(T0[(((mix189) & (int64(63))) ^ (int64(53)))])
	state[int64(69)] = byte(int64(204))
	state[int64(105)] = byte(((((((((((mix1) & (int64(11))) ^ (((mix1) & (int64(8))) << uint(int64(1)))) ^ (((mix1) & (int64(8))) << uint(int64(2)))) ^ (((mix1) & (int64(8))) << uint(int64(3)))) ^ (((mix1) & (int64(8))) << uint(int64(4)))) + ((((int64(255)) * ((mix6) ^ (int64(120)))) + (int64(120))) & (int64(255)))) + (int64(79))) & (int64(255))) ^ (int64(7))))
	state[int64(108)] = byte(((((int64(state[int64(108)])) ^ (((int64(T0_1[(((int64(state[int64(120)])) & (int64(63))) ^ (int64(56)))])) & (int64(57))) << uint(int64(1)))) ^ (int64(124))) & (int64(255))))
	state[int64(109)] = byte(((((((mix12) ^ (int64(120))) - ((mix8) ^ (int64(120)))) + (int64(127))) & (int64(255))) ^ (int64(7))))
	state[int64(115)] = byte(int64(39))
	state[int64(119)] = byte((((((mix9) ^ (int64(120))) + (wrapperPow3((((mix16) ^ (int64(120))) | ((mix93) ^ (int64(120))))))) & (int64(255))) ^ (int64(120))))
	state[int64(149)] = byte((((((int64(255)) * ((mix11) ^ (int64(120)))) + (int64(57))) & (int64(255))) ^ (int64(7))))
	state[int64(177)] = byte(mix147)
	state[int64(180)] = byte((((((mix15) ^ (int64(120))) - ((((((((((((mix128) ^ (int64(120))) >> uint(int64(1))) & (((mix7) ^ (int64(120))) >> uint(int64(2)))) | (((mix129) ^ (int64(120))) & ((int64(255)) ^ (((mix7) ^ (int64(120))) >> uint(int64(2)))))) & (int64(1))) | (((mix129) ^ (int64(120))) & (int64(2)))) | ((((mix128) ^ (int64(120))) >> uint(int64(1))) & (int64(68)))) | (((((mix129) ^ (int64(120))) & (((mix7) ^ (int64(120))) >> uint(int64(2)))) | ((((mix128) ^ (int64(120))) >> uint(int64(1))) & ((int64(255)) ^ (((mix7) ^ (int64(120))) >> uint(int64(2)))))) & (int64(8)))) | (((((mix128) ^ (int64(120))) >> uint(int64(1))) & ((((mix7) ^ (int64(120))) & (int64(32))) >> uint(int64(1)))) & (int64(16)))) | (((((mix128) ^ (int64(120))) >> uint(int64(1))) & ((((mix7) ^ (int64(120))) & (int64(128))) >> uint(int64(2)))) & (int64(32)))) | ((((mix129) ^ (int64(120))) & ((int64(255)) ^ ((((mix7) ^ (int64(120))) & (int64(2))) << uint(int64(6))))) & (int64(128))))) & (int64(255))) ^ (int64(120))))
	state[int64(200)] = byte(((((int64(state[int64(200)])) ^ ((wrapperPow2(((mix261) ^ (int64(120))))) & (int64(16)))) ^ ((((mix263) ^ (int64(120))) * (int64(121))) & (int64(237)))) & (int64(255))))
	state[int64(222)] = byte(int64(wrapperVTables[int64(2)][(((int64(state[int64(187)])) & (int64(43))) ^ (int64(40)))]))
	state[int64(234)] = byte(((((int64(state[int64(234)])) ^ (mix188)) ^ (int64(120))) & (int64(255))))
	state[int64(238)] = byte((((wrapperPow3(wrapperRotl8I64(((mix163) ^ (int64(120))), int64(6)))) & (int64(255))) ^ (int64(120))))
	state[int64(248)] = byte(int64(49))
	seed[int64(0)] = byte((((((wrapperPow3(((mix121) ^ (int64(135))))) & (int64(255))) ^ (int64(84))) + (int64(123))) & (int64(255))))
	seed[int64(1)] = byte(((((((mix43) & ((((mix44) ^ (int64(120))) * ((mix45) ^ (int64(120)))) & (int64(255)))) & (int64(142))) ^ ((mix43) & (int64(140)))) ^ (((((mix44) ^ (int64(120))) * ((mix45) ^ (int64(120)))) & (int64(255))) & (int64(244)))) ^ (int64(26))))
	table_a[int64(0)] = byte((((mix45) & (int64(55))) ^ (int64(2))))
	table_a[int64(4)] = byte(int64(173))
	table_a[int64(5)] = byte((((((int64(255)) * ((mix3) ^ (int64(120)))) + (int64(37))) & (int64(255))) ^ (int64(7))))
	table_a[int64(10)] = byte(mix146)
	table_a[int64(20)] = byte(((((((mix12) ^ (int64(120))) - ((mix8) ^ (int64(120)))) + (int64(127))) & (int64(255))) ^ (int64(211))))
	table_a[int64(21)] = byte(((((mix61) & (int64(66))) ^ (((int64(103)) * ((mix62) ^ (int64(120)))) & (int64(177)))) ^ (int64(56))))
	table_a[int64(26)] = byte(mix260)
	table_a[int64(27)] = byte(((((mix187) & (int64(72))) << uint(int64(1))) ^ (int64(131))))
	table_a[int64(30)] = byte(((((int64(25)) * (wrapperPow3(((mix24) ^ (int64(120)))))) & (int64(255))) ^ (int64(18))))
	table_a[int64(31)] = byte(mix234)
	table_a[int64(36)] = byte(((mix148) ^ (int64(255))))
	table_a[int64(45)] = byte(mix138)
	table_a[int64(62)] = byte(mix148)
	seed[int64(2)] = byte(((((mix2) & (int64(1))) | ((mix198) & (int64(2)))) | (((((mix198) & (int64(196))) | (((mix193) ^ (int64(12))) & (int64(60)))) ^ (int64(252))) & (int64(252)))))
	seed[int64(3)] = byte((((mix13) & (int64(174))) ^ (int64(40))))
	seed[int64(4)] = byte(((((mix13) & (int64(254))) >> uint(int64(1))) ^ (int64(107))))
	seed[int64(5)] = byte(int64(wrapperVTables[int64(2)][(((mix158) & (int64(9))) ^ (int64(10)))]))
	seed[int64(6)] = byte(int64(242))
	seed[int64(7)] = byte(int64(28))
	seed[int64(8)] = byte(int64(113))
	seed[int64(9)] = byte((((int64(44)) + ((mix142) << uint(int64(1)))) & (int64(110))))
	seed[int64(10)] = byte(((((int64(1)) - ((mix141) | ((mix140) & (int64(4))))) & (int64(7))) | ((((mix142) + (int64(22))) & (int64(248))) ^ (int64(176)))))
	seed[int64(11)] = byte(((((((mix7) & (int64(164))) >> uint(int64(2))) ^ (((mix7) & (int64(32))) >> uint(int64(1)))) ^ (((mix7) & (int64(2))) << uint(int64(6)))) ^ (int64(205))))
	table_b[int64(18)] = byte((((mix119) & (int64(255))) ^ (int64(120))))
	table_b[int64(21)] = byte(mix186)
	table_b[int64(25)] = byte((((((((((mix104) ^ (int64(120))) + (int64(137))) & (int64(255))) ^ (int64(1))) + ((((int64(12)) + (((mix14) ^ (int64(120))) & (int64(244)))) & (int64(255))) ^ (int64(124)))) + (int64(132))) & (int64(255))) ^ (int64(6))))
	table_b[int64(26)] = byte(mix90)
	table_b[int64(31)] = byte(((((wrapperRotl8I64(mix208, ((int64(4)) - ((mix5) & (int64(3)))))) + (int64(246))) & (int64(255))) ^ (int64(7))))
	table_b[int64(53)] = byte(mix157)
	table_b[int64(58)] = byte((((((mix4) & (int64(254))) >> uint(int64(1))) ^ (((((int64(253)) * ((mix18) ^ (int64(120)))) + (int64(127))) & (int64(255))) ^ (int64(23)))) ^ (int64(77))))
	table_b[int64(60)] = byte(mix78)
	seed[int64(12)] = byte(int64(138))
	seed[int64(13)] = byte(int64(168))
	seed[int64(14)] = byte(int64(3))
	seed[int64(15)] = byte((((mix240) & (int64(126))) << uint(int64(1))))
	seed[int64(16)] = byte((((((mix163) & (int64(4))) >> uint(int64(2))) & (mix239)) | (((mix240) & (int64(254))) ^ (int64(126)))))
	seed[int64(17)] = byte((((((mix32) & (int64(2))) + (((wrapperFloorDiv(((mix29) ^ (int64(120))), int64(5))) + (int64(232))) & (int64(255)))) + (int64(33))) & (int64(255))))
	seed[int64(18)] = byte(((((mix214) ^ (int64(120))) + (int64(140))) & (int64(255))))
	seed[int64(19)] = byte(((((mix238) & (int64(72))) << uint(int64(1))) ^ (int64(144))))
	seed[int64(20)] = byte(((((((int64(91)) * ((mix235) ^ (int64(120)))) & (int64(51))) ^ (int64(32))) ^ ((mix238) & (int64(72)))) ^ (int64(32))))
	seed[int64(21)] = byte(mix190)
	seed[int64(22)] = byte(((((((mix189) & (mix204)) & (int64(16))) ^ ((mix189) & (int64(245)))) ^ ((mix204) & (int64(10)))) ^ (int64(78))))
	seed[int64(23)] = byte(((mix189) ^ (int64(117))))
	seed[int64(24)] = byte((((((mix198) & (int64(68))) | (((mix193) ^ (int64(12))) & (int64(60)))) & (int64(124))) << uint(int64(1))))
	seed[int64(25)] = byte((((((int64(49)) ^ ((mix204) & (int64(10)))) ^ ((mix189) & (int64(49)))) ^ (((mix189) & (mix204)) & (int64(16)))) << uint(int64(1))))
	return state, table_a, table_b, seed
}

func wrapperMixSecond(stateIn []byte) ([]byte, []byte, []byte, []byte) {
	state := append([]byte(nil), stateIn...)
	table_a := append([]byte(nil), wrapperMixSecondTableAInit[:]...)
	table_b := append([]byte(nil), wrapperTableOutput[:]...)
	seed := make([]byte, 26)
	mix0 := int64(state[int64(6)])
	mix1 := int64(state[int64(29)])
	mix2 := int64(state[int64(32)])
	mix3 := int64(state[int64(61)])
	mix4 := int64(state[int64(63)])
	mix5 := int64(state[int64(71)])
	mix6 := int64(state[int64(88)])
	mix7 := int64(state[int64(102)])
	mix8 := int64(state[int64(111)])
	mix9 := int64(state[int64(125)])
	mix10 := int64(state[int64(142)])
	mix11 := int64(state[int64(173)])
	mix12 := int64(state[int64(226)])
	mix13 := int64(state[int64(248)])
	mix15 := int64(wrapperVTables[int64(3)][((((int64(wrapperVTables[int64(3)][(((int64(state[int64(250)])) + (int64(50))) & (int64(63)))])) & (int64(63))) + (int64(50))) & (int64(63)))])
	mix18 := ((((((int64(state[int64(249)])) + (int64(178))) & (int64(255))) & (int64(240))) | (int64(1))) ^ (int64(117)))
	mix21 := int64(state[int64(103)])
	mix23 := (((int64(wrapperVTables[int64(3)][(((int64(state[int64(168)])) + (int64(50))) & (int64(63)))])) + (int64(178))) & (int64(255)))
	mix25 := int64(wrapperVTables[int64(3)][(((int64(state[int64(38)])) + (int64(50))) & (int64(63)))])
	mix30 := (((((((int64(0)) - (((mix23) & (int64(254))) >> uint(int64(1)))) & (int64(255))) + (mix25)) + (int64(50))) & (int64(255))) ^ (int64(49)))
	mix31 := (((((((mix21) + (int64(178))) & (int64(255))) ^ (mix30)) ^ (int64(78))) + (int64(78))) & (int64(255)))
	mix32 := int64(state[int64(46)])
	mix34 := wrapperFloorDiv((((int64(wrapperVTables[int64(4)][(((mix32) + (int64(50))) & (int64(63)))])) + (int64(178))) & (int64(255))), int64(5))
	mix40 := int64(state[int64(154)])
	mix42 := (((int64(wrapperVTables[int64(3)][(((int64(13)) - (int64(state[int64(251)]))) & (int64(63)))])) + (int64(178))) & (int64(255)))
	mix43 := int64(wrapperVTables[int64(5)][(((int64(state[int64(114)])) + (int64(50))) & (int64(63)))])
	mix44 := int64(wrapperVTables[int64(3)][(((int64(state[int64(108)])) + (int64(50))) & (int64(63)))])
	mix46 := int64(wrapperVTables[int64(5)][((((mix43) & (int64(63))) + (int64(50))) & (int64(63)))])
	mix61 := ((int64(181)) + ((((mix44) + (int64(178))) & ((mix46) + (int64(178)))) & (int64(16))))
	mix62 := int64(wrapperVTables[int64(5)][(((int64(state[int64(153)])) + (int64(50))) & (int64(63)))])
	mix64 := int64(state[int64(151)])
	mix65 := int64(wrapperVTables[int64(3)][(((mix64) + (int64(50))) & (int64(63)))])
	mix75 := (((((((mix62) + (int64(178))) & (int64(255))) & (((mix65) + (int64(178))) & (int64(255)))) & (int64(31))) ^ ((((mix62) + (int64(178))) & (int64(255))) & (int64(3)))) ^ ((((mix65) + (int64(178))) & (int64(255))) & (int64(3))))
	mix76 := (((((mix62) & (mix65)) & (int64(1))) ^ ((mix62) & (int64(1)))) ^ ((mix65) & (int64(1))))
	mix77 := ((((int64(77)) - (int64(state[int64(124)]))) & (int64(255))) | ((((((mix76) & (int64(1))) ^ (int64(7))) | (((mix75) & (int64(16))) ^ (int64(32)))) & (int64(63))) ^ (int64(192))))
	mix78 := int64(wrapperVTables[int64(3)][(((mix3) + (int64(50))) & (int64(63)))])
	mix90 := int64(state[int64(164)])
	T4 := wrapperVTables[int64(4)]
	T4[int64(8)] = byte(int64(9))
	T4[int64(28)] = byte(mix61)
	T4[int64(61)] = byte(int64(238))
	mix91 := int64(T4[(((mix90) + (int64(50))) & (int64(63)))])
	mix93 := int64(state[int64(214)])
	mix97 := ((((mix8) + (int64(50))) & (int64(93))) ^ (int64(172)))
	mix98 := ((((((((mix62) + (int64(178))) & (int64(255))) & (((mix65) + (int64(178))) & (int64(255)))) & (int64(17))) ^ ((((mix62) + (int64(178))) & (int64(255))) & (int64(1)))) ^ ((((mix65) + (int64(178))) & (int64(255))) & (int64(1)))) ^ (int64(24)))
	mix100 := (((int64(wrapperVTables[int64(3)][mix98])) + (int64(406))) & (int64(255)))
	mix101 := int64(wrapperVTables[int64(3)][(((int64(state[int64(75)])) + (int64(50))) & (int64(63)))])
	T5 := wrapperVTables[int64(5)]
	T5[int64(49)] = byte((((mix77) + (int64(140))) & (int64(255))))
	mix102 := int64(T5[(((int64(state[int64(70)])) + (int64(50))) & (int64(63)))])
	mix107 := int64(T5[(((int64(state[int64(7)])) + (int64(50))) & (int64(63)))])
	mix113 := ((((((((((mix102) + (int64(178))) & (int64(255))) & (int64(173))) | (int64(66))) >> uint((((mix107) + (int64(2))) & (int64(3))))) ^ ((((((mix102) + (int64(178))) & (int64(255))) & (int64(173))) | (int64(66))) << uint((((int64(8)) - (((mix107) + (int64(2))) & (int64(3)))) & (int64(7)))))) & (int64(255))) + (int64(20))) & (int64(255)))
	mix114 := int64(wrapperVTables[int64(3)][(((mix8) + (int64(50))) & (int64(63)))])
	mix121 := ((((int64(43)) + ((((mix114) + (int64(178))) & (int64(255))) & (int64(107)))) & (int64(255))) ^ (int64(127)))
	mix122 := int64(T5[(((int64(state[int64(202)])) + (int64(50))) & (int64(63)))])
	mix125 := (((((((mix122) + (int64(178))) & (int64(255))) & (int64(73))) ^ (((((mix122) + (int64(178))) & (int64(255))) & (int64(73))) << uint(int64(1)))) ^ (((((mix122) + (int64(178))) & (int64(255))) & (int64(1))) << uint(int64(2)))) ^ (int64(180)))
	T4[int64(4)] = byte(mix101)
	T4[int64(11)] = byte(mix125)
	T4[int64(16)] = byte(mix100)
	T4[int64(21)] = byte(mix7)
	T4[int64(35)] = byte(mix121)
	T4[int64(40)] = byte(mix113)
	mix126 := int64(T4[(((int64(state[int64(83)])) + (int64(50))) & (int64(63)))])
	mix130 := ((((((mix126) + (int64(178))) & (int64(255))) & (int64(85))) ^ (((((mix126) + (int64(178))) & (int64(255))) & (int64(80))) << uint(int64(1)))) ^ (int64(167)))
	T5[int64(51)] = byte(mix130)
	mix131 := int64(T5[(((int64(state[int64(188)])) + (int64(50))) & (int64(63)))])
	mix132 := int64(state[int64(131)])
	mix136 := (((int64(34)) + (((((mix132) + (int64(178))) & (int64(255))) & (int64(196))) >> uint(int64(1)))) & (int64(255)))
	T4[int64(12)] = byte((((mix131) + (int64(108))) & (int64(255))))
	mix137 := int64(T4[(((int64(state[int64(243)])) + (int64(50))) & (int64(63)))])
	mix146 := (((wrapperCond(((wrapperFloorDiv((((mix137)+(int64(178)))&(int64(255))), int64(3)))&(int64(7))) != 0, wrapperRotl8I64(int64(136), ((wrapperFloorDiv((((mix137)+(int64(178)))&(int64(255))), int64(3)))&(int64(7)))), int64(0))) + (int64(78))) & (int64(255)))
	mix148 := int64(T4[(((int64(state[int64(23)])) + (int64(50))) & (int64(63)))])
	T4_1 := wrapperVTables[int64(4)]
	T4_1[int64(4)] = byte(mix101)
	T4_1[int64(8)] = byte(int64(9))
	T4_1[int64(11)] = byte(mix125)
	T4_1[int64(16)] = byte(mix100)
	T4_1[int64(28)] = byte(mix61)
	T4_1[int64(35)] = byte(mix121)
	T4_1[int64(40)] = byte(mix113)
	T4_1[int64(61)] = byte(int64(238))
	mix149 := int64(T4_1[(((mix90) + (int64(50))) & (int64(63)))])
	T5_1 := wrapperVTables[int64(5)]
	T5_1[int64(49)] = byte((((mix77) + (int64(140))) & (int64(255))))
	mix150 := int64(T5_1[(((int64(state[int64(101)])) + (int64(50))) & (int64(63)))])
	mix160 := int64(wrapperVTables[int64(3)][(((((((((mix149) + (int64(178))) & (int64(255))) | ((((mix150) + (int64(178))) & (int64(255))) >> uint(int64(1)))) & (int64(59))) ^ (int64(27))) | ((((((mix149) + (int64(178))) & (int64(255))) & ((((mix150) + (int64(178))) & (int64(255))) >> uint(int64(1)))) & (int64(4))) ^ (int64(4)))) - (int64(10))) & (int64(63)))])
	mix161 := (((((int64(146)) * (mix160)) + (int64(2))) & (int64(255))) ^ (int64(30)))
	mix163 := ((((mix161) & (int64(158))) + (int64(70))) & (int64(255)))
	mix164 := (((mix31) + (int64(50))) & (int64(63)))
	mix166 := ((int64(wrapperVTables[int64(3)][mix164])) | (((int64(uint64(9337954370526626438) >> uint(mix164))) & (int64(1))) << uint(int64(8))))
	mix167 := int64(state[int64(115)])
	T5[int64(6)] = byte(mix146)
	mix177 := int64(T5[(((mix64) + (int64(50))) & (int64(63)))])
	mix178 := ((((((-(((mix177) + (int64(178))) & (int64(255)))) + (int64(127))) & (int64(255))) ^ (int64(59))) + (int64(78))) & (int64(255)))
	mix180 := (((((int64(127)) * (wrapperPow2(mix11))) + ((int64(28)) * (mix11))) + (int64(211))) & (int64(255)))
	mix181 := int64(state[int64(119)])
	mix183 := (((int64(wrapperVTables[int64(3)][(((int64(state[int64(0)])) + (int64(50))) & (int64(63)))])) + (int64(178))) & (int64(255)))
	mix189 := ((((mix9) + (int64(50))) & (int64(167))) ^ (int64(227)))
	mix190 := ((((((-(((mix189) + (int64(178))) & (int64(255)))) + (int64(177))) & (int64(255))) ^ (int64(33))) + (int64(78))) & (int64(255)))
	T5[int64(15)] = byte(mix178)
	mix191 := int64(T5[(((int64(state[int64(67)])) + (int64(50))) & (int64(63)))])
	mix194 := (((int64(86)) + (((((mix191) + (int64(178))) & (int64(255))) & (int64(69))) << uint(int64(1)))) & (int64(255)))
	mix196 := (((int64(wrapperVTables[int64(3)][((mix194) & (int64(62)))])) + (int64(178))) & (int64(255)))
	mix198 := ((((((mix113) + (int64(178))) & (int64(255))) ^ (mix196)) + (int64(78))) & (int64(255)))
	mix199 := wrapperM199(mix166, mix167)
	T6 := wrapperVTables[int64(6)]
	T6[int64(4)] = byte(mix101)
	T6[int64(11)] = byte(mix125)
	T6[int64(12)] = byte((((mix131) + (int64(108))) & (int64(255))))
	T6[int64(15)] = byte(mix180)
	T6[int64(16)] = byte(mix100)
	T6[int64(21)] = byte(mix7)
	T6[int64(28)] = byte(mix61)
	T6[int64(35)] = byte(mix121)
	T6[int64(40)] = byte(mix198)
	T6[int64(46)] = byte(mix190)
	T6[int64(57)] = byte(mix199)
	T6[int64(59)] = byte(mix163)
	mix200 := int64(T6[((((int64(38)) + (((int64(0)) - (mix136)) & (int64(255)))) & (int64(255))) & (int64(38)))])
	mix207 := int64(wrapperVTables[int64(3)][(((int64(state[int64(51)])) + (int64(50))) & (int64(63)))])
	mix215 := ((((int64(151)) - (wrapperPow2((((mix11) + (int64(178))) & (int64(255)))))) + ((wrapperFloorDiv((((mix44) + (int64(178))) & (int64(255))), int64(3))) & (((((mix3) + (int64(178))) & (int64(255))) & (int64(25))) | ((((mix207) + (int64(178))) & (int64(255))) & (int64(102)))))) & (int64(255)))
	T7 := wrapperVTables[int64(7)]
	T7[int64(4)] = byte(mix101)
	T7[int64(11)] = byte(mix125)
	T7[int64(12)] = byte((((mix131) + (int64(108))) & (int64(255))))
	T7[int64(15)] = byte(mix215)
	T7[int64(16)] = byte(mix100)
	T7[int64(21)] = byte(mix7)
	T7[int64(28)] = byte(mix61)
	T7[int64(29)] = byte((((((mix200) & (int64(127))) << uint(int64(1))) + (int64(137))) & (int64(255))))
	T7[int64(35)] = byte(mix121)
	T7[int64(40)] = byte(mix198)
	T7[int64(46)] = byte(mix190)
	T7[int64(57)] = byte(mix199)
	T7[int64(59)] = byte(mix163)
	mix216 := int64(T7[(((int64(state[int64(45)])) + (int64(50))) & (int64(63)))])
	T8 := wrapperVTables[int64(8)]
	T8[int64(4)] = byte(mix101)
	T8[int64(11)] = byte(mix125)
	T8[int64(12)] = byte((((mix131) + (int64(108))) & (int64(255))))
	T8[int64(15)] = byte(mix215)
	T8[int64(16)] = byte(mix100)
	T8[int64(21)] = byte(mix7)
	T8[int64(28)] = byte(mix61)
	T8[int64(29)] = byte((((((mix200) & (int64(127))) << uint(int64(1))) + (int64(137))) & (int64(255))))
	T8[int64(35)] = byte(mix121)
	T8[int64(40)] = byte(mix198)
	T8[int64(46)] = byte(mix190)
	T8[int64(57)] = byte(mix199)
	T8[int64(59)] = byte(mix163)
	mix217 := int64(T8[(((mix32) + (int64(50))) & (int64(63)))])
	mix221 := ((((((mix216) + (int64(153))) & (int64(255))) * ((((mix217) + (int64(178))) & (int64(255))) >> uint(int64(1)))) + (int64(78))) & (int64(255)))
	T9 := wrapperVTables[int64(9)]
	T9[int64(4)] = byte(mix101)
	T9[int64(5)] = byte(mix221)
	T9[int64(11)] = byte(mix125)
	T9[int64(12)] = byte((((mix131) + (int64(108))) & (int64(255))))
	T9[int64(15)] = byte(mix215)
	T9[int64(16)] = byte(mix100)
	T9[int64(21)] = byte(mix7)
	T9[int64(28)] = byte(mix61)
	T9[int64(29)] = byte((((((mix200) & (int64(127))) << uint(int64(1))) + (int64(137))) & (int64(255))))
	T9[int64(35)] = byte(mix121)
	T9[int64(40)] = byte(mix198)
	T9[int64(46)] = byte(mix190)
	T9[int64(57)] = byte(mix199)
	T9[int64(59)] = byte(mix163)
	mix226 := int64(T9[(((int64(state[int64(193)])) + (int64(50))) & (int64(63)))])
	mix236 := ((((((int64(103)) - (mix226)) & (int64(255))) | (((mix198) + (int64(2))) & (int64(6)))) & (int64(126))) ^ (int64(60)))
	mix237 := int64(T5[(((int64(state[int64(97)])) + (int64(50))) & (int64(63)))])
	mix241 := ((((int64(wrapperVTables[int64(3)][(((int64(state[int64(100)])) + (int64(50))) & (int64(63)))])) & (int64(7))) + (int64(2))) & (int64(7)))
	mix250 := ((((int64(16)) - (((mix13) & ((((((mix1) + (int64(178))) & (int64(255))) >> uint(mix241)) ^ ((((mix1) + (int64(178))) & (int64(255))) << uint((((int64(8)) - (mix241)) & (int64(7)))))) & (int64(255)))) & (int64(1)))) - (((((((mix1) + (int64(178))) & (int64(255))) >> uint(mix241)) ^ ((((mix1) + (int64(178))) & (int64(255))) << uint((((int64(8)) - (mix241)) & (int64(7)))))) & (int64(255))) & (int64(104)))) & (int64(255)))
	T5[int64(50)] = byte(mix250)
	T5[int64(59)] = byte(mix2)
	mix251 := int64(T5[(((int64(state[int64(35)])) + (int64(50))) & (int64(63)))])
	mix253 := int64(T5[(((int64(state[int64(237)])) + (int64(50))) & (int64(63)))])
	mix258 := ((((((((mix251) + (int64(178))) & (int64(255))) & (((mix253) + (int64(178))) & (int64(255)))) & (int64(153))) ^ ((((mix251) + (int64(178))) & (int64(255))) & (int64(24)))) ^ ((((mix253) + (int64(178))) & (int64(255))) & (int64(30)))) ^ (int64(96)))
	mix268 := (((int64(wrapperVTables[int64(3)][(((int64(state[int64(229)])) + (int64(50))) & (int64(63)))])) + (int64(178))) & (int64(255)))
	T5[int64(8)] = byte(int64(184))
	mix293 := int64(T5[((((mix13) + (int64(178))) & (int64(17))) | (int64(10)))])
	mix295 := ((((int64(state[int64(27)])) + (int64(18))) & (int64(255))) >> uint(int64(4)))
	state[int64(3)] = byte((((((int64(state[int64(3)])) + (int64(205))) + (((int64(3)) - (((mix78) + (int64(178))) & (int64(255)))) & (int64(3)))) + ((((int64(213)) * (((mix78) + (int64(178))) & (int64(255)))) & (int64(16))) ^ (int64(16)))) & (int64(255))))
	state[int64(17)] = byte(((((int64(state[int64(17)])) + (int64(178))) + (int64(state[int64(148)]))) & (int64(255))))
	state[int64(34)] = byte(mix43)
	state[int64(61)] = byte(((((((mix3) + (int64(178))) & (int64(255))) ^ (mix258)) + (int64(78))) & (int64(255))))
	state[int64(73)] = byte((((int64(78)) - ((int64(4)) * (wrapperFloorDiv((((mix237) + (int64(178))) & (int64(255))), int64(3))))) & (int64(255))))
	state[int64(103)] = byte(mix31)
	state[int64(107)] = byte((((((int64(state[int64(107)])) + (int64(192))) - ((((mix5) + (int64(178))) & (int64(255))) & (int64(13)))) - ((((mix91) + (int64(178))) & (int64(255))) & (int64(34)))) & (int64(255))))
	state[int64(119)] = byte(((((((mix181) + (int64(178))) & (int64(255))) ^ (mix183)) + (int64(78))) & (int64(255))))
	state[int64(142)] = byte((((((int64(255)) - (((mix10) + (int64(178))) & (int64(255)))) ^ (int64(8))) + (int64(78))) & (int64(255))))
	state[int64(147)] = byte(int64(102))
	state[int64(154)] = byte(((((((mix40) + (int64(178))) & (int64(255))) ^ (mix42)) + (int64(78))) & (int64(255))))
	state[int64(171)] = byte(int64(240))
	state[int64(176)] = byte(((((int64(state[int64(176)])) + (int64(172))) - ((((mix148) + (int64(178))) & (int64(255))) & (int64(40)))) & (int64(255))))
	state[int64(214)] = byte((((((((mix93) + (int64(178))) & (int64(255))) ^ (mix97)) ^ (int64(14))) + (int64(78))) & (int64(255))))
	state[int64(233)] = byte(((((int64(state[int64(233)])) + ((((mix15) + (int64(178))) & (int64(255))) & (int64(191)))) + (((int64(255)) ^ (mix18)) & (int64(64)))) & (int64(255))))
	state[int64(242)] = byte(int64(123))
	seed[int64(0)] = byte((((((int64(169)) >> uint((((mix34) + (int64(176))) & (int64(7))))) ^ ((int64(169)) << uint((((int64(8)) - (((mix34) + (int64(176))) & (int64(7)))) & (int64(7)))))) & (int64(255))) ^ (int64(122))))
	table_a[int64(6)] = byte(mix146)
	table_a[int64(15)] = byte(mix178)
	table_a[int64(49)] = byte((((mix77) + (int64(140))) & (int64(255))))
	table_a[int64(50)] = byte(mix250)
	table_a[int64(51)] = byte(((((((mix126) + (int64(178))) & (int64(255))) & (int64(85))) ^ (((((mix126) + (int64(178))) & (int64(255))) & (int64(80))) << uint(int64(1)))) ^ (int64(167))))
	table_a[int64(52)] = byte(((((int64(122)) - ((((mix293) - (mix6)) & (int64(255))) & (int64(125)))) + (((mix4) & (int64(2))) | ((((mix4) + (int64(178))) & (int64(128))) ^ (int64(128))))) & (int64(255))))
	table_a[int64(59)] = byte(mix2)
	table_b[int64(4)] = byte(mix101)
	table_b[int64(5)] = byte(mix221)
	table_b[int64(6)] = byte(int64(([8]byte{39, 215, 73, 249, 231, 57, 23, 9})[(((mix34) + (int64(178))) & (int64(7)))]))
	table_b[int64(8)] = byte(int64(9))
	table_b[int64(11)] = byte((((((((mix122) + (int64(178))) & (int64(255))) & (int64(73))) ^ (((((mix122) + (int64(178))) & (int64(255))) & (int64(73))) << uint(int64(1)))) ^ (((((mix122) + (int64(178))) & (int64(255))) & (int64(1))) << uint(int64(2)))) ^ (int64(180))))
	table_b[int64(12)] = byte((((mix131) + (int64(108))) & (int64(255))))
	table_b[int64(15)] = byte(mix215)
	table_b[int64(16)] = byte(mix100)
	table_b[int64(17)] = byte(int64(214))
	table_b[int64(21)] = byte(mix7)
	table_b[int64(28)] = byte(mix61)
	table_b[int64(29)] = byte((((int64(137)) + (((mix200) & (int64(127))) << uint(int64(1)))) & (int64(255))))
	table_b[int64(35)] = byte(((((int64(43)) + ((((mix114) + (int64(178))) & (int64(255))) & (int64(107)))) & (int64(255))) ^ (int64(127))))
	table_b[int64(36)] = byte((((((mix236) & (int64(120))) ^ (int64(238))) + (int64(78))) & (int64(255))))
	table_b[int64(39)] = byte(((((((-(((mix268) + (int64(178))) & (int64(255)))) + (int64(177))) & (int64(255))) ^ (int64(38))) + (int64(78))) & (int64(255))))
	table_b[int64(40)] = byte(mix198)
	table_b[int64(41)] = byte(int64(205))
	table_b[int64(43)] = byte(((((mix295) & (int64(1))) << uint(int64(4))) ^ (int64(14))))
	table_b[int64(46)] = byte(mix190)
	table_b[int64(57)] = byte(mix199)
	table_b[int64(58)] = byte(int64(25))
	table_b[int64(59)] = byte(mix163)
	table_b[int64(61)] = byte(int64(238))
	seed[int64(15)] = byte((((wrapperPow3((((((int64(seed[int64(0)])) ^ (int64(32))) + (int64(206))) - (mix0)) & (int64(255))))) << uint(int64(1))) & (int64(247))))
	seed[int64(16)] = byte(((((int64(255)) - (wrapperPow3((((((int64(seed[int64(0)])) ^ (int64(32))) + (int64(206))) - (mix0)) & (int64(255)))))) & (int64(255))) ^ (int64(4))))
	seed[int64(17)] = byte((((int64(251)) + ((((mix13) + (int64(178))) & (int64(255))) & (int64(81)))) & (int64(255))))
	seed[int64(18)] = byte(mix236)
	seed[int64(19)] = byte((((int64(86)) + (((((mix191) + (int64(178))) & (int64(255))) & (int64(69))) << uint(int64(1)))) & (int64(255))))
	seed[int64(20)] = byte((((((int64(2)) * (mix12)) + (int64(4))) & (int64(34))) ^ (int64(96))))
	seed[int64(21)] = byte(((((mix12) + (int64(2))) & (int64(27))) ^ (int64(197))))
	seed[int64(22)] = byte(((((((((mix62) + (int64(178))) & (int64(255))) & (((mix65) + (int64(178))) & (int64(255)))) & (int64(17))) ^ ((((mix62) + (int64(178))) & (int64(255))) & (int64(1)))) ^ ((((mix65) + (int64(178))) & (int64(255))) & (int64(1)))) ^ (int64(24))))
	seed[int64(23)] = byte(int64(50))
	seed[int64(24)] = byte(int64(230))
	seed[int64(25)] = byte((((int64(34)) + (((((mix132) + (int64(178))) & (int64(255))) & (int64(196))) >> uint(int64(1)))) & (int64(255))))
	return state, table_a, table_b, seed
}

func wrapperSeedWork(seed, out []byte) {
	copy(out[:32], wrapperSeedWorkPrefix[:])
	out[int64(1)] = byte((((int64(seed[int64(18)])) + (int64(131))) & (int64(255))))
	out[int64(4)] = byte((((int64(seed[int64(23)])) + (int64(131))) & (int64(255))))
	out[int64(5)] = byte(((((int64(seed[int64(14)])) ^ (int64(17))) + (int64(131))) & (int64(255))))
	out[int64(6)] = byte(((((-(int64(1))) * ((int64(seed[int64(21)])) ^ (int64(7)))) + (int64(2))) & (int64(255))))
	out[int64(7)] = byte((((int64(seed[int64(17)])) + (int64(131))) & (int64(255))))
	out[int64(8)] = byte((((((int64(seed[int64(15)])) + (int64(130))) + (int64(seed[int64(16)]))) + (int64(131))) & (int64(255))))
	out[int64(9)] = byte(((((-(int64(1))) * (int64(seed[int64(6)]))) + (int64(227))) & (int64(255))))
	out[int64(12)] = byte((((int64(seed[int64(5)])) + (int64(131))) & (int64(255))))
	out[int64(15)] = byte(((((int64(seed[int64(8)])) + (int64(131))) + (((int64(seed[int64(7)])) & (int64(126))) ^ (int64(129)))) & (int64(255))))
	out[int64(18)] = byte(((((((int64(seed[int64(0)])) + (int64(5))) & (int64(255))) ^ (int64(84))) + (int64(188))) & (int64(255))))
	out[int64(19)] = byte((((((((int64(seed[int64(9)])) + (int64(69))) + (int64(seed[int64(10)]))) + (int64(131))) + (((int64(0)) - (int64(seed[int64(2)]))) & (int64(255)))) + (((int64(0)) - (int64(seed[int64(24)]))) & (int64(255)))) & (int64(255))))
	out[int64(20)] = byte((((((int64(seed[int64(19)])) + (int64(56))) + (int64(seed[int64(20)]))) + (int64(131))) & (int64(255))))
	out[int64(21)] = byte((((int64(seed[int64(12)])) + (int64(131))) & (int64(255))))
	out[int64(23)] = byte(((((-(int64(1))) * ((int64(seed[int64(13)])) ^ (int64(52)))) + (int64(130))) & (int64(255))))
	out[int64(25)] = byte(((((-(int64(1))) * ((int64(seed[int64(11)])) ^ (int64(25)))) + (int64(2))) & (int64(255))))
	out[int64(29)] = byte((((((int64(seed[int64(3)])) + (int64(190))) + (int64(seed[int64(4)]))) + (int64(131))) & (int64(255))))
	out[int64(30)] = byte(((((int64(324)) + (((int64(0)) - (int64(seed[int64(22)]))) & (int64(255)))) + (((int64(0)) - (int64(seed[int64(25)]))) & (int64(255)))) & (int64(255))))
	out[int64(31)] = byte(((((-(int64(1))) * ((int64(seed[int64(1)])) ^ (int64(25)))) + (int64(2))) & (int64(255))))
}

func wrapperSeedOutput(seed, out []byte) {
	copy(out[:20], wrapperSeedOutputPrefix[:])
	out[int64(0)] = byte((((((((((int64(seed[int64(15)])) + (int64(249))) + (int64(seed[int64(16)]))) + (int64(seed[int64(23)]))) + (int64(seed[int64(24)]))) + (int64(197))) & (int64(255))) + (int64(134))) & (int64(255))))
	out[int64(2)] = byte(((((int64(seed[int64(0)])) ^ (int64(32))) + (int64(179))) & (int64(255))))
	out[int64(5)] = byte((((int64(seed[int64(17)])) + (int64(132))) & (int64(255))))
	out[int64(8)] = byte((((((((int64(107)) - (int64(seed[int64(25)]))) & (int64(255))) + (int64(239))) + (((int64(0)) - (int64(seed[int64(20)]))) & (int64(255)))) + (((int64(0)) - (int64(seed[int64(21)]))) & (int64(255)))) & (int64(255))))
	out[int64(9)] = byte((((int64(seed[int64(19)])) + (int64(239))) & (int64(255))))
	out[int64(10)] = byte(((((-(int64(1))) * ((int64(seed[int64(18)])) ^ (int64(20)))) + (int64(254))) & (int64(255))))
	out[int64(11)] = byte((((int64(seed[int64(22)])) + (int64(45))) & (int64(255))))
}

func wrapperTailWork(buf, blockD0, block80, expanded []byte) []byte {
	n := len(buf)
	out := make([]byte, n)
	for i, x := range buf {
		out[i] = x + 0xb2
	}
	for _, src := range [3][]byte{block80, blockD0, expanded} {
		for i, x := range src {
			out[i%n] ^= x ^ 0x78
		}
	}
	for i := 0; i < 256; i++ {
		a := out[(i%n+n-7%n)%n]
		b := out[(i%n+n-37%n)%n]
		c := out[(i%n+n-177%n)%n]
		out[i%n] ^= wrapperRotl8(a, 1) ^ wrapperRotl8(b, 6) ^ wrapperRotl8(c, 5)
	}
	for i, x := range out {
		out[i] = x + 0x4e
	}
	return out
}

func wrapperTailOutput(buf, blockD0, block80, expanded []byte) []byte {
	n := len(buf)
	out := append([]byte(nil), buf...)
	for _, src := range [3][]byte{blockD0, block80, expanded} {
		for i, x := range src {
			out[i%n] ^= x + 0xb2
		}
	}
	for i := 0; i < 256; i++ {
		a := out[int(uint32(i-7)%uint32(n))]
		b := out[int(uint32(i-37)%uint32(n))]
		c := out[int(uint32(i-177)%uint32(n))]
		out[i%n] ^= wrapperRotl8(a, 1) ^ wrapperRotl8(b, 6) ^ wrapperRotl8(c, 5)
	}
	return out
}

func wrapperVFromAID(aid string) ([]byte, error) {
	if len(aid) != 16 {
		return nil, errors.New("aid must contain exactly 16 hexadecimal characters")
	}
	for i := 0; i < 16; i++ {
		c := aid[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return nil, errors.New("aid must contain exactly 16 hexadecimal characters")
		}
	}
	data := []byte(aid)
	length := wrapperWorkLength(data)
	expanded := make([]byte, wrapperVStateSize)
	for i := 0; i < wrapperVStateSize; i++ {
		expanded[i] = data[i%16] ^ 0x78
	}
	state, tableA, tableB, seed := wrapperMixFirst(wrapperDiffuseV(expanded, true))
	work := make([]byte, length)
	for i := range work {
		work[i] = 0x83
	}
	wrapperSeedWork(seed, work)
	work = wrapperTailWork(work, tableA, tableB, state)
	for i := 0; i < wrapperVStateSize; i++ {
		expanded[i] = work[i%length]
	}
	state, tableA, tableB, seed = wrapperMixSecond(wrapperDiffuseV(expanded, false))
	output := make([]byte, 20)
	for i := range output {
		output[i] = 0xc5
	}
	wrapperSeedOutput(seed, output)
	return wrapperTailOutput(output, tableA, tableB, state), nil
}
