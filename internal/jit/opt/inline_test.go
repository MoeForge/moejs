package opt_test

import (
	"math"
	"testing"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/opt"
	"github.com/MoeForge/moejs/internal/jit/opt/exectest"
)

// The inlining tests compile a loop whose Call has one callee template
// with feedback for the callee too (opt.CalleeFeedback), so that the
// region inlines it: no direct call is made (the call conv has no compiled
// entry to give), and every exit, inside the inlined body or not, must
// leave a frame from which the interpreter, making the call itself, ends
// in the same result.

func inlineConv() opt.CallConv {
	cc := callConv()
	cc.Inline = opt.InlineConv{
		Supported: true,
		Realm:     exectest.OffFRealm,
		ICBase:    exectest.OffFICBase,
		ICUnbound: exectest.ICUnbound,
		Depth:     exectest.OffDepth,
		MaxDepth:  4096,
	}
	return cc
}

func inlineOptions() opt.Options {
	o := testOptions()
	o.Conv.Call = inlineConv()
	return o
}

// inlineFB is callFB with the callee's feedback: every register of the
// callee a number (double), as f's are.
type inlineFB struct {
	callFB
	calleeFn *bytecode.Function
	cfb      opt.Feedback
}

func (f *inlineFB) CalleeFeedback(callee *bytecode.Function) opt.Feedback {
	if callee != f.calleeFn {
		return nil
	}
	return f.cfb
}

// numberFB gives every register of fn the kind k at every site.
type numberFB struct {
	fn *bytecode.Function
	k  opt.Kinds
}

func (f *numberFB) Site(pc int) opt.Site {
	res, p1, p2 := opt.SiteOperands(f.fn, pc)
	var s opt.Site
	s.Count = 1000
	for i, r := range [3]int{res, p1, p2} {
		if r >= 0 {
			s.Kinds[i] = f.k
		}
	}
	return s
}

func (f *numberFB) BackEdges(pc int) uint32 { return 0 }

// fObject returns a closure of template fn in the session's realm.
func fObject(s *exectest.Session, fn *bytecode.Function) *exectest.FuncObject {
	fo := &exectest.FuncObject{Identity: unsafe.Pointer(fn), Realm: s.Ctx.Realm}
	fo.Obj.Class = 2
	return fo
}

