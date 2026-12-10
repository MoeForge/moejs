package masmtest

import (
	"fmt"
	"math"
	"math/bits"

	"github.com/MoeForge/moejs/internal/jit/masm"
)

// The reference semantics of the masm operations and their random case
// generators. Every generator fills g.c (name, emit, want) and calls
// g.finish.

func trunc(sz masm.Size, v uint64) uint64 {
	switch sz {
	case masm.W8:
		return v & 0xff
	case masm.W16:
		return v & 0xffff
	case masm.W32:
		return uint64(uint32(v))
	}
	return v
}

func sext(sz masm.Size, v uint64) uint64 {
	switch sz {
	case masm.W8:
		return uint64(int64(int8(v)))
	case masm.W16:
		return uint64(int64(int16(v)))
	case masm.W32:
		return uint64(int64(int32(v)))
	}
	return v
}

func topBit(sz masm.Size, v uint64) bool { return v>>(8*uint(sz)-1)&1 != 0 }

func isSignedCond(c masm.Cond) bool {
	switch c {
	case masm.Lt, masm.Ge, masm.Le, masm.Gt:
		return true
	}
	return false
}

// condEval evaluates c on the low sz bytes of a and b.
func condEval(c masm.Cond, sz masm.Size, a, b uint64) bool {
	if isSignedCond(c) {
		return c.Eval(sext(sz, a), sext(sz, b))
	}
	return c.Eval(trunc(sz, a), trunc(sz, b))
}

func rcEval(rc masm.ResultCond, sz masm.Size, res uint64, ovf bool) bool {
	switch rc {
	case masm.Zero:
		return trunc(sz, res) == 0
	case masm.NonZero:
		return trunc(sz, res) != 0
	case masm.Signed:
		return topBit(sz, res)
	case masm.NotSigned:
		return !topBit(sz, res)
	case masm.Overflow:
		return ovf
	case masm.NoOverflow:
		return !ovf
	}
	panic("bad rc")
}

func addOvf(sz masm.Size, a, b, r uint64) bool { return topBit(sz, (a^r)&(b^r)) }
func subOvf(sz masm.Size, a, b, r uint64) bool { return topBit(sz, (a^b)&(a^r)) }

func mulOvf(sz masm.Size, a, b uint64) bool {
	if sz == masm.W32 {
		p := int64(int32(a)) * int64(int32(b))
		return p != int64(int32(p))
	}
	hi, lo := bits.Mul64(a, b)
	if int64(a) < 0 {
		hi -= b
	}
	if int64(b) < 0 {
		hi -= a
	}
	return hi != uint64(int64(lo)>>63)
}

func minVal(sz masm.Size) uint64 { return trunc(sz, 1<<(8*uint(sz)-1)) }

var allConds = []masm.Cond{masm.Eq, masm.Ne, masm.Lt, masm.Ge, masm.Le, masm.Gt, masm.Below, masm.AboveEq, masm.BelowEq, masm.Above}
var unsignedConds = []masm.Cond{masm.Eq, masm.Ne, masm.Below, masm.AboveEq, masm.BelowEq, masm.Above}
var arithRCs = []masm.ResultCond{masm.Zero, masm.NonZero, masm.Signed, masm.NotSigned, masm.Overflow, masm.NoOverflow}
var testRCs = []masm.ResultCond{masm.Zero, masm.NonZero, masm.Signed, masm.NotSigned}

func pick[T any](g *gen, s []T) T { return s[g.rng.Intn(len(s))] }

// setVal gives r the input value v unless an address depends on it.
func (g *gen) setVal(r masm.Reg, v uint64) {
	if !g.c.fixed[r] {
		g.c.in.R[r] = v
	}
}

// related makes b's input close to a's (equal, off by one, sign-flipped)
// some of the time, so comparisons hit their boundaries.
func (g *gen) related(a, b masm.Reg) {
	if a == b || g.c.fixed[b] {
		return
	}
	v := g.c.in.R[a]
	switch g.rng.Intn(6) {
	case 0:
		g.c.in.R[b] = v
	case 1:
		g.c.in.R[b] = v + 1
	case 2:
		g.c.in.R[b] = v - 1
	case 3:
		g.c.in.R[b] = uint64(uint32(v)) | g.rng.Uint64()<<32 // equal in the low word
	}
}

// relatedImm returns an immediate near a's input some of the time.
func (g *gen) relatedImm(a masm.Reg) int64 {
	v := int64(g.c.in.R[a])
	switch g.rng.Intn(6) {
	case 0:
		return v
	case 1:
		return v + 1
	case 2:
		return v - 1
	case 3:
		return int64(int32(v))
	}
	return g.imm()
}

