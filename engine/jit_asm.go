//go:build moejs_jit && (amd64 || arm64)

package engine

import "unsafe"

// The Go side of jit_amd64.s and jit_arm64.s and the runtime state native
// code reads.

// jitEnter enters native code at code with masm.Frame = frames +
// ctx.frame and masm.Ctx = ctx (jit_amd64.s, jit_arm64.s). It returns 1
// when native code left through an exit (jitExitStub; ctx.exit and
// ctx.site say why) and 0 when the session's frame returned
// (jitReturnStub: the result is in frames[0]). frames must be the session's array on the goroutine stack:
// native code stores into it without write barriers.
//
//go:noescape
func jitEnter(code uintptr, frames *Value, ctx *jitCtx) uint64

// jitExitStub and jitReturnStub are reached only by jumps from native code;
// they are declared for their addresses (jitStubAddrs) and for vet.
//
//go:noescape
func jitExitStub(code uintptr, frames *Value, ctx *jitCtx) uint64

//go:noescape
func jitReturnStub(code uintptr, frames *Value, ctx *jitCtx) uint64

func jitStubAddrs() (exit, ret uintptr)

// jitCopyNoWB copies the n >= 1 Values at src to dst without write
// barriers and returns true while the collector does not mark (wb is
// jitWBAddr), else copies nothing and returns false (jit_amd64.s,
// jit_arm64.s).
//
//go:noescape
func jitCopyNoWB(dst, src *Value, n int, wb uintptr) bool

// jitWriteBarrier is the runtime's write barrier flag, set while the
// collector marks; the runtime publishes it by linkname
// (go.dev/issue/67401). Native code tests its first byte before every heap
// pointer store (convention 6, Lower.BranchWB).
//
//go:linkname jitWriteBarrier runtime.writeBarrier
var jitWriteBarrier struct {
	enabled bool
	pad     [3]byte
	alignme uint64
}

// The addresses every context holds.
var (
	jitExitAddr, jitRetAddr = jitStubAddrs()
	jitWBAddr               = uintptr(unsafe.Pointer(&jitWriteBarrier.enabled))
)
