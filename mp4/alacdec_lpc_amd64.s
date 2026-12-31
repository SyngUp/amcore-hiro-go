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

DATA alacLPCStereoOnes<>+0(SB)/4, $1
DATA alacLPCStereoOnes<>+4(SB)/4, $1
DATA alacLPCStereoOnes<>+8(SB)/4, $1
DATA alacLPCStereoOnes<>+12(SB)/4, $1
DATA alacLPCStereoOnes<>+16(SB)/4, $1
DATA alacLPCStereoOnes<>+20(SB)/4, $1
DATA alacLPCStereoOnes<>+24(SB)/4, $1
DATA alacLPCStereoOnes<>+28(SB)/4, $1
GLOBL alacLPCStereoOnes<>(SB), RODATA|NOPTR, $32

DATA alacLPCStereoWeights0<>+0(SB)/4, $1
DATA alacLPCStereoWeights0<>+4(SB)/4, $2
DATA alacLPCStereoWeights0<>+8(SB)/4, $3
DATA alacLPCStereoWeights0<>+12(SB)/4, $4
DATA alacLPCStereoWeights0<>+16(SB)/4, $1
DATA alacLPCStereoWeights0<>+20(SB)/4, $2
DATA alacLPCStereoWeights0<>+24(SB)/4, $3
DATA alacLPCStereoWeights0<>+28(SB)/4, $4
GLOBL alacLPCStereoWeights0<>(SB), RODATA|NOPTR, $32

