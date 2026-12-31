//go:build arm64 && !purego

#include "textflag.h"

// func decodeALACRiceHotAsm(
//     basePtr, outPtr unsafe.Pointer,
//     pos, fastBitLimit, rem, bps, limit int,
//     history, riceMult uint32,
// ) (outPos, outRem int, outHistory uint32, zeroRun bool)
//
// 2x-unrolled ARMv8.0-A scalar kernel using REV, CLZ, MADDW/MSUBW, LSL/LSR,
// writing zigzag-decoded int32 residuals directly to outPtr.
//
// Never clobbers R18 (platform), R28 (g), R29 (FP), or R30 (LR).
//
// Register allocation across loops:
//   R0  = basePtr
//   R1  = outPtr     (post-incremented by 4 per decoded sample)
//   R2  = pos
//   R3  = fastBitLimit
//   R4  = rem
//   R5  = bps
//   R6  = limit
//   R7  = history    (uint32, zero-extended)
//   R8  = riceMult   (uint32, zero-extended)
//   R9  = minLZ      (54 - limit, in [23, 53])
//   R10 = sh64Bps    (64 - bps)
//   R11 = escInc     (9 + bps)
//   R12 = 0xffff
//   R13 = 54
//   R14 = w2         (in-register window handoff from sample 1 to sample 2)
//   Scratch: R15..R17, R19..R27
TEXT ·decodeALACRiceHotAsm(SB), NOSPLIT, $0-85
	MOVD  basePtr+0(FP), R0
	MOVD  outPtr+8(FP), R1
	MOVD  pos+16(FP), R2
	MOVD  fastBitLimit+24(FP), R3
	MOVD  rem+32(FP), R4
	MOVD  bps+40(FP), R5
	MOVD  limit+48(FP), R6
	MOVWU history+56(FP), R7
	MOVWU riceMult+60(FP), R8

	CMP  $0, R4
	BLE  done_normal
	CMP  R3, R2
	BGT  done_normal

	MOVD $54, R13
	SUB  R6, R13, R9              // R9  = minLZ = 54 - limit
	MOVD $64, R15
	SUB  R5, R15, R10             // R10 = sh64Bps = 64 - bps
	ADD  $9, R5, R11              // R11 = escInc = 9 + bps
	MOVD $0xffff, R12

	// Use 2x-unrolled loop2 when limit <= 14 && bps <= 25 && rem >= 2.
	CMP $14, R6
	BGT loop1
	CMP $25, R5
	BGT loop1
	CMP $2, R4
	BLT loop1

	PCALIGN $16
loop2:
	// ======================== SAMPLE 1 (from memory) ========================
	ADD  $1536, R7, R15
	CLZ  R15, R16                 // R16 = lz1 in [31, 53]

	ASR  $3, R2, R15
	AND  $7, R2, R17              // R17 = bitOff
	MOVD (R0)(R15), R19
	REV  R19, R19                 // R19 = raw big-endian uint64
	ADD  $1, R17, R20             // R20 = bitOff + 1
	LSL  R17, R19, R21            // R21 = w = raw << bitOff
	LSL  R20, R19, R20            // R20 = w1 = raw << (bitOff + 1)
	MVN  R21, R21
	CLZ  R21, R22                 // R22 = ones1

	CMP $8, R22
	BGT escape1

	// decay_adj1 = (history - ((history*riceMult)>>9)) - (ones1+1)*riceMult
	MULW  R8, R7, R24
	LSRW  $9, R24, R24
	SUBW  R24, R7, R7             // R7 = decay1
	ADDW  $1, R22, R25
	MSUBW R8, R7, R25, R7         // R7 = decay_adj1

	CMPW R9, R16
	BLT  clamp_k1

after_k1:
	ADD  $10, R16, R23            // R23 = 64 - k1
	SUB  R16, R13, R21            // R21 = k1 = 54 - lz1

	// Advance pos1: (pos + 1 + k1) + ones1.
	ADD  $1, R2, R2
	ADD  R21, R2, R2
	ADD  R22, R2, R2

	// Extract suffix1 and shift R14 = w2 = w << (ones1 + 1 + k1).
	LSL  R22, R20, R20            // R20 = w << (ones1 + 1)
	LSR  R23, R20, R24            // R24 = suffix1
	LSL  R21, R20, R14            // R14 = w2 (>= 34 valid bits)

	LSLW R21, R22, R25            // R25 = ones1 << k1
	ADDW R24, R25, R25            // R25 = x_plus1

	CMPW $1, R24
	BLS  suffix_small1

	MADDW  R8, R7, R25, R7        // R7  = history1
	SUBW   R22, R25, R26
	SUBW   $1, R26, R26           // R26 = x1
	ANDW   $1, R26, R27
	NEGW   R27, R27
	EORW   R26>>1, R27, R27
	MOVW.P R27, 4(R1)
	CMPW   R12, R26
	BHI    sat_hist1

