//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/execmem"
	"github.com/MoeForge/moejs/internal/jit/opt"
)

// D's last OpFuel can leave negative fuel without a fuel or entry exit.
// The native return must break the root's streak even at the step boundary.
func TestJITNegativeReturnFuel(t *testing.T) {
	if !jitCfg.on || !jitCfg.opt || !jitOptArch || !execmem.Available() {
		t.Skip("requires the D tier")
	}
	saved, fast := jitCfg, jitOptFast
	defer func() { jitCfg, jitOptFast = saved, fast }()
	jitCfg.threshold, jitOptFast = 1, false
	r := NewRealm()
	v, err := jitRunSource(t, r, `function sum(n) {
		var s = 0;
		while (n !== 0) { s += n; n--; }
		return s;
	}
	for (var i = 0; i < 600; i++) sum(400);
	(function root(fn) { delete fn.missing; return fn(1); })`)
	if err != nil {
		t.Fatal(err)
	}
	fn, err := r.Global.GetProp(r, InternKey("sum"))
	if err != nil {
		t.Fatal(err)
	}
	callee := jitFuncOf(fn.AsObject().funcData().meta)
	if callee.code.Load() == nil {
		t.Fatal("sum not compiled")
	}
	if _, live := jitOptSession(callee.code.Load(), callee); !live {
		t.Fatal("sum has no live region")
	}
	root := v.AsObject()
	f := jitFuncOf(root.funcData().meta)
	call := func() {
		t.Helper()
		if got, err := r.CallObject(root, Undefined(), []Value{fn}); err != nil || got != IntValue(1) {
			t.Fatalf("root: got %v, %v", got, err)
		}
	}
	call() // interpreted
	for range jitIdleRuns - 1 {
		call()
	}
	c := f.code.Load()
	if c == nil || c.idle.Load() != jitIdleRuns-1 {
		t.Fatalf("expected %d qualifying sessions", jitIdleRuns-1)
	}
	// Two entries use the budget. The callee's single iteration costs
	// one more tick, still within three ticks per full step (delete).
	f.fuel.Store(2)
	jitCfg.stats = true
	fuel := jitStats.exits[jitExitFuel].Load()
	entry := jitStats.exits[jitExitEntry].Load()
	steps := jitStats.exits[jitExitOp].Load()
	call()
	if got := f.fuel.Load(); got != -1 || jitStats.exits[jitExitFuel].Load() != fuel ||
		jitStats.exits[jitExitEntry].Load() != entry || jitStats.exits[jitExitOp].Load() != steps+1 {
		t.Fatalf("fuel %d, fuel exits %d, entry exits %d, op exits %d", got,
			jitStats.exits[jitExitFuel].Load()-fuel, jitStats.exits[jitExitEntry].Load()-entry, jitStats.exits[jitExitOp].Load()-steps)
	}
	if c.inRun.Load() || c.idle.Load() != 0 {
		t.Fatalf("negative fuel: inRun %v, streak %d", c.inRun.Load(), c.idle.Load())
	}
}