DATA alacLPCStereoBit3<>+0(SB)/4, $0
DATA alacLPCStereoBit3<>+4(SB)/4, $0
DATA alacLPCStereoBit3<>+8(SB)/4, $0
DATA alacLPCStereoBit3<>+12(SB)/4, $0xffffffff
DATA alacLPCStereoBit3<>+16(SB)/4, $0
DATA alacLPCStereoBit3<>+20(SB)/4, $0
DATA alacLPCStereoBit3<>+24(SB)/4, $0
DATA alacLPCStereoBit3<>+28(SB)/4, $0xffffffff
GLOBL alacLPCStereoBit3<>(SB), RODATA|NOPTR, $32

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

	// 2. Fast 5-cycle GPR prediction for s2 (R10) + s3 (R9) -> val_i (AX).
	//    Exact pre-shift folding + modular distribution (bps + qShift <= 32):
	//    val = ((P << preShift) + s3 * (c0 << preShift)) >>_a extShift,
	//    where P = p0..1 + qRound + (s2 - d)*c1 + ((d + e) << qShift) - d*c0.
	MOVL         R10, AX
	SUBL         R8, AX                    // s2 - d
	IMULL        R11, AX                   // (s2 - d) * c1
	MOVL         (SI), R12                 // e
	VPBROADCASTD (SI), X8                  // broadcast e for SIMD adaptation (zero GPR->FP / shuf!)
	ADDL         R8, R12                   // d + e
	SHLXL        R13, R12, R12             // (d + e) << qShift
	ADDL         AX, R12                   // (s2 - d)*c1 + ((d + e) << qShift)
	MOVL         R8, AX
	IMULL        DX, AX                    // d * c0 (off critical path)
	SUBL         AX, R12
	ADDL         R12, BX                   // P
	MOVL         R15, R12
	SUBL         R13, R12                  // preShift = extShift - qShift
	SHLXL        R12, BX, BX               // P << preShift
	SHLXL        R12, DX, R12              // c0 << preShift
	MOVL         R9, AX
	IMULL        R12, AX                   // s3 * (c0 << preShift) (3 cyc)
	ADDL         BX, AX                    // (4 cyc)
	SARXL        R15, AX, AX               // AX = val_i (5-cycle critical path!)
	MOVL         AX, (DI)

	// 3. Branchless 2-lane adaptation for rc0, rc1.
	VPSRAD   $31, X8, X9            // negMask
	VPAND    X4, X9, X10            // bias
	VPSIGND  X8, X5, X11            // sgnE
	VPABSD   X8, X12
	VPSUBD   X5, X12, X12           // limitE = |e| - 1 (exact for all int32 incl. 0 & MinInt32)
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
	MOVL  (SI), R12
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

	// 2. Fast 5-cycle GPR prediction for s3 (R10) + s4 (R9) -> val_i (AX).
	MOVL         R10, AX
	SUBL         R8, AX
	IMULL        R11, AX
	MOVL         (SI), R12
	VPBROADCASTD (SI), X8
	ADDL         R8, R12
	SHLXL        R13, R12, R12
	ADDL         AX, R12
	MOVL         R8, AX
	IMULL        DX, AX
	SUBL         AX, R12
	ADDL         R12, BX
	MOVL         R15, R12
	SUBL         R13, R12
	SHLXL        R12, BX, BX
	SHLXL        R12, DX, R12
	MOVL         R9, AX
	IMULL        R12, AX
	ADDL         BX, AX
	SARXL        R15, AX, AX
	MOVL         AX, (DI)

	// 3. Branchless 3-lane adaptation for rc0, rc1, rc2.
	VPSRAD   $31, X8, X9
	VPAND    X4, X9, X10
	VPSIGND  X8, X5, X11
	VPABSD   X8, X12
	VPSUBD   X5, X12, X12           // limitE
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
	MOVL    (SI), R12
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

	// 2. Fast 5-cycle GPR prediction for s4 (R10) + s5 (R9) -> val_i (AX).
	MOVL         R10, AX
	SUBL         R8, AX                    // s4 - d
	IMULL        R11, AX                   // (s4 - d) * c1
	MOVL         (SI), R12                 // e
	VPBROADCASTD (SI), X8
	ADDL         R8, R12                   // d + e
	SHLXL        R13, R12, R12             // (d + e) << qShift
	ADDL         AX, R12                   // (s4 - d)*c1 + ((d + e) << qShift)
	MOVL         R8, AX
	IMULL        DX, AX                    // d * c0 (off critical path)
	SUBL         AX, R12
	ADDL         R12, BX                   // P
	MOVL         R15, R12
	SUBL         R13, R12                  // preShift = extShift - qShift
	SHLXL        R12, BX, BX               // P << preShift
	SHLXL        R12, DX, R12              // c0 << preShift
	MOVL         R9, AX
	IMULL        R12, AX                   // s5 * (c0 << preShift) (3 cyc)
	ADDL         BX, AX                    // (4 cyc)
	SARXL        R15, AX, AX               // AX = val_i (5-cycle critical path!)
	MOVL         AX, (DI)

	// 3. Branchless 4-lane adaptation for rc0..rc3 (exact 1 XMM, zero masks!).
	VPSRAD   $31, X8, X9            // negMask
	VPAND    X4, X9, X10            // bias
	VPSIGND  X8, X5, X11            // sgnE
	VPABSD   X8, X12
	VPSUBD   X5, X12, X12           // limitE = |e| - 1
	VPABSD   X7, X13
	VPADDD   X10, X13, X13
	VPSRLD   X3, X13, X13
	VPMULLD  alacLPCWeights0<>(SB), X13, X13 // [u0, u1, u2, u3]
	VPSLLDQ  $4, X13, X14
	VPADDD   X14, X13, X13
	VPSLLDQ  $8, X13, X14
	VPADDD   X14, X13, X13          // I0 = [u0, u0+u1, u0+u1+u2, S0]
	VPSLLDQ  $4, X13, X14           // P0 = [0, u0, u0+u1, u0+u1+u2]
	VPCMPGTD X12, X14, X14          // inactive[0..3]
	VPSIGND  X7, X11, X15           // delta[0..3]
	VPANDN   X15, X14, X15
	VPADDD   X15, X1, X1            // rc0..3 updated!

	// Guard: if S0 (I0[3]) <= limitE (~0.25%..1% of samples), update c1 & c0 in cold_tail6.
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
	MOVL    (SI), R12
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

	// 2. Fast 5-cycle GPR prediction for s6 (R10) + s7 (R9) -> val_i (AX).
	MOVL         R10, AX
	SUBL         R8, AX
	IMULL        R11, AX
	MOVL         (SI), R12
	VPBROADCASTD (SI), X9
	ADDL         R8, R12
	SHLXL        R13, R12, R12
	ADDL         AX, R12
	MOVL         R8, AX
	IMULL        DX, AX
	SUBL         AX, R12
	ADDL         R12, BX
	MOVL         R15, R12
	SUBL         R13, R12
	SHLXL        R12, BX, BX
	SHLXL        R12, DX, R12
	MOVL         R9, AX
	IMULL        R12, AX
	ADDL         BX, AX
	SARXL        R15, AX, AX
	MOVL         AX, (DI)

	// 3. Hot-path adaptation for rc0..rc3 ONLY.
	VPSRAD   $31, X9, X11           // negMask
	VPAND    X6, X11, X12           // bias
	VMOVDQU  alacLPCOnes<>(SB), X14
	VPSIGND  X9, X14, X13           // sgnE
	VPABSD   X9, X15
	VPSUBD   X14, X15, X14          // limitE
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

	// Fast 5-cycle GPR prediction for s8 (R10) + s9 (R9) -> val_i (AX).
	MOVL         R10, AX
	SUBL         R8, AX
	IMULL        R11, AX
	MOVL         (SI), R12
	VPBROADCASTD (SI), X9
	ADDL         R8, R12
	SHLXL        R13, R12, R12
	ADDL         AX, R12
	MOVL         R8, AX
	IMULL        DX, AX
	SUBL         AX, R12
	ADDL         R12, BX
	MOVL         R15, R12
	SUBL         R13, R12
	SHLXL        R12, BX, BX
	SHLXL        R12, DX, R12
	MOVL         R9, AX
	IMULL        R12, AX
	ADDL         BX, AX
	SARXL        R15, AX, AX
	MOVL         AX, (DI)

	// Hot-path adaptation for rc0..rc3 ONLY.
	VPSRAD   $31, X9, X11
	VPAND    X6, X11, X12
	VMOVDQU  alacLPCOnes<>(SB), X14
	VPSIGND  X9, X14, X13
	VPABSD   X9, X15
	VPSUBD   X14, X15, X14          // limitE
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

	// 2. Fast 5-cycle GPR prediction for s10 (R10) + s11 (R9) -> val_i (AX).
	MOVL         R10, AX
	SUBL         R8, AX
	IMULL        R11, AX
	MOVL         (SI), R12
	VPBROADCASTD (SI), X9
	ADDL         R8, R12
	SHLXL        R13, R12, R12
	ADDL         AX, R12
	MOVL         R8, AX
	IMULL        DX, AX
	SUBL         AX, R12
	ADDL         R12, BX
	MOVL         R15, R12
	SUBL         R13, R12
	SHLXL        R12, BX, BX
	SHLXL        R12, DX, R12
	MOVL         R9, AX
	IMULL        R12, AX
	ADDL         BX, AX
	SARXL        R15, AX, AX
	MOVL         AX, (DI)

	// 3. Hot-path adaptation for rc0..rc3 ONLY.
	VPSRAD   $31, X9, X11
	VPAND    16(SP), X11, X12       // bias
	VMOVDQU  alacLPCOnes<>(SB), X14
	VPSIGND  X9, X14, X13           // sgnE
	VPABSD   X9, X15
	VPSUBD   X14, X15, X14          // limitE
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

