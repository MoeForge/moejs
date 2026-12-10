package opt_test

import (
	"math"
	"testing"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/opt"
	"github.com/MoeForge/moejs/internal/jit/opt/exectest"
)

// Polymorphic inlining: ploop calls f1, f2 or f3 by i & 3 at one Call;
// wloop calls pw, which calls the g it is given (f1 or f2) at its own.
const pinlSrc = `
function pa(x) { return x * 0.5; }
function pb(x) { return x + 1.25; }
function pc(x) { return x - 3; }
function pd(x) { return x * x; }
function pe(x) { return x + x; }
function ploop(f1, f2, f3, a, n) {
  var s = 0.25;
  for (var i = 0; i < n; i++) {
    var f = f3, k = i & 3;
    if (k < 2) f = f2;
    if (k < 1) f = f1;
    s = f(a[i]) + s;
  }
  return s;
}
function pw(g, x) { return g(x) + 1; }
function wloop(w, f1, f2, a, n) {
  var s = 0.25;
  for (var i = 0; i < n; i++) {
    var f = f1;
    if ((i & 1) > 0) f = f2;
    s = w(f, a[i]) + s;
  }
  return s;
}`

var polyGo = map[string]func(float64) float64{
	"pa": func(x float64) float64 { return x * 0.5 },
	"pb": func(x float64) float64 { return x + 1.25 },
	"pc": func(x float64) float64 { return x - 3 },
	"pd": func(x float64) float64 { return x * x },
	"pe": func(x float64) float64 { return x + x },
}

func ploopGo(a []float64, f [3]func(float64) float64) float64 {
	s := 0.25
	for i := range a {
		g := f[2]
		switch i & 3 {
		case 0:
			g = f[0]
		case 1:
			g = f[1]
		}
		s = g(a[i]) + s
	}
	return s
}

func wloopGo(a []float64, f [2]func(float64) float64) float64 {
	s := 0.25
	for i := range a {
		g := f[i&1]
		s = g(a[i]) + 1 + s
	}
	return s
}

// pinlFB is the feedback of a function of pinlSrc: the kind of each
// operand by op, position and register (kind), its Call's Site.Callee and,
// when that is CalleePoly, the templates PolyCalleeFeedback gives.
type pinlFB struct {
	fn      *bytecode.Function
	kind    func(op bytecode.Op, i, r int) opt.Kinds
	callee  unsafe.Pointer
	callees []*bytecode.Function
	cfbs    map[*bytecode.Function]opt.Feedback
	cold    map[int]bool // pcs that never ran: no feedback
}

func (f *pinlFB) Site(pc int) opt.Site {
	var s opt.Site
	if f.cold[pc] {
		return s
	}
	s.Count = 1000
	op := bytecode.DecodeOp(f.fn.Code[pc])
	res, p1, p2 := opt.SiteOperands(f.fn, pc)
	for i, r := range [3]int{res, p1, p2} {
		if r >= 0 {
			s.Kinds[i] = f.kind(op, i, r)
		}
	}
	if op == bytecode.Call {
		s.Callee = f.callee
	}
	return s
}

func (f *pinlFB) BackEdges(pc int) uint32 {
	w := f.fn.Code[pc]
	if op := bytecode.DecodeOp(w); (op.Jumps() || op == bytecode.Jmp) && bytecode.DecodeSBx(w) < 0 {
		return 100000
	}
	return 0
}

func (f *pinlFB) CalleeFeedback(callee *bytecode.Function) opt.Feedback { return f.cfbs[callee] }

func (f *pinlFB) Callees(pc int) []*bytecode.Function {
	if bytecode.DecodeOp(f.fn.Code[pc]) != bytecode.Call {
		return nil
	}
	return f.callees
}

// callKinds are a Call's: a number result, the callee, an undefined this.
var callKinds = [3]opt.Kinds{opt.KDouble, opt.KFunction, opt.KUndefined}

