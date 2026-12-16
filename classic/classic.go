package classic

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

var (
	vidSPNSbox     [256]byte
	vidInvMLUT     [8][256]byte
	vidK0Blocks    [23][16]byte
	vidRKDeps      [176][2]uint16
	vidPerm        [304]int
	textMInvLuts   [8][256]byte
	audDRKUnpacked [176]struct {
		k0, k1 int
		tbl    int
		c0     byte
	}
	audPerm304 [304]int
)

func init() {
	for x := 0; x < 256; x++ {
		v := byte(((197 - 209*((x+38)&0xFF)) + 131*((x^18)*((x+38)&0xFF))) & 0xFF)
		v ^= byte((85 * sidsPow8(uint32(x), 6)) & 0xFF)
		vidSPNSbox[x] = v
	}
	for m := 0; m < 8; m++ {
		for x := 0; x < 256; x++ {
			y := byte(0)
			for b := 0; b < 8; b++ {
				if (x>>uint(b))&1 != 0 {
					y ^= vidMCols[m][b]
				}
			}
			vidInvMLUT[m][y] = byte(x)
		}
	}
	for i := 0; i < 23; i++ {
		copy(vidK0Blocks[i][:], vidK0Flat[16*i:16*i+16])
	}
	for j := 0; j < 176; j++ {
		vidRKDeps[j][0] = binary.LittleEndian.Uint16(vidRKDePSRaw[4*j : 4*j+2])
		vidRKDeps[j][1] = binary.LittleEndian.Uint16(vidRKDePSRaw[4*j+2 : 4*j+4])
	}
	for j := 0; j < 304; j++ {
		vidPerm[j] = int(binary.LittleEndian.Uint16(vidPermRaw[2*j : 2*j+2]))
	}
	rawLut := seedHex("7b6674e81fdc6c099a9b13be3879bccc2be6558b5bb08e0989950708ab51e47d3efa3ad87ec803ca0abf615a90a0dd5456613f34cefdd189a4feab5774e56926")
	for m := 0; m < 8; m++ {
		cols := [8]byte{}
		copy(cols[:], rawLut[8*m:8*m+8])
		for x := 0; x < 256; x++ {
			textMInvLuts[m][x] = vidMat8Apply(cols, byte(x))
		}
	}
	idx352 := audUnpack9Bit(audDRKSpecs396, 352)
	for i := 0; i < 176; i++ {
		audDRKUnpacked[i] = struct {
			k0, k1 int
			tbl    int
			c0     byte
		}{int(idx352[2*i]), int(idx352[2*i+1]), i & 7, audDRKC0176[i]}
	}
	ap := audUnpack9Bit(audPerm304Packed, 304)
	for i := 0; i < 304; i++ {
		audPerm304[i] = int(ap[i])
	}
}

func vidXtime(a byte) byte {
	if a&0x80 != 0 {
		return (a << 1) ^ 0x1B
	}
	return a << 1
}

func vidGMul(a, b byte) byte {
	var p byte
	for i := 0; i < 8; i++ {
		if b&1 != 0 {
			p ^= a
		}
		a = vidXtime(a)
		b >>= 1
	}
	return p
}

func vidMCWord(w uint32) uint32 {
	b0, b1, b2, b3 := byte(w>>24), byte(w>>16), byte(w>>8), byte(w)
	return uint32(vidGMul(b0, 2)^vidGMul(b1, 3)^b2^b3)<<24 |
		uint32(b0^vidGMul(b1, 2)^vidGMul(b2, 3)^b3)<<16 |
		uint32(b0^b1^vidGMul(b2, 2)^vidGMul(b3, 3))<<8 |
		uint32(vidGMul(b0, 3)^b1^b2^vidGMul(b3, 2))
}

func vidIMCWord(w uint32) uint32 {
	b0, b1, b2, b3 := byte(w>>24), byte(w>>16), byte(w>>8), byte(w)
	return uint32(vidGMul(b0, 14)^vidGMul(b1, 11)^vidGMul(b2, 13)^vidGMul(b3, 9))<<24 |
		uint32(vidGMul(b0, 9)^vidGMul(b1, 14)^vidGMul(b2, 11)^vidGMul(b3, 13))<<16 |
		uint32(vidGMul(b0, 13)^vidGMul(b1, 9)^vidGMul(b2, 14)^vidGMul(b3, 11))<<8 |
		uint32(vidGMul(b0, 11)^vidGMul(b1, 13)^vidGMul(b2, 9)^vidGMul(b3, 14))
}

func vidAES128Expand(key []byte) [11][4]uint32 {
	sbox := keybagAESSBox
	rcon := [10]byte{0x01, 0x02, 0x04, 0x08, 0x10, 0x20, 0x40, 0x80, 0x1B, 0x36}
	var w [44]uint32
	for i := 0; i < 4; i++ {
		w[i] = binary.BigEndian.Uint32(key[4*i : 4*i+4])
	}
	for i := 4; i < 44; i++ {
		t := w[i-1]
		if i%4 == 0 {
			t = (t << 8) | (t >> 24)
			t = uint32(sbox[t>>24])<<24 | uint32(sbox[(t>>16)&0xFF])<<16 | uint32(sbox[(t>>8)&0xFF])<<8 | uint32(sbox[t&0xFF])
			t ^= uint32(rcon[i/4-1]) << 24
		}
		w[i] = w[i-4] ^ t
	}
	var rk [11][4]uint32
	for r := 0; r < 11; r++ {
		for j := 0; j < 4; j++ {
			rk[r][j] = w[4*r+j]
		}
	}
	return rk
}

func vidAES128EqDecSchedule(key []byte) [11][4]uint32 {
	rk := vidAES128Expand(key)
	var out [11][4]uint32
	out[0] = rk[0]
	for r := 1; r < 10; r++ {
		for j := 0; j < 4; j++ {
			out[r][j] = vidIMCWord(rk[r][j])
		}
	}
	out[10] = rk[10]
	return out
}

func vidBswap32(w uint32) uint32 {
	return (w&0xFF)<<24 | (w&0xFF00)<<8 | (w&0xFF0000)>>8 | (w >> 24)
}

func vidMat8Apply(cols [8]byte, x byte) byte {
	var out byte
	for i := 0; i < 8; i++ {
		if (x>>uint(i))&1 != 0 {
			out ^= cols[i]
		}
	}
	return out
}

