//go:build amd64 && !purego

#include "textflag.h"

// Deinterleave 16 bytes [L0,R0, L1,R1, ..., L7,R7] into [L0..L7, R0..R7].
DATA alacDeintStereoMask<>+0(SB)/8, $0x0e0c0a0806040200
DATA alacDeintStereoMask<>+8(SB)/8, $0x0f0d0b0907050301
GLOBL alacDeintStereoMask<>(SB), RODATA|NOPTR, $16

// func alacFinishMono0AVX2(out0, c0 unsafe.Pointer, n int, extShift uint32)
// Caller guarantees n >= 8 && n%8 == 0.
TEXT ·alacFinishMono0AVX2(SB), NOSPLIT, $0-28
	MOVQ  out0+0(FP), DI
	MOVQ  c0+8(FP), SI
	MOVQ  n+16(FP), CX
	SHRQ  $3, CX
	JZ    done_m0
	MOVL  extShift+24(FP), AX
	VMOVD AX, X0

	PCALIGN $16
loop_m0:
	VMOVDQU (SI), Y1
	VPSLLD  X0, Y1, Y1
	VPSRAD  X0, Y1, Y1
	VMOVDQU Y1, (DI)
	ADDQ    $32, SI
	ADDQ    $32, DI
	DECQ    CX
	JNZ     loop_m0

	VZEROUPPER
done_m0:
	RET

// func alacFinishMonoExtra8AVX2(out0, c0, extraSrc unsafe.Pointer, n int, bitOff, extShift uint32)
// Caller guarantees n >= 8 && n%8 == 0, and extraSrc has n bytes (or n+1 when bitOff != 0).
// Note: when bitOff != 0, we load 8 bytes at 0(DX) and 1(DX) via VMOVQ so we never
// read past extraSrc[n] even on the last 8-sample chunk!
TEXT ·alacFinishMonoExtra8AVX2(SB), NOSPLIT, $0-40
	MOVQ  out0+0(FP), DI
	MOVQ  c0+8(FP), SI
	MOVQ  extraSrc+16(FP), DX
	MOVQ  n+24(FP), CX
	SHRQ  $3, CX
	JZ    done_m8
	MOVL  bitOff+32(FP), AX
	MOVL  extShift+36(FP), R8
	VMOVD R8, X0                    // XextShift
	TESTL AX, AX
	JNZ   unaligned_m8

	PCALIGN $16
loop_m8_aligned:
	VPMOVZXBD (DX), Y2              // 8 bytes -> 8 x uint32
	VMOVDQU   (SI), Y1
	VPSLLD    $8, Y1, Y1
	VPORD     Y2, Y1, Y1
	VPSLLD    X0, Y1, Y1
	VPSRAD    X0, Y1, Y1
	VMOVDQU   Y1, (DI)
	ADDQ      $8, DX
	ADDQ      $32, SI
	ADDQ      $32, DI
	DECQ      CX
	JNZ       loop_m8_aligned

	VZEROUPPER
	RET

unaligned_m8:
	// Prepare bitOff (X3), rShift = 8 - bitOff (X4), maskL (X5), maskR (X6).
	VMOVD      AX, X3               // bitOff
	MOVL       $8, R8
	SUBL       AX, R8               // rShift = 8 - bitOff
	VMOVD      R8, X4
	MOVL       $0xff, R9
	SHLXL      AX, R9, R9           // (0xff << bitOff) & 0xff
	ANDL       $0xff, R9
	VMOVD      R9, X5
	VPBROADCASTB X5, X5             // XmaskL
	MOVL       $0xff, R10
	SHRXL      R8, R10, R10         // 0xff >> rShift
	VMOVD      R10, X6
	VPBROADCASTB X6, X6             // XmaskR

	PCALIGN $16
loop_m8_unaligned:
	VMOVQ     0(DX), X1             // bytes [0..7]
	VMOVQ     1(DX), X2             // bytes [1..8]
	VPSLLW    X3, X1, X1
	VPAND     X5, X1, X1
	VPSRLW    X4, X2, X2
	VPAND     X6, X2, X2
	VPOR      X2, X1, X1            // 8 aligned bytes in low 64b
	VPMOVZXBD X1, Y2                // 8 x uint32
	VMOVDQU   (SI), Y1
	VPSLLD    $8, Y1, Y1
	VPORD     Y2, Y1, Y1
	VPSLLD    X0, Y1, Y1
	VPSRAD    X0, Y1, Y1
	VMOVDQU   Y1, (DI)
	ADDQ      $8, DX
	ADDQ      $32, SI
	ADDQ      $32, DI
	DECQ      CX
	JNZ       loop_m8_unaligned

	VZEROUPPER
done_m8:
	RET

