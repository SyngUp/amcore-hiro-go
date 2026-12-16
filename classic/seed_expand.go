package classic

import (
	"crypto/aes"
	"errors"
	"math/bits"
)

const (
	seedInvA7 = uint32(0x17)
)

func seedRotl32(value, shift uint32) uint32 {
	return bits.RotateLeft32(value, int(shift))
}

func seedRotr32(value, shift uint32) uint32 {
	return bits.RotateLeft32(value, -int(shift))
}

func seedRotl8(value, shift uint32) uint32 {
	value &= 0xFF
	shift &= 7
	return ((value << shift) | (value >> ((8 - shift) & 7))) & 0xFF
}

func seedRor8(value, shift uint32) uint32 {
	value &= 0xFF
	shift &= 7
	return ((value >> shift) | (value << ((8 - shift) & 7))) & 0xFF
}

func seedMaj(a, b, c uint32) uint32 { return (a & b) | (c & (a | b)) }
func seedMux(s, t, f uint32) uint32 { return (s & t) | ((s ^ 0xFF) & f) }

func deriveSeedKey16(uIn16, key60 []byte, tagA, tagB uint64) []byte {
	const m32 = uint32(0xFFFFFFFF)
	const m16 = uint32(0xFFFF)
	t980 := seedT980
	t40a := seedT40A90
	t770 := seedT770
	t116 := seedT1160
	t98f := seedT98F10
	tcc8 := seedTCC8F0
	t442 := seedT44240
	tb64 := seedTB64A0

	// S1: derive 128-byte expanded parameter buffer
	p0 := seedP0Base
	p128 := make([]byte, 128)
	for i := 0; i < 128; i++ {
		x := uint32(p0[i])
		if i%3 == 2 {
			x = (x - 0x2F) & 0xFF
		}
		if i%4 == 1 {
			x ^= uint32(tagB>>(uint(i)>>2)) & 0xFF
		}
		if i%3 == 1 {
			x ^= uint32(tagA>>(uint(i)>>2)) & 0xFF
		}
		if i%3 == 2 {
			x = (x + 0x2F) & 0xFF
		}
		p128[i] = byte(x ^ uint32(key60[i%60]))
	}
	p128Raw := make([]byte, 128)
	for i, b := range p128 {
		p128Raw[i] = byte((seedInvA7 * ((uint32(b) - 0x12) & 0xFF)) & 0xFF)
	}

	// S2: initial 16-byte key state (stored without the 0x4A XOR mask)
	k16 := make([]byte, 16)
	for i := 0; i < 16; i++ {
		k16[i] = t980[uIn16[i]] ^ t40a[p128[i]] ^ 0x20
	}

	// S3: populate 20x19 matrix (stored XORed with 0x495B1272)
	r11 := uint32(0xCEB0)
	m50 := uint32(0xABE3)
	di := uint32(0xA2C4)
	r9 := uint32(0xD61F)
	var mat [20][19]uint32
	for c := 0; c < 19; c++ {
		cPrev := (c - 1 + 19) % 19
		for r := 0; r < 20; r++ {
			diU := (di ^ 0x5362) & m16
			b0 := uint32(uIn16[(((diU^7)+2*diU)+9)&0xF])
			b1 := uint32(uIn16[(r11+4)&0xF])
			b2 := uint32(p128[(r9+5)&0x7F])
			b3 := uint32(p128[(m50&0x7F)^0x14])
			s := b0 | (b2 << 8) | (b1 << 16) | (b3 << 24)
			if r > 1 && c > 1 {
				prevRaw := mat[(r-1)%20][cPrev] ^ 0x495B1272
				s = (s + seedRotl32(prevRaw, 17) + 0x0E2FE5D9) & m32
			}
			mat[r][c] = s ^ 0x495B1272
			aIdx := (m50 ^ 0x896E) & m16
			bA := uint32(uIn16[(((aIdx^0xB)+2*(aIdx&3))+5)&0xF])
			bC := uint32(p128[(r11+0x73)&0x7F])
			r9 = (r9 + 0x0C00*s + 0x95D9*bA + 0xF194) & m16
			r11 = (r11 + 0x235F) & m16
			m50 = (m50 ^ 0xF1FA) & m16
			di = ((diU + 0x5C96*s + 0x5D84*bC + 0xE8D4) & m16) ^ 0x5362
		}
	}

	// S4: 19x20 matrix diffusion + conditional k16 updates
	for col := 0; col < 19; col++ {
		rcxOuter := uint32(0x728D + col)
		edxOuter := (rcxOuter + 0xA0EDB992) & m32
		for row := 0; row < 20; row++ {
			r15Loop := uint32(0x4BFE + row)
			m40 := r9
			diX := (di ^ 0x5362) & m16
			srcR := ((uint32(row) ^ diX) & m16) % 20
			r12 := r9 & m16
			add := uint32(0)
			if r12 < 0x25FB {
				add = 0x10000
			}
			srcC := ((r12 + add + edxOuter + 0x5F11ADE6) & m32) % 19
			rotVal := seedRotr32(mat[srcR][srcC]^0x495B1272, 17)
			netRot := (0x39C273B6 - rotVal) & m32

			r11W := r11 & m16
			r15Flag := uint32(0)
			if r11W < 0x4BEC {
				r15Flag = 0x10000
			}
			bT980 := uint32(t980[uIn16[(r11W+4)&0xF]])
			eaxN := ((mat[row][col] ^ 0x495B1272) +
				(bT980 ^ 0xE28808CB) -
				2*((bT980^0x42)&0x56) +
				netRot) & m32
			r11Val := (eaxN + 0x1D33B549) & m32
			r13 := r11Val ^ 0x495B1272
			mat[row][col] = r13

			r8 := r11
			bU1 := uint32(uIn16[(r12+0x5F11ADE5)&0xF])
			edxU1 := ((bU1 ^ 0xFEBFBD77) + 2*(bU1&0x77)) & m32

			si50 := (m50 ^ 0x7894) & m16
			r12_50 := (si50 ^ 0xDA947F37) & m32
			r10_50m := si50 & 0x7F37
			bU2 := uint32(t770[uIn16[(r12_50+2*r10_50m+9)&0xF]])
			ecxU2 := ((bU2 ^ 0x76DFED76) + 2*((bU2^8)&0x3C)) & m32
			ecxS := (0x2FDD*ecxU2 +
				0x2656*edxU1 +
				((0x1F3B0 * r11Val) & 0xFC0) +
				((0xF9D8 * r11Val) ^ 0x87E6) +
				0x5754) & m32
			esiS := ((ecxS ^ 0x6BEF) + diX + 2*(ecxS&0xFFFFEBEF)) & m32
			di = ((esiS + 0x1142) & m16) ^ 0x5362

			cxDi := (di ^ 0x5362) & m16
			m98 := cxDi & 0xAB57
			m58 := (cxDi ^ 0x1FCBAB57) & m32
			bP1 := uint32(p128[(m58+2*m98+0x29)&0x7F])
			ecxP1 := ((bP1 ^ 0x79F33DFD) + 2*(bP1&0xFFFFFFFD)) & m32

			bP2 := uint32(t116[p128[(r12_50+2*r10_50m+0x49)&0x7F]])
			edxP2 := ((bP2 ^ 0xB6F8) + 2*((bP2^6)&0xFFFFFFEE)) & m32
			r14N := (0xC06B*edxP2 +
				0xC686*ecxP1 +
				((0x4E72 * r11Val) & 0x9F9C) +
				((0x2739 * r11Val) ^ 0xCFCE) +
				0x1A4A) & m32
			r11N := ((r14N ^ 0x7D7F) + m40) & m32

			tIn := (r11W + r15Flag + 0x3163914) & m32
			bT116 := uint32(t116[(((tIn&0xFF)-((2*tIn)&0x16E)+0x4D7E04B7)^0x4D7E04B7)&0xFF])
			r8 = (r8 - r15Loop + ((bT116 ^ 0xFFFFC207) & m32) - ((2 * (bT116 ^ 6)) & 0xFFFFFFDC) + 0xFFFFB686) & m16

			bT98f := uint32(t98f[(r12_50+2*r10_50m+0xC9)&0xFF])
			edi98 := (((bT98f ^ 0x7A17) + rcxOuter) + 2*((bT98f^0x60)&0x73)) & m32
			ecx98 := (((edi98 + 0xFFFFEFC0) - ((2*edi98 + 0xFFFF6222) & 0xFFFF9422) + 0xB62) ^ m50) & m32
			m50 = (ecx98 ^ 0x4A11) & m16
			cxCmp := (ecx98 ^ 0x3285) & m16
			r14Nm := r14N & 0xFFFFFD7F
			dxCmp := (r11N + 2*r14Nm + 0x2840) & m16

			if dxCmp >= cxCmp {
				kIdx := (m58 + 2*m98 + 9) & 0xF
				cB := (r13 & 0xFF) ^ 0x94
				cB = ((cB - ((2 * cB) & 0xFFFFFFF2) + 0x36F9) ^ 0x14DF) & m32
				cB = ((cB - ((2 * cB) & 0x42B8) + 0x91E755C) ^ 0x91E579C) & 0xFF
				k16[kIdx] = byte(uint32(k16[kIdx]) + (uint32(tcc8[cB]) ^ 0x16))
			}

			r9 = (r11N + 2*r14Nm + 0x4E3B) & m16
			r11 = r8
		}
	}

	// S5: 98 iterations of matrix-drop random walks
	for it := 0; it < 98; it++ {
		r12 := uint32(0x3B79 + it)
		bP1 := uint32(p128[(r11+0x14)&0x7F])
		r8 := (m50 ^ 0x7894) & m16
		r10d := ((r8 ^ 0x4B7FB7E7) + 2*(r8&0xB7E7)) & m32
		r15d := (r10d + 0x19) & m32
		dl := bP1 ^ uint32(t442[p128[r15d&0x7F]])
		dl = (((((2 * dl) & 0x7A) ^ 0xED) + (dl ^ 9) + 0x3E) ^ 0x3D) & 0xFF
		di = (di ^ ((dl - ((2 * dl) & 0x74) + 0x3E3A) & m32)) & m32
		mB0 := di

		bU1 := uint32(uIn16[(di&0xF)^8])
		tB6 := uint32(tb64[uIn16[(r9+5)&0xF]])
		edx := (((bU1 ^ 0x17F6) + 2*(bU1&0xF6)) + (tB6 ^ 0x509B) - 2*((tB6^0x1B)&0x5F)) & m32
		edx = (edx + 0xFFFF976A - ((2*edx + 0xFFFF2ED4) & 0xFFFFE192) + 0x70C9) & m32
		r9d := ((r9 + 0xFFFFDA05) ^ edx) & m32
		edx = (r9d ^ 0x70C9) & m32
		edi := (edx - 2*((r9d&2)^(edx&0x5E7F)) + 0x5E7D) & m32
		m40 := edi

		t770v := uint32(t770[(((r15d&0xFF)-((2*r10d+0x32)&0x192)+0x5B7F38C9)^0x5B7F38C9)&0xFF])
		dSq := uint32(it*it) & m32
		edx = ((dSq ^ 0x6FFF) + r11 + 2*(dSq&0xFFFFEFFF) + (t770v ^ 0xFFFFFD24) + 2*((t770v^0x4A)&0x6E)) & m32
		r15S := (edx - ((2*edx + 0xFFFF8D50) & 0xFFFFF218) + 0xFFFFBFB4) & m32

		ax := ((((r12 + 0x87) & 0xFF) - ((2*r12 + 0x10E) & 0x1B8) + 0x3CDC) ^ 0x3CDC) & m16
		t44 := uint32(t442[ax&0xFF])
		eax := ((t44 ^ 0xFFFFA23B) + r8 - ((2 * (t44 ^ 9)) & 0xFFFFFF9A)) & m32
		r8N := (eax + 0x5DCE - ((2*eax + 0xBB9C) & 0xFFFFC598) + 0x62CC) & m32

		r8U := (r8N ^ 0x62CC) & m16
		r12R := (r8U ^ 0xFDFF4FEF) & m32
		aR := r8U & 0x4FEF
		row := ((r12R + 2*aR + 0x200B011) & m32) % 20

		ediU := (edi ^ 0x5E7D) & m16
		edxC := (ediU ^ 0x53FDFD5D) & m32
		ediCm := ediU & 0xFD5D
		col := ((edxC + 2*ediCm + 0xAC0202A3) & m32) % 19

		cTmp := (edxC + 2*ediCm) & m32
		cx := uint32(t770[((((cTmp+0xA3)&0xFF)-((2*cTmp+0x146)&0x1F0)+0x16243AF8)^0x16243AF8)&0xFF]) ^ 0x4A
		mB0 = (mB0 ^ ((cx - ((2 * cx) & 0xFFFFFFF6) + 0x48FB) & m32)) & m32

		cx = (r15S & 0xFF) ^ 0xDA
		cx = ((cx - ((2 * cx) & 0x170) + 0x51B8) ^ 0xFFFFB168) & m32
		cx = ((cx - ((2 * cx) & 0x7332) + 0xFFFFB999) ^ 0x599F) & m16
		ax1 := uint32(t116[cx&0xFF]) ^ 0x16
		r12K := (ax1 - 2*(ax1&0x6C) + 0x146C) & m32

		cR := (r12R + 2*aR) & m32
		cx2 := uint32(t98f[((((cR+0x11)&0xFF)-((2*cR+0x22)&0x30)+0x51B04F18)^0x51B04F18)&0xFF]) ^ 0x64
		edi2 := ((cx2 - 2*(cx2&0x4D) + 0x264D) ^ r15S) & m32

		cx = (mB0 & 0xFF) ^ 0xE5
		cx = ((cx - ((2 * cx) & 0xFFFFFFEA) + 0xFFFFBDF5) ^ 0x3CF7) & m32
		cx = ((cx - ((2 * cx) & 0xC3A) + 0xFFFFEE1D) ^ 0x6F59) & m16
		cx = uint32(t442[cx&0xFF]) ^ 9
		edxM50 := (cx - 2*(cx&0x4F) + 0xE4F) & m32

		m88 := mat[row][col]

		cx = (edi2 & 0xFF) ^ 0x6A
		cx = ((cx - ((2 * cx) & 0xFFFFFFFA) + 0xFFFFB9FD) ^ 0x6BFD) & m32
		cx = ((cx - ((2 * cx) & 0x2056) + 0xFFFFB02B) ^ 0x6200) & m16
		tCC := uint32(tcc8[cx&0xFF])
		eax = ((tCC ^ 0x42E2) - r12 - ((2 * (tCC ^ 2)) & 0x16) + (edi2 ^ 0x5F41) + 0xFFFFF885) & m32
		edi3 := ((eax ^ 0x5BFF) + 2*(eax&0xFFFFDBFF)) & m32
		r11New := (edi3 + 0xFFFFEFED) & m32

		tB62 := uint32(tb64[ax&0xFF])
		eax2 := (((edxM50 ^ r8N) ^ 0x6C83) + (tB62 ^ 0x5BC8) + 2*((tB62^0x33)&0xFFFFFFF3)) & m32
		m50New := ((eax2 + 0xFFFFA40D) & m16) ^ 0x7894
		edxK := (m50New ^ mB0) & m32
		diNew := (edxK ^ 0xC6E1) & m32

		m50U := (m50New ^ 0x7894) & m16
		r11W := r11New & m16
		r12Val := (((r12K ^ m40) ^ 0x4A11) - edi3 + 0x7A32) & m32
		add := uint32(0)
		if r11W < 0x4BEC {
			add = 0x10000
		}
		eaxMod := ((m50U ^ 0x5FBFDFFF) + r11W + add + 2*(m50U&0xDFFF) + 0xA03FD415) & m32
		r9New := ((r12Val ^ 0xFFFFE7FF) + 2*(r12Val&0xFFFFE7FF) + 0x3DFC) & m32

		if eaxMod%22 == 0 {
			al := ((r12Val ^ 0xFFFFE7FF) + 2*(r12Val&0xFFFFE7FF)) & 0xFF
			al = (al - ((2*al + 2) & 0xD2) + 0x6A) & 0xFF
			kIdx := (edxK & 0xF) ^ 3
			k16[kIdx] ^= byte(al ^ 0x69)
		}

		di = diNew & m16
		r9 = r9New & m16
		r11 = r11New & m16
		m50 = m50New & m16

		if row < 19 {
			curR := int(row)
			curC := int(col)
			m60 := m88 ^ 0x495B1272
			axT := (m88 & 0x1F) ^ 0xF
			axT = ((axT - ((2 * axT) & 0xFFFFFFF4) + 0x339AF5A) ^ 0x139ED5B) & m32
			r13Flag := (axT - ((2 * axT) & 0x8436) + 0x61DCDE1B) & m32
			for curR < 19 {
				oldC := curC
				newC := 0
				if curC == 0 {
					axC := (m60 + 1) & m32
					axC = ((axC ^ 0x4D9B37FF) + 2*(axC&0xCD9B37FF) + 0x367F19C6) & m32
					diU := (di ^ 0x5362) & m16
					bp := uint32(p128[(((diU^0x47)+2*(diU&7))+0x39)&0x7F])
					axC = ((bp ^ 0x7BE5AE3B) + axC + 2*(bp&0x3B)) & m32
					if ((axC * 0xAAAAAAAB) & m32) < 0x55555556 {
						newC = 1
					}
				} else if curC == 18 {
					m50U := (m50 ^ 0x7894) & m16
					alC := ((m88 + 1) - uint32(p128Raw[(((m50U^0x5F)+2*(m50U&0x1F))+0x21)&0x7F])) & 1
					if alC == 0 {
						newC = 17
					} else {
						newC = 18
					}
				} else {
					if m60%12 == 0 {
						cl := ((((2 * m88) & 0x4E) ^ 0x44) + ((m88 & 0xFF) ^ 0xD5) + 0x57) & 0xFF
						m50U := (m50 ^ 0x7894) & m16
						kIdx := (((m50U ^ 0xE) + 2*(m50U&6)) + 2) & 0xF
						k16[kIdx] = byte(uint32(k16[kIdx]) + cl)
					}
					bu := uint32(uIn16[(r11+4)&0xF])
					axC := ((bu ^ 0xEFEFFBFB) + ((m60 + 0x10100405) & m32) + 2*(bu&0xFFFFFFFB)) & m32
					axC = ((axC ^ 0x5B3FF7BE) + 2*(axC&0xDB3FF7BE) + 0xA4C00842) & m32
					newC = curC + int(axC%3) - 1
				}
				vCur := mat[curR][oldC]
				vNxt := mat[curR+1][newC]
				r8New := (r11 + (vCur ^ 0x6C9D) + (((2 * vCur) & 0xFFFFFDDE) ^ 0x24C4) + 0x58BA) & m32
				r11T := ((m50 ^ 0x7894) + (vNxt ^ 0xFFFFCF4F) + (((2 * vNxt) & 0xFFFFBA7A) ^ 0x2060)) & m32
				r10T := (r11T + 0xFFFFA77F - ((2*r11T + 0xFFFF4EFE) & 0xFFFFF128)) & m32
				m50Next := (r10T + 0x7894) & m32
				diT := ((di ^ 0x5362) + (vCur ^ 0x616D) + (((2 * vCur) & 0xFFFFE63E) ^ 0x2424)) & m32
				diNext := ((diT + 0xFFFFE656) & m16) ^ 0x5362
				r9Next := (r9 + (vNxt ^ 0xF19) + (((2 * vNxt) & 0x3AD6) ^ 0x20C4) + 0xFFFFAE33) & m32

				if r13Flag == 0x63DC9C07 {
					kIdx := ((r10T + 0xFFFF9114) & 0xF) ^ 4
					dlK := ((((2 * diNext) & 6) ^ 0xFB) + ((diNext & 0xFF) ^ 0x1E)) & 0xFF
					k16[kIdx] = byte(uint32(k16[kIdx]) + dlK + 0x85)
				}

				mat[curR][oldC] = vNxt
				di = diNext & m16
				r9 = r9Next & m16
				r11 = r8New & m16
				m50 = m50Next & m16
				curR++
				curC = newC
			}
			mat[19][curC] = m88
		} else {
			mat[19][col] = m88
		}
	}

	// S6: 32 random cell swaps
	for iter := 0; iter < 32; iter++ {
		diU := (di ^ 0x5362) & m16
		ax := uint32(uIn16[(((diU^9)+2*(diU&1))+7)&0xF])
		ax = (((ax - 2*(ax&0x6C) + 0x4A6C) ^ 0xFFFFF081) + 1) & m32
		r9 = (r9 + (ax ^ 0x5BE9) + 2*(ax&0xFFFFDBE9) + 0xFFFFA417) & m16
		r8Flag := uint32(0)
		if r9 < 0x25FB {
			r8Flag = 0x10000
		}
		p1 := uint32(p128[(r9+0x639A6F85)&0x7F])
		r15 := ((diU - p1) & m16) ^ 0x5362
		u2 := uint32(uIn16[(r11+4)&0xF])
		ax = ((u2 ^ 0x6CBE) + 2*(u2&0xBE)) & m32
		ax = (ax - ((2*ax + 0x21F4) & 0xFFFF8D18) + 0x5786) & m32
		m50 = (m50 ^ ax) & m16

		si50 := (m50 ^ 0x3E18) & m16
		bx50 := (si50 ^ 0x7EAEFFF7) & m32
		si50m := si50 & 0xFFFFFFF7
		p2 := uint32(p128[(bx50+2*si50m+9)&0x7F])
		ax = (p2 - 2*(p2&0x4B) + 0x1F4B) & m32
		r11T := ((r11 + 0xFFFFB414) ^ ax) & m32
		r12T := (r11T ^ 0xFFFFF4B4) & m32
		r11M := (((2 * r11T) & 0xFFFFD7FE) ^ 0x1696) & m32
		r1 := int(((r11M + r12T + 0x1401) & m16) % 20)
		esiC1 := (bx50 + 2*si50m + 0x81510009) & m32
		c1 := int(esiC1 % 19)
		r2 := int(((r15 ^ 0x5362) & m16) % 20)
		c2 := int(((r9 + r8Flag + 0xFFFFDA05) & m32) % 19)
		v1 := mat[r1][c1]
		mat[r1][c1] = mat[r2][c2]
		mat[r2][c2] = v1
		m50 = (m50 ^ 0x468C) & m16
		if esiC1%12 == 0 {
			kIdx := (v1 & 0xF) ^ 2
			sil := ((((2 * r15) & 0xB4) ^ 0x84) + ((r15 & 0xFF) ^ 0x38)) & 0xFF
			k16[kIdx] = byte(uint32(k16[kIdx]) + sil + 0x1E)
		}
		di = r15
		r11 = (r11M + r12T + 0x5FED) & m16
	}

	// S7: 48 rounds of matrix extraction into k16
	rsiS7 := uint32(0x38CA8BB5)
	m68 := uint32(0x461DE85D)
	m38 := uint32(0x39A47953)
	for it := 0; it < 48; it++ {
		r80 := (uint32(it) + 0xDEB97DEE) & m32
		r120 := (uint32(it) + 0x4CB15CA4) & m32
		var rdi90, r1268, tFinal uint32
		if ((r120 - m50) & 1) == 0 {
			t1 := uint32(t980[uIn16[(m38+r120+9)&0xF]])
			rdi90 = ((t1 ^ 0xBFFFEFDF) + 2*((t1^0x20)&0xFFFFFFBD) + 0x6EFFF668) & m32
			t2 := uint32(t40a[uIn16[(m38+r120+m68+0xC)&0xF]])
			axT2 := ((t2 ^ 0x39EEF91D) + 2*((t2^0x42)&0x5F)) & m32
			m38 = (axT2 + 0xFFB57FF4) & m32
			t3 := uint32(t770[p128[(rsiS7+r120+m38+0x55)&0x7F]])
			siT3 := ((t3 ^ 0xC63FFF15) + 2*((t3^0x4A)&0x5F)) & m32
			r1268 = (siT3 + 0x7FDDE8FE) & m32
			tFinal = uint32(t116[p128[(axT2+r120+0xFFB57FF4+rdi90+2*siT3+0x26)&0x7F]])
		} else {
			t1 := uint32(t98f[uIn16[(rsiS7+r120+7)&0xF]])
			r8T1 := ((t1 ^ 0xAEFFEFD9) + 2*((t1^0x24)&0xFFFFFFBD)) & m32
			rdi90 = (r8T1 + 0x7FFFF668) & m32
			t2 := uint32(t442[uIn16[(m38+r120+3*m68+2)&0xF]])
			m38 = ((t2 ^ 0xBFEEFBF2) + 2*((t2^9)&0xFFFFFFFB) + 0x79B57D58) & m32
			t3 := uint32(tb64[p128[(rsiS7+r120+rdi90+5)&0x7F]])
			r1268 = ((t3 ^ 0xD6DDECE4) + 2*((t3^0x1B)&0xFFFFFFDF) + 0x6F3FFB7E) & m32
			tFinal = uint32(tcc8[p128[(r120+r8T1+0x7FFFF668+m38+r1268+7)&0x7F]])
		}

		mA0 := ((tFinal ^ 0x3CCEFBA1) + 2*((tFinal^0x16)&0xFFFFFFB7)) & m32
		rsiS7 = (mA0 + 0xFBFB8FFE) & m32

		tB1 := uint32(t980[uIn16[(rdi90+0xB)&0xF]])
		tmpR11 := (r11 + (tB1 ^ 0xFFFF9D9C) + 2*((tB1^0x62)&0xFFFFFFFE)) & m32
		m80 := (tmpR11 + 0x7F7E) & m32
		r11 = (tmpR11 + 0x6202) & m16

		m68 = r1268
		rawP := uint32(p128Raw[(r1268+0x23)&0x7F])
		dl := ((0xA7*rawP + 0x12) & 0xFF) ^ 4
		cl := (((((0xB2*rawP + 0x1A) & 0x3C) ^ 0xCB) + dl + 0x1F) ^ 0x1E) & 0xFF
		tB2 := uint32(t40a[cl])
		edi50 := ((m50 ^ 0x7894) + (tB2 ^ 0xFFFFD06A) - ((2 * (tB2 ^ 0x42)) & 0xFFFFFFAE)) & m32
		m50 = ((edi50 + 0x2FD8) & m16) ^ 0x7894

		bx := uint32(t770[uIn16[(m38+0xD)&0xF]]) ^ 0x4A
		r13Di := (di ^ ((bx - 2*(bx&0x74) + 0x6F74) & m32)) & m32

		bP4 := uint32(p128[(mA0+0x49)&0x7F])
		tB4 := uint32(t116[(((bP4^0x4D)-((2*bP4)&0x24)+0x12)^0x12)&0xFF])
		tmpR9 := (r9 + (tB4 ^ 0xFFFFCCE1) + 2*((tB4^0x16)&0xFFFFFFF7)) & m32
		r15S := (tmpR9 + 0x7F7D) & m32
		m40 := (tmpR9 + 0x3309) & m32
		r9 = m40 & m16

		kIdx := (r80 + 2) & 0xF
		m5 := it % 5
		if m5 == 0 {
			r13X := (r13Di ^ 0x3C16) & m32
			ax := (r13X - m80 + 0x6968) & m32
			dx := ((ax ^ 0xFFFFF6B6) + r13X + 2*(ax&0xFFFFF6B6)) & m32
			r13N := ((dx + 0x94A) & m16) ^ 0x5362

			v0 := mat[((r80+0x21468213)&m32)%20][int(((m38-0x39A47953)&m32)%19)]
			v1 := mat[int(((r80+0x214682E7)&m32)%20)][int(((m68-0x461DE85D)&m32)%19)]
			v2 := mat[int(((0x2CD*r120+0x333F88AD)&m32)%20)][int(((mA0+0xC3310449)&m32)%19)]
			v3 := mat[int(((7*r120+0xE726778D)&m32)%20)][int(((rdi90+0xD10019DB)&m32)%19)]

			bx := (r13N ^ 0x5362) & m16
			ediK := ((bx ^ 0xFE) + r11 + 2*(bx&0x7E) +
				((v0 & 0xFF) ^ 0xDFF8BF88) + (((2 * v0) & 0x1F4) ^ 0xE4) +
				(((v1 >> 8) & 0xFF) ^ 0x1BFBBDAD) + (((v1 >> 7) & 0x17E) ^ 0x24) +
				((v2 >> 16) ^ 0xDBCDBEAA) + (((v2 >> 15) & 0xE2) ^ 0xA2) +
				((v3 >> 24) ^ 0xFE) + (((v3 >> 23) & 0x6E) ^ 2)) & m32
			dil := (ediK + 0xB5) & 0xFF
			k16[kIdx] = byte(uint32(k16[kIdx]) + dil)

			di = r13N & m16
			cx50 := (m50 ^ 0x7894) & m32
			m50 = (cx50 - ((2*cx50 + 0xFFFFCB64) & 0xFFFFF128) + 0xFFFFDE46) & m16
		} else if m5 == 1 {
			v0 := mat[it%20][int(((rdi90+0xD10019DB)&m32)%19)]
			v1 := mat[int(((3*r120+0x19EBEA15)&m32)%20)][int(((m68-0x461DE85D)&m32)%19)]
			r10V := ((v0 ^ 0x495B1272) + ((v1 >> 8) ^ 0x1B5AC29) + (((v1 >> 7) & 0x1F9EE76) ^ 0x90A624) + 0xFE0308C5) & m32
			v2 := mat[int(((r80+0x21468217)&m32)%20)][int(((m38+0xC65B86AD)&m32)%19)]
			v3 := mat[int(((0x97*r120+0xC3625B4B)&m32)%20)][int(((mA0+0xC3310449)&m32)%19)]
			ax := (r11 + ((v2 >> 16) ^ 0xCF) + ((v3 >> 24) ^ 0xA3) +
				(((v2 >> 15) & 0x5528) ^ 0x20) + (((v3 >> 23) & 0xD4) ^ 0x90) +
				(r10V ^ 0xFE) + 2*(r10V&0x7E)) & m32
			al := (ax + 0x98) & 0xFF
			k16[kIdx] = byte(uint32(k16[kIdx]) + al)
			r9 = (m40 + m80 + 0xFFFF9698) & m16
			cxDi := (r13Di ^ 0xFFFFC4CB) & m32
			di = ((cxDi + 1) & m16) ^ 0x5362
		} else if m5 == 2 {
			r950 := (m50 ^ 0x7894) & m32
			ax50 := (r950 + r15S) & m32
			rRow := it % 20
			v0 := mat[rRow][int(((rdi90+0xD10019DB)&m32)%19)]
			v1 := mat[rRow][int(((m38-0x39A47953)&m32)%19)]
			axV := ((v0 ^ 0x495B1272) + ((v1 >> 8) ^ 0xE7F5E6F3) + (((v1 >> 7) & 0x1797BC2) ^ 0x103200) + 0x1843421F) & m32
			v2 := mat[int(((17*r120+0xE838D9C8)&m32)%20)][int(((mA0+0xC3310449)&m32)%19)]
			v3 := mat[int(((r80+0x21468275)&m32)%20)][int(((m68-0x461DE85D)&m32)%19)]
			m50 = ((ax50 + 0xFFFF8D91) & m16) ^ 0x7894
			si50 := (m50 ^ 0x7894) & m16
			axK := ((si50 ^ 0xB5) + 2*(si50&0x35) +
				((v2 >> 16) ^ 0xE3) + ((v3 >> 24) ^ 0xB7) +
				(((v2 >> 15) & 0x1CF70) ^ 0x30) + (((v3 >> 23) & 0xFC) ^ 0x90) +
				(axV ^ 0xB7) + 2*(axV&0x37)) & m32
			al := (axK + 0xDE) & 0xFF
			k16[kIdx] = byte(uint32(k16[kIdx]) + al)
			di = (r13Di ^ (uint32(it) ^ 0x493A) ^ 0x264E) & m16
			r11 = (m80 + 0xFFFFE285) & m16
		} else {
			v0 := mat[it%20][int(((m68-0x461DE85D)&m32)%19)]
			cxR := (2*r80 + 0x428D0424) & m32
			bxR := (((cxR ^ 0x7FC5FBFE) + 2*(cxR&0xFFC5FBFE) + 0x803A0409) & m32) % 20
			v1 := mat[int(bxR)][int(((rdi90+0xD10019DB)&m32)%19)]
			r8V := ((v0 ^ 0x495B1272) + ((v1 >> 8) ^ 0x4FA4A566) + (((v1 >> 7) & 0x1DBFCE8) ^ 0x92B420) + 0xB012018C) & m32
			v2 := mat[int(((7*r120+0xE7267812)&m32)%20)][int(((mA0+0xC3310449)&m32)%19)]
			v3 := mat[int(((0x39*r120+0xEC82603B)&m32)%20)][int(((m38-0x39A47953)&m32)%19)]
			cxD := ((m80 - 0x6968) ^ 0xFFFF97FA) & m32
			siD := (((2*m80 + 0xFFFF2D30) & 0xFFFF9FDE) ^ 0xFFFF900A) & m32
			axD := (((siD + cxD + 0xFFFFB011) ^ r13Di) ^ 0x3C16) & m16
			axK := ((axD ^ 0xFD) + 2*(axD&0x7D) +
				((v2 >> 16) ^ 0x84) + ((v3 >> 24) ^ 0xA7) +
				(((v2 >> 15) & 0x1DFBE) ^ 0xB6) + (((v3 >> 23) & 0xDC) ^ 0x90) +
				(r8V ^ 0xEB) + 2*(r8V&0x6B)) & m32
			al := (axK + 0x4B) & 0xFF
			k16[kIdx] = byte(uint32(k16[kIdx]) + al)
			r11 = (siD + cxD + 0xFFFFFBFD) & m16
			di = (r13Di ^ 0x6F74) & m16
			r9 = (r15S + 0x669F) & m16
		}
	}

	// S8: apply final 16-byte XOR tail
	out := make([]byte, 16)
	for i := 0; i < 16; i++ {
		out[i] = k16[i] ^ seedS8Tail[i]
	}
	return out
}

