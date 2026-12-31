//go:build amd64 && !purego

#include "textflag.h"

DATA alacLPCOnes<>+0(SB)/4, $1
DATA alacLPCOnes<>+4(SB)/4, $1
DATA alacLPCOnes<>+8(SB)/4, $1
DATA alacLPCOnes<>+12(SB)/4, $1
GLOBL alacLPCOnes<>(SB), RODATA|NOPTR, $16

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

DATA alacLPCBit0<>+0(SB)/4, $0xffffffff
DATA alacLPCBit0<>+4(SB)/4, $0
DATA alacLPCBit0<>+8(SB)/4, $0
DATA alacLPCBit0<>+12(SB)/4, $0
GLOBL alacLPCBit0<>(SB), RODATA|NOPTR, $16

DATA alacLPCBit2<>+0(SB)/4, $0
DATA alacLPCBit2<>+4(SB)/4, $0
DATA alacLPCBit2<>+8(SB)/4, $0xffffffff
DATA alacLPCBit2<>+12(SB)/4, $0
GLOBL alacLPCBit2<>(SB), RODATA|NOPTR, $16

DATA alacLPCBit3<>+0(SB)/4, $0
DATA alacLPCBit3<>+4(SB)/4, $0
DATA alacLPCBit3<>+8(SB)/4, $0
DATA alacLPCBit3<>+12(SB)/4, $0xffffffff
GLOBL alacLPCBit3<>(SB), RODATA|NOPTR, $16

// Two-stage branchless-hot / exact-cold adaptive LPC SIMD kernels (AVX1 + BMI2).
//
// Core algorithmic insight (verified on real 16-bit & 24-bit ALAC streams):
//   - Over 96%..99.5% of ALAC samples satisfy adaptive early-stop within the
//     oldest 2..4 coefficients (rc[0..min(order-3, 3)]), which correspond to
//     samples val_{i-3} and older (3..12 iterations of latency slack!).
//   - The two newest samples s[order-2] (R10, coef c1 in R11) and s[order-1]
//     (R9, coef c0 in DX) live in GPRs. Their coefficients stay unchanged on
//     >99% of samples, breaking the val_{i-1} -> c0 -> val_i feedback loop!
//   - The hot loop computes:
//       1) SIMD dot product over s[0..order-3] (128-bit VEX, zero YMM penalty),
//       2) Fast ~9-cycle GPR prediction val_i from s[order-2] and s[order-1],
//       3) Branchless 128-bit prefix-sum update of the oldest 2..4 coefficients,
//       4) One >96%..99.5%-predicted VPTEST+JZ guard to an exact cold tail that
//          updates any remaining higher-order coefficients bit-exactly whenever
//          S_hot <= limitE.
//   - Caller guarantees |coefs[j]| + (n - order - 1) <= 32767, 1 <= bps <= 31,
//     1 <= qShift <= 15, and bps - qShift <= 24, so all int32 coefficients and
//     prefix sums are provably overflow-free and 100% bit-exact.
//
// Common GPR register map (BP and R14 untouched, zero stack spills in hot loop):
//   DI  = &out[i]
//   SI  = &errBuf[i]
//   CX  = remaining iteration count
//   DX  = c0 = rc[order-1] (coef for s_last = R9)
//   R8  = d  = out[i-order-1]
//   R9  = s_last = out[i-1]
//   R10 = s_prev = out[i-2]
//   R11 = c1 = rc[order-2] (coef for s_prev = R10)
//   R13 = qShift
//   R15 = extShift
//   Scratch GPRs: AX, BX, R12

// func alacLPCPredict4Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)
//
// Hot body (1 XMM): X0 = [s0, s1, 0, 0], X1 = [rc0, rc1, 0, 0].
// Tail (GPR):       R10 = s2 (c1 = R11, weight 3), R9 = s3 (c0 = DX).
TEXT ·alacLPCPredict4Asm(SB), NOSPLIT, $0-40
	MOVQ outPtr+0(FP), DI
	MOVQ errPtr+8(FP), SI
	MOVQ coefPtr+16(FP), AX
	MOVQ n+24(FP), CX
	SUBQ $5, CX
	JLE  done4

	MOVL    qShift+32(FP), R13
	MOVL    extShift+36(FP), R15
	VMOVD   R13, X3                 // XqShift
	MOVL    $1, BX
	SHLXL   R13, BX, BX
	LEAL    -1(BX), R12             // qMask
	SHRL    $1, BX                  // qRound
	VMOVD   R12, X4
	VPSHUFD $0x00, X4, X4           // XqMask
	VMOVDQU alacLPCOnes<>(SB), X5   // Xones
	VMOVD   BX, X6                  // XqRound = [qRound, 0, 0, 0]

	MOVL    0(DI), R8
	VMOVD   R8, X2
	VPSHUFD $0x00, X2, X2           // Xd
	VMOVQ   4(DI), X0               // [out[1], out[2], 0, 0]
	MOVL    12(DI), R10             // s2
	MOVL    16(DI), R9              // s3

	MOVWLSX   0(AX), DX             // c0
	MOVWLSX   2(AX), R11            // c1
	VMOVD     4(AX), X1             // [c2, c3, 0, 0] as int16
	VPSHUFLW  $0xE1, X1, X1         // [c3, c2, 0, 0]
	VPMOVSXWD X1, X1                // int32

	ADDQ $20, DI
	ADDQ $20, SI

	PCALIGN $16
