//go:build arm64 && !purego

#include "textflag.h"

// ARMv8.0-A NEON fused 24-bit extraBits deinterleave + stereo decorrelation + sign-extend.
// Never clobbers R18 (platform), R28 (g), R29 (FP), or R30 (LR).

// func alacFinishMono0NEON(out0, c0 unsafe.Pointer, n int, extShift uint32)
// Caller guarantees n >= 8 && n%8 == 0.
TEXT ·alacFinishMono0NEON(SB), NOSPLIT, $0-28
	MOVD  out0+0(FP), R0
	MOVD  c0+8(FP), R1
	MOVD  n+16(FP), R2
	MOVWU extShift+24(FP), R3
	LSR   $3, R2, R2
	CBZ   R2, done_m0

	VDUP R3, V0.S4                  // +extShift
	NEGW R3, R4
	VDUP R4, V1.S4                  // -extShift

	PCALIGN $16
loop_m0:
	VLD1.P 32(R1), [V2.S4, V3.S4]
	VSSHL  V0.S4, V2.S4, V2.S4
	VSSHL  V0.S4, V3.S4, V3.S4
	VSSHL  V1.S4, V2.S4, V2.S4
	VSSHL  V1.S4, V3.S4, V3.S4
	VST1.P [V2.S4, V3.S4], 32(R0)
	SUBS   $1, R2, R2
	BNE    loop_m0

done_m0:
	RET

// func alacFinishMonoExtra8NEON(out0, c0, extraSrc unsafe.Pointer, n int, bitOff, extShift uint32)
// Caller guarantees n >= 8 && n%8 == 0, and extraSrc has n bytes (or n+1 when bitOff != 0).
TEXT ·alacFinishMonoExtra8NEON(SB), NOSPLIT, $0-40
	MOVD  out0+0(FP), R0
	MOVD  c0+8(FP), R1
	MOVD  extraSrc+16(FP), R2
	MOVD  n+24(FP), R3
	MOVWU bitOff+32(FP), R4
	MOVWU extShift+36(FP), R5
	LSR   $3, R3, R3
	CBZ   R3, done_m8

	VDUP R5, V0.S4                  // +extShift
	NEGW R5, R6
	VDUP R6, V1.S4                  // -extShift
	CBNZ R4, unaligned_m8

	PCALIGN $16
loop_m8_aligned:
	VLD1.P  8(R2), [V4.B8]          // 8 bytes
	VUSHLL  $0, V4.B8, V4.H8
	VUSHLL  $0, V4.H4, V6.S4
	VUSHLL2 $0, V4.H8, V7.S4
	VLD1.P  32(R1), [V2.S4, V3.S4]
	VSHL    $8, V2.S4, V2.S4
	VSHL    $8, V3.S4, V3.S4
	VORR    V6.B16, V2.B16, V2.B16
	VORR    V7.B16, V3.B16, V3.B16
	VSSHL   V0.S4, V2.S4, V2.S4
	VSSHL   V0.S4, V3.S4, V3.S4
	VSSHL   V1.S4, V2.S4, V2.S4
	VSSHL   V1.S4, V3.S4, V3.S4
	VST1.P  [V2.S4, V3.S4], 32(R0)
	SUBS    $1, R3, R3
	BNE     loop_m8_aligned
	RET

unaligned_m8:
	VDUP R4, V8.B16                 // +bitOff
	MOVW $8, R6
	SUBW R4, R6, R6
	NEGW R6, R6
	VDUP R6, V9.B16                 // -(8 - bitOff)

	PCALIGN $16
