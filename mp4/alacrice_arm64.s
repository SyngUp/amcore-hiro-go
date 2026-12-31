//go:build arm64 && !purego

#include "textflag.h"

// func skipALACRiceHotAsm(
//     basePtr unsafe.Pointer,
//     pos, fastBitLimit, rem, bps, limit int,
//     history, riceMult uint32,
// ) (outPos, outRem int, outHistory uint32, zeroRun bool)
//
// Rolling 64-bit window. Each iteration reads at the current byte for
// use by the following sample, overlapping load latency with parsing.
// The scalar loop below handles wider formats.
//
// Never clobbers R18 (platform), R28 (g), R29 (FP), or R30 (LR).
//
// Register allocation across loops:
//   R0  = basePtr
//   R1  = pos
//   R2  = fastBitLimit
//   R3  = rem
//   R4  = bps
//   R5  = limit
//   R6  = history    (uint32, zero-extended)
//   R7  = riceMult   (uint32, zero-extended)
//   R8  = minLZ      (54 - limit, in [23, 53])
//   R9  = sh64Bps    (64 - bps)
//   R10 = escInc     (9 + bps)
//   R11 = 0xffff
//   R12 = 54
//   R13 = w2         (in-register current left-aligned bit window)
//   Scratch: R14..R17, R19..R27
TEXT ·skipALACRiceHotAsm(SB), NOSPLIT, $0-77
	MOVD  basePtr+0(FP), R0
	MOVD  pos+8(FP), R1
	MOVD  fastBitLimit+16(FP), R2
	MOVD  rem+24(FP), R3
	MOVD  bps+32(FP), R4
	MOVD  limit+40(FP), R5
	MOVWU history+48(FP), R6
	MOVWU riceMult+52(FP), R7

	CMP  $0, R3
	BLE  done_normal
	CMP  R2, R1
	BGT  done_normal

	MOVD $54, R12
	SUB  R5, R12, R8              // R8  = minLZ = 54 - limit
	MOVD $64, R14
	SUB  R4, R14, R9              // R9  = sh64Bps = 64 - bps
	ADD  $9, R4, R10              // R10 = escInc = 9 + bps
	MOVD $0xffff, R11

	// After a normal code the same 64-bit word covers the next code,
	// including an escape: 7 unaligned bits + (9+14) + (9+25) = 64.
	// Wider formats still use a fresh load for every sample.
	CMP $14, R5
	BGT loop1
	CMP $25, R4
	BGT loop1

reload:
	LSR  $3, R1, R14
	AND  $7, R1, R17
	MOVD (R0)(R14), R16
	REV  R16, R16
	LSL  R17, R16, R13

	PCALIGN $32
rolling:
	// R13 already starts at pos. Load the word for the next iteration
	// at the current byte (pos <= fastBitLimit), in parallel with CLZ.
	LSR  $3, R1, R14
	MOVD (R0)(R14), R16
	REV  R16, R16
	AND  $-8, R1, R17              // bit address of the start of R16
	ADD  $1536, R6, R14
	CLZ  R14, R15
	MVN  R13, R19
	CLZ  R19, R21
	CMP  $8, R21
	BGT  escape

	// Pull (ones+1)*riceMult out of the history update. The suffix
	// and quotient below use the same shift lz = 54 - k.
	MULW  R7, R6, R24
	SUBW  R24>>9, R6, R6
	ADDW  $1, R21, R26
	MSUBW R7, R6, R26, R6
	LSL   R26, R13, R20
	LSR   $10, R20, R20
	LSL   $54, R21, R22
	CMPW  R8, R15
	BLT   clamp_k

after_k:
	ADD  $55, R1, R1
	ADD  R21, R1, R1
	SUB  R15, R1, R1               // pos += ones + 1 + k
	LSR  R15, R20, R24             // suffix
	LSR  R15, R22, R25
	ADDW R24, R25, R25             // (ones << k) + suffix

	// Short suffixes are frequent for k <= 5. Avoid branching on the
	// data there. For larger k the full-length case is predictable.
	CMPW $49, R15
	BGE  small_k
	CMPW $1, R24
	BLS  short_suffix

advance:
	SUB   R17, R1, R19
	LSL   R19, R16, R13            // retain the unconsumed bits
	MADDW R7, R6, R25, R6
	SUBW  R26, R25, R27            // x = R25 - (ones + 1)
	CMPW  R11, R27
	BHI   saturate
after_hist:
	CMPW $128, R6
	BLO  check_zero_run