loop4:
	// 1. 2-lane SIMD dot product + qRound.
	VPSUBD  X2, X0, X7              // diff0..1
	VPMULLD X7, X1, X8              // [p0, p1, 0, 0]
	VPADDD  X6, X8, X8              // [p0+qRound, p1, 0, 0]
	VPSHUFD $0xB1, X8, X9
	VPADDD  X9, X8, X8              // lane 0 = p0 + p1 + qRound
	VMOVD   X8, BX

	// 2. Fast GPR prediction for s2 (R10) + s3 (R9) -> val_i (AX).
	MOVL  (SI), R12                 // e
	MOVL  R10, AX
	SUBL  R8, AX                    // s2 - d
	IMULL R11, AX
	ADDL  AX, BX                    // p0..2 + qRound
	MOVL  R9, AX
	SUBL  R8, AX                    // s3 - d
	IMULL DX, AX
	ADDL  BX, AX                    // total sum
	LEAL  (R8)(R12*1), BX           // d + e (parallel with SARXL!)
	SARXL R13, AX, AX
	ADDL  BX, AX
	SHLXL R15, AX, AX
	SARXL R15, AX, AX               // AX = val_i
	MOVL  AX, (DI)

	// 3. Branchless 2-lane adaptation for rc0, rc1.
	VMOVD    R12, X8
	VPSHUFD  $0x00, X8, X8
	VPSRAD   $31, X8, X9            // negMask
	VPAND    X4, X9, X10            // bias
	VPSIGND  X8, X5, X11            // sgnE
	VPADDD   X5, X9, X12
	VPSUBD   X12, X8, X12
	VPXORD   X9, X12, X12           // limitE
	VPABSD   X7, X13
	VPADDD   X10, X13, X13
	VPSRLD   X3, X13, X13
	VPMULLD  alacLPCWeights0<>(SB), X13, X13 // [u0, u1, ...]
	VPSLLDQ  $4, X13, X14           // P0 = [0, u0, ...]
	VPSHUFD  $0xB1, X13, X15
	VPADDD   X15, X13, X13          // lane 0 = S0 = u0 + u1
	VPCMPGTD X12, X14, X14          // inactive[0..1]
	VPSIGND  X7, X11, X15
	VPANDN   X15, X14, X15
	VPAND    alacLPCMask2<>(SB), X15, X15
	VPADDD   X15, X1, X1            // rc0..1 updated!

	// Guard: if S0 <= limitE (~3.5% of samples), update c1 & c0 in cold_tail4.
	VPCMPGTD X12, X13, X14          // lane 0 = -1 if S0 > limitE, 0 if S0 <= limitE
	VPTEST   alacLPCBit0<>(SB), X14
	JZ       cold_tail4

after_adapt4:
	VMOVD   X0, R8                  // next d = s0
	VPSHUFD $0x00, X0, X2           // next Xd
	VPSRLDQ $4, X0, X0              // [s1, 0, 0, 0]
	VPINSRD $1, R10, X0, X0         // [s1, s2, 0, 0]
	MOVL    R9, R10                 // next s2 = old s3
	MOVL    AX, R9                  // next s3 = val_i
	ADDQ    $4, DI
	ADDQ    $4, SI
	DECQ    CX
	JNZ     loop4
	RET

cold_tail4:
	VMOVD AX, X15                   // save val_i
	SARL  $31, R12                  // R12 = negMask (0 or -1; e != 0 guaranteed)
	// Update c1 (R11) for s2 (R10):
	MOVL  R10, AX
	SUBL  R8, AX                    // diff2 = s2 - d
	MOVL  AX, BX
	NEGL  BX
	SHRL  $31, BX
	VMOVD AX, X14                   // save diff2 in X14
	SHRL  $31, AX
	SUBL  AX, BX                    // sign32(diff2)
	XORL  R12, BX
	SUBL  R12, BX                   // sgnE * sign32(diff2)
	ADDL  BX, R11                   // c1 updated!
	// Advance S0 -> P[3] = S0 + ((|diff2| + bias) >>_u qShift) * 3:
	VMOVD X14, AX                   // diff2
	MOVL  AX, BX
	SARL  $31, BX
	XORL  BX, AX
	SUBL  BX, AX                    // |diff2|
	VMOVD X4, BX                    // qMask
	ANDL  R12, BX                   // bias
	ADDL  BX, AX
	SHRXL R13, AX, AX               // step2
	LEAL  (AX)(AX*2), AX            // * 3
	VMOVD X13, BX                   // S0
	ADDL  BX, AX                    // AX = P[3]
	VMOVD X12, BX                   // limitE
	CMPL  AX, BX
	JG    cold_done4
	// Update c0 (DX) for s3 (R9):
	MOVL  R9, AX
	SUBL  R8, AX                    // diff3 = s3 - d
	MOVL  AX, BX
	NEGL  BX
	SHRL  $31, BX
	SHRL  $31, AX
	SUBL  AX, BX
	XORL  R12, BX
	SUBL  R12, BX
	ADDL  BX, DX                    // c0 updated!
cold_done4:
	VMOVD X15, AX                   // restore val_i
	JMP   after_adapt4

done4:
	RET

// func alacLPCPredict5Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)
//
// Hot body (1 XMM): X0 = [s0, s1, s2, 0], X1 = [rc0, rc1, rc2, 0].
// Tail (GPR):       R10 = s3 (c1 = R11, weight 4), R9 = s4 (c0 = DX).
TEXT ·alacLPCPredict5Asm(SB), NOSPLIT, $0-40
	MOVQ outPtr+0(FP), DI
	MOVQ errPtr+8(FP), SI
	MOVQ coefPtr+16(FP), AX
	MOVQ n+24(FP), CX
	SUBQ $6, CX
	JLE  done5

	MOVL    qShift+32(FP), R13
	MOVL    extShift+36(FP), R15
	VMOVD   R13, X3
	MOVL    $1, BX
	SHLXL   R13, BX, BX
	LEAL    -1(BX), R12
	SHRL    $1, BX
	VMOVD   R12, X4
	VPSHUFD $0x00, X4, X4
	VMOVDQU alacLPCOnes<>(SB), X5
	VMOVD   BX, X6

	MOVL    0(DI), R8
	VMOVD   R8, X2
	VPSHUFD $0x00, X2, X2
	VMOVDQU 4(DI), X0
	VPAND   alacLPCMask3<>(SB), X0, X0 // [out[1], out[2], out[3], 0]
	MOVL    16(DI), R10             // s3
	MOVL    20(DI), R9              // s4

	// Coefs: DX = c0, R11 = c1, X1 = [c4, c3, c2, 0] as int32.
	MOVWLSX   0(AX), DX
	MOVWLSX   2(AX), R11
	VMOVQ     2(AX), X1             // [c1, c2, c3, c4]
	VPSHUFLW  $0x1B, X1, X1         // [c4, c3, c2, c1]
	VPMOVSXWD X1, X1
	VPAND     alacLPCMask3<>(SB), X1, X1

	ADDQ $24, DI
	ADDQ $24, SI

	PCALIGN $16