after_hist1:
	// rem >= 2 here, so history1 < 128 immediately triggers zero-run return.
	CMPW $128, R7
	BLO  ret_zero_run
	SUB  $1, R4, R4
	CMP  R3, R2
	BGT  done_normal

	// ======================== SAMPLE 2 (in-register R14) ========================
	ADD  $1536, R7, R15
	CLZ  R15, R16                 // R16 = lz2 in [31, 53]

	MVN  R14, R21
	CLZ  R21, R22                 // R22 = ones2

	CMP $8, R22
	BGT escape2

	MULW  R8, R7, R24
	LSRW  $9, R24, R24
	SUBW  R24, R7, R7             // R7 = decay2
	ADDW  $1, R22, R25
	MSUBW R8, R7, R25, R7         // R7 = decay_adj2

	// Prepare lz2-independent operands.
	LSL  R25, R14, R20            // R20 = w2 << (ones2 + 1)
	LSR  $10, R20, R20            // R20 = (w2 << (ones2 + 1)) >> 10
	LSL  $54, R22, R21            // R21 = ones2 << 54

	CMPW R9, R16
	BLT  clamp_k2

after_k2:
	// Advance pos2: pos1 + 55 + ones2 - lz2.
	ADD  $55, R2, R2
	ADD  R22, R2, R2
	SUB  R16, R2, R2

	LSR  R16, R20, R24            // R24 = suffix2
	LSR  R16, R21, R25            // R25 = ones2 << k2
	ADDW R24, R25, R25            // R25 = x_plus2

	CMPW $1, R24
	BLS  suffix_small2

	MADDW  R8, R7, R25, R7        // R7  = history2
	SUBW   R22, R25, R26
	SUBW   $1, R26, R26           // R26 = x2
	ANDW   $1, R26, R27
	NEGW   R27, R27
	EORW   R26>>1, R27, R27
	MOVW.P R27, 4(R1)
	CMPW   R12, R26
	BHI    sat_hist2

after_hist2:
	CMPW $128, R7
	BLO  check_zero_run2

next_iter2:
	SUBS $1, R4, R4
	BLE  done_normal
	CMP  R3, R2
	BGT  done_normal
	CMP  $2, R4
	BGE  loop2
	B    loop1

clamp_k1:
	MOVW R9, R16
	B    after_k1

clamp_k2:
	MOVW R9, R16
	B    after_k2

sat_hist1:
	MOVW R12, R7
	B    after_hist1

sat_hist2:
	MOVW R12, R7
	B    after_hist2

suffix_small1:
	SUB    $1, R2, R2
	SUBW   R24, R25, R25          // R25 = ones1 << k1
	SUBW   R22, R25, R25          // R25 = x1
	ANDW   $1, R25, R27
	NEGW   R27, R27
	EORW   R25>>1, R27, R27
	MOVW.P R27, 4(R1)
	ADDW   $1, R22, R26
	MADDW  R8, R7, R26, R7        // R7  = decay1
	CMPW   R12, R25
	BHI    sat_hist1_reload
	MADDW  R8, R7, R25, R7

after_hist1_reload:
	CMPW $128, R7
	BLO  ret_zero_run
	SUB  $1, R4, R4
	CMP  R3, R2
	BGT  done_normal
	CMP  $2, R4
	BGE  loop2
	B    loop1

sat_hist1_reload:
	MOVW R12, R7
	B    after_hist1_reload

escape1:
	MULW   R8, R7, R24
	LSRW   $9, R24, R24
	SUBW   R24, R7, R7            // R7  = decay1
	ADD    $9, R17, R17
	LSL    R17, R19, R25          // R25 = w << 9
	LSR    R10, R25, R25          // R25 = x1
	ADD    R11, R2, R2            // R2  = pos + 9 + bps
	ANDW   $1, R25, R27
	NEGW   R27, R27
	EORW   R25>>1, R27, R27
	MOVW.P R27, 4(R1)
	CMPW   R12, R25
	BHI    sat_hist1_reload
	MADDW  R8, R7, R25, R7
	B      after_hist1_reload

