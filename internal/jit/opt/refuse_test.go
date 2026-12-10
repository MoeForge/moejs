package opt_test

import (
	"fmt"
	"math"
	"testing"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/masm"
	"github.com/MoeForge/moejs/internal/jit/opt"
	"github.com/MoeForge/moejs/internal/jit/opt/exectest"
)

// The refusal tests: callees that are otherwise inlinable but that
// checkInlined must refuse, because an exit inside the inlined body leaves
// to the caller's Call and the baseline makes the call again.
//
//   - cnt stores (o.n = o.n + 1) and then may exit (x * 3 overflows an
//     int32 for the large element): inlined, the store would be made once
//     by the region and once more by the call the baseline makes, and o.n
//     would end one too high. cnt2 does the same with a branch between
//     the store and the exit (the store is seen across blocks).
//   - tag keeps a value of mixed kinds (o.tag, null or a number) in a
//     register of its own: inlined, that boxed value would need a frame
//     slot the callee does not have.
//
// Each test checks that the region makes the call a direct call instead
// (to a masm callee that does what the function does) and runs it, with
// a forced-exit sweep, against the interpreter. The feedback is the real
// one: o is an object in the caller and in the callee, so nothing but
// checkInlined stands between these callees and inlining.

const refuseSrc = `
function cnt(o, x) { o.n = o.n + 1; return x * 3; }
function cnt2(o, x) { o.n = o.n + 1; if (x < 0) return 0; return x * 3; }
function tag(o, x) { var t = o.tag; if (t === null) return x; return x + 1; }
function oloop(f, a, n, o) {
  var s = 0;
  for (var i = 0; i < n; i++) { s = s + f(o, a[i]); }
  return s;
}`

// oloopFB is the caller's feedback: r0 f a function, r1 a an array, r2 n
// an int32, r3 o and the Call's first argument an object, a[i] an int32,
// s a double; the Call's callee one template, whose feedback is cfb.
type oloopFB struct {
	fn, callee *bytecode.Function
	cfb        opt.Feedback
	arg0       int
}

func newOloopFB(fn, callee *bytecode.Function, cfb opt.Feedback) *oloopFB {
	f := &oloopFB{fn: fn, callee: callee, cfb: cfb, arg0: -1}
	for pc := 0; pc < len(fn.Code); pc += 1 + bytecode.DecodeOp(fn.Code[pc]).ExtraWords() {
		if bytecode.DecodeOp(fn.Code[pc]) == bytecode.Call {
			f.arg0 = int(bytecode.DecodeA(fn.Code[pc])) + 2
		}
	}
	return f
}

func (f *oloopFB) Site(pc int) opt.Site {
	var s opt.Site
	s.Count = 1000
	op := bytecode.DecodeOp(f.fn.Code[pc])
	res, p1, p2 := opt.SiteOperands(f.fn, pc)
	kind := func(r int) opt.Kinds {
		switch {
		case r < 0:
			return 0
		case r == 0:
			return opt.KFunction
		case r == 1:
			return opt.KArray
		case r == 3 || r == f.arg0:
			return opt.KObject
		}
		return opt.KNumber
	}
	s.Kinds = [3]opt.Kinds{kind(res), kind(p1), kind(p2)}
	switch op {
	case bytecode.Call:
		s.Kinds = [3]opt.Kinds{opt.KNumber, opt.KFunction, opt.KUndefined}
		s.Callee = unsafe.Pointer(f.callee)
	case bytecode.GetElem:
		s.Kinds = [3]opt.Kinds{opt.KInt32, opt.KArray, opt.KInt32}
	case bytecode.Add:
		s.Kinds = [3]opt.Kinds{opt.KDouble, opt.KDouble, opt.KNumber}
	case bytecode.LoadInt, bytecode.Inc, bytecode.AddImm, bytecode.JmpLt, bytecode.JmpGe:
		for i := range s.Kinds {
			if s.Kinds[i] == opt.KNumber {
				s.Kinds[i] = opt.KInt32
			}
		}
	}
	return s
}

func (f *oloopFB) BackEdges(pc int) uint32 {
	w := f.fn.Code[pc]
	if op := bytecode.DecodeOp(w); (op.Jumps() || op == bytecode.Jmp) && bytecode.DecodeSBx(w) < 0 {
		return 100000
	}
	return 0
}

func (f *oloopFB) CalleeFeedback(callee *bytecode.Function) opt.Feedback {
	if callee != f.callee {
		return nil
	}
	return f.cfb
}

// calleeFB is a callee's feedback: every register an int32, but the
// object of GetProp and SetProp, and what prop gives for the property
// loaded (the value positions of GetProp and of a compare against a
// constant).
type calleeFB struct {
	fn   *bytecode.Function
	prop opt.Kinds
}

