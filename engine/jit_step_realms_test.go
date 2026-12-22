//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moejs/compiler"
	"github.com/MoeForge/moejs/internal/jit/execmem"
	"github.com/MoeForge/moejs/syntax"
)

// A live compute loop keeps sessions running even after the short path
// demotes the template. Further streaks must not count another transition.
func TestJITStepRealms(t *testing.T) {
	if !jitCfg.on || !jitCfg.opt || !jitOptArch || !execmem.Available() {
		t.Skip("requires the D tier")
	}
	saved, fast := jitCfg, jitOptFast
	defer func() { jitCfg, jitOptFast = saved, fast }()
	jitCfg.threshold, jitOptFast = 64, false

	s, err := syntax.ParseScript("steps.js", `(function(n) {
		let sum = 0;
		if (n) {
			for (let i = 0; i < n; i++) sum += i;
		} else {
			for (let i = 0; i < 12; i++) {
				try { throw i; } catch (e) { sum += e; }
			}
		}
		return sum;
	})`, syntax.Options{})
	if err != nil {
		t.Fatal(err)
	}
	code, err := compiler.CompileScript(s)
	if err != nil {
		t.Fatal(err)
	}
	var realms [4]*Realm
	var funcs [4]*Object
	var meta *funcMeta
	for i := range realms {
		r := NewRealm()
		v, err := r.RunScript(code)
		if err != nil {
			t.Fatal(err)
		}
		realms[i], funcs[i] = r, v.AsObject()
		m := funcs[i].funcData().meta
		if i != 0 && m != meta {
			t.Fatal("realms do not share a template")
		}
		meta = m
	}

	run := func(i, count int, steps bool) {
		n, want := IntValue(400), IntValue(79800)
		if steps {
			n, want = IntValue(0), IntValue(66)
		}
		for range count {
			got, err := realms[i].CallObject(funcs[i], Undefined(), []Value{n})
			if err != nil || got != want {
				t.Errorf("realm %d: got %v, %v, want %v", i, got, err, want)
				return
			}
		}
	}
	run(0, 600, false)
	f := jitFuncOf(meta)
	c := f.code.Load()
	if c == nil || c.inRun.Load() {
		t.Fatal("expected native sessions before the step streak")
	}
	if _, region := jitOptSession(c, f); !region {
		t.Fatal("compute loop has no live region")
	}
	before := jitStats.stepDemoted.Load()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range realms {
		wg.Go(func() {
			<-start
			run(i, 4*jitIdleRuns, i%2 == 0)
		})
	}
	close(start)
	wg.Wait()
	f.fuel.Store(jitFuel) // start the final streak with a full budget

	// Ensure a complete streak regardless of the concurrent scheduling,
	// then interrupt it with compute and give the steps another full turn.
	run(0, jitIdleRuns+1, true)
	if !c.inRun.Load() {
		t.Fatal("no transition after a full step streak")
	}
	run(1, 1, false)
	run(2, jitIdleRuns+1, true)
	if got := jitStats.stepDemoted.Load() - before; got != 1 {
		t.Errorf("counted %d step demotions, want one", got)
	}
	if c.entry == 0 || atomic.LoadUint64(&jitSlotOf(meta).bits) != uint64(c.entry) {
		t.Fatal("lost native call entry")
	}
}
