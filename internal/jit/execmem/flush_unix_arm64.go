//go:build moejs_jit && (linux || darwin || freebsd) && arm64

package execmem

// flushICache makes the n bytes at addr visible to instruction fetch on
// every core: clean the data cache to the point of unification, invalidate
// the instruction cache, with the barriers in between (icache_arm64.s).
func flushICache(addr uintptr, n int) {
	if n > 0 {
		syncICache(addr, uintptr(n))
	}
}

// syncICache is the DC CVAU / IC IVAU loop over the cache lines of
// [addr, addr+n), with line sizes from CTR_EL0.
//
//go:noescape
func syncICache(addr, n uintptr)

// cacheType returns CTR_EL0 (tests).
func cacheType() uint64
