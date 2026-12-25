//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"errors"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/opt"
)

// A compiled call on every iteration must still let the back edge run
// out of fuel. The handler keeps child out of line. At its call the
// only remaining JS reference to box.item is the caller's local keep.
func TestJITMemoryLimitCall(t *testing.T) {
	r, get := jitStepRealm(t, true, `
	function child(cb) {
		try { return cb(); } catch (e) { return -1; }
	}
	function hold(box, cb, n) {
		var sum = 0;
		for (var i = 0; i < n; i++) {
			var keep = box.item;
			box.item = box;
			sum += child(cb);
			sum += keep.x;
		}
		return sum;
	}
	var box = {item: null, x: 1};
	box.item = box;`)
	jitOptFast = true
	r.SetMemoryLimit(64 << 20)
	fn, box := get("hold"), get("box")
	const limit = 1 << 20
	buf, err := r.NewArrayBuffer(make([]byte, 2*limit))
	if err != nil {
		t.Fatal(err)
	}
	var item Value
	var live int64
	cb := nativeFn(r, func(Value, []Value) (Value, error) {
		if item.IsObject() {
			live = r.MeasureLive(nil)
			if extra := r.MeasureLive(func(add func(Value)) { add(item) }) - live; extra != 0 {
				t.Fatalf("caller local missing from the live walk: %d bytes", extra)
			}
			// Past the limit but within slack. The pending measurement
			// on return from this native must find the same local.
			err := r.ChargeMemory(limit + 1)
			if err != nil || r.interruptFlag.Load() != flagMeasure {
				t.Fatalf("expected deferred measurement, got %v, flag %d", err, r.interruptFlag.Load())
			}
		}
		return IntValue(2), nil
	})
	before := jitDStats.Enters.Load()
	if v, err := r.Call(fn, Undefined(), []Value{box, cb, IntValue(512)}); err != nil || v != IntValue(1536) {
		t.Fatalf("warmup: %v, %v", v, err)
	}
	f := jitFuncOf(fn.AsObject().funcData().meta)
	c := f.code.Load()
	if c == nil || c.d == nil || len(c.d.hdrs) != 1 || jitDStats.Enters.Load() == before {
		t.Fatal("no D entry under the limit")
	}
	reg := c.d.regionAt(0)
	if reg == nil || reg.reg.Stats.DirectCalls != 1 {
		t.Fatal("expected a live region with a direct call")
	}
	// A marking barrier at box.item would also leave the region.
	runtime.GC()
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	item = ObjectValue(buf)
	if err := box.AsObject().SetProp(r, InternKey("item"), item); err != nil {
		t.Fatal(err)
	}
	r.ResetAllocation()
	r.SetMemoryLimit(limit)
	// The header check enters the existing region. A guard exit on
	// the way to child would mean the baseline made the call instead.
	exits := func() uint32 {
		var n uint32
		for i := range reg.cnt {
			n += atomic.LoadUint32(&reg.cnt[i])
		}
		return n
	}
	f.fuel.Store(jitFuel)
	start, entries := exits(), jitStats.exits[jitExitEntry].Load()
	_, err = r.Call(fn, Undefined(), []Value{box, cb, IntValue(1)})
	var hit *MemoryLimitError
	if !errors.Is(err, ErrMemoryLimit) || !errors.As(err, &hit) || live < 2*limit || hit.Live != live {
		t.Fatalf("live %d, hit %+v, error %v", live, hit, err)
	}
	if !strings.Contains(hit.Stack, "hold") || !strings.Contains(hit.Stack, "child") {
		t.Fatalf("incomplete stack: %s", hit.Stack)
	}
	if exits() != start || jitStats.exits[jitExitEntry].Load() != entries+1 {
		t.Fatalf("D exits %d, refused entries %d, want 0 and 1", exits()-start, jitStats.exits[jitExitEntry].Load()-entries)
	}
}