// func alacFinishStereo0AVX2(out0, out1, c0, c1 unsafe.Pointer, n int, mixBits, extShift uint32, mixRes int32)
// Caller guarantees n >= 8 && n%8 == 0.
TEXT ·alacFinishStereo0AVX2(SB), NOSPLIT, $0-52
	MOVQ  out0+0(FP), DI
	MOVQ  out1+8(FP), R8
	MOVQ  c0+16(FP), SI
	MOVQ  c1+24(FP), R9
	MOVQ  n+32(FP), CX
	SHRQ  $3, CX
	JZ    done_s0
	MOVL  extShift+44(FP), AX
	VMOVD AX, X0                    // XextShift
	MOVL  mixRes+48(FP), AX
	TESTL AX, AX
	JZ    loop_s0_nomix

	VMOVD        AX, X1
	VPBROADCASTD X1, Y1             // YmixRes
	MOVL         mixBits+40(FP), AX
	VMOVD        AX, X2             // XmixBits

	PCALIGN $16
loop_s0_mix:
	VMOVDQU (SI), Y3                // c0
	VMOVDQU (R9), Y4                // c1
	VPMULLD Y1, Y4, Y5              // c1 * mixRes
	VPSRAD  X2, Y5, Y5              // >> mixBits
	VPSUBD  Y5, Y3, Y5              // rv = c0 - ((c1 * mixRes) >> mixBits)
	VPADDD  Y4, Y5, Y6              // lv = rv + c1
	VPSLLD  X0, Y6, Y6
	VPSRAD  X0, Y6, Y6
	VPSLLD  X0, Y5, Y5
	VPSRAD  X0, Y5, Y5
	VMOVDQU Y6, (DI)
	VMOVDQU Y5, (R8)
	ADDQ    $32, SI
	ADDQ    $32, R9
	ADDQ    $32, DI
	ADDQ    $32, R8
	DECQ    CX
	JNZ     loop_s0_mix

	VZEROUPPER
	RET

	PCALIGN $16
loop_s0_nomix:
	VMOVDQU (SI), Y3
	VMOVDQU (R9), Y4
	VPSLLD  X0, Y3, Y3
	VPSRAD  X0, Y3, Y3
	VPSLLD  X0, Y4, Y4
	VPSRAD  X0, Y4, Y4
	VMOVDQU Y3, (DI)
	VMOVDQU Y4, (R8)
	ADDQ    $32, SI
	ADDQ    $32, R9
	ADDQ    $32, DI
	ADDQ    $32, R8
	DECQ    CX
	JNZ     loop_s0_nomix

	VZEROUPPER
done_s0:
	RET

// func alacFinishStereoExtra8AVX2(
//     out0, out1, c0, c1, extraSrc unsafe.Pointer,
//     n int,
//     bitOff, mixBits, extShift uint32,
//     mixRes int32,
// )
// Caller guarantees n >= 8 && n%8 == 0, and extraSrc has 2*n bytes (or 2*n+1 when bitOff != 0).
TEXT ·alacFinishStereoExtra8AVX2(SB), NOSPLIT, $0-64
	MOVQ    out0+0(FP), DI
	MOVQ    out1+8(FP), R8
	MOVQ    c0+16(FP), SI
	MOVQ    c1+24(FP), R9
	MOVQ    extraSrc+32(FP), DX
	MOVQ    n+40(FP), CX
	SHRQ    $3, CX
	JZ      done_s8

	MOVL    extShift+56(FP), AX
	VMOVD   AX, X0                  // XextShift
	VMOVDQU alacDeintStereoMask<>(SB), X7 // XdeintMask
	MOVL    bitOff+48(FP), R10
	MOVL    mixRes+60(FP), AX

	TESTL R10, R10
	JNZ   unaligned_s8

	// ==================== ALIGNED (bitOff == 0) ====================
	TESTL AX, AX
	JZ    loop_s8_aligned_nomix

	VMOVD        AX, X1
	VPBROADCASTD X1, Y1             // YmixRes
	MOVL         mixBits+52(FP), AX
	VMOVD        AX, X2             // XmixBits

	PCALIGN $16
loop_s8_aligned_mix:
	VMOVDQU   (DX), X3              // 16 bytes: [L0,R0..L7,R7]
	VPSHUFB   X7, X3, X3            // [L0..L7, R0..R7]
	VPMOVZXBD X3, Y4                // ex0 (8 x uint32)
	VPSRLDQ   $8, X3, X3
	VPMOVZXBD X3, Y5                // ex1 (8 x uint32)
	VMOVDQU   (SI), Y6              // c0
	VMOVDQU   (R9), Y8              // c1
	VPMULLD   Y1, Y8, Y9            // c1 * mixRes
	VPSRAD    X2, Y9, Y9            // >> mixBits
	VPSUBD    Y9, Y6, Y9            // rv
	VPADDD    Y8, Y9, Y6            // lv = rv + c1
	VPSLLD    $8, Y6, Y6
	VPORD     Y4, Y6, Y6
	VPSLLD    X0, Y6, Y6
	VPSRAD    X0, Y6, Y6
	VPSLLD    $8, Y9, Y9
	VPORD     Y5, Y9, Y9
	VPSLLD    X0, Y9, Y9
	VPSRAD    X0, Y9, Y9
	VMOVDQU   Y6, (DI)
	VMOVDQU   Y9, (R8)
	ADDQ      $16, DX
	ADDQ      $32, SI
	ADDQ      $32, R9
	ADDQ      $32, DI
	ADDQ      $32, R8
	DECQ      CX
	JNZ       loop_s8_aligned_mix

	VZEROUPPER
	RET

	PCALIGN $16
