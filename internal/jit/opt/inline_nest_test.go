package opt_test

import (
	"math"
	"testing"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/opt"
	"github.com/MoeForge/moejs/internal/jit/opt/exectest"
)

// Nested inlining: loop calls f (one template), f calls its argument q,
// which is h. Both are inlined: the region makes no call, and every exit,
// in f's body or in h's, leaves to loop's Call.
const nestSrc = `
function h(x, j) { var t = j + 7; return x * 0.5 + t; }
function f(q, x, j) { return q(x, j) + 1; }
function nloop(g, q, a, n) {
  var s = 0.25, k = 3;
  for (var i = 0; i < n; i++) {
    var e = a[i];
    s = g(q, s + e, k) + k;
    k = k + 1;
  }
  return s + k;
}`

func nestGo(a []float64, n int) float64 {
	s, k := 0.25, 3.0
	for i := 0; i < n; i++ {
		s = ((s+a[i])*0.5 + (k + 7)) + 1 + k
		k++
	}
	return s + k
}

// nestFB is the feedback of nloop (r0 g, r1 q: functions, r2 a: an array,
// numbers else), of f (r0 q a function, numbers else, its Call's callee h)
// and of h (numbers).
type nestFB struct {
	fn         *bytecode.Function
	callee     *bytecode.Function // the template at fn's Call
	funcRegs   int                // fn's registers below this hold functions
	arrayReg   int
	calleeFBs  map[*bytecode.Function]opt.Feedback
	fnIsCaller bool
	objRegs    map[int]bool // registers holding plain objects
}

func (f *nestFB) Site(pc int) opt.Site {
	var s opt.Site
	s.Count = 1000
	op := bytecode.DecodeOp(f.fn.Code[pc])
	res, p1, p2 := opt.SiteOperands(f.fn, pc)
	kind := func(r int) opt.Kinds {
		switch {
		case r < 0:
			return 0
		case r < f.funcRegs:
			return opt.KFunction
		case r == f.arrayReg:
			return opt.KArray
		case f.objRegs[r]:
			return opt.KObject
		case op == bytecode.Call && r == int(bytecode.DecodeA(f.fn.Code[pc]))+1:
			return opt.KUndefined
		}
		return opt.KNumber
	}
	s.Kinds = [3]opt.Kinds{kind(res), kind(p1), kind(p2)}
	switch op {
	case bytecode.Call:
		s.Kinds[0] = opt.KDouble
		s.Kinds[1] = opt.KFunction
		s.Callee = unsafe.Pointer(f.callee)
	case bytecode.GetElem:
		s.Kinds[0] = opt.KDouble
		s.Kinds[1] = opt.KArray
		s.Kinds[2] = opt.KInt32
	case bytecode.LoadInt, bytecode.Inc, bytecode.AddImm, bytecode.JmpLt, bytecode.JmpGe:
		if !f.fnIsCaller {
			break // f's AddImm adds 1 to a double
		}
		for i := range s.Kinds {
			if s.Kinds[i] == opt.KNumber {
				s.Kinds[i] = opt.KInt32
			}
		}
	}
	return s
}

func (f *nestFB) BackEdges(pc int) uint32 {
	w := f.fn.Code[pc]
	if op := bytecode.DecodeOp(w); (op.Jumps() || op == bytecode.Jmp) && bytecode.DecodeSBx(w) < 0 {
		return 100000
	}
	return 0
}

func (f *nestFB) CalleeFeedback(callee *bytecode.Function) opt.Feedback { return f.calleeFBs[callee] }

type nestCase struct {
	loop, f, h *bytecode.Function
	fb         *nestFB
}

func newNestCase(t *testing.T) *nestCase {
	nc := &nestCase{loop: compileJS(t, nestSrc, "nloop"), f: compileJS(t, nestSrc, "f"), h: compileJS(t, nestSrc, "h")}
	// h: x a double, j and t = j + 7 int32 (an overflow guard, and the
	// conversion of the double the caller passes: guards in the
	// innermost body, whose exits leave to nloop's Call).
	hfb := &feedback{fn: nc.h, kinds: map[int]opt.Kinds{0: opt.KDouble, 1: opt.KInt32, 2: opt.KInt32, 3: opt.KDouble, 4: opt.KDouble}}
	ffb := &nestFB{fn: nc.f, callee: nc.h, funcRegs: 1, arrayReg: -1, calleeFBs: map[*bytecode.Function]opt.Feedback{nc.h: hfb}}
	nc.fb = &nestFB{fn: nc.loop, callee: nc.f, funcRegs: 2, arrayReg: 2, calleeFBs: map[*bytecode.Function]opt.Feedback{nc.f: ffb, nc.h: hfb}, fnIsCaller: true}
	return nc
}