// ploopKind: r0-r2 and r7 (f) functions, r3 the array, r5 (s), r14 (the
// element) and r12 (the call's result) doubles; r12 is also the callee's
// copy (Move r12 r7); the rest int32.
func ploopKind(op bytecode.Op, i, r int) opt.Kinds {
	switch {
	case op == bytecode.Call:
		return callKinds[i]
	case op == bytecode.Move && r == 12, r <= 2, r == 7:
		return opt.KFunction
	case r == 3:
		return opt.KArray
	case r == 5, r == 12, r == 14:
		return opt.KDouble
	}
	return opt.KInt32
}

// wloopKind: r0-r2, r7 (f) and r12 (g) functions, r3 the array, r5, r13
// (the element) and r10 (the call's result, also w's copy) doubles; the
// rest int32.
func wloopKind(op bytecode.Op, i, r int) opt.Kinds {
	switch {
	case op == bytecode.Call:
		return callKinds[i]
	case op == bytecode.Move && r == 10, r <= 2, r == 7, r == 12:
		return opt.KFunction
	case r == 3:
		return opt.KArray
	case r == 5, r == 10, r == 13:
		return opt.KDouble
	}
	return opt.KInt32
}

// pwKind: g (r0, and r3 before the call) a function, the rest doubles.
func pwKind(op bytecode.Op, i, r int) opt.Kinds {
	switch {
	case op == bytecode.Call:
		return callKinds[i]
	case op == bytecode.Move && r == 3, r == 0:
		return opt.KFunction
	}
	return opt.KDouble
}

type pinlCase struct {
	fns  map[string]*bytecode.Function
	objs map[unsafe.Pointer]string // a function object's Obj -> its template's name
}

func newPinl(t *testing.T) *pinlCase {
	pc := &pinlCase{fns: map[string]*bytecode.Function{}, objs: map[unsafe.Pointer]string{}}
	for _, n := range []string{"pa", "pb", "pc", "pd", "pe", "ploop", "pw", "wloop"} {
		pc.fns[n] = compileJS(t, pinlSrc, n)
	}
	return pc
}

func (pc *pinlCase) numFB(n string) opt.Feedback { return &numberFB{fn: pc.fns[n], k: opt.KDouble} }

// ploopFB is ploop's feedback with the Call's templates.
func (pc *pinlCase) ploopFB(names ...string) *pinlFB {
	fb := &pinlFB{fn: pc.fns["ploop"], kind: ploopKind, callee: opt.CalleePoly, cfbs: map[*bytecode.Function]opt.Feedback{}}
	for _, n := range names {
		// Every template has feedback (numbers, which the refused ones
		// need not match): only inlinable refuses one.
		fb.callees = append(fb.callees, pc.fns[n])
		fb.cfbs[pc.fns[n]] = pc.numFB(n)
	}
	return fb
}

// fo returns a closure of the template n in s's realm; code, when not
// nil, is its compiled entry.
func (pc *pinlCase) fo(s *exectest.Session, n string, code *exectest.Code) *exectest.FuncObject {
	f := fObject(s, pc.fns[n])
	if code != nil {
		f.Entry = code.Base()
	}
	pc.objs[unsafe.Pointer(&f.Obj)] = n
	return f
}

// interpCall is the test interpreter's call of a template of pinlSrc.
func (pc *pinlCase) interpCall(t *testing.T) callFunc {
	return func(fo *exectest.FuncObject, args []exectest.Value) exectest.Value {
		n := pc.objs[unsafe.Pointer(&fo.Obj)]
		if n == "pw" {
			g := polyGo[pc.objs[args[0].Ptr]]
			return num(g(math.Float64frombits(args[1].Bits)) + 1)
		}
		g := polyGo[n]
		if g == nil {
			t.Fatalf("interp: a call of %q", n)
		}
		return num(g(math.Float64frombits(args[0].Bits)))
	}
}

