//go:build moejs_jit && (linux || darwin) && (amd64 || arm64)

package execmem

import "syscall"

func mprotect(mem []byte, prot int) error { return syscall.Mprotect(mem, prot) }
