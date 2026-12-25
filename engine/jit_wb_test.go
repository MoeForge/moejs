//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moejs/internal/jit/execmem"
)

// jitWBStressSrc stores heap pointers from native code while collections
// run back to back beside it (TestJITBarrierStress). The functions make
// no ExitOp, which would publish their registers into the interpreter's
// stack (heap memory, Go's barrier) and so keep what they hold alive for
// the collector whatever native code did:
//
//   - del (deletion): unlinks eight objects from random slots of big
//     (pointer over pointer: the convention-6 exit, whose barrier shades
//     them) and keeps them only in its registers while hold allocates,
//     long enough for a collection to end, then checks them;
//   - ins (insertion): closures made in Go (light exits) are stored over
//     scalars in H (made natively while marking and logged: jit_wb.go),
//     dropped from the registers, and called after hold;
//   - mix: objects from the pool (NewObjectLit, a constructor's this),
//     adds (AppendSlot), SetEnv, ArrayPush and SetElem over scalars, all
//     of which log while the collector marks.
//
// Each check that fails counts one; a lost object may crash the process
// instead (GODEBUG=gccheckmark=1 finds it when marking ends).
const jitWBStressSrc = `
var N = 1 << 15;
var big = [];
for (var i = 0; i < N; i++) big.push({k: i, s: i * 3});
var H = {a: 0, b: 0, c: 0, d: 0};
var field = Object.keys(H)[0];
var ring = new Array(256).fill(0);
function P(k) { this.k = k; this.t = k + 1; }
function hold(n) { var g = null; for (var i = 0; i < n; i++) g = {i: i, n: g}; return g.i; }
function del(seed, n) {
	var m = N - 1, bad = 0;
	var j0 = (seed * 7919) & m, j1 = (seed * 104729 + 1) & m, j2 = (seed * 1299709 + 2) & m, j3 = (seed * 15485863 + 3) & m;
	var j4 = (seed * 32452843 + 4) & m, j5 = (seed * 49979687 + 5) & m, j6 = (seed * 67867967 + 6) & m, j7 = (seed * 86028121 + 7) & m;
	var x0 = big[j0]; big[j0] = {k: j0, s: j0 * 3};
	var x1 = big[j1]; big[j1] = {k: j1, s: j1 * 3};
	var x2 = big[j2]; big[j2] = {k: j2, s: j2 * 3};
	var x3 = big[j3]; big[j3] = {k: j3, s: j3 * 3};
	var x4 = big[j4]; big[j4] = {k: j4, s: j4 * 3};
	var x5 = big[j5]; big[j5] = {k: j5, s: j5 * 3};
	var x6 = big[j6]; big[j6] = {k: j6, s: j6 * 3};
	var x7 = big[j7]; big[j7] = {k: j7, s: j7 * 3};
	hold(n);
	if (x0.k !== j0 || x0.s !== j0 * 3 || x1.k !== j1 || x1.s !== j1 * 3) bad++;
	if (x2.k !== j2 || x2.s !== j2 * 3 || x3.k !== j3 || x3.s !== j3 * 3) bad++;
	if (x4.k !== j4 || x4.s !== j4 * 3 || x5.k !== j5 || x5.s !== j5 * 3) bad++;
	if (x6.k !== j6 || x6.s !== j6 * 3 || x7.k !== j7 || x7.s !== j7 * 3) bad++;
	return bad;
}
function ins(r, n) {
	var bad = 0;
	var v0 = function () { return r; }, v1 = function () { return r + 1; };
	var v2 = function () { return r + 2; }, v3 = function () { return r + 3; };
	H[field] = v0; H.b = v1; H.c = v2; H.d = v3;
	v0 = 0; v1 = 0; v2 = 0; v3 = 0;
	hold(n);
	if (H.a() !== r || H.b() !== r + 1 || H.c() !== r + 2 || H.d() !== r + 3) bad++;
	H[field] = 0; H.b = 0; H.c = 0; H.d = 0;
	return bad;
}
function mix(r) {
	var bad = 0, g = null, arr = [], c = null;
	for (var i = 0; i < 100; i++) {
		g = {i: i, n: g, p: new P(i)};
		var o = {};
		o.x = g; o.y = i * 2;
		arr.push(o);
		c = o;
		ring[(r + i) & 255] = 0;
		ring[(r + i) & 255] = g;
	}
	for (var i = 0; i < 100; i++) {
		if (arr[i].x.i !== i || arr[i].x.p.k !== i || arr[i].x.p.t !== i + 1 || arr[i].y !== i * 2) bad++;
	}
	if (c.x.i !== 99) bad++;
	return bad;
}
function rounds(r0, n, h) {
	var bad = 0;
	for (var r = r0; r < r0 + n; r++) bad += del(r * 31 + 7, h) + ins(r, h) + mix(r);
	return bad;
}
`