func vidApplyUniform8(cols [8]byte, w uint32) uint32 {
	return uint32(vidMat8Apply(cols, byte(w>>24)))<<24 |
		uint32(vidMat8Apply(cols, byte(w>>16)))<<16 |
		uint32(vidMat8Apply(cols, byte(w>>8)))<<8 |
		uint32(vidMat8Apply(cols, byte(w)))
}

func vidApplyDiag8(mats [4][8]byte, w uint32) uint32 {
	return uint32(vidMat8Apply(mats[0], byte(w>>24)))<<24 |
		uint32(vidMat8Apply(mats[1], byte(w>>16)))<<16 |
		uint32(vidMat8Apply(mats[2], byte(w>>8)))<<8 |
		uint32(vidMat8Apply(mats[3], byte(w)))
}

func vidDeriveRKSFromSeed(seed384 []byte) [11][4]uint32 {
	d80 := make([]byte, 400)
	copy(d80[:384], seed384)
	sbox := vidSPNSbox
	c1 := vidC1
	for k := 1; k < 24; k++ {
		var kCur [16]byte
		if k == 1 {
			p0 := seed384[0]
			for i := 0; i < 16; i++ {
				v := p0
				if i != 0 {
					v = p0 ^ seed384[i]
				}
				kCur[i] = v ^ c1[i]
			}
			copy(d80[384:400], kCur[:])
		} else {
			off := 16 * (k - 1)
			pk0 := vidK0Blocks[k-2]
			for i := 0; i < 16; i++ {
				kCur[i] = seed384[off+i] ^ pk0[i]
			}
		}
		var rks [8][16]byte
		rks[0] = vidK0Blocks[k-1]
		rks[1] = kCur
		for r := 0; r < 6; r++ {
			var nk [16]byte
			for i := 0; i < 16; i++ {
				nk[i] = byte(uint32(kCur[(i+7)&15]^kCur[(i+10)&15]) + uint32(kCur[(i+6)&15]) - uint32(kCur[(i+3)&15]))
			}
			kCur = nk
			rks[2+r] = nk
		}
		base := 16 * k
		var s [16]byte
		copy(s[:], seed384[base:base+16])
		for r := 0; r < 7; r++ {
			rk := rks[r]
			var x [16]byte
			for i := 0; i < 16; i++ {
				x[i] = s[i] ^ rk[i]
			}
			s[0] = sbox[x[0]^x[4]^x[8]]
			s[1] = sbox[x[4]^x[12]]
			s[2] = sbox[x[8]^x[12]]
			s[3] = sbox[x[12]]
			s[4] = sbox[x[1]^x[5]^x[9]]
			s[5] = sbox[x[5]^x[13]]
			s[6] = sbox[x[9]^x[13]]
			s[7] = sbox[x[13]]
			s[8] = sbox[x[2]^x[6]^x[10]]
			s[9] = sbox[x[6]^x[14]]
			s[10] = sbox[x[10]^x[14]]
			s[11] = sbox[x[14]]
			s[12] = sbox[x[3]^x[7]^x[11]]
			s[13] = sbox[x[7]^x[15]]
			s[14] = sbox[x[11]^x[15]]
			s[15] = sbox[x[15]]
		}
		rk7 := rks[7]
		for i := 0; i < 16; i++ {
			d80[base+i] = s[i] ^ rk7[i]
		}
	}
	baseRK := vidBaseRK
	rkBytes := make([]byte, 176)
	for j := 0; j < 176; j++ {
		i1, i2 := int(vidRKDeps[j][0]), int(vidRKDeps[j][1])
		v := baseRK[j] ^ d80[i1]
		if i2 != 0 {
			v ^= d80[i2]
		}
		rkBytes[j] = vidInvMLUT[j&7][v]
	}
	var rksWords [11][4]uint32
	for r := 0; r < 11; r++ {
		for j := 0; j < 4; j++ {
			rksWords[r][j] = binary.BigEndian.Uint32(rkBytes[16*r+4*j : 16*r+4*j+4])
		}
	}
	return rksWords
}

func vidAESCBCDecrypt(iv16, body320 []byte, rks [11][4]uint32) []byte {
	td0, td1, td2, td3 := &keybagTD[0], &keybagTD[1], &keybagTD[2], &keybagTD[3]
	isb := keybagAESISBox
	rk10 := rks[10]
	rk0 := rks[0]
	p0 := binary.BigEndian.Uint32(iv16[0:4])
	p1 := binary.BigEndian.Uint32(iv16[4:8])
	p2 := binary.BigEndian.Uint32(iv16[8:12])
	p3 := binary.BigEndian.Uint32(iv16[12:16])
	out := make([]byte, 320)
	for off := 0; off < 320; off += 16 {
		c0 := binary.BigEndian.Uint32(body320[off : off+4])
		c1 := binary.BigEndian.Uint32(body320[off+4 : off+8])
		c2 := binary.BigEndian.Uint32(body320[off+8 : off+12])
		c3 := binary.BigEndian.Uint32(body320[off+12 : off+16])
		s0, s1, s2, s3 := c0^rk10[0], c1^rk10[1], c2^rk10[2], c3^rk10[3]
		for r := 9; r >= 1; r-- {
			rk := rks[r]
			t0 := td0[s0>>24] ^ td1[(s3>>16)&0xFF] ^ td2[(s2>>8)&0xFF] ^ td3[s1&0xFF] ^ rk[0]
			t1 := td0[s1>>24] ^ td1[(s0>>16)&0xFF] ^ td2[(s3>>8)&0xFF] ^ td3[s2&0xFF] ^ rk[1]
			t2 := td0[s2>>24] ^ td1[(s1>>16)&0xFF] ^ td2[(s0>>8)&0xFF] ^ td3[s3&0xFF] ^ rk[2]
			t3 := td0[s3>>24] ^ td1[(s2>>16)&0xFF] ^ td2[(s1>>8)&0xFF] ^ td3[s0&0xFF] ^ rk[3]
			s0, s1, s2, s3 = t0, t1, t2, t3
		}
		w0 := (uint32(isb[s0>>24])<<24 | uint32(isb[(s3>>16)&0xFF])<<16 | uint32(isb[(s2>>8)&0xFF])<<8 | uint32(isb[s1&0xFF])) ^ rk0[0] ^ p0
		w1 := (uint32(isb[s1>>24])<<24 | uint32(isb[(s0>>16)&0xFF])<<16 | uint32(isb[(s3>>8)&0xFF])<<8 | uint32(isb[s2&0xFF])) ^ rk0[1] ^ p1
		w2 := (uint32(isb[s2>>24])<<24 | uint32(isb[(s1>>16)&0xFF])<<16 | uint32(isb[(s0>>8)&0xFF])<<8 | uint32(isb[s3&0xFF])) ^ rk0[2] ^ p2
		w3 := (uint32(isb[s3>>24])<<24 | uint32(isb[(s2>>16)&0xFF])<<16 | uint32(isb[(s1>>8)&0xFF])<<8 | uint32(isb[s0&0xFF])) ^ rk0[3] ^ p3
		binary.BigEndian.PutUint32(out[off:off+4], w0)
		binary.BigEndian.PutUint32(out[off+4:off+8], w1)
		binary.BigEndian.PutUint32(out[off+8:off+12], w2)
		binary.BigEndian.PutUint32(out[off+12:off+16], w3)
		p0, p1, p2, p3 = c0, c1, c2, c3
	}
	return out
}

