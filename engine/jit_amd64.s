//go:build moejs_jit && amd64

#include "textflag.h"

// The two assembly functions of the JIT. Neither writes SP by hand.

// func jitEnter(code uintptr, frames *Value, ctx *jitCtx) uint64
//
// NOFRAME: native code runs with SP exactly as it is here, so 0(SP) is the
// return address into the Go caller and the argument slots are the
// caller's. R12 (masm.Frame) = frames + ctx.frame, R13 (masm.Ctx) = ctx;
// ctx.base = frames and ctx.rec becomes absolute (frames + ctx.rec).
// Native code leaves through jitExitStub, which returns to the caller.
// R14 (g) and X15 are never written by native code (masm's contract).
TEXT ·jitEnter(SB), NOSPLIT|NOFRAME, $0-32
	MOVQ	frames+8(FP), R12
	MOVQ	ctx+16(FP), R13
	MOVQ	R12, 16(R13)
	MOVQ	32(R13), AX
	ADDQ	R12, AX
	MOVQ	AX, 32(R13)
	ADDQ	24(R13), R12
	MOVQ	code+0(FP), AX
	JMP	AX

// func jitExitStub(code uintptr, frames *Value, ctx *jitCtx) uint64
//
// Reached by a jump from native code with SP as jitEnter left it: the
// return address and the result slot are jitEnter's, so the RET goes back
// to jitEnter's Go caller with the result 1. Declared with jitEnter's
// signature so that ret+24(FP) is jitEnter's result slot.
TEXT ·jitExitStub(SB), NOSPLIT|NOFRAME, $0-32
	MOVQ	$1, ret+24(FP)
	RET

// func jitReturnStub(code uintptr, frames *Value, ctx *jitCtx) uint64
//
// As jitExitStub, returning 0: the session's first frame returned, to
// here (its record's return address), with its result in AX:DX
// (masm.R0:R1) and R12 at frames[0] (the Ret template), where the result
// goes (stack memory: no write barrier).
TEXT ·jitReturnStub(SB), NOSPLIT|NOFRAME, $0-32
	MOVQ	AX, 0(R12)
	MOVQ	DX, 8(R12)
	MOVQ	$0, ret+24(FP)
	RET

// func jitCopyNoWB(dst, src *Value, n int, wb uintptr) bool
//
// Copies the n >= 1 Values at src to dst with plain 16-byte moves and
// returns true while the write barrier is off (the byte at wb, the
// runtime's flag), else copies nothing and returns false. Assembly is
// never preempted asynchronously and this function makes no call, so the
// collector cannot start marking between the test and the stores.
TEXT ·jitCopyNoWB(SB), NOSPLIT, $0-33
	MOVQ	wb+24(FP), AX
	CMPB	(AX), $0
	JNE	barrier
	MOVQ	dst+0(FP), DI
	MOVQ	src+8(FP), SI
	MOVQ	n+16(FP), CX
loop:
	MOVUPS	(SI), X0
	MOVUPS	X0, (DI)
	ADDQ	$16, SI
	ADDQ	$16, DI
	DECQ	CX
	JNZ	loop
	MOVB	$1, ret+32(FP)
	RET
barrier:
	MOVB	$0, ret+32(FP)
	RET

// func jitStubAddrs() (exit, ret uintptr)
TEXT ·jitStubAddrs(SB), NOSPLIT, $0-16
	LEAQ	·jitExitStub(SB), AX
	MOVQ	AX, exit+0(FP)
	LEAQ	·jitReturnStub(SB), AX
	MOVQ	AX, ret+8(FP)
	RET
