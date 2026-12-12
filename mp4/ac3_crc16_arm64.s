//go:build arm64 && !purego

#include "textflag.h"

// Constants for ETSI TS 102 366 AC-3 / E-AC-3 CRC-16:
//   P(x) = x^16 + x^15 + x^2 + 1 (0x18005), MSB-first, init 0x0000.

DATA ·ac3BswapMask+0(SB)/8, $0x08090a0b0c0d0e0f
DATA ·ac3BswapMask+8(SB)/8, $0x0001020304050607
GLOBL ·ac3BswapMask(SB), RODATA|NOPTR, $16

DATA ·ac3ShufShift+0(SB)/8,  $0x8080808080808080
DATA ·ac3ShufShift+8(SB)/8,  $0x8080808080808080
DATA ·ac3ShufShift+16(SB)/8, $0x0706050403020100
DATA ·ac3ShufShift+24(SB)/8, $0x0f0e0d0c0b0a0908
DATA ·ac3ShufShift+32(SB)/8, $0x8080808080808080
DATA ·ac3ShufShift+40(SB)/8, $0x8080808080808080
GLOBL ·ac3ShufShift(SB), RODATA|NOPTR, $48

DATA ·ac3LowBytesMask+0(SB)/8,  $0xffffffffffffffff
DATA ·ac3LowBytesMask+8(SB)/8,  $0xffffffffffffffff
DATA ·ac3LowBytesMask+16(SB)/8, $0x0000000000000000
DATA ·ac3LowBytesMask+24(SB)/8, $0x0000000000000000
GLOBL ·ac3LowBytesMask(SB), RODATA|NOPTR, $32

DATA ·ac3K128+0(SB)/8,  $0x0000000000000106
DATA ·ac3K128+8(SB)/8,  $0x0000000000001666
GLOBL ·ac3K128(SB), RODATA|NOPTR, $16

DATA ·ac3K256+0(SB)/8,  $0x0000000000008011
DATA ·ac3K256+8(SB)/8,  $0x0000000000009323
GLOBL ·ac3K256(SB), RODATA|NOPTR, $16

DATA ·ac3K384+0(SB)/8,  $0x000000000000926f
DATA ·ac3K384+8(SB)/8,  $0x0000000000004aaa
GLOBL ·ac3K384(SB), RODATA|NOPTR, $16

DATA ·ac3K512+0(SB)/8,  $0x0000000000008107
DATA ·ac3K512+8(SB)/8,  $0x0000000000001446
GLOBL ·ac3K512(SB), RODATA|NOPTR, $16

DATA ·ac3KRed+0(SB)/8, $0x0000000000008113
DATA ·ac3KRed+8(SB)/8, $0x0000000000008663
GLOBL ·ac3KRed(SB), RODATA|NOPTR, $16

DATA ·ac3MuPoly+0(SB)/8, $0x0001fffbffe7ffaf
DATA ·ac3MuPoly+8(SB)/8, $0x0000000000018005
GLOBL ·ac3MuPoly(SB), RODATA|NOPTR, $16

// func ac3CRC16PMULL(data []byte) uint16
// Requires: ARMv8-A ASIMD + PMULL, len(data) >= 16.
TEXT ·ac3CRC16PMULL(SB), NOSPLIT, $0-26
	MOVD data_base+0(FP), R0
	MOVD data_len+8(FP), R1

	MOVD $·ac3BswapMask(SB), R2
	VLD1 (R2), [V15.B16]
	VEOR V31.B16, V31.B16, V31.B16

	CMP $64, R1
	BLT pmull_init16

	// Load initial 4x16 = 64 bytes in big-endian polynomial order.
	VLD1.P 64(R0), [V0.B16, V1.B16, V2.B16, V3.B16]
	VTBL   V15.B16, [V0.B16], V0.B16
	VTBL   V15.B16, [V1.B16], V1.B16
	VTBL   V15.B16, [V2.B16], V2.B16
	VTBL   V15.B16, [V3.B16], V3.B16
	SUB    $64, R1

	CMP $64, R1
	BLT pmull_fold4to1

	MOVD $·ac3K512(SB), R2
	VLD1 (R2), [V16.B16]

pmull_loop64:
	VLD1.P 64(R0), [V4.B16, V5.B16, V6.B16, V7.B16]
	VTBL   V15.B16, [V4.B16], V4.B16
	VTBL   V15.B16, [V5.B16], V5.B16
	VTBL   V15.B16, [V6.B16], V6.B16
	VTBL   V15.B16, [V7.B16], V7.B16

	VPMULL2 V16.D2, V0.D2, V8.Q1
	VPMULL  V16.D1, V0.D1, V0.Q1
	VPMULL2 V16.D2, V1.D2, V9.Q1
	VPMULL  V16.D1, V1.D1, V1.Q1
	VPMULL2 V16.D2, V2.D2, V10.Q1
	VPMULL  V16.D1, V2.D1, V2.Q1
	VPMULL2 V16.D2, V3.D2, V11.Q1
	VPMULL  V16.D1, V3.D1, V3.Q1

	VEOR V8.B16, V0.B16, V0.B16
	VEOR V9.B16, V1.B16, V1.B16
	VEOR V10.B16, V2.B16, V2.B16
	VEOR V11.B16, V3.B16, V3.B16

	VEOR V4.B16, V0.B16, V0.B16
	VEOR V5.B16, V1.B16, V1.B16
	VEOR V6.B16, V2.B16, V2.B16
	VEOR V7.B16, V3.B16, V3.B16

	SUB $64, R1
	CMP $64, R1
	BGE pmull_loop64

