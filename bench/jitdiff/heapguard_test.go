package jitdiff

import (
	"runtime"
	"testing"
	"time"

	"github.com/MoeForge/moejs"
)

// TestOverGuardConfirms: a live-heap reading past the guard counts only
// when a collection and a fresh reading confirm it.
func TestOverGuardConfirms(t *testing.T) {
	for _, c := range []struct {
		name          string
		before, after int64 // the readings before and after the collection
		want          bool
		collections   int
	}{
		{"under the guard", 10, 10, false, 0},
		{"a stretched mark phase's figure, refuted", 100, 10, false, 1},
		{"memory the run keeps, confirmed", 100, 90, true, 1},
	} {
		n := 0
		live := func() int64 {
			if n == 0 {
				return c.before
			}
			return c.after
		}
		got := overGuard(50, live, func() { n++ })
		if got != c.want || n != c.collections {
			t.Errorf("%s: overGuard = %v after %d collections, want %v after %d", c.name, got, n, c.want, c.collections)
		}
	}
}

// TestHeapGuardRetention: memory that runs keep still trips the confirmed
// guard. Each program leaves about 8 MiB reachable from its global object
// and then computes for a while (the guard looks every 20 ms). Without a
// retention no run reaches the 48 MiB guard; with retain planting one
// (every program's Runtime kept, as a leak in the engine or the JIT would
// keep its realm), the live heap passes the guard within a few programs
// and a run ends "over the heap guard".
func TestHeapGuardRetention(t *testing.T) {
	if testing.Short() {
		t.Skip("keeps about 60 MiB live")
	}
	const src = `var keep = [];
for (let i = 0; i < 256; i++) keep.push(new Array(4096).fill(i));
var s = 0;
for (let i = 0; i < 1e7; i++) s += i & 7;
out("kept", keep.length, s);`
	opts := Options{HeapGuard: 48 << 20, Limit: 30 * time.Second}
	// first returns the index of the first of n runs that ended over the
	// guard, or -1.
	first := func(n int) int {
		for i := range n {
			tr := Run(src, opts)
			if tr.OverHeap() {
				return i
			}
			if tr.Kind != "ok" {
				t.Fatalf("run %d: %s: %s", i, tr.Kind, tr.Error)
			}
		}
		return -1
	}
	if i := first(12); i >= 0 {
		t.Fatalf("without a retention, run %d of 12 ended over the heap guard", i)
	}
	var kept []*moejs.Runtime
	retain = func(rt *moejs.Runtime) { kept = append(kept, rt) }
	defer func() {
		retain = nil
		kept = nil
		runtime.GC()
	}()
	i := first(24)
	if i < 0 {
		t.Fatalf("with every Runtime kept (%d of them), no run ended over the heap guard (live %d MiB)", len(kept), liveHeap()>>20)
	}
	t.Logf("with every Runtime kept, run %d ended over the heap guard (live %d MiB)", i, liveHeap()>>20)
}
