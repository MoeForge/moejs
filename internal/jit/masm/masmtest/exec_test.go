package masmtest

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"unsafe"

	"github.com/MoeForge/moejs/internal/jit/execmem"
	"github.com/MoeForge/moejs/internal/jit/masm"
)

func allOps() []opGen {
	var ops []opGen
	ops = append(ops, intOps()...)
	ops = append(ops, memOps()...)
	ops = append(ops, floatOps()...)
	ops = append(ops, controlOps()...)
	return ops
}

// genCases makes n random cases of every operation (seeded, so a far run
// sees the same cases).
func genCases(t *testing.T, seed int64, n int) []*tcase {
	a := Assembler(t)
	g := newGen(a, seed)
	var cs []*tcase
	for _, op := range allOps() {
		for i := 0; i < n; i++ {
			g.newCase()
			op.gen(g)
			if g.c.name == "" {
				g.c.name = op.name
			}
			cs = append(cs, g.c)
		}
	}
	// Interleave the operations so a batch mixes them.
	g.rng.Shuffle(len(cs), func(i, j int) { cs[i], cs[j] = cs[j], cs[i] })
	return cs
}

func TestExec(t *testing.T) {
	runCases(t, genCases(t, *seedFlag, *nFlag), false)
}

// TestExecFar runs the same operations with every conditional branch in
// its far form.
func TestExecFar(t *testing.T) {
	runCases(t, genCases(t, *seedFlag+1, max(*nFlag/3, 10)), true)
}

// TestExecEveryReg runs each simple operation once with every register in
// every position, so each hardware encoding of each register runs at
// least once.
func TestExecEveryReg(t *testing.T) {
	a := Assembler(t)
	regs := append(a.Regs(), masm.Frame, masm.Ctx)
	fregs := a.FRegs()
	g := newGen(a, *seedFlag+2)
	var cs []*tcase
	mk := func(name string, uses []masm.Reg, emit func(a masm.Assembler, e *ectx), want func(w *result)) {
		c := g.newCase()
		c.name, c.uses, c.emit, c.want = name, uses, emit, want
		g.finish()
		cs = append(cs, c)
	}
	for _, d := range regs {
		for _, s := range regs {
			d, s := d, s
			mk(fmt.Sprintf("Add(w64, %v, %v, %v)", d, d, s), []masm.Reg{d, s},
				func(a masm.Assembler, e *ectx) { a.Add(masm.W64, d, d, s) },
				func(w *result) { w.setR(d, w.R[d]+w.R[s]) })
			mk(fmt.Sprintf("Sub(w32, %v, %v, %v)", d, s, d), []masm.Reg{d, s},
				func(a masm.Assembler, e *ectx) { a.Sub(masm.W32, d, s, d) },
				func(w *result) { w.setR(d, uint64(uint32(w.R[s]-w.R[d]))) })
			mk(fmt.Sprintf("Select(lt, w64, %v, %v, %v, %v, %v)", d, s, d, s, d), []masm.Reg{d, s},
				func(a masm.Assembler, e *ectx) { a.Select(masm.Lt, masm.W64, d, s, d, s, d) },
				func(w *result) {
					if int64(w.R[s]) < int64(w.R[d]) {
						w.setR(d, w.R[s])
					}
				})
			mk(fmt.Sprintf("BranchCmp(gt, w64, %v, %v)", d, s), []masm.Reg{d, s},
				func(a masm.Assembler, e *ectx) { a.BranchCmp(masm.Gt, masm.W64, d, s, e.target(a)) },
				func(w *result) { w.branch(int64(w.R[d]) > int64(w.R[s])) })
		}
		for _, f := range fregs {
			d, f := d, f
			mk(fmt.Sprintf("MoveDoubleToBits(%v, %v)", d, f), []masm.Reg{d},
				func(a masm.Assembler, e *ectx) { a.MoveDoubleToBits(d, f) },
				func(w *result) { w.setR(d, w.F[f]) })
			mk(fmt.Sprintf("MoveBitsToDouble(%v, %v)", f, d), []masm.Reg{d},
				func(a masm.Assembler, e *ectx) { a.MoveBitsToDouble(f, d) },
				func(w *result) { w.F[f] = w.R[d] })
		}
		d := d
		mk(fmt.Sprintf("MoveImm(%v)", d), []masm.Reg{d},
			func(a masm.Assembler, e *ectx) { a.MoveImm(d, 0x123456789abcdef) },
			func(w *result) { w.setR(d, 0x123456789abcdef) })
		mk(fmt.Sprintf("BranchBit(%v, 37)", d), []masm.Reg{d},
			func(a masm.Assembler, e *ectx) { a.BranchBit(d, 37, true, e.target(a)) },
			func(w *result) { w.branch(w.R[d]>>37&1 != 0) })
	}
	for _, x := range fregs {
		for _, y := range fregs {
			x, y := x, y
			mk(fmt.Sprintf("SubDouble(%v, %v, %v)", x, y, x), nil,
				func(a masm.Assembler, e *ectx) { a.SubDouble(x, y, x) },
				func(w *result) { w.setF(x, fsub(w.f(y), w.f(x))) })
			cs[len(cs)-1].looseNaN = true
			mk(fmt.Sprintf("BranchDouble(flt|u, %v, %v)", x, y), nil,
				func(a masm.Assembler, e *ectx) { a.BranchDouble(masm.FLtOrUnordered, x, y, e.target(a)) },
				func(w *result) { w.branch(masm.FLtOrUnordered.Eval(w.f(x), w.f(y))) })
		}
	}
	runCases(t, cs, false)
}

