//go:build amd64 && !purego

#include "textflag.h"

// func alacXGETBV(ecxArg uint32) (eax, edx uint32)
TEXT ·alacXGETBV(SB), NOSPLIT, $0-16
	MOVL ecxArg+0(FP), CX
	XGETBV
	MOVL AX, eax+8(FP)
	MOVL DX, edx+12(FP)
	RET

// func decodeALACRiceHotAsm(
//     basePtr, outPtr unsafe.Pointer,
//     pos, fastBitLimit, rem, bps, limit int,
//     history, riceMult uint32,
// ) (outPos, outRem int, outHistory uint32, zeroRun bool)
//
// 2x-unrolled BMI2 + LZCNT + MOVBE scalar kernel that decodes ALAC Rice
// residuals and writes zigzag-decoded int32 values directly to outPtr.
// Keeps the history->k->suffix->history loop-carried critical path identical
// to skipALACRiceHotAsm so zigzag decoding and int32 stores execute entirely
// off the critical dependency chain.
//
// Register allocation across loops (BP and R14 untouched, zero stack spills):
//   R8  = basePtr
//   R9  = outPtr (advances by 4 bytes per decoded sample)
//   SI  = pos
//   DI  = rem
//   DX  = history  (uint32, zero-extended)
//   R10 = riceMult (uint32, zero-extended)
//   R11 = minLZ    (54 - limit, in [23, 53])
//   fastBitLimit+24(FP), bps+40(FP) read directly from stack frame.
//   Scratch: AX, BX, CX, R12, R13, R15
TEXT ·decodeALACRiceHotAsm(SB), NOSPLIT, $0-85
	MOVQ basePtr+0(FP), R8
	MOVQ outPtr+8(FP), R9
	MOVQ pos+16(FP), SI
	MOVQ rem+32(FP), DI
	MOVL history+56(FP), DX
	MOVL riceMult+60(FP), R10

	TESTQ DI, DI
	JLE   done_normal
	CMPQ  SI, fastBitLimit+24(FP)
	JG    done_normal

	// Precompute minLZ = 54 - limit in R11.
	MOVQ limit+48(FP), AX
	MOVL $54, R11
	SUBL AX, R11

	// Use 2x-unrolled loop2 when limit <= 14 && bps <= 25 && rem >= 2.
	CMPQ AX, $14
	JG   loop1
	MOVQ bps+40(FP), CX
	CMPQ CX, $25
	JG   loop1
	CMPQ DI, $2
	JL   loop1

	PCALIGN $16
loop2:
	// ======================== SAMPLE 1 (from memory) ========================
	LEAQ   1536(DX), AX
	LZCNTQ AX, R13                // R13 = lz1 in [31, 53]

	MOVQ   SI, AX
	SARQ   $3, AX
	MOVQ   SI, CX
	ANDL   $7, CX
	MOVBEQ (R8)(AX*1), BX         // BX = raw big-endian uint64
	LEAL   1(CX), R12             // R12 = bitOff + 1
	SHLXQ  CX, BX, AX             // AX = w = raw << bitOff
	SHLXQ  R12, BX, R12           // R12 = w1 = raw << (bitOff + 1)
	NOTQ   AX
	LZCNTQ AX, R15                // R15 = ones1

	CMPQ R15, $8
	JG   escape1

	// decay_adj1 = decay - (ones1 + 1) * riceMult
	MOVL  DX, AX
	IMULL R10, AX
	SHRL  $9, AX
	SUBL  AX, DX
	LEAL  1(R15), BX
	IMULL R10, BX
	SUBL  BX, DX

	CMPL R13, R11
	JL   clamp_k1

after_k1:
	LEAL  10(R13), AX             // AX = 64 - k1
	MOVL  $54, CX
	SUBL  R13, CX                 // CX = k1

	// Advance pos1: (pos + 1 + k1) + ones1.
	LEAQ  1(SI)(CX*1), SI
	ADDQ  R15, SI

	// Extract suffix1 and shift R12 to w2 = w << (ones1 + 1 + k1).
	SHLXQ R15, R12, R12           // R12 = w << (ones1 + 1)
	SHRXQ AX, R12, AX             // AX  = suffix1
	SHLXQ CX, R12, R12            // R12 = w2 (>= 34 valid bits)

	SHLXL CX, R15, BX             // BX  = ones1 << k1
	ADDL  AX, BX                  // BX  = x_plus1

	CMPL AX, $1
	JBE  suffix_small1

	MOVL  BX, CX
	IMULL R10, BX
	SUBL  R15, CX
	DECL  CX                      // CX = x1
	ADDL  BX, DX                  // DX = history1

	CMPL CX, $0xffff
	JA   sat_hist1

