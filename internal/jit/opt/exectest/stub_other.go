//go:build !moejs_jit || (!amd64 && !arm64)

package exectest

// Hosts without a trampoline: regions can be compiled, not run.
const Runnable = false

func enter(code uintptr, frames *Value, ctx *Ctx) uint64 {
	panic("exectest: no trampoline on this host")
}

func exitStubAddr() uintptr { return 0 }
