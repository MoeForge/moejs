package opt

import (
	"math"

	"github.com/MoeForge/moejs/bytecode"
)

// regSet is a set of bytecode registers.
type regSet [4]uint64

func (s *regSet) add(r int)     { s[r>>6] |= 1 << (r & 63) }
func (s *regSet) del(r int)     { s[r>>6] &^= 1 << (r & 63) }
func (s regSet) has(r int) bool { return s[r>>6]&(1<<(r&63)) != 0 }
func (s regSet) union(t regSet) regSet {
	return regSet{s[0] | t[0], s[1] | t[1], s[2] | t[2], s[3] | t[3]}
}
func (s regSet) minus(t regSet) regSet {
	return regSet{s[0] &^ t[0], s[1] &^ t[1], s[2] &^ t[2], s[3] &^ t[3]}
}
func (s regSet) empty() bool { return s == regSet{} }

// each calls f for every register of s in increasing order.
func (s regSet) each(f func(r int)) {
	for w := 0; w < 4; w++ {
		x := s[w]
		for x != 0 {
			b := 0
			for x&(1<<b) == 0 {
				b++
			}
			f(w*64 + b)
			x &^= 1 << b
		}
	}
}

// regRW returns the registers the instruction reads and writes, in a
// function of nregs registers. For an instruction of an op this tier does
// not model, reads is every register the instruction names (an
// over-approximation, safe for liveness). writes is every register the
// instruction may write (bytecode.RegisterWrites, or every register it
// names for an op without a known layout), and for a CallOverlap call
// every register from R[A+2] up, which the callee's frame takes: the
// constants at a pc (constantsAt) and the registers a region writes back
// rest on it. The extra names are all registers the instruction reads (an
// instruction writes only registers of its RegisterSpans), or registers
// dead after it (an overlapping call's), so liveness loses nothing to them.
func regRW(in *insn, nregs int) (reads, writes regSet) {
	a, b, c := int(bytecode.DecodeA(in.w)), int(bytecode.DecodeB(in.w)), int(bytecode.DecodeC(in.w))
	x := in.x[0]
	switch in.op {
	case bytecode.LoadInt, bytecode.LoadConst, bytecode.LoadUndef, bytecode.LoadNull, bytecode.LoadTrue,
		bytecode.LoadFalse, bytecode.LoadHole, bytecode.LoadThis, bytecode.CoerceThis, bytecode.LoadCallee, bytecode.NewObject,
		bytecode.NewArray, bytecode.Closure, bytecode.GetGlobal, bytecode.GetGlobalOrUndef, bytecode.GetTemplate,
		bytecode.NewRegExp, bytecode.LoadNewTarget, bytecode.LoadHome, bytecode.NewArrayK, bytecode.GetEnv,
		bytecode.GetEnv0, bytecode.GetEnv1, bytecode.GetEnv2, bytecode.GetEnvW, bytecode.GetEnvChk,
		bytecode.GetEnvChkW, bytecode.ImportMeta, bytecode.NewPrivateName:
		writes.add(a)
	case bytecode.Move, bytecode.Inc, bytecode.Dec, bytecode.Neg, bytecode.Plus, bytecode.Not, bytecode.BitNot,
		bytecode.ToNumeric, bytecode.ToStr, bytecode.Typeof, bytecode.GetLen, bytecode.GetProp, bytecode.ToObject,
		bytecode.ToPropertyKey, bytecode.GetProtoOf, bytecode.DelProp, bytecode.ArgsLen, bytecode.WithGet:
		reads.add(b)
		writes.add(a)
	case bytecode.PostInc, bytecode.PostDec:
		reads.add(b)
		writes.add(a)
		writes.add(b)
	case bytecode.Add, bytecode.Sub, bytecode.Mul, bytecode.Div, bytecode.Mod, bytecode.Exp, bytecode.BitAnd,
		bytecode.BitOr, bytecode.BitXor, bytecode.Shl, bytecode.Shr, bytecode.UShr, bytecode.Eq, bytecode.Ne,
		bytecode.StrictEq, bytecode.StrictNe, bytecode.Lt, bytecode.Le, bytecode.Gt, bytecode.Ge, bytecode.GetElem,
		bytecode.InstanceOf, bytecode.In, bytecode.Concat, bytecode.DelElem, bytecode.GetPrivate, bytecode.InPrivate,
		bytecode.ArgsGet:
		reads.add(b)
		reads.add(c)
		writes.add(a)
	case bytecode.AddImm, bytecode.SubImm, bytecode.TypeofIs:
		reads.add(b)
		writes.add(a)
	case bytecode.GetElemInc:
		reads.add(b)
		reads.add(c)
		writes.add(a)
		writes.add(c)
	case bytecode.GetElemRef:
		reads.add(b)
		reads.add(int(uint8(x)))
		writes.add(a)
		writes.add(c)
	case bytecode.SetProp, bytecode.SetPropSloppy, bytecode.DefineField, bytecode.ArrayPush, bytecode.SetProto, bytecode.SetHome:
		reads.add(a)
		reads.add(b)
	case bytecode.SetElem, bytecode.SetElemSloppy, bytecode.DefineElem, bytecode.DefineMethod, bytecode.SetPrivate, bytecode.DefPrivate:
		reads.add(a)
		reads.add(b)
		reads.add(c)
	case bytecode.SetEnv, bytecode.SetEnvW, bytecode.SetGlobal, bytecode.SetGlobalSloppy, bytecode.Throw,
		bytecode.Ret, bytecode.CheckTDZ, bytecode.RequireObjectCoercible, bytecode.InitGlobal, bytecode.SetGlobalVar:
		reads.add(a)
	case bytecode.Jmp, bytecode.RetUndef, bytecode.PushEnv, bytecode.PopEnv, bytecode.CopyEnv, bytecode.ThrowError:
	case bytecode.JmpT, bytecode.JmpF, bytecode.JmpNullish, bytecode.JmpNotNullish, bytecode.JmpNotUndef,
		bytecode.JmpTypeofIs, bytecode.JmpTypeofNot, bytecode.JmpStrictEqK, bytecode.JmpStrictNeK, bytecode.JmpCaseK,
		bytecode.JmpLtI, bytecode.JmpLeI, bytecode.JmpGtI, bytecode.JmpGeI, bytecode.JmpNLtI, bytecode.JmpNLeI,
		bytecode.JmpNGtI, bytecode.JmpNGeI, bytecode.JmpStrictEqI, bytecode.JmpStrictNeI:
		reads.add(a)
	case bytecode.JmpLt, bytecode.JmpLe, bytecode.JmpGt, bytecode.JmpGe, bytecode.JmpNLt, bytecode.JmpNLe,
		bytecode.JmpNGt, bytecode.JmpNGe:
		reads.add(a)
		if x < bytecode.EnvOperand {
			reads.add(int(uint8(x)))
		}
	case bytecode.JmpStrictEq, bytecode.JmpStrictNe:
		reads.add(a)
		reads.add(int(uint8(x)))
	case bytecode.UndefRange:
		for i := 0; i < b; i++ {
			writes.add(a + i)
		}
	case bytecode.Call, bytecode.New:
		// The callee, this (but for New's and a plain call's) and the
		// arguments are read; the result is written to R[A]. With
		// CallOverlap the callee's frame takes the registers from R[A+2]
		// up, which are dead after (the compiler proved it): no write is
		// recorded for them, which keeps them live only when a later read
		// exists, and the verifier says none does.
		reads.add(a)
		if in.op == bytecode.Call && c&bytecode.CallUndefThis == 0 {
			reads.add(a + 1)
		}
		for i := 0; i < b; i++ {
			reads.add(a + 2 + i)
		}
		writes.add(a)
	case bytecode.NewObjectLit:
		for i := 0; i < c; i++ {
			reads.add(b + i)
		}
		writes.add(a)
	default:
		bytecode.RegisterSpans(in.op, in.w, x, func(r, k int) {
			for i := 0; i < k; i++ {
				reads.add(r + i)
			}
		})
	}
	known := bytecode.RegisterWrites(in.op, in.w, x, func(r, k int, _ bytecode.RegKind) {
		for i := 0; i < k; i++ {
			writes.add(r + i)
		}
	})
	if !known {
		bytecode.RegisterSpans(in.op, in.w, x, func(r, k int) {
			for i := 0; i < k; i++ {
				writes.add(r + i)
			}
		})
	}
	if (in.op == bytecode.Call || in.op == bytecode.New) && c&bytecode.CallOverlap != 0 {
		for r := a + 2; r < nregs && r < 256; r++ {
			writes.add(r)
		}
	}
	return
}