func vidRunVideoVM(seed384, sinfIV, sinfBody []byte) ([]byte, error) {
	if len(sinfIV) != 16 {
		return nil, fmt.Errorf("classic: sinfIV must be 16 bytes, got %d", len(sinfIV))
	}
	if len(sinfBody) < 320 {
		return nil, fmt.Errorf("classic: sinfBody must be at least 320 bytes, got %d", len(sinfBody))
	}
	if len(seed384) != 384 {
		return nil, errors.New("classic: seed must be 384 bytes")
	}
	rks := vidDeriveRKSFromSeed(seed384)
	p := vidAESCBCDecrypt(sinfIV, sinfBody[:320], rks)
	w0 := binary.BigEndian.Uint32(p[0:4])
	w1 := binary.BigEndian.Uint32(p[4:8])
	w2 := binary.BigEndian.Uint32(p[8:12])
	w3 := binary.BigEndian.Uint32(p[12:16])
	a := w0 ^ 0x0B92C955
	bSt := w1 ^ 0x748FA032
	cSt := w2 ^ 0x9E27BA6E
	dSt := w3 ^ 0x9AAE2B07
	const m32 = uint32(0xFFFFFFFF)
	stream := make([]byte, 304)
	for i := 0; i < 19; i++ {
		b := bSt & 0xF64049FB
		c := cSt & 0xFD89A22F
		d := dSt | 0x3E5AB83A
		t := (((b - c) + d + 0x8482AEDC) * 0x9BAE79BF) & m32
		aPlus := (a + 0x9B652BA8) & m32
		x := (aPlus ^ t ^ 0x44B77984) & m32
		a1 := (x + aPlus) & m32
		c1 := (c - x) & m32
		d1 := (d ^ x) & m32
		o := ((((x ^ c1) ^ 0x5E1ABEB5) - d1 - a1) + 0x08A40BF3) & m32
		a = o
		bSt = o ^ c1
		cSt = d1 - o
		dSt = a1 - o
		off := 16 * i
		binary.BigEndian.PutUint32(stream[off:off+4], a)
		binary.BigEndian.PutUint32(stream[off+4:off+8], bSt)
		binary.BigEndian.PutUint32(stream[off+8:off+12], cSt)
		binary.BigEndian.PutUint32(stream[off+12:off+16], dSt)
	}
	state := make([]byte, 320)
	for i := 0; i < 16; i++ {
		state[i] = p[i] ^ 0x28
	}
	for j := 0; j < 304; j++ {
		state[16+j] = p[vidPerm[j]] ^ stream[j] ^ 0x28
	}
	return state, nil
}

func vidD98PairIndices(r, j int) (int, int) {
	w0 := 4 + (10-r)*4 + j
	var w1 int
	if r >= 7 {
		w1 = 48 + (10-r)*4 + j
	} else if r <= 1 {
		w1 = 64 + (1-r)*4 + j
	} else {
		w1 = 76 + j
	}
	return w0, w1
}