func polyArgs(n int) []float64 {
	xs := make([]float64, n)
	for i := range xs {
		xs[i] = float64(i%7) - 1.5
	}
	return xs
}

// finish runs the region from its entry to its end (fuel exits resumed)
// and the interpreter on, and checks the result; it returns the exits
// other than fuel's and the end's (the reason of the first).
func (pc *pinlCase) finish(t *testing.T, fn *bytecode.Function, s *exectest.Session, r *opt.Region, c *exectest.Code, want float64) (exitPC int, reason opt.Reason) {
	t.Helper()
	exitPC = -1
	for {
		p, _, why, _ := run(s, r, c)
		if why == opt.ExitFuel {
			s.Ctx.Fuel = 1 << 20
			continue
		}
		exitPC, reason = p, why
		break
	}
	retPC := interpWithCalls(t, fn, s, nil, exitPC, -1, pc.interpCall(t))
	got := s.Frames[int(bytecode.DecodeA(fn.Code[retPC]))]
	if got.Ptr != nil || math.Float64frombits(got.Bits) != want {
		t.Fatalf("result %v, want %v (exit at pc %d, %s)", math.Float64frombits(got.Bits), want, exitPC, reason)
	}
	return exitPC, reason
}

func callPCOf(fn *bytecode.Function) int {
	for pc := 0; pc < len(fn.Code); pc += 1 + bytecode.DecodeOp(fn.Code[pc]).ExtraWords() {
		if bytecode.DecodeOp(fn.Code[pc]) == bytecode.Call {
			return pc
		}
	}
	return -1
}

// TestInlinePoly: ploop's Call, which saw pa, pb and pc (or pa and pb),
// dispatches on the template among the inlined bodies, with no call in
// the region; a callee of no template seen, or a guard failing (another
// realm, the depth), exits at the Call before anything of the call.
func TestInlinePoly(t *testing.T) {
	skipNoExec(t)
	p := newPinl(t)
	loop := p.fns["ploop"]
	callPC := callPCOf(loop)
	const N = 1000
	xs := polyArgs(N)
	setup := func(s *exectest.Session, r *opt.Region, fs [3]*exectest.FuncObject) {
		for i, f := range fs {
			s.Frames[i] = objVal(&f.Obj)
		}
		s.Frames[3] = objVal(&newArray(xs).Obj)
		s.Frames[4] = num(N)
		interpPrologue(t, loop, s, r.EntryPC)
	}
	want := ploopGo(xs, [3]func(float64) float64{polyGo["pa"], polyGo["pb"], polyGo["pc"]})

	// All three seen: each inlined, none called.
	o := inlineOptions()
	o.Dump = true
	r, c := region(t, loop, p.ploopFB("pa", "pb", "pc"), o)
	t.Log(r.IR)
	if r.Stats.Inlined != 3 || r.Stats.PolyCalls != 1 || len(r.Calls) != 0 {
		t.Fatalf("inlined %d, poly calls %d, call sites %d, want 3, 1, 0", r.Stats.Inlined, r.Stats.PolyCalls, len(r.Calls))
	}
	s := exectest.NewSession()
	setup(s, r, [3]*exectest.FuncObject{p.fo(s, "pa", nil), p.fo(s, "pb", nil), p.fo(s, "pc", nil)})
	if pc, why := p.finish(t, loop, s, r, c, want); why != opt.ExitEnd {
		t.Fatalf("exit at pc %d reason %s, want the loop's end", pc, why)
	}
	if s.Ctx.LastRet != 0 {
		t.Fatalf("a call made (return address %#x)", s.Ctx.LastRet)
	}
	// Guards failing at the dispatch: an exit at the Call, the frame as
	// before the call.
	for _, tc := range []struct {
		name string
		mod  func(s *exectest.Session, f *exectest.FuncObject)
	}{
		{"other realm", func(s *exectest.Session, f *exectest.FuncObject) { f.Realm = 0x0bad }},
		{"depth", func(s *exectest.Session, f *exectest.FuncObject) { s.Ctx.Depth = 4096 }},
	} {
		s := exectest.NewSession()
		f1 := p.fo(s, "pa", nil)
		tc.mod(s, f1)
		setup(s, r, [3]*exectest.FuncObject{f1, p.fo(s, "pb", nil), p.fo(s, "pc", nil)})
		pc, _, why, _ := run(s, r, c)
		if why != opt.ExitCallee || pc != callPC {
			t.Fatalf("%s: exit at pc %d reason %s, want the Call (pc %d), callee", tc.name, pc, why, callPC)
		}
		if tc.name == "depth" {
			continue // the interpreter does not model the depth limit
		}
		f1.Realm = s.Ctx.Realm
		retPC := interpWithCalls(t, loop, s, nil, pc, -1, p.interpCall(t))
		if got := s.Frames[int(bytecode.DecodeA(loop.Code[retPC]))]; math.Float64frombits(got.Bits) != want {
			t.Fatalf("%s: result %v, want %v", tc.name, math.Float64frombits(got.Bits), want)
		}
	}
	c.Free()

	// pa and pb seen: pc, a callee of neither, exits at the Call (at
	// i = 2, its first call), and the interpreter goes on.
	r, c = region(t, loop, p.ploopFB("pa", "pb"), o)
	defer c.Free()
	if r.Stats.Inlined != 2 || r.Stats.PolyCalls != 1 || len(r.Calls) != 0 {
		t.Fatalf("pa, pb: inlined %d, poly calls %d, call sites %d, want 2, 1, 0", r.Stats.Inlined, r.Stats.PolyCalls, len(r.Calls))
	}
	s = exectest.NewSession()
	setup(s, r, [3]*exectest.FuncObject{p.fo(s, "pa", nil), p.fo(s, "pb", nil), p.fo(s, "pc", nil)})
	if pc, why := p.finish(t, loop, s, r, c, want); why != opt.ExitCallee || pc != callPC {
		t.Fatalf("pa, pb: exit at pc %d reason %s, want the Call (pc %d), callee", pc, why, callPC)
	}
}

