//go:build moejs_jit && (linux || darwin || freebsd) && arm64

#include "textflag.h"

// func syncICache(addr, n uintptr)
//
// CTR_EL0: DminLine = bits 19:16, IminLine = bits 3:0 (log2 of the line in
// words); IDC (bit 28) set means no data-cache clean is needed for
// coherence, DIC (bit 29) set means no instruction-cache invalidation.
// The loops follow the Arm ARM's "self-modifying code" sequence:
//
//	DC CVAU each D-line; DSB ISH; IC IVAU each I-line; DSB ISH; ISB
TEXT ·syncICache(SB), NOSPLIT, $0-16
	MOVD	addr+0(FP), R0
	MOVD	n+8(FP), R1
	ADD	R0, R1, R1		// end
	WORD	$0xd53b0022		// MRS CTR_EL0, R2
	// D-cache clean unless IDC
	TBNZ	$28, R2, dsync
	UBFX	$16, R2, $4, R3
	MOVD	$4, R4
	LSL	R3, R4, R4		// D line bytes
	SUB	$1, R4, R5
	BIC	R5, R0, R6		// first line
dloop:
	WORD	$0xd50b7b26		// DC CVAU, R6
	ADD	R4, R6, R6
	CMP	R1, R6
	BLO	dloop
dsync:
	WORD	$0xd5033b9f		// DSB ISH
	// I-cache invalidate unless DIC
	TBNZ	$29, R2, isync
	AND	$15, R2, R3
	MOVD	$4, R4
	LSL	R3, R4, R4		// I line bytes
	SUB	$1, R4, R5
	BIC	R5, R0, R6
iloop:
	WORD	$0xd50b7526		// IC IVAU, R6
	ADD	R4, R6, R6
	CMP	R1, R6
	BLO	iloop
	WORD	$0xd5033b9f		// DSB ISH
isync:
	WORD	$0xd5033fdf		// ISB
	RET

// func cacheType() uint64
TEXT ·cacheType(SB), NOSPLIT, $0-8
	WORD	$0xd53b0020		// MRS CTR_EL0, R0
	MOVD	R0, ret+0(FP)
	RET
