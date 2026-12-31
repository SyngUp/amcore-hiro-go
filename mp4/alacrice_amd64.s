//go:build amd64 && !purego

#include "textflag.h"

// func alacCPUID(eaxArg, ecxArg uint32) (eax, ebx, ecx, edx uint32)
TEXT ·alacCPUID(SB), NOSPLIT, $0-24
	MOVL eaxArg+0(FP), AX
	MOVL ecxArg+4(FP), CX
	CPUID
	MOVL AX, eax+8(FP)
	MOVL BX, ebx+12(FP)
	MOVL CX, ecx+16(FP)
	MOVL DX, edx+20(FP)
	RET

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
// Key algebraic identities (bit-exact for all uint32 history and riceMult):
//  1. (uint64(history) + 1536) has MSB at msb((history>>9)+3)+9, so
//     lz = LZCNTQ(uint64(history)+1536) in [31, 53], k_raw = 54 - lz,
//     and 64 - k_raw = 10 + lz (eliminates SHRQ $9 on the history->k path).
//  2. decay + ((ones<<k) + suffix - (ones+1)) * riceMult
//     == (decay - (ones+1)*riceMult) + ((ones<<k) + suffix) * riceMult (mod 2^32),
//     pulling the (ones+1) subtraction off the critical path.
//
// Register allocation across loops (BP and R14 untouched, zero stack spills):
//   R8  = basePtr
//   SI  = pos
//   R9  = fastBitLimit
//   DI  = rem
//   DX  = history  (uint32, zero-extended)
//   R10 = riceMult (uint32, zero-extended)
//   R11 = minLZ    (54 - limit, in [23, 53])
//   Scratch: AX, BX, CX, R12, R13, R15
TEXT ·skipALACRiceHotAsm(SB), NOSPLIT, $0-77
	MOVQ basePtr+0(FP), R8
	MOVQ pos+8(FP), SI
	MOVQ fastBitLimit+16(FP), R9
	MOVQ rem+24(FP), DI
	MOVL history+48(FP), DX
	MOVL riceMult+52(FP), R10

	TESTQ DI, DI
	JLE   done_normal
	CMPQ  SI, R9
	JG    done_normal

	// Precompute minLZ = 54 - limit in R11.
	MOVQ limit+40(FP), AX
	MOVL $54, R11
	SUBL AX, R11

	// After a normal code the same 64-bit word covers the next code,
	// including an escape: 7 unaligned bits + (9+14) + (9+25) = 64.
	// Wider formats still use a fresh load for every sample.
	CMPQ AX, $14
	JG   loop1
	CMPQ bps+32(FP), $25
	JG   loop1

reload:
	MOVQ   SI, CX
	SHRQ   $3, CX
	MOVBEQ (R8)(CX*1), R12
	MOVQ   SI, CX
	ANDL   $7, CX
	SHLXQ  CX, R12, R12

	PCALIGN $32
rolling:
	// R12 already starts at pos. Load the word for the next iteration
	// at the current byte (pos <= fastBitLimit), in parallel with CLZ.
	MOVQ   SI, CX
	SHRQ   $3, CX
	MOVBEQ (R8)(CX*1), BX
	LEAQ   1536(DX), AX
	LZCNTQ AX, R13
	MOVQ   R12, AX
	NOTQ   AX
	LZCNTQ AX, R15
	CMPQ   R15, $8
	JG     escape

	// Pull (ones+1)*riceMult out of the history update. The suffix
	// and quotient below use the same shift lz = 54 - k.
	MOVL  DX, AX
	IMULL R10, AX
	SHRL  $9, AX
	SUBL  AX, DX
	LEAL  1(R15), AX
	SHLXQ AX, R12, R12
	SHRQ  $10, R12
	IMULL R10, AX
	SUBL  AX, DX
	CMPL  R13, R11
	JL    clamp_k