// A D overflow guard drops the remaining budget. The early return
// reaches no back edge, so only the two entries count against delete.
func TestJITFuelGuardReturn(t *testing.T) {
	r, get := jitStepRealm(t, true, `
	function sum(n) {
		var s = 1;
		while (n !== 0) {
			s += n;
			if (s > 100000) return s;
			n--;
		}
		return s;
	}
	function child() { return 0; }
	function root(fn, n, toggle) {
		delete fn.missing;
		var s = fn(n);
		if (!toggle) return s;
		toggle(); child(); toggle();
		return fn(n);
	}
	child(); child();
	for (var i = 0; i < 600; i++) sum(400);
	root(sum, 0); root(sum, 0);`)
	fn, root := get("sum"), get("root")
	callee := jitFuncOf(fn.AsObject().funcData().meta).code.Load()
	if callee == nil || callee.d == nil || len(callee.d.slot) == 0 {
		t.Fatal("sum has no loop slot")
	}
	reg := callee.d.regionAt(0)
	if reg == nil {
		t.Fatal("sum has no live loop region")
	}
	overflows := func() uint32 {
		var n uint32
		for i, e := range reg.reg.Exits {
			if e.Reason == opt.ExitOverflow {
				n += atomic.LoadUint32(&reg.cnt[i])
			}
		}
		return n
	}
	f := jitFuncOf(root.AsObject().funcData().meta)
	c := f.code.Load()
	if c == nil || c.idle.Load() != 1 {
		t.Fatal("expected one qualifying root session")
	}
	check := func(toggle Value, guards uint32, entries int64, streak int32) {
		t.Helper()
		f.fuel.Store(jitFuel)
		before := overflows()
		fuel := jitStats.exits[jitExitFuel].Load()
		entry := jitStats.exits[jitExitEntry].Load()
		steps := jitStats.exits[jitExitOp].Load()
		args := []Value{fn, IntValue(2147483647), toggle}
		if v, err := r.callValue(root, Undefined(), args); err != nil || v != IntValue(2147483648) {
			t.Fatalf("root: %v, %v", v, err)
		}
		gotGuards := overflows() - before
		gotFuel := jitStats.exits[jitExitFuel].Load() - fuel
		gotEntries := jitStats.exits[jitExitEntry].Load() - entry
		gotSteps := jitStats.exits[jitExitOp].Load() - steps
		if gotGuards != guards || gotFuel != 0 || gotEntries != entries || gotSteps != 1 {
			t.Fatalf("guards %d, fuel exits %d, entry exits %d, steps %d", gotGuards, gotFuel, gotEntries, gotSteps)
		}
		if f.fuel.Load() != 0 || c.idle.Load() != streak {
			t.Fatalf("fuel %d, streak %d, want 0 and %d", f.fuel.Load(), c.idle.Load(), streak)
		}
	}
	check(Undefined(), 1, 0, 2)
	// Refuse child before its tick. The entry refill lets the second
	// guard discard another positive budget, with three ticks used.
	limit := int64(1 << 40)
	toggle := nativeFn(r, func(Value, []Value) (Value, error) {
		r.SetMemoryLimit(limit)
		limit = 0
		return Undefined(), nil
	})
	check(toggle, 2, 1, 3)
	// Without the limit, child consumes a tick and exhausts the budget.
	check(nativeFn(r, func(Value, []Value) (Value, error) { return Undefined(), nil }), 2, 1, 0)
}

// A back edge polls before consuming fuel. If the interrupt clears before
// Go checks it, the resumed session still qualifies despite D's shorter refill.
func TestJITClearedPoll(t *testing.T) {
	r, get := jitStepRealm(t, true, `
	function work(n, arm) {
		let x = [n];
		while (n !== 0) { n--; arm(); }
		return x[0] + n;
	}
	work(0);`)
	fn := get("work")
	f := jitFuncOf(fn.AsObject().funcData().meta)
	c := f.code.Load()
	if c == nil || c.d == nil || c.idle.Load() != 1 {
		t.Fatal("expected one qualifying session with D enabled")
	}
	for i := range c.d.try {
		c.d.try[i] = jitOptTries // resume natively without a profiling window
	}
	jitCfg.sites, jitOptFast = true, true
	f.fuel.Store(jitFuel)
	before := jitStats.exits[jitExitFuel].Load()
	steps := jitStats.opExits[bytecode.NewArray].Load()
	var wg sync.WaitGroup
	arm := nativeFn(r, func(Value, []Value) (Value, error) {
		// jitRun counts the exit, then takes this lock in jitStatSite
		// before checking the flag. Clear it inside that interval.
		jitSiteStats.Lock()
		r.Interrupt("poll")
		wg.Go(func() {
			defer jitSiteStats.Unlock()
			defer r.ClearInterrupt()
			deadline := time.Now().Add(5 * time.Second)
			for jitStats.exits[jitExitFuel].Load() == before {
				if time.Now().After(deadline) {
					t.Error("timed out waiting for the native fuel exit")
					return
				}
				runtime.Gosched()
			}
		})
		return Undefined(), nil
	})
	v, err := r.callValue(fn, Undefined(), []Value{IntValue(1), arm})
	wg.Wait()
	if err != nil || v != IntValue(1) {
		t.Fatalf("resumed call: %v, %v", v, err)
	}
	exits := jitStats.exits[jitExitFuel].Load() - before
	arrays := jitStats.opExits[bytecode.NewArray].Load() - steps
	if exits != 1 || arrays != 1 || f.fuel.Load() != jitOptFuel0() || c.idle.Load() != 2 {
		t.Fatalf("fuel exits %d, array steps %d, fuel %d, streak %d", exits, arrays, f.fuel.Load(), c.idle.Load())
	}
}

