//go:build arm64 && !purego

#include "textflag.h"

DATA alacLPCWeights0<>+0(SB)/4, $1
DATA alacLPCWeights0<>+4(SB)/4, $2
DATA alacLPCWeights0<>+8(SB)/4, $3
DATA alacLPCWeights0<>+12(SB)/4, $4
GLOBL alacLPCWeights0<>(SB), RODATA|NOPTR, $16

DATA alacLPCWeights1<>+0(SB)/4, $5
DATA alacLPCWeights1<>+4(SB)/4, $6
DATA alacLPCWeights1<>+8(SB)/4, $7
DATA alacLPCWeights1<>+12(SB)/4, $8
GLOBL alacLPCWeights1<>(SB), RODATA|NOPTR, $16

DATA alacLPCWeights2<>+0(SB)/4, $9
DATA alacLPCWeights2<>+4(SB)/4, $10
DATA alacLPCWeights2<>+8(SB)/4, $11
DATA alacLPCWeights2<>+12(SB)/4, $12
GLOBL alacLPCWeights2<>(SB), RODATA|NOPTR, $16

DATA alacLPCMask2<>+0(SB)/4, $0xffffffff
DATA alacLPCMask2<>+4(SB)/4, $0xffffffff
DATA alacLPCMask2<>+8(SB)/4, $0
DATA alacLPCMask2<>+12(SB)/4, $0
GLOBL alacLPCMask2<>(SB), RODATA|NOPTR, $16

DATA alacLPCMask3<>+0(SB)/4, $0xffffffff
DATA alacLPCMask3<>+4(SB)/4, $0xffffffff
DATA alacLPCMask3<>+8(SB)/4, $0xffffffff
DATA alacLPCMask3<>+12(SB)/4, $0
GLOBL alacLPCMask3<>(SB), RODATA|NOPTR, $16

// ARMv8.0-A NEON two-stage branchless-hot / exact-cold adaptive LPC kernels.
//
// Never clobbers R18 (platform), R28 (g), R29 (FP), or R30 (LR).
//
// Common GPR map across all 6 kernels:
//   R0  = &out[i]
//   R1  = &errBuf[i]
//   R2  = coefPtr (init only)
//   R3  = remaining count
//   R4  = qShift
//   R5  = extShift
//   R6  = qRound = 1 << (qShift - 1)
//   R7  = qMask  = (1 << qShift) - 1
//   R8  = d      = out[i-order-1]
//   R9  = s_prev = out[i-2]
//   R10 = s_last = out[i-1]
//   R11 = c1     = rc[order-2] (int32)
//   R12 = c0     = rc[order-1] (int32)
//   Scratch GPRs: R13..R17, R19..R27
//
// Common NEON constants:
//   V26 = Vzero ([0, 0, 0, 0])
//   V27 = VnegQShift ([-qShift x 4] for VUSHL unsigned right shift)
//   V28 = Vweights0 ([1, 2, 3, 4])
//   V29 = Vweights1 ([5, 6, 7, 8]) (orders 8, 10, 12)
//   V30 = Vweights2 ([9, 10, 11, 12]) (order 12)
//   V31 = Vmask2 or Vmask3 (when needed)

// func alacLPCPredict4Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)
//
// Body: V0 = [s0, s1, 0, 0], V1 = [rc0, rc1, 0, 0] (int32), V2 = Vd.
// Tail: R9 = s2 (c1 = R11, weight 3), R10 = s3 (c0 = R12).
TEXT ·alacLPCPredict4Asm(SB), NOSPLIT, $0-40
	MOVD  outPtr+0(FP), R0
	MOVD  errPtr+8(FP), R1
	MOVD  coefPtr+16(FP), R2
	MOVD  n+24(FP), R3
	MOVWU qShift+32(FP), R4
	MOVWU extShift+36(FP), R5

	SUBS $5, R3, R3
	BLE  done4

	MOVW  $1, R6
	LSLW  R4, R6, R6
	SUBW  $1, R6, R7                // R7 = qMask
	LSRW  $1, R6, R6                // R6 = qRound
	NEGW  R4, R13
	VDUP  R13, V27.S4               // VnegQShift
	VEOR  V26.B16, V26.B16, V26.B16 // Vzero
	MOVD  $alacLPCWeights0<>(SB), R13
	VLD1  (R13), [V28.S4]
	MOVD  $alacLPCMask2<>(SB), R13
	VLD1  (R13), [V31.S4]

	// Initial window: d = out[0], V0 = [out[1], out[2], 0, 0], s2 = out[3], s3 = out[4].
	MOVW  0(R0), R8
	VDUP  R8, V2.S4
	VEOR  V0.B16, V0.B16, V0.B16
	MOVW  4(R0), R13
	MOVW  8(R0), R14
	VMOV  R13, V0.S[0]
	VMOV  R14, V0.S[1]
	MOVW  12(R0), R9                // s2
	MOVW  16(R0), R10               // s3

	// Coefs: R12 = c0, R11 = c1, V1 = [c3, c2, 0, 0].
	MOVH  0(R2), R12
	MOVH  2(R2), R11
	VEOR  V1.B16, V1.B16, V1.B16
	MOVH  6(R2), R13                // c3
	MOVH  4(R2), R14                // c2
	VMOV  R13, V1.S[0]
	VMOV  R14, V1.S[1]

	ADD $20, R0, R0
	ADD $20, R1, R1

	PCALIGN $16
