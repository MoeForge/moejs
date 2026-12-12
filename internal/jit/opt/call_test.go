package opt_test

import (
	"math"
	"runtime"
	"testing"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/masm"
	"github.com/MoeForge/moejs/internal/jit/masm/arch"
	"github.com/MoeForge/moejs/internal/jit/opt"
	"github.com/MoeForge/moejs/internal/jit/opt/exectest"
)

// The direct-call tests run a region whose loop calls a function that a
// hand-written masm callee implements, following opt.CallConv as the
// engine's baseline code will: it reads its arguments from its frame (at
// FrameReg, moved to the call's R[A+2]), computes, clobbers every
// allocatable register and every scratch word (so a region that kept a
// value anywhere but its frame slot across the call reads garbage), and
// returns the result in R0:R1 with FrameReg back at the caller's base.

func callConv() opt.CallConv {
	return opt.CallConv{
		Supported:  true,
		Identity:   exectest.OffIdentity,
		Entry:      []int32{exectest.OffEntry},
		ReturnPC:   exectest.OffRetPC,
		CallWord:   exectest.OffCallW,
		ResultPtr:  uint8(masm.R0),
		ResultBits: uint8(masm.R1),
	}
}

// buildCallee assembles a callee of argc number arguments that returns
// f(args) as a number, where f is emitted by body (args in F0.., result in
// F0). It records ReturnPC and CallWord in the context's LastRet/LastCall
// words, then clobbers everything.
func buildCallee(t *testing.T, argc int, body func(a masm.Assembler)) *exectest.Code {
	t.Helper()
	a, err := arch.New(runtime.GOARCH)
	if err != nil {
		t.Skip(err)
	}
	for i := 0; i < argc; i++ {
		a.LoadDouble(masm.FReg(i), masm.Mem(masm.Frame, int32(16*i+8)))
	}
	body(a)
	// The return record, as the engine's prologue would keep it.
	a.Load(masm.W64, masm.R2, masm.Mem(masm.Ctx, exectest.OffRetPC))
	a.Store(masm.W64, masm.Mem(masm.Ctx, exectest.OffLastRet), masm.R2)
	a.Load(masm.W64, masm.R3, masm.Mem(masm.Ctx, exectest.OffCallW))
	a.Store(masm.W64, masm.Mem(masm.Ctx, exectest.OffLastCW), masm.R3)
	// Clobber the callee's own frame above the arguments, every scratch
	// word, every register.
	for i := argc; i < argc+4; i++ {
		a.StoreImm(masm.W64, masm.Mem(masm.Frame, int32(16*i)), 0x5a5a)
		a.StoreImm(masm.W64, masm.Mem(masm.Frame, int32(16*i+8)), 0x7ff8dead)
	}
	for i := 0; i < exectest.NScratch; i++ {
		a.StoreImm(masm.W64, masm.Mem(masm.Ctx, int32(exectest.OffScratch+8*i)), 0x7ff8beef)
	}
	a.MoveDoubleToBits(masm.R0, masm.F0)
	a.Store(masm.W64, masm.Mem(masm.Ctx, exectest.OffLastRet+16), masm.R0) // keep the result bits
	for _, r := range a.Regs() {
		a.MoveImm(r, 0x7ff8_0000_0bad_0000|int64(r))
	}
	for _, f := range a.FRegs() {
		a.MoveDoubleImm(f, math.NaN())
	}
	// Return: R0:R1 = the number, FrameReg back by 16*(A+2) from the call
	// word, then to the return address.
	a.Load(masm.W64, masm.R1, masm.Mem(masm.Ctx, exectest.OffLastRet+16))
	a.MoveImm(masm.R0, 0)
	a.Load(masm.W64, masm.R2, masm.Mem(masm.Ctx, exectest.OffLastCW))
	a.ShrImm(masm.W64, masm.R2, masm.R2, 8)
	a.AndImm(masm.W64, masm.R2, masm.R2, 0xff)
	a.AddImm(masm.W64, masm.R2, masm.R2, 2)
	a.ShlImm(masm.W64, masm.R2, masm.R2, 4)
	a.Sub(masm.W64, masm.Frame, masm.Frame, masm.R2)
	a.Load(masm.W64, masm.R2, masm.Mem(masm.Ctx, exectest.OffLastRet))
	a.JumpReg(masm.R2)
	code, err := a.Finish()
	if err != nil {
		t.Fatal(err)
	}
	c, err := exectest.Exec(code)
	if err != nil {
		t.Skip(err)
	}
	return c
}

const callSrc = `
function f(x, y) { return x * 0.5 + y; }
function loop(g, a, n) {
  var s = 0.25, k = 3;
  for (var i = 0; i < n; i++) {
    var e = a[i];
    s = g(s, e) + k;
    k = k + 1;
  }
  return s + k;
}`

func callGo(a []float64, n int) float64 {
	s, k := 0.25, 3.0
	for i := 0; i < n; i++ {
		s = (s*0.5 + a[i]) + k
		k++
	}
	return s + k
}

