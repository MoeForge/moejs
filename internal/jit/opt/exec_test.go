package opt_test

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/compiler"
	"github.com/MoeForge/moejs/internal/jit/opt"
	"github.com/MoeForge/moejs/internal/jit/opt/exectest"
	"github.com/MoeForge/moejs/syntax"
)

// The execution tests compile real bytecode (the compiler's output for a
// JavaScript source) into a D region, run it in an exectest session with
// synthesized feedback and model objects, and compare with the same
// computation done in Go. They run on amd64 and arm64 (the exectest
// trampoline's hosts; arm64 also under qemu-aarch64).

// skipNoExec skips a test that runs regions on a host without the
// exectest trampoline.
func skipNoExec(tb testing.TB) {
	tb.Helper()
	if !exectest.Runnable {
		tb.Skip("no exectest trampoline (needs -tags moejs_jit on amd64 or arm64)")
	}
}

// hostTarget is the opt target of the host the tests run on.
func hostTarget() opt.Target {
	if runtime.GOARCH == "arm64" {
		return opt.ARM64
	}
	return opt.AMD64
}

func compileJS(t *testing.T, src, name string) *bytecode.Function {
	t.Helper()
	s, err := syntax.ParseScript("test.js", src, syntax.Options{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := compiler.CompileScript(s)
	if err != nil {
		t.Fatal(err)
	}
	var find func(f *bytecode.Function) *bytecode.Function
	find = func(f *bytecode.Function) *bytecode.Function {
		if f.Name == name {
			return f
		}
		for _, c := range f.Children {
			if r := find(c); r != nil {
				return r
			}
		}
		return nil
	}
	fn := find(root)
	if fn == nil {
		t.Fatalf("no function %q", name)
	}
	bytecode.MarkOverlapCalls(fn)
	return fn
}

// feedback is a synthesized Feedback: kinds per register, applied to every
// site's operand positions by the instruction's operand registers.
type feedback struct {
	fn     *bytecode.Function
	kinds  map[int]opt.Kinds
	elem   map[int]uint8 // typed array element kind by register
	result map[int]opt.Kinds
	// ops overrides the operand kinds (positions 1 and 2) at a pc: a
	// register that holds different kinds at different sites.
	ops   map[int][2]opt.Kinds
	edges uint32
}

func (f *feedback) Site(pc int) opt.Site {
	res, p1, p2 := opt.SiteOperands(f.fn, pc)
	var s opt.Site
	s.Count = 1000
	for i, r := range [3]int{res, p1, p2} {
		if r < 0 {
			continue
		}
		s.Kinds[i] = f.kinds[r]
		if i == 0 {
			if k, ok := f.result[pc]; ok {
				s.Kinds[0] = k
			}
		}
		if i == 1 {
			if e, ok := f.elem[r]; ok {
				s.Elem = e
			}
		}
	}
	if o, ok := f.ops[pc]; ok {
		for i, k := range o {
			if k != 0 {
				s.Kinds[i+1] = k
			}
		}
	}
	return s
}

func (f *feedback) BackEdges(pc int) uint32 {
	w := f.fn.Code[pc]
	op := bytecode.DecodeOp(w)
	if (op.Jumps() || op == bytecode.Jmp) && bytecode.DecodeSBx(w) < 0 {
		return f.edges
	}
	return 0
}

func testConv() opt.Conv {
	return opt.Conv{
		FrameReg: 12, CtxReg: 13,
		Fuel:         exectest.OffFuel,
		Scratch:      exectest.OffScratch,
		ScratchWords: exectest.NScratch,
		WBFlag:       exectest.OffWBFlag,
		Pool:         -1, PoolIdx: -1, PoolLen: -1, PoolOK: -1, PlainRoot: -1,
		Global:   exectest.OffGlobal,
		Realm:    exectest.OffRealm,
		Epoch:    exectest.OffEpoch,
		ICTable:  exectest.OffICTable,
		ICBase:   exectest.OffICBase,
		Env:      exectest.OffEnv,
		This:     opt.ThisConv{Supported: true, Rec: exectest.OffRec, RecThis: exectest.OffRecThis},
		Exit:     opt.ExitCtx,
		ExitPC:   exectest.OffExit,
		ExitStub: exectest.OffStub,
	}
}

func testOptions() opt.Options {
	o := opt.DefaultOptions(hostTarget())
	o.Conv = testConv()
	o.MinBackEdges = 1
	return o
}

const (
	tagObject     = 2
	bitsUndefined = 0x7FFA<<48 | 2
	bitsNull      = 0x7FFA<<48 | 3
	bitsTrue      = 0x7FFA<<48 | 1
	bitsFalse     = 0x7FFA << 48
	bitsHole      = 0x7FFA<<48 | 4
)

func num(f float64) exectest.Value {
	if f != f {
		return exectest.Value{Bits: 0x7FF8000000000001}
	}
	return exectest.Value{Bits: math.Float64bits(f)}
}

func objVal(o *exectest.Object) exectest.Value {
	return exectest.Value{Ptr: unsafe.Pointer(o), Bits: tagObject}
}

// newArray makes a dense array of n numbers.
func newArray(vals []float64) *exectest.ArrayObject {
	a := &exectest.ArrayObject{}
	a.Obj.Class = 1 // ClassArray
	a.Obj.Flags = 1 // extensible
	a.Obj.Bits = 1 << 1
	a.Obj.Aux = uint32(len(vals))
	el := make([]exectest.Value, len(vals), len(vals)+8)
	for i, v := range vals {
		el[i] = num(v)
	}
	a.P = &el[0]
	a.N = uint32(len(vals))
	a.C = uint32(cap(el))
	return a
}

func elems(a *exectest.ArrayObject) []exectest.Value {
	return unsafe.Slice(a.P, int(a.N))
}

// region compiles the hottest region of fn with fb and maps it.
func region(t *testing.T, fn *bytecode.Function, fb opt.Feedback, o opt.Options) (*opt.Region, *exectest.Code) {
	t.Helper()
	r, err := opt.Compile(fn, fb, nil, o)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	c, err := exectest.Exec(r.Code)
	if err != nil {
		t.Skip(err)
	}
	return r, c
}

// run enters the region and returns the exit word's fields.
func run(s *exectest.Session, r *opt.Region, c *exectest.Code) (pc int, entry bool, reason opt.Reason, index int) {
	w := s.Run(c.Base() + uintptr(r.EntryOffset))
	return int(uint32(w)), w&opt.ExitFlagEntry != 0, opt.Reason(w >> opt.ExitReasonShift & 0xff), int(w >> opt.ExitIndexShift)
}

// dump writes the region's code and IR under $MOEJS_JIT_OPT_DUMP.
func dump(t *testing.T, name string, r *opt.Region) {
	dir := os.Getenv("MOEJS_JIT_OPT_DUMP")
	if dir == "" {
		return
	}
	os.WriteFile(filepath.Join(dir, name+".bin"), r.Code, 0o644)
	os.WriteFile(filepath.Join(dir, name+".ir"), []byte(r.IR), 0o644)
}

func frameDump(s *exectest.Session, n int) string {
	var sb strings.Builder
	for i := 0; i < n; i++ {
		v := s.Frames[i]
		if v.Ptr != nil {
			fmt.Fprintf(&sb, " r%d=ptr:%x", i, v.Bits)
		} else {
			fmt.Fprintf(&sb, " r%d=%v", i, math.Float64frombits(v.Bits))
		}
	}
	return sb.String()
}

const am3Src = `
function am3(x, w, i, xv, j, c, n) {
  var xl = xv & 0x3fff, xh = xv >> 14;
  while (--n >= 0) {
    var l = x[i] & 0x3fff;
    var h = x[i++] >> 14;
    var m = xh * l + h * xl;
    l = xl * l + ((m & 0x3fff) << 14) + w[j] + c;
    c = (l >> 28) + (m >> 14) + xh * h;
    w[j++] = l & 0xfffffff;
  }
  return c;
}`

// am3Go is the reference.
func am3Go(x, w []float64, i int, xv int32, j int, c int32, n int) int32 {
	xl, xh := xv&0x3fff, xv>>14
	for {
		n--
		if n < 0 {
			break
		}
		l := int32(x[i]) & 0x3fff
		h := int32(x[i]) >> 14
		i++
		m := xh*l + h*xl
		l = xl*l + ((m & 0x3fff) << 14) + int32(w[j]) + c
		c = (l >> 28) + (m >> 14) + xh*h
		w[j] = float64(l & 0xfffffff)
		j++
	}
	return c
}

func TestAm3(t *testing.T) {
	skipNoExec(t)
	fn := compileJS(t, am3Src, "am3")
	t.Log(bytecode.Disassemble(fn))
	// Registers (from the disassembly): r0 x, r1 w, r2 i, r3 xv, r4 j,
	// r5 c, r6 n, r7.. temps. Every number is an int32.
	kinds := map[int]opt.Kinds{}
	for r := 2; r < int(fn.NumRegs); r++ {
		kinds[r] = opt.KInt32
	}
	kinds[0] = opt.KArray
	kinds[1] = opt.KArray
	fb := &feedback{fn: fn, kinds: kinds, edges: 100000}
	o := testOptions()
	o.Dump = true
	r, c := region(t, fn, fb, o)
	defer c.Free()
	dump(t, "am3", r)
	t.Logf("region: entry pc %d, %d bytes, %d exits, stats %+v, code at %#x", r.EntryPC, len(r.Code), len(r.Exits), r.Stats, c.Base())
	t.Log(r.IR)

	N := 4096
	xs := make([]float64, N)
	ws := make([]float64, 2*N)
	for i := range xs {
		xs[i] = float64((i*7919 + 13) & 0xfffffff)
	}
	for i := range ws {
		ws[i] = float64(i & 0xfff)
	}
	wsRef := append([]float64(nil), ws...)
	want := am3Go(xs, wsRef, 0, 0x1234567, 0, 5, N)

	xa := newArray(xs)
	wa := newArray(ws)
	s := exectest.NewSession()
	s.Frames[0] = objVal(&xa.Obj)
	s.Frames[1] = objVal(&wa.Obj)
	s.Frames[2] = num(0)
	s.Frames[3] = num(0x1234567)
	s.Frames[4] = num(0)
	s.Frames[5] = num(5)
	s.Frames[6] = num(float64(N))
	// The prologue before the loop: xl, xh and the constants are set by
	// the bytecode before the header; run those by hand (the region
	// starts at the loop header). From the disassembly: r7 = xv & 0x3fff,
	// r8 = xv >> 14, r12 = 0, r13 = 0x3fff, r14 = 14, r15 = 28, r16 = K0.
	// Rather than hand-copying, interpret the prologue generically.
	interpPrologue(t, fn, s, r.EntryPC)

	exitPC, exits := runToRet(t, fn, s, r, c)
	gotV := s.Frames[int(bytecode.DecodeA(fn.Code[exitPC]))]
	got := int32(math.Float64frombits(gotV.Bits))
	if gotV.Ptr != nil || got != want {
		t.Fatalf("am3 = %d (ptr %v), want %d", got, gotV.Ptr, want)
	}
	// w was updated in place.
	for i, v := range elems(wa) {
		if v.Ptr != nil || math.Float64frombits(v.Bits) != wsRef[i] {
			t.Fatalf("w[%d] = %v, want %v", i, math.Float64frombits(v.Bits), wsRef[i])
		}
	}
	t.Logf("am3 ok: %d exits", exits)
}

// runToRet enters the region repeatedly (refilling the fuel at entry
// exits) until it leaves at a Ret or RetUndef, whose pc it returns with
// the number of exits taken.
func runToRet(t *testing.T, fn *bytecode.Function, s *exectest.Session, r *opt.Region, c *exectest.Code) (exitPC, exits int) {
	t.Helper()
	for {
		pc, entry, reason, index := run(s, r, c)
		exits++
		if exits > 10 {
			t.Fatalf("too many exits (last pc %d)", pc)
		}
		op := bytecode.DecodeOp(fn.Code[pc])
		switch {
		case op == bytecode.Ret || op == bytecode.RetUndef:
			return pc, exits
		case entry && pc == r.EntryPC:
			// Fuel: refill and re-enter. The baseline would run the
			// entry instruction once first; here the entry instruction
			// re-runs inside the region, which is right only when the
			// entry exit is the fuel check (before the instruction).
			if reason != opt.ExitFuel {
				t.Fatalf("exit %d at the entry pc %d: reason %s; frame:%s", index, pc, reason, frameDump(s, int(fn.NumRegs)))
			}
			s.Ctx.Fuel = 1 << 20
		default:
			t.Fatalf("exit %d at pc %d (%s) reason %s entry %v; frame:%s", index, pc, op, reason, entry, frameDump(s, int(fn.NumRegs)))
		}
	}
}

// interpPrologue runs the instructions from pc 0 until pc == entry on
// the session's frame.
func interpPrologue(t *testing.T, fn *bytecode.Function, s *exectest.Session, entry int) {
	t.Helper()
	interp(t, fn, s, nil, 0, entry)
}

// props maps property names to slots for the interpreter's GetProp and
// SetProp (every model object of a test shares one shape).
type props map[string]int

// interp runs fn's bytecode on the session's frame from pc until pc ==
// stop (or a Ret, whose pc it returns): the loads, number ops, jumps,
// element and property accesses the kernels use, on the exectest model
// objects. It is the reference the regions are checked against after a
// side exit: the exit leaves the frame as the baseline expects it, so
// interpreting from the exit pc must end in the same result.
func interp(t *testing.T, fn *bytecode.Function, s *exectest.Session, pr props, pc, stop int) int {
	t.Helper()
	return interpWithCalls(t, fn, s, pr, pc, stop, nil)
}

// callFunc is the interpreter's Call: the callee object and the
// arguments, the result.
type callFunc func(f *exectest.FuncObject, args []exectest.Value) exectest.Value

// interpWithCalls is interp with Call instructions run by call.
func interpWithCalls(t *testing.T, fn *bytecode.Function, s *exectest.Session, pr props, pc, stop int, call callFunc) int {
	t.Helper()
	regs := s.Frames[:]
	f := func(r int) float64 { return math.Float64frombits(regs[r].Bits) }
	i32 := func(r int) int32 { return int32(int64(f(r))) }
	set := func(r int, v float64) { regs[r] = num(v) }
	obj := func(r int) *exectest.Object {
		if regs[r].Bits != tagObject {
			t.Fatalf("interp: r%d is not an object at pc %d", r, pc)
		}
		return (*exectest.Object)(regs[r].Ptr)
	}
	elem := func(o *exectest.Object, i int) *exectest.Value {
		switch o.Class {
		case 1:
			a := (*exectest.ArrayObject)(unsafe.Pointer(o))
			if i < 0 || i >= int(a.N) {
				t.Fatalf("interp: index %d out of bounds at pc %d", i, pc)
			}
			return &elems(a)[i]
		}
		t.Fatalf("interp: element access on class %d at pc %d", o.Class, pc)
		return nil
	}
	for steps := 0; pc != stop; steps++ {
		if steps > 1<<22 {
			t.Fatalf("interp: no path from pc %d to pc %d", pc, stop)
		}
		w := fn.Code[pc]
		op := bytecode.DecodeOp(w)
		a, b, c := int(bytecode.DecodeA(w)), int(bytecode.DecodeB(w)), int(bytecode.DecodeC(w))
		next := pc + 1 + op.ExtraWords()
		switch op {
		case bytecode.LoadInt:
			set(a, float64(bytecode.DecodeSBx(w)))
		case bytecode.LoadConst:
			set(a, fn.Consts[bytecode.DecodeBx(w)].Num)
		case bytecode.LoadUndef:
			regs[a] = exectest.Value{Bits: bitsUndefined}
		case bytecode.BitAnd:
			set(a, float64(i32(b)&i32(c)))
		case bytecode.BitOr:
			set(a, float64(i32(b)|i32(c)))
		case bytecode.Shr:
			set(a, float64(i32(b)>>uint(i32(c)&31)))
		case bytecode.Shl:
			set(a, float64(i32(b)<<uint(i32(c)&31)))
		case bytecode.Add:
			set(a, f(b)+f(c))
		case bytecode.Sub:
			set(a, f(b)-f(c))
		case bytecode.Mul:
			set(a, f(b)*f(c))
		case bytecode.Div:
			set(a, f(b)/f(c))
		case bytecode.AddImm:
			set(a, f(b)+float64(int8(c)))
		case bytecode.SubImm:
			set(a, f(b)-float64(int8(c)))
		case bytecode.Inc:
			set(a, f(b)+1)
		case bytecode.Dec:
			set(a, f(b)-1)
		case bytecode.PostInc:
			old := f(b)
			set(a, old)
			set(b, old+1)
		case bytecode.Move:
			regs[a] = regs[b]
		case bytecode.Jmp:
			next = bytecode.JumpTarget(pc, w)
		case bytecode.JmpLt, bytecode.JmpLe, bytecode.JmpGt, bytecode.JmpGe, bytecode.JmpNLt, bytecode.JmpNLe, bytecode.JmpNGt, bytecode.JmpNGe,
			bytecode.JmpLtI, bytecode.JmpLeI, bytecode.JmpGtI, bytecode.JmpGeI, bytecode.JmpNLtI, bytecode.JmpNLeI, bytecode.JmpNGtI, bytecode.JmpNGeI:
			x := fn.Code[pc+1]
			var y float64
			k := op - bytecode.JmpLt
			if op >= bytecode.JmpLtI {
				k = op - bytecode.JmpLtI
				y = float64(int32(x))
			} else if x >= bytecode.EnvOperand {
				y = math.Float64frombits(s.Ctx.Env.Slots[uint8(x>>8)].Bits)
			} else {
				y = f(int(uint8(x)))
			}
			var res bool
			switch k & 3 {
			case 0:
				res = f(a) < y
			case 1:
				res = f(a) <= y
			case 2:
				res = f(a) > y
			case 3:
				res = f(a) >= y
			}
			if res == (k < 4) {
				next = bytecode.JumpTarget(pc, w)
			}
		case bytecode.JmpStrictEqK, bytecode.JmpStrictNeK:
			k := fn.Consts[fn.Code[pc+1]]
			var bits uint64 = bitsNull
			if k.Kind == bytecode.ConstUndefined {
				bits = bitsUndefined
			}
			eq := regs[a].Ptr == nil && regs[a].Bits == bits
			if eq == (op == bytecode.JmpStrictEqK) {
				next = bytecode.JumpTarget(pc, w)
			}
		case bytecode.GetElem:
			regs[a] = *elem(obj(b), int(i32(c)))
		case bytecode.GetElemInc:
			set(c, f(c)+1)
			regs[a] = *elem(obj(b), int(i32(c)))
		case bytecode.GetElemRef:
			x := int(uint8(fn.Code[pc+1]))
			regs[c] = regs[x]
			regs[a] = *elem(obj(b), int(i32(x)))
		case bytecode.SetElem:
			*elem(obj(a), int(i32(b))) = regs[c]
		case bytecode.GetLen:
			set(a, float64(obj(b).Aux))
		case bytecode.GetGlobal, bytecode.GetGlobalOrUndef:
			name := fn.Consts[fn.Code[pc+1]&0xFFFF].Str
			regs[a] = s.Ctx.Global.Slots[pr[name]]
		case bytecode.SetGlobal:
			name := fn.Consts[fn.Code[pc+1]&0xFFFF].Str
			s.Ctx.Global.Slots[pr[name]] = regs[a]
		case bytecode.GetProp:
			name := fn.Consts[fn.Code[pc+1]&0xFFFF].Str
			regs[a] = obj(b).Slots[pr[name]]
		case bytecode.SetProp:
			name := fn.Consts[fn.Code[pc+1]&0xFFFF].Str
			obj(a).Slots[pr[name]] = regs[b]
		case bytecode.NewObjectLit:
			// The object of the site's inline cache shape, as the
			// baseline's objectLit makes it when the entry is warm.
			x := fn.Code[pc+1]
			o := &exectest.Object{Shape: s.IC[x>>16].Shape, Flags: 1}
			o.Slots = append([]exectest.Value(nil), regs[b:b+c]...)
			regs[a] = objVal(o)
		case bytecode.Call:
			if call == nil {
				t.Fatalf("interp: a Call at %d", pc)
			}
			f := (*exectest.FuncObject)(unsafe.Pointer(obj(a)))
			args := append([]exectest.Value(nil), regs[a+2:a+2+b]...)
			res := call(f, args)
			// The overlap call's callee writes over the registers from
			// R[A+2] up.
			for i := a + 2; i < int(fn.NumRegs); i++ {
				regs[i] = exectest.Value{Bits: 0x7ff8dead}
			}
			regs[a] = res
		case bytecode.LoadThis:
			regs[a] = s.Rec.This
		case bytecode.CoerceThis:
			// The frame's this as frameOp coerces it: an object stays,
			// undefined and null are the global object.
			switch th := s.Rec.This; {
			case th.Bits == tagObject && th.Ptr != nil:
				regs[a] = th
			case th.Ptr == nil && (th.Bits == bitsUndefined || th.Bits == bitsNull):
				regs[a] = objVal(s.Ctx.Global)
			default:
				t.Fatalf("interp: CoerceThis of %#x at %d", th.Bits, pc)
			}
		case bytecode.Ret, bytecode.RetUndef:
			return pc
		default:
			t.Fatalf("interp: unsupported %s at %d", op, pc)
		}
		pc = next
	}
	return pc
}

// benchKernel times a kernel's region: ns per inner iteration (steps
// per run).
func benchKernel(b *testing.B, k kernel, steps int) {
	skipNoExec(b)
	t := &testing.T{}
	fn := compileJS(t, k.src, k.fn)
	curFn = fn
	r, err := opt.Compile(fn, k.fb(fn), nil, testOptions())
	if err != nil {
		b.Fatal(err)
	}
	c, err := exectest.Exec(r.Code)
	if err != nil {
		b.Skip(err)
	}
	defer c.Free()
	s := exectest.NewSession()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		k.setup(t, s)
		interpPrologue(t, fn, s, r.EntryPC)
		s.Ctx.Fuel = 1 << 20
		b.StartTimer()
		s.Run(c.Base() + uintptr(r.EntryOffset))
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(steps), "ns/iter")
}

func BenchmarkRelax(b *testing.B) { benchKernel(b, relaxKernel(), 4094) }
func BenchmarkK1i(b *testing.B)   { benchKernel(b, k1iKernel(), 65536) }
func BenchmarkSumsq(b *testing.B) { benchKernel(b, sumsqKernel(), 4096) }

// BenchmarkAm3 times the region: ns per inner iteration.
func BenchmarkAm3(b *testing.B) {
	skipNoExec(b)
	t := &testing.T{}
	fn := compileJS(t, am3Src, "am3")
	kinds := map[int]opt.Kinds{}
	for r := 2; r < int(fn.NumRegs); r++ {
		kinds[r] = opt.KInt32
	}
	kinds[0] = opt.KArray
	kinds[1] = opt.KArray
	fb := &feedback{fn: fn, kinds: kinds, edges: 100000}
	r, err := opt.Compile(fn, fb, nil, testOptions())
	if err != nil {
		b.Fatal(err)
	}
	c, err := exectest.Exec(r.Code)
	if err != nil {
		b.Skip(err)
	}
	defer c.Free()
	N := 4096
	xs := make([]float64, N)
	ws := make([]float64, 2*N)
	for i := range xs {
		xs[i] = float64((i*7919 + 13) & 0xfffffff)
	}
	for i := range ws {
		ws[i] = float64(i & 0xfff)
	}
	xa := newArray(xs)
	wa := newArray(ws)
	s := exectest.NewSession()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.Frames[0] = objVal(&xa.Obj)
		s.Frames[1] = objVal(&wa.Obj)
		s.Frames[2] = num(0)
		s.Frames[3] = num(0x1234567)
		s.Frames[4] = num(0)
		s.Frames[5] = num(5)
		s.Frames[6] = num(float64(N))
		interpPrologue(t, fn, s, r.EntryPC)
		s.Ctx.Fuel = 1 << 20
		s.Run(c.Base() + uintptr(r.EntryOffset))
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(N), "ns/iter")
}