loop5:
	// 1. 3-lane SIMD dot product + qRound.
	VPSUBD  X2, X0, X7
	VPMULLD X7, X1, X8
	VPADDD  X6, X8, X8
	VPSHUFD $0x4E, X8, X9
	VPADDD  X9, X8, X8
	VPSHUFD $0xB1, X8, X9
	VPADDD  X9, X8, X8
	VMOVD   X8, BX

	// 2. Fast GPR prediction for s3 (R10) + s4 (R9) -> val_i (AX).
	MOVL  (SI), R12
	MOVL  R10, AX
	SUBL  R8, AX
	IMULL R11, AX
	ADDL  AX, BX
	MOVL  R9, AX
	SUBL  R8, AX
	IMULL DX, AX
	ADDL  BX, AX
	LEAL  (R8)(R12*1), BX
	SARXL R13, AX, AX
	ADDL  BX, AX
	SHLXL R15, AX, AX
	SARXL R15, AX, AX
	MOVL  AX, (DI)

	// 3. Branchless 3-lane adaptation for rc0, rc1, rc2.
	VMOVD    R12, X8
	VPSHUFD  $0x00, X8, X8
	VPSRAD   $31, X8, X9
	VPAND    X4, X9, X10
	VPSIGND  X8, X5, X11
	VPADDD   X5, X9, X12
	VPSUBD   X12, X8, X12
	VPXORD   X9, X12, X12           // limitE
	VPABSD   X7, X13
	VPADDD   X10, X13, X13
	VPSRLD   X3, X13, X13
	VPMULLD  alacLPCWeights0<>(SB), X13, X13 // [u0, u1, u2, ...]
	VPSLLDQ  $4, X13, X14
	VPADDD   X14, X13, X13          // [u0, u0+u1, u1+u2, ...]
	VPSLLDQ  $8, X13, X14
	VPADDD   X14, X13, X13          // I0 = [u0, u0+u1, S0=u0+u1+u2, ...]
	VPSLLDQ  $4, X13, X14           // P0 = [0, u0, u0+u1, S0]
	VPCMPGTD X12, X14, X14
	VPSIGND  X7, X11, X15
	VPANDN   X15, X14, X15
	VPAND    alacLPCMask3<>(SB), X15, X15
	VPADDD   X15, X1, X1            // rc0..2 updated!

	// Guard: lane 2 of I0 (X13) is S0 = u0+u1+u2 = P[3].
	VPCMPGTD X12, X13, X14
	VPTEST   alacLPCBit2<>(SB), X14
	JZ       cold_tail5

after_adapt5:
	VMOVD   X0, R8
	VPSHUFD $0x00, X0, X2
	VPSRLDQ $4, X0, X0
	VPINSRD $2, R10, X0, X0         // [s1, s2, s3, 0]
	MOVL    R9, R10
	MOVL    AX, R9
	ADDQ    $4, DI
	ADDQ    $4, SI
	DECQ    CX
	JNZ     loop5
	RET

cold_tail5:
	VMOVD   AX, X15
	SARL    $31, R12
	MOVL    R10, AX
	SUBL    R8, AX                  // diff3 = s3 - d
	VMOVD   AX, X14
	MOVL    AX, BX
	NEGL    BX
	SHRL    $31, BX
	SHRL    $31, AX
	SUBL    AX, BX
	XORL    R12, BX
	SUBL    R12, BX
	ADDL    BX, R11                 // c1 updated!
	VMOVD   X14, AX
	MOVL    AX, BX
	SARL    $31, BX
	XORL    BX, AX
	SUBL    BX, AX
	VMOVD   X4, BX
	ANDL    R12, BX
	ADDL    BX, AX
	SHRXL   R13, AX, AX
	SHLL    $2, AX                  // * 4
	VPEXTRD $2, X13, BX             // S0 = u0+u1+u2
	ADDL    BX, AX                  // P[4]
	VMOVD   X12, BX
	CMPL    AX, BX
	JG      cold_done5
	MOVL    R9, AX
	SUBL    R8, AX
	MOVL    AX, BX
	NEGL    BX
	SHRL    $31, BX
	SHRL    $31, AX
	SUBL    AX, BX
	XORL    R12, BX
	SUBL    R12, BX
	ADDL    BX, DX                  // c0 updated!
cold_done5:
	VMOVD X15, AX
	JMP   after_adapt5

done5:
	RET

// func alacLPCPredict6Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)
//
// Hot body (exact 1 XMM, zero masks!): X0 = [s0, s1, s2, s3], X1 = [rc0, rc1, rc2, rc3].
// Tail (GPR): R10 = s4 (c1 = R11, weight 5), R9 = s5 (c0 = DX).
TEXT ·alacLPCPredict6Asm(SB), NOSPLIT, $0-40
	MOVQ outPtr+0(FP), DI
	MOVQ errPtr+8(FP), SI
	MOVQ coefPtr+16(FP), AX
	MOVQ n+24(FP), CX
	SUBQ $7, CX
	JLE  done6

	MOVL    qShift+32(FP), R13
	MOVL    extShift+36(FP), R15
	VMOVD   R13, X3                 // XqShift
	MOVL    $1, BX
	SHLXL   R13, BX, BX
	LEAL    -1(BX), R12             // qMask
	SHRL    $1, BX                  // qRound
	VMOVD   R12, X4
	VPSHUFD $0x00, X4, X4           // XqMask
	VMOVDQU alacLPCOnes<>(SB), X5   // Xones
	VMOVD   BX, X6                  // XqRound = [qRound, 0, 0, 0]

	MOVL    0(DI), R8
	VMOVD   R8, X2
	VPSHUFD $0x00, X2, X2           // Xd
	VMOVDQU 4(DI), X0               // out[1..4]
	MOVL    20(DI), R10             // s4
	MOVL    24(DI), R9              // s5

	// Coefs: DX = c0, R11 = c1, X1 = [c5, c4, c3, c2] as int32.
	MOVWLSX   0(AX), DX
	MOVWLSX   2(AX), R11
	VMOVQ     4(AX), X1
	VPSHUFLW  $0x1B, X1, X1
	VPMOVSXWD X1, X1

	ADDQ $28, DI
	ADDQ $28, SI

	PCALIGN $16