// TestInlinePolyICs: a dispatched template with inline caches (pb, its
// ICCount set: its body has no IC access, but its guard is the one under
// test) is guarded for them: unbound, the region exits at the Call at
// pb's first call, and the interpreter goes on.
func TestInlinePolyICs(t *testing.T) {
	skipNoExec(t)
	p := newPinl(t)
	p.fns["pb"].ICCount = 1
	loop := p.fns["ploop"]
	const N = 200
	xs := polyArgs(N)
	r, c := region(t, loop, p.ploopFB("pa", "pb", "pc"), inlineOptions())
	defer c.Free()
	for _, unbound := range []bool{false, true} {
		s := exectest.NewSession()
		fb := p.fo(s, "pb", nil)
		if unbound {
			fb.ICBase = exectest.ICUnbound
		}
		for i, f := range []*exectest.FuncObject{p.fo(s, "pa", nil), fb, p.fo(s, "pc", nil)} {
			s.Frames[i] = objVal(&f.Obj)
		}
		s.Frames[3] = objVal(&newArray(xs).Obj)
		s.Frames[4] = num(N)
		interpPrologue(t, loop, s, r.EntryPC)
		want := ploopGo(xs, [3]func(float64) float64{polyGo["pa"], polyGo["pb"], polyGo["pc"]})
		pc, why := p.finish(t, loop, s, r, c, want)
		if unbound && (why != opt.ExitCallee || pc != callPCOf(loop)) {
			t.Fatalf("unbound: exit at pc %d reason %s, want the Call, callee", pc, why)
		}
		if !unbound && why != opt.ExitEnd {
			t.Fatalf("bound: exit at pc %d reason %s", pc, why)
		}
	}
}