const relaxSrc = `
function relax(x, x0, a, c, n) {
  for (var i = 1; i < n - 1; i++) {
    x[i] = (x0[i] + a * (x[i - 1] + x[i + 1])) / c;
  }
}`

const k1iSrc = `
function driveI(head, n) { var t = head, k = 0; while (k < n) { t.count = t.count + 1; t = t.next; if (t === null) t = head; k = k + 1; } return k; }`

const taSrc = `
function sumsq(a, b, n) {
  var s = 0;
  for (var i = 0; i < n; i++) { var v = a[i]; b[i] = v * v; s = s + v; }
  return s;
}`

// kernel is an execution test case: a function, its feedback, the frame
// at entry and the check after the loop.
type kernel struct {
	name  string
	src   string
	fn    string
	fb    func(fn *bytecode.Function) *feedback
	props props
	// setup fills the frame and returns the check of the final state
	// (after the region left at the Ret) given the session.
	setup func(t *testing.T, s *exectest.Session) func(t *testing.T, s *exectest.Session, retPC int)
}

// runKernel compiles the kernel's hottest region, runs it to the Ret and
// checks the result; with forced it does so once per guard with that
// guard forced to exit, interpreting from the exit pc on.
func runKernel(t *testing.T, k kernel, forced bool) {
	skipNoExec(t)
	fn := compileJS(t, k.src, k.fn)
	curFn = fn
	fb := k.fb(fn)
	o := testOptions()
	o.Dump = true
	r, c := region(t, fn, fb, o)
	defer c.Free()
	dump(t, k.name, r)
	t.Logf("region: entry pc %d, %d bytes, %d exits, stats %+v", r.EntryPC, len(r.Code), len(r.Exits), r.Stats)
	if !forced {
		t.Log(r.IR)
		s := exectest.NewSession()
		check := k.setup(t, s)
		interpPrologue(t, fn, s, r.EntryPC)
		retPC, exits := runToRet(t, fn, s, r, c)
		check(t, s, retPC)
		t.Logf("%s ok: %d exits", k.name, exits)
		return
	}
	for g := 0; g < r.Stats.GuardSites; g++ {
		o.ForceExitAt = g
		rg, cg := region(t, fn, fb, o)
		s := exectest.NewSession()
		check := k.setup(t, s)
		interpPrologue(t, fn, s, rg.EntryPC)
		pc, entry, reason, index := run(s, rg, cg)
		ex := rg.Exits[index]
		if ex.PC != pc || ex.Entry != entry || ex.Reason != reason {
			t.Fatalf("guard %d: exit %d is %+v, got pc %d entry %v reason %s", g, index, ex, pc, entry, reason)
		}
		// The baseline resumes at pc: interpret from there to the Ret.
		retPC := interp(t, fn, s, k.props, pc, -1)
		check(t, s, retPC)
		cg.Free()
	}
	t.Logf("%s ok: %d forced exits", k.name, r.Stats.GuardSites)
}

