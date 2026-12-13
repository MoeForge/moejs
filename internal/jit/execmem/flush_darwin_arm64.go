//go:build moejs_jit

package execmem

import (
	"syscall"
	_ "unsafe" // go:linkname
)

// Darwin can trap user-space reads of CTR_EL0. Let libSystem handle
// instruction cache synchronization, using the same ABI as x/sys/unix.
func flushICache(addr uintptr, n int) {
	if n > 0 {
		libcCall(invalidateAddr, addr, uintptr(n), 0)
	}
}

//go:linkname libcCall syscall.syscall
func libcCall(fn, a1, a2, a3 uintptr) (uintptr, uintptr, syscall.Errno)

var invalidateAddr uintptr

//go:cgo_import_dynamic libc_sys_icache_invalidate sys_icache_invalidate "/usr/lib/libSystem.B.dylib"