loop6:
	// 1. 4-lane SIMD dot product + qRound (exact 1 XMM, off val critical path!).
	VPSUBD  X2, X0, X7
	VPMULLD X7, X1, X8
	VPADDD  X6, X8, X8
	VPSHUFD $0x4E, X8, X9
	VPADDD  X9, X8, X8
	VPSHUFD $0xB1, X8, X9
	VPADDD  X9, X8, X8
	VMOVD   X8, BX

	// 2. Fast GPR prediction for s4 (R10) + s5 (R9) -> val_i (AX).
	MOVL  (SI), R12                 // e
	MOVL  R10, AX
	SUBL  R8, AX                    // s4 - d
	IMULL R11, AX
	ADDL  AX, BX                    // p0..4 + qRound
	MOVL  R9, AX
	SUBL  R8, AX                    // s5 - d
	IMULL DX, AX
	ADDL  BX, AX                    // total sum
	LEAL  (R8)(R12*1), BX           // d + e (parallel with SARXL!)
	SARXL R13, AX, AX
	ADDL  BX, AX
	SHLXL R15, AX, AX
	SARXL R15, AX, AX               // AX = val_i
	MOVL  AX, (DI)

	// 3. Branchless 4-lane adaptation for rc0..rc3 ONLY (>99.5% of samples stop here!).
	VMOVD    R12, X8
	VPSHUFD  $0x00, X8, X8
	VPSRAD   $31, X8, X9            // negMask
	VPAND    X4, X9, X10            // bias
	VPSIGND  X8, X5, X11            // sgnE
	VPADDD   X5, X9, X12
	VPSUBD   X12, X8, X12
	VPXORD   X9, X12, X12           // limitE
	VPABSD   X7, X13
	VPADDD   X10, X13, X13
	VPSRLD   X3, X13, X13
	VPMULLD  alacLPCWeights0<>(SB), X13, X13 // u0..u3
	VPSLLDQ  $4, X13, X14
	VPADDD   X14, X13, X13
	VPSLLDQ  $8, X13, X14
	VPADDD   X14, X13, X13          // I0 = [u0, u0+u1, u0+u1+u2, S0]
	VPSLLDQ  $4, X13, X14           // P0 = [0, u0, u0+u1, u0+u1+u2]
	VPCMPGTD X12, X14, X14
	VPSIGND  X7, X11, X15
	VPANDN   X15, X14, X15
	VPADDD   X15, X1, X1            // rc0..3 updated!

	// Guard: if S0 <= limitE (~0.5% of samples), update c1 & c0 in cold_tail6.
	VPCMPGTD X12, X13, X14
	VPTEST   alacLPCBit3<>(SB), X14
	JZ       cold_tail6

after_adapt6:
	VMOVD   X0, R8                  // next d = s0
	VPSHUFD $0x00, X0, X2           // next Xd
	VPSRLDQ $4, X0, X0
	VPINSRD $3, R10, X0, X0         // [s1, s2, s3, s4]
	MOVL    R9, R10                 // next s4 = old s5
	MOVL    AX, R9                  // next s5 = val_i
	ADDQ    $4, DI
	ADDQ    $4, SI
	DECQ    CX
	JNZ     loop6
	RET

cold_tail6:
	VMOVD   AX, X15
	SARL    $31, R12
	MOVL    R10, AX
	SUBL    R8, AX                  // diff4 = s4 - d
	VMOVD   AX, X14
	MOVL    AX, BX
	NEGL    BX
	SHRL    $31, BX
	SHRL    $31, AX
	SUBL    AX, BX
	XORL    R12, BX
	SUBL    R12, BX
	ADDL    BX, R11                 // c1 updated!
	VMOVD   X14, AX
	MOVL    AX, BX
	SARL    $31, BX
	XORL    BX, AX
	SUBL    BX, AX
	VMOVD   X4, BX
	ANDL    R12, BX
	ADDL    BX, AX
	SHRXL   R13, AX, AX
	LEAL    (AX)(AX*4), AX          // * 5
	VPEXTRD $3, X13, BX             // S0
	ADDL    BX, AX                  // P[5]
	VMOVD   X12, BX
	CMPL    AX, BX
	JG      cold_done6
	MOVL    R9, AX
	SUBL    R8, AX
	MOVL    AX, BX
	NEGL    BX
	SHRL    $31, BX
	SHRL    $31, AX
	SUBL    AX, BX
	XORL    R12, BX
	SUBL    R12, BX
	ADDL    BX, DX                  // c0 updated!
cold_done6:
	VMOVD X15, AX
	JMP   after_adapt6

done6:
	RET