func am3Kernel() kernel {
	return kernel{
		name: "am3", src: am3Src, fn: "am3",
		fb: func(fn *bytecode.Function) *feedback {
			kinds := map[int]opt.Kinds{}
			for r := 2; r < int(fn.NumRegs); r++ {
				kinds[r] = opt.KInt32
			}
			kinds[0] = opt.KArray
			kinds[1] = opt.KArray
			return &feedback{fn: fn, kinds: kinds, edges: 100000}
		},
		setup: func(t *testing.T, s *exectest.Session) func(*testing.T, *exectest.Session, int) {
			N := 4096
			xs := make([]float64, N)
			ws := make([]float64, 2*N)
			for i := range xs {
				xs[i] = float64((i*7919 + 13) & 0xfffffff)
			}
			for i := range ws {
				ws[i] = float64(i & 0xfff)
			}
			wsRef := append([]float64(nil), ws...)
			want := am3Go(xs, wsRef, 0, 0x1234567, 0, 5, N)
			xa := newArray(xs)
			wa := newArray(ws)
			s.Frames[0] = objVal(&xa.Obj)
			s.Frames[1] = objVal(&wa.Obj)
			s.Frames[2] = num(0)
			s.Frames[3] = num(0x1234567)
			s.Frames[4] = num(0)
			s.Frames[5] = num(5)
			s.Frames[6] = num(float64(N))
			return func(t *testing.T, s *exectest.Session, retPC int) {
				gotV := s.Frames[int(bytecode.DecodeA(curFunc(t).Code[retPC]))]
				got := int32(math.Float64frombits(gotV.Bits))
				if gotV.Ptr != nil || got != want {
					t.Fatalf("am3 = %d (ptr %v), want %d", got, gotV.Ptr, want)
				}
				for i, v := range elems(wa) {
					if v.Ptr != nil || math.Float64frombits(v.Bits) != wsRef[i] {
						t.Fatalf("w[%d] = %v, want %v", i, math.Float64frombits(v.Bits), wsRef[i])
					}
				}
			}
		},
	}
}