// interpCall is the interpreter's call of f (q(x, y) + 1 with q = h).
func (nc *nestCase) interpCall(t *testing.T) callFunc {
	return func(fo *exectest.FuncObject, args []exectest.Value) exectest.Value {
		if fo.Identity != unsafe.Pointer(nc.f) {
			t.Fatalf("interp: a call of %p, want f", fo.Identity)
		}
		x := math.Float64frombits(args[1].Bits)
		j := math.Float64frombits(args[2].Bits)
		return num(x*0.5 + (j + 7) + 1)
	}
}

func (nc *nestCase) setup(t *testing.T, s *exectest.Session, r *opt.Region, xs []float64, q *exectest.FuncObject) {
	s.Frames[0] = objVal(&fObject(s, nc.f).Obj)
	s.Frames[1] = objVal(&q.Obj)
	s.Frames[2] = objVal(&newArray(xs).Obj)
	s.Frames[3] = num(float64(len(xs)))
	interpPrologue(t, nc.loop, s, r.EntryPC)
}

func (nc *nestCase) check(t *testing.T, s *exectest.Session, retPC int, want float64) {
	t.Helper()
	got := s.Frames[int(bytecode.DecodeA(nc.loop.Code[retPC]))]
	if got.Ptr != nil || math.Float64frombits(got.Bits) != want {
		t.Fatalf("nloop = %v, want %v", math.Float64frombits(got.Bits), want)
	}
}

// TestInlineNested: f and the h it calls are both inlined (two callee
// guards, no call); h's guard failing (another template as q, the call
// depth one below the limit, which f's real call would reach, another
// realm) exits at nloop's Call, before f's body did anything, and the
// interpreter makes the call.
func TestInlineNested(t *testing.T) {
	skipNoExec(t)
	nc := newNestCase(t)
	o := inlineOptions()
	o.Dump = true
	r, c := region(t, nc.loop, nc.fb, o)
	defer c.Free()
	t.Log(r.IR)
	if r.Stats.Inlined != 2 || r.Stats.DirectCalls != 0 || len(r.Calls) != 0 {
		t.Fatalf("inlined %d, direct calls %d, want 2, 0", r.Stats.Inlined, r.Stats.DirectCalls)
	}
	const N = 2000
	xs := make([]float64, N)
	for i := range xs {
		xs[i] = float64(i%13) - 2.5
	}
	want := nestGo(xs, N)
	callPC := -1
	for pc := 0; pc < len(nc.loop.Code); pc += 1 + bytecode.DecodeOp(nc.loop.Code[pc]).ExtraWords() {
		if bytecode.DecodeOp(nc.loop.Code[pc]) == bytecode.Call {
			callPC = pc
		}
	}

	s := exectest.NewSession()
	nc.setup(t, s, r, xs, fObject(s, nc.h))
	for {
		pc, _, reason, _ := run(s, r, c)
		if reason == opt.ExitFuel {
			s.Ctx.Fuel = 1 << 20
			continue
		}
		if reason != opt.ExitEnd {
			t.Fatalf("exit at pc %d reason %s", pc, reason)
		}
		nc.check(t, s, interpWithCalls(t, nc.loop, s, nil, pc, -1, nc.interpCall(t)), want)
		break
	}

	for _, tc := range []struct {
		name string
		mod  func(s *exectest.Session, q *exectest.FuncObject)
	}{
		{"other template", func(s *exectest.Session, q *exectest.FuncObject) { q.Identity = unsafe.Pointer(nc.loop) }},
		{"other realm", func(s *exectest.Session, q *exectest.FuncObject) { q.Realm = 0x0bad }},
		{"depth", func(s *exectest.Session, q *exectest.FuncObject) { s.Ctx.Depth = 4095 }},
	} {
		s := exectest.NewSession()
		q := fObject(s, nc.h)
		tc.mod(s, q)
		nc.setup(t, s, r, xs, q)
		pc, _, reason, _ := run(s, r, c)
		if reason != opt.ExitCallee || pc != callPC {
			t.Fatalf("%s: exit at pc %d reason %s, want nloop's Call (pc %d), callee", tc.name, pc, reason, callPC)
		}
		if tc.name == "other template" {
			// The interpreter's f would call q: fix q up, as the
			// region's exit left everything before the call alone.
			q.Identity = unsafe.Pointer(nc.h)
		}
		if tc.name == "depth" {
			continue // the interpreter does not model the depth limit
		}
		nc.check(t, s, interpWithCalls(t, nc.loop, s, nil, pc, -1, nc.interpCall(t)), want)
	}
}

