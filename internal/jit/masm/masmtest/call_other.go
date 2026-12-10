//go:build !moejs_jit || !(amd64 || arm64)

package masmtest

const trampoline = false

func call(code uintptr, st *State) { panic("masmtest: no trampoline on this architecture") }