// curFn is the function under test of the current kernel (set by
// runKernel for the checks that read the Ret's register).
var curFn *bytecode.Function

func curFunc(t *testing.T) *bytecode.Function {
	if curFn == nil {
		t.Fatal("no current function")
	}
	return curFn
}

func TestAm3ForcedExits(t *testing.T) { runKernel(t, am3Kernel(), true) }

// relax: a double stencil over two arrays.
func relaxGo(x, x0 []float64, a, c float64, n int) {
	for i := 1; i < n-1; i++ {
		x[i] = (x0[i] + float64(a*(x[i-1]+x[i+1]))) / c
	}
}

func relaxKernel() kernel {
	return kernel{
		name: "relax", src: relaxSrc, fn: "relax",
		fb: func(fn *bytecode.Function) *feedback {
			// r0 x, r1 x0, r2 a, r3 c, r4 n, r5 i; r6.. temps (from the
			// disassembly: 2 GetElem r8, 3 SubImm r12, 4 GetElem r11,
			// 5 AddImm r13, 6 GetElem r12, 7 Add, 8 Mul, 9 Add, 10 Div,
			// 11 SetElem, 12 Inc, 13 SubImm r7).
			kinds := map[int]opt.Kinds{0: opt.KArray, 1: opt.KArray, 2: opt.KDouble, 3: opt.KDouble, 4: opt.KInt32, 5: opt.KInt32}
			result := map[int]opt.Kinds{2: opt.KDouble, 3: opt.KInt32, 4: opt.KDouble, 5: opt.KInt32, 6: opt.KDouble, 7: opt.KDouble, 8: opt.KDouble, 9: opt.KDouble, 10: opt.KDouble, 12: opt.KInt32, 13: opt.KInt32}
			return &feedback{fn: fn, kinds: kinds, result: result, edges: 100000}
		},
		setup: func(t *testing.T, s *exectest.Session) func(*testing.T, *exectest.Session, int) {
			N := 4096
			xs := make([]float64, N)
			x0s := make([]float64, N)
			for i := range xs {
				xs[i] = 0.5 + float64(i%7)
				x0s[i] = 1.25 + float64(i%5)
			}
			ref := append([]float64(nil), xs...)
			relaxGo(ref, x0s, 0.25, 1.5, N)
			xa := newArray(xs)
			x0a := newArray(x0s)
			s.Frames[0] = objVal(&xa.Obj)
			s.Frames[1] = objVal(&x0a.Obj)
			s.Frames[2] = num(0.25)
			s.Frames[3] = num(1.5)
			s.Frames[4] = num(float64(N))
			return func(t *testing.T, s *exectest.Session, retPC int) {
				for i, v := range elems(xa) {
					if v.Ptr != nil || math.Float64bits(ref[i]) != v.Bits {
						t.Fatalf("x[%d] = %v, want %v", i, math.Float64frombits(v.Bits), ref[i])
					}
				}
			}
		},
	}
}