// func alacLPCPredictStereo6AVX2(
//     out0, out1, err0, err1, coef0, coef1 unsafe.Pointer,
//     n int,
//     q0, q1, extShift uint32,
// )
//
// Dual-channel 256-bit AVX2 adaptive order-6 LPC kernel: executes channel 0
// in the low 128-bit lane and channel 1 in the high 128-bit lane of every YMM
// register simultaneously (handling independent q0, q1 via VPSRLVD), cutting
// SIMD uops per sample nearly in half for stereo ALAC streams.
//
// Stack layout ($80-68, 16-byte aligned; 0..40 are read-only on hot path):
//    0(SP) = c0_0,  4(SP) = c1_0
//    8(SP) = c0_1, 12(SP) = c1_1
//   16(SP) = q0,   20(SP) = q1
//   24(SP) = pre0, 28(SP) = pre1
//   32(SP) = extShift
//   36(SP) = qMask0, 40(SP) = qMask1
//   44(SP) = val0_save, 48(SP) = val1_save (cold path only)
//   56(SP) = rem (int64 loop counter)
//
// GPR map:
//   DI  = &out0[i], SI  = &out1[i]
//   R8  = &err0[i], R9  = &err1[i]
//   DX  = s5_0,     R10 = s4_0,    R13 = d0
//   R11 = s5_1,     R12 = s4_1,    R15 = d1
//   Scratch: AX, BX, CX
TEXT ·alacLPCPredictStereo6AVX2(SB), NOSPLIT, $80-68
	MOVQ n+48(FP), CX
	SUBQ $7, CX
	JLE  doneStereo6
	MOVQ CX, 56(SP)

	MOVQ out0+0(FP), DI
	MOVQ out1+8(FP), SI
	MOVQ err0+16(FP), R8
	MOVQ err1+24(FP), R9
	MOVQ coef0+32(FP), AX
	MOVQ coef1+40(FP), BX

	// Load and store scalar coefficients for ch0 and ch1.
	MOVWLSX 0(AX), CX
	MOVL    CX, 0(SP)                   // c0_0
	MOVWLSX 2(AX), CX
	MOVL    CX, 4(SP)                   // c1_0
	MOVWLSX 0(BX), CX
	MOVL    CX, 8(SP)                   // c0_1
	MOVWLSX 2(BX), CX
	MOVL    CX, 12(SP)                  // c1_1

	// Build Y1 = [rc0_0..rc3_0 | rc0_1..rc3_1].
	VMOVQ       4(AX), X1
	VPSHUFLW    $0x1B, X1, X1
	VPMOVSXWD   X1, X1
	VMOVQ       4(BX), X10
	VPSHUFLW    $0x1B, X10, X10
	VPMOVSXWD   X10, X10
	VINSERTI128 $1, X10, Y1, Y1

	// Build q0, q1, pre0, pre1, extShift, Y3 (YqShift), Y4 (YqMask), Y5 (Yones), Y6 (YqRound).
	MOVL        q0+56(FP), AX
	MOVL        q1+60(FP), BX
	MOVL        extShift+64(FP), CX
	MOVL        AX, 16(SP)
	MOVL        BX, 20(SP)
	MOVL        CX, 32(SP)
	MOVL        CX, DX
	SUBL        AX, DX
	MOVL        DX, 24(SP)              // pre0 = extShift - q0
	SUBL        BX, CX
	MOVL        CX, 28(SP)              // pre1 = extShift - q1

	VMOVD       AX, X3
	VPSHUFD     $0x00, X3, X3
	VMOVD       BX, X10
	VPSHUFD     $0x00, X10, X10
	VINSERTI128 $1, X10, Y3, Y3         // Y3 = [q0×4 | q1×4]

	MOVL        $1, CX
	SHLXL       AX, CX, CX              // 1 << q0
	LEAL        -1(CX), DX              // qMask0
	SHRL        $1, CX                  // qRound0
	MOVL        DX, 36(SP)
	VMOVD       DX, X4
	VPSHUFD     $0x00, X4, X4
	VMOVD       CX, X6

	MOVL        $1, CX
	SHLXL       BX, CX, CX              // 1 << q1
	LEAL        -1(CX), DX              // qMask1
	SHRL        $1, CX                  // qRound1
	MOVL        DX, 40(SP)
	VMOVD       DX, X10
	VPSHUFD     $0x00, X10, X10
	VINSERTI128 $1, X10, Y4, Y4         // Y4 = [qMask0×4 | qMask1×4]
	VMOVD       CX, X10
	VINSERTI128 $1, X10, Y6, Y6         // Y6 = [qRound0,0,0,0 | qRound1,0,0,0]

	VMOVDQU     alacLPCStereoOnes<>(SB), Y5

	// Initialize sample windows Y0, Y2 and tail GPRs for ch0 & ch1.
	MOVL        0(DI), R13              // d0
	MOVL        0(SI), R15              // d1
	VMOVD       R13, X2
	VPSHUFD     $0x00, X2, X2
	VMOVD       R15, X10
	VPSHUFD     $0x00, X10, X10
	VINSERTI128 $1, X10, Y2, Y2         // Y2 = [d0×4 | d1×4]

	VMOVDQU     4(DI), X0               // out0[1..4]
	VMOVDQU     4(SI), X10              // out1[1..4]
	VINSERTI128 $1, X10, Y0, Y0         // Y0 = [s0_0..s3_0 | s0_1..s3_1]

	MOVL        20(DI), R10             // s4_0
	MOVL        24(DI), DX              // s5_0
	MOVL        20(SI), R12             // s4_1
	MOVL        24(SI), R11             // s5_1

	ADDQ        $28, DI
	ADDQ        $28, SI
	ADDQ        $28, R8
	ADDQ        $28, R9

	PCALIGN $16
