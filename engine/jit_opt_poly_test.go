//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"strconv"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/opt"
)

// TestJITCallSets: the templates of a polymorphic Call site, as windows
// merge them (jitFeedback.merge) and a compile reads them (Callees): the
// union of the windows' single callees and sets, up to
// opt.MaxPolyCallees; a fifth template, or a callee that is not a
// closure, leaves none.
func TestJITCallSets(t *testing.T) {
	code := []uint32{bytecode.EncodeABC(bytecode.Call, 0, 0, 0), bytecode.EncodeABC(bytecode.RetUndef, 0, 0, 0)}
	var tpl [5]*bytecode.Function
	for i := range tpl {
		tpl[i] = &bytecode.Function{Name: string(rune('a' + i))}
	}
	ptr := func(i int) unsafe.Pointer { return unsafe.Pointer(tpl[i]) }
	// window: a window that saw the callees at the Call (its hook's
	// record: Site.Callee, and the set once it saw two).
	window := func(callees ...unsafe.Pointer) *jitProf {
		p := &jitProf{code: code, sites: make([]opt.Site, len(code)), back: make([]uint32, len(code))}
		s := &p.sites[0]
		for _, c := range callees {
			s.Count++
			if old := s.Callee; old != nil && (old != c || c == opt.CalleePoly) {
				if p.csets == nil {
					p.csets = map[int]*jitCallSet{0: {}}
					p.csets[0].add(old)
				}
				p.csets[0].add(c)
			}
			s.Callee = jitJoinCallee(s.Callee, c)
		}
		return p
	}
	names := func(fns []*bytecode.Function) string {
		s := ""
		for _, f := range fns {
			s += f.Name
		}
		return s
	}
	fb := &jitFeedback{sites: make([]opt.Site, len(code)), back: make([]uint32, len(code))}
	for _, step := range []struct {
		p    *jitProf
		want string
	}{
		{window(ptr(0), ptr(0)), ""},            // one template: not polymorphic
		{window(ptr(1)), "ab"},                  // a second, in another window
		{window(ptr(0), ptr(2), ptr(0)), "abc"}, // a window's own set
		{window(ptr(3)), "abcd"},
		{window(ptr(1), ptr(3)), "abcd"},
		{window(ptr(4)), ""}, // a fifth
		{window(ptr(0)), ""},
	} {
		fb.merge(step.p, false)
		if got := names(fb.snapshot().Callees(0)); got != step.want {
			t.Fatalf("after %d windows: callees %q, want %q", fb.windows, got, step.want)
		}
	}
	// A callee that is not a closure (CalleePoly from the hook), before
	// or after the templates.
	for _, order := range [][]unsafe.Pointer{{opt.CalleePoly, ptr(0), ptr(1)}, {ptr(0), ptr(1), opt.CalleePoly}} {
		fb := &jitFeedback{sites: make([]opt.Site, len(code)), back: make([]uint32, len(code))}
		for _, c := range order {
			fb.merge(window(c), false)
		}
		if got := fb.snapshot().Callees(0); got != nil {
			t.Fatalf("with a callee that is not a closure: callees %q", names(got))
		}
		fb = &jitFeedback{sites: make([]opt.Site, len(code)), back: make([]uint32, len(code))}
		fb.merge(window(order...), false)
		if got := fb.snapshot().Callees(0); got != nil {
			t.Fatalf("with a callee that is not a closure, one window: callees %q", names(got))
		}
	}
	// A region left by the callee guard of a one-template Call
	// (jitOptKill): the site opens with that template, which alone is no
	// dispatch; the next window's adds the second.
	fb = &jitFeedback{sites: make([]opt.Site, len(code)), back: make([]uint32, len(code))}
	fb.merge(window(ptr(0), ptr(0)), false)
	if !fb.openCallees(0) || fb.sites[0].Callee != opt.CalleePoly {
		t.Fatalf("one template: not opened (callee %p)", fb.sites[0].Callee)
	}
	if got := fb.snapshot().Callees(0); got != nil {
		t.Fatalf("opened with one template: callees %q", names(got))
	}
	fb.merge(window(ptr(0)), false)
	if got := fb.snapshot().Callees(0); got != nil {
		t.Fatalf("no second template: callees %q", names(got))
	}
	fb.merge(window(ptr(2)), false)
	if got := names(fb.snapshot().Callees(0)); got != "ac" {
		t.Fatalf("opened, then a second template: callees %q, want \"ac\"", got)
	}
	// With room (two of four), the set stays open; full, or with a
	// callee that is not a closure, it does not open (the exits count).
	if !fb.openCallees(0) {
		t.Fatal("two templates: not opened")
	}
	fb.merge(window(ptr(1), ptr(3)), false)
	if fb.openCallees(0) {
		t.Fatal("four templates: opened")
	}
	fb = &jitFeedback{sites: make([]opt.Site, len(code)), back: make([]uint32, len(code))}
	fb.merge(window(ptr(0), opt.CalleePoly), false)
	if fb.openCallees(0) {
		t.Fatal("a callee that is not a closure: opened")
	}
	fb = &jitFeedback{sites: make([]opt.Site, len(code)), back: make([]uint32, len(code))}
	if fb.openCallees(0) || fb.openCallees(5) {
		t.Fatal("no callee: opened")
	}

	// The snapshot is a copy: a later merge does not change it.
	fb = &jitFeedback{sites: make([]opt.Site, len(code)), back: make([]uint32, len(code))}
	fb.merge(window(ptr(0), ptr(1)), false)
	snap := fb.snapshot()
	fb.merge(window(ptr(2)), false)
	if got := names(snap.Callees(0)); got != "ab" {
		t.Fatalf("snapshot changed: %q", got)
	}
}

