//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"testing"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/execmem"
)

func jitStepRealm(t *testing.T, d bool, src string) (*Realm, func(string) Value) {
	t.Helper()
	if !execmem.Available() {
		t.Skip("no executable memory")
	}
	jitFreeze()
	if d && !(jitCfg.opt && jitOptArch && jitDStubAddr != 0) {
		t.Skip("D tier disabled")
	}
	saved, fast := jitCfg, jitOptFast
	t.Cleanup(func() { jitCfg, jitOptFast = saved, fast })
	jitCfg.on, jitCfg.opt, jitCfg.threshold, jitCfg.stats = true, d, 1, true
	jitOptFast = false
	r := NewRealm()
	if _, err := jitRunSource(t, r, src); err != nil {
		t.Fatal(err)
	}
	return r, func(name string) Value {
		t.Helper()
		v, err := r.Global.GetProp(r, InternKey(name))
		if err != nil || !v.IsObject() {
			t.Fatalf("%s: %v, %v", name, v, err)
		}
		return v
	}
}

func TestJITStepChild(t *testing.T) {
	r, get := jitStepRealm(t, false, `
	function leaf() { let x; for (let i=0;i<4;i++) x=[i]; return x[0]; }
	function root() { let n=0; for(let i=0;i<4;i++) n+=leaf(); return n; }
	for (var k=0;k<40;k++) leaf();
	root(); root(); root();`)
	leaf, root := get("leaf").AsObject().funcData(), get("root")
	if leaf.kind != FuncBytecode || !jitFuncOf(leaf.meta).code.Load().inRun.Load() {
		t.Fatal("leaf did not move to run")
	}
	// A step in the demoted leaf, with only one session per call,
	// proves that root still enters it natively.
	before, sessions := jitStats.opExits[bytecode.NewArray].Load(), jitStats.sessions.Load()
	for range jitIdleRuns {
		if v, err := r.callValue(root, Undefined(), nil); err != nil || v.String() != "12" {
			t.Fatalf("root: %v, %v", v, err)
		}
	}
	c := jitFuncOf(root.AsObject().funcData().meta).code.Load()
	steps := jitStats.opExits[bytecode.NewArray].Load() - before
	runs := jitStats.sessions.Load() - sessions
	if c.inRun.Load() || c.idle.Load() != 0 || runs != jitIdleRuns || steps != 16*jitIdleRuns {
		t.Fatalf("root streak %d, sessions %d, child steps %d", c.idle.Load(), runs, steps)
	}
}

func TestJITStepCalls(t *testing.T) {
	r, get := jitStepRealm(t, true, `
	function child(x) { return x+1; }
	function cold(x) { return x+1; }
	function wrapper(x) { return cold([x][0]); }
	function refused() { let v=0; for(let i=0;i<8;i++) v=child([v][0]); return v; }
	function sparse(x) { let v=[x][0]; for(let i=0;i<8;i++) v=child(v); return v; }
	child(0); child(0);`)
	child := get("child")
	// Keep the wrapper's callee interpreted, so its call goes through Go.
	cold := get("cold")
	jitFuncOf(cold.AsObject().funcData().meta).limit.Store(1000)
	check := func(name, want string, demote bool) {
		t.Helper()
		fn := get(name)
		before := jitStats.exits[jitExitEntry].Load()
		calls, steps := jitStats.exits[jitExitCall].Load(), jitStats.opExits[bytecode.NewArray].Load()
		for range jitIdleRuns + 2 {
			if v, err := r.callValue(fn, Undefined(), []Value{IntValue(1)}); err != nil || v.String() != want {
				t.Fatalf("%s: %v, %v", name, v, err)
			}
		}
		c := jitFuncOf(fn.AsObject().funcData().meta).code.Load()
		if c == nil || c.inRun.Load() != demote {
			t.Fatalf("%s: expected compiled code with inRun %v", name, demote)
		}
		if jitStats.opExits[bytecode.NewArray].Load()-steps < jitIdleRuns {
			t.Fatalf("%s: missing array steps", name)
		}
		if name == "wrapper" && jitStats.exits[jitExitCall].Load()-calls < jitIdleRuns {
			t.Fatal("missing calls through Go")
		}
		if name != "wrapper" && jitStats.exits[jitExitEntry].Load()-before < 8*jitIdleRuns {
			t.Fatalf("%s: missing entry refusals", name)
		}
	}
	check("wrapper", "2", false)
	if jitFuncOf(child.AsObject().funcData().meta).code.Load() == nil {
		t.Fatal("child not compiled")
	}
	r.SetMemoryLimit(1 << 40) // each native entry refuses before consuming fuel
	// Counting whole refills as work would spare refused. Losing the
	// ticks before each refill would instead demote sparse.
	check("refused", "8", true)
	check("sparse", "9", false)
}