func TestRelax(t *testing.T)            { runKernel(t, relaxKernel(), false) }
func TestRelaxForcedExits(t *testing.T) { runKernel(t, relaxKernel(), true) }

// k1i: a list walk through inline caches (count += 1 on each node).
func k1iKernel() kernel {
	pr := props{"id": 0, "count": 1, "next": 2}
	return kernel{
		name: "k1i", src: k1iSrc, fn: "driveI", props: pr,
		fb: func(fn *bytecode.Function) *feedback {
			// r0 head, r1 n, r2 t, r3 k, r4, r5 temps: 3 GetProp r5 r2
			// count ic0, 5 AddImm r4 r5 1, 6 SetProp r2 r4 count ic1,
			// 8 GetProp r2 r2 next ic2, 10 JmpStrictNeK r2 null, 12 Move
			// r2 r0, 13 AddImm r3 r3 1, 14 JmpLt r3 -> 3 r1.
			kinds := map[int]opt.Kinds{0: opt.KObject, 1: opt.KInt32, 2: opt.KObject | opt.KNull, 3: opt.KInt32, 4: opt.KInt32, 5: opt.KInt32}
			result := map[int]opt.Kinds{3: opt.KInt32, 5: opt.KInt32, 8: opt.KObject | opt.KNull, 13: opt.KInt32}
			ops := map[int][2]opt.Kinds{3: {opt.KObject, 0}, 6: {opt.KObject, 0}, 8: {opt.KObject, 0}, 10: {opt.KObject | opt.KNull, 0}}
			return &feedback{fn: fn, kinds: kinds, result: result, ops: ops, edges: 100000}
		},
		setup: func(t *testing.T, s *exectest.Session) func(*testing.T, *exectest.Session, int) {
			shape := &exectest.Shape{}
			const M = 64
			nodes := make([]exectest.Object, M)
			for i := range nodes {
				nodes[i].Shape = shape
				nodes[i].Flags = 1
				next := exectest.Value{Bits: bitsNull}
				if i+1 < M {
					next = objVal(&nodes[i+1])
				}
				nodes[i].Slots = []exectest.Value{num(float64(i)), num(0), next}
			}
			s.SetIC([]exectest.ICEntry{
				{Shape: shape, Epoch: 1, Loc: 1}, // count
				{Shape: shape, Epoch: 1, Loc: 1}, // count (store)
				{Shape: shape, Epoch: 1, Loc: 2}, // next
			})
			const N = 65536
			s.Frames[0] = objVal(&nodes[0])
			s.Frames[1] = num(N)
			return func(t *testing.T, s *exectest.Session, retPC int) {
				gotV := s.Frames[int(bytecode.DecodeA(curFunc(t).Code[retPC]))]
				if gotV.Ptr != nil || math.Float64frombits(gotV.Bits) != N {
					t.Fatalf("driveI = %v, want %d", math.Float64frombits(gotV.Bits), N)
				}
				for i := range nodes {
					cnt := nodes[i].Slots[1]
					if cnt.Ptr != nil || math.Float64frombits(cnt.Bits) != N/M {
						t.Fatalf("node %d count = %v, want %d", i, math.Float64frombits(cnt.Bits), N/M)
					}
				}
			}
		},
	}
}