next:
	SUBS $1, R3, R3
	BLE  done_normal
	CMP  R2, R1
	BLE  rolling
	B    done_normal

check_zero_run:
	CMP $1, R3
	BGT ret_zero_run
	B   next

saturate:
	MOVW R11, R6
	B    after_hist

clamp_k:
	MOVW R8, R15
	B    after_k

small_k:
	CMPW  $2, R24
	SBC   ZR, R1, R1               // suffix < 2 consumes one fewer bit
	CMPW  $1, R24
	CINCW LO, R25, R25             // use max(1, suffix) for the value
	B     advance

short_suffix:
	SUB  $1, R1, R1
	SUBW R24, R25, R25
	ADDW $1, R25, R25
	B    advance

escape:
	// An escape can consume 34 bits. Start over at its end instead
	// of assuming that R16 also contains the following code.
	MULW  R7, R6, R24
	SUBW  R24>>9, R6, R6
	LSL   $9, R13, R25
	LSR   R9, R25, R25
	ADD   R10, R1, R1
	CMPW  R11, R25
	BHI   escape_sat
	MADDW R7, R6, R25, R6
	CMPW  $128, R6
	BHS   escape_next
	CMP   $1, R3
	BGT   ret_zero_run
	B     escape_next

escape_sat:
	MOVW R11, R6
escape_next:
	SUBS $1, R3, R3
	BLE  done_normal
	CMP  R2, R1
	BLE  reload
	B    done_normal

	// Scalar loop for bps > 25 or limit > 14.
	PCALIGN $16
loop1:
	ADD  $1536, R6, R14
	CLZ  R14, R15

	ASR  $3, R1, R14
	AND  $7, R1, R17
	MOVD (R0)(R14), R16
	REV  R16, R16
	ADD  $1, R17, R20
	LSL  R17, R16, R19
	LSL  R20, R16, R20
	MVN  R19, R19
	CLZ  R19, R21

	CMP $8, R21
	BGT escape_s1

	MULW  R7, R6, R24
	LSRW  $9, R24, R24
	SUBW  R24, R6, R6
	ADDW  $1, R21, R25
	MSUBW R7, R6, R25, R6

	CMPW R8, R15
	BLT  clamp_k_s1

after_k_s1:
	ADD  $10, R15, R23
	SUB  R15, R12, R22

	ADD  $1, R1, R1
	ADD  R22, R1, R1
	ADD  R21, R1, R1

	LSL  R21, R20, R20
	LSR  R23, R20, R24
	LSLW R22, R21, R25
	ADDW R24, R25, R25

	CMPW $1, R24
	BLS  suffix_small_s1

	MADDW R7, R6, R25, R6
	SUBW  R21, R25, R26
	SUBW  $1, R26, R26
	CMPW  R11, R26
	BHI   sat_hist_s1

after_hist_s1:
	CMPW $128, R6
	BLO  check_zero_run_s1

next_iter_s1:
	SUBS $1, R3, R3
	BLE  done_normal
	CMP  R2, R1
	BLE  loop1

done_normal:
	MOVD R1, outPos+56(FP)
	MOVD R3, outRem+64(FP)
	MOVW R6, outHistory+72(FP)
	MOVB ZR, zeroRun+76(FP)
	RET

ret_zero_run:
	MOVD R1, outPos+56(FP)
	MOVD R3, outRem+64(FP)
	MOVW R6, outHistory+72(FP)
	MOVW $1, R14
	MOVB R14, zeroRun+76(FP)
	RET

clamp_k_s1:
	MOVW R8, R15
	B    after_k_s1

sat_hist_s1:
	MOVW R11, R6
	B    after_hist_s1

suffix_small_s1:
	SUB   $1, R1, R1
	SUBW  R24, R25, R25
	SUBW  R21, R25, R25
	ADDW  $1, R21, R26
	MADDW R7, R6, R26, R6
	CMPW  R11, R25
	BHI   sat_hist_s1
	MADDW R7, R6, R25, R6
	B     after_hist_s1

check_zero_run_s1:
	CMP  $1, R3
	BLE  next_iter_s1
	B    ret_zero_run

escape_s1:
	MULW  R7, R6, R24
	LSRW  $9, R24, R24
	SUBW  R24, R6, R6
	ADD   $9, R17, R17
	LSL   R17, R16, R25
	LSR   R9, R25, R25
	ADD   R10, R1, R1
	CMPW  R11, R25
	BHI   sat_hist_s1
	MADDW R7, R6, R25, R6
	B     after_hist_s1