// jitPolySrc calls, in loops, methods of four classes through one site,
// a function that calls the one it is given, and a fifth class late; the
// D tier inlines the polymorphic sites by template (MOEJS_JIT_OPT=1), and
// the results are the interpreter's.
const jitPolySrc = `
function A(v) { this.v = v; } A.prototype.get = function () { return this.v * 2; };
function B(v) { this.v = v; } B.prototype.get = function () { return this.v + 1; };
function C(v) { this.v = v; } C.prototype.get = function () { return this.v - 3; };
function D(v) { this.v = v; } D.prototype.get = function () { return -this.v; };
function E(v) { this.v = v; } E.prototype.get = function () { return this.v * this.v; };
function twice(f, x) { return f(x) + f(x + 1); }
function inc(x) { return x + 1; }
function dbl(x) { return x * 2; }
function run(n, late) {
  var os = [new A(1), new B(2), new C(3), new D(4)], s = 0, t = 0;
  for (var i = 0; i < n; i++) {
    var o = os[i & 3];
    if (late && i > n - 50) o = new E(i & 7);
    s += o.get();
    t += twice((i & 1) ? inc : dbl, i & 15);
  }
  return s + "," + t;
}
var r = [];
for (var k = 0; k < 30; k++) r.push(run(2000, k > 25));
r.join(";")`

func TestJITPolyInline(t *testing.T) {
	r := NewRealm()
	v, err := jitRunSource(t, r, jitPolySrc)
	if err != nil {
		t.Fatal(err)
	}
	// The same program without the JIT's help: the interpreter's result
	// in a realm with the JIT off would need another process; the sums
	// are computed here instead.
	run := func(n int, late bool) string {
		get := []func(v int) int{func(v int) int { return v * 2 }, func(v int) int { return v + 1 }, func(v int) int { return v - 3 }, func(v int) int { return -v }}
		vs := []int{1, 2, 3, 4}
		s, u := 0, 0
		for i := 0; i < n; i++ {
			if late && i > n-50 {
				e := i & 7
				s += e * e
			} else {
				s += get[i&3](vs[i&3])
			}
			x := i & 15
			if i&1 != 0 {
				u += (x + 1) + (x + 2)
			} else {
				u += x*2 + (x+1)*2
			}
		}
		return strconv.Itoa(s) + "," + strconv.Itoa(u)
	}
	want := ""
	for k := 0; k < 30; k++ {
		if k > 0 {
			want += ";"
		}
		want += run(2000, k > 25)
	}
	if got := v.String(); got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}
	if jitCfg.opt {
		polys, inl := 0, 0
		jitOptRegions.mu.Lock()
		for _, x := range jitOptRegions.all {
			polys += x.reg.Stats.PolyCalls
			inl += x.reg.Stats.Inlined
		}
		jitOptRegions.mu.Unlock()
		t.Logf("D regions in the process: %d polymorphic calls inlined, %d callees inlined", polys, inl)
	}
}

// jitColdSrc: get's recorded frames (the first ones, while every d is 1)
// never take its second arm. Once d is 0, the inlined get leaves the D
// region there (opt.ExitCold) until the region is killed; the engine then
// records get's frames again, and the next compile inlines both arms.
const jitColdSrc = `
function S(v) { this.v = v; this.d = 1; this.w = v * 3; }
S.prototype.get = function () { if (this.d > 0) return this.v; return this.w; };
function run(os, n) { var s = 0; for (var i = 0; i < n; i++) s += os[i & 7].get(); return s; }
var os = [];
for (var j = 0; j < 8; j++) os.push(new S(j));
var r = [];
for (var k = 0; k < 40; k++) r.push(run(os, 4096));
for (var j = 0; j < 8; j++) os[j].d = 0;
for (var k = 0; k < 40; k++) r.push(run(os, 4096));
r.join()`