type binop struct {
	name string
	emit func(a masm.Assembler, sz masm.Size, d, x, y masm.Reg)
	imm  func(a masm.Assembler, sz masm.Size, d, x masm.Reg, v int64)
	f    func(x, y uint64) uint64
}

var binops = []binop{
	{"add", masm.Assembler.Add, masm.Assembler.AddImm, func(x, y uint64) uint64 { return x + y }},
	{"sub", masm.Assembler.Sub, masm.Assembler.SubImm, func(x, y uint64) uint64 { return x - y }},
	{"and", masm.Assembler.And, masm.Assembler.AndImm, func(x, y uint64) uint64 { return x & y }},
	{"or", masm.Assembler.Or, masm.Assembler.OrImm, func(x, y uint64) uint64 { return x | y }},
	{"xor", masm.Assembler.Xor, masm.Assembler.XorImm, func(x, y uint64) uint64 { return x ^ y }},
	{"mul", masm.Assembler.Mul, nil, func(x, y uint64) uint64 { return x * y }},
}

type shiftop struct {
	name string
	reg  func(a masm.Assembler, sz masm.Size, d, x, c masm.Reg)
	imm  func(a masm.Assembler, sz masm.Size, d, x masm.Reg, n uint8)
	f    func(sz masm.Size, x uint64, n uint) uint64
}

var shiftops = []shiftop{
	{"shl", masm.Assembler.Shl, masm.Assembler.ShlImm, func(sz masm.Size, x uint64, n uint) uint64 { return trunc(sz, x<<n) }},
	{"shr", masm.Assembler.Shr, masm.Assembler.ShrImm, func(sz masm.Size, x uint64, n uint) uint64 { return trunc(sz, x) >> n }},
	{"sar", masm.Assembler.Sar, masm.Assembler.SarImm, func(sz masm.Size, x uint64, n uint) uint64 { return trunc(sz, uint64(int64(sext(sz, x))>>n)) }},
}

// opGen is one operation's case generator.
type opGen struct {
	name string
	gen  func(g *gen)
}