loop_m8_unaligned:
	VLD1    (R2), [V4.B8]           // B[0..7]
	ADD     $1, R2, R7
	VLD1    (R7), [V5.B8]           // B[1..8]
	ADD     $8, R2, R2
	VUSHL   V8.B8, V4.B8, V4.B8
	VUSHL   V9.B8, V5.B8, V5.B8
	VORR    V5.B8, V4.B8, V4.B8
	VUSHLL  $0, V4.B8, V4.H8
	VUSHLL  $0, V4.H4, V6.S4
	VUSHLL2 $0, V4.H8, V7.S4
	VLD1.P  32(R1), [V2.S4, V3.S4]
	VSHL    $8, V2.S4, V2.S4
	VSHL    $8, V3.S4, V3.S4
	VORR    V6.B16, V2.B16, V2.B16
	VORR    V7.B16, V3.B16, V3.B16
	VSSHL   V0.S4, V2.S4, V2.S4
	VSSHL   V0.S4, V3.S4, V3.S4
	VSSHL   V1.S4, V2.S4, V2.S4
	VSSHL   V1.S4, V3.S4, V3.S4
	VST1.P  [V2.S4, V3.S4], 32(R0)
	SUBS    $1, R3, R3
	BNE     loop_m8_unaligned

done_m8:
	RET

// func alacFinishStereo0NEON(out0, out1, c0, c1 unsafe.Pointer, n int, mixBits, extShift uint32, mixRes int32)
// Caller guarantees n >= 8 && n%8 == 0.
TEXT ·alacFinishStereo0NEON(SB), NOSPLIT, $0-52
	MOVD  out0+0(FP), R0
	MOVD  out1+8(FP), R1
	MOVD  c0+16(FP), R2
	MOVD  c1+24(FP), R3
	MOVD  n+32(FP), R4
	MOVWU mixBits+40(FP), R5
	MOVWU extShift+44(FP), R6
	MOVW  mixRes+48(FP), R7
	LSR   $3, R4, R4
	CBZ   R4, done_s0

	VDUP R6, V0.S4                  // +extShift
	NEGW R6, R8
	VDUP R8, V1.S4                  // -extShift
	CBZW R7, loop_s0_nomix

	VDUP R7, V2.S4                  // mixRes
	NEGW R5, R8
	VDUP R8, V3.S4                  // -mixBits

	PCALIGN $16
loop_s0_mix:
	VLD1.P 32(R2), [V4.S4, V5.S4]   // c0[0..7]
	VLD1.P 32(R3), [V6.S4, V7.S4]   // c1[0..7]
	VMUL   V2.S4, V6.S4, V8.S4
	VMUL   V2.S4, V7.S4, V9.S4
	VSSHL  V3.S4, V8.S4, V8.S4      // (c1 * mixRes) >>_a mixBits
	VSSHL  V3.S4, V9.S4, V9.S4
	VSUB   V8.S4, V4.S4, V8.S4      // rv0
	VSUB   V9.S4, V5.S4, V9.S4      // rv1
	VADD   V6.S4, V8.S4, V4.S4      // lv0 = rv0 + c1
	VADD   V7.S4, V9.S4, V5.S4      // lv1 = rv1 + c1
	VSSHL  V0.S4, V4.S4, V4.S4
	VSSHL  V0.S4, V5.S4, V5.S4
	VSSHL  V1.S4, V4.S4, V4.S4
	VSSHL  V1.S4, V5.S4, V5.S4
	VSSHL  V0.S4, V8.S4, V8.S4
	VSSHL  V0.S4, V9.S4, V9.S4
	VSSHL  V1.S4, V8.S4, V8.S4
	VSSHL  V1.S4, V9.S4, V9.S4
	VST1.P [V4.S4, V5.S4], 32(R0)
	VST1.P [V8.S4, V9.S4], 32(R1)
	SUBS   $1, R4, R4
	BNE    loop_s0_mix
	RET

	PCALIGN $16
