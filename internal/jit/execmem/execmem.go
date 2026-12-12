// Package execmem allocates executable memory for the moejs JIT.
//
// Code is written while the memory is read-write and then made
// read-execute (W^X: no page is ever writable and executable at once). On
// arm64 the instruction cache is synchronized for the new code before Alloc
// returns. Every block has its own pages, so freeing or allocating one
// never changes the protection of memory another thread may be executing.
//
// Back ends: linux, darwin and freebsd (mmap, mprotect) and windows
// (VirtualAlloc, VirtualProtect, FlushInstructionCache), on amd64 and
// arm64. Everywhere else, and wherever the system refuses executable memory
// (SELinux deny_execmem, a hardened runtime, a seccomp policy), every
// allocation fails with an error matching ErrUnavailable and Available
// reports false; callers then stay in the interpreter.
//
// darwin/arm64: the block is mapped without MAP_JIT and flipped with
// mprotect. That works for ordinary binaries; under the hardened runtime
// (codesign --options runtime) the kernel refuses PROT_EXEC without MAP_JIT
// and the com.apple.security.cs.allow-jit entitlement, and toggling
// MAP_JIT pages needs pthread_jit_write_protect_np, which pure Go cannot
// call without cgo. Such processes get ErrUnavailable. iOS is unsupported.
//
// The package keeps a process-wide count of mapped bytes and refuses
// allocations past a cap (SetLimit; ErrLimit).
package execmem

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"
)

// ErrUnavailable is matched (errors.Is) by every error caused by the
// platform not providing executable memory.
var ErrUnavailable = errors.New("execmem: executable memory unavailable")

// ErrLimit is returned when an allocation would exceed the byte cap.
var ErrLimit = errors.New("execmem: code byte limit reached")

// ErrFreed is returned by Free on a block that was already freed.
var ErrFreed = errors.New("execmem: block already freed")

// DefaultLimit is the initial process-wide cap on mapped bytes.
const DefaultLimit = 256 << 20

var (
	limit    atomic.Int64
	inUse    atomic.Int64
	allocs   atomic.Int64
	frees    atomic.Int64
	probe    sync.Once
	probeErr error
)

func init() { limit.Store(DefaultLimit) }

// SetLimit sets the process-wide cap on mapped bytes and returns the old
// one. A cap below the bytes in use refuses further allocations until
// enough blocks are freed; nothing already mapped is affected.
func SetLimit(n int64) int64 { return limit.Swap(n) }

// Limit returns the current cap.
func Limit() int64 { return limit.Load() }

// Stats is a snapshot of the process-wide counters.
type Stats struct {
	InUse  int64 // bytes mapped by live blocks (whole pages)
	Allocs int64 // successful allocations
	Frees  int64 // successful frees
}

// ReadStats returns the counters.
func ReadStats() Stats {
	return Stats{InUse: inUse.Load(), Allocs: allocs.Load(), Frees: frees.Load()}
}

// Block is a range of executable memory holding one piece of code. Its
// fields never change after Alloc returns, so it is safe to share.
type Block struct {
	mem   []byte // the whole mapping (page multiple), read-execute
	n     int    // bytes of code
	freed atomic.Bool
}

// Addr returns the address of the first byte of code.
func (b *Block) Addr() uintptr { return uintptr(unsafe.Pointer(&b.mem[0])) }

// Len returns the number of code bytes written.
func (b *Block) Len() int { return b.n }

// Size returns the bytes mapped for the block (a page multiple).
func (b *Block) Size() int { return len(b.mem) }

// Code returns a read-only view of the code (reading executable memory is
// allowed; writing to the slice faults).
func (b *Block) Code() []byte { return b.mem[:b.n:b.n] }

// Contains reports whether pc lies in the block's code.
func (b *Block) Contains(pc uintptr) bool { return pc >= b.Addr() && pc < b.Addr()+uintptr(b.n) }

// Alloc maps a new block, copies code into it and makes it executable.
func Alloc(code []byte) (*Block, error) {
	return AllocFunc(len(code), func(rw []byte, _ uintptr) { copy(rw, code) })
}

// AllocFunc maps a new block of at least n bytes and calls write with the
// writable view and the address the code will execute at (the same
// address: the block is remapped in place), then makes it executable. Use
// it when the code must know its own address. write must not keep rw.
func AllocFunc(n int, write func(rw []byte, addr uintptr)) (*Block, error) {
	if n <= 0 {
		return nil, fmt.Errorf("execmem: bad size %d", n)
	}
	if err := backendErr(); err != nil {
		return nil, err
	}
	ps := pageSize()
	size := (n + ps - 1) &^ (ps - 1)
	if inUse.Add(int64(size)) > limit.Load() {
		inUse.Add(-int64(size))
		return nil, ErrLimit
	}
	mem, err := mapRW(size)
	if err != nil {
		inUse.Add(-int64(size))
		return nil, err
	}
	write(mem[:n:n], uintptr(unsafe.Pointer(&mem[0])))
	if err := protectRX(mem); err != nil {
		unmap(mem)
		inUse.Add(-int64(size))
		return nil, err
	}
	flushICache(uintptr(unsafe.Pointer(&mem[0])), n)
	allocs.Add(1)
	return &Block{mem: mem, n: n}, nil
}

// Free unmaps the block. The caller guarantees that no thread executes or
// will execute its code; after Free, the addresses may be reused by any
// later mapping.
func (b *Block) Free() error {
	if b.freed.Swap(true) {
		return ErrFreed
	}
	if err := unmap(b.mem); err != nil {
		return err
	}
	inUse.Add(-int64(len(b.mem)))
	frees.Add(1)
	return nil
}

// Available reports whether executable memory can be had here: it maps a
// page, flips it to read-execute and frees it, once per process.
func Available() bool { return availableErr() == nil }

// availableErr returns the probe's error.
func availableErr() error {
	probe.Do(func() {
		if err := backendErr(); err != nil {
			probeErr = err
			return
		}
		ps := pageSize()
		mem, err := mapRW(ps)
		if err != nil {
			probeErr = err
			return
		}
		mem[0] = 0
		if err := protectRX(mem); err != nil {
			probeErr = err
		}
		unmap(mem)
	})
	return probeErr
}

// unavailable wraps a system error so that it matches ErrUnavailable.
type unavailable struct {
	op  string
	err error
}

func (e *unavailable) Error() string {
	return "execmem: " + e.op + ": " + e.err.Error() + " (executable memory unavailable)"
}

func (e *unavailable) Unwrap() []error { return []error{ErrUnavailable, e.err} }