func TestInline(t *testing.T) {
	skipNoExec(t)
	fn := compileJS(t, callSrc, "loop")
	callee := compileJS(t, callSrc, "f")
	t.Log(bytecode.Disassemble(callee))
	fb := &inlineFB{callFB: callFB{fn: fn, callee: unsafe.Pointer(callee)}, calleeFn: callee,
		cfb: &numberFB{fn: callee, k: opt.KDouble}}
	o := inlineOptions()
	o.Dump = true
	r, c := region(t, fn, fb, o)
	defer c.Free()
	dump(t, "inline", r)
	t.Log(r.IR)
	t.Logf("stats %+v", r.Stats)
	if r.Stats.Inlined != 1 || r.Stats.DirectCalls != 0 || len(r.Calls) != 0 {
		t.Fatalf("inlined %d, direct calls %d, want 1, 0", r.Stats.Inlined, r.Stats.DirectCalls)
	}
	const N = 2000
	xs := make([]float64, N)
	for i := range xs {
		xs[i] = float64(i%17) - 3.5
	}
	want := callGo(xs, N)
	interpCall := func(f *exectest.FuncObject, args []exectest.Value) exectest.Value {
		x := math.Float64frombits(args[0].Bits)
		y := math.Float64frombits(args[1].Bits)
		return num(x*0.5 + y)
	}
	setup := func(s *exectest.Session, f *exectest.FuncObject) {
		s.Frames[0] = objVal(&f.Obj)
		s.Frames[1] = objVal(&newArray(xs).Obj)
		s.Frames[2] = num(N)
		interpPrologue(t, fn, s, r.EntryPC)
	}
	check := func(s *exectest.Session, retPC int) {
		t.Helper()
		got := s.Frames[int(bytecode.DecodeA(fn.Code[retPC]))]
		if got.Ptr != nil || math.Float64frombits(got.Bits) != want {
			t.Fatalf("loop = %v, want %v", math.Float64frombits(got.Bits), want)
		}
	}

	// Inlined, to the loop's end.
	s := exectest.NewSession()
	setup(s, fObject(s, callee))
	for {
		pc, _, reason, _ := run(s, r, c)
		if reason == opt.ExitFuel {
			s.Ctx.Fuel = 1 << 20
			continue
		}
		if reason != opt.ExitEnd {
			t.Fatalf("exit at pc %d reason %s", pc, reason)
		}
		check(s, interpWithCalls(t, fn, s, nil, pc, -1, interpCall))
		break
	}

	// The callee guard: another template, another realm, the call depth
	// at the limit. Each exits at the Call; the interpreter makes it.
	for _, tc := range []struct {
		name string
		mod  func(s *exectest.Session, f *exectest.FuncObject)
	}{
		{"other template", func(s *exectest.Session, f *exectest.FuncObject) { f.Identity = unsafe.Pointer(fn) }},
		{"other realm", func(s *exectest.Session, f *exectest.FuncObject) { f.Realm = 0x0bad }},
		{"depth", func(s *exectest.Session, f *exectest.FuncObject) { s.Ctx.Depth = 4096 }},
	} {
		s := exectest.NewSession()
		f := fObject(s, callee)
		tc.mod(s, f)
		setup(s, f)
		pc, _, reason, _ := run(s, r, c)
		if reason != opt.ExitCallee || bytecode.DecodeOp(fn.Code[pc]) != bytecode.Call {
			t.Fatalf("%s: exit at pc %d (%s) reason %s, want the Call, callee", tc.name, pc, bytecode.DecodeOp(fn.Code[pc]), reason)
		}
		check(s, interpWithCalls(t, fn, s, nil, pc, -1, interpCall))
	}
}