after_hist1:
	// Store zigzag(x1) = (x1 >> 1) ^ -(x1 & 1) off the history critical path.
	MOVL CX, AX
	SHRL $1, CX
	ANDL $1, AX
	NEGL AX
	XORL CX, AX
	MOVL AX, (R9)
	ADDQ $4, R9

	// rem >= 2 here, so history1 < 128 immediately triggers zero-run return.
	CMPL DX, $128
	JB   ret_zero_run
	DECQ DI
	CMPQ SI, fastBitLimit+24(FP)
	JG   done_normal

	// ======================== SAMPLE 2 (in-register R12) ========================
	// R12 = w2 (>= 34 valid bits), DX = history1, SI = pos1, DI >= 1.
	LEAQ   1536(DX), AX
	LZCNTQ AX, R13                // R13 = lz2 in [31, 53]

	MOVQ   R12, AX
	NOTQ   AX
	LZCNTQ AX, R15                // R15 = ones2

	CMPQ R15, $8
	JG   escape2

	// decay_adj2 = decay - (ones2 + 1) * riceMult
	MOVL  DX, AX
	IMULL R10, AX
	SHRL  $9, AX
	SUBL  AX, DX
	LEAL  1(R15), BX
	IMULL R10, BX
	SUBL  BX, DX

	// Prepare lz2-independent operands:
	//   AX = (w2 << (ones2 + 1)) >> 10
	//   CX = uint64(ones2) << 54
	LEAL  1(R15), BX
	SHLXQ BX, R12, AX
	SHRQ  $10, AX
	MOVQ  R15, CX
	SHLQ  $54, CX

	CMPL R13, R11
	JL   clamp_k2

after_k2:
	// Advance pos2: pos1 + 55 + ones2 - lz2.
	LEAQ  55(SI), SI
	ADDQ  R15, SI
	SUBQ  R13, SI

	// Direct SHRXQ by lz2.
	SHRXQ R13, AX, AX             // AX = suffix2
	SHRXQ R13, CX, BX             // BX = ones2 << k2
	ADDL  AX, BX                  // BX = x_plus2

	CMPL AX, $1
	JBE  suffix_small2

	MOVL  BX, CX
	IMULL R10, BX
	SUBL  R15, CX
	DECL  CX                      // CX = x2
	ADDL  BX, DX                  // DX = history2

	CMPL CX, $0xffff
	JA   sat_hist2

after_hist2:
	MOVL CX, AX
	SHRL $1, CX
	ANDL $1, AX
	NEGL AX
	XORL CX, AX
	MOVL AX, (R9)
	ADDQ $4, R9

	CMPL DX, $128
	JB   check_zero_run2

next_iter2:
	DECQ DI
	JLE  done_normal
	CMPQ SI, fastBitLimit+24(FP)
	JG   done_normal
	CMPQ DI, $2
	JGE  loop2
	JMP  loop1

clamp_k1:
	MOVL R11, R13
	JMP  after_k1

clamp_k2:
	MOVL R11, R13
	JMP  after_k2

sat_hist1:
	MOVL $0xffff, DX
	JMP  after_hist1

sat_hist2:
	MOVL $0xffff, DX
	JMP  after_hist2

suffix_small1:
	DECQ  SI
	SUBL  AX, BX                  // BX = ones1 << k1
	SUBL  R15, BX                 // BX = x1
	MOVL  BX, CX
	MOVL  BX, AX
	SHRL  $1, CX
	ANDL  $1, AX
	NEGL  AX
	XORL  CX, AX
	MOVL  AX, (R9)
	ADDQ  $4, R9
	LEAL  1(R15), AX
	IMULL R10, AX
	ADDL  AX, DX                  // DX = decay1
	CMPL  BX, $0xffff
	JA    sat_hist1_reload
	IMULL R10, BX
	ADDL  BX, DX

after_hist1_reload:
	CMPL DX, $128
	JB   ret_zero_run
	DECQ DI
	CMPQ SI, fastBitLimit+24(FP)
	JG   done_normal
	CMPQ DI, $2
	JGE  loop2
	JMP  loop1

sat_hist1_reload:
	MOVL $0xffff, DX
	JMP  after_hist1_reload

escape1:
	MOVL  DX, AX
	IMULL R10, AX
	SHRL  $9, AX
	SUBL  AX, DX
	ADDL  $9, CX
	SHLXQ CX, BX, BX
	MOVQ  bps+40(FP), AX
	MOVL  $64, CX
	SUBL  AX, CX
	SHRXQ CX, BX, BX              // BX = x1
	LEAQ  9(SI)(AX*1), SI
	MOVL  BX, CX
	MOVL  BX, AX
	SHRL  $1, CX
	ANDL  $1, AX
	NEGL  AX
	XORL  CX, AX
	MOVL  AX, (R9)
	ADDQ  $4, R9
	CMPL  BX, $0xffff
	JA    sat_hist1_reload
	IMULL R10, BX
	ADDL  BX, DX
	JMP   after_hist1_reload