loop4:
	// 1. 2-lane NEON dot product over s0, s1.
	VSUB  V2.S4, V0.S4, V6.S4       // V6 = diff
	VMUL  V1.S4, V6.S4, V7.S4       // [p0, p1, 0, 0]
	VADDP V7.S4, V7.S4, V7.S4       // lane 0 = p0 + p1
	VMOV  V7.S[0], R13              // R13 = p0 + p1
	ADDW  R6, R13, R13              // + qRound

	// 2. Fast GPR prediction for s2 (R9) + s3 (R10) -> val_i (R15).
	MOVW.P 4(R1), R14               // R14 = e
	SUBW   R8, R9, R16              // s2 - d
	MADDW  R11, R13, R16, R13       // p0..2 + qRound
	SUBW   R8, R10, R16             // s3 - d
	MADDW  R12, R13, R16, R15       // total sum
	ASRW   R4, R15, R15             // sum >> qShift
	ADDW   R8, R15, R15             // + d
	ADDW   R14, R15, R15            // + e
	LSLW   R5, R15, R15
	ASRW   R5, R15, R15             // R15 = val_i
	MOVW.P R15, 4(R0)

	// 3. Prepare scalar negMask (R16), bias (R17), sgnE (R19), limitE (R20).
	ASRW  $31, R14, R16             // negMask (0 or -1)
	ANDW  R7, R16, R17              // bias = negMask & qMask
	NEGW  R14, R19
	LSRW  $31, R19, R19
	SUBW  R14>>31, R19, R19         // sgnE (+1, -1, 0)
	SUBW  $1, R14, R20
	SUBW  R16, R20, R20
	EORW  R16, R20, R20             // limitE = (e<0 ? ~e : e-1)

	// 4. Branchless 2-lane NEON adaptation for rc0, rc1.
	VDUP  R17, V8.S4                // Vbias
	VDUP  R19, V9.S4                // VsgnE
	VDUP  R20, V10.S4               // VlimitE
	VABS  V6.S4, V11.S4
	VADD  V8.S4, V11.S4, V11.S4
	VUSHL V27.S4, V11.S4, V11.S4    // (|diff| + bias) >>_u qShift
	VMUL  V28.S4, V11.S4, V11.S4    // [u0, u1, ...]
	VEXT  $12, V11.B16, V26.B16, V12.B16 // P0 = [0, u0, ...]
	VADDP V11.S4, V11.S4, V13.S4    // lane 0 = S0 = u0 + u1
	VMOV  V13.S[0], R21             // R21 = S0 = P[2]

	VCMGE V12.S4, V10.S4, V12.S4    // active = (limitE >= P0)
	VCMGT V26.S4, V6.S4, V14.S4     // diff > 0
	VCMGT V6.S4, V26.S4, V15.S4     // diff < 0
	VSUB  V14.S4, V15.S4, V14.S4    // sign32(diff)
	VMUL  V9.S4, V14.S4, V14.S4     // delta
	VAND  V12.B16, V14.B16, V14.B16
	VAND  V31.B16, V14.B16, V14.B16 // mask2
	VADD  V14.S4, V1.S4, V1.S4      // rc0..1 updated!

	// Guard: if S0 <= limitE, update c1 & c0 in cold_tail4.
	CMPW R20, R21
	BLE  cold_tail4

after_adapt4:
	VMOV V0.S[0], R8                // next d = s0
	VDUP V0.S[0], V2.S4             // next Vd
	VMOV V0.S[1], R22               // s1
	VMOV R22, V0.S[0]
	VMOV R9, V0.S[1]                // V0 = [s1, s2, 0, 0]
	MOVW R10, R9                    // next s2 = old s3
	MOVW R15, R10                   // next s3 = val_i
	SUBS $1, R3, R3
	BNE  loop4
	RET

cold_tail4:
	// R21 = S0, R20 = limitE, R16 = negMask, R17 = bias.
	SUBW  R8, R9, R22               // diff2 = s2 - d
	NEGW  R22, R23
	LSRW  $31, R23, R23
	SUBW  R22>>31, R23, R23         // sign32(diff2)
	EORW  R16, R23, R23
	SUBW  R16, R23, R23
	ADDW  R23, R11, R11             // c1 updated!
	CMPW  $0, R22
	CNEGW LT, R22, R22              // |diff2|
	ADDW  R17, R22, R22
	LSRW  R4, R22, R22              // step2
	ADDW  R22<<1, R22, R22          // * 3
	ADDW  R22, R21, R21             // P[3]
	CMPW  R20, R21
	BGT   after_adapt4
	SUBW  R8, R10, R22              // diff3 = s3 - d
	NEGW  R22, R23
	LSRW  $31, R23, R23
	SUBW  R22>>31, R23, R23
	EORW  R16, R23, R23
	SUBW  R16, R23, R23
	ADDW  R23, R12, R12             // c0 updated!
	B     after_adapt4

done4:
	RET

// func alacLPCPredict5Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)
//
// Body: V0 = [s0, s1, s2, 0], V1 = [rc0, rc1, rc2, 0], V2 = Vd.
// Tail: R9 = s3 (c1 = R11, weight 4), R10 = s4 (c0 = R12).
TEXT ·alacLPCPredict5Asm(SB), NOSPLIT, $0-40
	MOVD  outPtr+0(FP), R0
	MOVD  errPtr+8(FP), R1
	MOVD  coefPtr+16(FP), R2
	MOVD  n+24(FP), R3
	MOVWU qShift+32(FP), R4
	MOVWU extShift+36(FP), R5

	SUBS $6, R3, R3
	BLE  done5

	MOVW  $1, R6
	LSLW  R4, R6, R6
	SUBW  $1, R6, R7
	LSRW  $1, R6, R6
	NEGW  R4, R13
	VDUP  R13, V27.S4
	VEOR  V26.B16, V26.B16, V26.B16
	MOVD  $alacLPCWeights0<>(SB), R13
	VLD1  (R13), [V28.S4]
	MOVD  $alacLPCMask3<>(SB), R13
	VLD1  (R13), [V31.S4]

	MOVW  0(R0), R8
	VDUP  R8, V2.S4
	ADD   $4, R0, R13
	VLD1  (R13), [V0.S4]
	VAND  V31.B16, V0.B16, V0.B16   // [out[1], out[2], out[3], 0]
	MOVW  16(R0), R9                // s3
	MOVW  20(R0), R10               // s4

	MOVH  0(R2), R12                // c0
	MOVH  2(R2), R11                // c1
	VEOR  V1.B16, V1.B16, V1.B16
	MOVH  8(R2), R13                // c4
	MOVH  6(R2), R14                // c3
	MOVH  4(R2), R15                // c2
	VMOV  R13, V1.S[0]
	VMOV  R14, V1.S[1]
	VMOV  R15, V1.S[2]

	ADD $24, R0, R0
	ADD $24, R1, R1

	PCALIGN $16