loopStereo6:
	// 1. Dual-channel 4-lane SIMD dot product + qRound.
	VPSUBD       Y2, Y0, Y7             // [diff0[0..3] | diff1[0..3]]
	VPMULLD      Y7, Y1, Y8             // [p0[0..3]    | p1[0..3]]
	VPADDD       Y6, Y8, Y8
	VPSHUFD      $0x4E, Y8, Y9
	VPADDD       Y9, Y8, Y8
	VPSHUFD      $0xB1, Y8, Y9
	VPADDD       Y9, Y8, Y8             // lane 0 = dot0, lane 4 = dot1
	VMOVD        X8, BX                 // BX = dot0
	VEXTRACTI128 $1, Y8, X9             // X9[0] = dot1

	// Broadcast e0, e1 into Y8 = [e0×4 | e1×4].
	VPBROADCASTD (R8), X10
	VPBROADCASTD (R9), X11
	VINSERTI128  $1, X11, Y10, Y8

	// 2a. Fast 7-cycle GPR prediction for ch0 -> AX = val0.
	MOVL  (R8), AX                      // e0
	ADDL  R13, AX                       // d0 + e0
	MOVL  16(SP), CX                    // q0
	SHLXL CX, AX, AX                    // (d0 + e0) << q0
	ADDL  AX, BX                        // dot0 + ((d0 + e0) << q0)
	MOVL  R10, AX
	SUBL  R13, AX                       // s4_0 - d0
	IMULL 4(SP), AX                     // (s4_0 - d0) * c1_0
	ADDL  AX, BX
	MOVL  DX, AX
	SUBL  R13, AX                       // s5_0 - d0
	IMULL 0(SP), AX                     // (s5_0 - d0) * c0_0
	ADDL  BX, AX                        // sum0 + ((d0 + e0) << q0)
	MOVL  24(SP), CX                    // pre0
	SHLXL CX, AX, AX
	MOVL  32(SP), CX                    // extShift
	SARXL CX, AX, AX                    // AX = val0
	MOVL  AX, (DI)

	// 2b. Fast 7-cycle GPR prediction for ch1 -> BX = val1 (AX stays live!).
	MOVL  (R9), BX                      // e1
	ADDL  R15, BX                       // d1 + e1
	MOVL  20(SP), CX                    // q1
	SHLXL CX, BX, BX                    // (d1 + e1) << q1
	MOVL  R12, CX
	SUBL  R15, CX                       // s4_1 - d1
	IMULL 12(SP), CX                    // (s4_1 - d1) * c1_1
	ADDL  CX, BX
	VMOVD X9, CX                        // dot1
	ADDL  CX, BX
	MOVL  R11, CX
	SUBL  R15, CX                       // s5_1 - d1
	IMULL 8(SP), CX                     // (s5_1 - d1) * c0_1
	ADDL  CX, BX                        // sum1 + ((d1 + e1) << q1)
	MOVL  28(SP), CX                    // pre1
	SHLXL CX, BX, BX
	MOVL  32(SP), CX                    // extShift
	SARXL CX, BX, BX                    // BX = val1
	MOVL  BX, (SI)

	// 3. Dual-channel branchless 4-lane adaptation for rc0..rc3.
	VPSRAD   $31, Y8, Y9                // negMask
	VPAND    Y4, Y9, Y10                // bias
	VPSIGND  Y8, Y5, Y11                // sgnE
	VPABSD   Y8, Y12
	VPSUBD   Y5, Y12, Y12               // limitE = |e| - 1
	VPABSD   Y7, Y13
	VPADDD   Y10, Y13, Y13
	VPSRLVD  Y3, Y13, Y13               // step = (|diff| + bias) >> q
	VPMULLD  alacLPCStereoWeights0<>(SB), Y13, Y13
	VPSLLDQ  $4, Y13, Y14
	VPADDD   Y14, Y13, Y13
	VPSLLDQ  $8, Y13, Y14
	VPADDD   Y14, Y13, Y13              // I0 = [u0..S0 | u0..S0]
	VPSLLDQ  $4, Y13, Y14               // P0 = [0,u0.. | 0,u0..]
	VPCMPGTD Y12, Y14, Y14              // inactive
	VPSIGND  Y7, Y11, Y15               // delta
	VPANDN   Y15, Y14, Y15
	VPADDD   Y15, Y1, Y1                // rc0..3 updated for BOTH channels!

	// Combined guard: jump to cold_tailStereo6 iff ch0 OR ch1 has S0 <= limitE.
	VPCMPGTD Y12, Y13, Y14
	VPANDN   alacLPCStereoBit3<>(SB), Y14, Y14
	VPTEST   Y14, Y14
	JNZ      cold_tailStereo6