// --- control flow ---

func controlOps() []opGen {
	var ops []opGen
	add := func(name string, f func(g *gen)) { ops = append(ops, opGen{name, f}) }

	add("Jump", func(g *gen) {
		g.c.name = "Jump"
		g.c.emit = func(a masm.Assembler, e *ectx) { a.Jump(e.target(a)) }
		g.c.want = func(w *result) { w.taken() }
		g.finish()
	})
	add("LoadLabelAddr", func(g *gen) {
		d := g.reg()
		var l masm.Label
		where := g.rng.Intn(3)
		g.c.name = fmt.Sprintf("LoadLabelAddr(%v, where %d)", d, where)
		g.c.emit = func(a masm.Assembler, e *ectx) {
			l = a.NewLabel()
			switch where {
			case 0:
				a.Bind(l)
				a.LoadLabelAddr(d, l)
			case 1:
				a.LoadLabelAddr(d, l)
				a.Nop()
				a.Bind(l)
			default:
				a.LoadLabelAddr(d, l)
				a.Defer(func() { a.Bind(l); a.Trap() })
			}
		}
		g.c.want = func(w *result) { w.setR(d, w.addr(l)) }
		g.finish()
	})
	add("JumpReg", func(g *gen) {
		d := g.reg()
		var l masm.Label
		g.c.name = fmt.Sprintf("JumpReg(%v)", d)
		g.c.emit = func(a masm.Assembler, e *ectx) {
			l = e.target(a)
			a.LoadLabelAddr(d, l)
			a.JumpReg(d)
		}
		g.c.want = func(w *result) { w.setR(d, w.addr(l)); w.taken() }
		g.finish()
	})
	add("JumpMem", func(g *gen) {
		m, off := g.addr(8)
		t := g.regNot(m.Base, m.Index)
		var l masm.Label
		g.c.name = fmt.Sprintf("JumpMem(%v) via %v", m, t)
		g.c.emit = func(a masm.Assembler, e *ectx) {
			l = e.target(a)
			a.LoadLabelAddr(t, l)
			a.Store(masm.W64, m, t)
			a.JumpMem(m)
		}
		g.c.want = func(w *result) {
			w.setR(t, w.addr(l))
			w.store(off, 8, w.addr(l))
			w.taken()
		}
		g.finish()
	})
	add("JumpTable", func(g *gen) {
		n := 1 + g.rng.Intn(12)
		if g.rng.Intn(8) == 0 {
			n = 300
		}
		x := g.reg()
		switch g.rng.Intn(4) {
		case 0:
			g.setVal(x, g.rng.Uint64())
		case 1:
			g.setVal(x, uint64(n))
		default:
			g.setVal(x, uint64(g.rng.Intn(n)))
		}
		g.c.name = fmt.Sprintf("JumpTable(%v, %d targets)", x, n)
		g.c.emit = func(a masm.Assembler, e *ectx) {
			marker := e.c.marker
			ls := make([]masm.Label, n)
			for i := range ls {
				ls[i] = a.NewLabel()
			}
			dflt := e.target(a)
			a.JumpTable(x, ls, dflt)
			// Targets: some inline, some deferred, one shared.
			for i, l := range ls {
				i, l := i, l
				body := func() {
					a.Bind(l)
					a.MoveImm(marker, int64(1000+i))
					a.Ret()
				}
				if i%3 == 1 {
					a.Defer(body)
				} else {
					body()
				}
			}
		}
		g.c.want = func(w *result) {
			if i := w.R[x]; i < uint64(n) {
				w.R[w.c.marker] = 1000 + i
			} else {
				w.taken()
			}
		}
		g.finish()
	})
	add("Call", func(g *gen) {
		m, off := g.addr(8)
		r := g.regNot(m.Base, m.Index)
		viaReg := g.rng.Intn(2) == 0
		t := masm.NoReg
		if viaReg {
			t = g.regNot(r, m.Base, m.Index)
		}
		var sub masm.Label
		g.c.name = fmt.Sprintf("Call(reg %v) adds to %v, saves at %v", t, r, m)
		g.c.emit = func(a masm.Assembler, e *ectx) {
			sub = a.NewLabel()
			a.SaveReturnAddress(m)
			if viaReg {
				a.LoadLabelAddr(t, sub)
				a.CallReg(t)
			} else {
				a.Call(sub)
			}
			a.RestoreReturnAddress(m)
			a.AddImm(masm.W64, r, r, 1)
			a.Defer(func() {
				a.Bind(sub)
				a.AddImm(masm.W64, r, r, 1<<20)
				a.Ret()
			})
		}
		g.c.want = func(w *result) {
			w.setR(r, w.R[r]+1<<20+1)
			if viaReg {
				w.setR(t, w.addr(sub))
			}
		}
		g.c.skip = [2]int{off, off + 8} // the saved return address (arm64)
		g.finish()
	})
	add("Nested Defer", func(g *gen) {
		r := g.reg()
		g.c.name = fmt.Sprintf("nested Defer on %v", r)
		g.c.emit = func(a masm.Assembler, e *ectx) {
			l1, l2, back := a.NewLabel(), a.NewLabel(), a.NewLabel()
			a.Jump(l1)
			a.Bind(back)
			a.AddImm(masm.W64, r, r, 100)
			a.Defer(func() {
				a.Bind(l1)
				a.AddImm(masm.W64, r, r, 1)
				a.Jump(l2)
				a.Defer(func() {
					a.Bind(l2)
					a.AddImm(masm.W64, r, r, 10)
					a.Jump(back)
				})
			})
		}
		g.c.want = func(w *result) { w.setR(r, w.R[r]+111) }
		g.finish()
	})
	add("Align", func(g *gen) {
		r := g.reg()
		n := 1 << g.rng.Intn(7)
		g.c.name = fmt.Sprintf("Align(%d) inside %v += 3", n, r)
		g.c.emit = func(a masm.Assembler, e *ectx) {
			a.AddImm(masm.W64, r, r, 1)
			a.Align(n)
			if a.Pos()%n != 0 {
				panic("Align")
			}
			a.AddImm(masm.W64, r, r, 1)
			a.Nop()
			a.AddImm(masm.W64, r, r, 1)
		}
		g.c.want = func(w *result) { w.setR(r, w.R[r]+3) }
		g.finish()
	})
	add("Trap skipped", func(g *gen) {
		g.c.name = "Trap after a Jump"
		g.c.emit = func(a masm.Assembler, e *ectx) {
			l := e.target(a)
			a.Jump(l)
			a.Trap()
		}
		g.c.want = func(w *result) { w.taken() }
		g.finish()
	})
	return ops
}