func seedPreCombine(s []byte) [14]byte {
	const m = uint32(0xFF)
	u := func(v byte) uint32 { return uint32(v) }
	s0, s1, s2, s3 := u(s[0]), u(s[1]), u(s[2]), u(s[3])
	s4, s5, s6, s7 := u(s[4]), u(s[5]), u(s[6]), u(s[7])
	s8, s9, s10, s11 := u(s[8]), u(s[9]), u(s[10]), u(s[11])
	s12, s13, s14, s15 := u(s[12]), u(s[13]), u(s[14]), u(s[15])
	cl := ((s0 - 0x73) ^ ((0xA7*s14 + 0x12) & m)) & m
	r14Base := (0x59 * ((s6 - s2) & m)) & m
	m168 := (0x59*((s4-s10)&m) + 0xEB) & m
	r9 := (0xA7*s9 + 0x12) & m
	m230 := (((0xA7*s15 + 0x12) & m) & r9) ^ 0x07
	sil := (((0xA7*s1 + 0x12) & m) ^ (r14Base ^ 0x15)) & m
	m140 := (cl + 0x5B) & m
	m4e0 := ((s0 + m140 + 0x32) & m) ^ 0x50
	cl2 := (((0xA7*s7 + 0x12) & m) ^ m4e0) & m
	m160 := cl2 ^ 0x2F
	m200 := sil ^ 0x7B
	m1a0 := ((0xA7*s6 + (m200 ^ 0x6E) + 0x12) & m) ^ 0x5B
	m188 := (0xA7 * ((s5 + s3) & m)) & m
	m1e8 := (((m188 + 0x24) & m) | ((0xA7*s13 + 0x12) & m)) ^ 0x50
	mB8 := (0xA7*((s12+s7)&m) + 0xBF) & m
	m238 := ((0xA7*s11 + mB8 + 0x2F) & m) ^ 0xEC
	m1b0 := ((r14Base + 0x5D) & m) ^ 0x2F
	m170 := (0xA7*s8 - mB8 + 0xAD) & m
	m1c8 := (m170*r9 + 0xFB) & m
	return [14]byte{
		byte(m168), byte(m140), byte(m4e0), byte(m160), byte(m200),
		byte(m188), byte(mB8), byte(m170), byte(m1c8), byte(m230),
		byte(m1a0), byte(m1e8), byte(m238), byte(m1b0),
	}
}