func vidD98ToK0(d98Bytes []byte) ([]byte, error) {
	if len(d98Bytes) < 320 {
		return nil, errors.New("classic: d98 must be 320 bytes")
	}
	var dw [80]uint32
	for i := 0; i < 80; i++ {
		dw[i] = binary.LittleEndian.Uint32(d98Bytes[4*i : 4*i+4])
	}
	var x44 [11][4]uint32
	for r := 0; r < 11; r++ {
		for j := 0; j < 4; j++ {
			w0, w1 := vidD98PairIndices(r, j)
			x44[r][j] = vidBswap32(dw[w0]^dw[w1]) ^ vidGMask[r][j]
		}
	}
	var eqCols [64][6]uint32
	colIdx := 0
	for col := 0; col < 8; col++ {
		for row := 0; row < 8; row++ {
			var eBasis [8]byte
			eBasis[col] = 1 << uint(row)
			var dk0, dk1, dk9, dk10 [4]uint32
			for j := 0; j < 4; j++ {
				dk0[j] = vidApplyDiag8(vidMInv, vidApplyUniform8(eBasis, x44[0][j]))
				dk1[j] = vidApplyDiag8(vidMInv, vidApplyUniform8(eBasis, x44[1][j]))
				dk9[j] = vidApplyDiag8(vidMInv, vidApplyUniform8(eBasis, x44[9][j]))
				dk10[j] = vidApplyDiag8(vidMInv, vidApplyUniform8(eBasis, x44[10][j]))
			}
			var k1, k9 [4]uint32
			for j := 0; j < 4; j++ {
				k1[j] = vidMCWord(dk1[j])
				k9[j] = vidMCWord(dk9[j])
			}
			var eqs [6]uint32
			for j := 1; j < 4; j++ {
				eqs[j-1] = k1[j] ^ dk0[j] ^ k1[j-1]
			}
			for j := 1; j < 4; j++ {
				eqs[3+j-1] = dk10[j] ^ k9[j] ^ dk10[j-1]
			}
			eqCols[colIdx] = eqs
			colIdx++
		}
	}
	var rows [192][64]bool
	for c := 0; c < 64; c++ {
		for eqIdx := 0; eqIdx < 6; eqIdx++ {
			for bit := 0; bit < 32; bit++ {
				rows[eqIdx*32+bit][c] = (eqCols[c][eqIdx]>>uint(bit))&1 != 0
			}
		}
	}
	piv := 0
	var pivCols []int
	for c := 0; c < 64; c++ {
		found := -1
		for r := piv; r < 192; r++ {
			if rows[r][c] {
				found = r
				break
			}
		}
		if found < 0 {
			continue
		}
		rows[piv], rows[found] = rows[found], rows[piv]
		for r := 0; r < 192; r++ {
			if r != piv && rows[r][c] {
				for k := c; k < 64; k++ {
					rows[r][k] = rows[r][k] != rows[piv][k]
				}
			}
		}
		pivCols = append(pivCols, c)
		piv++
	}
	isPivot := [64]bool{}
	for _, pc := range pivCols {
		isPivot[pc] = true
	}
	var basis [][8]byte
	for fc := 0; fc < 64; fc++ {
		if isPivot[fc] {
			continue
		}
		var vec [64]bool
		vec[fc] = true
		for idx, pc := range pivCols {
			vec[pc] = rows[idx][fc]
		}
		var b [8]byte
		for col := 0; col < 8; col++ {
			var v byte
			for row := 0; row < 8; row++ {
				if vec[col*8+row] {
					v |= 1 << uint(row)
				}
			}
			b[col] = v
		}
		basis = append(basis, b)
	}
	if len(basis) == 0 {
		return nil, errors.New("classic: video sinf2 was not wrapped for this account's FairPlay keybag (no AES-128 key-schedule solution; seed/keybag mismatch)")
	}
	if len(basis) > 12 {
		return nil, fmt.Errorf("classic: unexpected GF(2) nullspace dimension for video sinf2: %d", len(basis))
	}
	var matches [][]byte
	for mask := 1; mask < (1 << uint(len(basis))); mask++ {
		var eCand [8]byte
		for bi, bvec := range basis {
			if (mask>>uint(bi))&1 != 0 {
				for c := 0; c < 8; c++ {
					eCand[c] ^= bvec[c]
				}
			}
		}
		var dk [11][4]uint32
		for r := 0; r < 11; r++ {
			for j := 0; j < 4; j++ {
				dk[r][j] = vidApplyDiag8(vidMInv, vidApplyUniform8(eCand, x44[r][j]))
			}
		}
		k0 := make([]byte, 16)
		for j := 0; j < 4; j++ {
			binary.BigEndian.PutUint32(k0[4*j:4*j+4], dk[0][j])
		}
		sched := vidAES128EqDecSchedule(k0)
		if dk == sched {
			matches = append(matches, k0)
		}
	}
	if len(matches) != 1 {
		return nil, fmt.Errorf("classic: video sinf2 failed AES-128 key-schedule verification (matches=%d)", len(matches))
	}
	return matches[0], nil
}

// RK88 decoding shared by audio/subtitle.

type rkPair struct {
	i, j   int
	xorVal uint32
}

func findRK88Pairs(groups [22][4]uint32) ([]rkPair, error) {
	type compatEntry struct {
		j      int
		xorVal uint32
	}
	compat := make([][]compatEntry, 22)
	for i := 0; i < 22; i++ {
		gi := groups[i]
		for j := i + 1; j < 22; j++ {
			gj := groups[j]
			x0 := gi[0] ^ gj[0]
			if (gi[1]^gj[1]) == x0 && (gi[2]^gj[2]) == x0 && (gi[3]^gj[3]) == x0 {
				compat[i] = append(compat[i], compatEntry{j, x0})
				compat[j] = append(compat[j], compatEntry{i, x0})
			}
		}
	}
	var pairs []rkPair
	var used [22]bool
	for i := 0; i < 22; i++ {
		if used[i] {
			continue
		}
		for _, c := range compat[i] {
			if c.j > i && !used[c.j] {
				pairs = append(pairs, rkPair{i, c.j, c.xorVal})
				used[i], used[c.j] = true, true
				break
			}
		}
	}
	if len(pairs) == 11 {
		return pairs, nil
	}
	var matched []rkPair
	var taken [22]bool
	var bt func(idx int) bool
	bt = func(idx int) bool {
		for idx < 22 && taken[idx] {
			idx++
		}
		if idx == 22 {
			return len(matched) == 11
		}
		taken[idx] = true
		for _, c := range compat[idx] {
			if c.j > idx && !taken[c.j] {
				taken[c.j] = true
				matched = append(matched, rkPair{idx, c.j, c.xorVal})
				if bt(idx + 1) {
					return true
				}
				matched = matched[:len(matched)-1]
				taken[c.j] = false
			}
		}
		taken[idx] = false
		return false
	}
	if bt(0) {
		return matched, nil
	}
	return nil, fmt.Errorf("classic: RK88 pairing failed (greedy pairs=%d)", len(pairs))
}

func findRK88Chains(groups [22][4]uint32, reps []int) ([][]int, error) {
	adj := map[int][]int{}
	var adjOrder []int
	indeg := map[int]int{}
	for _, r := range reps {
		indeg[r] = 0
	}
	totalEdges := 0
	for _, a := range reps {
		ga := groups[a]
		for _, b := range reps {
			if a == b {
				continue
			}
			gb := groups[b]
			d1 := gb[1] ^ gb[0] ^ ga[1]
			if (gb[2]^gb[1]^ga[2]) == d1 && (gb[3]^gb[2]^ga[3]) == d1 {
				if _, ok := adj[a]; !ok {
					adjOrder = append(adjOrder, a)
				}
				adj[a] = append(adj[a], b)
				indeg[b]++
				totalEdges++
			}
		}
	}
	if totalEdges == 0 {
		return nil, errors.New("classic: RK88 chain has no valid edges (seed/keybag mismatch)")
	}
	var starts []int
	for _, r := range adjOrder {
		if indeg[r] == 0 {
			starts = append(starts, r)
		}
	}
	allSingle := true
	for _, vs := range adj {
		if len(vs) != 1 {
			allSingle = false
			break
		}
	}
	if len(starts) == 1 && allSingle {
		chain := []int{starts[0]}
		seen := map[int]bool{starts[0]: true}
		for {
			vs, ok := adj[chain[len(chain)-1]]
			if !ok || len(vs) == 0 {
				break
			}
			nxt := vs[0]
			if seen[nxt] {
				break
			}
			seen[nxt] = true
			chain = append(chain, nxt)
		}
		if len(chain) == 9 {
			return [][]int{chain}, nil
		}
	}
	orderedRoots := append([]int(nil), starts...)
	for _, r := range adjOrder {
		if _, has := adj[r]; has && indeg[r] != 0 {
			orderedRoots = append(orderedRoots, r)
		}
	}
	var chains [][]int
	var dfs func(node int, path []int, visited map[int]bool)
	dfs = func(node int, path []int, visited map[int]bool) {
		if len(path) == 9 {
			cp := append([]int(nil), path...)
			chains = append(chains, cp)
			return
		}
		for _, nb := range adj[node] {
			if !visited[nb] {
				visited[nb] = true
				dfs(nb, append(path, nb), visited)
				delete(visited, nb)
			}
		}
	}
	for _, root := range orderedRoots {
		dfs(root, []int{root}, map[int]bool{root: true})
	}
	if len(chains) == 0 {
		return nil, fmt.Errorf("classic: RK88 chain start ambiguous (starts=%d edges=%d)", len(starts), totalEdges)
	}
	return chains, nil
}