func callFeedback(fn *bytecode.Function, callee unsafe.Pointer) *callFB {
	return &callFB{fn: fn, callee: callee}
}

// callFB gives the kinds of the loop function: r0 g a function, r1 a an
// array, r2 n int32, the rest numbers (s double, k and i int32), the
// call's result a double, the Call site's callee.
type callFB struct {
	fn     *bytecode.Function
	callee unsafe.Pointer
}

func (f *callFB) Site(pc int) opt.Site {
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
		s.Callee = f.callee
	case bytecode.GetElem:
		s.Kinds[0] = opt.KDouble
		s.Kinds[1] = opt.KArray
		s.Kinds[2] = opt.KInt32
	case bytecode.LoadInt, bytecode.Inc, bytecode.AddImm, bytecode.JmpLt, bytecode.JmpGe:
		for i := range s.Kinds {
			if s.Kinds[i] == opt.KNumber {
				s.Kinds[i] = opt.KInt32
			}
		}
	}
	return s
}

func (f *callFB) BackEdges(pc int) uint32 {
	w := f.fn.Code[pc]
	if op := bytecode.DecodeOp(w); (op.Jumps() || op == bytecode.Jmp) && bytecode.DecodeSBx(w) < 0 {
		return 100000
	}
	return 0
}

func callOptions() opt.Options {
	o := testOptions()
	o.Conv.Call = callConv()
	return o
}

// TestDirectCall runs the loop with the direct call, then with a callee
// that is the wrong template, then with one that has no compiled code:
// both must exit at the Call with the frame the interpreter can go on
// from.
func TestDirectCall(t *testing.T) {
	skipNoExec(t)
	fn := compileJS(t, callSrc, "loop")
	t.Log(bytecode.Disassemble(fn))
	callee := compileJS(t, callSrc, "f")
	code := buildCallee(t, 2, func(a masm.Assembler) {
		a.MoveDoubleImm(masm.F2, 0.5)
		a.MulDouble(masm.F0, masm.F0, masm.F2)
		a.AddDouble(masm.F0, masm.F0, masm.F1)
	})
	defer code.Free()
	fo := &exectest.FuncObject{Identity: unsafe.Pointer(callee), Entry: code.Base()}
	fo.Obj.Class = 2 // ClassFunction
	fb := callFeedback(fn, unsafe.Pointer(callee))
	o := callOptions()
	o.Dump = true
	r, c := region(t, fn, fb, o)
	defer c.Free()
	dump(t, "call", r)
	t.Log(r.IR)
	t.Logf("stats %+v, calls %+v", r.Stats, r.Calls)
	if r.Stats.DirectCalls != 1 || len(r.Calls) != 1 {
		t.Fatalf("direct calls %d, call sites %d, want 1, 1", r.Stats.DirectCalls, len(r.Calls))
	}
	const N = 2000
	xs := make([]float64, N)
	for i := range xs {
		xs[i] = float64(i%17) - 3.5
	}
	setup := func(s *exectest.Session, f *exectest.FuncObject) {
		s.Frames[0] = objVal(&f.Obj)
		s.Frames[1] = objVal(&newArray(xs).Obj)
		s.Frames[2] = num(N)
		interpPrologue(t, fn, s, r.EntryPC)
	}
	want := callGo(xs, N)
	check := func(s *exectest.Session, retPC int) {
		t.Helper()
		got := s.Frames[int(bytecode.DecodeA(fn.Code[retPC]))]
		if got.Ptr != nil || math.Float64frombits(got.Bits) != want {
			t.Fatalf("loop = %v, want %v", math.Float64frombits(got.Bits), want)
		}
	}

	// The direct call, to the loop's end, then the rest in the
	// interpreter.
	s := exectest.NewSession()
	setup(s, fo)
	exits := 0
	for {
		pc, _, reason, _ := run(s, r, c)
		exits++
		if reason == opt.ExitFuel {
			s.Ctx.Fuel = 1 << 20
			continue
		}
		if reason != opt.ExitEnd {
			t.Fatalf("exit at pc %d reason %s", pc, reason)
		}
		check(s, interp(t, fn, s, nil, pc, -1))
		break
	}
	cs := r.Calls[0]
	if s.Ctx.LastRet != c.Base()+uintptr(cs.Return) {
		t.Fatalf("return address %#x, want region+%#x", s.Ctx.LastRet, cs.Return)
	}
	w := uint32(s.Ctx.LastCall)
	if want := fn.Code[cs.PC]; w != want {
		t.Fatalf("call word %#x, want %#x", w, want)
	}
	t.Logf("direct call ok: %d exits", exits)

	// Another template, and a callee without code: an exit at the Call,
	// from which the interpreter (which calls f in Go here) goes on.
	for _, tc := range []struct {
		name string
		fo   *exectest.FuncObject
	}{
		{"other template", &exectest.FuncObject{Identity: unsafe.Pointer(fn), Entry: code.Base()}},
		{"not compiled", &exectest.FuncObject{Identity: unsafe.Pointer(callee)}},
	} {
		tc.fo.Obj.Class = 2
		s := exectest.NewSession()
		setup(s, tc.fo)
		pc, _, reason, _ := run(s, r, c)
		if reason != opt.ExitCallee || bytecode.DecodeOp(fn.Code[pc]) != bytecode.Call {
			t.Fatalf("%s: exit at pc %d (%s) reason %s, want the Call, callee", tc.name, pc, bytecode.DecodeOp(fn.Code[pc]), reason)
		}
		interpCall := func(f *exectest.FuncObject, args []exectest.Value) exectest.Value {
			x := math.Float64frombits(args[0].Bits)
			y := math.Float64frombits(args[1].Bits)
			return num(x*0.5 + y)
		}
		retPC := interpWithCalls(t, fn, s, nil, pc, -1, interpCall)
		check(s, retPC)
	}
}