suffix_small2:
	SUB    $1, R2, R2
	SUBW   R24, R25, R25          // R25 = ones2 << k2
	SUBW   R22, R25, R25          // R25 = x2
	ANDW   $1, R25, R27
	NEGW   R27, R27
	EORW   R25>>1, R27, R27
	MOVW.P R27, 4(R1)
	ADDW   $1, R22, R26
	MADDW  R8, R7, R26, R7        // R7  = decay2
	CMPW   R12, R25
	BHI    sat_hist2
	MADDW  R8, R7, R25, R7
	B      after_hist2

escape2:
	MULW   R8, R7, R24
	LSRW   $9, R24, R24
	SUBW   R24, R7, R7            // R7  = decay2
	LSL    $9, R14, R25           // R25 = w2 << 9
	LSR    R10, R25, R25          // R25 = x2
	ADD    R11, R2, R2            // R2  = pos + 9 + bps
	ANDW   $1, R25, R27
	NEGW   R27, R27
	EORW   R25>>1, R27, R27
	MOVW.P R27, 4(R1)
	CMPW   R12, R25
	BHI    sat_hist2
	MADDW  R8, R7, R25, R7
	B      after_hist2

check_zero_run2:
	CMP  $1, R4
	BLE  next_iter2
	B    ret_zero_run

	// ======================== 1x SCALAR LOOP (tail / bps>25 / limit>14) ========================
	PCALIGN $16
loop1:
	ADD  $1536, R7, R15
	CLZ  R15, R16

	ASR  $3, R2, R15
	AND  $7, R2, R17
	MOVD (R0)(R15), R19
	REV  R19, R19
	ADD  $1, R17, R20
	LSL  R17, R19, R21
	LSL  R20, R19, R20
	MVN  R21, R21
	CLZ  R21, R22

	CMP $8, R22
	BGT escape_s1

	MULW  R8, R7, R24
	LSRW  $9, R24, R24
	SUBW  R24, R7, R7
	ADDW  $1, R22, R25
	MSUBW R8, R7, R25, R7

	CMPW R9, R16
	BLT  clamp_k_s1

after_k_s1:
	ADD  $10, R16, R23
	SUB  R16, R13, R21

	ADD  $1, R2, R2
	ADD  R21, R2, R2
	ADD  R22, R2, R2

	LSL  R22, R20, R20
	LSR  R23, R20, R24
	LSLW R21, R22, R25
	ADDW R24, R25, R25

	CMPW $1, R24
	BLS  suffix_small_s1

	MADDW  R8, R7, R25, R7
	SUBW   R22, R25, R26
	SUBW   $1, R26, R26
	ANDW   $1, R26, R27
	NEGW   R27, R27
	EORW   R26>>1, R27, R27
	MOVW.P R27, 4(R1)
	CMPW   R12, R26
	BHI    sat_hist_s1

after_hist_s1:
	CMPW $128, R7
	BLO  check_zero_run_s1

next_iter_s1:
	SUBS $1, R4, R4
	BLE  done_normal
	CMP  R3, R2
	BLE  loop1

done_normal:
	MOVD R2, outPos+64(FP)
	MOVD R4, outRem+72(FP)
	MOVW R7, outHistory+80(FP)
	MOVB ZR, zeroRun+84(FP)
	RET

ret_zero_run:
	MOVD R2, outPos+64(FP)
	MOVD R4, outRem+72(FP)
	MOVW R7, outHistory+80(FP)
	MOVW $1, R15
	MOVB R15, zeroRun+84(FP)
	RET

clamp_k_s1:
	MOVW R9, R16
	B    after_k_s1

sat_hist_s1:
	MOVW R12, R7
	B    after_hist_s1

suffix_small_s1:
	SUB    $1, R2, R2
	SUBW   R24, R25, R25
	SUBW   R22, R25, R25
	ANDW   $1, R25, R27
	NEGW   R27, R27
	EORW   R25>>1, R27, R27
	MOVW.P R27, 4(R1)
	ADDW   $1, R22, R26
	MADDW  R8, R7, R26, R7
	CMPW   R12, R25
	BHI    sat_hist_s1
	MADDW  R8, R7, R25, R7
	B      after_hist_s1

check_zero_run_s1:
	CMP  $1, R4
	BLE  next_iter_s1
	B    ret_zero_run

escape_s1:
	MULW   R8, R7, R24
	LSRW   $9, R24, R24
	SUBW   R24, R7, R7
	ADD    $9, R17, R17
	LSL    R17, R19, R25
	LSR    R10, R25, R25
	ADD    R11, R2, R2
	ANDW   $1, R25, R27
	NEGW   R27, R27
	EORW   R25>>1, R27, R27
	MOVW.P R27, 4(R1)
	CMPW   R12, R25
	BHI    sat_hist_s1
	MADDW  R8, R7, R25, R7
	B      after_hist_s1