pmull_fold4to1:
	// Parallel tree fold: V0*k384 ^ V1*k256 ^ V2*k128 ^ V3 -> V0.
	MOVD $·ac3K384(SB), R2
	VLD1 (R2), [V18.B16]
	MOVD $·ac3K256(SB), R2
	VLD1 (R2), [V19.B16]
	MOVD $·ac3K128(SB), R2
	VLD1 (R2), [V17.B16]

	VPMULL2 V18.D2, V0.D2, V8.Q1
	VPMULL  V18.D1, V0.D1, V0.Q1
	VPMULL2 V19.D2, V1.D2, V9.Q1
	VPMULL  V19.D1, V1.D1, V1.Q1
	VPMULL2 V17.D2, V2.D2, V10.Q1
	VPMULL  V17.D1, V2.D1, V2.Q1

	VEOR V8.B16, V0.B16, V0.B16
	VEOR V9.B16, V1.B16, V1.B16
	VEOR V10.B16, V2.B16, V2.B16
	VEOR V1.B16, V0.B16, V0.B16
	VEOR V2.B16, V0.B16, V0.B16
	VEOR V3.B16, V0.B16, V0.B16
	B    pmull_rem16

pmull_init16:
	VLD1.P 16(R0), [V0.B16]
	VTBL   V15.B16, [V0.B16], V0.B16
	SUB    $16, R1
	MOVD   $·ac3K128(SB), R2
	VLD1   (R2), [V17.B16]

pmull_rem16:
	CMP $16, R1
	BLT pmull_tail

pmull_loop16:
	VLD1.P  16(R0), [V4.B16]
	VTBL    V15.B16, [V4.B16], V4.B16
	VPMULL2 V17.D2, V0.D2, V8.Q1
	VPMULL  V17.D1, V0.D1, V0.Q1
	VEOR    V8.B16, V0.B16, V0.B16
	VEOR    V4.B16, V0.B16, V0.B16
	SUB     $16, R1
	CMP     $16, R1
	BGE     pmull_loop16

pmull_tail:
	CBZ R1, pmull_reduce

	// Zero-scalar tail fold for 1 <= R1 <= 15 remaining bytes:
	// Overlapping load of final 16 bytes at (R0 + R1 - 16) is safe since len >= 16.
	ADD  R1, R0, R2
	SUB  $16, R2
	VLD1 (R2), [V4.B16]
	VTBL V15.B16, [V4.B16], V4.B16

	MOVD $16, R3
	SUB  R1, R3 // R3 = 16 - r

	MOVD $·ac3LowBytesMask(SB), R4
	ADD  R3, R4
	VLD1 (R4), [V5.B16]
	VAND V5.B16, V4.B16, V4.B16 // V4 = L_tail (low r bytes)

	MOVD $·ac3ShufShift(SB), R4
	ADD  R3, R4
	VLD1 (R4), [V5.B16] // left-shift r bytes mask
	ADD  $16, R4
	VLD1 (R4), [V6.B16] // right-shift (16 - r) bytes mask

	VTBL V6.B16, [V0.B16], V1.B16 // V1 = V_out = V >> (16 - r) bytes
	VTBL V5.B16, [V0.B16], V0.B16 // V0 = V_stay << r bytes
	VEOR V4.B16, V0.B16, V0.B16   // V0 = W = (V_stay << r) ^ L_tail

	VPMULL2 V17.D2, V1.D2, V8.Q1
	VPMULL  V17.D1, V1.D1, V1.Q1
	VEOR    V8.B16, V1.B16, V1.B16
	VEOR    V1.B16, V0.B16, V0.B16

pmull_reduce:
	// 128-bit V0 -> 16-bit CRC: compute (V(x) * x^16) mod P(x) in 4 PMULLs.
	MOVD $·ac3KRed(SB), R4
	VLD1 (R4), [V18.B16] // D[0]=k64, D[1]=k80
	MOVD $·ac3MuPoly(SB), R4
	VLD1 (R4), [V19.B16] // D[0]=mu, D[1]=poly

	// Step 1: T = clmul(V0_hi, x^80 mod P) ^ (V0_lo << 16).
	VPMULL2 V18.D2, V0.D2, V1.Q1
	VEXT    $8, V0.B16, V31.B16, V2.B16  // [0*8, V0_lo]
	VEXT    $6, V31.B16, V2.B16, V2.B16  // [0*2, V0_lo, 0*6] = V0_lo << 16
	VEOR    V2.B16, V1.B16, V1.B16       // V1 = T

	// Step 2: S = clmul(T_hi, x^64 mod P) ^ T_lo (strictly <= 64 bits in D[0]).
	VEXT   $8, V31.B16, V1.B16, V2.B16
	VPMULL V18.D1, V2.D1, V2.Q1
	VEOR   V2.B16, V1.B16, V1.B16

	// Step 3: Q = clmul(S >> 16, mu) >> 48.
	VUSHR  $16, V1.D2, V2.D2
	VPMULL V19.D1, V2.D1, V2.Q1
	VEXT   $6, V31.B16, V2.B16, V2.B16

	// Step 4: R = (S ^ clmul(Q, P)) & 0xFFFF.
	VEXT   $8, V31.B16, V19.B16, V3.B16
	VPMULL V3.D1, V2.D1, V2.Q1
	VEOR   V2.B16, V1.B16, V1.B16

	VMOV V1.H[0], R0
	MOVH R0, ret+24(FP)
	RET
