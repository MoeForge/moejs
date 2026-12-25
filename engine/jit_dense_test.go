//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/compiler"
	"github.com/MoeForge/moejs/internal/jit/execmem"
	"github.com/MoeForge/moejs/syntax"
)

// TestJITDenseCode checks the watch of call-dense code (jit_dense.go): a
// loop of builtin calls is demoted to run when its activations make many
// of them, whether Go or native code calls it, and keeps its results; it
// stays native when its loops run short, call a compiled function, call
// push (which native code makes) or do more than call; the test mode
// (threshold 0) never demotes. Each case runs without the D tier and,
// when it is on, with it: D must not undo a demotion nor make one.
func TestJITDenseCode(t *testing.T) {
	if !execmem.Available() {
		t.Skip("no executable memory")
	}
	saved := jitCfg
	defer func() { jitCfg = saved }()
	for _, d := range []bool{false, true} {
		if d && !(saved.opt && jitOptArch) {
			continue
		}
		t.Run(map[bool]string{false: "b1", true: "d"}[d], func(t *testing.T) {
			jitCfg = saved
			jitCfg.opt = d
			testJITDenseCode(t)
		})
	}
}

func testJITDenseCode(t *testing.T) {
	const lib = `var A = [1, 2, 3, 4];
function id(x) { return x; }
function g(a, n) { var r = 0; for (var i = 0; i < n; i++) r += a.lastIndexOf(3); return r; }
function gj(a, n) { var r = 0; for (var i = 0; i < n; i++) { r += a.lastIndexOf(3); id(i); } return r; }
function gp(n) { var b = []; for (var i = 0; i < n; i++) b.push(i); return b.length; }
function gw(a, n) { var r = 0; for (var i = 0; i < n; i++) { var x = i * 3 + 1, y = x ^ (i << 2), z = (x + y) & 255; r += z + a.lastIndexOf(3); } return r; }
function hg(n, m) { var r = 0; for (var k = 0; k < n; k++) r += g(A, m); return r; }
`
	for _, c := range []struct {
		name, fn, src string
		threshold     uint32
		dense, demote bool
	}{
		// From Go: 400 sessions of 200 builtin calls each.
		{"go", "g", "var r = 0; for (var k = 0; k < 400; k++) r += g(A, 200); r", 64, true, true},
		// From native code: hg's Calls of g, then through Go once demoted.
		{"native", "g", "var r = 0; for (var k = 0; k < 80; k++) r += hg(10, 200); r", 64, true, true},
		// Two builtin calls an activation: native calls of it stay native.
		{"short", "g", "var r = 0; for (var k = 0; k < 80; k++) r += hg(1000, 2); r", 64, true, false},
		// A compiled callee in the loop: its Call never leaves.
		{"jscall", "gj", "var r = 0; for (var k = 0; k < 400; k++) r += gj(A, 200); r", 64, true, false},
		// push, which native code makes (it leaves when the array grows).
		{"push", "gp", "var r = 0; for (var k = 0; k < 400; k++) r += gp(200); r", 64, true, false},
		// More than a call in the loop: not call-dense.
		{"work", "gw", "var r = 0; for (var k = 0; k < 400; k++) r += gw(A, 200); r", 64, false, false},
		// The test mode watches, never demotes.
		{"test mode", "g", "var r = 0; for (var k = 0; k < 400; k++) r += g(A, 200); r", 0, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			opt := jitCfg.opt
			defer func() { jitCfg.opt = opt }()
			jitCfg.on, jitCfg.opt = false, false
			w, err := jitRunSource(t, NewRealm(), lib+c.src)
			if err != nil {
				t.Fatal(err)
			}
			want := w.String()
			jitCfg.on, jitCfg.threshold, jitCfg.opt = true, c.threshold, opt
			n0 := jitStats.denseDemoted.Load()
			r := NewRealm()
			v, err := jitRunSource(t, r, lib+c.src)
			if err != nil {
				t.Fatal(err)
			}
			if v.String() != want {
				t.Fatalf("got %v, want %s", v, want)
			}
			fv, err := r.Global.GetProp(r, InternKey(c.fn))
			if err != nil {
				t.Fatal(err)
			}
			fd := fv.AsObject().funcData()
			f := jitFuncOf(fd.meta)
			if f == nil || f.code.Load() == nil {
				t.Fatalf("%s: not compiled", c.fn)
			}
			code := f.code.Load()
			if got := code.dense != nil; got != c.dense {
				t.Fatalf("%s: call-dense %v, want %v", c.fn, got, c.dense)
			}
			demoted := jitStats.denseDemoted.Load() != n0
			if demoted != c.demote || code.inRun.Load() != c.demote {
				t.Errorf("%s: demoted %v (inRun %v), want %v", c.fn, demoted, code.inRun.Load(), c.demote)
			}
			if entry := atomic.LoadUint64(&jitSlotOf(fd.meta).bits); (entry == 0) != c.demote {
				t.Errorf("%s: native call entry %#x, want it withdrawn: %v", c.fn, entry, c.demote)
			}
			if c.dense && !c.demote && c.name != "short" && c.name != "test mode" && c.name != "jscall" {
				if !code.dense.done.Load() {
					t.Errorf("%s: still watched, want the watch stopped", c.fn)
				}
			}
			// Once demoted, calls still run (through run) and return the
			// same.
			if v, err := jitRunSource(t, r, c.src); err != nil || v.String() != want {
				t.Errorf("again: got %v, %v, want %s", v, err, want)
			}
		})
	}
}