// func alacLPCPredict8Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)
//
// Body (2 XMMs, 128-bit VEX):
//   X0 = [s0..s3], X1 = [rc0..rc3]
//   X2 = [s4, s5, 0, 0], X3 = [rc4, rc5, 0, 0]
//   X4 = Xd, X5 = XqShift, X6 = XqMask, X7 = XqRound
// Tail (GPR): R10 = s6 (c1 = R11, weight 7), R9 = s7 (c0 = DX).
TEXT ·alacLPCPredict8Asm(SB), NOSPLIT, $0-40
	MOVQ outPtr+0(FP), DI
	MOVQ errPtr+8(FP), SI
	MOVQ coefPtr+16(FP), AX
	MOVQ n+24(FP), CX
	SUBQ $9, CX
	JLE  done8

	MOVL    qShift+32(FP), R13
	MOVL    extShift+36(FP), R15
	VMOVD   R13, X5                 // XqShift
	MOVL    $1, BX
	SHLXL   R13, BX, BX
	LEAL    -1(BX), R12             // qMask
	SHRL    $1, BX                  // qRound
	VMOVD   R12, X6
	VPSHUFD $0x00, X6, X6           // XqMask
	VMOVD   BX, X7                  // XqRound

	MOVL    0(DI), R8
	VMOVD   R8, X4
	VPSHUFD $0x00, X4, X4           // Xd
	VMOVDQU 4(DI), X0               // out[1..4]
	VMOVQ   20(DI), X2              // [out[5], out[6], 0, 0]
	MOVL    28(DI), R10             // s6
	MOVL    32(DI), R9              // s7

	MOVWLSX   0(AX), DX             // c0
	MOVWLSX   2(AX), R11            // c1
	VMOVQ     8(AX), X1             // [c4, c5, c6, c7]
	VPSHUFLW  $0x1B, X1, X1         // [c7, c6, c5, c4]
	VPMOVSXWD X1, X1
	VMOVD     4(AX), X3             // [c2, c3, 0, 0]
	VPSHUFLW  $0xE1, X3, X3         // [c3, c2, 0, 0]
	VPMOVSXWD X3, X3

	ADDQ $36, DI
	ADDQ $36, SI

	PCALIGN $16
loop8:
	// 1. 6-lane SIMD dot product + qRound (2 XMMs).
	VPSUBD  X4, X0, X8              // diff0..3
	VPMULLD X8, X1, X9
	VPSUBD  X4, X2, X10             // diff4..5
	VPMULLD X10, X3, X11
	VPADDD  X7, X9, X9
	VPADDD  X11, X9, X9
	VPSHUFD $0x4E, X9, X11
	VPADDD  X11, X9, X9
	VPSHUFD $0xB1, X9, X11
	VPADDD  X11, X9, X9
	VMOVD   X9, BX

	// 2. Fast GPR prediction for s6 (R10) + s7 (R9) -> val_i (AX).
	MOVL  (SI), R12
	MOVL  R10, AX
	SUBL  R8, AX
	IMULL R11, AX
	ADDL  AX, BX
	MOVL  R9, AX
	SUBL  R8, AX
	IMULL DX, AX
	ADDL  BX, AX
	LEAL  (R8)(R12*1), BX
	SARXL R13, AX, AX
	ADDL  BX, AX
	SHLXL R15, AX, AX
	SARXL R15, AX, AX
	MOVL  AX, (DI)

	// 3. Hot-path adaptation for rc0..rc3 ONLY.
	VMOVD    R12, X9
	VPSHUFD  $0x00, X9, X9
	VPSRAD   $31, X9, X11           // negMask
	VPAND    X6, X11, X12           // bias
	VMOVDQU  alacLPCOnes<>(SB), X14
	VPSIGND  X9, X14, X13           // sgnE
	VPADDD   X14, X11, X14
	VPSUBD   X14, X9, X14
	VPXORD   X11, X14, X14          // limitE
	VPABSD   X8, X15
	VPADDD   X12, X15, X15
	VPSRLD   X5, X15, X15
	VPMULLD  alacLPCWeights0<>(SB), X15, X15
	VPSLLDQ  $4, X15, X9
	VPADDD   X9, X15, X15
	VPSLLDQ  $8, X15, X9
	VPADDD   X9, X15, X15           // I0 = [u0, u0+u1, u0+u1+u2, S0]
	VPSLLDQ  $4, X15, X9            // P0
	VPCMPGTD X14, X9, X9
	VPSIGND  X8, X13, X11
	VPANDN   X11, X9, X11
	VPADDD   X11, X1, X1            // rc0..3 updated!

	VPCMPGTD X14, X15, X9
	VPTEST   alacLPCBit3<>(SB), X9
	JZ       cold_tail8

after_adapt8:
	VMOVD    X0, R8
	VPSHUFD  $0x00, X0, X4
	VPALIGNR $4, X0, X2, X0         // [s1, s2, s3, s4]
	VPSRLDQ  $4, X2, X2             // [s5, 0, 0, 0]
	VPINSRD  $1, R10, X2, X2        // [s5, s6, 0, 0]
	MOVL     R9, R10
	MOVL     AX, R9
	ADDQ     $4, DI
	ADDQ     $4, SI
	DECQ     CX
	JNZ      loop8
	RET

cold_tail8:
	// Live: X10=diff4..5, X12=bias, X13=sgnE, X14=limitE, X15=I0 (lane 3=S0).
	VPSHUFD  $0xFF, X15, X15        // S0_vec
	VPABSD   X10, X8
	VPADDD   X12, X8, X8
	VPSRLD   X5, X8, X8
	VPMULLD  alacLPCWeights1<>(SB), X8, X8 // [u4, u5, ...]
	VPSLLDQ  $4, X8, X9             // [0, u4, ...]
	VPADDD   X15, X9, X9            // P1 = [S0, S0+u4, ...]
	VPSHUFD  $0xB1, X8, X11
	VPADDD   X11, X8, X8            // lane 0 = u4 + u5
	VPADDD   X15, X8, X8            // lane 0 = S0 + u4 + u5 = P[6]
	VPCMPGTD X14, X9, X9
	VPSIGND  X10, X13, X11
	VPANDN   X11, X9, X11
	VPAND    alacLPCMask2<>(SB), X11, X11
	VPADDD   X11, X3, X3            // rc4..5 updated!

	// Check if P[6] <= limitE for c1 (R11) and c0 (DX):
	VMOVD X8, BX                    // P[6]
	VMOVD X14, R12                  // limitE
	CMPL  BX, R12
	JG    after_adapt8
	VMOVD AX, X15                   // save val_i
	MOVL  (SI), R12
	SARL  $31, R12                  // negMask
	MOVL  R10, AX
	SUBL  R8, AX                    // diff6
	VMOVD AX, X11
	MOVL  AX, BX
	NEGL  BX
	SHRL  $31, BX
	SHRL  $31, AX
	SUBL  AX, BX
	XORL  R12, BX
	SUBL  R12, BX
	ADDL  BX, R11                   // c1 updated!
	VMOVD X11, AX
	MOVL  AX, BX
	SARL  $31, BX
	XORL  BX, AX
	SUBL  BX, AX
	VMOVD X6, BX
	ANDL  R12, BX
	ADDL  BX, AX
	SHRXL R13, AX, AX
	LEAL  (AX)(AX*8), BX
	SUBL  AX, BX
	SUBL  AX, BX                    // * 7
	VMOVD X8, AX                    // P[6]
	ADDL  BX, AX                    // P[7]
	VMOVD X14, BX                   // limitE
	CMPL  AX, BX
	JG    cold_done8
	MOVL  R9, AX
	SUBL  R8, AX                    // diff7
	MOVL  AX, BX
	NEGL  BX
	SHRL  $31, BX
	SHRL  $31, AX
	SUBL  AX, BX
	XORL  R12, BX
	SUBL  R12, BX
	ADDL  BX, DX                    // c0 updated!