loop_s8_aligned_nomix:
	VMOVDQU   (DX), X3
	VPSHUFB   X7, X3, X3
	VPMOVZXBD X3, Y4
	VPSRLDQ   $8, X3, X3
	VPMOVZXBD X3, Y5
	VMOVDQU   (SI), Y6
	VMOVDQU   (R9), Y8
	VPSLLD    $8, Y6, Y6
	VPORD     Y4, Y6, Y6
	VPSLLD    X0, Y6, Y6
	VPSRAD    X0, Y6, Y6
	VPSLLD    $8, Y8, Y8
	VPORD     Y5, Y8, Y8
	VPSLLD    X0, Y8, Y8
	VPSRAD    X0, Y8, Y8
	VMOVDQU   Y6, (DI)
	VMOVDQU   Y8, (R8)
	ADDQ      $16, DX
	ADDQ      $32, SI
	ADDQ      $32, R9
	ADDQ      $32, DI
	ADDQ      $32, R8
	DECQ      CX
	JNZ       loop_s8_aligned_nomix

	VZEROUPPER
	RET

	// ==================== UNALIGNED (bitOff in 1..7) ====================
unaligned_s8:
	VMOVD        R10, X10           // XbitOff
	MOVL         $8, R11
	SUBL         R10, R11           // rShift = 8 - bitOff
	VMOVD        R11, X11           // XrShift
	MOVL         $0xff, R12
	SHLXL        R10, R12, R12
	ANDL         $0xff, R12
	VMOVD        R12, X12
	VPBROADCASTB X12, X12           // XmaskL
	MOVL         $0xff, R13
	SHRXL        R11, R13, R13
	VMOVD        R13, X13
	VPBROADCASTB X13, X13           // XmaskR

	TESTL AX, AX
	JZ    loop_s8_unaligned_nomix

	VMOVD        AX, X1
	VPBROADCASTD X1, Y1             // YmixRes
	MOVL         mixBits+52(FP), AX
	VMOVD        AX, X2             // XmixBits

	PCALIGN $16
loop_s8_unaligned_mix:
	VMOVDQU   0(DX), X3             // B[0..15]
	VMOVDQU   1(DX), X14            // B[1..16]
	VPSLLW    X10, X3, X3
	VPAND     X12, X3, X3
	VPSRLW    X11, X14, X14
	VPAND     X13, X14, X14
	VPOR      X14, X3, X3           // 16 aligned bytes
	VPSHUFB   X7, X3, X3
	VPMOVZXBD X3, Y4                // ex0
	VPSRLDQ   $8, X3, X3
	VPMOVZXBD X3, Y5                // ex1
	VMOVDQU   (SI), Y6              // c0
	VMOVDQU   (R9), Y8              // c1
	VPMULLD   Y1, Y8, Y9
	VPSRAD    X2, Y9, Y9
	VPSUBD    Y9, Y6, Y9            // rv
	VPADDD    Y8, Y9, Y6            // lv
	VPSLLD    $8, Y6, Y6
	VPORD     Y4, Y6, Y6
	VPSLLD    X0, Y6, Y6
	VPSRAD    X0, Y6, Y6
	VPSLLD    $8, Y9, Y9
	VPORD     Y5, Y9, Y9
	VPSLLD    X0, Y9, Y9
	VPSRAD    X0, Y9, Y9
	VMOVDQU   Y6, (DI)
	VMOVDQU   Y9, (R8)
	ADDQ      $16, DX
	ADDQ      $32, SI
	ADDQ      $32, R9
	ADDQ      $32, DI
	ADDQ      $32, R8
	DECQ      CX
	JNZ       loop_s8_unaligned_mix

	VZEROUPPER
	RET

	PCALIGN $16
loop_s8_unaligned_nomix:
	VMOVDQU   0(DX), X3
	VMOVDQU   1(DX), X14
	VPSLLW    X10, X3, X3
	VPAND     X12, X3, X3
	VPSRLW    X11, X14, X14
	VPAND     X13, X14, X14
	VPOR      X14, X3, X3
	VPSHUFB   X7, X3, X3
	VPMOVZXBD X3, Y4
	VPSRLDQ   $8, X3, X3
	VPMOVZXBD X3, Y5
	VMOVDQU   (SI), Y6
	VMOVDQU   (R9), Y8
	VPSLLD    $8, Y6, Y6
	VPORD     Y4, Y6, Y6
	VPSLLD    X0, Y6, Y6
	VPSRAD    X0, Y6, Y6
	VPSLLD    $8, Y8, Y8
	VPORD     Y5, Y8, Y8
	VPSLLD    X0, Y8, Y8
	VPSRAD    X0, Y8, Y8
	VMOVDQU   Y6, (DI)
	VMOVDQU   Y8, (R8)
	ADDQ      $16, DX
	ADDQ      $32, SI
	ADDQ      $32, R9
	ADDQ      $32, DI
	ADDQ      $32, R8
	DECQ      CX
	JNZ       loop_s8_unaligned_nomix

	VZEROUPPER
done_s8:
	RET
