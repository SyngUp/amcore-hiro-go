//go:build amd64 && !purego

#include "textflag.h"

// func ac3XGETBV(ecxArg uint32) (eax, edx uint32)
TEXT ·ac3XGETBV(SB), NOSPLIT, $0-16
	MOVL ecxArg+0(FP), CX
	XGETBV
	MOVL AX, eax+8(FP)
	MOVL DX, edx+12(FP)
	RET

// Constants for ETSI TS 102 366 AC-3 / E-AC-3 CRC-16:
//   P(x) = x^16 + x^15 + x^2 + 1 (0x18005), MSB-first, init 0x0000.
//
// Each 16-byte folding constant stores:
//   low  64 bits: x^D      mod P(x)
//   high 64 bits: x^(D+64) mod P(x)

// 16-byte reverse mask for big-endian polynomial bit order.
DATA ·ac3BswapMask+0(SB)/8, $0x08090a0b0c0d0e0f
DATA ·ac3BswapMask+8(SB)/8, $0x0001020304050607
GLOBL ·ac3BswapMask(SB), RODATA|NOPTR, $16

// 48-byte shift table for PSHUFB tail alignment:
//   [0..15]  = 0x80 (zero)
//   [16..31] = 0..15 (identity)
//   [32..47] = 0x80 (zero)
DATA ·ac3ShufShift+0(SB)/8,  $0x8080808080808080
DATA ·ac3ShufShift+8(SB)/8,  $0x8080808080808080
DATA ·ac3ShufShift+16(SB)/8, $0x0706050403020100
DATA ·ac3ShufShift+24(SB)/8, $0x0f0e0d0c0b0a0908
DATA ·ac3ShufShift+32(SB)/8, $0x8080808080808080
DATA ·ac3ShufShift+40(SB)/8, $0x8080808080808080
GLOBL ·ac3ShufShift(SB), RODATA|NOPTR, $48

// 32-byte low-bytes mask: [0..15] = 0xFF, [16..31] = 0x00.
// Loading at offset (16 - r) keeps the low r bytes and zeroes bytes r..15.
DATA ·ac3LowBytesMask+0(SB)/8,  $0xffffffffffffffff
DATA ·ac3LowBytesMask+8(SB)/8,  $0xffffffffffffffff
DATA ·ac3LowBytesMask+16(SB)/8, $0x0000000000000000
DATA ·ac3LowBytesMask+24(SB)/8, $0x0000000000000000
GLOBL ·ac3LowBytesMask(SB), RODATA|NOPTR, $32

// Folding constants: (x^D mod P, x^(D+64) mod P).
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

DATA ·ac3K1024+0(SB)/8, $0x0000000000000016
DATA ·ac3K1024+8(SB)/8, $0x0000000000009763
GLOBL ·ac3K1024(SB), RODATA|NOPTR, $16

DATA ·ac3K1536+0(SB)/8, $0x000000000000965b
DATA ·ac3K1536+8(SB)/8, $0x000000000000bdf1
GLOBL ·ac3K1536(SB), RODATA|NOPTR, $16

DATA ·ac3K2048+0(SB)/8, $0x0000000000000114
DATA ·ac3K2048+8(SB)/8, $0x0000000000000546
GLOBL ·ac3K2048(SB), RODATA|NOPTR, $16

// 64-byte lane-wise folding constants for reducing 512-bit Z0 -> 128-bit X0:
// lane 0: k384, lane 1: k256, lane 2: k128, lane 3: 0.
DATA ·ac3K512to128+0(SB)/8,  $0x000000000000926f
DATA ·ac3K512to128+8(SB)/8,  $0x0000000000004aaa
DATA ·ac3K512to128+16(SB)/8, $0x0000000000008011
DATA ·ac3K512to128+24(SB)/8, $0x0000000000009323
DATA ·ac3K512to128+32(SB)/8, $0x0000000000000106
DATA ·ac3K512to128+40(SB)/8, $0x0000000000001666
DATA ·ac3K512to128+48(SB)/8, $0x0000000000000000
DATA ·ac3K512to128+56(SB)/8, $0x0000000000000000
GLOBL ·ac3K512to128(SB), RODATA|NOPTR, $64

// 128-bit -> 64-bit reduction constants: lo = x^64 mod P, hi = x^80 mod P.
DATA ·ac3KRed+0(SB)/8, $0x0000000000008113
DATA ·ac3KRed+8(SB)/8, $0x0000000000008663
GLOBL ·ac3KRed(SB), RODATA|NOPTR, $16