loop5:
	VSUB  V2.S4, V0.S4, V6.S4
	VMUL  V1.S4, V6.S4, V7.S4
	VADDP V7.S4, V7.S4, V7.S4
	VADDP V7.S4, V7.S4, V7.S4
	VMOV  V7.S[0], R13
	ADDW  R6, R13, R13

	MOVW.P 4(R1), R14
	SUBW   R8, R9, R16
	MADDW  R11, R13, R16, R13
	SUBW   R8, R10, R16
	MADDW  R12, R13, R16, R15
	ASRW   R4, R15, R15
	ADDW   R8, R15, R15
	ADDW   R14, R15, R15
	LSLW   R5, R15, R15
	ASRW   R5, R15, R15
	MOVW.P R15, 4(R0)

	ASRW  $31, R14, R16
	ANDW  R7, R16, R17
	NEGW  R14, R19
	LSRW  $31, R19, R19
	SUBW  R14>>31, R19, R19
	SUBW  $1, R14, R20
	SUBW  R16, R20, R20
	EORW  R16, R20, R20

	VDUP  R17, V8.S4
	VDUP  R19, V9.S4
	VDUP  R20, V10.S4
	VABS  V6.S4, V11.S4
	VADD  V8.S4, V11.S4, V11.S4
	VUSHL V27.S4, V11.S4, V11.S4
	VMUL  V28.S4, V11.S4, V11.S4
	VEXT  $12, V11.B16, V26.B16, V12.B16
	VADD  V12.S4, V11.S4, V11.S4
	VEXT  $8, V11.B16, V26.B16, V12.B16
	VADD  V12.S4, V11.S4, V11.S4    // I0 = [u0, u0+u1, S0=u0+u1+u2, ...]
	VEXT  $12, V11.B16, V26.B16, V12.B16 // P0 = [0, u0, u0+u1, S0]
	VMOV  V11.S[2], R21             // R21 = S0 = P[3]

	VCMGE V12.S4, V10.S4, V12.S4
	VCMGT V26.S4, V6.S4, V14.S4
	VCMGT V6.S4, V26.S4, V15.S4
	VSUB  V14.S4, V15.S4, V14.S4
	VMUL  V9.S4, V14.S4, V14.S4
	VAND  V12.B16, V14.B16, V14.B16
	VAND  V31.B16, V14.B16, V14.B16
	VADD  V14.S4, V1.S4, V1.S4

	CMPW R20, R21
	BLE  cold_tail5

after_adapt5:
	VMOV V0.S[0], R8
	VDUP V0.S[0], V2.S4
	VEXT $4, V26.B16, V0.B16, V0.B16 // [s1, s2, 0, 0]
	VMOV R9, V0.S[2]                 // [s1, s2, s3, 0]
	MOVW R10, R9
	MOVW R15, R10
	SUBS $1, R3, R3
	BNE  loop5
	RET

cold_tail5:
	SUBW  R8, R9, R22
	NEGW  R22, R23
	LSRW  $31, R23, R23
	SUBW  R22>>31, R23, R23
	EORW  R16, R23, R23
	SUBW  R16, R23, R23
	ADDW  R23, R11, R11
	CMPW  $0, R22
	CNEGW LT, R22, R22
	ADDW  R17, R22, R22
	LSRW  R4, R22, R22
	LSLW  $2, R22, R22              // * 4
	ADDW  R22, R21, R21
	CMPW  R20, R21
	BGT   after_adapt5
	SUBW  R8, R10, R22
	NEGW  R22, R23
	LSRW  $31, R23, R23
	SUBW  R22>>31, R23, R23
	EORW  R16, R23, R23
	SUBW  R16, R23, R23
	ADDW  R23, R12, R12
	B     after_adapt5

done5:
	RET

// func alacLPCPredict6Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)
//
// Body: V0 = [s0, s1, s2, s3], V1 = [rc0, rc1, rc2, rc3], V2 = Vd.
// Tail: R9 = s4 (c1 = R11, weight 5), R10 = s5 (c0 = R12).
TEXT ·alacLPCPredict6Asm(SB), NOSPLIT, $0-40
	MOVD  outPtr+0(FP), R0
	MOVD  errPtr+8(FP), R1
	MOVD  coefPtr+16(FP), R2
	MOVD  n+24(FP), R3
	MOVWU qShift+32(FP), R4
	MOVWU extShift+36(FP), R5

	SUBS $7, R3, R3
	BLE  done6

	MOVW  $1, R6
	LSLW  R4, R6, R6
	SUBW  $1, R6, R7
	LSRW  $1, R6, R6
	NEGW  R4, R13
	VDUP  R13, V27.S4
	VEOR  V26.B16, V26.B16, V26.B16
	MOVD  $alacLPCWeights0<>(SB), R13
	VLD1  (R13), [V28.S4]

	MOVW  0(R0), R8
	VDUP  R8, V2.S4
	ADD   $4, R0, R13
	VLD1  (R13), [V0.S4]            // out[1..4]
	MOVW  20(R0), R9                // s4
	MOVW  24(R0), R10               // s5

	MOVH  0(R2), R12                // c0
	MOVH  2(R2), R11                // c1
	MOVH  10(R2), R13               // c5
	MOVH  8(R2), R14                // c4
	MOVH  6(R2), R15                // c3
	MOVH  4(R2), R16                // c2
	VMOV  R13, V1.S[0]
	VMOV  R14, V1.S[1]
	VMOV  R15, V1.S[2]
	VMOV  R16, V1.S[3]

	ADD $28, R0, R0
	ADD $28, R1, R1

	PCALIGN $16