func (f *calleeFB) Site(pc int) opt.Site {
	var s opt.Site
	s.Count = 1000
	switch bytecode.DecodeOp(f.fn.Code[pc]) {
	case bytecode.GetProp:
		s.Kinds = [3]opt.Kinds{f.prop, opt.KObject, 0}
	case bytecode.SetProp:
		s.Kinds = [3]opt.Kinds{opt.KInt32, opt.KObject, 0}
	case bytecode.JmpStrictEqK, bytecode.JmpStrictNeK:
		s.Kinds = [3]opt.Kinds{0, f.prop, 0}
	default:
		res, p1, p2 := opt.SiteOperands(f.fn, pc)
		for i, r := range [3]int{res, p1, p2} {
			if r >= 0 {
				s.Kinds[i] = opt.KInt32
			}
		}
	}
	return s
}

func (f *calleeFB) BackEdges(pc int) uint32 { return 0 }

// refuseCase is one callee of the refusal tests.
type refuseCase struct {
	callee string
	prop   opt.Kinds
	// slot0 is o's only property (n or tag) before the loop.
	slot0 exectest.Value
	// body emits the masm callee's computation: o's slots pointer is in
	// R2 (slot 0's bits at 8), x in F1, the result into F0.
	body func(a masm.Assembler)
	// goCall is the callee in Go, for the interpreter.
	goCall func(o *exectest.Object, x float64) float64
}

// runRefusal compiles oloop calling c's callee, checks that the region
// does not inline it but calls it, runs the region (to its end, and with
// each guard forced) against the interpreter, and checks the loop's
// result and o's property. checkFirst asserts the refusal before running
// anything (a region that inlined such a callee could write past the
// frame); otherwise it is asserted after the runs, so that a region that
// does inline the callee shows its wrong result first.
func runRefusal(t *testing.T, c refuseCase, forced, checkFirst bool) {
	skipNoExec(t)
	fn := compileJS(t, refuseSrc, "oloop")
	callee := compileJS(t, refuseSrc, c.callee)
	if !forced {
		t.Log(bytecode.Disassemble(fn))
		t.Log(bytecode.Disassemble(callee))
	}
	fb := newOloopFB(fn, callee, &calleeFB{fn: callee, prop: c.prop})
	o := inlineOptions()
	o.Dump = true
	r0, c0 := region(t, fn, fb, o)
	c0.Free()
	if !forced {
		t.Log(r0.IR)
		t.Logf("stats %+v", r0.Stats)
	}
	assert := func() {
		t.Helper()
		if r0.Stats.Inlined != 0 || r0.Stats.DirectCalls != 1 {
			t.Fatalf("%s: inlined %d, direct calls %d, want 0, 1 (checkInlined must refuse it)\n%s",
				c.callee, r0.Stats.Inlined, r0.Stats.DirectCalls, r0.IR)
		}
	}
	if checkFirst {
		assert()
	}
	code := buildCallee(t, 2, func(a masm.Assembler) {
		a.Load(masm.W64, masm.R2, masm.Mem(masm.Frame, 0)) // o
		a.Load(masm.W64, masm.R2, masm.Mem(masm.R2, 8))    // o's slots
		c.body(a)
	})
	defer code.Free()
	const N = 300
	xs := make([]float64, N)
	for i := range xs {
		xs[i] = float64(i % 5)
	}
	xs[N/2] = 1e9 // x * 3 is not an int32: the multiply's overflow guard exits
	os := &exectest.Shape{}
	var obj *exectest.Object
	setup := func(s *exectest.Session) {
		f := fObject(s, callee)
		f.Entry = code.Base()
		f.ICBase = fn.ICCount
		obj = &exectest.Object{Shape: os, Flags: 1, Slots: []exectest.Value{c.slot0}}
		ics := make([]exectest.ICEntry, fn.ICCount+callee.ICCount)
		for i := range ics {
			ics[i] = exectest.ICEntry{Shape: os, Epoch: 1, Loc: 0}
		}
		s.SetIC(ics)
		s.Frames[0] = objVal(&f.Obj)
		s.Frames[1] = objVal(&newArray(xs).Obj)
		s.Frames[2] = num(N)
		s.Frames[3] = objVal(obj)
	}
	// The reference: the same loop in Go on a fresh object.
	ref := &exectest.Object{Shape: os, Flags: 1, Slots: []exectest.Value{c.slot0}}
	want := 0.0
	for _, x := range xs {
		want += c.goCall(ref, x)
	}
	interpCall := func(f *exectest.FuncObject, args []exectest.Value) exectest.Value {
		o := (*exectest.Object)(args[0].Ptr)
		return num(c.goCall(o, math.Float64frombits(args[1].Bits)))
	}
	check := func(s *exectest.Session, retPC int, how string) {
		t.Helper()
		got := s.Frames[int(bytecode.DecodeA(fn.Code[retPC]))]
		if got.Ptr != nil || math.Float64frombits(got.Bits) != want {
			t.Fatalf("%s %s: oloop = %v, want %v", c.callee, how, math.Float64frombits(got.Bits), want)
		}
		if g, w := obj.Slots[0], ref.Slots[0]; g != w {
			t.Fatalf("%s %s: o's property = %v (bits %#x), want %v (bits %#x): an effect of the callee was made twice",
				c.callee, how, math.Float64frombits(g.Bits), g.Bits, math.Float64frombits(w.Bits), w.Bits)
		}
	}
	runOnce := func(r *opt.Region, cd *exectest.Code, loop bool) {
		t.Helper()
		s := exectest.NewSession()
		setup(s)
		interpPrologue(t, fn, s, r.EntryPC)
		for {
			pc, entry, reason, index := run(s, r, cd)
			if loop && reason == opt.ExitFuel {
				s.Ctx.Fuel = 1 << 20
				continue
			}
			ex := r.Exits[index]
			if ex.PC != pc || ex.Entry != entry || ex.Reason != reason {
				t.Fatalf("exit %d is %+v, got pc %d entry %v reason %s", index, ex, pc, entry, reason)
			}
			// The baseline resumes at pc: interpret from there, making
			// any call in Go.
			retPC := interpWithCalls(t, fn, s, nil, pc, -1, interpCall)
			check(s, retPC, fmt.Sprintf("(exit %d at pc %d, %s)", index, pc, reason))
			return
		}
	}
	if !forced {
		r, cd := region(t, fn, fb, o)
		runOnce(r, cd, true)
		cd.Free()
	} else {
		for g := 0; g < r0.Stats.GuardSites; g++ {
			o.ForceExitAt = g
			r, cd := region(t, fn, fb, o)
			runOnce(r, cd, false)
			cd.Free()
		}
		t.Logf("%s: %d forced exits ok", c.callee, r0.Stats.GuardSites)
	}
	if !checkFirst {
		assert()
	}
}