func TestJITFuelRegionCall(t *testing.T) {
	// A return PC outside the baseline block identifies a region call.
	top := jitTop{c: &jitCode{d: &jitD{fi: -1}, block: &execmem.Block{}}}
	s := jitSess{fuel0: 10, steps: 1, refused: true}
	ctx := jitCtx{fuel: 7, exit: jitExitEntry, retPC: 1}
	s.setFuel(&ctx, jitFuel)
	jitOptCallDone(&ctx, &s, &top, 0)

	// One full step in three ticks advances the streak. A fourth tick breaks it.
	if used := s.fuel0 - ctx.fuel; s.exhausted || ctx.fuel != jitOptSmallFuel || used != 3 {
		t.Fatalf("left %d, want %d, used %d, exhausted %v", ctx.fuel, jitOptSmallFuel, used, s.exhausted)
	}
	top.c.noteRun(&s, ctx.fuel)
	if top.c.idle.Load() != 1 {
		t.Fatal("budget reduction counted as work")
	}
	ctx.fuel--
	top.c.noteRun(&s, ctx.fuel)
	if top.c.idle.Load() != 0 {
		t.Fatal("next tick did not break the streak")
	}
}

func TestJITFuelRefusedEntry(t *testing.T) {
	r, get := jitStepRealm(t, true, `
	function child(x) { return x+1; }
	function other(x) { return x+1; }
	function caller(n, fn) {
		var x=[0][0];
		while (n!==0) {
			x=fn(x);
			if (n===1) return x;
			n--;
		}
		return x;
	}
	other(0); other(0);
	for (var k=0;k<600;k++) caller(400, child);`)
	fn := get("caller")
	f := jitFuncOf(fn.AsObject().funcData().meta)
	c := f.code.Load()
	if c == nil || c.idle.Load() != 0 {
		t.Fatal("expected compiled caller with a fresh streak")
	}
	if _, live := jitOptSession(c, f); !live {
		t.Fatal("caller has no live loop region")
	}
	// Miss the region's callee guard and refuse the baseline call
	// before consuming its tick. The early return leaves the zero
	// budget untouched. Only the root entry counts against NewArray.
	r.SetMemoryLimit(1 << 40)
	before := jitStats.exits[jitExitEntry].Load()
	steps := jitStats.opExits[bytecode.NewArray].Load()
	if v, err := r.callValue(fn, Undefined(), []Value{IntValue(1), get("other")}); err != nil || v != IntValue(1) {
		t.Fatalf("caller: %v, %v", v, err)
	}
	if jitStats.exits[jitExitEntry].Load() != before+1 || jitStats.opExits[bytecode.NewArray].Load() != steps+1 {
		t.Fatal("expected one entry refusal and one array step")
	}
	if f.fuel.Load() != 0 || c.idle.Load() != 1 {
		t.Fatalf("fuel %d, streak %d", f.fuel.Load(), c.idle.Load())
	}
}