// Barrett reduction constants: lo = floor(x^64 / P), hi = P(x) = 0x18005.
DATA ·ac3MuPoly+0(SB)/8, $0x0001fffbffe7ffaf
DATA ·ac3MuPoly+8(SB)/8, $0x0000000000018005
GLOBL ·ac3MuPoly(SB), RODATA|NOPTR, $16

// func ac3CRC16PCLMUL(data []byte) uint16
// Requires: SSE2 + SSSE3 + PCLMULQDQ, len(data) >= 16.
TEXT ·ac3CRC16PCLMUL(SB), NOSPLIT, $0-26
	MOVQ  data_base+0(FP), SI
	MOVQ  data_len+8(FP), CX
	MOVOU ·ac3BswapMask(SB), X15

	CMPQ CX, $64
	JL   pcl_init16

	// Load initial 4x16 = 64 bytes in big-endian polynomial order.
	MOVOU  0(SI), X0
	MOVOU  16(SI), X1
	MOVOU  32(SI), X2
	MOVOU  48(SI), X3
	PSHUFB X15, X0
	PSHUFB X15, X1
	PSHUFB X15, X2
	PSHUFB X15, X3
	ADDQ   $64, SI
	SUBQ   $64, CX

	CMPQ CX, $64
	JL   pcl_fold4to1

	MOVOU ·ac3K512(SB), X14

pcl_loop64:
	MOVOU  0(SI), X8
	MOVOU  16(SI), X9
	MOVOU  32(SI), X10
	MOVOU  48(SI), X11
	MOVOA  X0, X4
	MOVOA  X1, X5
	MOVOA  X2, X6
	MOVOA  X3, X7

	PSHUFB X15, X8
	PSHUFB X15, X9
	PSHUFB X15, X10
	PSHUFB X15, X11

	PCLMULQDQ $0x11, X14, X4
	PCLMULQDQ $0x00, X14, X0
	PCLMULQDQ $0x11, X14, X5
	PCLMULQDQ $0x00, X14, X1
	PCLMULQDQ $0x11, X14, X6
	PCLMULQDQ $0x00, X14, X2
	PCLMULQDQ $0x11, X14, X7
	PCLMULQDQ $0x00, X14, X3

	PXOR X4, X0
	PXOR X5, X1
	PXOR X6, X2
	PXOR X7, X3
	PXOR X8, X0
	PXOR X9, X1
	PXOR X10, X2
	PXOR X11, X3

	ADDQ $64, SI
	SUBQ $64, CX
	CMPQ CX, $64
	JGE  pcl_loop64

pcl_fold4to1:
	// Parallel tree fold: X0*k384 ^ X1*k256 ^ X2*k128 ^ X3 -> X0.
	MOVOU ·ac3K384(SB), X12
	MOVOU ·ac3K256(SB), X13
	MOVOU ·ac3K128(SB), X14

	MOVOA X0, X4
	MOVOA X1, X5
	MOVOA X2, X6
	PCLMULQDQ $0x11, X12, X4
	PCLMULQDQ $0x00, X12, X0
	PCLMULQDQ $0x11, X13, X5
	PCLMULQDQ $0x00, X13, X1
	PCLMULQDQ $0x11, X14, X6
	PCLMULQDQ $0x00, X14, X2

	PXOR X4, X0
	PXOR X5, X1
	PXOR X6, X2
	PXOR X1, X0
	PXOR X2, X0
	PXOR X3, X0
	JMP  pcl_rem16

pcl_init16:
	MOVOU  0(SI), X0
	PSHUFB X15, X0
	ADDQ   $16, SI
	SUBQ   $16, CX
	MOVOU  ·ac3K128(SB), X14

pcl_rem16:
	CMPQ CX, $16
	JL   pcl_tail

pcl_loop16:
	MOVOU     0(SI), X4
	PSHUFB    X15, X4
	MOVOA     X0, X1
	PCLMULQDQ $0x11, X14, X1
	PCLMULQDQ $0x00, X14, X0
	PXOR      X1, X0
	PXOR      X4, X0
	ADDQ      $16, SI
	SUBQ      $16, CX
	CMPQ      CX, $16
	JGE       pcl_loop16

pcl_tail:
	TESTQ CX, CX
	JZ    pcl_reduce

	// Zero-scalar tail fold for 1 <= CX <= 15 remaining bytes:
	// Overlapping load of final 16 bytes at (SI + CX - 16) is safe since len >= 16.
	MOVOU  -16(SI)(CX*1), X4
	PSHUFB X15, X4
	MOVQ   $16, DX
	SUBQ   CX, DX // DX = 16 - r

	LEAQ  ·ac3LowBytesMask(SB), R8
	MOVOU (R8)(DX*1), X3
	PAND  X3, X4 // X4 = L_tail (low r bytes)

	LEAQ   ·ac3ShufShift(SB), R9
	MOVOA  X0, X1
	MOVOU  16(R9)(DX*1), X3
	PSHUFB X3, X1 // X1 = V_out = V >> (16 - r) bytes
	MOVOU  (R9)(DX*1), X3
	PSHUFB X3, X0 // X0 = V_stay << r bytes
	PXOR   X4, X0 // X0 = W = (V_stay << r) ^ L_tail

	MOVOA     X1, X2
	PCLMULQDQ $0x11, X14, X1
	PCLMULQDQ $0x00, X14, X2
	PXOR      X2, X1
	PXOR      X1, X0