// TestInlinePolyForcedExits forces each guard of the region that
// dispatches on pa, pb and pc, in turn.
func TestInlinePolyForcedExits(t *testing.T) {
	skipNoExec(t)
	p := newPinl(t)
	p.fns["pb"].ICCount = 1 // a dispatched body's guard among them
	loop := p.fns["ploop"]
	const N = 300
	xs := polyArgs(N)
	want := ploopGo(xs, [3]func(float64) float64{polyGo["pa"], polyGo["pb"], polyGo["pc"]})
	o := inlineOptions()
	r0, c0 := region(t, loop, p.ploopFB("pa", "pb", "pc"), o)
	c0.Free()
	for g := 0; g < r0.Stats.GuardSites; g++ {
		o.ForceExitAt = g
		r, c := region(t, loop, p.ploopFB("pa", "pb", "pc"), o)
		s := exectest.NewSession()
		for i, f := range []*exectest.FuncObject{p.fo(s, "pa", nil), p.fo(s, "pb", nil), p.fo(s, "pc", nil)} {
			s.Frames[i] = objVal(&f.Obj)
		}
		s.Frames[3] = objVal(&newArray(xs).Obj)
		s.Frames[4] = num(N)
		interpPrologue(t, loop, s, r.EntryPC)
		pc, entry, why, index := run(s, r, c)
		ex := r.Exits[index]
		if ex.PC != pc || ex.Entry != entry || ex.Reason != why {
			t.Fatalf("guard %d: exit %d is %+v, got pc %d entry %v reason %s", g, index, ex, pc, entry, why)
		}
		retPC := interpWithCalls(t, loop, s, nil, pc, -1, p.interpCall(t))
		if got := s.Frames[int(bytecode.DecodeA(loop.Code[retPC]))]; math.Float64frombits(got.Bits) != want {
			t.Fatalf("guard %d (exit at pc %d, %s): result %v, want %v", g, pc, why, math.Float64frombits(got.Bits), want)
		}
		c.Free()
	}
	t.Logf("%d forced exits ok", r0.Stats.GuardSites)
}

// wloopFB is wloop's feedback: pw at its Call, and pw's Call saw the
// templates names.
func (p *pinlCase) wloopFB(names ...string) *pinlFB {
	pwfb := &pinlFB{fn: p.fns["pw"], kind: pwKind, callee: opt.CalleePoly, cfbs: map[*bytecode.Function]opt.Feedback{}}
	for _, n := range names {
		pwfb.callees = append(pwfb.callees, p.fns[n])
		pwfb.cfbs[p.fns[n]] = p.numFB(n)
	}
	return &pinlFB{fn: p.fns["wloop"], kind: wloopKind, callee: unsafe.Pointer(p.fns["pw"]),
		cfbs: map[*bytecode.Function]opt.Feedback{p.fns["pw"]: pwfb}}
}

// TestInlinePolyNested: pw is inlined into wloop and its own Call (pa or
// pb) dispatched inside it, with no call in the region; a callee of
// neither template exits at wloop's Call (an inlined body has no frame to
// call from), before anything of pw ran.
func TestInlinePolyNested(t *testing.T) {
	skipNoExec(t)
	p := newPinl(t)
	loop := p.fns["wloop"]
	o := inlineOptions()
	o.Dump = true
	r, c := region(t, loop, p.wloopFB("pa", "pb"), o)
	defer c.Free()
	t.Log(r.IR)
	if r.Stats.Inlined != 3 || r.Stats.PolyCalls != 1 || len(r.Calls) != 0 {
		t.Fatalf("inlined %d, poly calls %d, call sites %d, want 3, 1, 0", r.Stats.Inlined, r.Stats.PolyCalls, len(r.Calls))
	}
	const N = 500
	xs := polyArgs(N)
	for _, second := range []string{"pb", "pc"} {
		s := exectest.NewSession()
		for i, f := range []*exectest.FuncObject{p.fo(s, "pw", nil), p.fo(s, "pa", nil), p.fo(s, second, nil)} {
			s.Frames[i] = objVal(&f.Obj)
		}
		s.Frames[3] = objVal(&newArray(xs).Obj)
		s.Frames[4] = num(N)
		interpPrologue(t, loop, s, r.EntryPC)
		want := wloopGo(xs, [2]func(float64) float64{polyGo["pa"], polyGo[second]})
		pc, why := p.finish(t, loop, s, r, c, want)
		switch {
		case second == "pb" && why != opt.ExitEnd:
			t.Fatalf("pa, pb: exit at pc %d reason %s, want the loop's end", pc, why)
		case second == "pc" && (why != opt.ExitCallee || pc != callPCOf(loop)):
			t.Fatalf("pc: exit at pc %d reason %s, want wloop's Call (pc %d), callee", pc, why, callPCOf(loop))
		}
	}
}