// liveness computes the live-in registers of every instruction of g: the
// registers read on some path from the instruction before being written.
// An instruction inside a protected range may throw before it writes (an
// exit there may throw in the baseline): what its handlers read is live
// before it.
func (g *cfg) liveness() []regSet {
	n := len(g.ins)
	live := make([]regSet, n)
	for changed := true; changed; {
		changed = false
		for i := n - 1; i >= 0; i-- {
			var out regSet
			for _, s := range g.succ[i] {
				out = out.union(live[s])
			}
			in := g.reads[i].union(out.minus(g.writes[i]))
			for _, e := range g.excOf(i) {
				in = in.union(live[e.to])
			}
			if in != live[i] {
				live[i] = in
				changed = true
			}
		}
	}
	return live
}

// --- type lattice ---

// join of two types: int32 and double join to double; anything else that
// differs joins to any (boxed).
func join(a, b Type) Type {
	switch {
	case a == TUnknown:
		return b
	case b == TUnknown:
		return a
	case a == b:
		return a
	case a.isNumber() && b.isNumber():
		return TDouble
	}
	return TAny
}

// kindType is the type a value whose observed kinds are k is speculated
// to have.
func kindType(k Kinds) Type {
	switch {
	case k == 0:
		return TUnknown
	case k.Only(KInt32):
		return TInt32
	case k.Only(KNumber):
		return TDouble
	case k.Only(KBool):
		return TBool
	case k.Only(KObject | KArray | KTypedArray | KFunction):
		return TObject
	}
	return TAny
}

