package opt_test

import (
	"math"
	"strings"
	"testing"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/opt"
	"github.com/MoeForge/moejs/internal/jit/opt/exectest"
)

// elemObjSrc: at returns an element of an array of objects; eloop calls
// it (inlined: its result is an object, no boxed value in a callee's
// register), edirect loads the element itself. Both read its count.
//
//	at:      0 GetElem r2 r0 r1, 1 Ret r2
//	eloop:   3 Move r5 r0, 4 Move r7 r1, 5 Move r8 r4, 6 Call r5 2,
//	         7 GetProp r6 r5 count ic0, 9 Add r3 r6 r3, 10 Inc r4,
//	         11 JmpLt r4 -> 3 r2
//	edirect: 3 GetElem r4 r0 r3, 4 GetProp r5 r4 count ic0,
//	         6 Add r2 r5 r2, 7 Inc r3, 8 JmpLt r3 -> 3 r1
const elemObjSrc = `
function at(a, i) { return a[i]; }
function eloop(g, a, n) {
  var s = 0;
  for (var i = 0; i < n; i++) { var o = g(a, i); s = o.count + s; }
  return s;
}
function edirect(a, n) {
  var s = 0;
  for (var i = 0; i < n; i++) { var o = a[i]; s = o.count + s; }
  return s;
}`

// elemObjFB is feedback by register with the Call's template.
type elemObjFB struct {
	feedback
	callee *bytecode.Function
	cfb    opt.Feedback
}

func (f *elemObjFB) Site(pc int) opt.Site {
	s := f.feedback.Site(pc)
	if bytecode.DecodeOp(f.fn.Code[pc]) == bytecode.Call {
		s.Callee = unsafe.Pointer(f.callee)
	}
	return s
}

func (f *elemObjFB) CalleeFeedback(fn *bytecode.Function) opt.Feedback {
	if fn != f.callee {
		return nil
	}
	return f.cfb
}

// elemObjCase is one of the two loops, with the kinds its element load
// saw (elem).
type elemObjCase struct {
	name    string
	fn, at  *bytecode.Function
	fb      *elemObjFB
	elemPC  int // the pc a bad element exits at: the GetElem, or the Call it is inlined at
	sReg    int // the sum's register
	iReg    int // the index's register
	inlined bool
}

func newElemObjCase(t *testing.T, inlined bool, elem opt.Kinds) *elemObjCase {
	c := &elemObjCase{at: compileJS(t, elemObjSrc, "at"), inlined: inlined}
	if inlined {
		c.name, c.fn, c.elemPC, c.sReg, c.iReg = "eloop", compileJS(t, elemObjSrc, "eloop"), 6, 3, 4
		afb := &feedback{fn: c.at, kinds: map[int]opt.Kinds{0: opt.KArray, 1: opt.KInt32, 2: elem}}
		c.fb = &elemObjFB{feedback: feedback{fn: c.fn,
			kinds: map[int]opt.Kinds{0: opt.KFunction, 1: opt.KArray, 2: opt.KInt32, 3: opt.KInt32, 4: opt.KInt32,
				5: opt.KFunction, 6: opt.KInt32, 7: opt.KArray, 8: opt.KInt32},
			result: map[int]opt.Kinds{6: elem},
			ops:    map[int][2]opt.Kinds{6: {opt.KFunction, 0}, 7: {opt.KObject, 0}},
			edges:  100000}, callee: c.at, cfb: afb}
	} else {
		c.name, c.fn, c.elemPC, c.sReg, c.iReg = "edirect", compileJS(t, elemObjSrc, "edirect"), 3, 2, 3
		c.fb = &elemObjFB{feedback: feedback{fn: c.fn,
			kinds: map[int]opt.Kinds{0: opt.KArray, 1: opt.KInt32, 2: opt.KInt32, 3: opt.KInt32, 4: elem, 5: opt.KInt32},
			ops:   map[int][2]opt.Kinds{4: {opt.KObject, 0}},
			edges: 100000}}
	}
	return c
}