func intOps() []opGen {
	var ops []opGen
	add := func(name string, f func(g *gen)) { ops = append(ops, opGen{name, f}) }

	add("Move", func(g *gen) {
		sz, d, s := g.size(), g.reg(), g.reg()
		g.c.name = fmt.Sprintf("Move(%v, %v, %v)", sz, d, s)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.Move(sz, d, s) }
		g.c.want = func(w *result) { w.setR(d, trunc(sz, w.R[s])) }
		g.finish()
	})
	add("MoveImm", func(g *gen) {
		d, v := g.reg(), g.imm()
		g.c.name = fmt.Sprintf("MoveImm(%v, %#x)", d, v)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.MoveImm(d, v) }
		g.c.want = func(w *result) { w.setR(d, uint64(v)) }
		g.finish()
	})
	add("MovePtr", func(g *gen) {
		d, v := g.reg(), uintptr(g.val())
		g.c.name = fmt.Sprintf("MovePtr(%v, %#x)", d, v)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.MovePtr(d, v) }
		g.c.want = func(w *result) { w.setR(d, uint64(v)) }
		g.finish()
	})
	add("Extend", func(g *gen) {
		d, s := g.reg(), g.reg()
		from := pick(g, []masm.Size{masm.W8, masm.W16, masm.W32})
		signed := g.rng.Intn(2) == 0
		g.c.name = fmt.Sprintf("Extend(%v, %v, %v, %v)", d, s, from, signed)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.Extend(d, s, from, signed) }
		g.c.want = func(w *result) {
			if signed {
				w.setR(d, sext(from, w.R[s]))
			} else {
				w.setR(d, trunc(from, w.R[s]))
			}
		}
		g.finish()
	})
	add("Swap", func(g *gen) {
		x, y := g.reg(), g.reg()
		g.c.name = fmt.Sprintf("Swap(%v, %v)", x, y)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.Swap(x, y) }
		g.c.want = func(w *result) { w.R[x], w.R[y] = w.R[y], w.R[x] }
		g.finish()
	})

	for _, op := range binops {
		add(op.name, func(g *gen) {
			sz, d, x, y := g.size(), g.reg(), g.reg(), g.reg()
			g.related(x, y)
			g.c.name = fmt.Sprintf("%s(%v, %v, %v, %v)", op.name, sz, d, x, y)
			g.c.emit = func(a masm.Assembler, e *ectx) { op.emit(a, sz, d, x, y) }
			g.c.want = func(w *result) { w.setR(d, trunc(sz, op.f(w.R[x], w.R[y]))) }
			g.finish()
		})
		if op.imm == nil {
			continue
		}
		add(op.name+"Imm", func(g *gen) {
			sz, d, x := g.size(), g.reg(), g.reg()
			v := g.imm()
			g.c.name = fmt.Sprintf("%sImm(%v, %v, %v, %#x)", op.name, sz, d, x, v)
			g.c.emit = func(a masm.Assembler, e *ectx) { op.imm(a, sz, d, x, v) }
			g.c.want = func(w *result) { w.setR(d, trunc(sz, op.f(w.R[x], uint64(v)))) }
			g.finish()
		})
	}
	add("Neg", func(g *gen) {
		sz, d, x := g.size(), g.reg(), g.reg()
		g.c.name = fmt.Sprintf("Neg(%v, %v, %v)", sz, d, x)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.Neg(sz, d, x) }
		g.c.want = func(w *result) { w.setR(d, trunc(sz, -w.R[x])) }
		g.finish()
	})
	add("Not", func(g *gen) {
		sz, d, x := g.size(), g.reg(), g.reg()
		g.c.name = fmt.Sprintf("Not(%v, %v, %v)", sz, d, x)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.Not(sz, d, x) }
		g.c.want = func(w *result) { w.setR(d, trunc(sz, ^w.R[x])) }
		g.finish()
	})
	for _, op := range shiftops {
		add(op.name, func(g *gen) {
			sz, d, x, c := g.size(), g.reg(), g.reg(), g.reg()
			if g.rng.Intn(2) == 0 {
				g.setVal(c, uint64(g.rng.Intn(70)))
			}
			g.c.name = fmt.Sprintf("%s(%v, %v, %v, %v)", op.name, sz, d, x, c)
			g.c.emit = func(a masm.Assembler, e *ectx) { op.reg(a, sz, d, x, c) }
			g.c.want = func(w *result) { w.setR(d, op.f(sz, w.R[x], uint(w.R[c])%(8*uint(sz)))) }
			g.finish()
		})
		add(op.name+"Imm", func(g *gen) {
			sz, d, x := g.size(), g.reg(), g.reg()
			n := uint8(g.rng.Intn(8 * int(sz)))
			g.c.name = fmt.Sprintf("%sImm(%v, %v, %v, %d)", op.name, sz, d, x, n)
			g.c.emit = func(a masm.Assembler, e *ectx) { op.imm(a, sz, d, x, n) }
			g.c.want = func(w *result) { w.setR(d, op.f(sz, w.R[x], uint(n))) }
			g.finish()
		})
	}
	add("BranchDivMod", func(g *gen) {
		sz := g.size()
		x, y := g.reg(), g.reg()
		quot, rem := masm.NoReg, masm.NoReg
		switch g.rng.Intn(4) {
		case 0:
			quot = g.reg()
		case 1:
			rem = g.reg()
		default:
			quot = g.reg()
			rem = g.regNot(quot)
		}
		switch g.rng.Intn(5) {
		case 0:
			g.setVal(y, 0)
		case 1:
			g.setVal(y, trunc(sz, ^uint64(0)))
			hi := g.rng.Uint64() << 32 * b2u(sz == masm.W32) // garbage above a W32 operand
			switch g.rng.Intn(3) {
			case 0:
				g.setVal(x, minVal(sz)|hi)
			case 1:
				g.setVal(x, (minVal(sz)+1)|hi)
			}
		case 2:
			g.setVal(y, uint64(int64(g.rng.Intn(21)-10)))
		}
		g.c.name = fmt.Sprintf("BranchDivMod(%v, %v, %v, %v, %v)", sz, quot, rem, x, y)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchDivMod(sz, quot, rem, x, y, e.target(a)) }
		for _, r := range []masm.Reg{masm.R0, masm.R1} {
			if r != quot && r != rem {
				g.c.clobber = append(g.c.clobber, r)
			}
		}
		g.c.want = func(w *result) {
			a, b := int64(sext(sz, w.R[x])), int64(sext(sz, w.R[y]))
			if b == 0 || (b == -1 && uint64(a) == sext(sz, minVal(sz))) {
				w.taken()
				return
			}
			if quot != masm.NoReg {
				w.setR(quot, trunc(sz, uint64(a/b)))
			}
			if rem != masm.NoReg {
				w.setR(rem, trunc(sz, uint64(a%b)))
			}
		}
		g.finish(masm.R0, masm.R1)
	})

	// arithmetic with a branch
	ar := func(name string, f func(g *gen, sz masm.Size, rc masm.ResultCond)) {
		add(name, func(g *gen) { f(g, g.size(), pick(g, arithRCs)) })
	}
	ar("BranchAdd", func(g *gen, sz masm.Size, rc masm.ResultCond) {
		d, x, y := g.reg(), g.reg(), g.reg()
		g.c.name = fmt.Sprintf("BranchAdd(%v, %v, %v, %v, %v)", sz, rc, d, x, y)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchAdd(sz, rc, d, x, y, e.target(a)) }
		g.c.want = func(w *result) {
			p, q := w.R[x], w.R[y]
			r := trunc(sz, p+q)
			w.setR(d, r)
			w.branch(rcEval(rc, sz, r, addOvf(sz, p, q, r)))
		}
		g.finish()
	})
	ar("BranchAddImm", func(g *gen, sz masm.Size, rc masm.ResultCond) {
		d, x, v := g.reg(), g.reg(), g.imm()
		g.c.name = fmt.Sprintf("BranchAddImm(%v, %v, %v, %v, %#x)", sz, rc, d, x, v)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchAddImm(sz, rc, d, x, v, e.target(a)) }
		g.c.want = func(w *result) {
			p, q := w.R[x], uint64(v)
			r := trunc(sz, p+q)
			w.setR(d, r)
			w.branch(rcEval(rc, sz, r, addOvf(sz, p, q, r)))
		}
		g.finish()
	})
	ar("BranchSub", func(g *gen, sz masm.Size, rc masm.ResultCond) {
		d, x, y := g.reg(), g.reg(), g.reg()
		g.related(x, y)
		g.c.name = fmt.Sprintf("BranchSub(%v, %v, %v, %v, %v)", sz, rc, d, x, y)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchSub(sz, rc, d, x, y, e.target(a)) }
		g.c.want = func(w *result) {
			p, q := w.R[x], w.R[y]
			r := trunc(sz, p-q)
			w.setR(d, r)
			w.branch(rcEval(rc, sz, r, subOvf(sz, p, q, r)))
		}
		g.finish()
	})
	ar("BranchSubImm", func(g *gen, sz masm.Size, rc masm.ResultCond) {
		d, x := g.reg(), g.reg()
		v := g.relatedImm(x)
		g.c.name = fmt.Sprintf("BranchSubImm(%v, %v, %v, %v, %#x)", sz, rc, d, x, v)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchSubImm(sz, rc, d, x, v, e.target(a)) }
		g.c.want = func(w *result) {
			p, q := w.R[x], uint64(v)
			r := trunc(sz, p-q)
			w.setR(d, r)
			w.branch(rcEval(rc, sz, r, subOvf(sz, p, q, r)))
		}
		g.finish()
	})
	ar("BranchNeg", func(g *gen, sz masm.Size, rc masm.ResultCond) {
		d, x := g.reg(), g.reg()
		if g.rng.Intn(4) == 0 {
			g.setVal(x, minVal(sz))
		}
		g.c.name = fmt.Sprintf("BranchNeg(%v, %v, %v, %v)", sz, rc, d, x)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchNeg(sz, rc, d, x, e.target(a)) }
		g.c.want = func(w *result) {
			p := w.R[x]
			r := trunc(sz, -p)
			w.setR(d, r)
			w.branch(rcEval(rc, sz, r, trunc(sz, p) == minVal(sz)))
		}
		g.finish()
	})
	ar("BranchMul", func(g *gen, sz masm.Size, _ masm.ResultCond) {
		rc := pick(g, []masm.ResultCond{masm.Overflow, masm.NoOverflow})
		d, x, y := g.reg(), g.reg(), g.reg()
		if g.rng.Intn(2) == 0 {
			g.setVal(x, uint64(int64(int32(g.rng.Uint32())>>uint(g.rng.Intn(32)))))
			g.setVal(y, uint64(int64(int32(g.rng.Uint32())>>uint(g.rng.Intn(32)))))
		}
		g.c.name = fmt.Sprintf("BranchMul(%v, %v, %v, %v, %v)", sz, rc, d, x, y)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchMul(sz, rc, d, x, y, e.target(a)) }
		g.c.want = func(w *result) {
			p, q := w.R[x], w.R[y]
			w.setR(d, trunc(sz, p*q))
			w.branch(rcEval(rc, sz, 0, mulOvf(sz, p, q)))
		}
		g.finish()
	})
	ar("BranchAddMemImm", func(g *gen, sz masm.Size, rc masm.ResultCond) {
		m, off := g.addr(int(sz))
		v := g.imm()
		if g.rng.Intn(3) == 0 {
			v = -1
		}
		g.c.name = fmt.Sprintf("BranchAddMemImm(%v, %v, %v, %#x)", sz, rc, m, v)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchAddMemImm(sz, rc, m, v, e.target(a)) }
		g.c.want = func(w *result) {
			p, q := w.load(off, int(sz)), trunc(sz, uint64(v))
			r := trunc(sz, p+q)
			w.store(off, int(sz), r)
			w.branch(rcEval(rc, sz, r, addOvf(sz, p, q, r)))
		}
		if g.rng.Intn(4) == 0 {
			putLE(g.c.mem[off:], int(sz), trunc(sz, -uint64(v)))
		}
		g.finish()
	})

	// compare and test
	add("BranchCmp", func(g *gen) {
		c, sz, x, y := pick(g, allConds), g.size(), g.reg(), g.reg()
		g.related(x, y)
		g.c.name = fmt.Sprintf("BranchCmp(%v, %v, %v, %v)", c, sz, x, y)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchCmp(c, sz, x, y, e.target(a)) }
		g.c.want = func(w *result) { w.branch(condEval(c, sz, w.R[x], w.R[y])) }
		g.finish()
	})
	add("BranchCmpImm", func(g *gen) {
		c, sz, x := pick(g, allConds), g.size(), g.reg()
		v := g.relatedImm(x)
		g.c.name = fmt.Sprintf("BranchCmpImm(%v, %v, %v, %#x)", c, sz, x, v)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchCmpImm(c, sz, x, v, e.target(a)) }
		g.c.want = func(w *result) { w.branch(condEval(c, sz, w.R[x], uint64(v))) }
		g.finish()
	})
	add("BranchCmpMem", func(g *gen) {
		c, sz := pick(g, allConds), g.size()
		m, off := g.addr(int(sz))
		y := g.reg()
		if !g.c.fixed[y] && g.rng.Intn(3) == 0 {
			g.c.in.R[y] = le(g.c.mem[off:], int(sz)) + uint64(g.rng.Intn(3)) - 1
		}
		g.c.name = fmt.Sprintf("BranchCmpMem(%v, %v, %v, %v)", c, sz, m, y)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchCmpMem(c, sz, m, y, e.target(a)) }
		g.c.want = func(w *result) { w.branch(condEval(c, sz, w.load(off, int(sz)), w.R[y])) }
		g.finish()
	})
	add("BranchCmpMemImm", func(g *gen) {
		sz := g.anySize()
		c := pick(g, allConds)
		if sz < masm.W32 {
			c = pick(g, unsignedConds)
		}
		m, off := g.addr(int(sz))
		v := g.imm()
		if sz < masm.W32 {
			v = int64(trunc(sz, uint64(v)))
		}
		if g.rng.Intn(3) == 0 {
			v = int64(le(g.c.mem[off:], int(sz)))
			if sz < masm.W32 && g.rng.Intn(2) == 0 {
				v = int64(trunc(sz, uint64(v+1)))
			}
		}
		g.c.name = fmt.Sprintf("BranchCmpMemImm(%v, %v, %v, %#x)", c, sz, m, v)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchCmpMemImm(c, sz, m, v, e.target(a)) }
		g.c.want = func(w *result) { w.branch(condEval(c, sz, w.load(off, int(sz)), uint64(v))) }
		g.finish()
	})
	add("BranchTest", func(g *gen) {
		rc, sz, x, y := pick(g, testRCs), g.size(), g.reg(), g.reg()
		g.c.name = fmt.Sprintf("BranchTest(%v, %v, %v, %v)", rc, sz, x, y)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchTest(rc, sz, x, y, e.target(a)) }
		g.c.want = func(w *result) { w.branch(rcEval(rc, sz, w.R[x]&w.R[y], false)) }
		g.finish()
	})
	add("BranchTestImm", func(g *gen) {
		rc, sz, x, v := pick(g, testRCs), g.size(), g.reg(), g.imm()
		g.c.name = fmt.Sprintf("BranchTestImm(%v, %v, %v, %#x)", rc, sz, x, v)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchTestImm(rc, sz, x, v, e.target(a)) }
		g.c.want = func(w *result) { w.branch(rcEval(rc, sz, w.R[x]&uint64(v), false)) }
		g.finish()
	})
	add("BranchTestMemImm", func(g *gen) {
		rc, sz := pick(g, testRCs), g.anySize()
		m, off := g.addr(int(sz))
		v := g.imm()
		g.c.name = fmt.Sprintf("BranchTestMemImm(%v, %v, %v, %#x)", rc, sz, m, v)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchTestMemImm(rc, sz, m, v, e.target(a)) }
		g.c.want = func(w *result) { w.branch(rcEval(rc, sz, w.load(off, int(sz))&uint64(v), false)) }
		g.finish()
	})
	add("BranchBit", func(g *gen) {
		x, n, set := g.reg(), uint8(g.rng.Intn(64)), g.rng.Intn(2) == 0
		g.c.name = fmt.Sprintf("BranchBit(%v, %d, %v)", x, n, set)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchBit(x, n, set, e.target(a)) }
		g.c.want = func(w *result) { w.branch((w.R[x]>>n&1 != 0) == set) }
		g.finish()
	})
	add("Set", func(g *gen) {
		c, sz, d, x, y := pick(g, allConds), g.size(), g.reg(), g.reg(), g.reg()
		g.related(x, y)
		g.c.name = fmt.Sprintf("Set(%v, %v, %v, %v, %v)", c, sz, d, x, y)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.Set(c, sz, d, x, y) }
		g.c.want = func(w *result) { w.setB(d, condEval(c, sz, w.R[x], w.R[y])) }
		g.finish()
	})
	add("SetImm", func(g *gen) {
		c, sz, d, x := pick(g, allConds), g.size(), g.reg(), g.reg()
		v := g.relatedImm(x)
		g.c.name = fmt.Sprintf("SetImm(%v, %v, %v, %v, %#x)", c, sz, d, x, v)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.SetImm(c, sz, d, x, v) }
		g.c.want = func(w *result) { w.setB(d, condEval(c, sz, w.R[x], uint64(v))) }
		g.finish()
	})
	add("Select", func(g *gen) {
		c, sz := pick(g, allConds), g.size()
		d, x, y, t, f := g.reg(), g.reg(), g.reg(), g.reg(), g.reg()
		g.related(x, y)
		g.c.name = fmt.Sprintf("Select(%v, %v, %v, %v, %v, %v, %v)", c, sz, d, x, y, t, f)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.Select(c, sz, d, x, y, t, f) }
		g.c.want = func(w *result) {
			if condEval(c, sz, w.R[x], w.R[y]) {
				w.setR(d, w.R[t])
			} else {
				w.setR(d, w.R[f])
			}
		}
		g.finish()
	})
	return ops
}