func TestK1i(t *testing.T)            { runKernel(t, k1iKernel(), false) }
func TestK1iForcedExits(t *testing.T) { runKernel(t, k1iKernel(), true) }

// newTypedArray makes a typed array of kind over a fresh buffer of n
// elements.
func newTypedArray(kind uint8, n int) *exectest.TypedArrayObject {
	size := 1 << [...]uint8{0, 0, 0, 1, 1, 2, 2, 1, 2, 3, 3, 3}[kind]
	ta := &exectest.TypedArrayObject{}
	ta.Obj.Class = 29 // ClassTypedArray
	ta.Obj.Flags = 1
	ta.Data = &exectest.ArrayBuffer{Data: make([]byte, n*size), Max: -1}
	ta.Length = n * size
	ta.Kind = kind
	return ta
}

func sumsqKernel() kernel {
	return kernel{
		name: "sumsq", src: taSrc, fn: "sumsq",
		fb: func(fn *bytecode.Function) *feedback {
			// r0 a (Int32Array), r1 b (Float64Array), r2 n, r3 s, r4 i,
			// r5 v, r6: 3 GetElem r5 r0 r4, 4 Mul r6 r5 r5, 5 SetElem r1
			// r4 r6, 6 Add r3 r3 r5, 7 Inc r4 r4, 8 JmpLt r4 -> 3 r2.
			kinds := map[int]opt.Kinds{0: opt.KTypedArray, 1: opt.KTypedArray, 2: opt.KInt32, 3: opt.KInt32, 4: opt.KInt32, 5: opt.KInt32, 6: opt.KInt32}
			result := map[int]opt.Kinds{3: opt.KInt32, 4: opt.KInt32, 6: opt.KInt32, 7: opt.KInt32}
			elem := map[int]uint8{0: opt.ElemInt32, 1: opt.ElemFloat64}
			return &feedback{fn: fn, kinds: kinds, result: result, elem: elem, edges: 100000}
		},
		setup: func(t *testing.T, s *exectest.Session) func(*testing.T, *exectest.Session, int) {
			const N = 4096
			a := newTypedArray(opt.ElemInt32, N)
			b := newTypedArray(opt.ElemFloat64, N)
			as := unsafe.Slice((*int32)(unsafe.Pointer(&a.Data.Data[0])), N)
			bs := unsafe.Slice((*float64)(unsafe.Pointer(&b.Data.Data[0])), N)
			var want int32
			for i := range as {
				as[i] = int32(i%1000) - 500
				want += as[i]
			}
			s.Frames[0] = objVal(&a.Obj)
			s.Frames[1] = objVal(&b.Obj)
			s.Frames[2] = num(N)
			return func(t *testing.T, s *exectest.Session, retPC int) {
				gotV := s.Frames[int(bytecode.DecodeA(curFunc(t).Code[retPC]))]
				if gotV.Ptr != nil || math.Float64frombits(gotV.Bits) != float64(want) {
					t.Fatalf("sumsq = %v, want %d", math.Float64frombits(gotV.Bits), want)
				}
				for i, v := range as {
					if bs[i] != float64(v)*float64(v) {
						t.Fatalf("b[%d] = %v, want %v", i, bs[i], float64(v)*float64(v))
					}
				}
			}
		},
	}
}

