package opt_test

import (
	"math"
	"testing"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/opt"
	"github.com/MoeForge/moejs/internal/jit/opt/exectest"
)

// The allocation-site tests run a loop that makes an object literal per
// iteration and stores it into an array, with the objects taken from the
// pool, and check every object's shape and slots; then with the pool
// empty, with the pool not allowed (a realm with a memory limit), with
// the barrier on and with the site's inline cache cold, each of which
// must exit at the NewObjectLit before any effect.

const litSrc = `
function mk(out, n, z) {
  for (var i = 0; i < n; i++) {
    var p = {x: i, y: i * 0.5, z: z};
    out[i] = p;
  }
  return n;
}`

type litFB struct{ fn *bytecode.Function }

func (f *litFB) Site(pc int) opt.Site {
	var s opt.Site
	s.Count = 1000
	op := bytecode.DecodeOp(f.fn.Code[pc])
	res, p1, p2 := opt.SiteOperands(f.fn, pc)
	k := func(r int) opt.Kinds {
		switch r {
		case -1:
			return 0
		case 0:
			return opt.KArray
		case 2, 4:
			return opt.KObject
		case 5, 7:
			return opt.KDouble
		}
		return opt.KInt32
	}
	s.Kinds = [3]opt.Kinds{k(res), k(p1), k(p2)}
	switch op {
	case bytecode.Mul:
		s.Kinds[0] = opt.KDouble
	case bytecode.NewObjectLit:
		s.Kinds[0] = opt.KObject
	case bytecode.SetElem:
		s.Kinds = [3]opt.Kinds{opt.KObject, opt.KArray, opt.KInt32}
	}
	return s
}

func (f *litFB) BackEdges(pc int) uint32 {
	w := f.fn.Code[pc]
	if op := bytecode.DecodeOp(w); (op.Jumps() || op == bytecode.Jmp) && bytecode.DecodeSBx(w) < 0 {
		return 100000
	}
	return 0
}

func allocOptions() opt.Options {
	o := testOptions()
	o.Conv.Pool, o.Conv.PoolIdx, o.Conv.PoolLen = exectest.OffPool, exectest.OffPoolIdx, exectest.OffPoolLen
	o.Conv.PoolSlots = 4
	o.Conv.PoolOK = exectest.OffPoolOK
	o.Conv.PlainRoot = exectest.OffPlain
	return o
}

// The write barrier flags TestAllocSite's regions read (Ctx.WBFlag), in
// package variables: their addresses do not move, as a local's would when
// the goroutine stack grows. wbOff keeps every case but the barrier's
// from exiting there when a collection marks while the region runs (the
// session's default flag is the runtime's own); wbOn forces the barrier.
var wbOff, wbOn byte = 0, 1