loop6:
	VSUB  V2.S4, V0.S4, V6.S4
	VMUL  V1.S4, V6.S4, V7.S4
	VADDP V7.S4, V7.S4, V7.S4
	VADDP V7.S4, V7.S4, V7.S4
	VMOV  V7.S[0], R13
	ADDW  R6, R13, R13

	MOVW.P 4(R1), R14
	SUBW   R8, R9, R16
	MADDW  R11, R13, R16, R13
	SUBW   R8, R10, R16
	MADDW  R12, R13, R16, R15
	ASRW   R4, R15, R15
	ADDW   R8, R15, R15
	ADDW   R14, R15, R15
	LSLW   R5, R15, R15
	ASRW   R5, R15, R15
	MOVW.P R15, 4(R0)

	ASRW  $31, R14, R16
	ANDW  R7, R16, R17
	NEGW  R14, R19
	LSRW  $31, R19, R19
	SUBW  R14>>31, R19, R19
	SUBW  $1, R14, R20
	SUBW  R16, R20, R20
	EORW  R16, R20, R20

	VDUP  R17, V8.S4
	VDUP  R19, V9.S4
	VDUP  R20, V10.S4
	VABS  V6.S4, V11.S4
	VADD  V8.S4, V11.S4, V11.S4
	VUSHL V27.S4, V11.S4, V11.S4
	VMUL  V28.S4, V11.S4, V11.S4
	VEXT  $12, V11.B16, V26.B16, V12.B16
	VADD  V12.S4, V11.S4, V11.S4
	VEXT  $8, V11.B16, V26.B16, V12.B16
	VADD  V12.S4, V11.S4, V11.S4    // I0 = [u0, u0+u1, u0+u1+u2, S0]
	VEXT  $12, V11.B16, V26.B16, V12.B16 // P0
	VMOV  V11.S[3], R21             // R21 = S0 = P[4]

	VCMGE V12.S4, V10.S4, V12.S4
	VCMGT V26.S4, V6.S4, V14.S4
	VCMGT V6.S4, V26.S4, V15.S4
	VSUB  V14.S4, V15.S4, V14.S4
	VMUL  V9.S4, V14.S4, V14.S4
	VAND  V12.B16, V14.B16, V14.B16
	VADD  V14.S4, V1.S4, V1.S4

	CMPW R20, R21
	BLE  cold_tail6

after_adapt6:
	VMOV V0.S[0], R8
	VDUP V0.S[0], V2.S4
	VEXT $4, V26.B16, V0.B16, V0.B16 // [s1, s2, s3, 0]
	VMOV R9, V0.S[3]                 // [s1, s2, s3, s4]
	MOVW R10, R9
	MOVW R15, R10
	SUBS $1, R3, R3
	BNE  loop6
	RET

cold_tail6:
	SUBW  R8, R9, R22
	NEGW  R22, R23
	LSRW  $31, R23, R23
	SUBW  R22>>31, R23, R23
	EORW  R16, R23, R23
	SUBW  R16, R23, R23
	ADDW  R23, R11, R11
	CMPW  $0, R22
	CNEGW LT, R22, R22
	ADDW  R17, R22, R22
	LSRW  R4, R22, R22
	ADDW  R22<<2, R22, R22          // * 5
	ADDW  R22, R21, R21
	CMPW  R20, R21
	BGT   after_adapt6
	SUBW  R8, R10, R22
	NEGW  R22, R23
	LSRW  $31, R23, R23
	SUBW  R22>>31, R23, R23
	EORW  R16, R23, R23
	SUBW  R16, R23, R23
	ADDW  R23, R12, R12
	B     after_adapt6

done6:
	RET

// func alacLPCPredict8Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)
//
// Body: V0 = [s0..s3], V1 = [rc0..rc3], V2 = [s4, s5, 0, 0], V3 = [rc4, rc5, 0, 0], V4 = Vd.
// Tail: R9 = s6 (c1 = R11, weight 7), R10 = s7 (c0 = R12).
TEXT ·alacLPCPredict8Asm(SB), NOSPLIT, $0-40
	MOVD  outPtr+0(FP), R0
	MOVD  errPtr+8(FP), R1
	MOVD  coefPtr+16(FP), R2
	MOVD  n+24(FP), R3
	MOVWU qShift+32(FP), R4
	MOVWU extShift+36(FP), R5

	SUBS $9, R3, R3
	BLE  done8

	MOVW  $1, R6
	LSLW  R4, R6, R6
	SUBW  $1, R6, R7
	LSRW  $1, R6, R6
	NEGW  R4, R13
	VDUP  R13, V27.S4
	VEOR  V26.B16, V26.B16, V26.B16
	MOVD  $alacLPCWeights0<>(SB), R13
	VLD1  (R13), [V28.S4]
	MOVD  $alacLPCWeights1<>(SB), R13
	VLD1  (R13), [V29.S4]
	MOVD  $alacLPCMask2<>(SB), R13
	VLD1  (R13), [V31.S4]

	MOVW  0(R0), R8
	VDUP  R8, V4.S4
	ADD   $4, R0, R13
	VLD1  (R13), [V0.S4]            // out[1..4]
	VEOR  V2.B16, V2.B16, V2.B16
	MOVW  20(R0), R13
	MOVW  24(R0), R14
	VMOV  R13, V2.S[0]
	VMOV  R14, V2.S[1]
	MOVW  28(R0), R9                // s6
	MOVW  32(R0), R10               // s7

	MOVH  0(R2), R12                // c0
	MOVH  2(R2), R11                // c1
	MOVH  14(R2), R13
	MOVH  12(R2), R14
	MOVH  10(R2), R15
	MOVH  8(R2), R16
	VMOV  R13, V1.S[0]
	VMOV  R14, V1.S[1]
	VMOV  R15, V1.S[2]
	VMOV  R16, V1.S[3]
	VEOR  V3.B16, V3.B16, V3.B16
	MOVH  6(R2), R13
	MOVH  4(R2), R14
	VMOV  R13, V3.S[0]
	VMOV  R14, V3.S[1]

	ADD $36, R0, R0
	ADD $36, R1, R1

	PCALIGN $16