func TestSumsq(t *testing.T) { runKernel(t, sumsqKernel(), false) }

// A widened header accepts a double counter. Even if the increment
// saw only int32 results, crossing the int32 boundary needs no exit.
func TestWidenedCounter(t *testing.T) {
	fn := compileJS(t, `function f(n, i) { for (; i < n; i++) {} return i; }`, "f")
	fb := &feedback{fn: fn, kinds: map[int]opt.Kinds{0: opt.KDouble, 1: opt.KDouble},
		result: map[int]opt.Kinds{}, edges: 100000}
	for pc := 0; pc < len(fn.Code); pc += 1 + bytecode.DecodeOp(fn.Code[pc]).ExtraWords() {
		if bytecode.DecodeOp(fn.Code[pc]) == bytecode.Inc {
			fb.result[pc] = opt.KInt32
		}
	}
	if len(fb.result) != 1 {
		t.Fatal("expected one increment")
	}
	r, c := region(t, fn, fb, testOptions())
	defer c.Free()
	s := exectest.NewSession()
	s.Frames[0], s.Frames[1] = num(2147483649.25), num(2147483647)
	interpPrologue(t, fn, s, r.EntryPC)
	s.Ctx.Fuel = 0 // force a write-back and reload across the boundary
	pc, _ := runToRet(t, fn, s, r, c)
	if got := s.Frames[bytecode.DecodeA(fn.Code[pc])]; got != num(2147483650) {
		t.Fatalf("counter = %v", got)
	}
}