// TestInlineNestedForcedExits forces each guard of the region in turn,
// those of both inlined bodies included: each leaves to nloop's Call or
// its own pc with a frame the interpreter finishes from.
func TestInlineNestedForcedExits(t *testing.T) {
	skipNoExec(t)
	nc := newNestCase(t)
	o := inlineOptions()
	r0, c0 := region(t, nc.loop, nc.fb, o)
	c0.Free()
	const N = 300
	xs := make([]float64, N)
	for i := range xs {
		xs[i] = float64(i%11) * 0.75
	}
	want := nestGo(xs, N)
	for g := 0; g < r0.Stats.GuardSites; g++ {
		o.ForceExitAt = g
		r, c := region(t, nc.loop, nc.fb, o)
		s := exectest.NewSession()
		nc.setup(t, s, r, xs, fObject(s, nc.h))
		pc, entry, reason, index := run(s, r, c)
		ex := r.Exits[index]
		if ex.PC != pc || ex.Entry != entry || ex.Reason != reason {
			t.Fatalf("guard %d: exit %d is %+v, got pc %d entry %v reason %s", g, index, ex, pc, entry, reason)
		}
		nc.check(t, s, interpWithCalls(t, nc.loop, s, nil, pc, -1, nc.interpCall(t)), want)
		c.Free()
	}
	t.Logf("%d forced exits ok", r0.Stats.GuardSites)
}

// TestInlineNestedLevels: a nest deeper than maxInlineLevels is not
// inlined (the outer call is made, the region compiles), and a callee
// whose own call is not inlinable is not inlined either.
func TestInlineNestedLevels(t *testing.T) {
	nc := newNestCase(t)
	// h's feedback missing: f's call of h cannot be inlined, so f is
	// called, not inlined.
	nc.fb.calleeFBs[nc.f].(*nestFB).calleeFBs = nil
	o := inlineOptions()
	r, err := opt.Compile(nc.loop, nc.fb, nil, o)
	if err != nil {
		t.Fatal(err)
	}
	if r.Stats.Inlined != 0 || r.Stats.DirectCalls != 1 {
		t.Fatalf("inlined %d, direct calls %d, want 0, 1", r.Stats.Inlined, r.Stats.DirectCalls)
	}
}

// chainSrc nests four callees: cloop calls l1, l1 calls l2, ... l4. The
// call of l4 is level 3, past maxInlineLevels: nothing of the nest is
// inlined (cloop calls l1). Called at l2, the nest is three deep and all
// of it is inlined.
const chainSrc = `
function l4(x) { return x * 0.5; }
function l3(p4, x) { return p4(x) + 1; }
function l2(p3, p4, x) { return p3(p4, x) + 1; }
function l1(p2, p3, p4, x) { return p2(p3, p4, x) + 1; }
function cloop(g, p2, p3, p4, a, n) {
  var s = 0;
  for (var i = 0; i < n; i++) s = g(p2, p3, p4, a[i]) + s;
  return s;
}
function cloop2(g, p3, p4, a, n) {
  var s = 0;
  for (var i = 0; i < n; i++) s = g(p3, p4, a[i]) + s;
  return s;
}`