func TestAllocSite(t *testing.T) {
	skipNoExec(t)
	fn := compileJS(t, litSrc, "mk")
	t.Log(bytecode.Disassemble(fn))
	o := allocOptions()
	o.Dump = true
	r, c := region(t, fn, &litFB{fn}, o)
	defer c.Free()
	dump(t, "alloc", r)
	t.Log(r.IR)
	t.Logf("stats %+v", r.Stats)
	if r.Stats.AllocSites != 1 {
		t.Fatalf("alloc sites %d, want 1", r.Stats.AllocSites)
	}
	litPC := -1
	for pc := 0; pc < len(fn.Code); pc += 1 + bytecode.DecodeOp(fn.Code[pc]).ExtraWords() {
		if bytecode.DecodeOp(fn.Code[pc]) == bytecode.NewObjectLit {
			litPC = pc
		}
	}
	ic := int(fn.Code[litPC+1] >> 16)
	shape := &exectest.Shape{Count: 3}
	z := &exectest.Object{Flags: 1}
	const N = 500
	type setupOpts struct {
		pool      int
		noPool    bool
		coldIC    bool
		wrongSize bool
	}
	setup := func(so setupOpts) (*exectest.Session, *exectest.ArrayObject) {
		s := exectest.NewSession()
		s.Ctx.WBFlag = uintptr(unsafe.Pointer(&wbOff))
		ics := make([]exectest.ICEntry, ic+1)
		switch {
		case so.coldIC:
		case so.wrongSize:
			ics[ic].Shape = &exectest.Shape{Count: 2}
		default:
			ics[ic].Shape = shape
		}
		s.SetIC(ics)
		s.SetPool(exectest.PoolObjects(so.pool, 4))
		if so.noPool {
			s.Ctx.PoolOK = 0
		}
		out := newArray(make([]float64, N))
		s.Frames[0] = objVal(&out.Obj)
		s.Frames[1] = num(N)
		s.Frames[2] = objVal(z)
		interpPrologue(t, fn, s, r.EntryPC)
		return s, out
	}
	checkObjs := func(out *exectest.ArrayObject, upto int) {
		t.Helper()
		for i, v := range elems(out)[:upto] {
			if v.Bits != tagObject || v.Ptr == nil {
				t.Fatalf("out[%d] is not an object", i)
			}
			p := (*exectest.Object)(v.Ptr)
			if p.Shape != shape || p.Class != 0 || p.Flags != 1 || len(p.Slots) != 3 {
				t.Fatalf("out[%d]: shape %p class %d flags %d slots %d", i, p.Shape, p.Class, p.Flags, len(p.Slots))
			}
			if p.Slots[0].Ptr != nil || math.Float64frombits(p.Slots[0].Bits) != float64(i) ||
				p.Slots[1].Ptr != nil || math.Float64frombits(p.Slots[1].Bits) != float64(i)*0.5 ||
				p.Slots[2].Ptr != unsafe.Pointer(z) || p.Slots[2].Bits != tagObject {
				t.Fatalf("out[%d] slots %v", i, p.Slots)
			}
		}
	}

	// From the pool, all of it.
	s, out := setup(setupOpts{pool: N + 10})
	pc, _, reason, _ := run(s, r, c)
	if reason != opt.ExitEnd {
		t.Fatalf("exit at pc %d reason %s", pc, reason)
	}
	checkObjs(out, N)
	if s.Ctx.PoolIdx != N {
		t.Fatalf("pool index %d, want %d", s.Ctx.PoolIdx, N)
	}

	// Exits before any effect at the literal.
	for _, tc := range []struct {
		name   string
		so     setupOpts
		reason opt.Reason
	}{
		{"pool empty after 7", setupOpts{pool: 7}, opt.ExitPool},
		{"memory limit", setupOpts{pool: N, noPool: true}, opt.ExitPool},
		{"cold inline cache", setupOpts{pool: N, coldIC: true}, opt.ExitShape},
		{"another shape size", setupOpts{pool: N, wrongSize: true}, opt.ExitShape},
	} {
		s, out := setup(tc.so)
		pc, _, reason, _ := run(s, r, c)
		if pc != litPC || reason != tc.reason {
			t.Fatalf("%s: exit at pc %d reason %s, want pc %d %s", tc.name, pc, reason, litPC, tc.reason)
		}
		done := int(math.Float64frombits(s.Frames[int(bytecode.DecodeA(fn.Code[litPC]))+0].Bits))
		_ = done
		i := int(math.Float64frombits(s.Frames[3].Bits))
		n := 0
		if tc.so.pool == 7 {
			n = 7
		}
		if i != n || int(s.Ctx.PoolIdx) != n {
			t.Fatalf("%s: left at i = %d with %d pool objects taken, want %d", tc.name, i, s.Ctx.PoolIdx, n)
		}
		checkObjs(out, n)
	}

	// The barrier: while it is on (forced here by pointing the flag at a
	// set byte), the literal exits.
	s, _ = setup(setupOpts{pool: N})
	s.Ctx.WBFlag = uintptr(unsafe.Pointer(&wbOn))
	pc, _, reason, _ = run(s, r, c)
	if pc != litPC || reason != opt.ExitBarrier || s.Ctx.PoolIdx != 0 {
		t.Fatalf("barrier: exit at pc %d reason %s, pool %d", pc, reason, s.Ctx.PoolIdx)
	}
}