// TestDirectCallForcedExits forces each guard of the call region in turn.
func TestDirectCallForcedExits(t *testing.T) {
	skipNoExec(t)
	fn := compileJS(t, callSrc, "loop")
	callee := compileJS(t, callSrc, "f")
	code := buildCallee(t, 2, func(a masm.Assembler) {
		a.MoveDoubleImm(masm.F2, 0.5)
		a.MulDouble(masm.F0, masm.F0, masm.F2)
		a.AddDouble(masm.F0, masm.F0, masm.F1)
	})
	defer code.Free()
	fo := &exectest.FuncObject{Identity: unsafe.Pointer(callee), Entry: code.Base()}
	fo.Obj.Class = 2
	fb := callFeedback(fn, unsafe.Pointer(callee))
	o := callOptions()
	r0, c0 := region(t, fn, fb, o)
	c0.Free()
	const N = 300
	xs := make([]float64, N)
	for i := range xs {
		xs[i] = float64(i%11) * 0.75
	}
	want := callGo(xs, N)
	interpCall := func(f *exectest.FuncObject, args []exectest.Value) exectest.Value {
		x := math.Float64frombits(args[0].Bits)
		y := math.Float64frombits(args[1].Bits)
		return num(x*0.5 + y)
	}
	for g := 0; g < r0.Stats.GuardSites; g++ {
		o.ForceExitAt = g
		r, c := region(t, fn, fb, o)
		s := exectest.NewSession()
		s.Frames[0] = objVal(&fo.Obj)
		s.Frames[1] = objVal(&newArray(xs).Obj)
		s.Frames[2] = num(N)
		interpPrologue(t, fn, s, r.EntryPC)
		pc, entry, reason, index := run(s, r, c)
		ex := r.Exits[index]
		if ex.PC != pc || ex.Entry != entry || ex.Reason != reason {
			t.Fatalf("guard %d: exit %d is %+v, got pc %d entry %v reason %s", g, index, ex, pc, entry, reason)
		}
		retPC := interpWithCalls(t, fn, s, nil, pc, -1, interpCall)
		got := s.Frames[int(bytecode.DecodeA(fn.Code[retPC]))]
		if got.Ptr != nil || math.Float64frombits(got.Bits) != want {
			t.Fatalf("guard %d (exit pc %d %s): loop = %v, want %v", g, pc, reason, math.Float64frombits(got.Bits), want)
		}
		c.Free()
	}
	t.Logf("%d forced exits ok", r0.Stats.GuardSites)
}

// BenchmarkDirectCall times the loop: ns per iteration (a call each).
func BenchmarkDirectCall(b *testing.B) {
	skipNoExec(b)
	t := &testing.T{}
	fn := compileJS(t, callSrc, "loop")
	callee := compileJS(t, callSrc, "f")
	code := buildCallee(t, 2, func(a masm.Assembler) {
		a.MoveDoubleImm(masm.F2, 0.5)
		a.MulDouble(masm.F0, masm.F0, masm.F2)
		a.AddDouble(masm.F0, masm.F0, masm.F1)
	})
	defer code.Free()
	fo := &exectest.FuncObject{Identity: unsafe.Pointer(callee), Entry: code.Base()}
	fo.Obj.Class = 2
	r, err := opt.Compile(fn, callFeedback(fn, unsafe.Pointer(callee)), nil, callOptions())
	if err != nil {
		b.Fatal(err)
	}
	c, err := exectest.Exec(r.Code)
	if err != nil {
		b.Skip(err)
	}
	defer c.Free()
	const N = 4096
	xs := make([]float64, N)
	arr := newArray(xs)
	s := exectest.NewSession()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.Frames[0] = objVal(&fo.Obj)
		s.Frames[1] = objVal(&arr.Obj)
		s.Frames[2] = num(N)
		interpPrologue(t, fn, s, r.EntryPC)
		s.Ctx.Fuel = 1 << 20
		s.Run(c.Base() + uintptr(r.EntryOffset))
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/N, "ns/iter")
}