loop8:
	VSUB  V4.S4, V0.S4, V6.S4       // diff0..3
	VMUL  V1.S4, V6.S4, V7.S4
	VSUB  V4.S4, V2.S4, V16.S4      // diff4..5
	VMLA  V3.S4, V16.S4, V7.S4
	VADDP V7.S4, V7.S4, V7.S4
	VADDP V7.S4, V7.S4, V7.S4
	VMOV  V7.S[0], R13
	ADDW  R6, R13, R13

	MOVW.P 4(R1), R14
	SUBW   R8, R9, R16
	MADDW  R11, R13, R16, R13
	SUBW   R8, R10, R16
	MADDW  R12, R13, R16, R15
	ASRW   R4, R15, R15
	ADDW   R8, R15, R15
	ADDW   R14, R15, R15
	LSLW   R5, R15, R15
	ASRW   R5, R15, R15
	MOVW.P R15, 4(R0)

	ASRW  $31, R14, R16
	ANDW  R7, R16, R17
	NEGW  R14, R19
	LSRW  $31, R19, R19
	SUBW  R14>>31, R19, R19
	SUBW  $1, R14, R20
	SUBW  R16, R20, R20
	EORW  R16, R20, R20

	VDUP  R17, V8.S4
	VDUP  R19, V9.S4
	VDUP  R20, V10.S4
	VABS  V6.S4, V11.S4
	VADD  V8.S4, V11.S4, V11.S4
	VUSHL V27.S4, V11.S4, V11.S4
	VMUL  V28.S4, V11.S4, V11.S4
	VEXT  $12, V11.B16, V26.B16, V12.B16
	VADD  V12.S4, V11.S4, V11.S4
	VEXT  $8, V11.B16, V26.B16, V12.B16
	VADD  V12.S4, V11.S4, V11.S4    // I0
	VEXT  $12, V11.B16, V26.B16, V12.B16 // P0
	VMOV  V11.S[3], R21             // S0

	VCMGE V12.S4, V10.S4, V12.S4
	VCMGT V26.S4, V6.S4, V14.S4
	VCMGT V6.S4, V26.S4, V15.S4
	VSUB  V14.S4, V15.S4, V14.S4
	VMUL  V9.S4, V14.S4, V14.S4
	VAND  V12.B16, V14.B16, V14.B16
	VADD  V14.S4, V1.S4, V1.S4

	CMPW R20, R21
	BLE  cold_tail8

after_adapt8:
	VMOV V0.S[0], R8
	VDUP V0.S[0], V4.S4
	VEXT $4, V2.B16, V0.B16, V0.B16 // [s1, s2, s3, s4]
	VMOV V2.S[1], R22               // s5
	VMOV R22, V2.S[0]
	VMOV R9, V2.S[1]                // [s5, s6, 0, 0]
	MOVW R10, R9
	MOVW R15, R10
	SUBS $1, R3, R3
	BNE  loop8
	RET

cold_tail8:
	VDUP  R21, V17.S4               // S0_vec
	VABS  V16.S4, V18.S4
	VADD  V8.S4, V18.S4, V18.S4
	VUSHL V27.S4, V18.S4, V18.S4
	VMUL  V29.S4, V18.S4, V18.S4    // [u4, u5, ...]
	VEXT  $12, V18.B16, V26.B16, V19.B16 // [0, u4, ...]
	VADD  V17.S4, V19.S4, V19.S4    // P1 = [S0, S0+u4, ...]
	VADDP V18.S4, V18.S4, V18.S4    // lane 0 = u4 + u5
	VMOV  V18.S[0], R22
	ADDW  R22, R21, R21             // P[6] = S0 + u4 + u5

	VCMGE V19.S4, V10.S4, V19.S4
	VCMGT V26.S4, V16.S4, V20.S4
	VCMGT V16.S4, V26.S4, V21.S4
	VSUB  V20.S4, V21.S4, V20.S4
	VMUL  V9.S4, V20.S4, V20.S4
	VAND  V19.B16, V20.B16, V20.B16
	VAND  V31.B16, V20.B16, V20.B16
	VADD  V20.S4, V3.S4, V3.S4      // rc4..5 updated!

	CMPW  R20, R21
	BGT   after_adapt8
	SUBW  R8, R9, R22
	NEGW  R22, R23
	LSRW  $31, R23, R23
	SUBW  R22>>31, R23, R23
	EORW  R16, R23, R23
	SUBW  R16, R23, R23
	ADDW  R23, R11, R11
	CMPW  $0, R22
	CNEGW LT, R22, R22
	ADDW  R17, R22, R22
	LSRW  R4, R22, R22
	LSLW  $3, R22, R23
	SUBW  R22, R23, R22             // * 7
	ADDW  R22, R21, R21
	CMPW  R20, R21
	BGT   after_adapt8
	SUBW  R8, R10, R22
	NEGW  R22, R23
	LSRW  $31, R23, R23
	SUBW  R22>>31, R23, R23
	EORW  R16, R23, R23
	SUBW  R16, R23, R23
	ADDW  R23, R12, R12
	B     after_adapt8

