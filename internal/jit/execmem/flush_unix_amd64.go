//go:build moejs_jit && (linux || darwin || freebsd) && amd64

package execmem

// x86 keeps instruction fetch coherent with stores; nothing to do.
func flushICache(uintptr, int) {}