func decodeRK88(rk88 []uint32, mInv [4][8]byte) ([]byte, error) {
	if len(rk88) < 88 {
		return nil, fmt.Errorf("classic: need 88 RK words, got %d", len(rk88))
	}
	var groups [22][4]uint32
	for g := 0; g < 22; g++ {
		copy(groups[g][:], rk88[4*g:4*g+4])
	}
	pairs, err := findRK88Pairs(groups)
	if err != nil {
		return nil, err
	}
	reps := make([]int, len(pairs))
	for i, p := range pairs {
		reps[i] = p.i
	}
	chains, err := findRK88Chains(groups, reps)
	if err != nil {
		return nil, err
	}
	for _, chain := range chains {
		inChain := map[int]bool{}
		for _, c := range chain {
			inChain[c] = true
		}
		var rem []int
		for _, r := range reps {
			if !inChain[r] {
				rem = append(rem, r)
			}
		}
		if len(rem) != 2 {
			continue
		}
		g1 := groups[chain[0]]
		dk0_1 := vidMCWord(vidApplyDiag8(mInv, g1[1]^g1[0]))
		dk0_2 := vidMCWord(vidApplyDiag8(mInv, g1[2]^g1[1]))
		dk0_3 := vidMCWord(vidApplyDiag8(mInv, g1[3]^g1[2]))
		for _, pair := range [][2]int{{rem[0], rem[1]}, {rem[1], rem[0]}} {
			r0ID, r10ID := pair[0], pair[1]
			g0 := groups[r0ID]
			c0_1 := vidApplyDiag8(mInv, g0[1]) ^ dk0_1
			c0_2 := vidApplyDiag8(mInv, g0[2]) ^ dk0_2
			c0_3 := vidApplyDiag8(mInv, g0[3]) ^ dk0_3
			if !(c0_1 == c0_2 && c0_2 == c0_3) {
				continue
			}
			dk0_0 := vidApplyDiag8(mInv, g0[0]) ^ c0_1
			k0 := make([]byte, 16)
			binary.BigEndian.PutUint32(k0[0:4], dk0_0)
			binary.BigEndian.PutUint32(k0[4:8], dk0_1)
			binary.BigEndian.PutUint32(k0[8:12], dk0_2)
			binary.BigEndian.PutUint32(k0[12:16], dk0_3)
			sched := vidAES128EqDecSchedule(k0)
			order := append([]int{r0ID}, chain...)
			order = append(order, r10ID)
			okRounds := 0
			for rIdx, gid := range order {
				m0 := vidApplyDiag8(mInv, groups[gid][0]) ^ sched[rIdx][0]
				if (vidApplyDiag8(mInv, groups[gid][1])^sched[rIdx][1]) == m0 &&
					(vidApplyDiag8(mInv, groups[gid][2])^sched[rIdx][2]) == m0 &&
					(vidApplyDiag8(mInv, groups[gid][3])^sched[rIdx][3]) == m0 {
					okRounds++
				}
			}
			if okRounds == 11 {
				return k0, nil
			}
		}
	}
	return nil, errors.New("classic: audio RK88 failed AES-128 key-schedule verification")
}

func decodeAudioRK88(rk88 []uint32) ([]byte, error) { return decodeRK88(rk88, audMInv) }
func decodeTextRK88(rk88 []uint32) ([]byte, error)  { return decodeRK88(rk88, textMInv) }

func audUnpack9Bit(blob []byte, count int) []uint32 {
	vals := make([]uint32, 0, count)
	var acc uint32
	nbits := uint(0)
	pos := 0
	for len(vals) < count {
		for nbits < 9 {
			acc |= uint32(blob[pos]) << nbits
			pos++
			nbits += 8
		}
		vals = append(vals, acc&0x1FF)
		acc >>= 9
		nbits -= 9
	}
	return vals
}

func audDecryptSeed384(seed384 []byte) []byte {
	sbox := vidSPNSbox
	mask := audSeedMask384
	b0 := seed384[0] ^ mask[0]
	var s [16]byte
	s[0] = b0
	for j := 1; j < 16; j++ {
		s[j] = seed384[j] ^ b0 ^ mask[j]
	}
	out := make([]byte, 384)
	copy(out[:16], s[:])
	for blk := 0; blk < 23; blk++ {
		off := 16 + (blk << 4)
		var cw [16]byte
		for j := 0; j < 16; j++ {
			cw[j] = seed384[off+j] ^ mask[off+j]
		}
		a := cw
		k := s
		for round := 0; round < 7; round++ {
			var n [16]byte
			n[0] = sbox[a[0]^a[4]^a[8]] ^ k[0]
			n[1] = sbox[a[4]^a[12]] ^ k[1]
			n[2] = sbox[a[8]^a[12]] ^ k[2]
			n[3] = sbox[a[12]] ^ k[3]
			n[4] = sbox[a[1]^a[5]^a[9]] ^ k[4]
			n[5] = sbox[a[5]^a[13]] ^ k[5]
			n[6] = sbox[a[9]^a[13]] ^ k[6]
			n[7] = sbox[a[13]] ^ k[7]
			n[8] = sbox[a[2]^a[6]^a[10]] ^ k[8]
			n[9] = sbox[a[6]^a[14]] ^ k[9]
			n[10] = sbox[a[10]^a[14]] ^ k[10]
			n[11] = sbox[a[14]] ^ k[11]
			n[12] = sbox[a[3]^a[7]^a[11]] ^ k[12]
			n[13] = sbox[a[7]^a[15]] ^ k[13]
			n[14] = sbox[a[11]^a[15]] ^ k[14]
			n[15] = sbox[a[15]] ^ k[15]
			var nk [16]byte
			for i := 0; i < 16; i++ {
				nk[i] = byte((uint32(k[(i+7)&15]^k[(i+10)&15]) + uint32(k[(i+6)&15]) - uint32(k[(i+3)&15])) & 0xFF)
			}
			a = n
			k = nk
		}
		copy(out[off:off+16], a[:])
		s = cw
	}
	return out
}