func TestInlineNestedLevelLimit(t *testing.T) {
	fns := map[string]*bytecode.Function{}
	for _, n := range []string{"l1", "l2", "l3", "l4", "cloop", "cloop2"} {
		fns[n] = compileJS(t, chainSrc, n)
	}
	l4fb := &numberFB{fn: fns["l4"], k: opt.KDouble}
	l3fb := &nestFB{fn: fns["l3"], callee: fns["l4"], funcRegs: 1, arrayReg: -1, calleeFBs: map[*bytecode.Function]opt.Feedback{fns["l4"]: l4fb}}
	l2fb := &nestFB{fn: fns["l2"], callee: fns["l3"], funcRegs: 2, arrayReg: -1, calleeFBs: map[*bytecode.Function]opt.Feedback{fns["l3"]: l3fb}}
	l1fb := &nestFB{fn: fns["l1"], callee: fns["l2"], funcRegs: 3, arrayReg: -1, calleeFBs: map[*bytecode.Function]opt.Feedback{fns["l2"]: l2fb}}
	for _, tc := range []struct {
		loop          string
		fb            *nestFB
		inlined, call int
	}{
		{"cloop", &nestFB{fn: fns["cloop"], callee: fns["l1"], funcRegs: 4, arrayReg: 4, fnIsCaller: true, calleeFBs: map[*bytecode.Function]opt.Feedback{fns["l1"]: l1fb}}, 0, 1},
		{"cloop2", &nestFB{fn: fns["cloop2"], callee: fns["l2"], funcRegs: 3, arrayReg: 3, fnIsCaller: true, calleeFBs: map[*bytecode.Function]opt.Feedback{fns["l2"]: l2fb}}, 3, 0},
	} {
		r, err := opt.Compile(fns[tc.loop], tc.fb, nil, inlineOptions())
		if err != nil {
			t.Fatalf("%s: %v", tc.loop, err)
		}
		if r.Stats.Inlined != tc.inlined || r.Stats.DirectCalls != tc.call {
			t.Fatalf("%s: inlined %d, direct calls %d, want %d, %d", tc.loop, r.Stats.Inlined, r.Stats.DirectCalls, tc.inlined, tc.call)
		}
	}
}

// storeSrc: hs stores, then adds with an overflow guard: an exit after the
// callee's effect, two levels down. The nest is refused (checkInlined
// names sloop's Call, which the rebuild makes a call).
const storeSrc = `
function hs(o, j) { o.n = j; return j + 1; }
function fs(q, o, j) { return q(o, j) + 1; }
function sloop(g, q, o, n) {
  var s = 0;
  for (var i = 0; i < n; i++) s = g(q, o, i) + s;
  return s;
}`

func TestInlineNestedRefusesStoreThenExit(t *testing.T) {
	hs, fs, loop := compileJS(t, storeSrc, "hs"), compileJS(t, storeSrc, "fs"), compileJS(t, storeSrc, "sloop")
	hfb := &feedback{fn: hs, kinds: map[int]opt.Kinds{0: opt.KObject, 1: opt.KInt32, 2: opt.KInt32, 3: opt.KInt32}}
	ffb := &nestFB{fn: fs, callee: hs, funcRegs: 1, arrayReg: -1, objRegs: map[int]bool{1: true, 5: true},
		calleeFBs: map[*bytecode.Function]opt.Feedback{hs: hfb}}
	lfb := &nestFB{fn: loop, callee: fs, funcRegs: 2, arrayReg: -1, fnIsCaller: true, objRegs: map[int]bool{2: true, 7: true},
		calleeFBs: map[*bytecode.Function]opt.Feedback{fs: ffb}}
	r, err := opt.Compile(loop, lfb, nil, inlineOptions())
	if err != nil {
		t.Fatal(err)
	}
	if r.Stats.Inlined != 0 || r.Stats.DirectCalls != 1 {
		t.Fatalf("inlined %d, direct calls %d, want 0, 1", r.Stats.Inlined, r.Stats.DirectCalls)
	}
	// Without the guard after the store (j a double: no overflow check),
	// the nest is inlined.
	hfb.kinds[1], hfb.kinds[2] = opt.KDouble, opt.KDouble
	r, err = opt.Compile(loop, lfb, nil, inlineOptions())
	if err != nil {
		t.Fatal(err)
	}
	if r.Stats.Inlined != 2 || r.Stats.DirectCalls != 0 {
		t.Fatalf("no guard after the store: inlined %d, direct calls %d, want 2, 0", r.Stats.Inlined, r.Stats.DirectCalls)
	}
}