// TestAllocSiteForcedExits forces each guard of the literal loop in turn
// and finishes the loop in the interpreter.
func TestAllocSiteForcedExits(t *testing.T) {
	skipNoExec(t)
	fn := compileJS(t, litSrc, "mk")
	o := allocOptions()
	r0, c0 := region(t, fn, &litFB{fn}, o)
	c0.Free()
	litPC := 0
	for pc := 0; pc < len(fn.Code); pc += 1 + bytecode.DecodeOp(fn.Code[pc]).ExtraWords() {
		if bytecode.DecodeOp(fn.Code[pc]) == bytecode.NewObjectLit {
			litPC = pc
		}
	}
	ic := int(fn.Code[litPC+1] >> 16)
	shape := &exectest.Shape{Count: 3}
	z := &exectest.Object{Flags: 1}
	const N = 64
	for g := 0; g < r0.Stats.GuardSites; g++ {
		o.ForceExitAt = g
		r, c := region(t, fn, &litFB{fn}, o)
		s := exectest.NewSession()
		ics := make([]exectest.ICEntry, ic+1)
		ics[ic].Shape = shape
		s.SetIC(ics)
		s.SetPool(exectest.PoolObjects(N, 4))
		out := newArray(make([]float64, N))
		s.Frames[0] = objVal(&out.Obj)
		s.Frames[1] = num(N)
		s.Frames[2] = objVal(z)
		interpPrologue(t, fn, s, r.EntryPC)
		pc, entry, reason, index := run(s, r, c)
		ex := r.Exits[index]
		if ex.PC != pc || ex.Entry != entry || ex.Reason != reason {
			t.Fatalf("guard %d: exit %d is %+v, got pc %d entry %v reason %s", g, index, ex, pc, entry, reason)
		}
		retPC := interp(t, fn, s, nil, pc, -1)
		if got := s.Frames[int(bytecode.DecodeA(fn.Code[retPC]))]; math.Float64frombits(got.Bits) != N {
			t.Fatalf("guard %d: mk = %v", g, math.Float64frombits(got.Bits))
		}
		for i, v := range elems(out) {
			p := (*exectest.Object)(v.Ptr)
			if v.Bits != tagObject || p == nil || p.Shape != shape || len(p.Slots) != 3 ||
				math.Float64frombits(p.Slots[0].Bits) != float64(i) || math.Float64frombits(p.Slots[1].Bits) != float64(i)*0.5 ||
				p.Slots[2].Ptr != unsafe.Pointer(z) {
				t.Fatalf("guard %d (exit pc %d %s): out[%d] wrong", g, pc, reason, i)
			}
		}
		c.Free()
	}
	t.Logf("%d forced exits ok", r0.Stats.GuardSites)
}

// BenchmarkAllocSite times the literal loop with a pool: ns per object.
func BenchmarkAllocSite(b *testing.B) {
	skipNoExec(b)
	t := &testing.T{}
	fn := compileJS(t, litSrc, "mk")
	r, err := opt.Compile(fn, &litFB{fn}, nil, allocOptions())
	if err != nil {
		b.Fatal(err)
	}
	c, err := exectest.Exec(r.Code)
	if err != nil {
		b.Skip(err)
	}
	defer c.Free()
	litPC := 0
	for pc := 0; pc < len(fn.Code); pc += 1 + bytecode.DecodeOp(fn.Code[pc]).ExtraWords() {
		if bytecode.DecodeOp(fn.Code[pc]) == bytecode.NewObjectLit {
			litPC = pc
		}
	}
	ic := int(fn.Code[litPC+1] >> 16)
	shape := &exectest.Shape{Count: 3}
	const N = 1024
	out := newArray(make([]float64, N))
	pool := exectest.PoolObjects(N, 4)
	s := exectest.NewSession()
	ics := make([]exectest.ICEntry, ic+1)
	ics[ic].Shape = shape
	s.SetIC(ics)
	z := &exectest.Object{Flags: 1}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.SetPool(pool)
		s.Frames[0] = objVal(&out.Obj)
		s.Frames[1] = num(N)
		s.Frames[2] = objVal(z)
		interpPrologue(t, fn, s, r.EntryPC)
		s.Ctx.Fuel = 1 << 20
		s.Run(c.Base() + uintptr(r.EntryOffset))
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/N, "ns/iter")
}