func audDeriveEqRKS(seed384 []byte) [11][4]uint32 {
	dec := audDecryptSeed384(seed384)
	var b [176]byte
	for i := 0; i < 176; i++ {
		sp := audDRKUnpacked[i]
		b[i] = sp.c0 ^ textMInvLuts[sp.tbl][int(dec[sp.k0]^dec[sp.k1])]
	}
	var rks [11][4]uint32
	for r := 0; r < 11; r++ {
		base := r << 4
		rks[r][0] = binary.BigEndian.Uint32(b[base : base+4])
		rks[r][1] = binary.BigEndian.Uint32(b[base+4 : base+8])
		rks[r][2] = binary.BigEndian.Uint32(b[base+8 : base+12])
		rks[r][3] = binary.BigEndian.Uint32(b[base+12 : base+16])
	}
	var rev [11][4]uint32
	for r := 0; r < 11; r++ {
		rev[10-r] = rks[r]
	}
	return rev
}

func audPRNGStream304(hdr16 []byte) []byte {
	x0 := binary.BigEndian.Uint32(hdr16[0:4]) ^ 0xC7F83DFE
	x1 := binary.BigEndian.Uint32(hdr16[4:8]) ^ 0x1A090DCC
	x2 := binary.BigEndian.Uint32(hdr16[8:12]) ^ 0x6C96DFA0
	x3 := binary.BigEndian.Uint32(hdr16[12:16]) ^ 0x5703BA80
	const m32 = uint32(0xFFFFFFFF)
	out := make([]byte, 304)
	for i := 0; i < 19; i++ {
		a := x0 ^ 0x1728345F
		b := x1 ^ 0x86692168
		c := x2 & 0x6ED410DD
		d := (x3 - 0xA4948C46) & m32
		t := (((((d - b) & m32) ^ c ^ 0x8784A958) - 0xF3A082CB + a) & m32) * 0xD50C5A3D & m32
		p := (b - t) & m32
		q := (c + t) & m32
		r := (b + 0x5FF19409 - q) & m32
		u := t ^ a
		x0 = ((r ^ u) * 0x19BC0307) & m32
		x1 = (p - x0) & m32
		x2 = (q - x0) & m32
		x3 = u ^ x0
		off := i << 4
		binary.BigEndian.PutUint32(out[off:off+4], x0)
		binary.BigEndian.PutUint32(out[off+4:off+8], x1)
		binary.BigEndian.PutUint32(out[off+8:off+12], x2)
		binary.BigEndian.PutUint32(out[off+12:off+16], x3)
	}
	return out
}

func runAudioVM(seed384, sinfIV, sinfBody []byte) ([88]uint32, error) {
	var out [88]uint32
	if len(sinfIV) != 16 {
		return out, fmt.Errorf("classic: sinfIV must be 16 bytes, got %d", len(sinfIV))
	}
	if len(sinfBody) < 320 {
		return out, fmt.Errorf("classic: sinfBody must be at least 320 bytes, got %d", len(sinfBody))
	}
	eqRks := audDeriveEqRKS(seed384[:384])
	raw := vidAESCBCDecrypt(sinfIV, sinfBody[:320], eqRks)
	stm := audPRNGStream304(raw[:16])
	var s [320]byte
	copy(s[:16], raw[:16])
	for i := 0; i < 304; i++ {
		s[16+i] = raw[audPerm304[i]] ^ stm[i]
	}
	var aCols, bCols, eCols [8]byte
	for j := 0; j < 8; j++ {
		aCols[j] = s[288+j] ^ s[304+j] ^ audCA[j]
		bCols[j] = s[296+j] ^ s[312+j] ^ audCB[j]
	}
	for j := 0; j < 8; j++ {
		eCols[j] = vidMat8Apply(aCols, bCols[j])
	}
	var eTbl [256]byte
	for x := 0; x < 256; x++ {
		eTbl[x] = vidMat8Apply(eCols, byte(x))
	}
	for _, g := range audGroups11 {
		o1, o2 := g.b1<<4, g.b2<<4
		ga4, gb4 := g.ga<<2, g.gb<<2
		for w := 0; w < 4; w++ {
			j := w << 2
			word := uint32(eTbl[s[o1+j]^s[o2+j]^g.cs[j]])<<24 |
				uint32(eTbl[s[o1+j+1]^s[o2+j+1]^g.cs[j+1]])<<16 |
				uint32(eTbl[s[o1+j+2]^s[o2+j+2]^g.cs[j+2]])<<8 |
				uint32(eTbl[s[o1+j+3]^s[o2+j+3]^g.cs[j+3]])
			out[ga4+w] = word ^ g.ma
			out[gb4+w] = word ^ g.mb
		}
	}
	return out, nil
}