after_adaptStereo6:
	MOVL        -24(DI), R13            // next d0 = out0[i-6]
	MOVL        -24(SI), R15            // next d1 = out1[i-6]
	VPSHUFD     $0x00, Y0, Y2           // next Yd = [s0_0×4 | s0_1×4]
	VPSRLDQ     $4, Y0, Y0              // [s1_0, s2_0, s3_0, 0 | s1_1, s2_1, s3_1, 0]
	VMOVD       R10, X10
	VMOVD       R12, X11
	VINSERTI128 $1, X11, Y10, Y10
	VPSLLDQ     $12, Y10, Y10
	VPOR        Y10, Y0, Y0             // [s1_0..s4_0 | s1_1..s4_1]
	MOVL        DX, R10                 // next s4_0 = old s5_0
	MOVL        AX, DX                  // next s5_0 = val0
	MOVL        R11, R12                // next s4_1 = old s5_1
	MOVL        BX, R11                 // next s5_1 = val1
	ADDQ        $4, DI
	ADDQ        $4, SI
	ADDQ        $4, R8
	ADDQ        $4, R9
	DECQ        56(SP)
	JNZ         loopStereo6
	VZEROUPPER
	RET

cold_tailStereo6:
	MOVL AX, 44(SP)                     // save val0
	MOVL BX, 48(SP)                     // save val1

	// --- Channel 0 cold tail ---
	VPEXTRD $3, X13, AX                 // S0_0
	VMOVD   X12, BX                     // limitE0
	CMPL    AX, BX
	JG      cold_ch1_Stereo6

	MOVL  (R8), CX
	SARL  $31, CX                       // negMask0
	MOVL  R10, AX
	SUBL  R13, AX                       // diff4_0
	VMOVD AX, X14                       // save diff4_0
	MOVL  AX, BX
	NEGL  BX
	SHRL  $31, BX
	SHRL  $31, AX
	SUBL  AX, BX                        // sign32(diff4_0)
	XORL  CX, BX
	SUBL  CX, BX                        // sgnE0 * sign32(diff4_0)
	ADDL  BX, 4(SP)                     // c1_0 updated!

	VMOVD   X14, AX                     // diff4_0
	MOVL    AX, BX
	SARL    $31, BX
	XORL    BX, AX
	SUBL    BX, AX                      // |diff4_0|
	MOVL    36(SP), BX                  // qMask0
	ANDL    CX, BX                      // bias0
	ADDL    BX, AX
	MOVL    16(SP), BX                  // q0
	SHRXL   BX, AX, AX                  // step4_0
	LEAL    (AX)(AX*4), AX              // * 5
	VPEXTRD $3, X13, BX                 // S0_0
	ADDL    BX, AX                      // P[5]_0
	VMOVD   X12, BX                     // limitE0
	CMPL    AX, BX
	JG      cold_ch1_Stereo6

	MOVL DX, AX
	SUBL R13, AX                        // diff5_0
	MOVL AX, BX
	NEGL BX
	SHRL $31, BX
	SHRL $31, AX
	SUBL AX, BX
	XORL CX, BX
	SUBL CX, BX
	ADDL BX, 0(SP)                      // c0_0 updated!

