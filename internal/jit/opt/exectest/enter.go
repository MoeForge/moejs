//go:build moejs_jit && (amd64 || arm64)

package exectest

import _ "unsafe" // for go:linkname

// Runnable reports whether regions can be run here (the trampoline is
// built only with the moejs_jit tag on amd64 and arm64).
const Runnable = true

// enter jumps into code with the test convention: masm.Frame =
// &frames[0], masm.Ctx = ctx (R12 and R13 on amd64, X19 and X20 on
// arm64). Native code leaves through the exit stub, which returns the
// exit word.
//
//go:noescape
func enter(code uintptr, frames *Value, ctx *Ctx) uint64

// exitStubAddr is the address of the exit stub.
func exitStubAddr() uintptr