// TestInlineForcedExits forces each guard of the region in turn, those of
// the inlined body included.
func TestInlineForcedExits(t *testing.T) {
	skipNoExec(t)
	fn := compileJS(t, callSrc, "loop")
	callee := compileJS(t, callSrc, "f")
	fb := &inlineFB{callFB: callFB{fn: fn, callee: unsafe.Pointer(callee)}, calleeFn: callee,
		cfb: &numberFB{fn: callee, k: opt.KDouble}}
	o := inlineOptions()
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
		s.Frames[0] = objVal(&fObject(s, callee).Obj)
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

// A method with a property load, called on an object: the inlined body
// reads the callee's own inline cache through its IC base, and this.
const methodSrc = `
function getX(k) { return this.x * k; }
function mloop(o, m, n) {
  var s = 0;
  for (var i = 0; i < n; i++) {
    s = s + o.m(i);
  }
  return s;
}`

// methodFB: r0 o an object, r1 m (unused), r2 n int32; the rest numbers
// (doubles for s and the call's result, int32 for i); GetProp o.m a
// function; the Call's callee getX.
type methodFB struct {
	fn, callee *bytecode.Function
}

func (f *methodFB) Site(pc int) opt.Site {
	var s opt.Site
	s.Count = 1000
	w := f.fn.Code[pc]
	op := bytecode.DecodeOp(w)
	res, p1, p2 := opt.SiteOperands(f.fn, pc)
	kind := func(r int) opt.Kinds {
		switch {
		case r < 0:
			return 0
		case r == 0:
			return opt.KObject
		}
		return opt.KInt32
	}
	s.Kinds = [3]opt.Kinds{kind(res), kind(p1), kind(p2)}
	switch op {
	case bytecode.GetProp:
		s.Kinds = [3]opt.Kinds{opt.KFunction, opt.KObject, 0}
	case bytecode.Call:
		s.Kinds = [3]opt.Kinds{opt.KDouble, opt.KFunction, opt.KObject}
		s.Callee = unsafe.Pointer(f.callee)
	case bytecode.Add:
		s.Kinds = [3]opt.Kinds{opt.KDouble, opt.KDouble, opt.KDouble}
	}
	return s
}

func (f *methodFB) BackEdges(pc int) uint32 {
	w := f.fn.Code[pc]
	if op := bytecode.DecodeOp(w); (op.Jumps() || op == bytecode.Jmp) && bytecode.DecodeSBx(w) < 0 {
		return 100000
	}
	return 0
}

func (f *methodFB) CalleeFeedback(callee *bytecode.Function) opt.Feedback {
	if callee != f.callee {
		return nil
	}
	return &getXFB{fn: callee}
}

// getXFB: getX's this an object, this.x and the product doubles, k int32.
type getXFB struct{ fn *bytecode.Function }

func (f *getXFB) Site(pc int) opt.Site {
	var s opt.Site
	s.Count = 1000
	switch bytecode.DecodeOp(f.fn.Code[pc]) {
	case bytecode.LoadThis, bytecode.CoerceThis:
		s.Kinds[0] = opt.KObject
	case bytecode.GetProp:
		s.Kinds = [3]opt.Kinds{opt.KDouble, opt.KObject, 0}
	case bytecode.Mul:
		s.Kinds = [3]opt.Kinds{opt.KDouble, opt.KDouble, opt.KInt32}
	}
	return s
}

func (f *getXFB) BackEdges(pc int) uint32 { return 0 }

func TestInlineMethod(t *testing.T) {
	runInlineMethod(t, false)
}

func TestInlineMethodForcedExits(t *testing.T) {
	runInlineMethod(t, true)
}

func runInlineMethod(t *testing.T, forced bool) {
	skipNoExec(t)
	fn := compileJS(t, methodSrc, "mloop")
	callee := compileJS(t, methodSrc, "getX")
	if !forced {
		t.Log(bytecode.Disassemble(fn))
		t.Log(bytecode.Disassemble(callee))
	}
	fb := &methodFB{fn: fn, callee: callee}
	o := inlineOptions()
	o.Dump = !forced
	r0, c0 := region(t, fn, fb, o)
	c0.Free()
	if !forced {
		t.Log(r0.IR)
		t.Logf("stats %+v", r0.Stats)
	}
	if r0.Stats.Inlined != 1 {
		t.Fatalf("inlined %d, want 1", r0.Stats.Inlined)
	}
	const N = 500
	const X = 1.5
	want := 0.0
	for i := 0; i < N; i++ {
		want += X * float64(i)
	}
	// The model: o has the shape os with m at slot 0 and x at slot 1. The
	// caller's IC entries come first in the table (base 0), getX's after
	// them (base = caller's count).
	os := &exectest.Shape{}
	setup := func(s *exectest.Session) *exectest.FuncObject {
		f := fObject(s, callee)
		f.ICBase = fn.ICCount
		o := &exectest.Object{Shape: os, Flags: 1, Slots: []exectest.Value{objVal(&f.Obj), num(X)}}
		ics := make([]exectest.ICEntry, fn.ICCount+callee.ICCount)
		for i := range ics {
			ics[i] = exectest.ICEntry{Shape: os, Epoch: 1}
		}
		for pc := 0; pc < len(fn.Code); pc += 1 + bytecode.DecodeOp(fn.Code[pc]).ExtraWords() {
			if bytecode.DecodeOp(fn.Code[pc]) == bytecode.GetProp {
				ics[fn.Code[pc+1]>>16].Loc = 0 // m
			}
		}
		for pc := 0; pc < len(callee.Code); pc += 1 + bytecode.DecodeOp(callee.Code[pc]).ExtraWords() {
			if bytecode.DecodeOp(callee.Code[pc]) == bytecode.GetProp {
				ics[fn.ICCount+callee.Code[pc+1]>>16].Loc = 1 // x
			}
		}
		s.SetIC(ics)
		s.Frames[0] = objVal(o)
		s.Frames[2] = num(N)
		return f
	}
	pr := props{"m": 0, "x": 1}
	interpCall := func(f *exectest.FuncObject, args []exectest.Value) exectest.Value {
		return num(X * math.Float64frombits(args[0].Bits))
	}
	check := func(s *exectest.Session, retPC int) {
		t.Helper()
		got := s.Frames[int(bytecode.DecodeA(fn.Code[retPC]))]
		if got.Ptr != nil || math.Float64frombits(got.Bits) != want {
			t.Fatalf("mloop = %v, want %v", math.Float64frombits(got.Bits), want)
		}
	}
	if !forced {
		r, c := region(t, fn, fb, o)
		defer c.Free()
		s := exectest.NewSession()
		setup(s)
		interpPrologue(t, fn, s, r.EntryPC)
		for {
			pc, _, reason, _ := run(s, r, c)
			if reason == opt.ExitFuel {
				s.Ctx.Fuel = 1 << 20
				continue
			}
			if reason != opt.ExitEnd {
				t.Fatalf("exit at pc %d reason %s", pc, reason)
			}
			check(s, interpWithCalls(t, fn, s, pr, pc, -1, interpCall))
			break
		}
		// Unbound caches: an exit at the Call.
		s = exectest.NewSession()
		f := setup(s)
		f.ICBase = exectest.ICUnbound
		interpPrologue(t, fn, s, r.EntryPC)
		pc, _, reason, _ := run(s, r, c)
		if reason != opt.ExitCallee || bytecode.DecodeOp(fn.Code[pc]) != bytecode.Call {
			t.Fatalf("unbound: exit at pc %d (%s) reason %s, want the Call, callee", pc, bytecode.DecodeOp(fn.Code[pc]), reason)
		}
		check(s, interpWithCalls(t, fn, s, pr, pc, -1, interpCall))
		return
	}
	for g := 0; g < r0.Stats.GuardSites; g++ {
		o.ForceExitAt = g
		r, c := region(t, fn, fb, o)
		s := exectest.NewSession()
		setup(s)
		interpPrologue(t, fn, s, r.EntryPC)
		pc, entry, reason, index := run(s, r, c)
		ex := r.Exits[index]
		if ex.PC != pc || ex.Entry != entry || ex.Reason != reason {
			t.Fatalf("guard %d: exit %d is %+v, got pc %d entry %v reason %s", g, index, ex, pc, entry, reason)
		}
		check(s, interpWithCalls(t, fn, s, pr, pc, -1, interpCall))
		c.Free()
	}
	t.Logf("%d forced exits ok", r0.Stats.GuardSites)
}

// BenchmarkInline times the inlined loop: ns per iteration.
func BenchmarkInline(b *testing.B) {
	skipNoExec(b)
	t := &testing.T{}
	fn := compileJS(t, callSrc, "loop")
	callee := compileJS(t, callSrc, "f")
	fb := &inlineFB{callFB: callFB{fn: fn, callee: unsafe.Pointer(callee)}, calleeFn: callee,
		cfb: &numberFB{fn: callee, k: opt.KDouble}}
	r, err := opt.Compile(fn, fb, nil, inlineOptions())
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
	fo := fObject(s, callee)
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

// A closure reading its enclosing binding: the inlined body takes the
// environment from the callee's function object (InlineConv.Env).
const closureSrc = `
function mk(k) {
  function g(x) { return x * k + 1; }
  function cloop(h, a, n) {
    var s = 0;
    for (var i = 0; i < n; i++) { s = s + h(a[i]); }
    return s;
  }
  return [g, cloop];
}`

func TestInlineClosure(t *testing.T)            { runInlineClosure(t, false) }
func TestInlineClosureForcedExits(t *testing.T) { runInlineClosure(t, true) }

func runInlineClosure(t *testing.T, forced bool) {
	skipNoExec(t)
	fn := compileJS(t, closureSrc, "cloop")
	callee := compileJS(t, closureSrc, "g")
	if !forced {
		t.Log(bytecode.Disassemble(fn))
		t.Log(bytecode.Disassemble(callee))
	}
	fb := &inlineFB{callFB: callFB{fn: fn, callee: unsafe.Pointer(callee)}, calleeFn: callee,
		cfb: &numberFB{fn: callee, k: opt.KDouble}}
	o := inlineOptions()
	o.Conv.Call.Inline.Env = exectest.OffFEnv
	o.Dump = !forced
	r0, c0 := region(t, fn, fb, o)
	c0.Free()
	if !forced {
		t.Log(r0.IR)
		t.Logf("stats %+v", r0.Stats)
	}
	if r0.Stats.Inlined != 1 {
		t.Fatalf("inlined %d, want 1", r0.Stats.Inlined)
	}
	// Without InlineConv.Env the callee is not inlined.
	o2 := inlineOptions()
	if r, err := opt.Compile(fn, fb, nil, o2); err == nil && r.Stats.Inlined != 0 {
		t.Fatalf("inlined %d without InlineConv.Env", r.Stats.Inlined)
	}
	const N = 400
	const K = 3.0
	xs := make([]float64, N)
	want := 0.0
	for i := range xs {
		xs[i] = float64(i%9) * 0.25
		want += xs[i]*K + 1
	}
	env := &exectest.Env{N: 8}
	for i := range env.Slots {
		env.Slots[i] = num(K)
	}
	setup := func(s *exectest.Session) {
		f := fObject(s, callee)
		f.Env = env
		s.Frames[0] = objVal(&f.Obj)
		s.Frames[1] = objVal(&newArray(xs).Obj)
		s.Frames[2] = num(N)
	}
	interpCall := func(f *exectest.FuncObject, args []exectest.Value) exectest.Value {
		return num(math.Float64frombits(args[0].Bits)*K + 1)
	}
	check := func(s *exectest.Session, retPC int) {
		t.Helper()
		got := s.Frames[int(bytecode.DecodeA(fn.Code[retPC]))]
		if got.Ptr != nil || math.Float64frombits(got.Bits) != want {
			t.Fatalf("cloop = %v, want %v", math.Float64frombits(got.Bits), want)
		}
	}
	runTo := func(r *opt.Region, c *exectest.Code, s *exectest.Session, loop bool) {
		t.Helper()
		for {
			pc, entry, reason, index := run(s, r, c)
			if loop && reason == opt.ExitFuel {
				s.Ctx.Fuel = 1 << 20
				continue
			}
			ex := r.Exits[index]
			if ex.PC != pc || ex.Entry != entry || ex.Reason != reason {
				t.Fatalf("exit %d is %+v, got pc %d entry %v reason %s", index, ex, pc, entry, reason)
			}
			if loop && reason != opt.ExitEnd {
				t.Fatalf("exit at pc %d reason %s", pc, reason)
			}
			check(s, interpWithCalls(t, fn, s, nil, pc, -1, interpCall))
			return
		}
	}
	if !forced {
		r, c := region(t, fn, fb, o)
		defer c.Free()
		s := exectest.NewSession()
		setup(s)
		interpPrologue(t, fn, s, r.EntryPC)
		runTo(r, c, s, true)
		return
	}
	for g := 0; g < r0.Stats.GuardSites; g++ {
		o.ForceExitAt = g
		r, c := region(t, fn, fb, o)
		s := exectest.NewSession()
		setup(s)
		interpPrologue(t, fn, s, r.EntryPC)
		runTo(r, c, s, false)
		c.Free()
	}
	t.Logf("%d forced exits ok", r0.Stats.GuardSites)
}

// A callee with two returns of different types (the join after the call
// is a double). The callees the inliner must refuse are in refuse_test.go.
const branchSrc = `
function h(x) { if (x < 2) return 1; return x * 0.5; }
function bloop(f, a, n) {
  var s = 0;
  for (var i = 0; i < n; i++) { s = s + f(a[i]); }
  return s;
}`

func TestInlineBranches(t *testing.T)            { runInlineBranches(t, false) }
func TestInlineBranchesForcedExits(t *testing.T) { runInlineBranches(t, true) }

func runInlineBranches(t *testing.T, forced bool) {
	skipNoExec(t)
	fn := compileJS(t, branchSrc, "bloop")
	callee := compileJS(t, branchSrc, "h")
	fb := &inlineFB{callFB: callFB{fn: fn, callee: unsafe.Pointer(callee)}, calleeFn: callee,
		cfb: &numberFB{fn: callee, k: opt.KDouble}}
	o := inlineOptions()
	o.Dump = !forced
	r0, c0 := region(t, fn, fb, o)
	c0.Free()
	if !forced {
		t.Log(bytecode.Disassemble(callee))
		t.Log(r0.IR)
		t.Logf("stats %+v", r0.Stats)
	}
	if r0.Stats.Inlined != 1 {
		t.Fatalf("inlined %d, want 1", r0.Stats.Inlined)
	}
	const N = 300
	xs := make([]float64, N)
	want := 0.0
	hGo := func(x float64) float64 {
		if x < 2 {
			return 1
		}
		return x * 0.5
	}
	for i := range xs {
		xs[i] = float64(i%7) * 0.75
		want += hGo(xs[i])
	}
	interpCall := func(f *exectest.FuncObject, args []exectest.Value) exectest.Value {
		return num(hGo(math.Float64frombits(args[0].Bits)))
	}
	runOnce := func(r *opt.Region, c *exectest.Code) {
		t.Helper()
		s := exectest.NewSession()
		s.Frames[0] = objVal(&fObject(s, callee).Obj)
		s.Frames[1] = objVal(&newArray(xs).Obj)
		s.Frames[2] = num(N)
		interpPrologue(t, fn, s, r.EntryPC)
		for {
			pc, entry, reason, index := run(s, r, c)
			if !forced && reason == opt.ExitFuel {
				s.Ctx.Fuel = 1 << 20
				continue
			}
			ex := r.Exits[index]
			if ex.PC != pc || ex.Entry != entry || ex.Reason != reason {
				t.Fatalf("exit %d is %+v, got pc %d entry %v reason %s", index, ex, pc, entry, reason)
			}
			retPC := interpWithCalls(t, fn, s, nil, pc, -1, interpCall)
			got := s.Frames[int(bytecode.DecodeA(fn.Code[retPC]))]
			if got.Ptr != nil || math.Float64frombits(got.Bits) != want {
				t.Fatalf("bloop (exit pc %d %s) = %v, want %v", pc, reason, math.Float64frombits(got.Bits), want)
			}
			return
		}
	}
	if !forced {
		r, c := region(t, fn, fb, o)
		defer c.Free()
		runOnce(r, c)
	} else {
		for g := 0; g < r0.Stats.GuardSites; g++ {
			o.ForceExitAt = g
			r, c := region(t, fn, fb, o)
			runOnce(r, c)
			c.Free()
		}
		t.Logf("%d forced exits ok", r0.Stats.GuardSites)
	}
}

// TestARM64Compiles compiles every test region for both targets,
// whatever the host (the execution tests run each region on the host's
// own: amd64, or arm64 under qemu-aarch64), and checks that both make the
// same optimizations.
func TestARM64Compiles(t *testing.T) {
	type tc struct {
		name string
		fn   *bytecode.Function
		fb   opt.Feedback
		o    opt.Options
	}
	var cases []tc
	add := func(name string, fn *bytecode.Function, fb opt.Feedback, o opt.Options) {
		cases = append(cases, tc{name, fn, fb, o})
	}
	{
		fn := compileJS(t, callSrc, "loop")
		callee := compileJS(t, callSrc, "f")
		add("direct call", fn, callFeedback(fn, unsafe.Pointer(callee)), callOptions())
		add("inline", fn, &inlineFB{callFB: callFB{fn: fn, callee: unsafe.Pointer(callee)}, calleeFn: callee,
			cfb: &numberFB{fn: callee, k: opt.KDouble}}, inlineOptions())
	}
	{
		fn := compileJS(t, methodSrc, "mloop")
		callee := compileJS(t, methodSrc, "getX")
		add("inline method", fn, &methodFB{fn: fn, callee: callee}, inlineOptions())
	}
	{
		fn := compileJS(t, closureSrc, "cloop")
		callee := compileJS(t, closureSrc, "g")
		o := inlineOptions()
		o.Conv.Call.Inline.Env = exectest.OffFEnv
		add("inline closure", fn, &inlineFB{callFB: callFB{fn: fn, callee: unsafe.Pointer(callee)}, calleeFn: callee,
			cfb: &numberFB{fn: callee, k: opt.KDouble}}, o)
	}
	{
		fn := compileJS(t, branchSrc, "bloop")
		callee := compileJS(t, branchSrc, "h")
		add("inline branches", fn, &inlineFB{callFB: callFB{fn: fn, callee: unsafe.Pointer(callee)}, calleeFn: callee,
			cfb: &numberFB{fn: callee, k: opt.KDouble}}, inlineOptions())
	}
	for _, k := range []kernel{am3Kernel(), relaxKernel(), k1iKernel(), sumsqKernel(), globKernel()} {
		fn := compileJS(t, k.src, k.fn)
		curFn = fn
		add(k.name, fn, k.fb(fn), testOptions())
	}
	{
		fn := compileJS(t, litSrc, "mk")
		add("alloc site", fn, &litFB{fn}, allocOptions())
	}
	for _, c := range cases {
		o := c.o
		o.Target = opt.AMD64
		r64, err := opt.Compile(c.fn, c.fb, nil, o)
		if err != nil {
			t.Fatalf("%s amd64: %v", c.name, err)
		}
		o.Target = opt.ARM64
		r, err := opt.Compile(c.fn, c.fb, nil, o)
		if err != nil {
			t.Fatalf("%s arm64: %v", c.name, err)
		}
		if r.Stats.Inlined != r64.Stats.Inlined || r.Stats.DirectCalls != r64.Stats.DirectCalls || r.Stats.AllocSites != r64.Stats.AllocSites {
			t.Fatalf("%s: arm64 stats %+v, amd64 %+v", c.name, r.Stats, r64.Stats)
		}
		t.Logf("%s: amd64 %d bytes, arm64 %d bytes, inlined %d", c.name, len(r64.Code), len(r.Code), r.Stats.Inlined)
	}
}

// TestInlineExitsFallBack: a Call whose site has exited half the
// blacklist mark is no longer inlined but called.
func TestInlineExitsFallBack(t *testing.T) {
	fn := compileJS(t, callSrc, "loop")
	callee := compileJS(t, callSrc, "f")
	fb := &exitsFB{inlineFB: inlineFB{callFB: callFB{fn: fn, callee: unsafe.Pointer(callee)}, calleeFn: callee,
		cfb: &numberFB{fn: callee, k: opt.KDouble}}}
	o := inlineOptions()
	r, err := opt.Compile(fn, fb, nil, o)
	if err != nil {
		t.Fatal(err)
	}
	if r.Stats.Inlined != 1 {
		t.Fatalf("inlined %d, want 1", r.Stats.Inlined)
	}
	fb.exits = o.MaxExits / 2
	r, err = opt.Compile(fn, fb, nil, o)
	if err != nil {
		t.Fatal(err)
	}
	if r.Stats.Inlined != 0 || r.Stats.DirectCalls != 1 {
		t.Fatalf("after %d exits: inlined %d, direct calls %d, want 0, 1", fb.exits, r.Stats.Inlined, r.Stats.DirectCalls)
	}
}

type exitsFB struct {
	inlineFB
	exits uint32
}

func (f *exitsFB) Site(pc int) opt.Site {
	s := f.inlineFB.Site(pc)
	if bytecode.DecodeOp(f.fn.Code[pc]) == bytecode.Call {
		s.Exits = f.exits
	}
	return s
}