func memOps() []opGen {
	var ops []opGen
	add := func(name string, f func(g *gen)) { ops = append(ops, opGen{name, f}) }

	add("Load", func(g *gen) {
		sz := g.anySize()
		m, off := g.addr(int(sz))
		d := g.reg()
		g.c.name = fmt.Sprintf("Load(%v, %v, %v)", sz, d, m)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.Load(sz, d, m) }
		g.c.want = func(w *result) { w.setR(d, w.load(off, int(sz))) }
		g.finish()
	})
	add("LoadSigned", func(g *gen) {
		sz := pick(g, []masm.Size{masm.W8, masm.W16, masm.W32})
		m, off := g.addr(int(sz))
		d := g.reg()
		g.c.name = fmt.Sprintf("LoadSigned(%v, %v, %v)", sz, d, m)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.LoadSigned(sz, d, m) }
		g.c.want = func(w *result) { w.setR(d, sext(sz, w.load(off, int(sz)))) }
		g.finish()
	})
	add("Store", func(g *gen) {
		sz := g.anySize()
		m, off := g.addr(int(sz))
		s := g.reg()
		g.c.name = fmt.Sprintf("Store(%v, %v, %v)", sz, m, s)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.Store(sz, m, s) }
		g.c.want = func(w *result) { w.store(off, int(sz), w.R[s]) }
		g.finish()
	})
	add("StoreImm", func(g *gen) {
		sz := g.anySize()
		m, off := g.addr(int(sz))
		v := g.imm()
		g.c.name = fmt.Sprintf("StoreImm(%v, %v, %#x)", sz, m, v)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.StoreImm(sz, m, v) }
		g.c.want = func(w *result) { w.store(off, int(sz), uint64(v)) }
		g.finish()
	})
	add("LoadPair", func(g *gen) {
		m, off := g.addr(16)
		d0 := g.reg()
		d1 := g.regNot(d0)
		g.c.name = fmt.Sprintf("LoadPair(%v, %v, %v)", d0, d1, m)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.LoadPair(d0, d1, m) }
		g.c.want = func(w *result) { w.setR(d0, w.load(off, 8)); w.setR(d1, w.load(off+8, 8)) }
		g.finish()
	})
	add("StorePair", func(g *gen) {
		m, off := g.addr(16)
		s0, s1 := g.reg(), g.reg()
		g.c.name = fmt.Sprintf("StorePair(%v, %v, %v)", m, s0, s1)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.StorePair(m, s0, s1) }
		g.c.want = func(w *result) { w.store(off, 8, w.R[s0]); w.store(off+8, 8, w.R[s1]) }
		g.finish()
	})
	add("Copy16", func(g *gen) {
		dm, doff := g.addr(16)
		sm, soff := g.addr(16)
		g.c.name = fmt.Sprintf("Copy16(%v, %v)", dm, sm)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.Copy16(dm, sm) }
		g.c.want = func(w *result) {
			x, y := w.load(soff, 8), w.load(soff+8, 8)
			w.store(doff, 8, x)
			w.store(doff+8, 8, y)
		}
		g.finish()
	})
	add("Lea", func(g *gen) {
		d, b := g.reg(), g.reg()
		x := masm.NoReg
		scale := uint8(1)
		if g.rng.Intn(2) == 0 {
			x = g.reg()
			scale = pick(g, []uint8{1, 2, 4, 8})
		}
		m := masm.Addr{Base: b, Index: x, Scale: scale, Disp: g.disp()}
		g.c.name = fmt.Sprintf("Lea(%v, %v)", d, m)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.Lea(d, m) }
		g.c.want = func(w *result) {
			v := w.R[b] + uint64(int64(m.Disp))
			if x != masm.NoReg {
				v += w.R[x] * uint64(scale)
			}
			w.setR(d, v)
		}
		g.finish()
	})
	add("LoadDouble", func(g *gen) {
		m, off := g.addr(8)
		f := g.freg()
		g.c.name = fmt.Sprintf("LoadDouble(%v, %v)", f, m)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.LoadDouble(f, m) }
		g.c.want = func(w *result) { w.setBits(f, w.load(off, 8)) }
		g.finish()
	})
	add("StoreDouble", func(g *gen) {
		m, off := g.addr(8)
		f := g.freg()
		g.c.name = fmt.Sprintf("StoreDouble(%v, %v)", m, f)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.StoreDouble(m, f) }
		g.c.want = func(w *result) { w.store(off, 8, w.bits(f)) }
		g.finish()
	})
	return ops
}