// TestJITDenseRegions checks the dense watch with the D tier's regions:
// code with a live region is not demoted (jitDenseNote) until the region
// is gone; demoted code gets no region (jitOptCompile), from a window that
// began before the demotion; a caller's region that calls demoted code,
// and leaves at every such call, is not killed for those exits
// (jitOptExitDemoted).
func TestJITDenseRegions(t *testing.T) {
	jitFreeze()
	if !execmem.Available() || !jitCfg.opt || !jitOptArch || jitDStubAddr == 0 || !jitOptFast {
		t.Skip("needs the D tier's test mode (MOEJS_JIT_OPT=1, MOEJS_JIT_THRESHOLD below 100)")
	}
	saved := jitCfg
	defer func() { jitCfg = saved }()
	const lib = `var A = [1, 2, 3, 4];
function g(a, n) { var r = 0; for (var i = 0; i < n; i++) r += a.lastIndexOf(3); return r; }
function hg(n, m) { var r = 0, q = 1; for (var k = 0; k < n; k++) { r += g(A, m); q = (q * 3 + k) ^ (q >> 2); q = q & 1023; } return r + q; }
`
	codeOf := func(t *testing.T, r *Realm, name string) (*FunctionData, *jitFunc, *jitCode) {
		t.Helper()
		fv, err := r.Global.GetProp(r, InternKey(name))
		if err != nil {
			t.Fatal(err)
		}
		fd := fv.AsObject().funcData()
		f := jitFuncOf(fd.meta)
		if f == nil {
			return fd, nil, nil
		}
		return fd, f, f.code.Load()
	}
	live := func(c *jitCode) *jitRegion {
		for i := range c.d.nregs() {
			if reg := c.d.regs[i].Load(); !reg.dead.Load() && atomic.LoadUintptr(&c.d.slot[reg.hi]) == reg.entry {
				return reg
			}
		}
		return nil
	}
	run := func(t *testing.T, r *Realm, src string) {
		t.Helper()
		if _, err := jitRunSource(t, r, src); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("callee", func(t *testing.T) {
		jitCfg = saved
		jitCfg.on, jitCfg.threshold = true, 64
		r := NewRealm()
		run(t, r, lib)
		// g's loop takes its first region: the sessions' fuel (64 back
		// edges in the test mode) runs out at its header, where a window
		// of 4 iterations is followed by the compile.
		var (
			fd  *FunctionData
			f   *jitFunc
			c   *jitCode
			reg *jitRegion
		)
		for k := 0; k < 1000 && reg == nil; k++ {
			run(t, r, "g(A, 70)")
			if fd, f, c = codeOf(t, r, "g"); c != nil && c.d != nil {
				reg = live(c)
			}
		}
		if reg == nil {
			t.Fatal("g: no region")
		}
		if c.dense == nil || c.dense.unseen.Load() != 0 || c.demoted() {
			t.Fatalf("g: call-dense %v, Calls not seen leaving %d, demoted %v; want watched, all seen, not demoted",
				c.dense != nil, c.dense.unseen.Load(), c.demoted())
		}
		snap := f.feedbackOf(len(fd.code.Code)).snapshot()
		// Go's look is due at g's next builtin call that leaves: the
		// code would be demoted (every Call seen, one activation), but
		// its region is live.
		if jitProfWanted(f) {
			t.Fatal("g: pending feedback would mask the live region")
		}
		c.dense.acts, c.dense.tick = 0, 0
		jitCfg.stats = true
		before := jitDStats.KeptForRegion.Load()
		run(t, r, "g(A, 2)")
		jitCfg.stats = saved.stats
		if got := jitDStats.KeptForRegion.Load() - before; got != 0 {
			t.Fatalf("g: dense probe counted %d sessions kept for a region, want zero", got)
		}
		if c.demoted() || c.inRun.Load() || live(c) != reg {
			t.Fatalf("g with a live region: demoted %v (inRun %v), region live %v; want not demoted, region live",
				c.demoted(), c.inRun.Load(), live(c) == reg)
		}
		if tick := atomic.LoadInt64(&c.dense.tick); tick <= 0 {
			t.Fatalf("g: tick %d: Go's look did not run", tick)
		}
		// The region's exits at lastIndexOf kill it, its recompiles fail
		// (side exits): with no region left, g is demoted.
		run(t, r, "var s = 0; for (var k = 0; k < 400; k++) s += g(A, 200); s")
		if !c.demoted() || live(c) != nil {
			t.Fatalf("g without a region: demoted %v, a region live %v; want demoted, none", c.demoted(), live(c) != nil)
		}
		// A compile of g from the feedback that made its region (a window
		// that began before the demotion) installs nothing: a region
		// would bring back g's sessions (jitOptKeepSession).
		if x, err := jitOptCompile(c, c.d, fd.code, reg.hi, snap); !errors.Is(err, errOptDemoted) {
			t.Fatalf("compile of demoted g: %v, %v; want %v", x != nil, err, errOptDemoted)
		}
		if keep, _ := jitOptSession(c, f); live(c) != nil || keep {
			t.Fatalf("demoted g: a region live %v, sessions kept %v; want neither", live(c) != nil, keep)
		}
		if v, err := jitRunSource(t, r, "g(A, 200)"); err != nil || v.String() != "400" {
			t.Fatalf("g(A, 200) = %v, %v; want 400", v, err)
		}
	})

	t.Run("caller", func(t *testing.T) {
		const src = "var r = 0; for (var k = 0; k < 20; k++) r += hg(100, 200); r"
		jitCfg = saved
		jitCfg.on, jitCfg.opt = false, false
		w, err := jitRunSource(t, NewRealm(), lib+src)
		if err != nil {
			t.Fatal(err)
		}
		jitCfg = saved
		jitCfg.on, jitCfg.threshold = true, 64
		r := NewRealm()
		v, err := jitRunSource(t, r, lib+src)
		if err != nil || v.String() != w.String() {
			t.Fatalf("got %v, %v; want %v", v, err, w)
		}
		if _, _, c := codeOf(t, r, "g"); c == nil || !c.demoted() {
			t.Fatal("g: not demoted")
		}
		// hg's region calls g directly: once g is demoted (its entry 0),
		// every call leaves the region. Those exits must not kill it.
		_, _, c := codeOf(t, r, "hg")
		if c == nil || c.d == nil || c.d.nregs() == 0 {
			t.Fatal("hg: no region")
		}
		for i := range c.d.nregs() {
			if reg := c.d.regs[i].Load(); reg.dead.Load() {
				t.Errorf("hg: region %d killed (%d made)", i, c.d.nregs())
			}
		}
		if live(c) == nil {
			t.Error("hg: no live region")
		}
	})
}

// TestJITDenseCalls checks which code jitDenseCalls takes.
func TestJITDenseCalls(t *testing.T) {
	for _, c := range []struct {
		src  string
		want int // Calls in loops, -1 for not call-dense
	}{
		{"function f(a) { for (var i = 0; i < 9; i++) a.indexOf(3); }", 1},
		{"function f(a) { for (var i = 0; i < 9; i++) { a.indexOf(3); a.indexOf(4); } }", 2},
		{"function f(a) { a.indexOf(3); }", -1},                                            // no loop
		{"function f(a) { var s = 0; for (var i = 0; i < 9; i++) s += i; return s; }", -1}, // no call
		{"function f(a) { for (var i = 0; i < 9; i++) new Array(3); }", -1},                // New
		{"function f(a) { for (var i = 0; i < 9; i++) a.push(...a); }", -1},                // spread
		{"function f(a) { var s = 0; for (var i = 0; i < 9; i++) { s += i * i + (s >> 3) - (i ^ s) + (s & 7) * 3; a.indexOf(s); } }", -1},
		{"function f(a) { for (var i = 0; i < 9; i++) a.indexOf(3); var s = 0; for (var j = 0; j < 9; j++) s += j * j + s; }", -1},
	} {
		fn := jitTestFunc(t, c.src)
		got := -1
		if pcs := jitDenseCalls(fn); pcs != nil {
			got = len(pcs)
		}
		if got != c.want {
			t.Errorf("%s: %d Calls, want %d", c.src, got, c.want)
		}
	}
}

// jitTestFunc compiles src, a script, and returns its function f.
func jitTestFunc(t *testing.T, src string) *bytecode.Function {
	t.Helper()
	s, err := syntax.ParseScript("f.js", src, syntax.Options{})
	if err != nil {
		t.Fatal(err)
	}
	code, err := compiler.CompileScript(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range code.Children {
		if c.Name == "f" {
			return c
		}
	}
	t.Fatalf("%s: no function f", src)
	return nil
}
