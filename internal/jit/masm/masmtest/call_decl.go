//go:build moejs_jit && (amd64 || arm64)

package masmtest

const trampoline = true

// call loads the registers from st, calls code and stores them back.
//
//go:noescape
func call(code uintptr, st *State)