func seedAESECBDecrypt(key, block []byte) ([]byte, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(block)%aes.BlockSize != 0 {
		return nil, errors.New("classic: ECB block length must be multiple of 16")
	}
	out := make([]byte, len(block))
	for off := 0; off < len(block); off += aes.BlockSize {
		blk.Decrypt(out[off:off+aes.BlockSize], block[off:off+aes.BlockSize])
	}
	return out, nil
}

func expandSeedHalf2(key16, in16, uIn16, state384 []byte) ([]byte, error) {
	ct := make([]byte, 16)
	for i := 0; i < 16; i++ {
		ct[i] = seedTBase[3-(i&3)][key16[i]] ^ seedCTMask[i]
	}
	masterKey, err := seedAESECBDecrypt(seedKWrap, ct)
	if err != nil {
		return nil, err
	}
	dec384, err := seedAESECBDecrypt(masterKey, state384)
	if err != nil {
		return nil, err
	}
	s := make([]byte, 16)
	s[0] = byte((0xA7*uint32(in16[0]) + 0x85) & 0xFF)
	copy(s[1:], in16[1:16])
	out := make([]byte, 384)
	for blk := 0; blk < 24; blk++ {
		cm := seedPreCombine(s)
		m168, m140, m4e0, m160, m200 := cm[0], cm[1], cm[2], cm[3], cm[4]
		m188, mB8, m170, m1c8 := cm[5], cm[6], cm[7], cm[8]
		m230, m1a0, m1e8, m238, m1b0 := cm[9], cm[10], cm[11], cm[12], cm[13]
		off := 16 * blk
		var iv []byte
		if blk == 0 {
			iv = uIn16
		} else {
			iv = state384[off-16 : off]
		}
		var d [16]byte
		for i := 0; i < 16; i++ {
			d[i] = seedDTab[i][dec384[off+i]^iv[i]^0x12]
		}
		u := func(v byte) uint32 { return uint32(v) }
		m90 := byte((u(d[2]) + u(m140) + 0x77) & 0xFF)
		m80 := d[6] ^ m1b0
		mA0 := d[15]
		mA8 := byte((u(d[4]) + u(m170)) & 0xFF)
		mC8 := d[3]
		m100 := d[7] ^ m160
		m70 := d[11]
		m138 := d[10] ^ m1a0
		m88 := byte((u(d[14]) - u(m168) + 0x2A) & 0xFF)
		m150 := d[5] ^ m1e8
		r14 := byte((u(d[1]) - u(m1c8) + 0xFB) & 0xFF)
		r8 := byte((u(d[13]) - u(m188) + 0x53) & 0xFF)
		r15 := d[12] ^ m4e0
		m48 := s[10]
		o0 := byte((0x59*u(m48) + u(d[0]) + 0xEE) & 0xFF)
		mB8p := byte((u(mB8) + 0x65) & 0xFF)
		o8 := (d[8] ^ mB8p) ^ 0x49
		dl9 := d[9]

		out[off] = o0
		out[off+1] = r14
		out[off+2] = byte((u(m90) + 0x2E) & 0xFF)
		out[off+3] = byte(((u(mC8) ^ 0x34) + 0x0D) & 0xFF)
		out[off+4] = mA8
		out[off+5] = m150 ^ 0xF0
		out[off+6] = m80 ^ 0xA2
		out[off+7] = m100 ^ 0xFA
		out[off+8] = o8
		out[off+9] = dl9 ^ m200 ^ 0xF6
		out[off+10] = m138 ^ 0x96
		out[off+11] = m70 ^ m238 ^ 0xBE
		out[off+12] = r15 ^ 0x13
		out[off+13] = byte((u(r8) - 0x77) & 0xFF)
		out[off+14] = byte((u(m88) - 0x3F) & 0xFF)
		out[off+15] = mA0 ^ m230 ^ 0xD6

		s = []byte{
			byte(((u(r15) ^ 0xEC) + (u(m4e0) ^ 0x50) + 0x74) & 0xFF),
			byte((23*(u(dl9)^0x8C) + 0x62) & 0xFF),
			byte((23*(((u(m1b0)^0x2F)+(u(m80)^0xA2))&0xFF) + 0x62) & 0xFF),
			byte((23*(u(mC8)^0xCB) + 0x79) & 0xFF),
			byte((23*(((0xA7*u(m48)+0x12)&0xFF)^u(o0)) + 0x62) & 0xFF),
			byte((23*((u(m188)-u(r8))&0xFF) + 0x4F) & 0xFF),
			byte((23*(((u(m1a0)^0x5B)+(u(m138)^0x96))&0xFF) + 0x62) & 0xFF),
			byte((23*(((u(m160)^0x7F)+(u(m100)^0xFA))&0xFF) + 0x62) & 0xFF),
			byte((23*(u(mA8)&u(m170)) + 0x62) & 0xFF),
			byte((23*(u(r14)|((u(m1c8)+5)&0xFF)) + 0x62) & 0xFF),
			byte((23*((u(m168)-u(m88))&0xFF) + 0xEE) & 0xFF),
			byte((23*(u(m70)^0xD2) + 0x62) & 0xFF),
			byte((23*((u(o8)+u(mB8p))&0xFF) + 0x62) & 0xFF),
			byte((23*(((u(m1e8)^0x50)+(u(m150)^0x0F))&0xFF) + 0x79) & 0xFF),
			byte((23*((u(m90)+u(m140))&0xFF) + 0x57) & 0xFF),
			byte((23*(u(mA0)^0xD1) + 0x62) & 0xFF),
		}
	}
	return out, nil
}

// DeriveSeed derives the 384-byte Classic media VM seed from account fields and metadata.
func deriveSeed(x16, context384, key60 []byte, meta10Raw, meta18Raw uint64) ([]byte, error) {
	if len(x16) != 16 {
		return nil, errors.New("classic: x16 must be 16 bytes")
	}
	if len(context384) != 384 {
		return nil, errors.New("classic: context must be 384 bytes")
	}
	if len(key60) != 60 {
		return nil, errors.New("classic: descriptor key must be 60 bytes")
	}
	uIn16 := make([]byte, 16)
	for i, b := range x16 {
		uIn16[i] = byte((0xA7*uint32(b) + 0x12) & 0xFF)
	}
	key16 := deriveSeedKey16(uIn16, key60, meta10Raw, meta18Raw)
	return expandSeedHalf2(key16, x16, uIn16, context384)
}