loop_s0_nomix:
	VLD1.P 32(R2), [V4.S4, V5.S4]
	VLD1.P 32(R3), [V6.S4, V7.S4]
	VSSHL  V0.S4, V4.S4, V4.S4
	VSSHL  V0.S4, V5.S4, V5.S4
	VSSHL  V1.S4, V4.S4, V4.S4
	VSSHL  V1.S4, V5.S4, V5.S4
	VSSHL  V0.S4, V6.S4, V6.S4
	VSSHL  V0.S4, V7.S4, V7.S4
	VSSHL  V1.S4, V6.S4, V6.S4
	VSSHL  V1.S4, V7.S4, V7.S4
	VST1.P [V4.S4, V5.S4], 32(R0)
	VST1.P [V6.S4, V7.S4], 32(R1)
	SUBS   $1, R4, R4
	BNE    loop_s0_nomix

done_s0:
	RET

// func alacFinishStereoExtra8NEON(
//     out0, out1, c0, c1, extraSrc unsafe.Pointer,
//     n int,
//     bitOff, mixBits, extShift uint32,
//     mixRes int32,
// )
// Caller guarantees n >= 8 && n%8 == 0, and extraSrc has 2*n bytes (or 2*n+1 when bitOff != 0).
TEXT ·alacFinishStereoExtra8NEON(SB), NOSPLIT, $0-64
	MOVD  out0+0(FP), R0
	MOVD  out1+8(FP), R1
	MOVD  c0+16(FP), R2
	MOVD  c1+24(FP), R3
	MOVD  extraSrc+32(FP), R4
	MOVD  n+40(FP), R5
	MOVWU bitOff+48(FP), R6
	MOVWU mixBits+52(FP), R7
	MOVWU extShift+56(FP), R8
	MOVW  mixRes+60(FP), R9
	LSR   $3, R5, R5
	CBZ   R5, done_s8

	VDUP R8, V0.S4                  // +extShift
	NEGW R8, R10
	VDUP R10, V1.S4                 // -extShift
	CBNZ R6, unaligned_s8

	// ==================== ALIGNED (bitOff == 0) ====================
	CBZW R9, loop_s8_aligned_nomix

	VDUP R9, V2.S4                  // mixRes
	NEGW R7, R10
	VDUP R10, V3.S4                 // -mixBits

	PCALIGN $16
loop_s8_aligned_mix:
	VLD2.P  16(R4), [V10.B8, V11.B8] // V10=[L0..L7], V11=[R0..R7]
	VUSHLL  $0, V10.B8, V10.H8
	VUSHLL  $0, V11.B8, V11.H8
	VUSHLL  $0, V10.H4, V12.S4      // ex0[0..3]
	VUSHLL2 $0, V10.H8, V13.S4      // ex0[4..7]
	VUSHLL  $0, V11.H4, V14.S4      // ex1[0..3]
	VUSHLL2 $0, V11.H8, V15.S4      // ex1[4..7]
	VLD1.P  32(R2), [V4.S4, V5.S4]  // c0
	VLD1.P  32(R3), [V6.S4, V7.S4]  // c1
	VMUL    V2.S4, V6.S4, V8.S4
	VMUL    V2.S4, V7.S4, V9.S4
	VSSHL   V3.S4, V8.S4, V8.S4
	VSSHL   V3.S4, V9.S4, V9.S4
	VSUB    V8.S4, V4.S4, V8.S4     // rv0
	VSUB    V9.S4, V5.S4, V9.S4     // rv1
	VADD    V6.S4, V8.S4, V4.S4     // lv0
	VADD    V7.S4, V9.S4, V5.S4     // lv1
	VSHL    $8, V4.S4, V4.S4
	VSHL    $8, V5.S4, V5.S4
	VORR    V12.B16, V4.B16, V4.B16
	VORR    V13.B16, V5.B16, V5.B16
	VSSHL   V0.S4, V4.S4, V4.S4
	VSSHL   V0.S4, V5.S4, V5.S4
	VSSHL   V1.S4, V4.S4, V4.S4
	VSSHL   V1.S4, V5.S4, V5.S4
	VSHL    $8, V8.S4, V8.S4
	VSHL    $8, V9.S4, V9.S4
	VORR    V14.B16, V8.B16, V8.B16
	VORR    V15.B16, V9.B16, V9.B16
	VSSHL   V0.S4, V8.S4, V8.S4
	VSSHL   V0.S4, V9.S4, V9.S4
	VSSHL   V1.S4, V8.S4, V8.S4
	VSSHL   V1.S4, V9.S4, V9.S4
	VST1.P  [V4.S4, V5.S4], 32(R0)
	VST1.P  [V8.S4, V9.S4], 32(R1)
	SUBS    $1, R5, R5
	BNE     loop_s8_aligned_mix
	RET

	PCALIGN $16