func TestJITColdArmRearm(t *testing.T) {
	r := NewRealm()
	v, err := jitRunSource(t, r, jitColdSrc)
	if err != nil {
		t.Fatal(err)
	}
	want := ""
	for k := 0; k < 80; k++ {
		if k > 0 {
			want += ","
		}
		s := 512 * 28 // n/8 of 0+1+...+7
		if k >= 40 {
			s *= 3
		}
		want += strconv.Itoa(s)
	}
	if got := v.String(); got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}
	if !jitCfg.opt || !jitCfg.stats || !jitOptFast {
		return // the D tier's regions, in the test modes (short windows and fuel)
	}
	// A region of run left at get's cold arm, and the region compiled
	// after it inlines get and stays.
	var cold, last *jitRegion
	jitOptRegions.mu.Lock()
	for _, x := range jitOptRegions.all {
		if x.fn.Name != "run" {
			continue
		}
		last = x
		for i, e := range x.reg.Exits {
			if e.Reason == opt.ExitCold && atomic.LoadUint32(&x.cnt[i]) > 0 {
				cold = x
			}
		}
	}
	jitOptRegions.mu.Unlock()
	if cold == nil || last == nil || last == cold {
		t.Fatalf("no region of run left at the cold arm and compiled again (cold %v, last %v)", cold != nil, last != nil)
	}
	if last.dead.Load() || last.reg.Stats.Inlined == 0 {
		t.Fatalf("the last region of run: dead %v, inlined %d", last.dead.Load(), last.reg.Stats.Inlined)
	}
	for i, e := range last.reg.Exits {
		if e.Reason == opt.ExitCold {
			t.Fatalf("the last region of run still exits at a cold arm (exit %d, taken %d)", i, atomic.LoadUint32(&last.cnt[i]))
		}
	}
}

// TestJITRearmCallee: rearmCallee finds a template among the callees the
// windows recorded, and theirs, down to jitRearmDepth calls (opt's nested
// inlining), through a cycle of calls, and resets its recorded frames.
func TestJITRearmCallee(t *testing.T) {
	var fns [5]*bytecode.Function
	var fs [5]*jitFunc
	var fbs [5]*jitFeedback
	for i := range fns {
		fns[i] = &bytecode.Function{Name: string(rune('a' + i))}
		fs[i] = &jitFunc{}
		fbs[i] = &jitFeedback{}
		fs[i].fb.Store(fbs[i])
		fs[i].profRuns.Store(jitProfCalleeRuns)
	}
	// a calls b, b calls c, c calls d and a (a cycle), d calls e.
	fbs[0].callees = map[*bytecode.Function]*jitFunc{fns[1]: fs[1]}
	fbs[1].callees = map[*bytecode.Function]*jitFunc{fns[2]: fs[2]}
	fbs[2].callees = map[*bytecode.Function]*jitFunc{fns[3]: fs[3], fns[0]: fs[0]}
	fbs[3].callees = map[*bytecode.Function]*jitFunc{fns[4]: fs[4]}
	// From a's feedback: b, c and d are one, two and three calls down; e
	// is four, past the deepest inline.
	for i, want := range []bool{true, true, true, false} {
		fn := fns[i+1]
		if got := fbs[0].rearmCallee(fn); got != want {
			t.Fatalf("%s: found %v, want %v", fn.Name, got, want)
		}
		if runs := fs[i+1].profRuns.Load(); (runs == 0) != want {
			t.Fatalf("%s: recorded frames %d after the search (found %v)", fn.Name, runs, want)
		}
	}
	if fbs[0].rearmCallee(nil) || fbs[0].rearmCallee(&bytecode.Function{}) {
		t.Fatal("found a template no window called")
	}
	// a, which c calls, is found from b's feedback through the cycle.
	if !fbs[1].rearmCallee(fns[0]) || fs[0].profRuns.Load() != 0 {
		t.Fatal("a: not found from b through c")
	}
}