func (c *elemObjCase) options() opt.Options {
	if c.inlined {
		return inlineOptions()
	}
	return testOptions()
}

// elemObjState is the array the loops walk: element i is object i%M, whose
// count is i%M + 1.
type elemObjState struct {
	objs []exectest.Object
	arr  *exectest.ArrayObject
	want float64
}

var elemObjProps = props{"count": 0}

func (c *elemObjCase) setup(t *testing.T, s *exectest.Session, r *opt.Region, n int) *elemObjState {
	const M = 37
	st := &elemObjState{objs: make([]exectest.Object, M)}
	shape := &exectest.Shape{}
	for i := range st.objs {
		st.objs[i] = exectest.Object{Shape: shape, Flags: 1, Slots: []exectest.Value{num(float64(i + 1))}}
	}
	st.arr = newArray(make([]float64, n))
	el := elems(st.arr)
	for i := range el {
		el[i] = objVal(&st.objs[i%M])
		st.want += float64(i%M + 1)
	}
	s.SetIC([]exectest.ICEntry{{Shape: shape, Epoch: 1, Loc: 0}})
	if c.inlined {
		s.Frames[0] = objVal(&fObject(s, c.at).Obj)
		s.Frames[1] = objVal(&st.arr.Obj)
		s.Frames[2] = num(float64(n))
	} else {
		s.Frames[0] = objVal(&st.arr.Obj)
		s.Frames[1] = num(float64(n))
	}
	interpPrologue(t, c.fn, s, r.EntryPC)
	return st
}

// call is the interpreter's call of at.
func (c *elemObjCase) call(t *testing.T) callFunc {
	return func(fo *exectest.FuncObject, args []exectest.Value) exectest.Value {
		if fo.Identity != unsafe.Pointer(c.at) {
			t.Fatalf("interp: a call of %p, want at", fo.Identity)
		}
		a := (*exectest.ArrayObject)(args[0].Ptr)
		return elems(a)[int(math.Float64frombits(args[1].Bits))]
	}
}

// finish interprets from pc and checks the loop's result.
func (c *elemObjCase) finish(t *testing.T, s *exectest.Session, st *elemObjState, pc int) {
	t.Helper()
	retPC := interpWithCalls(t, c.fn, s, elemObjProps, pc, -1, c.call(t))
	got := s.Frames[int(bytecode.DecodeA(c.fn.Code[retPC]))]
	if got.Ptr != nil || math.Float64frombits(got.Bits) != st.want {
		t.Fatalf("%s = %v, want %v", c.name, math.Float64frombits(got.Bits), st.want)
	}
}

func (c *elemObjCase) region(t *testing.T, force int) (*opt.Region, *exectest.Code) {
	t.Helper()
	o := c.options()
	o.ForceExitAt = force
	o.Dump = true
	return region(t, c.fn, c.fb, o)
}