loop_s8_aligned_nomix:
	VLD2.P  16(R4), [V10.B8, V11.B8]
	VUSHLL  $0, V10.B8, V10.H8
	VUSHLL  $0, V11.B8, V11.H8
	VUSHLL  $0, V10.H4, V12.S4
	VUSHLL2 $0, V10.H8, V13.S4
	VUSHLL  $0, V11.H4, V14.S4
	VUSHLL2 $0, V11.H8, V15.S4
	VLD1.P  32(R2), [V4.S4, V5.S4]
	VLD1.P  32(R3), [V6.S4, V7.S4]
	VSHL    $8, V4.S4, V4.S4
	VSHL    $8, V5.S4, V5.S4
	VORR    V12.B16, V4.B16, V4.B16
	VORR    V13.B16, V5.B16, V5.B16
	VSSHL   V0.S4, V4.S4, V4.S4
	VSSHL   V0.S4, V5.S4, V5.S4
	VSSHL   V1.S4, V4.S4, V4.S4
	VSSHL   V1.S4, V5.S4, V5.S4
	VSHL    $8, V6.S4, V6.S4
	VSHL    $8, V7.S4, V7.S4
	VORR    V14.B16, V6.B16, V6.B16
	VORR    V15.B16, V7.B16, V7.B16
	VSSHL   V0.S4, V6.S4, V6.S4
	VSSHL   V0.S4, V7.S4, V7.S4
	VSSHL   V1.S4, V6.S4, V6.S4
	VSSHL   V1.S4, V7.S4, V7.S4
	VST1.P  [V4.S4, V5.S4], 32(R0)
	VST1.P  [V6.S4, V7.S4], 32(R1)
	SUBS    $1, R5, R5
	BNE     loop_s8_aligned_nomix
	RET

	// ==================== UNALIGNED (bitOff in 1..7) ====================
unaligned_s8:
	VDUP R6, V16.B16                // +bitOff
	MOVW $8, R10
	SUBW R6, R10, R10
	NEGW R10, R10
	VDUP R10, V17.B16               // -(8 - bitOff)

	CBZW R9, loop_s8_unaligned_nomix

	VDUP R9, V2.S4                  // mixRes
	NEGW R7, R10
	VDUP R10, V3.S4                 // -mixBits

	PCALIGN $16