// TestFarBranches checks branches across more than a megabyte (arm64's
// conditional and compare-and-branch reach) and more than 32 KiB (its
// test-bit branches): without SetFarBranches Finish reports ErrRange where
// the hardware form cannot reach, with it the code runs.
func TestFarBranches(t *testing.T) {
	type br struct {
		name string
		emit func(a masm.Assembler, l masm.Label) // branches to l when taken
		take State
		skip State
	}
	var r0 = masm.R0
	mk := func(v0 uint64) State {
		var s State
		s.R[r0] = v0
		s.F[0] = math.Float64bits(1)
		s.F[1] = math.Float64bits(float64(v0))
		return s
	}
	brs := []br{
		{"BranchCmpImm(eq, 0)", func(a masm.Assembler, l masm.Label) { a.BranchCmpImm(masm.Eq, masm.W64, r0, 0, l) }, mk(0), mk(5)},
		{"BranchCmpImm(lt)", func(a masm.Assembler, l masm.Label) { a.BranchCmpImm(masm.Lt, masm.W64, r0, 3, l) }, mk(1), mk(5)},
		{"BranchTestImm(nonzero)", func(a masm.Assembler, l masm.Label) { a.BranchTestImm(masm.NonZero, masm.W64, r0, 4, l) }, mk(5), mk(2)},
		{"BranchBit(set)", func(a masm.Assembler, l masm.Label) { a.BranchBit(r0, 2, true, l) }, mk(4), mk(3)},
		{"BranchBit(clear)", func(a masm.Assembler, l masm.Label) { a.BranchBit(r0, 2, false, l) }, mk(3), mk(4)},
		{"BranchSubImm(zero)", func(a masm.Assembler, l masm.Label) { a.BranchSubImm(masm.W64, masm.Zero, masm.R1, r0, 7, l) }, mk(7), mk(8)},
		{"BranchDouble(feq)", func(a masm.Assembler, l masm.Label) { a.BranchDouble(masm.FEq, masm.F0, masm.F1, l) }, mk(1), mk(2)},
		{"BranchDouble(fne|u)", func(a masm.Assembler, l masm.Label) { a.BranchDouble(masm.FNeOrUnordered, masm.F0, masm.F1, l) }, mk(2), mk(1)},
		{"Jump", func(a masm.Assembler, l masm.Label) { a.Jump(l) }, mk(0), State{}},
	}
	for _, gap := range []int{40 << 10, 1<<20 + 64<<10} {
		for _, back := range []bool{false, true} {
			for _, b := range brs {
				name := fmt.Sprintf("%s gap %d back %v", b.name, gap, back)
				build := func(far bool) (*Prog, masm.Label, error) {
					a := Assembler(t)
					a.SetFarBranches(far)
					entry := a.NewLabel()
					l := a.NewLabel()
					if back {
						// l: R2 = 1; ret; <gap>; entry: branch l; R2 = 2; ret
						a.Bind(l)
						a.MoveImm(masm.R2, 1)
						a.Ret()
						pad(a, gap)
						a.Bind(entry)
						b.emit(a, l)
						a.MoveImm(masm.R2, 2)
						a.Ret()
					} else {
						a.Bind(entry)
						b.emit(a, l)
						a.MoveImm(masm.R2, 2)
						a.Ret()
						pad(a, gap)
						a.Bind(l)
						a.MoveImm(masm.R2, 1)
						a.Ret()
					}
					p, err := LoadErr(t, a)
					return p, entry, err
				}
				p, entry, err := build(false)
				if err != nil {
					if !errors.Is(err, masm.ErrRange) {
						t.Errorf("%s: Finish: %v", name, err)
						continue
					}
					p, entry, err = build(true)
					if err != nil {
						t.Errorf("%s far: Finish: %v", name, err)
						continue
					}
				}
				for i, st := range []State{b.take, b.skip} {
					if i == 1 && b.name == "Jump" {
						continue
					}
					s := st
					p.RunAt(p.A.LabelOffset(entry), &s)
					want := uint64(1 + i)
					if s.R[masm.R2] != want {
						t.Errorf("%s: R2 = %d, want %d", name, s.R[masm.R2], want)
					}
				}
			}
		}
	}
}