// TestJITBarrierStress runs jitWBStressSrc's rounds through the JIT for
// MOEJS_WBSTRESS_SECS seconds (default 3) with two goroutines allocating
// and dropping linked garbage and one running collections back to back.
// Run it under GOGC=1 and GODEBUG=gccheckmark=1 or gcstoptheworld=1/2,
// with GOMAXPROCS 1, 4 and 8 (jit_gcmatrix.sh runs every ^TestJIT test so).
// Unless the collector stops the world to mark, it also checks that
// native code logged stores (jitStats.wbWords), so that the test covers
// the buffered barrier, not only convention 6.
func TestJITBarrierStress(t *testing.T) {
	if !execmem.Available() {
		t.Skip("no executable memory")
	}
	secs := 3.0
	if s := os.Getenv("MOEJS_WBSTRESS_SECS"); s != "" {
		if v, err := strconv.ParseFloat(s, 64); err == nil {
			secs = v
		}
	} else if testing.Short() {
		secs = 0.5
	}
	saved := jitCfg
	defer func() { jitCfg = saved }()
	jitCfg.on, jitCfg.threshold, jitCfg.stats = true, 0, true
	// Under gcstoptheworld every collection marks and (at 2) sweeps with
	// the world stopped. Unpaced, the churners and the GC loop kept the
	// stopped cycles going back to back over a 4 MB heap at GOMAXPROCS 1
	// (~95 % of the time in the collector): the JavaScript's first call of
	// rounds was unfinished after 10 minutes, a starvation of the test, not
	// of the engine (seen on trees from before landing 23 too). There both
	// pause a millisecond a turn.
	stw := strings.Contains(os.Getenv("GODEBUG"), "gcstoptheworld")

	stop := make(chan struct{})
	var wg sync.WaitGroup
	type node struct {
		next *node
		buf  [6]uintptr
	}
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var keep *node
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				for range 64 {
					keep = &node{next: keep}
				}
				if n%16 == 0 {
					keep = nil
				}
				if stw {
					time.Sleep(time.Millisecond)
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				runtime.GC()
				if stw {
					time.Sleep(time.Millisecond)
				}
			}
		}
	}()
	defer func() {
		close(stop)
		wg.Wait()
	}()

	words0 := jitStats.wbWords.Load()
	r := NewRealm()
	if _, err := jitRunSource(t, r, jitWBStressSrc); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Duration(secs * float64(time.Second)))
	calls := 0
	for r0 := 0; calls == 0 || time.Now().Before(deadline); r0 += 20 {
		v, err := jitRunSource(t, r, "rounds("+strconv.Itoa(r0)+", 20, 3000)")
		if err != nil {
			t.Fatalf("rounds(%d): %v", r0, err)
		}
		if v.String() != "0" {
			t.Fatalf("rounds(%d): %s checks failed", r0, v.String())
		}
		calls++
	}
	if os.Getenv("MOEJS_JIT_STATS") != "" {
		jitPrintStats()
	}
	words := jitStats.wbWords.Load() - words0
	t.Logf("%d calls of 20 rounds, %d pointer words logged while marking", calls, words)
	if words == 0 && !stw && !jitCfg.wbExit {
		t.Errorf("native code logged no store while the collector marked: the test did not reach the buffered barrier")
	}
}

// TestJITWBLogSizes checks that each session array's log is the size
// jitRun gives native code (ctx.wbMax = jitWBLogFor(len(frames))).
func TestJITWBLogSizes(t *testing.T) {
	check := func(name string, log, frames int) {
		if want := jitWBLogFor(frames); log != want {
			t.Errorf("%s: a log of %d words, jitWBLogFor(%d) = %d", name, log, frames, want)
		}
	}
	check("S", len(jitArrS{}.log), len(jitArrS{}.f))
	check("M", len(jitArrM{}.log), len(jitArrM{}.f))
	check("C", len(jitArrC{}.log), len(jitArrC{}.f))
	check("L", len(jitArrL{}.log), len(jitArrL{}.f))
	check("X", len(jitArrX{}.log), len(jitArrX{}.f))
}