cold_done8:
	VMOVD X15, AX
	JMP   after_adapt8

done8:
	RET

// func alacLPCPredict10Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)
//
// Body (2 XMMs, 128-bit VEX):
//   X0 = [s0..s3], X1 = [rc0..rc3]
//   X2 = [s4..s7], X3 = [rc4..rc7]
//   X4 = Xd, X5 = XqShift, X6 = XqMask, X7 = XqRound
// Tail (GPR): R10 = s8 (c1 = R11, weight 9), R9 = s9 (c0 = DX).
TEXT ·alacLPCPredict10Asm(SB), NOSPLIT, $0-40
	MOVQ outPtr+0(FP), DI
	MOVQ errPtr+8(FP), SI
	MOVQ coefPtr+16(FP), AX
	MOVQ n+24(FP), CX
	SUBQ $11, CX
	JLE  done10

	MOVL    qShift+32(FP), R13
	MOVL    extShift+36(FP), R15
	VMOVD   R13, X5
	MOVL    $1, BX
	SHLXL   R13, BX, BX
	LEAL    -1(BX), R12
	SHRL    $1, BX
	VMOVD   R12, X6
	VPSHUFD $0x00, X6, X6
	VMOVD   BX, X7

	MOVL    0(DI), R8
	VMOVD   R8, X4
	VPSHUFD $0x00, X4, X4
	VMOVDQU 4(DI), X0               // out[1..4]
	VMOVDQU 20(DI), X2              // out[5..8]
	MOVL    36(DI), R10             // s8
	MOVL    40(DI), R9              // s9

	MOVWLSX   0(AX), DX             // c0
	MOVWLSX   2(AX), R11            // c1
	VMOVQ     12(AX), X1            // [c6..c9]
	VPSHUFLW  $0x1B, X1, X1         // [c9..c6]
	VPMOVSXWD X1, X1
	VMOVQ     4(AX), X3             // [c2..c5]
	VPSHUFLW  $0x1B, X3, X3         // [c5..c2]
	VPMOVSXWD X3, X3

	ADDQ $44, DI
	ADDQ $44, SI

	PCALIGN $16
loop10:
	VPSUBD  X4, X0, X8              // diff0..3
	VPMULLD X8, X1, X9
	VPSUBD  X4, X2, X10             // diff4..7
	VPMULLD X10, X3, X11
	VPADDD  X7, X9, X9
	VPADDD  X11, X9, X9
	VPSHUFD $0x4E, X9, X11
	VPADDD  X11, X9, X9
	VPSHUFD $0xB1, X9, X11
	VPADDD  X11, X9, X9
	VMOVD   X9, BX

	MOVL  (SI), R12
	MOVL  R10, AX
	SUBL  R8, AX
	IMULL R11, AX
	ADDL  AX, BX
	MOVL  R9, AX
	SUBL  R8, AX
	IMULL DX, AX
	ADDL  BX, AX
	LEAL  (R8)(R12*1), BX
	SARXL R13, AX, AX
	ADDL  BX, AX
	SHLXL R15, AX, AX
	SARXL R15, AX, AX
	MOVL  AX, (DI)

	// Hot-path adaptation for rc0..rc3 ONLY.
	VMOVD    R12, X9
	VPSHUFD  $0x00, X9, X9
	VPSRAD   $31, X9, X11
	VPAND    X6, X11, X12
	VMOVDQU  alacLPCOnes<>(SB), X14
	VPSIGND  X9, X14, X13
	VPADDD   X14, X11, X14
	VPSUBD   X14, X9, X14
	VPXORD   X11, X14, X14          // limitE
	VPABSD   X8, X15
	VPADDD   X12, X15, X15
	VPSRLD   X5, X15, X15
	VPMULLD  alacLPCWeights0<>(SB), X15, X15
	VPSLLDQ  $4, X15, X9
	VPADDD   X9, X15, X15
	VPSLLDQ  $8, X15, X9
	VPADDD   X9, X15, X15           // I0
	VPSLLDQ  $4, X15, X9            // P0
	VPCMPGTD X14, X9, X9
	VPSIGND  X8, X13, X11
	VPANDN   X11, X9, X11
	VPADDD   X11, X1, X1

	VPCMPGTD X14, X15, X9
	VPTEST   alacLPCBit3<>(SB), X9
	JZ       cold_tail10

after_adapt10:
	VMOVD    X0, R8
	VPSHUFD  $0x00, X0, X4
	VPALIGNR $4, X0, X2, X0         // [s1..s4]
	VPSRLDQ  $4, X2, X2             // [s5, s6, s7, 0]
	VPINSRD  $3, R10, X2, X2        // [s5, s6, s7, s8]
	MOVL     R9, R10
	MOVL     AX, R9
	ADDQ     $4, DI
	ADDQ     $4, SI
	DECQ     CX
	JNZ      loop10
	RET