// --- constants at a pc ---

// constState is the lattice of a register's reaching definitions.
type constState struct {
	state uint8 // 0 top (no definition reaches), 1 constant, 2 varying
	val   float64
}

func (c constState) meet(d constState) constState {
	switch {
	case c.state == 0:
		return d
	case d.state == 0:
		return c
	case c.state == 1 && d.state == 1 && (c.val == d.val && (c.val != 0 || math.Signbit(c.val) == math.Signbit(d.val))):
		return c
	}
	return constState{state: 2}
}

// constantsAt returns the registers that hold the same number constant
// (a LoadInt or a numeric LoadConst) on every path from the function's
// entry to pc, with its value. Every register is varying at the entry
// (parameters and uninitialized registers), so only registers every
// path redefines count. Functions above constAnalysisMax instructions
// get none.
func (g *cfg) constantsAt(pc int) map[int]float64 {
	out := map[int]float64{}
	n := len(g.ins)
	target := -1
	if pc >= 0 && pc < len(g.index) {
		target = g.index[pc]
	}
	if n == 0 || n > constAnalysisMax || target < 0 {
		return out
	}
	// in[i*w:(i+1)*w]: the state of the w registers before instruction
	// i. States are kept per instruction since blocks are not explicit
	// here; the bound and the width (the function's registers, not 256)
	// keep the table small: it is made for every compile, refused ones
	// included.
	w := max(int(g.fn.NumRegs), 1)
	in := make([]constState, n*w)
	at := func(i int) []constState { return in[i*w : (i+1)*w : (i+1)*w] }
	for r := range at(0) {
		at(0)[r] = constState{state: 2}
	}
	work := []int{0}
	queued := make([]bool, n)
	queued[0] = true
	flow := func(s int, st []constState) {
		changed := false
		ins := at(s)
		for r := range st {
			m := ins[r].meet(st[r])
			if m != ins[r] {
				ins[r] = m
				changed = true
			}
		}
		if changed && !queued[s] {
			queued[s] = true
			work = append(work, s)
		}
	}
	vary := func(st []constState, r int) {
		if r < w {
			st[r] = constState{state: 2}
		}
	}
	set := func(st []constState, r int, c constState) {
		if r < w {
			st[r] = c
		}
	}
	cur := make([]constState, w)
	st := make([]constState, w)
	hs := make([]constState, w)
	for len(work) > 0 {
		i := work[0]
		work = work[1:]
		queued[i] = false
		copy(cur, at(i))
		ins := &g.ins[i]
		g.writes[i].each(func(r int) { vary(cur, r) })
		switch ins.op {
		case bytecode.LoadInt:
			set(cur, int(bytecode.DecodeA(ins.w)), constState{state: 1, val: float64(bytecode.DecodeSBx(ins.w))})
		case bytecode.LoadConst:
			if k := g.fn.Consts[bytecode.DecodeBx(ins.w)]; k.Kind == bytecode.ConstNumber {
				set(cur, int(bytecode.DecodeA(ins.w)), constState{state: 1, val: k.Num})
			}
		}
		for _, s := range g.succ[i] {
			flow(s, cur)
		}
		// A handler sees the state before the instruction or after it
		// (it may throw before its writes or after), and the registers
		// the unwinding writes are varying (otherwise code reached only
		// through a handler looks dead, and its writes keep a constant).
		if exc := g.excOf(i); len(exc) > 0 {
			copy(st, at(i))
			for r := range st {
				st[r] = st[r].meet(cur[r])
			}
			for _, e := range exc {
				copy(hs, st)
				e.sets.each(func(r int) { vary(hs, r) })
				flow(e.to, hs)
			}
		}
	}
	for r, c := range at(target) {
		if c.state == 1 {
			out[r] = c.val
		}
	}
	return out
}

const constAnalysisMax = 1024