loop_s8_unaligned_mix:
	VLD1    (R4), [V10.B16]         // B[0..15]
	ADD     $1, R4, R11
	VLD1    (R11), [V11.B16]        // B[1..16]
	ADD     $16, R4, R4
	VUSHL   V16.B16, V10.B16, V10.B16
	VUSHL   V17.B16, V11.B16, V11.B16
	VORR    V11.B16, V10.B16, V10.B16
	VUZP1   V10.B16, V10.B16, V11.B16 // [L0..L7, L0..L7]
	VUZP2   V10.B16, V10.B16, V10.B16 // [R0..R7, R0..R7]
	VUSHLL  $0, V11.B8, V11.H8
	VUSHLL  $0, V10.B8, V10.H8
	VUSHLL  $0, V11.H4, V12.S4      // ex0[0..3]
	VUSHLL2 $0, V11.H8, V13.S4      // ex0[4..7]
	VUSHLL  $0, V10.H4, V14.S4      // ex1[0..3]
	VUSHLL2 $0, V10.H8, V15.S4      // ex1[4..7]
	VLD1.P  32(R2), [V4.S4, V5.S4]
	VLD1.P  32(R3), [V6.S4, V7.S4]
	VMUL    V2.S4, V6.S4, V8.S4
	VMUL    V2.S4, V7.S4, V9.S4
	VSSHL   V3.S4, V8.S4, V8.S4
	VSSHL   V3.S4, V9.S4, V9.S4
	VSUB    V8.S4, V4.S4, V8.S4
	VSUB    V9.S4, V5.S4, V9.S4
	VADD    V6.S4, V8.S4, V4.S4
	VADD    V7.S4, V9.S4, V5.S4
	VSHL    $8, V4.S4, V4.S4
	VSHL    $8, V5.S4, V5.S4
	VORR    V12.B16, V4.B16, V4.B16
	VORR    V13.B16, V5.B16, V5.B16
	VSSHL   V0.S4, V4.S4, V4.S4
	VSSHL   V0.S4, V5.S4, V5.S4
	VSSHL   V1.S4, V4.S4, V4.S4
	VSSHL   V1.S4, V5.S4, V5.S4
	VSHL    $8, V8.S4, V8.S4
	VSHL    $8, V9.S4, V9.S4
	VORR    V14.B16, V8.B16, V8.B16
	VORR    V15.B16, V9.B16, V9.B16
	VSSHL   V0.S4, V8.S4, V8.S4
	VSSHL   V0.S4, V9.S4, V9.S4
	VSSHL   V1.S4, V8.S4, V8.S4
	VSSHL   V1.S4, V9.S4, V9.S4
	VST1.P  [V4.S4, V5.S4], 32(R0)
	VST1.P  [V8.S4, V9.S4], 32(R1)
	SUBS    $1, R5, R5
	BNE     loop_s8_unaligned_mix
	RET

	PCALIGN $16
loop_s8_unaligned_nomix:
	VLD1    (R4), [V10.B16]
	ADD     $1, R4, R11
	VLD1    (R11), [V11.B16]
	ADD     $16, R4, R4
	VUSHL   V16.B16, V10.B16, V10.B16
	VUSHL   V17.B16, V11.B16, V11.B16
	VORR    V11.B16, V10.B16, V10.B16
	VUZP1   V10.B16, V10.B16, V11.B16
	VUZP2   V10.B16, V10.B16, V10.B16
	VUSHLL  $0, V11.B8, V11.H8
	VUSHLL  $0, V10.B8, V10.H8
	VUSHLL  $0, V11.H4, V12.S4
	VUSHLL2 $0, V11.H8, V13.S4
	VUSHLL  $0, V10.H4, V14.S4
	VUSHLL2 $0, V10.H8, V15.S4
	VLD1.P  32(R2), [V4.S4, V5.S4]
	VLD1.P  32(R3), [V6.S4, V7.S4]
	VSHL    $8, V4.S4, V4.S4
	VSHL    $8, V5.S4, V5.S4
	VORR    V12.B16, V4.B16, V4.B16
	VORR    V13.B16, V5.B16, V5.B16
	VSSHL   V0.S4, V4.S4, V4.S4
	VSSHL   V0.S4, V5.S4, V5.S4
	VSSHL   V1.S4, V4.S4, V4.S4
	VSSHL   V1.S4, V5.S4, V5.S4
	VSHL    $8, V6.S4, V6.S4
	VSHL    $8, V7.S4, V7.S4
	VORR    V14.B16, V6.B16, V6.B16
	VORR    V15.B16, V7.B16, V7.B16
	VSSHL   V0.S4, V6.S4, V6.S4
	VSSHL   V0.S4, V7.S4, V7.S4
	VSSHL   V1.S4, V6.S4, V6.S4
	VSSHL   V1.S4, V7.S4, V7.S4
	VST1.P  [V4.S4, V5.S4], 32(R0)
	VST1.P  [V6.S4, V7.S4], 32(R1)
	SUBS    $1, R5, R5
	BNE     loop_s8_unaligned_nomix

done_s8:
	RET