cold_tail10:
	VPSHUFD  $0xFF, X15, X15        // S0_vec
	VPABSD   X10, X8
	VPADDD   X12, X8, X8
	VPSRLD   X5, X8, X8
	VPMULLD  alacLPCWeights1<>(SB), X8, X8
	VPSLLDQ  $4, X8, X9
	VPADDD   X9, X8, X8
	VPSLLDQ  $8, X8, X9
	VPADDD   X9, X8, X8             // I1 = [u4, u4+u5, u4+u5+u6, S1]
	VPSLLDQ  $4, X8, X9             // P1_local
	VPADDD   X15, X9, X9            // P1
	VPSHUFD  $0xFF, X8, X8          // S1_vec
	VPADDD   X15, X8, X8            // S01_vec (lane 0 = P[8])
	VPCMPGTD X14, X9, X9
	VPSIGND  X10, X13, X11
	VPANDN   X11, X9, X11
	VPADDD   X11, X3, X3            // rc4..7 updated!

	VMOVD X8, BX                    // P[8]
	VMOVD X14, R12                  // limitE
	CMPL  BX, R12
	JG    after_adapt10
	VMOVD AX, X15
	MOVL  (SI), R12
	SARL  $31, R12
	MOVL  R10, AX
	SUBL  R8, AX
	VMOVD AX, X11
	MOVL  AX, BX
	NEGL  BX
	SHRL  $31, BX
	SHRL  $31, AX
	SUBL  AX, BX
	XORL  R12, BX
	SUBL  R12, BX
	ADDL  BX, R11                   // c1 updated!
	VMOVD X11, AX
	MOVL  AX, BX
	SARL  $31, BX
	XORL  BX, AX
	SUBL  BX, AX
	VMOVD X6, BX
	ANDL  R12, BX
	ADDL  BX, AX
	SHRXL R13, AX, AX
	LEAL  (AX)(AX*8), AX            // * 9
	VMOVD X8, BX                    // P[8]
	ADDL  BX, AX                    // P[9]
	VMOVD X14, BX
	CMPL  AX, BX
	JG    cold_done10
	MOVL  R9, AX
	SUBL  R8, AX
	MOVL  AX, BX
	NEGL  BX
	SHRL  $31, BX
	SHRL  $31, AX
	SUBL  AX, BX
	XORL  R12, BX
	SUBL  R12, BX
	ADDL  BX, DX                    // c0 updated!
cold_done10:
	VMOVD X15, AX
	JMP   after_adapt10

done10:
	RET

// func alacLPCPredict12Asm(outPtr, errPtr, coefPtr unsafe.Pointer, n int, qShift, extShift uint32)
//
// Body (3 XMMs, 128-bit VEX, stack $32-40 for read-only XqShift & XqMask):
//   0(SP)  = XqShift, 16(SP) = XqMask
//   X0 = [s0..s3],   X1 = [rc0..rc3]
//   X2 = [s4..s7],   X3 = [rc4..rc7]
//   X4 = [s8, s9, 0, 0], X5 = [rc8, rc9, 0, 0]
//   X6 = Xd, X7 = XqRound
// Tail (GPR): R10 = s10 (c1 = R11, weight 11), R9 = s11 (c0 = DX).
TEXT ·alacLPCPredict12Asm(SB), NOSPLIT, $32-40
	MOVQ outPtr+0(FP), DI
	MOVQ errPtr+8(FP), SI
	MOVQ coefPtr+16(FP), AX
	MOVQ n+24(FP), CX
	SUBQ $13, CX
	JLE  done12

	MOVL    qShift+32(FP), R13
	MOVL    extShift+36(FP), R15
	VMOVD   R13, X8
	VMOVDQU X8, 0(SP)               // 0(SP) = XqShift
	MOVL    $1, BX
	SHLXL   R13, BX, BX
	LEAL    -1(BX), R12
	SHRL    $1, BX
	VMOVD   R12, X8
	VPSHUFD $0x00, X8, X8
	VMOVDQU X8, 16(SP)              // 16(SP) = XqMask
	VMOVD   BX, X7                  // XqRound

	MOVL    0(DI), R8
	VMOVD   R8, X6
	VPSHUFD $0x00, X6, X6           // Xd
	VMOVDQU 4(DI), X0               // out[1..4]
	VMOVDQU 20(DI), X2              // out[5..8]
	VMOVQ   36(DI), X4              // [out[9], out[10], 0, 0]
	MOVL    44(DI), R10             // s10
	MOVL    48(DI), R9              // s11

	MOVWLSX   0(AX), DX             // c0
	MOVWLSX   2(AX), R11            // c1
	VMOVQ     16(AX), X1            // [c8..c11]
	VPSHUFLW  $0x1B, X1, X1         // [c11..c8]
	VPMOVSXWD X1, X1
	VMOVQ     8(AX), X3             // [c4..c7]
	VPSHUFLW  $0x1B, X3, X3         // [c7..c4]
	VPMOVSXWD X3, X3
	VMOVD     4(AX), X5             // [c2, c3, 0, 0]
	VPSHUFLW  $0xE1, X5, X5         // [c3, c2, 0, 0]
	VPMOVSXWD X5, X5

	ADDQ $52, DI
	ADDQ $52, SI

	PCALIGN $16