// TestInlinePolyRefused: what the dispatch does not take: a template not
// inlinable (ploop: a loop; pw: two parameters for one argument) among
// those seen, at the region's level or inside an inlined callee (whose
// caller is then not inlined either); five templates; one (a CalleePoly
// site of one template: not a set worth dispatching on).
func TestInlinePolyRefused(t *testing.T) {
	p := newPinl(t)
	loop := p.fns["ploop"]
	for _, tc := range []struct {
		name     string
		fb       opt.Feedback
		inlined  int
		polyCall int
	}{
		{"one not inlinable", p.ploopFB("pa", "ploop"), 0, 0},
		{"five", p.ploopFB("pa", "pb", "pc", "pd", "pe"), 0, 0},
		{"one of other arity", p.ploopFB("pa", "pw"), 0, 0},
		{"one", p.ploopFB("pa"), 0, 0},
		{"nested, one not inlinable", p.wloopFB("pa", "ploop"), 0, 0},
		{"four", p.ploopFB("pa", "pb", "pc", "pd"), 4, 1},
		{"nested", p.wloopFB("pa", "pb"), 3, 1},
	} {
		fn := loop
		if fb, ok := tc.fb.(*pinlFB); ok {
			fn = fb.fn
		}
		r, err := opt.Compile(fn, tc.fb, nil, inlineOptions())
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if r.Stats.Inlined != tc.inlined || r.Stats.PolyCalls != tc.polyCall {
			t.Fatalf("%s: inlined %d, poly calls %d, want %d, %d", tc.name, r.Stats.Inlined, r.Stats.PolyCalls, tc.inlined, tc.polyCall)
		}
	}
}

// A callee whose recorded frames never took one arm of its branch: that
// arm has no feedback (cold's a[i] * 2), and inlined it is an exit to the
// caller's Call (ExitCold, naming cold), not a reason to call. After an effect of the callee
// (colds's store) the exit would make the effect twice: not inlined.
const coldSrc = `
function cold(a, i, f) { if (f < 0) return a[i] * 2; return f + 1; }
function colds(a, i, f) { a[0] = f; if (f < 0) return a[i] * 2; return f + 1; }
function cloop(g, a, n, f) {
  var s = 0;
  for (var i = 0; i < n; i++) s = g(a, i, f) + s;
  return s;
}`

// cloopKind: r0 (and r6, its copy) a function, r1 and r8 the array, r3,
// r4, r10 and r6 (the call's result) doubles, the rest int32.
func cloopKind(op bytecode.Op, i, r int) opt.Kinds {
	switch {
	case op == bytecode.Call:
		return callKinds[i]
	case op == bytecode.Move && r == 6, r == 0:
		return opt.KFunction
	case r == 1, r == 8:
		return opt.KArray
	case r == 3, r == 4, r == 6, r == 10:
		return opt.KDouble
	}
	return opt.KInt32
}

// coldKind: a the array, i and the LoadInts int32, the rest doubles.
func coldKind(op bytecode.Op, i, r int) opt.Kinds {
	switch {
	case op == bytecode.GetElem, op == bytecode.SetElem:
		return [3]opt.Kinds{opt.KDouble, opt.KArray, opt.KInt32}[i]
	case op == bytecode.LoadInt, r == 1:
		return opt.KInt32
	case r == 0:
		return opt.KArray
	}
	return opt.KDouble
}