func cntCase() refuseCase {
	return refuseCase{
		callee: "cnt", prop: opt.KInt32, slot0: num(0),
		body: func(a masm.Assembler) {
			a.LoadDouble(masm.F2, masm.Mem(masm.R2, 8))
			a.MoveDoubleImm(masm.F3, 1)
			a.AddDouble(masm.F2, masm.F2, masm.F3)
			a.StoreDouble(masm.Mem(masm.R2, 8), masm.F2)
			a.MoveDoubleImm(masm.F3, 3)
			a.MulDouble(masm.F0, masm.F1, masm.F3)
		},
		goCall: func(o *exectest.Object, x float64) float64 {
			o.Slots[0] = num(math.Float64frombits(o.Slots[0].Bits) + 1)
			return x * 3
		},
	}
}

// cnt2Case: the masm callee computes x * 3 without the x < 0 arm (every
// element is non-negative).
func cnt2Case() refuseCase {
	c := cntCase()
	c.callee = "cnt2"
	c.goCall = func(o *exectest.Object, x float64) float64 {
		o.Slots[0] = num(math.Float64frombits(o.Slots[0].Bits) + 1)
		if x < 0 {
			return 0
		}
		return x * 3
	}
	return c
}

func tagCase(tagVal exectest.Value) refuseCase {
	return refuseCase{
		callee: "tag", prop: opt.KNull | opt.KInt32, slot0: tagVal,
		body: func(a masm.Assembler) {
			a.Load(masm.W64, masm.R3, masm.Mem(masm.R2, 8)) // o.tag's bits
			a.MoveDouble(masm.F0, masm.F1)
			done := a.NewLabel()
			a.MoveImm(masm.R4, bitsNull)
			a.BranchCmp(masm.Eq, masm.W64, masm.R3, masm.R4, done)
			a.MoveDoubleImm(masm.F2, 1)
			a.AddDouble(masm.F0, masm.F0, masm.F2)
			a.Bind(done)
		},
		goCall: func(o *exectest.Object, x float64) float64 {
			if t := o.Slots[0]; t.Ptr == nil && t.Bits == bitsNull {
				return x
			}
			return x + 1
		},
	}
}

// TestInlineRefusesStoreThenExit: cnt's store is followed by the
// multiply's overflow guard, which the large element trips: inlined, the
// exit would leave to the Call with o.n already incremented and the
// baseline would increment it again.
func TestInlineRefusesStoreThenExit(t *testing.T) { runRefusal(t, cntCase(), false, false) }

func TestInlineRefusesStoreThenExitForcedExits(t *testing.T) {
	runRefusal(t, cntCase(), true, false)
}

// TestInlineRefusesStoreThenExitAcrossBlocks: cnt2's exit is in a block
// after the store's.
func TestInlineRefusesStoreThenExitAcrossBlocks(t *testing.T) {
	runRefusal(t, cnt2Case(), false, false)
	runRefusal(t, cnt2Case(), true, false)
}

// TestInlineRefusesBoxedCalleeValue: tag's o.tag is null or a number, a
// boxed value in a register of the callee, which has no frame slot.
func TestInlineRefusesBoxedCalleeValue(t *testing.T) {
	runRefusal(t, tagCase(exectest.Value{Bits: bitsNull}), false, true)
	runRefusal(t, tagCase(num(5)), false, true)
}

func TestInlineRefusesBoxedCalleeValueForcedExits(t *testing.T) {
	runRefusal(t, tagCase(exectest.Value{Bits: bitsNull}), true, true)
}
