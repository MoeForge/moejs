//go:build moejs_jit && freebsd && (amd64 || arm64)

package execmem

import (
	"syscall"
	"unsafe"
)

// The syscall package has no Mprotect on freebsd.
func mprotect(mem []byte, prot int) error {
	_, _, e := syscall.Syscall(syscall.SYS_MPROTECT, uintptr(unsafe.Pointer(&mem[0])), uintptr(len(mem)), uintptr(prot))
	if e != 0 {
		return e
	}
	return nil
}
