//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moejs/internal/jit/execmem"
)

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
	if !jitCfg.opt || !jitOptArch {
		t.Skip("the D tier is off")
	}
	saved := jitCfg
	defer func() { jitCfg = saved }()
	jitCfg.on, jitCfg.threshold = true, 64
	r := NewRealm()
	v, err := jitRunSource(t, r, `function hot(a){var s=0;for(var i=0;i<a;i++)s+=i;return s}
function cold(a){var s=0;for(var i=0;i<a;i++)s+=i;return s}
var bf=function(x){return x}.bind(null);
function sh(o){return o.a+o.b+o.c+o.d+o.e+o.f+o.g+o.h+o.i+o.j+o.k+o.l+o.m+o.n+o.o+o.p+o.q+o.r+o.s+o.t}
function sc(o){return bf(o.a)+o.b+o.c+o.d+o.e+o.f+o.g+o.h+o.i+o.j+o.k+o.l+o.m+o.n+o.o+o.p+o.q+o.r+o.s+o.t}
var o={a:1,b:1,c:1,d:1,e:1,f:1,g:1,h:1,i:1,j:1,k:1,l:1,m:1,n:1,o:1,p:1,q:1,r:1,s:1,t:1}, r=0;
for (var k=0;k<300;k++) r+=hot(400);
for (var k=0;k<200;k++) r+=hot(0)+cold(0)+cold(1)+sh(o)+sc(o);
r`)
	if err != nil {
		t.Fatal(err)
	}
	if want := IntValue(300*400*399/2 + 200*40).String(); v.String() != want {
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
		t.Skip("hot's loop has no live region here: the region's guard is not exercised")
	}
	if !c.inRun.Load() {
		t.Errorf("hot: inRun false after 200 idle sessions: the idle measure misses D's sessions")
	}
	if plain(fd) {
		t.Errorf("hot: moved to run with a live region")
	}
}