done8:
	RET

// func alacLPCPredict10Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)
//
// Body: V0 = [s0..s3], V1 = [rc0..rc3], V2 = [s4..s7], V3 = [rc4..rc7], V4 = Vd.
// Tail: R9 = s8 (c1 = R11, weight 9), R10 = s9 (c0 = R12).
TEXT ·alacLPCPredict10Asm(SB), NOSPLIT, $0-40
	MOVD  outPtr+0(FP), R0
	MOVD  errPtr+8(FP), R1
	MOVD  coefPtr+16(FP), R2
	MOVD  n+24(FP), R3
	MOVWU qShift+32(FP), R4
	MOVWU extShift+36(FP), R5

	SUBS $11, R3, R3
	BLE  done10

	MOVW  $1, R6
	LSLW  R4, R6, R6
	SUBW  $1, R6, R7
	LSRW  $1, R6, R6
	NEGW  R4, R13
	VDUP  R13, V27.S4
	VEOR  V26.B16, V26.B16, V26.B16
	MOVD  $alacLPCWeights0<>(SB), R13
	VLD1  (R13), [V28.S4]
	MOVD  $alacLPCWeights1<>(SB), R13
	VLD1  (R13), [V29.S4]

	MOVW  0(R0), R8
	VDUP  R8, V4.S4
	ADD   $4, R0, R13
	VLD1  (R13), [V0.S4]
	ADD   $20, R0, R13
	VLD1  (R13), [V2.S4]
	MOVW  36(R0), R9                // s8
	MOVW  40(R0), R10               // s9

	MOVH  0(R2), R12                // c0
	MOVH  2(R2), R11                // c1
	MOVH  18(R2), R13
	MOVH  16(R2), R14
	MOVH  14(R2), R15
	MOVH  12(R2), R16
	VMOV  R13, V1.S[0]
	VMOV  R14, V1.S[1]
	VMOV  R15, V1.S[2]
	VMOV  R16, V1.S[3]
	MOVH  10(R2), R13
	MOVH  8(R2), R14
	MOVH  6(R2), R15
	MOVH  4(R2), R16
	VMOV  R13, V3.S[0]
	VMOV  R14, V3.S[1]
	VMOV  R15, V3.S[2]
	VMOV  R16, V3.S[3]

	ADD $44, R0, R0
	ADD $44, R1, R1

	PCALIGN $16
loop10:
	VSUB  V4.S4, V0.S4, V6.S4
	VMUL  V1.S4, V6.S4, V7.S4
	VSUB  V4.S4, V2.S4, V16.S4
	VMLA  V3.S4, V16.S4, V7.S4
	VADDP V7.S4, V7.S4, V7.S4
	VADDP V7.S4, V7.S4, V7.S4
	VMOV  V7.S[0], R13
	ADDW  R6, R13, R13

	MOVW.P 4(R1), R14
	SUBW   R8, R9, R16
	MADDW  R11, R13, R16, R13
	SUBW   R8, R10, R16
	MADDW  R12, R13, R16, R15
	ASRW   R4, R15, R15
	ADDW   R8, R15, R15
	ADDW   R14, R15, R15
	LSLW   R5, R15, R15
	ASRW   R5, R15, R15
	MOVW.P R15, 4(R0)

	ASRW  $31, R14, R16
	ANDW  R7, R16, R17
	NEGW  R14, R19
	LSRW  $31, R19, R19
	SUBW  R14>>31, R19, R19
	SUBW  $1, R14, R20
	SUBW  R16, R20, R20
	EORW  R16, R20, R20

	VDUP  R17, V8.S4
	VDUP  R19, V9.S4
	VDUP  R20, V10.S4
	VABS  V6.S4, V11.S4
	VADD  V8.S4, V11.S4, V11.S4
	VUSHL V27.S4, V11.S4, V11.S4
	VMUL  V28.S4, V11.S4, V11.S4
	VEXT  $12, V11.B16, V26.B16, V12.B16
	VADD  V12.S4, V11.S4, V11.S4
	VEXT  $8, V11.B16, V26.B16, V12.B16
	VADD  V12.S4, V11.S4, V11.S4
	VEXT  $12, V11.B16, V26.B16, V12.B16
	VMOV  V11.S[3], R21             // S0

	VCMGE V12.S4, V10.S4, V12.S4
	VCMGT V26.S4, V6.S4, V14.S4
	VCMGT V6.S4, V26.S4, V15.S4
	VSUB  V14.S4, V15.S4, V14.S4
	VMUL  V9.S4, V14.S4, V14.S4
	VAND  V12.B16, V14.B16, V14.B16
	VADD  V14.S4, V1.S4, V1.S4

	CMPW R20, R21
	BLE  cold_tail10

after_adapt10:
	VMOV V0.S[0], R8
	VDUP V0.S[0], V4.S4
	VEXT $4, V2.B16, V0.B16, V0.B16
	VEXT $4, V26.B16, V2.B16, V2.B16
	VMOV R9, V2.S[3]
	MOVW R10, R9
	MOVW R15, R10
	SUBS $1, R3, R3
	BNE  loop10
	RET