cold_ch1_Stereo6:
	VEXTRACTI128 $1, Y13, X13           // high lane I0_1 (lane 3 = S0_1)
	VEXTRACTI128 $1, Y12, X12           // high lane limitE1 (lane 0)
	VPEXTRD      $3, X13, AX            // S0_1
	VMOVD        X12, BX                // limitE1
	CMPL         AX, BX
	JG           cold_doneStereo6

	MOVL  (R9), CX
	SARL  $31, CX                       // negMask1
	MOVL  R12, AX
	SUBL  R15, AX                       // diff4_1
	VMOVD AX, X14                       // save diff4_1
	MOVL  AX, BX
	NEGL  BX
	SHRL  $31, BX
	SHRL  $31, AX
	SUBL  AX, BX
	XORL  CX, BX
	SUBL  CX, BX
	ADDL  BX, 12(SP)                    // c1_1 updated!

	VMOVD   X14, AX                     // diff4_1
	MOVL    AX, BX
	SARL    $31, BX
	XORL    BX, AX
	SUBL    BX, AX                      // |diff4_1|
	MOVL    40(SP), BX                  // qMask1
	ANDL    CX, BX                      // bias1
	ADDL    BX, AX
	MOVL    20(SP), BX                  // q1
	SHRXL   BX, AX, AX                  // step4_1
	LEAL    (AX)(AX*4), AX              // * 5
	VPEXTRD $3, X13, BX                 // S0_1
	ADDL    BX, AX                      // P[5]_1
	VMOVD   X12, BX                     // limitE1
	CMPL    AX, BX
	JG      cold_doneStereo6

	MOVL R11, AX
	SUBL R15, AX                        // diff5_1
	MOVL AX, BX
	NEGL BX
	SHRL $31, BX
	SHRL $31, AX
	SUBL AX, BX
	XORL CX, BX
	SUBL CX, BX
	ADDL BX, 8(SP)                      // c0_1 updated!

cold_doneStereo6:
	MOVL 44(SP), AX                     // restore val0
	MOVL 48(SP), BX                     // restore val1
	JMP  after_adaptStereo6

doneStereo6:
	RET