suffix_small2:
	DECQ  SI
	SUBL  AX, BX                  // BX = ones2 << k2
	SUBL  R15, BX                 // BX = x2
	MOVL  BX, CX                  // CX = x2 for store at after_hist2
	LEAL  1(R15), AX
	IMULL R10, AX
	ADDL  AX, DX                  // DX = decay2
	CMPL  BX, $0xffff
	JA    sat_hist2
	IMULL R10, BX
	ADDL  BX, DX
	JMP   after_hist2

escape2:
	MOVL  DX, AX
	IMULL R10, AX
	SHRL  $9, AX
	SUBL  AX, DX
	MOVQ  R12, BX
	SHLQ  $9, BX
	MOVQ  bps+40(FP), AX
	MOVL  $64, CX
	SUBL  AX, CX
	SHRXQ CX, BX, BX              // BX = x2
	LEAQ  9(SI)(AX*1), SI
	MOVL  BX, CX                  // CX = x2 for store at after_hist2
	CMPL  BX, $0xffff
	JA    sat_hist2
	IMULL R10, BX
	ADDL  BX, DX
	JMP   after_hist2

check_zero_run2:
	CMPQ DI, $1
	JLE  next_iter2
	JMP  ret_zero_run

	// ======================== 1x SCALAR LOOP (tail / bps>25 / limit>14) ========================
	PCALIGN $16
loop1:
	LEAQ   1536(DX), AX
	LZCNTQ AX, R13

	MOVQ   SI, AX
	SARQ   $3, AX
	MOVQ   SI, CX
	ANDL   $7, CX
	MOVBEQ (R8)(AX*1), BX
	LEAL   1(CX), R12
	SHLXQ  CX, BX, AX
	SHLXQ  R12, BX, R12
	NOTQ   AX
	LZCNTQ AX, R15

	CMPQ R15, $8
	JG   escape_s1

	MOVL  DX, AX
	IMULL R10, AX
	SHRL  $9, AX
	SUBL  AX, DX
	LEAL  1(R15), BX
	IMULL R10, BX
	SUBL  BX, DX

	CMPL R13, R11
	JL   clamp_k_s1

after_k_s1:
	LEAL  10(R13), AX
	MOVL  $54, CX
	SUBL  R13, CX

	LEAQ  1(SI)(CX*1), SI
	ADDQ  R15, SI

	SHLXQ R15, R12, R12
	SHRXQ AX, R12, R12
	SHLXL CX, R15, BX
	ADDL  R12, BX

	CMPL R12, $1
	JBE  suffix_small_s1

	MOVL  BX, CX
	IMULL R10, BX
	SUBL  R15, CX
	DECL  CX
	ADDL  BX, DX

	CMPL CX, $0xffff
	JA   sat_hist_s1

after_hist_s1:
	MOVL CX, AX
	SHRL $1, CX
	ANDL $1, AX
	NEGL AX
	XORL CX, AX
	MOVL AX, (R9)
	ADDQ $4, R9

	CMPL DX, $128
	JB   check_zero_run_s1

next_iter_s1:
	DECQ DI
	JLE  done_normal
	CMPQ SI, fastBitLimit+24(FP)
	JLE  loop1

done_normal:
	MOVQ SI, outPos+64(FP)
	MOVQ DI, outRem+72(FP)
	MOVL DX, outHistory+80(FP)
	MOVB $0, zeroRun+84(FP)
	RET

ret_zero_run:
	MOVQ SI, outPos+64(FP)
	MOVQ DI, outRem+72(FP)
	MOVL DX, outHistory+80(FP)
	MOVB $1, zeroRun+84(FP)
	RET

clamp_k_s1:
	MOVL R11, R13
	JMP  after_k_s1

sat_hist_s1:
	MOVL $0xffff, DX
	JMP  after_hist_s1

suffix_small_s1:
	DECQ  SI
	SUBL  R12, BX
	SUBL  R15, BX
	MOVL  BX, CX
	LEAL  1(R15), AX
	IMULL R10, AX
	ADDL  AX, DX
	CMPL  BX, $0xffff
	JA    sat_hist_s1
	IMULL R10, BX
	ADDL  BX, DX
	JMP   after_hist_s1

check_zero_run_s1:
	CMPQ DI, $1
	JLE  next_iter_s1
	JMP  ret_zero_run

escape_s1:
	MOVL  DX, AX
	IMULL R10, AX
	SHRL  $9, AX
	SUBL  AX, DX
	ADDL  $9, CX
	SHLXQ CX, BX, BX
	MOVQ  bps+40(FP), AX
	MOVL  $64, CX
	SUBL  AX, CX
	SHRXQ CX, BX, BX
	LEAQ  9(SI)(AX*1), SI
	MOVL  BX, CX
	CMPL  BX, $0xffff
	JA    sat_hist_s1
	IMULL R10, BX
	ADDL  BX, DX
	JMP   after_hist_s1
