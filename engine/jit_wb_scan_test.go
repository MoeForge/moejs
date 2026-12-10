//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"runtime"
	"testing"
	"unsafe"
	"weak"
)

// jitWBProbe is an object that only a barrier log word points to
// (TestJITBarrierLogScanned). It has a pointer word, so it is not a noscan
// object, and it is too big for the tiny allocator, which could put it
// beside an object that keeps it alive.
type jitWBProbe struct {
	p *jitWBProbe
	n [6]uintptr
}

// TestJITBarrierLogScanned checks what the buffered barrier relies on when a
// collection's stack scan and mark termination fall between a store that
// native code logged and the session's flush. The log's words are pointers
// in the stack object that the session's frames slice points into, so the
// scan of the goroutine's stack marks what they point to.
//
// No Go code runs between a native store and the flush. The goroutine can
// stop there only for an async preemption at the session's wbN test or at
// jitWBFlush's prologue, so a test cannot put a collection there
// deterministically. This test makes the store the way native code does (a
// pointer stored as a uintptr at &frames[0] - 8*(j+1), with no barrier). It
// then runs a whole collection while that word is the object's only
// reference, and then flushes. It covers each session array (S, M, C, L,
// X) and the log's first and last words. The frames slice reaches the
// helper the way jitSession passes it to jitRun.
func TestJITBarrierLogScanned(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func() []int
	}{
		{"S", jitWBScanS}, {"M", jitWBScanM}, {"C", jitWBScanC}, {"L", jitWBScanL}, {"X", jitWBScanX},
	} {
		for _, j := range c.run() {
			t.Errorf("session array %s: a collection between the store and the flush freed the object that only log word %d pointed to", c.name, j)
		}
	}
}

//go:noinline
func jitWBScanS() []int { var frames jitArrS; return jitWBScan(frames.f[:]) }

//go:noinline
func jitWBScanM() []int { var frames jitArrM; return jitWBScan(frames.f[:]) }

//go:noinline
func jitWBScanC() []int { var frames jitArrC; return jitWBScan(frames.f[:]) }

//go:noinline
func jitWBScanL() []int { var frames jitArrL; return jitWBScan(frames.f[:]) }

//go:noinline
func jitWBScanX() []int { var frames jitArrX; return jitWBScan(frames.f[:]) }

// jitWBScan runs jitWBLogScanned at the first and the last word of the log
// below frames and returns the words whose object did not survive.
//
//go:noinline
func jitWBScan(frames []Value) (lost []int) {
	n := jitWBLogFor(len(frames))
	for _, j := range []int{0, n - 1} {
		if !jitWBLogScanned(frames, j) {
			lost = append(lost, j)
		}
	}
	return lost
}

// jitWBLogScanned stores a new object's pointer in log word j below frames,
// as native code does, runs a whole collection, then flushes as the session
// does. It reports whether the object survived the collection. frames
// stays live across the collection, because the flush uses it, as it does
// in jitRun and jitNatives.
//
//go:noinline
func jitWBLogScanned(frames []Value, j int) bool {
	w := jitWBPlant(frames, j)
	runtime.GC() // waits for marking, mark termination and the sweep
	alive := w.Value() != nil
	jitWBFlush(&frames[0], uint64(j+1))
	return alive
}

// jitWBPlant makes an object and stores its pointer in log word j below
// frames the way native code stores it (wbAt: &frames[0] - 8*(j+1), with
// no write barrier). It returns only a weak pointer to the object.
//
//go:noinline
func jitWBPlant(frames []Value, j int) weak.Pointer[jitWBProbe] {
	p := &jitWBProbe{}
	*(*uintptr)(unsafe.Add(unsafe.Pointer(&frames[0]), -8*(j+1))) = uintptr(unsafe.Pointer(p))
	return weak.Make(p)
}
