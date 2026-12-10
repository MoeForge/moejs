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

// jitWBNativesSrc makes the stores that jitNatives must flush (the native
// run after a builtin's call, onGC) in the order a lost shade needs:
// closures made while the collector does not mark (offGC waited for that:
// white), stored over scalars into an object Go made while it marks (onGC
// waited for that: black, never scanned in that cycle), the registers
// cleared, the log overwritten by hold's logged stores. keep holds the
// object in Go; the next round checks it once the cycle has ended (offGC),
// and GODEBUG=gccheckmark=1 finds a closure that cycle did not mark.
const jitWBNativesSrc = `
function hold(n) { var g = null; for (var i = 0; i < n; i++) g = {i: i, n: g}; return g.i; }
function nat(r, n) {
	var bad = 0;
	offGC();
	var k = kept();
	if (k !== undefined && (k.a() !== r - 1 || k.b() !== r || k.c() !== r + 1 || k.d() !== r + 2)) bad++;
	var v0 = function () { return r; }, v1 = function () { return r + 1; };
	var v2 = function () { return r + 2; }, v3 = function () { return r + 3; };
	var o = onGC();
	o.a = v0; o.b = v1; o.c = v2; o.d = v3;
	v0 = 0; v1 = 0; v2 = 0; v3 = 0;
	keep(o);
	hold(n);
	return bad;
}
function natRounds(r0, n, h) {
	var bad = 0;
	for (var r = r0; r < r0 + n; r++) bad += nat(r, h);
	return bad;
}
`

// TestJITBarrierNativesFlush checks the flush after jitNatives' native run
// (jitWBNativesSrc) under collections back to back. The JavaScript runs on
// a goroutine started after ten thousand parked ones, so that a cycle
// scans its stack late (the stack roots are scanned in allgs order), after
// hold has overwritten the log. MOEJS_WBSTRESS_SECS seconds (default 3).
// Run it under GOGC=1 and GODEBUG=gccheckmark=1.
//
// offGC and onGC wait for the collector's phase a second at most a call.
// Under GODEBUG=gcstoptheworld the collector marks with the world stopped,
// so no mutator sees it mark: the test's own wait for it, before the
// rounds, times out and the test skips, as it checks nothing there. (Should
// onGC's waits time out before any saw marking, the later ones return at
// once and the test skips after the rounds.) Once a mutator saw marking,
// the stores made then must have been logged (jitStats.wbWords): none
// fails the test (with MOEJS_JIT_WBEXIT=1 they leave rather than log, and
// the test checks the closures only).
func TestJITBarrierNativesFlush(t *testing.T) {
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

	stop := make(chan struct{})
	var wg sync.WaitGroup
	park := make(chan struct{})
	defer func() {
		close(stop)
		close(park)
		wg.Wait()
	}()
	// Under gcstoptheworld the collections back to back starve the test's
	// goroutine (at GOMAXPROCS 1 and GOGC=1 its Skipf's allocation waited
	// past 15 minutes), so the loop pauses a millisecond a turn there, as
	// TestJITBarrierStress's does; the test checks nothing there anyway.
	stw := strings.Contains(os.Getenv("GODEBUG"), "gcstoptheworld")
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

	marking := func() bool { return jitWriteBarrier.enabled }
	// The JavaScript's goroutine alone touches these (its natives and the
	// rounds' loop); the test reads them after res.
	const wait = time.Second
	seen, never := 0, false // onGC calls that saw marking; a wait timed out before any did
	waitFor := func(phase bool) bool {
		for start := time.Now(); marking() != phase; runtime.Gosched() {
			if time.Since(start) > wait {
				return false
			}
		}
		return true
	}
	// Under GODEBUG=gcstoptheworld no mutator sees marking: skip before the
	// parked goroutines and the rounds, which would run between collections
	// that stop the world back to back (minutes at GOGC=1).
	if !waitFor(true) {
		t.Skipf("marking never observed by a mutator in %v (GODEBUG=gcstoptheworld?): nothing to check", wait)
	}
	for range 10000 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var pad [64]*int
			_ = pad
			<-park
		}()
	}

	r := NewRealm()
	var held *Object
	keys := []PropertyKey{InternKey("a"), InternKey("b"), InternKey("c"), InternKey("d")}
	def := func(name string, fn NativeFunc) {
		if _, err := r.Global.CreateDataProperty(r, InternKey(name), ObjectValue(r.NewNativeFunction(FromGoString(name), 0, fn))); err != nil {
			t.Fatal(err)
		}
	}
	def("offGC", func(r *Realm, _ Value, _ []Value) (Value, error) {
		waitFor(false)
		return Undefined(), nil
	})
	def("onGC", func(r *Realm, _ Value, _ []Value) (Value, error) {
		if !never {
			if waitFor(true) {
				seen++
			} else if seen == 0 {
				never = true
			}
		}
		o := r.NewObject()
		for i, k := range keys {
			if _, err := o.CreateDataProperty(r, k, IntValue(i)); err != nil {
				return Undefined(), err
			}
		}
		return ObjectValue(o), nil
	})
	def("keep", func(r *Realm, _ Value, args []Value) (Value, error) {
		held = args[0].AsObject()
		return Undefined(), nil
	})
	def("kept", func(r *Realm, _ Value, _ []Value) (Value, error) {
		o := held
		held = nil
		if o == nil {
			return Undefined(), nil
		}
		return ObjectValue(o), nil
	})
	if _, err := jitRunSource(t, r, jitWBNativesSrc); err != nil {
		t.Fatal(err)
	}
	words0 := jitStats.wbWords.Load()
	deadline := time.Now().Add(time.Duration(secs * float64(time.Second)))
	calls := 0
	res := make(chan string, 1)
	go func() {
		for r0 := 0; calls == 0 || time.Now().Before(deadline) && !never; r0 += 20 {
			v, err := jitRunSource(t, r, "natRounds("+strconv.Itoa(r0)+", 20, 2000)")
			if err != nil {
				res <- "natRounds(" + strconv.Itoa(r0) + "): " + err.Error()
				return
			}
			if v.String() != "0" {
				res <- "natRounds(" + strconv.Itoa(r0) + "): " + v.String() + " checks failed"
				return
			}
			calls++
		}
		res <- ""
	}()
	if msg := <-res; msg != "" {
		t.Fatal(msg)
	}
	if os.Getenv("MOEJS_JIT_STATS") != "" {
		jitPrintStats()
	}
	words := jitStats.wbWords.Load() - words0
	t.Logf("%d calls of 20 rounds, %d of %d onGC calls saw marking, %d pointer words logged while marking", calls, seen, 20*calls, words)
	switch {
	case seen == 0:
		t.Skipf("marking never observed by a mutator in %v (GODEBUG=gcstoptheworld?): nothing to check", wait)
	case words == 0 && !jitCfg.wbExit:
		t.Fatalf("%d onGC calls saw marking, but no pointer word was logged while marking", seen)
	}
}