// pad emits n bytes of code that is never executed.
func pad(a masm.Assembler, n int) {
	start := a.Pos()
	for a.Pos()-start < n {
		a.Trap()
	}
}

// TestFarLabelAddr checks LoadLabelAddr and JumpTable when the label or
// table is more than a megabyte away.
func TestFarLabelAddr(t *testing.T) {
	for _, far := range []bool{false, true} {
		a := Assembler(t)
		a.SetFarBranches(far)
		l := a.NewLabel()
		a.LoadLabelAddr(masm.R0, l)
		t1, t2 := a.NewLabel(), a.NewLabel()
		a.JumpTable(masm.R1, []masm.Label{t1, t2}, t1)
		a.Bind(t1)
		a.MoveImm(masm.R2, 1)
		a.Ret()
		a.Bind(t2)
		a.MoveImm(masm.R2, 2)
		a.Ret()
		pad(a, 1<<20+4096)
		a.Bind(l)
		a.Trap()
		p, err := LoadErr(t, a)
		if err != nil {
			if !far && errors.Is(err, masm.ErrRange) {
				continue
			}
			t.Fatalf("far %v: %v", far, err)
		}
		for i := uint64(0); i < 3; i++ {
			var s State
			s.R[masm.R1] = i
			p.Run(&s)
			if s.R[masm.R0] != uint64(p.Addr(a.LabelOffset(l))) {
				t.Errorf("far %v: R0 = %#x, want %#x", far, s.R[masm.R0], p.Addr(a.LabelOffset(l)))
			}
			want := uint64(1)
			if i == 1 {
				want = 2
			}
			if s.R[masm.R2] != want {
				t.Errorf("far %v index %d: R2 = %d", far, i, s.R[masm.R2])
			}
		}
	}
}