pcl_reduce:
	// 128-bit V -> 16-bit CRC: compute (V(x) * x^16) mod P(x) in 4 CLMULs.
	MOVOU ·ac3KRed(SB), X13
	MOVOU ·ac3MuPoly(SB), X12

	// Step 1: T = clmul(V_hi, x^80 mod P) ^ (V_lo << 16).
	MOVQ      X0, X1
	PSLLDQ    $2, X1
	PCLMULQDQ $0x11, X13, X0
	PXOR      X1, X0

	// Step 2: S = clmul(T_hi, x^64 mod P) ^ T_lo (strictly <= 64 bits).
	MOVOA     X0, X1
	PCLMULQDQ $0x01, X13, X1
	PXOR      X1, X0

	// Step 3: Q = clmul(S >> 16, mu) >> 48.
	MOVQ      X0, X1
	PSRLQ     $16, X1
	PCLMULQDQ $0x00, X12, X1
	PSRLDQ    $6, X1

	// Step 4: R = (S ^ clmul(Q, P)) & 0xFFFF.
	PCLMULQDQ $0x10, X12, X1
	PXOR      X1, X0
	MOVQ      X0, AX
	MOVW      AX, ret+24(FP)
	RET

// func ac3CRC16VPCLMUL(data []byte) uint16
// Requires: AVX-512F + AVX-512BW + AVX-512VL + AVX-512VPCLMULQDQ, len(data) >= 64.
TEXT ·ac3CRC16VPCLMUL(SB), NOSPLIT, $0-26
	MOVQ            data_base+0(FP), SI
	MOVQ            data_len+8(FP), CX
	VBROADCASTI32X4 ·ac3BswapMask(SB), Z15

	CMPQ CX, $256
	JL   vpcl_init64

	// Load initial 4x64 = 256 bytes in big-endian polynomial order per 128-bit lane.
	VMOVDQU64 0(SI), Z0
	VMOVDQU64 64(SI), Z1
	VMOVDQU64 128(SI), Z2
	VMOVDQU64 192(SI), Z3
	VPSHUFB   Z15, Z0, Z0
	VPSHUFB   Z15, Z1, Z1
	VPSHUFB   Z15, Z2, Z2
	VPSHUFB   Z15, Z3, Z3
	ADDQ      $256, SI
	SUBQ      $256, CX

	CMPQ CX, $256
	JL   vpcl_fold4to1

	VBROADCASTI32X4 ·ac3K2048(SB), Z14

vpcl_loop256:
	VMOVDQU64  0(SI), Z4
	VMOVDQU64  64(SI), Z5
	VMOVDQU64  128(SI), Z6
	VMOVDQU64  192(SI), Z7
	VPSHUFB    Z15, Z4, Z4
	VPSHUFB    Z15, Z5, Z5
	VPSHUFB    Z15, Z6, Z6
	VPSHUFB    Z15, Z7, Z7

	VPCLMULQDQ $0x11, Z14, Z0, Z8
	VPCLMULQDQ $0x00, Z14, Z0, Z0
	VPCLMULQDQ $0x11, Z14, Z1, Z9
	VPCLMULQDQ $0x00, Z14, Z1, Z1
	VPCLMULQDQ $0x11, Z14, Z2, Z10
	VPCLMULQDQ $0x00, Z14, Z2, Z2
	VPCLMULQDQ $0x11, Z14, Z3, Z11
	VPCLMULQDQ $0x00, Z14, Z3, Z3

	VPTERNLOGQ $0x96, Z8, Z4, Z0
	VPTERNLOGQ $0x96, Z9, Z5, Z1
	VPTERNLOGQ $0x96, Z10, Z6, Z2
	VPTERNLOGQ $0x96, Z11, Z7, Z3

	ADDQ $256, SI
	SUBQ $256, CX
	CMPQ CX, $256
	JGE  vpcl_loop256