type fbinop struct {
	name string
	emit func(a masm.Assembler, d, x, y masm.FReg)
	f    func(x, y float64) float64
}

//go:noinline
func fadd(x, y float64) float64 { return x + y }

//go:noinline
func fsub(x, y float64) float64 { return x - y }

//go:noinline
func fmul(x, y float64) float64 { return x * y }

//go:noinline
func fdiv(x, y float64) float64 { return x / y }

var fbinops = []fbinop{
	{"AddDouble", masm.Assembler.AddDouble, fadd},
	{"SubDouble", masm.Assembler.SubDouble, fsub},
	{"MulDouble", masm.Assembler.MulDouble, fmul},
	{"DivDouble", masm.Assembler.DivDouble, fdiv},
}

var allFConds = func() []masm.FCond {
	var cs []masm.FCond
	for c := masm.FCond(0); c <= masm.FUnordered; c++ {
		cs = append(cs, c)
	}
	return cs
}()

func floatOps() []opGen {
	var ops []opGen
	add := func(name string, f func(g *gen)) { ops = append(ops, opGen{name, f}) }

	add("MoveDouble", func(g *gen) {
		d, s := g.freg(), g.freg()
		g.c.name = fmt.Sprintf("MoveDouble(%v, %v)", d, s)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.MoveDouble(d, s) }
		g.c.want = func(w *result) { w.setBits(d, w.bits(s)) }
		g.finish()
	})
	add("MoveDoubleImm", func(g *gen) {
		d, v := g.freg(), g.fval()
		if g.rng.Intn(4) == 0 {
			v = math.Float64bits(float64(g.rng.Intn(64)-32) / 8) // arm64 fmov immediates
		}
		g.c.name = fmt.Sprintf("MoveDoubleImm(%v, %#x)", d, v)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.MoveDoubleImm(d, math.Float64frombits(v)) }
		g.c.want = func(w *result) { w.setBits(d, v) }
		g.finish()
	})
	add("MoveBitsToDouble", func(g *gen) {
		d, s := g.freg(), g.reg()
		g.c.name = fmt.Sprintf("MoveBitsToDouble(%v, %v)", d, s)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.MoveBitsToDouble(d, s) }
		g.c.want = func(w *result) { w.setBits(d, w.R[s]) }
		g.finish()
	})
	add("MoveDoubleToBits", func(g *gen) {
		d, s := g.reg(), g.freg()
		g.c.name = fmt.Sprintf("MoveDoubleToBits(%v, %v)", d, s)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.MoveDoubleToBits(d, s) }
		g.c.want = func(w *result) { w.setR(d, w.bits(s)) }
		g.finish()
	})
	for _, op := range fbinops {
		add(op.name, func(g *gen) {
			d, x, y := g.freg(), g.freg(), g.freg()
			g.c.looseNaN = true
			g.c.name = fmt.Sprintf("%s(%v, %v, %v)", op.name, d, x, y)
			g.c.emit = func(a masm.Assembler, e *ectx) { op.emit(a, d, x, y) }
			g.c.want = func(w *result) { w.setF(d, op.f(w.f(x), w.f(y))) }
			g.finish()
		})
	}
	add("SqrtDouble", func(g *gen) {
		d, x := g.freg(), g.freg()
		g.c.looseNaN = true
		g.c.name = fmt.Sprintf("SqrtDouble(%v, %v)", d, x)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.SqrtDouble(d, x) }
		g.c.want = func(w *result) { w.setF(d, math.Sqrt(w.f(x))) }
		g.finish()
	})
	add("NegDouble", func(g *gen) {
		d, x := g.freg(), g.freg()
		g.c.name = fmt.Sprintf("NegDouble(%v, %v)", d, x)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.NegDouble(d, x) }
		g.c.want = func(w *result) { w.setBits(d, w.bits(x)^1<<63) }
		g.finish()
	})
	add("AbsDouble", func(g *gen) {
		d, x := g.freg(), g.freg()
		g.c.name = fmt.Sprintf("AbsDouble(%v, %v)", d, x)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.AbsDouble(d, x) }
		g.c.want = func(w *result) { w.setBits(d, w.bits(x)&^(1<<63)) }
		g.finish()
	})
	add("BranchDouble", func(g *gen) {
		c, x, y := pick(g, allFConds), g.freg(), g.freg()
		if x != y && g.rng.Intn(4) == 0 {
			g.c.in.F[y] = g.c.in.F[x]
		}
		g.c.name = fmt.Sprintf("BranchDouble(%v, %v, %v)", c, x, y)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchDouble(c, x, y, e.target(a)) }
		g.c.want = func(w *result) { w.branch(c.Eval(w.f(x), w.f(y))) }
		g.finish()
	})
	add("SetDouble", func(g *gen) {
		c, d, x, y := pick(g, allFConds), g.reg(), g.freg(), g.freg()
		if x != y && g.rng.Intn(4) == 0 {
			g.c.in.F[y] = g.c.in.F[x]
		}
		g.c.name = fmt.Sprintf("SetDouble(%v, %v, %v, %v)", c, d, x, y)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.SetDouble(c, d, x, y) }
		g.c.want = func(w *result) { w.setB(d, c.Eval(w.f(x), w.f(y))) }
		g.finish()
	})
	add("ConvertInt32ToDouble", func(g *gen) {
		d, s := g.freg(), g.reg()
		g.c.name = fmt.Sprintf("ConvertInt32ToDouble(%v, %v)", d, s)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.ConvertInt32ToDouble(d, s) }
		g.c.want = func(w *result) { w.setF(d, float64(int32(w.R[s]))) }
		g.finish()
	})
	add("ConvertUint32ToDouble", func(g *gen) {
		d, s := g.freg(), g.reg()
		g.c.name = fmt.Sprintf("ConvertUint32ToDouble(%v, %v)", d, s)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.ConvertUint32ToDouble(d, s) }
		g.c.want = func(w *result) { w.setF(d, float64(uint32(w.R[s]))) }
		g.finish()
	})
	add("ConvertInt64ToDouble", func(g *gen) {
		d, s := g.freg(), g.reg()
		g.c.name = fmt.Sprintf("ConvertInt64ToDouble(%v, %v)", d, s)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.ConvertInt64ToDouble(d, s) }
		g.c.want = func(w *result) { w.setF(d, float64(int64(w.R[s]))) }
		g.finish()
	})
	add("BranchConvertDoubleToInt32", func(g *gen) {
		d, s, nz := g.reg(), g.freg(), g.rng.Intn(2) == 0
		g.c.name = fmt.Sprintf("BranchConvertDoubleToInt32(%v, %v, negZeroFails %v)", d, s, nz)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchConvertDoubleToInt32(d, s, e.target(a), nz) }
		g.c.want = func(w *result) {
			x := w.f(s)
			if x != x || x < math.MinInt32 || x > math.MaxInt32 || x != math.Trunc(x) || (nz && x == 0 && math.Signbit(x)) {
				w.taken()
				return
			}
			w.setR(d, uint64(uint32(int32(x))))
		}
		g.finish()
	})
	add("BranchTruncateDoubleToInt32", func(g *gen) {
		d, s := g.reg(), g.freg()
		g.c.name = fmt.Sprintf("BranchTruncateDoubleToInt32(%v, %v)", d, s)
		g.c.emit = func(a masm.Assembler, e *ectx) { a.BranchTruncateDoubleToInt32(d, s, e.target(a)) }
		g.c.want = func(w *result) {
			x := w.f(s)
			switch {
			case x != x:
				w.setR(d, 0)
			case math.Abs(x) >= 1<<63:
				w.taken()
			default:
				w.setR(d, uint64(uint32(int64(x))))
			}
		}
		g.c.alt = func(w *result) {
			// The other allowed NaN behaviour: branch to fail.
			if x := w.f(s); x != x {
				w.taken()
				return
			}
			g.c.want(w)
		}
		g.finish()
	})
	return ops
}