after_k:
	MOVQ  R15, CX
	SHLQ  $54, CX
	MOVQ  SI, AX
	ANDQ  $-8, AX                 // bit address of the start of BX
	LEAQ  55(SI)(R15*1), SI
	SUBQ  R13, SI                 // pos += ones + 1 + k
	SHRXQ R13, R12, R12           // suffix
	SHRXQ R13, CX, CX
	ADDL  R12, CX                 // (ones << k) + suffix

	// Short suffixes are frequent for k <= 5. Avoid branching on the
	// data there. For larger k the full-length case is predictable.
	CMPL R13, $49
	JGE  small_k
	CMPL R12, $1
	JBE  short_suffix

advance:
	NEGQ  AX
	ADDQ  SI, AX
	SHLXQ AX, BX, R12             // retain the unconsumed bits
	MOVL  CX, AX
	SUBL  R15, AX
	DECL  AX                      // x = CX - (ones + 1)

	// Shorten the loop-carried history dependency for the common
	// multiplier 40. Both paths use uint32 arithmetic.
	CMPL R10, $40
	JNE  multiply
	LEAL (CX)(CX*4), BX
	LEAL (DX)(BX*8), DX

check_sat:
	CMPL AX, $0xffff
	JA   saturate
after_hist:
	CMPL DX, $128
	JB   check_zero_run
next:
	DECQ DI
	JLE  done_normal
	CMPQ SI, R9
	JLE  rolling
	JMP  done_normal

check_zero_run:
	CMPQ DI, $1
	JG   ret_zero_run
	JMP  next

multiply:
	IMULL R10, CX
	ADDL  CX, DX
	JMP   check_sat

clamp_k:
	MOVL R11, R13
	JMP  after_k

saturate:
	MOVL $0xffff, DX
	JMP  after_hist

small_k:
	CMPL R12, $2
	SBBQ $0, SI                   // suffix < 2 consumes one fewer bit
	CMPL R12, $1
	ADCL $0, CX                   // use max(1, suffix) for the value
	JMP  advance

short_suffix:
	DECQ SI
	SUBL R12, CX
	INCL CX
	JMP  advance

escape:
	// An escape can consume 34 bits. Start over at its end instead
	// of assuming that BX also contains the following code.
	MOVL  DX, AX
	IMULL R10, AX
	SHRL  $9, AX
	SUBL  AX, DX
	SHLQ  $9, R12
	MOVQ  bps+32(FP), AX
	MOVL  $64, CX
	SUBL  AX, CX
	SHRXQ CX, R12, BX
	LEAQ  9(SI)(AX*1), SI
	CMPL  BX, $0xffff
	JA    escape_sat
	IMULL R10, BX
	ADDL  BX, DX
	CMPL  DX, $128
	JAE   escape_next
	CMPQ  DI, $1
	JG    ret_zero_run
	JMP   escape_next

escape_sat:
	MOVL $0xffff, DX
escape_next:
	DECQ DI
	JLE  done_normal
	CMPQ SI, R9
	JLE  reload
	JMP  done_normal

	// Scalar loop for bps > 25 or limit > 14.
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

	MOVL  BX, AX
	IMULL R10, BX
	SUBL  R15, AX
	DECL  AX
	ADDL  BX, DX
	CMPL  AX, $0xffff
	JA    sat_hist_s1

after_hist_s1:
	CMPL DX, $128
	JB   check_zero_run_s1

next_iter_s1:
	DECQ DI
	JLE  done_normal
	CMPQ SI, R9
	JLE  loop1

done_normal:
	MOVQ SI, outPos+56(FP)
	MOVQ DI, outRem+64(FP)
	MOVL DX, outHistory+72(FP)
	MOVB $0, zeroRun+76(FP)
	RET

ret_zero_run:
	MOVQ SI, outPos+56(FP)
	MOVQ DI, outRem+64(FP)
	MOVL DX, outHistory+72(FP)
	MOVB $1, zeroRun+76(FP)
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
	MOVQ  bps+32(FP), AX
	MOVL  $64, CX
	SUBL  AX, CX
	SHRXQ CX, BX, BX
	LEAQ  9(SI)(AX*1), SI
	CMPL  BX, $0xffff
	JA    sat_hist_s1
	IMULL R10, BX
	ADDL  BX, DX
	JMP   after_hist_s1