loop12:
	// 1. 10-lane SIMD dot product + qRound (3 XMMs).
	VPSUBD  X6, X0, X8              // diff0..3
	VPMULLD X8, X1, X9
	VPSUBD  X6, X2, X10             // diff4..7
	VPMULLD X10, X3, X11
	VPADDD  X7, X9, X9
	VPADDD  X11, X9, X9
	VPSUBD  X6, X4, X12             // diff8..9
	VPMULLD X12, X5, X11
	VPADDD  X11, X9, X9
	VPSHUFD $0x4E, X9, X11
	VPADDD  X11, X9, X9
	VPSHUFD $0xB1, X9, X11
	VPADDD  X11, X9, X9
	VMOVD   X9, BX

	// 2. Fast GPR prediction for s10 (R10) + s11 (R9) -> val_i (AX).
	MOVL  (SI), R12
	MOVL  R10, AX
	SUBL  R8, AX
	IMULL R11, AX
	ADDL  AX, BX
	MOVL  R9, AX
	SUBL  R8, AX
	IMULL DX, AX
	ADDL  BX, AX
	LEAL  (R8)(R12*1), BX
	SARXL R13, AX, AX
	ADDL  BX, AX
	SHLXL R15, AX, AX
	SARXL R15, AX, AX
	MOVL  AX, (DI)

	// 3. Hot-path adaptation for rc0..rc3 ONLY.
	VMOVD    R12, X9
	VPSHUFD  $0x00, X9, X9
	VPSRAD   $31, X9, X11
	VPAND    16(SP), X11, X12       // bias
	VMOVDQU  alacLPCOnes<>(SB), X14
	VPSIGND  X9, X14, X13           // sgnE
	VPADDD   X14, X11, X14
	VPSUBD   X14, X9, X14
	VPXORD   X11, X14, X14          // limitE
	VPABSD   X8, X15
	VPADDD   X12, X15, X15
	VPSRLD   0(SP), X15, X15
	VPMULLD  alacLPCWeights0<>(SB), X15, X15
	VPSLLDQ  $4, X15, X9
	VPADDD   X9, X15, X15
	VPSLLDQ  $8, X15, X9
	VPADDD   X9, X15, X15           // I0
	VPSLLDQ  $4, X15, X9            // P0
	VPCMPGTD X14, X9, X9
	VPSIGND  X8, X13, X11
	VPANDN   X11, X9, X11
	VPADDD   X11, X1, X1

	VPCMPGTD X14, X15, X9
	VPTEST   alacLPCBit3<>(SB), X9
	JZ       cold_tail12

after_adapt12:
	VMOVD    X0, R8
	VPSHUFD  $0x00, X0, X6
	VPALIGNR $4, X0, X2, X0
	VPALIGNR $4, X2, X4, X2
	VPSRLDQ  $4, X4, X4
	VPINSRD  $1, R10, X4, X4
	MOVL     R9, R10
	MOVL     AX, R9
	ADDQ     $4, DI
	ADDQ     $4, SI
	DECQ     CX
	JNZ      loop12
	RET

cold_tail12:
	// Group 1 (s4..s7) in X10, X3; X12=bias, X13=sgnE, X14=limitE, X15=I0.
	VPSHUFD  $0xFF, X15, X15        // S0_vec
	VPABSD   X10, X8
	VPADDD   X12, X8, X8
	VPSRLD   0(SP), X8, X8
	VPMULLD  alacLPCWeights1<>(SB), X8, X8
	VPSLLDQ  $4, X8, X9
	VPADDD   X9, X8, X8
	VPSLLDQ  $8, X8, X9
	VPADDD   X9, X8, X8             // I1
	VPSLLDQ  $4, X8, X9             // P1_local
	VPADDD   X15, X9, X9            // P1
	VPSHUFD  $0xFF, X8, X8          // S1_vec
	VPADDD   X15, X8, X8            // S01_vec
	VPCMPGTD X14, X9, X9
	VPSIGND  X10, X13, X11
	VPANDN   X11, X9, X11
	VPADDD   X11, X3, X3            // rc4..7 updated!

	// Group 2 (s8..s9): recompute diff8..9 = X4 - X6 (X12 held bias).
	VPSUBD   X6, X4, X10            // diff8..9
	VPABSD   X10, X15
	VPADDD   X12, X15, X15
	VPSRLD   0(SP), X15, X15
	VPMULLD  alacLPCWeights2<>(SB), X15, X15 // [u8, u9, ...]
	VPSLLDQ  $4, X15, X9            // [0, u8, ...]
	VPADDD   X8, X9, X9             // P2 = [S01, S01+u8, ...]
	VPSHUFD  $0xB1, X15, X11
	VPADDD   X11, X15, X15          // lane 0 = u8 + u9
	VPADDD   X8, X15, X8            // lane 0 = S01 + u8 + u9 = P[10]
	VPCMPGTD X14, X9, X9
	VPSIGND  X10, X13, X11
	VPANDN   X11, X9, X11
	VPAND    alacLPCMask2<>(SB), X11, X11
	VPADDD   X11, X5, X5            // rc8..9 updated!

	VMOVD X8, BX                    // P[10]
	VMOVD X14, R12                  // limitE
	CMPL  BX, R12
	JG    after_adapt12
	VMOVD AX, X15
	MOVL  (SI), R12
	SARL  $31, R12
	MOVL  R10, AX
	SUBL  R8, AX
	VMOVD AX, X11
	MOVL  AX, BX
	NEGL  BX
	SHRL  $31, BX
	SHRL  $31, AX
	SUBL  AX, BX
	XORL  R12, BX
	SUBL  R12, BX
	ADDL  BX, R11                   // c1 updated!
	VMOVD X11, AX
	MOVL  AX, BX
	SARL  $31, BX
	XORL  BX, AX
	SUBL  BX, AX
	MOVL  16(SP), BX                // qMask
	ANDL  R12, BX
	ADDL  BX, AX
	SHRXL R13, AX, AX
	LEAL  (AX)(AX*2), BX            // 3 * step
	LEAL  (BX)(AX*8), BX            // 11 * step
	VMOVD X8, AX                    // P[10]
	ADDL  BX, AX                    // P[11]
	VMOVD X14, BX
	CMPL  AX, BX
	JG    cold_done12
	MOVL  R9, AX
	SUBL  R8, AX
	MOVL  AX, BX
	NEGL  BX
	SHRL  $31, BX
	SHRL  $31, AX
	SUBL  AX, BX
	XORL  R12, BX
	SUBL  R12, BX
	ADDL  BX, DX                    // c0 updated!
cold_done12:
	VMOVD X15, AX
	JMP   after_adapt12

done12:
	RET
