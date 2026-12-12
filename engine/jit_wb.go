//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"unsafe"

	"github.com/MoeForge/moejs/internal/jit/masm"
)

// The buffered barrier. While the collector
// marks, B1 makes natively the heap pointer stores that overwrite no
// pointer (a nil pointer word: a scalar, an empty slot, a fresh object's
// field), whose write barrier is only shade(ptr), and logs ptr in the
// session's barrier log: pointer words in the session's frame array
// struct, right below frames[0] (jitArr), which the collector scans with
// the frames. The session flushes the log at every exit: Go stores nil over
// each logged word through a pointer the compiler cannot see is on the
// stack, so Go's write barrier shades the word. A store that would
// overwrite a pointer still leaves through its convention-6 exit, as does
// every logging site when the log is full. MOEJS_JIT_WBEXIT=1 lowers
// every site as convention 6 does; tier D keeps convention 6.
//
// Why it is correct. For a store whose overwritten word is nil, Go's
// barrier (mbarrier.go, writePointer) reduces to shade(ptr), needed only
// while the storing goroutine's stack is grey. From the store until its
// flush, ptr sits in the log, a pointer slot of a stack object that the
// collector scans with the frames: if the stack is grey at the store, it
// is scanned before marking ends, and that scan finds ptr in the log or
// the flush has shaded it already (the barrier flag changes only with the
// world stopped, after every stack is scanned); if the stack is black,
// nothing needs shading. Safe points between the store and the flush are
// harmless: ptr is either in a slot the collector scans or shaded. A store
// that would delete a pointer must shade the old word before any safe
// point, which native code cannot arrange (every Go function's entry
// outside the runtime is an async safe point), so it takes its exit. The
// overwritten words are nil because each logging site tests them (store
// templates, SetEnv, ArrayPush past the length), because a pooled object
// is taken once and is fresh, or because an add replaces the shape S0 with
// S1, whose parent is S0, so S0 stays reachable from S1. The log's words
// are valid pointers or nil at every safe point; nested sessions have logs
// of their own; stack moves copy the log with the frames (jitEnter
// rewrites ctx.base). TestJITBarrierStress and bench/scripts/
// jit_gcmatrix.sh check it under GOGC=1 with gccheckmark.

// The log's size in pointer words, by the session's array: 8 for
// jitFramesS and 16 for jitFramesM (code that makes no native call, whose
// sessions are many and short: Go zeroes the log with the array at each
// one, 64 bytes per 7 instructions), 32 for the arrays of code that calls
// natively and runs long (jitFramesC, L, X).
const (
	jitWBLogS = 8
	jitWBLogM = 16
	jitWBLog  = 32
)

// jitWBLogFor is the size of the log below a session's array of n
// Values (jitSessionS ..).
func jitWBLogFor(n int) int {
	switch n {
	case jitFramesS:
		return jitWBLogS
	case jitFramesM:
		return jitWBLogM
	}
	return jitWBLog
}

// jitArr is a session's frame array (f) with its barrier log (log, an
// array of unsafe.Pointer) right below f[0]: one stack object, which the
// collector scans whenever the frames slice that points into it is live,
// as the session's is throughout. The log fills down from f[0]: word j
// (0, 1, ...) is at &f[0] - 8*(j+1), whatever the log's size.
type jitArr[Log, F any] struct {
	log Log
	f   F
}

type (
	jitArrS = jitArr[[jitWBLogS]unsafe.Pointer, [jitFramesS]Value]
	jitArrM = jitArr[[jitWBLogM]unsafe.Pointer, [jitFramesM]Value]
	jitArrC = jitArr[[jitWBLog]unsafe.Pointer, [jitFramesC]Value]
	jitArrL = jitArr[[jitWBLog]unsafe.Pointer, [jitFramesL]Value]
	jitArrX = jitArr[[jitWBLog]unsafe.Pointer, [jitFramesX]Value]
)

// Each log ends right at its array (no padding between).
var (
	_ [0]struct{} = [unsafe.Offsetof(jitArrS{}.f) - 8*jitWBLogS]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(jitArrM{}.f) - 8*jitWBLogM]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(jitArrC{}.f) - 8*jitWBLog]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(jitArrL{}.f) - 8*jitWBLog]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(jitArrX{}.f) - 8*jitWBLog]struct{}{}
)

// jitWBFlush applies the n words of the barrier log below f (a session's
// &frames[0]): it stores nil over each through a pointer the compiler
// cannot prove is on the stack, so that each store runs Go's write
// barrier, which records (and so shades, while the collector marks) the
// word it overwrites. Not inlined: inlined into the session, the compiler
// could see the stack address and leave the barrier out.
//
//go:noinline
func jitWBFlush(f *Value, n uint64) {
	for i := uint64(1); i <= n; i++ {
		*(*unsafe.Pointer)(unsafe.Add(unsafe.Pointer(f), -8*int(i))) = nil
	}
	if jitCfg.stats {
		jitStats.wbFlushes.Add(1)
		jitStats.wbWords.Add(int64(n))
	}
}

// jitWBBuffered reports whether B1 logs its stores while the collector
// marks (MOEJS_JIT_WBEXIT is not 1).
func jitWBBuffered() bool { return !jitCfg.wbExit }

// wbReserve reserves n words of the session's barrier log for the
// pointers a template stores while the collector marks, and leaves in t
// minus the count of words in use after them (the words go at wbAt(x, t,
// n, i) with x = ctx.base, L.wbBase). It is a guard: when the log has no
// room (or the session has none) it branches to full, with nothing done.
// The caller writes all n words before the instruction ends.
func (L *Lower) wbReserve(t masm.Reg, n int, full masm.Label) {
	a := L.A
	a.Load(w64, t, L.Ctx(jitCtxWBN))
	a.AddImm(w64, t, t, int64(n))
	a.BranchCmpMem(masm.Below, w64, L.Ctx(jitCtxWBMax), t, full)
	a.Store(w64, L.Ctx(jitCtxWBN), t)
	a.Neg(w64, t, t)
}

// wbBase loads into x the base the log's words are addressed from
// (ctx.base: &frames[0] as of the last entry).
func (L *Lower) wbBase(x masm.Reg) {
	L.A.Load(w64, x, L.Ctx(jitCtxBase))
}

// wbAt is the address of word i of the n that wbReserve reserved, t
// being minus the count of words in use after them and x the log's base
// (wbBase): with c that count, word c-n+i, at x - 8*(c-n+i+1).
func wbAt(x, t masm.Reg, n, i int) masm.Addr {
	return masm.MemIdx(x, t, 8, int32(8*(n-1-i)))
}
