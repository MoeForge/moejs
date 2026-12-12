//go:build moejs_jit

#include "textflag.h"
#include "funcdata.h"

#define ctxBase 64

// func enter(code uintptr, frames *Value, ctx *Ctx) uint64
//
// NOFRAME: native code runs with SP as it is here, so the return address
// at 0(SP) is the Go caller's and the result slot ret+24(FP) is the Go
// caller's. R12 = frames, R13 = ctx. Native code never calls Go and
// leaves only through exitStub, which stores the exit word and returns.
TEXT ·enter(SB), NOSPLIT|NOFRAME, $0-32
	MOVQ	frames+8(FP), R12
	MOVQ	ctx+16(FP), R13
	MOVQ	R12, ctxBase(R13)
	MOVQ	code+0(FP), AX
	JMP	AX

// exitStub: reached by JMP from native code with SP as at enter. Returns
// the exit word (ctx.Exit) to enter's Go caller. BP is restored from the
// frame pointer chain's view: native code never touches BP here (the
// allocator does not hand it out).
TEXT ·exitStub(SB), NOSPLIT|NOFRAME, $0-32
	MOVQ	0(R13), AX
	MOVQ	AX, ret+24(FP)
	XORPS	X15, X15
	RET

// func exitStubAddr() uintptr
TEXT ·exitStubAddr(SB), NOSPLIT, $0-8
	LEAQ	·exitStub(SB), AX
	MOVQ	AX, ret+0(FP)
	RET