// globals: a loop that reads a global number and a global array and
// writes a global, as Crypto's and DeltaBlue's loops do.
const globSrc = `
var K = 3, A = [], OUT = 0;
function glob(n) {
  var s = 0;
  for (var i = 0; i < n; i++) { s = s + A[i] * K; OUT = s; }
  return s;
}`

func globKernel() kernel {
	pr := props{"K": 0, "A": 1, "OUT": 2}
	return kernel{
		name: "glob", src: globSrc, fn: "glob", props: pr,
		fb: func(fn *bytecode.Function) *feedback {
			// r0 n, r1 s, r2 i, temps: number; the GetGlobal of A an array.
			// The register a GetGlobal loads into holds the array at
			// one site and the number at the other: the sites say which.
			kinds := map[int]opt.Kinds{}
			for r := 0; r < int(fn.NumRegs); r++ {
				kinds[r] = opt.KInt32
			}
			result := map[int]opt.Kinds{}
			ops := map[int][2]opt.Kinds{}
			arr := -1
			for pc := 0; pc < len(fn.Code); pc += 1 + bytecode.DecodeOp(fn.Code[pc]).ExtraWords() {
				switch op := bytecode.DecodeOp(fn.Code[pc]); {
				case op == bytecode.GetGlobal && fn.Consts[fn.Code[pc+1]&0xFFFF].Str == "A":
					result[pc] = opt.KArray
					arr = int(bytecode.DecodeA(fn.Code[pc]))
					kinds[arr] = opt.KArray | opt.KInt32
				case op == bytecode.GetGlobal:
					result[pc] = opt.KInt32
				case op == bytecode.GetElem:
					ops[pc] = [2]opt.Kinds{opt.KArray, opt.KInt32}
				case op == bytecode.Mul:
					ops[pc] = [2]opt.Kinds{opt.KInt32, opt.KInt32}
				}
			}
			return &feedback{fn: fn, kinds: kinds, result: result, ops: ops, edges: 100000}
		},
		setup: func(t *testing.T, s *exectest.Session) func(*testing.T, *exectest.Session, int) {
			const N = 1000
			xs := make([]float64, N)
			var want int32
			for i := range xs {
				xs[i] = float64(i % 13)
				want += int32(i%13) * 3
			}
			shape := &exectest.Shape{}
			g := &exectest.Object{Shape: shape, Flags: 1, Slots: []exectest.Value{num(3), objVal(&newArray(xs).Obj), num(0)}}
			s.Ctx.Global = g
			// The function's inline caches, in the order its instructions
			// name them: every global access hits the global's shape.
			fn := curFn
			ics := make([]exectest.ICEntry, fn.ICCount)
			for pc := 0; pc < len(fn.Code); pc += 1 + bytecode.DecodeOp(fn.Code[pc]).ExtraWords() {
				switch bytecode.DecodeOp(fn.Code[pc]) {
				case bytecode.GetGlobal, bytecode.SetGlobal:
					x := fn.Code[pc+1]
					ics[x>>16] = exectest.ICEntry{Shape: shape, Epoch: 1, Loc: uint32(pr[fn.Consts[x&0xFFFF].Str])}
				}
			}
			s.SetIC(ics)
			s.Frames[0] = num(N)
			return func(t *testing.T, s *exectest.Session, retPC int) {
				gotV := s.Frames[int(bytecode.DecodeA(curFunc(t).Code[retPC]))]
				if gotV.Ptr != nil || math.Float64frombits(gotV.Bits) != float64(want) {
					t.Fatalf("glob = %v, want %d", math.Float64frombits(gotV.Bits), want)
				}
				if out := g.Slots[2]; math.Float64frombits(out.Bits) != float64(want) {
					t.Fatalf("OUT = %v, want %d", math.Float64frombits(out.Bits), want)
				}
			}
		},
	}
}

func TestGlobals(t *testing.T)            { runKernel(t, globKernel(), false) }
func TestGlobalsForcedExits(t *testing.T) { runKernel(t, globKernel(), true) }

// TestDis prints the kernels' bytecode (MOEJS_JIT_OPT_DIS=1), to write
// their feedback tables from.
func TestDis(t *testing.T) {
	if os.Getenv("MOEJS_JIT_OPT_DIS") == "" {
		t.Skip("set MOEJS_JIT_OPT_DIS=1")
	}
	for _, k := range []struct{ src, name string }{{relaxSrc, "relax"}, {k1iSrc, "driveI"}, {taSrc, "sumsq"}} {
		fn := compileJS(t, k.src, k.name)
		t.Log(bytecode.Disassemble(fn))
	}
}