func TestJITStepExhaustion(t *testing.T) {
	r, get := jitStepRealm(t, true, `
	function work(n, fail) {
		let x = [n-n];
		for (let i=0; i<n; i++) x[0]++;
		if (fail) throw x[0];
		return x[0];
	}`)
	fn := get("work")
	f := jitFuncOf(fn.AsObject().funcData().meta)
	f.limit.Store(1) // the first call starts the streak
	call := func(n int, fail bool) {
		t.Helper()
		v, err := r.callValue(fn, Undefined(), []Value{IntValue(n), Bool(fail)})
		if fail {
			if ex, ok := err.(*Exception); !ok || ex.Value != IntValue(n) {
				t.Fatalf("expected throw %d, got %v", n, err)
			}
		} else if err != nil || v != IntValue(0) {
			t.Fatalf("work(%d,%v): %v, %v", n, fail, v, err)
		}
	}
	for range jitIdleRuns - 1 {
		call(0, false)
	}
	c := f.code.Load()
	check := func(want int32) {
		t.Helper()
		if c.inRun.Load() || c.idle.Load() != want {
			t.Fatalf("inRun %v, streak %d, want native with streak %d", c.inRun.Load(), c.idle.Load(), want)
		}
	}
	check(jitIdleRuns - 1)
	call(0, true) // no exhaustion, no native return
	check(jitIdleRuns - 1)
	throws := jitStats.opExits[bytecode.Throw].Load()
	f.fuel.Store(1)
	call(2, true) // exhaust on the back edge, end in jitStepOp
	if jitStats.opExits[bytecode.Throw].Load() != throws+1 {
		t.Fatal("missing throw step")
	}
	call(0, false)
	check(1)
	for range jitIdleRuns - 2 {
		call(0, false)
	}
	check(jitIdleRuns - 1)
	jitOptFast = true
	windows := jitDStats.Windows.Load()
	f.fuel.Store(1)
	v, err := r.callValue(fn, Undefined(), []Value{IntValue(2), Bool(false)})
	if err != nil || v.String() != "2" || jitDStats.Windows.Load() != windows+1 {
		t.Fatalf("expected return from profiling window: %v, %v", v, err)
	}
	call(0, false)
	check(1)
}

func TestJITStepInterrupt(t *testing.T) {
	// Use separate templates so a second exhaustion cannot start a
	// profiling window and move the callback into the interpreter.
	t.Run("callback", func(t *testing.T) { jitStepInterrupt(t, true) })
	t.Run("backedge", func(t *testing.T) { jitStepInterrupt(t, false) })
}

func jitStepInterrupt(t *testing.T, immediate bool) {
	r, get := jitStepRealm(t, true, `
	function work(n, arm) {
		let x = [n];
		for (let i=0; i<n; i++) {
			if (i === 1) arm();
			x[0]++;
		}
		return x[0];
	}`)
	fn := get("work")
	f := jitFuncOf(fn.AsObject().funcData().meta)
	f.limit.Store(1)
	short := func() {
		t.Helper()
		if v, err := r.callValue(fn, Undefined(), []Value{IntValue(0)}); err != nil || v != IntValue(0) {
			t.Fatalf("short call: %v, %v", v, err)
		}
	}
	for range jitIdleRuns - 1 {
		short()
	}
	c := f.code.Load()
	if c.idle.Load() != jitIdleRuns-1 {
		t.Fatalf("initial streak %d", c.idle.Load())
	}
	// The callback runs after one back edge. With one tick the entry
	// consumes it and that edge exhausts fuel before we arm the interrupt.
	// A later interrupt-only exit must preserve that earlier exhaustion.
	for _, tc := range []struct {
		fuel   int64
		atArm  int64
		streak int32
	}{
		{jitFuel, 0, jitIdleRuns - 1},
		{1, 1, 0},
	} {
		before := jitStats.exits[jitExitFuel].Load()
		arm := nativeFn(r, func(Value, []Value) (Value, error) {
			if got := jitStats.exits[jitExitFuel].Load() - before; got != tc.atArm {
				t.Errorf("fuel exits before interrupt %d, want %d", got, tc.atArm)
			}
			r.Interrupt("stop")
			if immediate {
				return Undefined(), r.CheckInterrupt()
			}
			return Undefined(), nil
		})
		f.fuel.Store(tc.fuel)
		_, err := r.callValue(fn, Undefined(), []Value{IntValue(3), arm})
		r.ClearInterrupt()
		if ie, ok := err.(*InterruptedError); !ok || ie.Value != "stop" {
			t.Fatalf("%+v: expected interrupt, got %v", tc, err)
		}
		exits := jitStats.exits[jitExitFuel].Load() - before
		want := tc.atArm
		if !immediate {
			want++ // interrupt poll on the next back edge
		}
		if exits != want || c.idle.Load() != tc.streak || c.inRun.Load() {
			t.Fatalf("%+v: fuel exits %d, streak %d, inRun %v", tc, exits, c.idle.Load(), c.inRun.Load())
		}
	}
	short()
	if c.inRun.Load() || c.idle.Load() != 1 {
		t.Fatalf("after interrupt: inRun %v, streak %d", c.inRun.Load(), c.idle.Load())
	}
}