vpcl_fold4to1:
	// Fold 4x512 -> 1x512: Z0*k1536 ^ Z1*k1024 ^ Z2*k512 ^ Z3 -> Z0.
	VBROADCASTI32X4 ·ac3K1536(SB), Z12
	VBROADCASTI32X4 ·ac3K1024(SB), Z13
	VBROADCASTI32X4 ·ac3K512(SB), Z14

	VPCLMULQDQ $0x11, Z12, Z0, Z8
	VPCLMULQDQ $0x00, Z12, Z0, Z0
	VPCLMULQDQ $0x11, Z13, Z1, Z9
	VPCLMULQDQ $0x00, Z13, Z1, Z1
	VPCLMULQDQ $0x11, Z14, Z2, Z10
	VPCLMULQDQ $0x00, Z14, Z2, Z2

	VPTERNLOGQ $0x96, Z8, Z0, Z3
	VPTERNLOGQ $0x96, Z9, Z1, Z3
	VPTERNLOGQ $0x96, Z10, Z2, Z3
	VMOVDQA64  Z3, Z0
	JMP        vpcl_rem64_check

vpcl_init64:
	VMOVDQU64 0(SI), Z0
	VPSHUFB   Z15, Z0, Z0
	ADDQ      $64, SI
	SUBQ      $64, CX
	CMPQ      CX, $64
	JL        vpcl_fold512to128
	VBROADCASTI32X4 ·ac3K512(SB), Z14
	JMP       vpcl_loop64

vpcl_rem64_check:
	CMPQ CX, $64
	JL   vpcl_fold512to128

vpcl_loop64:
	VMOVDQU64  0(SI), Z4
	VPSHUFB    Z15, Z4, Z4
	VPCLMULQDQ $0x11, Z14, Z0, Z8
	VPCLMULQDQ $0x00, Z14, Z0, Z0
	VPTERNLOGQ $0x96, Z8, Z4, Z0
	ADDQ       $64, SI
	SUBQ       $64, CX
	CMPQ       CX, $64
	JGE        vpcl_loop64

vpcl_fold512to128:
	// Fold 4x128-bit lanes of Z0 -> single 128-bit X0 in 2 VPCLMULQDQ instructions.
	VMOVDQU64     ·ac3K512to128(SB), Z14
	VPCLMULQDQ    $0x11, Z14, Z0, Z1
	VPCLMULQDQ    $0x00, Z14, Z0, Z2
	VPXORQ        Z2, Z1, Z1
	VEXTRACTI64X4 $1, Z1, Y2
	VPXORQ        Y2, Y1, Y1
	VEXTRACTI128  $1, Y1, X2
	VEXTRACTI32X4 $3, Z0, X0
	VPTERNLOGQ    $0x96, X1, X2, X0

	VMOVDQU ·ac3K128(SB), X14
	CMPQ    CX, $16
	JL      vpcl_tail

vpcl_loop16:
	VMOVDQU    0(SI), X4
	VPSHUFB    X15, X4, X4
	VPCLMULQDQ $0x11, X14, X0, X1
	VPCLMULQDQ $0x00, X14, X0, X0
	VPTERNLOGQ $0x96, X1, X4, X0
	ADDQ       $16, SI
	SUBQ       $16, CX
	CMPQ       CX, $16
	JGE        vpcl_loop16

vpcl_tail:
	TESTQ CX, CX
	JZ    vpcl_reduce

	VMOVDQU -16(SI)(CX*1), X4
	VPSHUFB X15, X4, X4
	MOVQ    $16, DX
	SUBQ    CX, DX

	LEAQ  ·ac3LowBytesMask(SB), R8
	VPAND (R8)(DX*1), X4, X4

	LEAQ    ·ac3ShufShift(SB), R9
	VPSHUFB 16(R9)(DX*1), X0, X1
	VPSHUFB (R9)(DX*1), X0, X0
	VPXOR   X4, X0, X0

	VPCLMULQDQ $0x11, X14, X1, X2
	VPCLMULQDQ $0x00, X14, X1, X1
	VPTERNLOGQ $0x96, X2, X1, X0

vpcl_reduce:
	VMOVDQU ·ac3KRed(SB), X13
	VMOVDQU ·ac3MuPoly(SB), X12

	VMOVQ      X0, X1
	VPSLLDQ    $2, X1, X1
	VPCLMULQDQ $0x11, X13, X0, X0
	VPXOR      X1, X0, X0

	VPCLMULQDQ $0x01, X13, X0, X1
	VPXOR      X1, X0, X0

	VMOVQ      X0, X1
	VPSRLQ     $16, X1, X1
	VPCLMULQDQ $0x00, X12, X1, X1
	VPSRLDQ    $6, X1, X1

	VPCLMULQDQ $0x10, X12, X1, X1
	VPXOR      X1, X0, X0
	VMOVQ      X0, AX
	VZEROUPPER
	MOVW       AX, ret+24(FP)
	RET
