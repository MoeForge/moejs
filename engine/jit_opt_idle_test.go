//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moejs/internal/jit/execmem"
)

// Some tests disable the JIT before creating their first realm. Build
// the shared D stub under the process configuration regardless of order.
func TestMain(m *testing.M) {
	if jitCfg.on && jitCfg.opt {
		jitFreeze()
	}
	m.Run()
}

// TestJITIdleUnderD: with the D tier, small code whose sessions run idle
// moves to run for Go's calls as without it, measured by the fuel the
// session used (jitCode.noteRun; a D session starts on the fuel the
// template's last one left): a loop function that never got hot
// (cold) and short code without calls (sh). A loop function with a live
// region keeps its sessions however idle they run (hot,
// jitOptKeepSession): only a session enters the region. Short code whose
// call Go makes in every session (sc, a bound function's) is busy and
// keeps its sessions; without the D tier it moves (the baseline's measure sees
// no native call).
func TestJITIdleUnderD(t *testing.T) {
	if !execmem.Available() {
		t.Skip("no executable memory")
	}
	if !jitCfg.on || !jitCfg.opt || !jitOptArch {
		t.Skip("the D tier is off")
	}
	saved, fast := jitCfg, jitOptFast
	defer func() { jitCfg, jitOptFast = saved, fast }()
	jitOptFast = false
	jitCfg.on, jitCfg.threshold = true, 64
	r := NewRealm()
	v, err := jitRunSource(t, r, `function makeHot(){return function(a){var s=0;for(var i=0;i<a;i++)s+=i;return s}}
var hot=makeHot();
function makeCold(){return function(a){var s=0;for(var i=0;i<a;i++)s+=i;return s}}
var cold=makeCold();
var bf=function(x){return x}.bind(null);
function sh(o){return o.a+o.b+o.c+o.d+o.e+o.f+o.g+o.h+o.i+o.j+o.k+o.l+o.m+o.n+o.o+o.p+o.q+o.r+o.s+o.t}
function sc(o){return bf(o.a)+o.b+o.c+o.d+o.e+o.f+o.g+o.h+o.i+o.j+o.k+o.l+o.m+o.n+o.o+o.p+o.q+o.r+o.s+o.t}
var o={a:1,b:1,c:1,d:1,e:1,f:1,g:1,h:1,i:1,j:1,k:1,l:1,m:1,n:1,o:1,p:1,q:1,r:1,s:1,t:1}, r=0;
for (var k=0;k<600;k++) r+=hot(400);
for (var k=0;k<200;k++) r+=hot(0)+cold(0)+cold(1)+sh(o)+sc(o);
r`)
	if err != nil {
		t.Fatal(err)
	}
	if want := IntValue(600*400*399/2 + 200*40).String(); v.String() != want {
		t.Fatalf("got %v, want %s", v, want)
	}
	get := func(name string) (*FunctionData, *jitCode) {
		g, err := r.Global.GetProp(r, InternKey(name))
		if err != nil {
			t.Fatal(err)
		}
		fd := g.AsObject().funcData()
		f := jitFuncOf(fd.meta)
		if f == nil || f.code.Load() == nil {
			t.Fatalf("%s: not compiled", name)
		}
		return fd, f.code.Load()
	}
	plain := func(fd *FunctionData) bool { return fd.kind == FuncBytecode }
	for _, name := range []string{"cold", "sh"} {
		fd, c := get(name)
		if !c.inRun.Load() || !plain(fd) {
			t.Errorf("%s: inRun %v, plain kind %v after 200 idle sessions; want both", name, c.inRun.Load(), plain(fd))
		}
	}
	fd, c := get("sc")
	if code := fd.code; !jitShort(code) || jitTiny(code) {
		t.Fatalf("sc: %d words, short %v, tiny %v: want short code past the tiny bound", len(code.Code), jitShort(code), jitTiny(code))
	}
	if c.inRun.Load() || plain(fd) {
		t.Errorf("sc: inRun %v, plain kind %v; want neither (Go makes its call in every session)", c.inRun.Load(), plain(fd))
	}
	fd, c = get("hot")
	live := false
	if c.d != nil {
		for i := range c.d.slot {
			live = live || atomic.LoadUintptr(&c.d.slot[i]) != 0
		}
	}
	if !live {
		t.Fatal("hot: no live region after 240000 iterations")
	}
	if !c.inRun.Load() {
		t.Errorf("hot: inRun false after 200 idle sessions: the idle measure misses D's sessions")
	}
	if plain(fd) {
		t.Errorf("hot: moved to run with a live region")
	}

	jitCfg.stats = true
	before := jitDStats.KeptForRegion.Load()
	f := jitFuncOf(fd.meta)
	check := func(name, factory string, original *FunctionData, want int64) {
		t.Helper()
		if _, err := jitRunSource(t, r, "var "+name+"="+factory+"()"); err != nil {
			t.Fatal(err)
		}
		next, _ := get(name)
		if next == original || next.meta != original.meta || next.kind != funcJIT {
			t.Fatalf("%s: expected a new JIT closure of the same template", name)
		}
		if jitDStats.KeptForRegion.Load() != before {
			t.Fatal("closure creation counted as a region entry check")
		}
		v, err := jitRunSource(t, r, name+"(10)")
		if err != nil || v.String() != "45" || next.kind != funcJIT {
			t.Fatalf("%s: got %v, %v, kind %v", name, v, err, next.kind)
		}
		if got := jitDStats.KeptForRegion.Load() - before; got != want {
			t.Fatalf("%s: counted %d region checks, want %d", name, got, want)
		}
		before += want
	}
	check("live", "makeHot", fd, 1)
	// A live region keeps the JIT kind, but these calls start no session.
	args := []Value{IntValue(10)}
	if fd.kind != funcJIT {
		t.Fatal("expected CallObject to dispatch through jitEnterFrame")
	}
	const foreign = "TypeError: a function or generator of another realm runs only in its own realm"
	if _, err := NewRealm().CallObject(fd.object(), Undefined(), args); errorString(err) != foreign {
		t.Fatalf("cross-realm call: got %v, want %s", err, foreign)
	}
	if jitDStats.KeptForRegion.Load() != before {
		t.Fatal("cross-realm fallback counted as a session")
	}
	r.Interrupt("stop")
	_, err = r.CallObject(fd.object(), Undefined(), args)
	r.ClearInterrupt()
	if _, ok := err.(*InterruptedError); !ok {
		t.Fatalf("got %v, want an interrupt", err)
	}
	if got := jitDStats.KeptForRegion.Load() - before; got != 0 {
		t.Fatalf("counted %d sessions on fallback or interrupt, want zero", got)
	}
	f.profWant.Store(true)
	check("both", "makeHot", fd, 0)
	cold, _ := get("cold")
	jitFuncOf(cold.meta).profWant.Store(true)
	check("pending", "makeCold", cold, 0)
}
