//go:build moejs_jit

#include "textflag.h"

#define ctxBase 64

// func enter(code uintptr, frames *Value, ctx *Ctx) uint64
//
// The masm registers Frame and Ctx are X19 and X20 on arm64
// (internal/jit/arm64 regMap); both are callee-saved in the platform ABI
// but Go's ABI0 treats every register but g (X28), the frame pointer
// (X29) and SP as clobbered by a call, so enter saves nothing else. The
// region never writes X18, X27, X28, X29, X30 or SP. NOFRAME: native code
// runs with SP as it is here; it leaves only through exitStub, which
// stores the exit word as enter's result and returns to enter's caller
// through the link register, which nothing between changed.
TEXT ·enter(SB), NOSPLIT|NOFRAME, $0-32
	MOVD	frames+8(FP), R19
	MOVD	ctx+16(FP), R20
	MOVD	R19, ctxBase(R20)
	MOVD	code+0(FP), R16
	JMP	(R16)

// exitStub: reached by a jump from native code with SP and the link
// register as at enter. Returns the exit word (ctx.Exit) to enter's
// caller.
TEXT ·exitStub(SB), NOSPLIT|NOFRAME, $0-32
	MOVD	0(R20), R16
	MOVD	R16, ret+24(FP)
	RET

// func exitStubAddr() uintptr
TEXT ·exitStubAddr(SB), NOSPLIT, $0-8
	MOVD	$·exitStub(SB), R16
	MOVD	R16, ret+0(FP)
	RET