cold_tail10:
	VDUP  R21, V17.S4               // S0_vec
	VABS  V16.S4, V18.S4
	VADD  V8.S4, V18.S4, V18.S4
	VUSHL V27.S4, V18.S4, V18.S4
	VMUL  V29.S4, V18.S4, V18.S4
	VEXT  $12, V18.B16, V26.B16, V19.B16
	VADD  V19.S4, V18.S4, V18.S4
	VEXT  $8, V18.B16, V26.B16, V19.B16
	VADD  V19.S4, V18.S4, V18.S4    // I1
	VEXT  $12, V18.B16, V26.B16, V19.B16 // P1_local
	VADD  V17.S4, V19.S4, V19.S4    // P1
	VMOV  V18.S[3], R22             // S1
	ADDW  R22, R21, R21             // P[8] = S0 + S1

	VCMGE V19.S4, V10.S4, V19.S4
	VCMGT V26.S4, V16.S4, V20.S4
	VCMGT V16.S4, V26.S4, V21.S4
	VSUB  V20.S4, V21.S4, V20.S4
	VMUL  V9.S4, V20.S4, V20.S4
	VAND  V19.B16, V20.B16, V20.B16
	VADD  V20.S4, V3.S4, V3.S4      // rc4..7 updated!

	CMPW  R20, R21
	BGT   after_adapt10
	SUBW  R8, R9, R22
	NEGW  R22, R23
	LSRW  $31, R23, R23
	SUBW  R22>>31, R23, R23
	EORW  R16, R23, R23
	SUBW  R16, R23, R23
	ADDW  R23, R11, R11
	CMPW  $0, R22
	CNEGW LT, R22, R22
	ADDW  R17, R22, R22
	LSRW  R4, R22, R22
	ADDW  R22<<3, R22, R22          // * 9
	ADDW  R22, R21, R21
	CMPW  R20, R21
	BGT   after_adapt10
	SUBW  R8, R10, R22
	NEGW  R22, R23
	LSRW  $31, R23, R23
	SUBW  R22>>31, R23, R23
	EORW  R16, R23, R23
	SUBW  R16, R23, R23
	ADDW  R23, R12, R12
	B     after_adapt10

done10:
	RET

// func alacLPCPredict12Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)
//
// Body:
//   V0 = [s0..s3], V1 = [rc0..rc3]
//   V2 = [s4..s7], V3 = [rc4..rc7]
//   V4 = [s8, s9, 0, 0], V5 = [rc8, rc9, 0, 0]
//   V25 = Vd
// Tail: R9 = s10 (c1 = R11, weight 11), R10 = s11 (c0 = R12).
TEXT ·alacLPCPredict12Asm(SB), NOSPLIT, $0-40
	MOVD  outPtr+0(FP), R0
	MOVD  errPtr+8(FP), R1
	MOVD  coefPtr+16(FP), R2
	MOVD  n+24(FP), R3
	MOVWU qShift+32(FP), R4
	MOVWU extShift+36(FP), R5

	SUBS $13, R3, R3
	BLE  done12

	MOVW  $1, R6
	LSLW  R4, R6, R6
	SUBW  $1, R6, R7
	LSRW  $1, R6, R6
	NEGW  R4, R13
	VDUP  R13, V27.S4
	VEOR  V26.B16, V26.B16, V26.B16
	MOVD  $alacLPCWeights0<>(SB), R13
	VLD1  (R13), [V28.S4]
	MOVD  $alacLPCWeights1<>(SB), R13
	VLD1  (R13), [V29.S4]
	MOVD  $alacLPCWeights2<>(SB), R13
	VLD1  (R13), [V30.S4]
	MOVD  $alacLPCMask2<>(SB), R13
	VLD1  (R13), [V31.S4]

	MOVW  0(R0), R8
	VDUP  R8, V25.S4                // Vd
	ADD   $4, R0, R13
	VLD1  (R13), [V0.S4]
	ADD   $20, R0, R13
	VLD1  (R13), [V2.S4]
	VEOR  V4.B16, V4.B16, V4.B16
	MOVW  36(R0), R13
	MOVW  40(R0), R14
	VMOV  R13, V4.S[0]
	VMOV  R14, V4.S[1]
	MOVW  44(R0), R9                // s10
	MOVW  48(R0), R10               // s11

	MOVH  0(R2), R12                // c0
	MOVH  2(R2), R11                // c1
	MOVH  22(R2), R13
	MOVH  20(R2), R14
	MOVH  18(R2), R15
	MOVH  16(R2), R16
	VMOV  R13, V1.S[0]
	VMOV  R14, V1.S[1]
	VMOV  R15, V1.S[2]
	VMOV  R16, V1.S[3]
	MOVH  14(R2), R13
	MOVH  12(R2), R14
	MOVH  10(R2), R15
	MOVH  8(R2), R16
	VMOV  R13, V3.S[0]
	VMOV  R14, V3.S[1]
	VMOV  R15, V3.S[2]
	VMOV  R16, V3.S[3]
	VEOR  V5.B16, V5.B16, V5.B16
	MOVH  6(R2), R13
	MOVH  4(R2), R14
	VMOV  R13, V5.S[0]
	VMOV  R14, V5.S[1]

	ADD $52, R0, R0
	ADD $52, R1, R1

	PCALIGN $16