// TestElemObj: an element load whose site saw only objects loads the
// object (loadelemobj), loaded directly or in an inlined callee that
// returns it. The loop runs to its end; a hole, null, a number or a
// string at element k exits at the GetElem (or the Call it is inlined
// at) with the frame of iteration k, and the interpreter finishes (the
// element repaired) with the right sum.
func TestElemObj(t *testing.T) {
	skipNoExec(t)
	const N = 500
	const k = 123
	str := &exectest.Object{}
	for _, inlined := range []bool{false, true} {
		c := newElemObjCase(t, inlined, opt.KObject)
		t.Run(c.name, func(t *testing.T) {
			r, code := c.region(t, -1)
			defer code.Free()
			if !strings.Contains(r.IR, "loadelemobj") || strings.Contains(r.IR, "loadelembox") {
				t.Fatalf("no object element load:\n%s", r.IR)
			}
			if c.inlined && (r.Stats.Inlined != 1 || r.Stats.DirectCalls != 0) {
				t.Fatalf("inlined %d, direct calls %d, want 1, 0", r.Stats.Inlined, r.Stats.DirectCalls)
			}
			s := exectest.NewSession()
			st := c.setup(t, s, r, N)
			retPC, _ := runToRet(t, c.fn, s, r, code)
			got := s.Frames[int(bytecode.DecodeA(c.fn.Code[retPC]))]
			if got.Ptr != nil || math.Float64frombits(got.Bits) != st.want {
				t.Fatalf("%s = %v, want %v", c.name, math.Float64frombits(got.Bits), st.want)
			}
			for _, bad := range []struct {
				name string
				v    exectest.Value
			}{
				{"hole", exectest.Value{Bits: bitsHole}},
				{"null", exectest.Value{Bits: bitsNull}},
				{"number", num(5)},
				{"string", exectest.Value{Ptr: unsafe.Pointer(str), Bits: 1}},
			} {
				s := exectest.NewSession()
				st := c.setup(t, s, r, N)
				el := elems(st.arr)
				good := el[k]
				el[k] = bad.v
				pc, _, reason, _ := run(s, r, code)
				for reason == opt.ExitFuel {
					s.Ctx.Fuel = 1 << 20
					pc, _, reason, _ = run(s, r, code)
				}
				if pc != c.elemPC {
					t.Fatalf("%s: exit at pc %d reason %s, want pc %d", bad.name, pc, reason, c.elemPC)
				}
				i, sum := s.Frames[c.iReg], s.Frames[c.sReg]
				var want float64
				for j := 0; j < k; j++ {
					want += float64(j%37 + 1)
				}
				if i.Ptr != nil || math.Float64frombits(i.Bits) != k || sum.Ptr != nil || math.Float64frombits(sum.Bits) != want {
					t.Fatalf("%s: exit with i %v, s %v, want %d, %v", bad.name, math.Float64frombits(i.Bits), math.Float64frombits(sum.Bits), k, want)
				}
				el[k] = good
				c.finish(t, s, st, pc)
			}
		})
	}
}

// TestElemObjForcedExits forces each guard of both loops in turn and
// finishes in the interpreter.
func TestElemObjForcedExits(t *testing.T) {
	skipNoExec(t)
	const N = 300
	for _, inlined := range []bool{false, true} {
		c := newElemObjCase(t, inlined, opt.KObject)
		r0, c0 := c.region(t, -1)
		c0.Free()
		for g := 0; g < r0.Stats.GuardSites; g++ {
			r, code := c.region(t, g)
			s := exectest.NewSession()
			st := c.setup(t, s, r, N)
			pc, entry, reason, index := run(s, r, code)
			ex := r.Exits[index]
			if ex.PC != pc || ex.Entry != entry || ex.Reason != reason {
				t.Fatalf("%s guard %d: exit %d is %+v, got pc %d entry %v reason %s", c.name, g, index, ex, pc, entry, reason)
			}
			c.finish(t, s, st, pc)
			code.Free()
		}
		t.Logf("%s: %d forced exits", c.name, r0.Stats.GuardSites)
	}
}

// TestElemObjMixed: a site that saw an object and null (or undefined)
// loads the element boxed, and a callee returning it is not inlined (a
// boxed value in a callee's register).
func TestElemObjMixed(t *testing.T) {
	for _, inlined := range []bool{false, true} {
		for _, k := range []opt.Kinds{opt.KObject | opt.KNull, opt.KObject | opt.KUndefined, opt.KObject | opt.KInt32} {
			c := newElemObjCase(t, inlined, k)
			o := c.options()
			o.Dump = true
			r, err := opt.Compile(c.fn, c.fb, nil, o)
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if strings.Contains(r.IR, "loadelemobj") {
				t.Fatalf("%s, kinds %v: an object element load:\n%s", c.name, k, r.IR)
			}
			if inlined && (r.Stats.Inlined != 0 || r.Stats.DirectCalls != 1) {
				t.Fatalf("%s, kinds %v: inlined %d, direct calls %d, want 0, 1", c.name, k, r.Stats.Inlined, r.Stats.DirectCalls)
			}
		}
	}
}