func textDeriveEqRKS(seed384 []byte) [11][4]uint32 {
	var buf [384]byte
	p0 := seed384[0]
	buf[0] = p0
	cInit := vidC1
	var h [16]byte
	h[0] = p0 ^ cInit[0]
	for i := 1; i < 16; i++ {
		v := p0 ^ seed384[i]
		buf[i] = v
		h[i] = v ^ cInit[i]
	}
	q := vidSPNSbox
	for k := 1; k < 24; k++ {
		cur := seed384[16*k : 16*(k+1)]
		rk := vidK0Blocks[k-1]
		var x [16]byte
		for i := 0; i < 16; i++ {
			x[i] = cur[i] ^ rk[i]
		}
		var s [16]byte
		for c := 0; c < 4; c++ {
			a, b, cc, d := x[c], x[4+c], x[8+c], x[12+c]
			s[c] = q[a^b^cc]
			s[4+c] = q[b^d]
			s[8+c] = q[cc^d]
			s[12+c] = q[d]
		}
		hk := h
		for round := 0; round < 6; round++ {
			var t [16]byte
			for r := 0; r < 4; r++ {
				for c := 0; c < 4; c++ {
					t[4*r+c] = s[4*c+r] ^ hk[4*r+c]
				}
			}
			for c := 0; c < 4; c++ {
				a, b, cc, d := t[c], t[4+c], t[8+c], t[12+c]
				s[c] = q[a^b^cc]
				s[4+c] = q[b^d]
				s[8+c] = q[cc^d]
				s[12+c] = q[d]
			}
			var nh [16]byte
			for i := 0; i < 16; i++ {
				nh[i] = byte((uint32(hk[(i+10)&15]^hk[(i+7)&15]) + uint32(hk[(i+6)&15]) - uint32(hk[(i+3)&15])) & 0xFF)
			}
			hk = nh
		}
		off := 16 * k
		for r := 0; r < 4; r++ {
			for c := 0; c < 4; c++ {
				buf[off+4*r+c] = s[4*c+r] ^ hk[4*r+c]
			}
		}
		h = x
	}
	luts := textMInvLuts
	eqMap := textEqMap
	var rks [11][4]uint32
	idx := 0
	for round := 0; round < 11; round++ {
		for col := 0; col < 4; col++ {
			baseLut := 0
			if col&1 != 0 {
				baseLut = 4
			}
			var w uint32
			for row := 0; row < 4; row++ {
				entry := eqMap[idx]
				idx++
				aIdx, bIdx, cIdx := int(entry[0]), int(entry[1]), byte(entry[2])
				w = (w << 8) | uint32(luts[baseLut+row][buf[aIdx]^buf[bIdx]^cIdx])
			}
			rks[round][col] = w
		}
	}
	var rev [11][4]uint32
	for r := 0; r < 11; r++ {
		rev[10-r] = rks[r]
	}
	return rev
}

func runTextVM(seed384, sinfIV, sinfBody []byte) ([88]uint32, error) {
	var rk [88]uint32
	if len(sinfIV) != 16 {
		return rk, fmt.Errorf("classic: sinfIV must be 16 bytes, got %d", len(sinfIV))
	}
	if len(sinfBody) < 320 {
		return rk, fmt.Errorf("classic: sinfBody must be at least 320 bytes, got %d", len(sinfBody))
	}
	eqRks := textDeriveEqRKS(seed384[:384])
	h2Pre := vidAESCBCDecrypt(sinfIV, sinfBody[:320], eqRks)
	h2 := make([]byte, 320)
	for i := 0; i < 320; i++ {
		h2[i] = h2Pre[textPerm[i]]
	}
	for i := 0; i < 16; i++ {
		h2[i] ^= textK4[i]
	}
	w0 := binary.BigEndian.Uint32(h2[0:4])
	w1 := binary.BigEndian.Uint32(h2[4:8])
	w2 := binary.BigEndian.Uint32(h2[8:12])
	w3 := binary.BigEndian.Uint32(h2[12:16])
	const m32 = uint32(0xFFFFFFFF)
	for blk := 1; blk < 20; blk++ {
		a0 := w0 & 0x84465EFF
		a1 := w1 & 0x3F9909B2
		a2 := w2 ^ 0x402EE900
		a3 := w3 | 0xD0623C75
		t1 := ((((a3 + a1) & m32) ^ 0xB851DB16) + 0xB0E02C5C) & m32
		t2 := (a2 + t1) & m32
		t3 := ((a0 ^ t2) + 0x33BFC7AF) & m32
		d1 := (a1 - t3) & m32
		d2 := (a2 - t3) & m32
		u := (((d2 + (d1 ^ t3)) & m32) - 0x54B5BC05) & m32
		v := a0 ^ t3
		w0 = (v ^ u ^ 0x8EB846BE) & m32
		w1 = (w0 + d1) & m32
		w2 = (w0 + d2) & m32
		w3 = (v ^ w0) & m32
		off := 16 * blk
		x0 := binary.BigEndian.Uint32(h2[off : off+4])
		x1 := binary.BigEndian.Uint32(h2[off+4 : off+8])
		x2 := binary.BigEndian.Uint32(h2[off+8 : off+12])
		x3 := binary.BigEndian.Uint32(h2[off+12 : off+16])
		binary.BigEndian.PutUint32(h2[off:off+4], x0^w0)
		binary.BigEndian.PutUint32(h2[off+4:off+8], x1^w1)
		binary.BigEndian.PutUint32(h2[off+8:off+12], x2^w2)
		binary.BigEndian.PutUint32(h2[off+12:off+16], x3^w3)
	}
	var matA, matB, matC [8]byte
	for i := 0; i < 8; i++ {
		matA[i] = h2[288+i] ^ h2[304+i] ^ textCA[i]
		matB[i] = h2[296+i] ^ h2[312+i] ^ textCB[i]
	}
	for j := 0; j < 8; j++ {
		matC[j] = vidMat8Apply(matA, matB[j])
	}
	var h1 [256]byte
	for x := 0; x < 256; x++ {
		h1[x] = vidMat8Apply(matC, byte(x))
	}
	for _, rd := range textS5Rounds {
		cb := rd.ca ^ rd.diff
		for j := 0; j < 4; j++ {
			off := 4 * j
			w := uint32(h1[h2[rd.base+off]^h2[rd.partner+off]^rd.kin[off]])<<24 |
				uint32(h1[h2[rd.base+off+1]^h2[rd.partner+off+1]^rd.kin[off+1]])<<16 |
				uint32(h1[h2[rd.base+off+2]^h2[rd.partner+off+2]^rd.kin[off+2]])<<8 |
				uint32(h1[h2[rd.base+off+3]^h2[rd.partner+off+3]^rd.kin[off+3]])
			rk[rd.ga*4+j] = w ^ rd.ca
			rk[rd.gb*4+j] = w ^ cb
		}
	}
	return rk, nil
}

func resolveMediaSeed(sinf2 []byte, ctx *ClassicSeedContext) ([]byte, error) {
	if ctx != nil {
		seed, err := ctx.ResolveSeed(sinf2)
		if err != nil {
			return nil, fmt.Errorf("classic: classic account seed derivation failed: %w", err)
		}
		if seed != nil {
			return seed, nil
		}
		return nil, errors.New("classic: Classic media seed is not configured for this account (provide IC-Info.sids + device.json, <state>/media_d80.bin, or --d80)")
	}
	if AccountMaterialBound() {
		seed, err := ResolveSeedForSinf2(sinf2)
		if err != nil {
			return nil, fmt.Errorf("classic: classic account seed derivation failed: %w", err)
		}
		if seed != nil {
			return seed, nil
		}
	}
	if d80 := MediaD80(); d80 != nil {
		return d80, nil
	}
	return nil, errors.New("classic: Classic media seed is not configured for this account (provide IC-Info.sids + device.json, <state>/media_d80.bin, or --d80)")
}