loop12:
	VSUB  V25.S4, V0.S4, V6.S4      // diff0..3
	VMUL  V1.S4, V6.S4, V7.S4
	VSUB  V25.S4, V2.S4, V16.S4     // diff4..7
	VMLA  V3.S4, V16.S4, V7.S4
	VSUB  V25.S4, V4.S4, V22.S4     // diff8..9
	VMLA  V5.S4, V22.S4, V7.S4
	VADDP V7.S4, V7.S4, V7.S4
	VADDP V7.S4, V7.S4, V7.S4
	VMOV  V7.S[0], R13
	ADDW  R6, R13, R13

	MOVW.P 4(R1), R14
	SUBW   R8, R9, R16
	MADDW  R11, R13, R16, R13
	SUBW   R8, R10, R16
	MADDW  R12, R13, R16, R15
	ASRW   R4, R15, R15
	ADDW   R8, R15, R15
	ADDW   R14, R15, R15
	LSLW   R5, R15, R15
	ASRW   R5, R15, R15
	MOVW.P R15, 4(R0)

	ASRW  $31, R14, R16
	ANDW  R7, R16, R17
	NEGW  R14, R19
	LSRW  $31, R19, R19
	SUBW  R14>>31, R19, R19
	SUBW  $1, R14, R20
	SUBW  R16, R20, R20
	EORW  R16, R20, R20

	VDUP  R17, V8.S4
	VDUP  R19, V9.S4
	VDUP  R20, V10.S4
	VABS  V6.S4, V11.S4
	VADD  V8.S4, V11.S4, V11.S4
	VUSHL V27.S4, V11.S4, V11.S4
	VMUL  V28.S4, V11.S4, V11.S4
	VEXT  $12, V11.B16, V26.B16, V12.B16
	VADD  V12.S4, V11.S4, V11.S4
	VEXT  $8, V11.B16, V26.B16, V12.B16
	VADD  V12.S4, V11.S4, V11.S4
	VEXT  $12, V11.B16, V26.B16, V12.B16
	VMOV  V11.S[3], R21             // S0

	VCMGE V12.S4, V10.S4, V12.S4
	VCMGT V26.S4, V6.S4, V14.S4
	VCMGT V6.S4, V26.S4, V15.S4
	VSUB  V14.S4, V15.S4, V14.S4
	VMUL  V9.S4, V14.S4, V14.S4
	VAND  V12.B16, V14.B16, V14.B16
	VADD  V14.S4, V1.S4, V1.S4

	CMPW R20, R21
	BLE  cold_tail12

after_adapt12:
	VMOV V0.S[0], R8
	VDUP V0.S[0], V25.S4
	VEXT $4, V2.B16, V0.B16, V0.B16
	VEXT $4, V4.B16, V2.B16, V2.B16
	VMOV V4.S[1], R22               // s9
	VMOV R22, V4.S[0]
	VMOV R9, V4.S[1]                // [s9, s10, 0, 0]
	MOVW R10, R9
	MOVW R15, R10
	SUBS $1, R3, R3
	BNE  loop12
	RET

cold_tail12:
	// Group 1 (s4..s7) in V16, V3.
	VDUP  R21, V17.S4               // S0_vec
	VABS  V16.S4, V18.S4
	VADD  V8.S4, V18.S4, V18.S4
	VUSHL V27.S4, V18.S4, V18.S4
	VMUL  V29.S4, V18.S4, V18.S4
	VEXT  $12, V18.B16, V26.B16, V19.B16
	VADD  V19.S4, V18.S4, V18.S4
	VEXT  $8, V18.B16, V26.B16, V19.B16
	VADD  V19.S4, V18.S4, V18.S4    // I1
	VEXT  $12, V18.B16, V26.B16, V19.B16 // P1_local
	VADD  V17.S4, V19.S4, V19.S4    // P1
	VMOV  V18.S[3], R22             // S1
	ADDW  R22, R21, R21             // S01

	VCMGE V19.S4, V10.S4, V19.S4
	VCMGT V26.S4, V16.S4, V20.S4
	VCMGT V16.S4, V26.S4, V21.S4
	VSUB  V20.S4, V21.S4, V20.S4
	VMUL  V9.S4, V20.S4, V20.S4
	VAND  V19.B16, V20.B16, V20.B16
	VADD  V20.S4, V3.S4, V3.S4      // rc4..7 updated!

	// Group 2 (s8..s9) in V22, V5.
	VDUP  R21, V17.S4               // S01_vec
	VABS  V22.S4, V18.S4
	VADD  V8.S4, V18.S4, V18.S4
	VUSHL V27.S4, V18.S4, V18.S4
	VMUL  V30.S4, V18.S4, V18.S4    // [u8, u9, ...]
	VEXT  $12, V18.B16, V26.B16, V19.B16 // [0, u8, ...]
	VADD  V17.S4, V19.S4, V19.S4    // P2 = [S01, S01+u8, ...]
	VADDP V18.S4, V18.S4, V18.S4    // lane 0 = u8 + u9
	VMOV  V18.S[0], R22
	ADDW  R22, R21, R21             // P[10] = S01 + u8 + u9

	VCMGE V19.S4, V10.S4, V19.S4
	VCMGT V26.S4, V22.S4, V20.S4
	VCMGT V22.S4, V26.S4, V21.S4
	VSUB  V20.S4, V21.S4, V20.S4
	VMUL  V9.S4, V20.S4, V20.S4
	VAND  V19.B16, V20.B16, V20.B16
	VAND  V31.B16, V20.B16, V20.B16
	VADD  V20.S4, V5.S4, V5.S4      // rc8..9 updated!

	CMPW  R20, R21
	BGT   after_adapt12
	SUBW  R8, R9, R22
	NEGW  R22, R23
	LSRW  $31, R23, R23
	SUBW  R22>>31, R23, R23
	EORW  R16, R23, R23
	SUBW  R16, R23, R23
	ADDW  R23, R11, R11
	CMPW  $0, R22
	CNEGW LT, R22, R22
	ADDW  R17, R22, R22
	LSRW  R4, R22, R22
	ADDW  R22<<1, R22, R23          // 3 * step
	ADDW  R22<<3, R23, R22          // 11 * step
	ADDW  R22, R21, R21
	CMPW  R20, R21
	BGT   after_adapt12
	SUBW  R8, R10, R22
	NEGW  R22, R23
	LSRW  $31, R23, R23
	SUBW  R22>>31, R23, R23
	EORW  R16, R23, R23
	SUBW  R16, R23, R23
	ADDW  R23, R12, R12
	B     after_adapt12

done12:
	RET