// No allocations or calls in this loop. D must leave on fuel exhaustion
// so the baseline can observe an interrupt and publish the frame.
func TestJITMemoryLimitInterrupt(t *testing.T) {
	r, get := jitStepRealm(t, true, `
	function spin(n) {
		var s = 0;
		for (var i = 0; i < n; i++) s = (s + i) | 0;
		return s;
	}`)
	jitOptFast = true
	r.SetMemoryLimit(64 << 20)
	fn := get("spin")
	before := jitDStats.Enters.Load()
	done := make(chan error, 1)
	go func() {
		_, err := r.Call(fn, Undefined(), []Value{IntValue(1 << 29)})
		done <- err
	}()
	for jitDStats.Enters.Load() == before {
		select {
		case err := <-done:
			t.Fatalf("loop ended before D entry: %v", err)
		default:
			runtime.Gosched()
		}
	}
	r.Interrupt("stop")
	var interrupted *InterruptedError
	if err := <-done; !errors.As(err, &interrupted) || interrupted.Value != "stop" {
		t.Fatalf("expected an interrupt in the loop, got %v", err)
	}
}

// Set the limit in a session which already has a pool. The compiled
// allocation and the baseline fallback must both leave its objects alone.
func TestJITMemoryLimitPool(t *testing.T) {
	r, get := jitStepRealm(t, true, `
	function build(n, start) {
		var p = {x: 0, y: 1};
		start();
		for (var i = 0; i < n; i++) p = {x: p.x + 1, y: i};
		return p.x;
	}`)
	jitOptFast = true
	fn := get("build")
	var limited bool
	start := nativeFn(r, func(Value, []Value) (Value, error) {
		if limited {
			r.SetMemoryLimit(64 << 20)
		}
		return Undefined(), nil
	})
	run := func() {
		t.Helper()
		if v, err := r.Call(fn, Undefined(), []Value{IntValue(512), start}); err != nil || v != IntValue(512) {
			t.Fatalf("build: %v, %v", v, err)
		}
	}
	run()
	c := jitFuncOf(fn.AsObject().funcData().meta).code.Load()
	if c == nil || c.d == nil || !c.d.pool.Load() {
		t.Fatal("no region with an allocation site")
	}
	reg := c.d.regionAt(0)
	if reg == nil {
		t.Fatal("no live region")
	}
	poolExits := func() uint32 {
		var n uint32
		for i, x := range reg.reg.Exits {
			if x.Reason == opt.ExitPool || x.Reason == opt.ExitBarrier {
				n += atomic.LoadUint32(&reg.cnt[i])
			}
		}
		return n
	}
	before := poolExits()
	limited = true
	run()
	if got := r.Stats().Objects; got != 512 || poolExits() == before {
		t.Fatalf("charged %d of 512 objects, D allocation exits %d", got, poolExits()-before)
	}
}

func TestJITMemoryLimitBuiltins(t *testing.T) {
	r, get := jitStepRealm(t, false, `
	function plain(a) {
		var v = a.pop();
		a.push(v);
		return Array.isArray(a) && Math.min(Math.max(Math.sqrt(v), 2), 4);
	}
	function grow(a) { return a.push(1); }
	function remainder(x) { return x % 3; }
	var a = [9];`)
	jitCfg.threshold = 0
	r.SetMemoryLimit(64 << 20)
	fn, a := get("plain"), get("a")
	// Marking makes the array pointer stores fall back to Go.
	runtime.GC()
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	before := jitStats.exits[jitExitCall].Load()
	for range 10 {
		if v, err := r.Call(fn, Undefined(), []Value{a}); err != nil || v != IntValue(3) {
			t.Fatalf("plain: %v, %v", v, err)
		}
	}
	if n := jitStats.exits[jitExitCall].Load() - before; n != 0 {
		t.Fatalf("plain builtins took %d call exits", n)
	}
	empty := ObjectValue(r.NewArray())
	allocated := r.Stats().AllocatedBytes
	if _, err := r.Call(get("grow"), Undefined(), []Value{empty}); err != nil || r.Stats().AllocatedBytes <= allocated ||
		jitStats.exits[jitExitCall].Load() != before+1 {
		t.Fatalf("expected charged growth through a full call exit, got %v", err)
	}
	// A negative dividend misses the native integer remainder.
	light := jitStats.lightExits[bytecode.Mod].Load()
	if v, err := r.Call(get("remainder"), Undefined(), []Value{IntValue(-7)}); err != nil || v != IntValue(-1) {
		t.Fatalf("remainder: %v, %v", v, err)
	}
	if (jitNoLight == nil || !jitNoLight[bytecode.Mod]) && jitStats.lightExits[bytecode.Mod].Load() != light+1 {
		t.Fatal("expected a number-only light exit")
	}
}