func TestInlineColdPath(t *testing.T) {
	skipNoExec(t)
	loop := compileJS(t, coldSrc, "cloop")
	callee := compileJS(t, coldSrc, "cold")
	cfb := &pinlFB{fn: callee, kind: coldKind, cold: map[int]bool{2: true, 3: true, 4: true, 5: true}}
	fb := &pinlFB{fn: loop, kind: cloopKind, callee: unsafe.Pointer(callee), cfbs: map[*bytecode.Function]opt.Feedback{callee: cfb}}
	o := inlineOptions()
	o.Dump = true
	r, c := region(t, loop, fb, o)
	defer c.Free()
	t.Log(r.IR)
	if r.Stats.Inlined != 1 || r.Stats.DirectCalls != 0 {
		t.Fatalf("inlined %d, direct calls %d, want 1, 0", r.Stats.Inlined, r.Stats.DirectCalls)
	}
	const N = 400
	xs := polyArgs(N)
	callPC := callPCOf(loop)
	for _, f := range []float64{0.5, -1} {
		s := exectest.NewSession()
		fo := fObject(s, callee)
		arr := newArray(xs)
		s.Frames[0] = objVal(&fo.Obj)
		s.Frames[1] = objVal(&arr.Obj)
		s.Frames[2] = num(N)
		s.Frames[3] = num(f)
		interpPrologue(t, loop, s, r.EntryPC)
		want := 0.0
		for i := 0; i < N; i++ {
			if f < 0 {
				want = xs[i]*2 + want
			} else {
				want = f + 1 + want
			}
		}
		exitPC, why, index := -1, opt.Reason(0), -1
		for {
			p, _, w, x := run(s, r, c)
			if w == opt.ExitFuel {
				s.Ctx.Fuel = 1 << 20
				continue
			}
			exitPC, why, index = p, w, x
			break
		}
		if f < 0 && (why != opt.ExitCold || exitPC != callPC || r.Exits[index].Callee != callee) || f >= 0 && why != opt.ExitEnd {
			t.Fatalf("f %v: exit at pc %d reason %s", f, exitPC, why)
		}
		retPC := interpWithCalls(t, loop, s, nil, exitPC, -1, func(fo *exectest.FuncObject, args []exectest.Value) exectest.Value {
			a := elems((*exectest.ArrayObject)(args[0].Ptr))
			i := int(math.Float64frombits(args[1].Bits))
			if g := math.Float64frombits(args[2].Bits); g >= 0 {
				return num(g + 1)
			}
			return num(math.Float64frombits(a[i].Bits) * 2)
		})
		if got := s.Frames[int(bytecode.DecodeA(loop.Code[retPC]))]; math.Float64frombits(got.Bits) != want {
			t.Fatalf("f %v: result %v, want %v", f, math.Float64frombits(got.Bits), want)
		}
	}

	// colds stores before its branch: its cold arm's exit would store
	// again, so it is not inlined.
	stores := compileJS(t, coldSrc, "colds")
	sfb := &pinlFB{fn: stores, kind: coldKind, cold: map[int]bool{4: true, 5: true, 6: true, 7: true}}
	fb = &pinlFB{fn: loop, kind: cloopKind, callee: unsafe.Pointer(stores), cfbs: map[*bytecode.Function]opt.Feedback{stores: sfb}}
	r2, err := opt.Compile(loop, fb, nil, inlineOptions())
	if err != nil {
		t.Fatal(err)
	}
	if r2.Stats.Inlined != 0 || r2.Stats.DirectCalls != 1 {
		t.Fatalf("colds: inlined %d, direct calls %d, want 0, 1", r2.Stats.Inlined, r2.Stats.DirectCalls)
	}
}