// DeriveVideoKeyIV derives (key16, iv16, steps) for a Classic video track.
func DeriveVideoKeyIV(sinf2 []byte) (key, iv []byte, steps int, err error) {
	return DeriveVideoKeyIVWithContext(sinf2, nil)
}

// DeriveVideoKeyIVWithContext derives a Classic video track key using an optional seed context.
func DeriveVideoKeyIVWithContext(sinf2 []byte, ctx *ClassicSeedContext) (key, iv []byte, steps int, err error) {
	tt, hasTT := Sinf2TrackType(sinf2)
	if hasTT && tt != TrackTypeVideo {
		return nil, nil, 0, fmt.Errorf("classic: sinf2 track type is not video: 0x%x", tt)
	}
	iv, err = IVFromSinf2(sinf2)
	if err != nil {
		return nil, nil, 0, err
	}
	sinfIV, sinfBody, err := ParseVideoSinf2(sinf2)
	if err != nil {
		return nil, nil, 0, err
	}
	seed, err := resolveMediaSeed(sinf2, ctx)
	if err != nil {
		return nil, nil, 0, err
	}
	d98, err := vidRunVideoVM(seed[:384], sinfIV, sinfBody)
	if err != nil {
		return nil, nil, 0, err
	}
	key, err = vidD98ToK0(d98)
	if err != nil {
		return nil, nil, 0, err
	}
	return key, iv, 0, nil
}

// DeriveAudioKeyIV derives (key16, iv16, steps) for a Classic audio/subtitle track.
func DeriveAudioKeyIV(sinf2 []byte) (key, iv []byte, steps int, err error) {
	return DeriveAudioKeyIVWithContext(sinf2, nil)
}

// DeriveAudioKeyIVWithContext derives an audio key (TT=0x24, or text for TT=0x23) with optional context.
func DeriveAudioKeyIVWithContext(sinf2 []byte, ctx *ClassicSeedContext) (key, iv []byte, steps int, err error) {
	tt, hasTT := Sinf2TrackType(sinf2)
	if hasTT && tt == TrackTypeText {
		return DeriveTextKeyIVWithContext(sinf2, ctx)
	}
	if hasTT && tt != TrackTypeAudio {
		return nil, nil, 0, fmt.Errorf("classic: sinf2 track type is not audio: 0x%x", tt)
	}
	iv, sinfIV, sinfBody, err := ParseAudioSinf2(sinf2)
	if err != nil {
		return nil, nil, 0, err
	}
	seed, err := resolveMediaSeed(sinf2, ctx)
	if err != nil {
		return nil, nil, 0, err
	}
	rk, err := runAudioVM(seed[:384], sinfIV, sinfBody)
	if err != nil {
		return nil, nil, 0, err
	}
	key, err = decodeAudioRK88(rk[:])
	if err != nil {
		return nil, nil, 0, err
	}
	return key, iv, 0, nil
}

// DeriveTextKeyIV derives (key16, iv16, steps) for a Classic text/subtitle track (TT=0x23).
func DeriveTextKeyIV(sinf2 []byte) (key, iv []byte, steps int, err error) {
	return DeriveTextKeyIVWithContext(sinf2, nil)
}

// DeriveTextKeyIVWithContext derives a subtitle/text key using an optional seed context.
func DeriveTextKeyIVWithContext(sinf2 []byte, ctx *ClassicSeedContext) (key, iv []byte, steps int, err error) {
	tt, hasTT := Sinf2TrackType(sinf2)
	if hasTT && tt != TrackTypeText {
		return nil, nil, 0, fmt.Errorf("classic: sinf2 track type is not text/subtitle: 0x%x", tt)
	}
	iv, sinfIV, sinfBody, err := ParseAudioSinf2(sinf2)
	if err != nil {
		return nil, nil, 0, err
	}
	seed, err := resolveMediaSeed(sinf2, ctx)
	if err != nil {
		return nil, nil, 0, err
	}
	rk, err := runTextVM(seed[:384], sinfIV, sinfBody)
	if err != nil {
		return nil, nil, 0, err
	}
	key, err = decodeTextRK88(rk[:])
	if err != nil {
		return nil, nil, 0, err
	}
	return key, iv, 0, nil
}

// DeriveTrackKeyIV derives (key16, iv16, steps) for a Classic track (audio, video, or subtitle/text/clcp).
func DeriveTrackKeyIV(sinf2 []byte, track string) (key, iv []byte, steps int, err error) {
	return DeriveTrackKeyIVWithContext(sinf2, track, nil)
}

// DeriveTrackKeyIVWithContext derives a track key with an optional seed context.
func DeriveTrackKeyIVWithContext(sinf2 []byte, track string, ctx *ClassicSeedContext) (key, iv []byte, steps int, err error) {
	normalized := strings.ToLower(strings.TrimSpace(track))
	if normalized != "video" && normalized != "audio" && normalized != "subtitle" && normalized != "text" && normalized != "clcp" {
		return nil, nil, 0, errors.New("classic: track must be 'audio', 'video', or 'subtitle'")
	}
	tt, hasTT := Sinf2TrackType(sinf2)
	expected := ""
	if hasTT {
		expected = ttToTrack[tt]
	}
	requested := normalized
	if normalized == "text" || normalized == "clcp" {
		requested = "subtitle"
	}
	if expected != "" && requested != expected && !(expected == "subtitle" && normalized == "audio") {
		return nil, nil, 0, fmt.Errorf("classic: sinf2 track type does not match requested track %q (type=0x%x)", normalized, tt)
	}
	if hasTT && tt == TrackTypeText {
		return DeriveTextKeyIVWithContext(sinf2, ctx)
	}
	if hasTT && tt == TrackTypeAudio {
		return DeriveAudioKeyIVWithContext(sinf2, ctx)
	}
	if normalized == "video" {
		return DeriveVideoKeyIVWithContext(sinf2, ctx)
	}
	if normalized == "subtitle" || normalized == "text" || normalized == "clcp" {
		return DeriveTextKeyIVWithContext(sinf2, ctx)
	}
	return DeriveAudioKeyIVWithContext(sinf2, ctx)
}