// TestFinishErrors checks the error results of Finish.
func TestFinishErrors(t *testing.T) {
	a := Assembler(t)
	a.Jump(a.NewLabel())
	if _, err := a.Finish(); !errors.Is(err, masm.ErrUnbound) {
		t.Errorf("unbound label: %v", err)
	}
	a.Reset()
	l := a.NewLabel()
	a.Bind(l)
	a.Ret()
	if _, err := a.Finish(); err != nil {
		t.Errorf("after Reset: %v", err)
	}
	if a.LabelOffset(l) != 0 || !a.Bound(l) {
		t.Errorf("label offset %d bound %v", a.LabelOffset(l), a.Bound(l))
	}
}

// TestPanics checks that programming errors panic at emission time.
func TestPanics(t *testing.T) {
	a := Assembler(t)
	try := func(name string, f func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: no panic", name)
			}
		}()
		f()
	}
	l := a.NewLabel()
	a.Bind(l)
	try("Bind twice", func() { a.Bind(l) })
	try("bad label", func() { a.Jump(masm.Label(1 << 20)) })
	try("bad scale", func() { a.Load(masm.W64, masm.R0, masm.MemIdx(masm.R1, masm.R2, 3, 0)) })
	try("shift count", func() { a.ShlImm(masm.W32, masm.R0, masm.R0, 32) })
	try("W8 add", func() { a.Add(masm.W8, masm.R0, masm.R0, masm.R1) })
	try("LoadPair one reg", func() { a.LoadPair(masm.R0, masm.R0, masm.Mem(masm.R1, 0)) })
	for r := masm.Reg(0); r < masm.NumRegs; r++ {
		if !a.HasReg(r) {
			try("missing "+r.String(), func() { a.Move(masm.W64, r, masm.R0) })
		}
	}
	for f := masm.FReg(0); f < masm.NumFRegs; f++ {
		if !a.HasFReg(f) {
			try("missing "+f.String(), func() { a.MoveDouble(f, masm.F0) })
		}
	}
	try("NoReg", func() { a.Move(masm.W64, masm.NoReg, masm.R0) })
}

// TestStateLayout checks the offsets the trampolines use.
func TestStateLayout(t *testing.T) {
	var s State
	if unsafe.Offsetof(s.F) != 192 || unsafe.Offsetof(s.Reserved) != 432 || unsafe.Sizeof(s) != 448 || masm.NumRegs != 24 || masm.NumFRegs != 30 {
		t.Fatalf("State layout changed: F at %d, Reserved at %d, size %d; update call_*.s", unsafe.Offsetof(s.F), unsafe.Offsetof(s.Reserved), unsafe.Sizeof(s))
	}
}

// TestRemap maps, runs and frees many small programs, each returning its
// own number, so that a block often reuses the addresses of a freed one:
// stale instruction cache lines (arm64) would return an old number.
func TestRemap(t *testing.T) {
	Assembler(t)
	for i := 0; i < 200; i++ {
		a := Assembler(t)
		a.MoveImm(masm.R0, int64(i))
		for j := 0; j < i%7; j++ {
			a.AddImm(masm.W64, masm.R0, masm.R0, 1000)
		}
		a.Ret()
		code, err := a.Finish()
		if err != nil {
			t.Fatal(err)
		}
		b, err := execmem.Alloc(code)
		if err != nil {
			t.Fatal(err)
		}
		var s State
		call(b.Addr(), &s)
		if want := uint64(i + 1000*(i%7)); s.R[masm.R0] != want {
			t.Fatalf("program %d at %#x returned %d, want %d", i, b.Addr(), s.R[masm.R0], want)
		}
		if err := b.Free(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestRegsInterface checks the register lists against HasReg.
func TestRegsInterface(t *testing.T) {
	a := Assembler(t)
	seen := map[masm.Reg]bool{}
	for _, r := range a.Regs() {
		if !a.HasReg(r) || r == masm.Frame || r == masm.Ctx || seen[r] {
			t.Errorf("Regs lists %v", r)
		}
		seen[r] = true
	}
	for _, r := range masm.CommonRegs {
		if !seen[r] {
			t.Errorf("Regs misses common %v", r)
		}
	}
	if !a.HasReg(masm.Frame) || !a.HasReg(masm.Ctx) {
		t.Error("no Frame or Ctx")
	}
	for _, f := range masm.CommonFRegs {
		if !a.HasFReg(f) {
			t.Errorf("no %v", f)
		}
	}
	if a.Arch() == "" || strings.ContainsAny(a.Arch(), " /") {
		t.Errorf("Arch %q", a.Arch())
	}
}
