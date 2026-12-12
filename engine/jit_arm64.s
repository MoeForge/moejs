//go:build moejs_jit && arm64

#include "textflag.h"

// The arm64 versions of jit_amd64.s's functions, in the same shapes. None
// writes RSP: native code runs on the Go caller's stack pointer and never
// touches it (masm's arm64 contract), so the argument and result slots
// stay where jitEnter found them. Native code never names X18 (platform),
// X27 (the Go assembler's temporary), X28 (g), X29 (the frame pointer)
// or X30: the link register keeps jitEnter's return address into its Go
// caller until jitExitStub or jitReturnStub returns through it.

// func jitEnter(code uintptr, frames *Value, ctx *jitCtx) uint64
//
// NOFRAME: R30 is the return address into the Go caller and the argument
// slots are the caller's (arg+0(FP) is 8(RSP)). R19 (masm.Frame) =
// frames + ctx.frame, R20 (masm.Ctx) = ctx; ctx.base = frames and ctx.rec
// becomes absolute (frames + ctx.rec). Native code leaves through
// jitExitStub, which returns to the caller.
TEXT ·jitEnter(SB), NOSPLIT|NOFRAME, $0-32
	MOVD	frames+8(FP), R19
	MOVD	ctx+16(FP), R20
	MOVD	R19, 16(R20)
	MOVD	32(R20), R0
	ADD	R19, R0, R0
	MOVD	R0, 32(R20)
	MOVD	24(R20), R0
	ADD	R0, R19, R19
	MOVD	code+0(FP), R0
	JMP	(R0)

// func jitExitStub(code uintptr, frames *Value, ctx *jitCtx) uint64
//
// Reached by a jump from native code with RSP and R30 as jitEnter left
// them: the RET goes back to jitEnter's Go caller with the result 1 in
// jitEnter's result slot (declared with jitEnter's signature so that
// ret+24(FP) is that slot).
TEXT ·jitExitStub(SB), NOSPLIT|NOFRAME, $0-32
	MOVD	$1, R0
	MOVD	R0, ret+24(FP)
	RET

// func jitReturnStub(code uintptr, frames *Value, ctx *jitCtx) uint64
//
// As jitExitStub, returning 0: the session's first frame returned, to
// here (its record's return address), with its result in R0:R1
// (masm.R0:R1) and R19 at frames[0] (the Ret template), where the result
// goes (stack memory: no write barrier).
TEXT ·jitReturnStub(SB), NOSPLIT|NOFRAME, $0-32
	MOVD	R0, 0(R19)
	MOVD	R1, 8(R19)
	MOVD	ZR, ret+24(FP)
	RET

// func jitCopyNoWB(dst, src *Value, n int, wb uintptr) bool
//
// Copies the n >= 1 Values at src to dst with plain 16-byte moves (LDP,
// STP) and returns true while the write barrier is off (the byte at wb,
// the runtime's flag), else copies nothing and returns false. Assembly is
// never preempted asynchronously and this function makes no call, so the
// collector cannot start marking (a stop of the world, which this
// goroutine would have to reach a safe point for) between the test and
// the stores.
TEXT ·jitCopyNoWB(SB), NOSPLIT, $0-33
	MOVD	wb+24(FP), R0
	MOVBU	(R0), R0
	CBNZ	R0, barrier
	MOVD	dst+0(FP), R0
	MOVD	src+8(FP), R1
	MOVD	n+16(FP), R2
loop:
	LDP.P	16(R1), (R3, R4)
	STP.P	(R3, R4), 16(R0)
	SUBS	$1, R2, R2
	BNE	loop
	MOVD	$1, R0
	MOVB	R0, ret+32(FP)
	RET
barrier:
	MOVB	ZR, ret+32(FP)
	RET

// func jitStubAddrs() (exit, ret uintptr)
TEXT ·jitStubAddrs(SB), NOSPLIT, $0-16
	MOVD	$·jitExitStub(SB), R0
	MOVD	R0, exit+0(FP)
	MOVD	$·jitReturnStub(SB), R0
	MOVD	R0, ret+8(FP)
	RET