// TestJITNoteCallee: a template a region's exit at a Call found
// (noteCallee) joins the site's templates: a one-template site opens with
// both, a set takes it while there is room, and a set it filled opens
// once more for the next compile (openCallees), then no longer; a callee
// that is not a closure ends the set.
func TestJITNoteCallee(t *testing.T) {
	code := []uint32{bytecode.EncodeABC(bytecode.Call, 0, 0, 0), bytecode.EncodeABC(bytecode.RetUndef, 0, 0, 0)}
	var tpl [5]*bytecode.Function
	for i := range tpl {
		tpl[i] = &bytecode.Function{Name: string(rune('a' + i))}
	}
	ptr := func(i int) unsafe.Pointer { return unsafe.Pointer(tpl[i]) }
	names := func(fns []*bytecode.Function) string {
		s := ""
		for _, f := range fns {
			s += f.Name
		}
		return s
	}
	fb := &jitFeedback{sites: make([]opt.Site, len(code)), back: make([]uint32, len(code))}
	fb.noteCallee(0, ptr(0), nil) // no call seen: nothing
	if fb.sites[0].Callee != nil {
		t.Fatal("a site with no callee took one")
	}
	fb.sites[0].Callee = ptr(0)
	fb.noteCallee(0, ptr(0), nil) // its own template: nothing
	if fb.sites[0].Callee != ptr(0) || fb.csets[0] != nil {
		t.Fatal("the site's own template opened it")
	}
	f := &jitFunc{}
	fb.noteCallee(0, ptr(1), f)
	if got := names(fb.snapshot().Callees(0)); got != "ab" || fb.callees[tpl[1]] != f {
		t.Fatalf("one template, then another: callees %q (jitFunc recorded %v)", got, fb.callees[tpl[1]] == f)
	}
	fb.noteCallee(0, ptr(2), nil)
	fb.noteCallee(0, ptr(3), nil)
	if got := names(fb.snapshot().Callees(0)); got != "abcd" {
		t.Fatalf("callees %q, want abcd", got)
	}
	// Full, but grown since openCallees last looked: open once.
	if !fb.openCallees(0) {
		t.Fatal("a set the exits filled: not opened")
	}
	if fb.openCallees(0) {
		t.Fatal("a full set, not grown: opened")
	}
	fb.noteCallee(0, ptr(1), nil) // already there
	if fb.openCallees(0) {
		t.Fatal("a full set, a template it had: opened")
	}
	fb.noteCallee(0, ptr(4), nil) // a fifth
	if got := fb.snapshot().Callees(0); got != nil || fb.openCallees(0) {
		t.Fatalf("a fifth template: callees %q", names(got))
	}
	fb = &jitFeedback{sites: make([]opt.Site, len(code)), back: make([]uint32, len(code))}
	fb.sites[0].Callee = ptr(0)
	fb.noteCallee(0, ptr(1), nil)
	fb.noteCallee(0, opt.CalleePoly, nil)
	if got := fb.snapshot().Callees(0); got != nil || fb.openCallees(0) {
		t.Fatalf("a callee that is not a closure: callees %q", names(got))
	}
}

// jitFirstSrc: C's get is called only at each loop's first iteration,
// which no window (they start at back edges) sees; the region's dispatch
// on A and B leaves there, the call made in Go after the exit adds C to
// the site and records its frame, and the next compile dispatches on all
// three.
const jitFirstSrc = `
function A(v) { this.v = v; } A.prototype.get = function () { return this.v * 2; };
function B(v) { this.v = v; } B.prototype.get = function () { return this.v + 1; };
function C(v) { this.v = v; } C.prototype.get = function () { return this.v - 3; };
function first(os, n) { var s = 0; for (var i = 0; i < n; i++) s += os[i].get(); return s; }
var os = [new C(5)];
for (var j = 1; j < 512; j++) os.push((j & 1) ? new A(j) : new B(j));
var r = [];
for (var k = 0; k < 300; k++) r.push(first(os, 512));
r.join()`

func TestJITExitAddsCallee(t *testing.T) {
	r := NewRealm()
	v, err := jitRunSource(t, r, jitFirstSrc)
	if err != nil {
		t.Fatal(err)
	}
	s := 5 - 3
	for j := 1; j < 512; j++ {
		if j&1 != 0 {
			s += j * 2
		} else {
			s += j + 1
		}
	}
	want := strconv.Itoa(s)
	for k := 1; k < 300; k++ {
		want += "," + strconv.Itoa(s)
	}
	if got := v.String(); got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}
	if !jitCfg.opt || !jitCfg.stats || !jitOptFast {
		return // the D tier's regions, in the test modes (short windows and fuel)
	}
	var last *jitRegion
	jitOptRegions.mu.Lock()
	for _, x := range jitOptRegions.all {
		if x.fn.Name == "first" {
			last = x
		}
	}
	jitOptRegions.mu.Unlock()
	if last == nil {
		t.Fatal("no region of first")
	}
	if st := last.reg.Stats; last.dead.Load() || st.PolyCalls != 1 || st.Inlined != 3 {
		t.Fatalf("the last region of first: dead %v, polymorphic calls %d, inlined %d; want a live one dispatching on A, B and C",
			last.dead.Load(), st.PolyCalls, st.Inlined)
	}
	for i, e := range last.reg.Exits {
		if n := atomic.LoadUint32(&last.cnt[i]); n > 0 && e.Reason == opt.ExitCallee {
			t.Fatalf("the last region of first left at its Call %d times", n)
		}
	}
}
