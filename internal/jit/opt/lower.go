package opt

import (
	"math"

	"github.com/MoeForge/moejs/bytecode"
)

// lower lowers the instruction at c to IR. It reports whether the block
// ended (a terminator was emitted).
func (b *builder) lower(c *cur) (bool, error) {
	in := c.in
	a, bb, cc := int(bytecode.DecodeA(in.w)), int(bytecode.DecodeB(in.w)), int(bytecode.DecodeC(in.w))
	pc := in.pc
	switch in.op {
	// --- loads and moves ---
	case bytecode.LoadInt:
		b.write(c, a, b.constI(c, int32(bytecode.DecodeSBx(in.w))))
	case bytecode.LoadConst:
		k := b.fn.Consts[bytecode.DecodeBx(in.w)]
		switch k.Kind {
		case bytecode.ConstNumber:
			if i, ok := bytecode.ImmediateOperand(k.Num); ok {
				b.write(c, a, b.constI(c, i))
			} else {
				b.write(c, a, b.constD(c, k.Num))
			}
		case bytecode.ConstUndefined:
			b.storeBox(c, a, b.opts.Layout.BitsUndefined)
		case bytecode.ConstNull:
			b.storeBox(c, a, b.opts.Layout.BitsNull)
		default:
			return b.unsupported(c)
		}
	case bytecode.LoadUndef:
		b.storeBox(c, a, b.opts.Layout.BitsUndefined)
	case bytecode.LoadNull:
		b.storeBox(c, a, b.opts.Layout.BitsNull)
	case bytecode.LoadTrue:
		b.storeBox(c, a, b.opts.Layout.BitsTrue)
	case bytecode.LoadFalse:
		b.storeBox(c, a, b.opts.Layout.BitsFalse)
	case bytecode.Move:
		v := b.read(c, bb)
		b.write(c, a, v)
	case bytecode.UndefRange:
		if b.inl == nil {
			return b.unsupported(c)
		}
		for r := a; r < a+bb; r++ {
			b.inlineConstBox(c, r, b.opts.Layout.BitsUndefined)
		}

	// --- arithmetic ---
	case bytecode.Add, bytecode.Sub, bytecode.Mul, bytecode.Div, bytecode.Mod:
		x, y := b.number(c, bb), b.number(c, cc)
		if x == nil || y == nil {
			return b.unsupported(c)
		}
		v := b.arith(c, in.op, x, y)
		if v == nil {
			return b.unsupported(c)
		}
		b.write(c, a, v)
	case bytecode.AddImm, bytecode.SubImm:
		x := b.number(c, bb)
		if x == nil {
			return b.unsupported(c)
		}
		imm := int32(int8(cc))
		op := bytecode.Add
		if in.op == bytecode.SubImm {
			op = bytecode.Sub
		}
		b.write(c, a, b.arith(c, op, x, b.constI(c, imm)))
	case bytecode.Inc, bytecode.Dec:
		x := b.number(c, bb)
		if x == nil {
			return b.unsupported(c)
		}
		op := bytecode.Add
		if in.op == bytecode.Dec {
			op = bytecode.Sub
		}
		b.write(c, a, b.arith(c, op, x, b.constI(c, 1)))
	case bytecode.PostInc, bytecode.PostDec:
		x := b.number(c, bb)
		if x == nil {
			return b.unsupported(c)
		}
		op := bytecode.Add
		if in.op == bytecode.PostDec {
			op = bytecode.Sub
		}
		nv := b.arith(c, op, x, b.constI(c, 1))
		// A: the old value (a number already); B: the new.
		b.write(c, a, b.reuse(c, x))
		b.write(c, bb, nv)
	case bytecode.Neg:
		x := b.number(c, bb)
		if x == nil {
			return b.unsupported(c)
		}
		if x.Type == TInt32 && b.resultType(pc, TInt32) == TInt32 {
			v := b.emit(c, OpNegI, TInt32, x)
			b.guard(c, v, ExitOverflow, pc)
			b.write(c, a, v)
		} else {
			b.write(c, a, b.emit(c, OpNegD, TDouble, b.toDouble(c, x)))
		}
	case bytecode.Plus, bytecode.ToNumeric:
		x := b.number(c, bb)
		if x == nil {
			return b.unsupported(c)
		}
		b.write(c, a, b.reuse(c, x))

	// --- bitwise ---
	case bytecode.BitAnd, bytecode.BitOr, bytecode.BitXor, bytecode.Shl, bytecode.Shr, bytecode.UShr:
		x, y := b.number(c, bb), b.number(c, cc)
		if x == nil || y == nil {
			return b.unsupported(c)
		}
		xi, yi := b.toInt32(c, x), b.toInt32(c, y)
		var v *Value
		switch in.op {
		case bytecode.BitAnd:
			v = b.emit(c, OpAnd, TInt32, xi, yi)
		case bytecode.BitOr:
			v = b.emit(c, OpOr, TInt32, xi, yi)
		case bytecode.BitXor:
			v = b.emit(c, OpXor, TInt32, xi, yi)
		case bytecode.Shl:
			v = b.emit(c, OpShl, TInt32, xi, yi)
		case bytecode.Shr:
			v = b.emit(c, OpShr, TInt32, xi, yi)
		case bytecode.UShr:
			if b.resultType(pc, TInt32) == TInt32 {
				v = b.emit(c, OpUShr, TInt32, xi, yi)
				v.Imm = 1
				b.guard(c, v, ExitOverflow, pc)
			} else {
				v = b.emit(c, OpUShr, TDouble, xi, yi)
			}
		}
		b.write(c, a, v)
	case bytecode.BitNot:
		x := b.number(c, bb)
		if x == nil {
			return b.unsupported(c)
		}
		b.write(c, a, b.emit(c, OpNot, TInt32, b.toInt32(c, x)))

	// --- comparison to a value ---
	case bytecode.Lt, bytecode.Le, bytecode.Gt, bytecode.Ge:
		x, y := b.number(c, bb), b.number(c, cc)
		if x == nil || y == nil {
			return b.unsupported(c)
		}
		b.write(c, a, b.compare(c, condOf(in.op-bytecode.Lt), x, y))
	case bytecode.StrictEq, bytecode.StrictNe, bytecode.Eq, bytecode.Ne:
		x, y := b.read(c, bb), b.read(c, cc)
		cond := CondEq
		if in.op == bytecode.StrictNe || in.op == bytecode.Ne {
			cond = CondNe
		}
		v := b.equality(c, cond, x, y, bb, cc)
		if v == nil {
			return b.unsupported(c)
		}
		b.write(c, a, v)
	case bytecode.Not:
		x := b.boolean(c, bb)
		if x == nil {
			return b.unsupported(c)
		}
		b.write(c, a, b.emit(c, OpNotB, TBool, x))

	// --- jumps ---
	case bytecode.Jmp:
		t := bytecode.JumpTarget(pc, in.w)
		b.emit(c, OpJump, TNone)
		b.jumpTo(c, t)
		return true, nil
	case bytecode.JmpT, bytecode.JmpF:
		x := b.read(c, a)
		var cond *Value
		switch x.Type {
		case TBool:
			cond = x
		case TInt32:
			cond = b.emit(c, OpCmpI, TBool, x, b.constI(c, 0))
			cond.Cond = CondNe
		case TObject:
			cond = b.emit(c, OpConstI, TBool)
			cond.Imm = 1
		case TAny:
			cond = b.boolean(c, a)
		default:
			return b.unsupported(c)
		}
		if cond == nil {
			return b.unsupported(c)
		}
		t := bytecode.JumpTarget(pc, in.w)
		if in.op == bytecode.JmpT {
			b.branch(c, cond, t, in.next)
		} else {
			b.branch(c, cond, in.next, t)
		}
		return true, nil
	case bytecode.JmpLt, bytecode.JmpLe, bytecode.JmpGt, bytecode.JmpGe, bytecode.JmpNLt, bytecode.JmpNLe, bytecode.JmpNGt, bytecode.JmpNGe:
		k := in.op - bytecode.JmpLt
		x := b.number(c, a)
		var y *Value
		if in.x[0] >= bytecode.EnvOperand {
			y = b.envNumber(c, int(uint8(in.x[0]>>8)))
		} else {
			y = b.number(c, int(uint8(in.x[0])))
		}
		if x == nil || y == nil {
			return b.unsupported(c)
		}
		return b.compareBranch(c, k, x, y)
	case bytecode.JmpLtI, bytecode.JmpLeI, bytecode.JmpGtI, bytecode.JmpGeI, bytecode.JmpNLtI, bytecode.JmpNLeI, bytecode.JmpNGtI, bytecode.JmpNGeI:
		k := in.op - bytecode.JmpLtI
		x := b.number(c, a)
		if x == nil {
			return b.unsupported(c)
		}
		return b.compareBranch(c, k, x, b.constI(c, int32(in.x[0])))
	case bytecode.JmpStrictEq, bytecode.JmpStrictNe:
		x, y := b.read(c, a), b.read(c, int(uint8(in.x[0])))
		cond := CondEq
		if in.op == bytecode.JmpStrictNe {
			cond = CondNe
		}
		v := b.equality(c, cond, x, y, a, int(uint8(in.x[0])))
		if v == nil {
			return b.unsupported(c)
		}
		b.branch(c, v, bytecode.JumpTarget(pc, in.w), in.next)
		return true, nil
	case bytecode.JmpStrictEqI, bytecode.JmpStrictNeI:
		x := b.number(c, a)
		if x == nil {
			return b.unsupported(c)
		}
		cond := CondEq
		if in.op == bytecode.JmpStrictNeI {
			cond = CondNe
		}
		v := b.compare(c, cond, x, b.constI(c, int32(in.x[0])))
		b.branch(c, v, bytecode.JumpTarget(pc, in.w), in.next)
		return true, nil
	case bytecode.JmpStrictEqK, bytecode.JmpStrictNeK:
		k := b.fn.Consts[in.x[0]]
		var bits uint64
		switch k.Kind {
		case bytecode.ConstNull:
			bits = b.opts.Layout.BitsNull
		case bytecode.ConstUndefined:
			bits = b.opts.Layout.BitsUndefined
		default:
			return b.unsupported(c)
		}
		x := b.read(c, a)
		var v *Value
		switch x.Type {
		case TAny:
			v = b.emit(c, OpCmpBoxK, TBool, x)
			v.Bits = bits
			v.Cond = CondEq
		case TInt32, TDouble, TBool:
			// A number or boolean is never null or undefined.
			v = b.emit(c, OpConstI, TBool)
			v.Imm = 0
		case TObject:
			// An object: the loaded pointer is never nil... but a slot
			// of type object came from a guard that rejected null. False.
			v = b.emit(c, OpConstI, TBool)
			v.Imm = 0
		default:
			return b.unsupported(c)
		}
		t := bytecode.JumpTarget(pc, in.w)
		if in.op == bytecode.JmpStrictEqK {
			b.branch(c, v, t, in.next)
		} else {
			b.branch(c, v, in.next, t)
		}
		return true, nil
	case bytecode.JmpNullish, bytecode.JmpNotNullish, bytecode.JmpNotUndef:
		x := b.read(c, a)
		var v *Value
		switch x.Type {
		case TAny:
			if in.op == bytecode.JmpNotUndef {
				v = b.emit(c, OpIsUndef, TBool, x)
			} else {
				v = b.emit(c, OpIsNullish, TBool, x)
			}
		case TInt32, TDouble, TBool, TObject:
			v = b.emit(c, OpConstI, TBool)
		default:
			return b.unsupported(c)
		}
		t := bytecode.JumpTarget(pc, in.w)
		if in.op == bytecode.JmpNullish {
			b.branch(c, v, t, in.next)
		} else {
			b.branch(c, v, in.next, t)
		}
		return true, nil

	// --- elements ---
	case bytecode.GetElem:
		return b.getElem(c, a, bb, cc, false)
	case bytecode.GetElemInc:
		return b.getElem(c, a, bb, cc, true)
	case bytecode.GetElemRef:
		// GetElem of the key R[X], which R[C] gets too (the key of the
		// compound assignment's SetElem): a number key, unconverted.
		return b.getElemRef(c, a, bb, cc, int(uint8(in.x[0])))
	case bytecode.SetElem:
		return b.setElem(c, a, bb, cc)
	case bytecode.GetLen:
		o := b.object(c, bb)
		if o == nil {
			return b.unsupported(c)
		}
		if b.fb.Site(pc).Kinds[1].Only(KArray) {
			h := b.hoistArray(c, bb, o)
			var v *Value
			if h != nil {
				v = b.emit(c, OpArrayLen, TInt32, o)
			} else {
				v = b.emit(c, OpArrayLen, TInt32, o)
				b.guard(c, v, ExitGuardKind, pc)
			}
			b.write(c, a, v)
			return false, nil
		}
		return b.unsupported(c)

	// --- properties ---
	case bytecode.GetGlobal, bytecode.GetGlobalOrUndef:
		return b.getGlobal(c, a, in.x[0])
	case bytecode.SetGlobal:
		return b.setGlobal(c, a, in.x[0])
	case bytecode.GetProp:
		return b.getProp(c, a, bb, in.x[0])
	case bytecode.SetProp:
		return b.setProp(c, a, bb, in.x[0])

	// --- environments ---
	case bytecode.GetEnv0, bytecode.GetEnv1, bytecode.GetEnv2, bytecode.GetEnv:
		depth := 0
		switch in.op {
		case bytecode.GetEnv1:
			depth = 1
		case bytecode.GetEnv2:
			depth = 2
		case bytecode.GetEnv:
			depth = bb
		}
		return b.getEnv(c, a, depth, cc)
	case bytecode.SetEnv:
		return b.setEnv(c, a, bb, cc)

	case bytecode.LoadThis, bytecode.CoerceThis:
		if b.inl == nil {
			return b.frameThis(c, a)
		}
		return b.inlineThis(c, a)

	// --- calls and allocation ---
	case bytecode.Call:
		return b.call(c, a, bb, cc)
	case bytecode.New:
		return b.construct(c, a, bb, cc)
	case bytecode.NewObjectLit:
		return b.newObjectLit(c, a, bb, cc, in.x[0])
	case bytecode.NewObject:
		return b.newObject(c, a, int(bytecode.DecodeBx(in.w)))

	// --- function regions ---
	case bytecode.Ret, bytecode.RetUndef:
		if b.inl != nil {
			return b.inlineRet(c, in.op, a)
		}
		if b.rs.Loop {
			return b.unsupported(c)
		}
		// Box the result into its slot and leave to the baseline's Ret.
		if in.op == bytecode.Ret {
			v := b.read(c, a)
			b.materialize(c, a, v)
		}
		b.exitTo(c, pc, ExitEnd)
		return true, nil

	default:
		return b.unsupported(c)
	}
	return false, nil
}

// unsupported ends the block with an exit to the baseline at the
// instruction: the region covers the code up to here.
func (b *builder) unsupported(c *cur) (bool, error) {
	if s := b.inl; s != nil {
		if b.fb.Site(c.in.pc).Count == 0 {
			// An instruction the callee's recorded frames never ran
			// (the other arm of a branch, which has no feedback): an
			// exit to the caller's Call, as a guard's, before any
			// effect of the callee (checkInlined). A region killed by
			// it has the engine record more of the callee's frames.
			b.exitTo(c, c.in.pc, ExitCold).cold = b.fn
			return true, nil
		}
		// Inside an inlined callee: the call is not inlined (built
		// again as a call, CompileRegion).
		return true, &inlineFailure{pc: s.callPC}
	}
	if b.cut == nil {
		b.cut = &cutAt{op: c.in.op, pc: c.in.pc}
	}
	b.exitTo(c, c.in.pc, ExitEnd)
	return true, nil
}

// cutAt is the first instruction a region's build ended at (unsupported),
// which the refusal names when the loop's back edge was not reached.
type cutAt struct {
	op bytecode.Op
	pc int
}

// storeBox writes the boxed constant bits into register r's slot.
func (b *builder) storeBox(c *cur, r int, bits uint64) {
	if b.inl != nil {
		b.inlineConstBox(c, r, bits)
		return
	}
	v := b.emit(c, OpStoreBox, TAny)
	v.Bits = bits
	v.Reg = r
	b.def(c, r, v)
}

// reuse returns v for a write to another register: a typed value can be
// shared (the allocator keeps it in one machine register; both registers
// are written back from it at an exit).
func (b *builder) reuse(c *cur, v *Value) *Value { return v }

// materialize makes sure the value of register r is in its frame slot
// (boxed) at this point.
func (b *builder) materialize(c *cur, r int, v *Value) {
	switch v.Type {
	case TInt32:
		x := b.emit(c, OpBoxI, TAny, v)
		x.Reg = b.vr(r)
		b.def(c, r, x)
	case TDouble:
		x := b.emit(c, OpBoxD, TAny, v)
		x.Reg = b.vr(r)
		b.def(c, r, x)
	case TObject:
		x := b.emit(c, OpBoxObj, TAny, v)
		x.Reg = b.vr(r)
		b.def(c, r, x)
	case TBool:
		x := b.emit(c, OpBoxBool, TAny, v)
		x.Reg = b.vr(r)
		b.def(c, r, x)
	case TAny:
		if v.Reg != b.vr(r) {
			x := b.emit(c, OpCopySlot, TAny, v)
			x.Reg = b.vr(r)
			b.def(c, r, x)
		}
	}
}

// toInt32 converts a number to an int32 with ToInt32 semantics.
func (b *builder) toInt32(c *cur, v *Value) *Value {
	if v.Type == TInt32 {
		return v
	}
	if v.Op == OpConstD {
		f := math.Float64frombits(v.Bits)
		if i, ok := bytecode.ImmediateOperand(f); ok {
			return b.constI(c, i)
		}
	}
	d := b.emit(c, OpD2I, TInt32, v)
	b.guard(c, d, ExitGuardKind, c.in.pc)
	return d
}

// arith lowers a binary arithmetic op on two numbers.
func (b *builder) arith(c *cur, op bytecode.Op, x, y *Value) *Value {
	pc := c.in.pc
	both := x.Type == TInt32 && y.Type == TInt32
	switch op {
	case bytecode.Add, bytecode.Sub, bytecode.Mul:
		if both && b.resultType(pc, TInt32) == TInt32 {
			iop := map[bytecode.Op]IROp{bytecode.Add: OpAddI, bytecode.Sub: OpSubI, bytecode.Mul: OpMulI}[op]
			v := b.emit(c, iop, TInt32, x, y)
			b.guard(c, v, ExitOverflow, pc)
			return v
		}
		dop := map[bytecode.Op]IROp{bytecode.Add: OpAddD, bytecode.Sub: OpSubD, bytecode.Mul: OpMulD}[op]
		v := b.emit(c, dop, TDouble, b.toDouble(c, x), b.toDouble(c, y))
		return b.narrow(c, v)
	case bytecode.Div:
		v := b.emit(c, OpDivD, TDouble, b.toDouble(c, x), b.toDouble(c, y))
		return b.narrow(c, v)
	case bytecode.Mod:
		if both {
			v := b.emit(c, OpModI, TInt32, x, y)
			b.guard(c, v, ExitGuardKind, pc)
			return v
		}
	}
	return nil
}

// narrow converts a double result to an int32 when the site only ever
// saw int32 results (an exact conversion under a guard).
func (b *builder) narrow(c *cur, v *Value) *Value {
	if b.resultType(c.in.pc, TDouble) == TInt32 {
		// A widened loop header takes the counter as a double even
		// when the increment only produced int32s during profiling.
		// Keep the double across the back edge instead of guarding an
		// exact conversion and immediately converting back.
		if b.inl == nil && b.headers[c.in.next] {
			r := bytecode.DecodeA(c.in.w)
			if c.in.op == bytecode.PostInc || c.in.op == bytecode.PostDec {
				r = bytecode.DecodeB(c.in.w)
			}
			if b.spec[r] == TDouble {
				return v
			}
		}
		d := b.emit(c, OpD2IX, TInt32, v)
		b.guard(c, d, ExitGuardKind, c.in.pc)
		return d
	}
	return v
}

func condOf(k bytecode.Op) Cond {
	return [...]Cond{CondLt, CondLe, CondGt, CondGe}[k&3]
}

// compare lowers a numeric comparison to a boolean.
func (b *builder) compare(c *cur, cond Cond, x, y *Value) *Value {
	if x.Type == TInt32 && y.Type == TInt32 {
		v := b.emit(c, OpCmpI, TBool, x, y)
		v.Cond = cond
		return v
	}
	v := b.emit(c, OpCmpD, TBool, b.toDouble(c, x), b.toDouble(c, y))
	v.Cond = cond
	return v
}

// compareBranch lowers JmpLt .. JmpNGe (k = op - JmpLt): the first four
// jump when the comparison holds, the N forms when it does not.
func (b *builder) compareBranch(c *cur, k bytecode.Op, x, y *Value) (bool, error) {
	in := c.in
	cond := condOf(k)
	t := bytecode.JumpTarget(in.pc, in.w)
	v := b.compare(c, cond, x, y)
	if k < 4 {
		b.branch(c, v, t, in.next)
	} else {
		b.branch(c, v, in.next, t)
	}
	return true, nil
}

// equality lowers a strict or loose equality of two values by their
// types: numbers by value, objects by identity, mixed number/object as
// false (strict) only. Loose equality between different types exits.
func (b *builder) equality(c *cur, cond Cond, x, y *Value, rx, ry int) *Value {
	strict := c.in.op == bytecode.StrictEq || c.in.op == bytecode.StrictNe || c.in.op == bytecode.JmpStrictEq || c.in.op == bytecode.JmpStrictNe
	switch {
	case x.Type.isNumber() && y.Type.isNumber():
		return b.compare(c, cond, x, y)
	case x.Type == TObject && y.Type == TObject:
		v := b.emit(c, OpCmpObj, TBool, x, y)
		v.Cond = cond
		return v
	case x.Type == TBool && y.Type == TBool:
		v := b.emit(c, OpCmpI, TBool, x, y)
		v.Cond = cond
		return v
	case strict && x.Type != TAny && y.Type != TAny && x.Type != y.Type && !(x.Type.isNumber() && y.Type.isNumber()):
		v := b.emit(c, OpConstI, TBool)
		if cond == CondNe {
			v.Imm = 1
		}
		return v
	case x.Type == TAny && y.Type != TAny:
		// Unbox x to y's type under a guard (the site saw that kind).
		if y.Type.isNumber() {
			if nx := b.number(c, rx); nx != nil {
				return b.compare(c, cond, nx, y)
			}
		}
		if y.Type == TObject {
			if ox := b.object(c, rx); ox != nil {
				v := b.emit(c, OpCmpObj, TBool, ox, y)
				v.Cond = cond
				return v
			}
		}
	case y.Type == TAny && x.Type != TAny:
		if x.Type.isNumber() {
			if ny := b.number(c, ry); ny != nil {
				return b.compare(c, cond, x, ny)
			}
		}
		if x.Type == TObject {
			if oy := b.object(c, ry); oy != nil {
				v := b.emit(c, OpCmpObj, TBool, x, oy)
				v.Cond = cond
				return v
			}
		}
	case x.Type == TAny && y.Type == TAny:
		// Both unknown: by the speculated kinds of the registers.
		if b.specAt(rx).isNumber() && b.specAt(ry).isNumber() {
			nx, ny := b.number(c, rx), b.number(c, ry)
			if nx != nil && ny != nil {
				return b.compare(c, cond, nx, ny)
			}
		}
		if b.specAt(rx) == TObject && b.specAt(ry) == TObject {
			ox, oy := b.object(c, rx), b.object(c, ry)
			if ox != nil && oy != nil {
				v := b.emit(c, OpCmpObj, TBool, ox, oy)
				v.Cond = cond
				return v
			}
		}
	}
	return nil
}

// --- elements ---

// hoistArray returns the hoisted element base and length of the array in
// register r, computing them in the entry block when r is loop-invariant
// in the region and the site's feedback says it holds a dense array; nil
// otherwise.
func (b *builder) hoistArray(c *cur, r int, o *Value) *hoist {
	if b.inl != nil {
		return nil // r is a register of an inlined callee
	}
	if h, ok := b.hoisted[r]; ok {
		return h
	}
	if b.writtenIn.has(r) || b.hasCall {
		return nil
	}
	ev := b.entryValue(r)
	if ev.Type != TObject {
		return nil
	}
	// The entry block's values go before its jump; compute there.
	e := b.entry
	base := b.f.newValue(e, OpElemBase, TPtr, ev)
	base.PC, base.Guarded, base.Reason, base.Entry = b.rs.Entry, true, ExitGuardKind, true
	ln := b.f.newValue(e, OpElemLen, TInt32, ev)
	ln.PC = b.rs.Entry
	e.Vals = append(e.Vals, base, ln)
	b.stats.Guards++
	b.stats.Hoisted++
	h := &hoist{base: base, length: ln}
	b.hoisted[r] = h
	return h
}

// hoistTyped is hoistArray for a typed array of element kind elem.
func (b *builder) hoistTyped(c *cur, r int, elem uint8) *hoist {
	if b.inl != nil {
		return nil
	}
	if h, ok := b.hoisted[r]; ok {
		return h
	}
	if b.writtenIn.has(r) || b.hasCall {
		return nil
	}
	ev := b.entryValue(r)
	if ev.Type != TObject {
		return nil
	}
	e := b.entry
	base := b.f.newValue(e, OpTABase, TPtr, ev)
	base.Imm = int32(elem)
	base.PC, base.Guarded, base.Reason, base.Entry = b.rs.Entry, true, ExitGuardKind, true
	ln := b.f.newValue(e, OpTALen, TInt32, ev)
	ln.Imm = int32(elem)
	ln.PC = b.rs.Entry
	e.Vals = append(e.Vals, base, ln)
	b.stats.Guards++
	b.stats.Hoisted++
	h := &hoist{base: base, length: ln, typed: true, elem: elem}
	b.hoisted[r] = h
	return h
}

// elemAccess returns the base and length values for the array in
// register r (hoisted when possible, else computed here under guards)
// and whether it is a typed array.
func (b *builder) elemAccess(c *cur, r int, o *Value, k Kinds, elem uint8) (base, length *Value, typed bool, ok bool) {
	pc := c.in.pc
	switch {
	case k.Only(KArray):
		if h := b.hoistArray(c, r, o); h != nil && !h.typed {
			return h.base, h.length, false, true
		}
		base = b.emit(c, OpElemBase, TPtr, o)
		b.guard(c, base, ExitGuardKind, pc)
		length = b.emit(c, OpElemLen, TInt32, o)
		return base, length, false, true
	case k.Only(KTypedArray) && elem != ElemPoly && elem <= ElemFloat64 && elem != ElemFloat16:
		if h := b.hoistTyped(c, r, elem); h != nil && h.typed && h.elem == elem {
			return h.base, h.length, true, true
		}
		base = b.emit(c, OpTABase, TPtr, o)
		base.Imm = int32(elem)
		b.guard(c, base, ExitGuardKind, pc)
		length = b.emit(c, OpTALen, TInt32, o)
		length.Imm = int32(elem)
		return base, length, true, true
	}
	return nil, nil, false, false
}

// index returns the key in register r as an int32 index.
func (b *builder) index(c *cur, r int) *Value {
	k := b.read(c, r)
	switch k.Type {
	case TInt32:
		return k
	case TDouble:
		v := b.emit(c, OpD2IX, TInt32, k)
		b.guard(c, v, ExitGuardKind, c.in.pc)
		return v
	case TAny:
		v := b.emit(c, OpUnboxI, TInt32, k)
		v.Reg = b.vr(r)
		b.guard(c, v, ExitGuardKind, c.in.pc)
		b.def(c, r, v)
		return v
	}
	return nil
}

// taType is the IR type of an element of a typed array of kind elem.
func taType(elem uint8) Type {
	switch elem {
	case ElemInt8, ElemUint8, ElemUint8Clamped, ElemInt16, ElemUint16, ElemInt32:
		return TInt32
	}
	return TDouble
}

func (b *builder) getElem(c *cur, a, bb, cc int, inc bool) (bool, error) {
	return b.getElemTo(c, a, bb, cc, inc, -1)
}

func (b *builder) getElemRef(c *cur, a, bb, cc, x int) (bool, error) {
	return b.getElemTo(c, a, bb, x, false, cc)
}

// getElemTo lowers GetElem A B C (the key in R[C]) or GetElemInc; with
// ref >= 0, a GetElemRef whose key also goes to R[ref], before the
// element goes to R[A] (as the interpreter writes them), after every
// guard.
func (b *builder) getElemTo(c *cur, a, bb, cc int, inc bool, ref int) (bool, error) {
	pc := c.in.pc
	s := b.fb.Site(pc)
	o := b.object(c, bb)
	if o == nil {
		return b.unsupported(c)
	}
	var idx *Value
	var nk *Value
	if inc {
		// Inc C C first: an int32 index stays one (the site's result kind
		// is the element's, not the index's). The register is written
		// after the access: an exit inside it restores the old index,
		// since the baseline runs the whole instruction again.
		k := b.number(c, cc)
		if k == nil {
			return b.unsupported(c)
		}
		if k.Type == TInt32 {
			nk = b.emit(c, OpAddI, TInt32, k, b.constI(c, 1))
			b.guard(c, nk, ExitOverflow, pc)
			idx = nk
		} else {
			nk = b.emit(c, OpAddD, TDouble, k, b.constD(c, 1))
			idx = b.emit(c, OpD2IX, TInt32, nk)
			b.guard(c, idx, ExitGuardKind, pc)
		}
	} else {
		idx = b.index(c, cc)
		if idx == nil {
			return b.unsupported(c)
		}
	}
	base, length, typed, ok := b.elemAccess(c, bb, o, s.Kinds[1], s.Elem)
	if !ok {
		return b.unsupported(c)
	}
	// Bounds: uint(idx) < length.
	chk := b.emit(c, OpCmpI, TBool, idx, length)
	chk.Cond = CondLt // unsigned in the emitter: Imm 1
	chk.Imm = 1
	b.guard(c, chk, ExitBounds, pc)
	var v *Value
	if typed {
		t := taType(s.Elem)
		v = b.emit(c, OpLoadTA, t, base, idx)
		v.Imm = int32(s.Elem)
		if t == TDouble && b.resultType(pc, TDouble) == TInt32 {
			v = b.narrow(c, v)
		}
	} else {
		switch b.resultType(pc, TAny) {
		case TInt32:
			v = b.emit(c, OpLoadElemI, TInt32, base, idx)
			b.guard(c, v, ExitBounds, pc)
		case TDouble:
			v = b.emit(c, OpLoadElemD, TDouble, base, idx)
			b.guard(c, v, ExitBounds, pc)
		default:
			if kindType(s.Kinds[0]) == TObject {
				// Only objects seen: the object itself, so that an
				// inlined callee may return it (no boxed value in a
				// callee's register); a hole or another value exits.
				v = b.emit(c, OpLoadElemObj, TObject, base, idx)
				b.guard(c, v, ExitGuardKind, pc)
				break
			}
			v = b.emit(c, OpLoadElemBox, TAny, base, idx)
			v.Reg = b.vr(a)
			b.guard(c, v, ExitBounds, pc)
		}
	}
	if inc {
		b.write(c, cc, nk)
	}
	if ref >= 0 {
		b.write(c, ref, b.read(c, cc))
	}
	b.write(c, a, v)
	return false, nil
}

func (b *builder) setElem(c *cur, a, bb, cc int) (bool, error) {
	pc := c.in.pc
	s := b.fb.Site(pc)
	o := b.object(c, a)
	if o == nil {
		return b.unsupported(c)
	}
	idx := b.index(c, bb)
	if idx == nil {
		return b.unsupported(c)
	}
	base, length, typed, ok := b.elemAccess(c, a, o, s.Kinds[1], s.Elem)
	if !ok {
		return b.unsupported(c)
	}
	chk := b.emit(c, OpCmpI, TBool, idx, length)
	chk.Cond = CondLt
	chk.Imm = 1
	b.guard(c, chk, ExitBounds, pc)
	v := b.read(c, cc)
	if typed {
		t := taType(s.Elem)
		var x *Value
		// A Uint32Array element loads as a double (it may not fit an
		// int32), but stores as an int32: ToUint32 and ToInt32 store the
		// same 32 bits, and OpStoreTA stores ElemUint32 from a general
		// register.
		if t == TInt32 || s.Elem == ElemUint32 {
			n := b.number(c, cc)
			if n == nil {
				return b.unsupported(c)
			}
			x = b.toInt32(c, n)
		} else {
			n := b.number(c, cc)
			if n == nil {
				return b.unsupported(c)
			}
			x = b.toDouble(c, n)
		}
		st := b.emit(c, OpStoreTA, TNone, base, idx, x)
		st.Imm = int32(s.Elem)
		return false, nil
	}
	// A dense array: the store needs the array's storage to be writable
	// (ElemBase guarded ClassArray and the flags); the old element must
	// not be a hole.
	var st *Value
	switch v.Type {
	case TInt32:
		st = b.emit(c, OpStoreElemI, TNone, base, idx, v)
	case TDouble:
		st = b.emit(c, OpStoreElemD, TNone, base, idx, v)
	case TBool:
		st = b.emit(c, OpStoreElemBox, TNone, base, idx, b.boxed(c, cc, v))
	case TObject:
		st = b.emit(c, OpStoreElemBox, TNone, base, idx, b.boxed(c, cc, v))
	default:
		st = b.emit(c, OpStoreElemBox, TNone, base, idx, v)
	}
	b.guard(c, st, ExitBarrier, pc)
	return false, nil
}

// boxed returns a TAny value for v, the value of register r: the slot
// after boxing v into it.
func (b *builder) boxed(c *cur, r int, v *Value) *Value {
	if v.Type == TAny {
		return v
	}
	var x *Value
	switch v.Type {
	case TInt32:
		x = b.emit(c, OpBoxI, TAny, v)
	case TDouble:
		x = b.emit(c, OpBoxD, TAny, v)
	case TObject:
		x = b.emit(c, OpBoxObj, TAny, v)
	case TBool:
		x = b.emit(c, OpBoxBool, TAny, v)
	}
	x.Reg = b.vr(r)
	return x
}

// --- properties ---

// global returns the realm's global object, once per block (cse merges
// the rest).
// frameThis lowers LoadThis and CoerceThis A of the region's own frame:
// the this its record holds (Conv.This). CoerceThis's is an object, under
// a guard: the baseline coerces any other this (undefined to the global
// object, a primitive to its wrapper). LoadThis's is an object too when
// its site saw objects only, else the value boxed.
func (b *builder) frameThis(c *cur, r int) (bool, error) {
	if !b.opts.Conv.This.Supported {
		return b.unsupported(c)
	}
	pc := c.in.pc
	if c.in.op == bytecode.CoerceThis || kindType(b.fb.Site(pc).Kinds[0]) == TObject {
		v := b.emit(c, OpThisObj, TObject)
		b.guard(c, v, ExitGuardKind, pc)
		b.write(c, r, v)
		return false, nil
	}
	v := b.emit(c, OpThisBox, TAny)
	v.Reg = b.vr(r)
	b.write(c, r, v)
	return false, nil
}

func (b *builder) global(c *cur) *Value {
	return b.emit(c, OpGlobal, TObject)
}

// getGlobal lowers GetGlobal A +X (and GetGlobalOrUndef, whose difference
// is on the miss path): the global object's inline cache, as GetProp's.
func (b *builder) getGlobal(c *cur, a int, x uint32) (bool, error) {
	if b.opts.Conv.Global < 0 {
		return b.unsupported(c)
	}
	pc := c.in.pc
	s := b.fb.Site(pc)
	g := b.global(c)
	ic := b.emit(c, OpICGuard, TPtr, b.icArgs(g)...)
	ic.Imm = int32(x >> 16)
	ic.prop = b.propName(x)
	b.guard(c, ic, ExitShape, pc)
	b.write(c, a, b.loadProp(c, a, ic, kindType(s.Kinds[0])))
	return false, nil
}

// setGlobal lowers SetGlobal A +X: a store into the global object's own
// slot through its inline cache.
func (b *builder) setGlobal(c *cur, a int, x uint32) (bool, error) {
	if b.opts.Conv.Global < 0 {
		return b.unsupported(c)
	}
	pc := c.in.pc
	g := b.global(c)
	ic := b.emit(c, OpICGuard, TPtr, b.icArgs(g)...)
	ic.Imm = int32(x >> 16)
	ic.prop = b.propName(x)
	ic.Bits = 1 // the holder is the receiver
	b.guard(c, ic, ExitShape, pc)
	b.storeProp(c, ic, a)
	return false, nil
}

// propName returns the number of the property whose name the constant
// of the X word x (name:16 | ic:16) is, 1 up; 0 when it is not a string
// constant. The numbers are the region's: an inlined callee's constants
// are its own, so the name itself is the key.
func (b *builder) propName(x uint32) int32 {
	k := int(bytecode.ExtraLo(x))
	if k >= len(b.fn.Consts) || b.fn.Consts[k].Kind != bytecode.ConstString {
		return 0
	}
	name := b.fn.Consts[k].Str
	if b.props == nil {
		b.props = map[string]int32{}
	}
	n, ok := b.props[name]
	if !ok {
		n = int32(len(b.props) + 1)
		b.props[name] = n
	}
	return n
}

// loadProp loads the property whose slot address ic holds as type t
// (boxed into a's slot for any other type).
func (b *builder) loadProp(c *cur, a int, ic *Value, t Type) *Value {
	pc := c.in.pc
	var v *Value
	switch t {
	case TInt32:
		v = b.emit(c, OpLoadPropI, TInt32, ic.Args[0], ic)
		b.guard(c, v, ExitGuardKind, pc)
	case TDouble:
		v = b.emit(c, OpLoadPropD, TDouble, ic.Args[0], ic)
		b.guard(c, v, ExitGuardKind, pc)
	case TObject:
		v = b.emit(c, OpLoadPropObj, TObject, ic.Args[0], ic)
		b.guard(c, v, ExitGuardKind, pc)
	default:
		v = b.emit(c, OpLoadPropBox, TAny, ic.Args[0], ic)
		v.Reg = b.vr(a)
	}
	return v
}

// storeProp stores register r's value into the slot whose address ic
// holds.
func (b *builder) storeProp(c *cur, ic *Value, r int) {
	v := b.read(c, r)
	o := ic.Args[0]
	var st *Value
	switch v.Type {
	case TInt32:
		st = b.emit(c, OpStorePropI, TNone, o, ic, v)
	case TDouble:
		st = b.emit(c, OpStorePropD, TNone, o, ic, v)
	case TObject:
		st = b.emit(c, OpStorePropObj, TNone, o, ic, v)
	case TBool:
		st = b.emit(c, OpStorePropBox, TNone, o, ic, b.boxed(c, r, v))
	default:
		st = b.emit(c, OpStorePropBox, TNone, o, ic, v)
	}
	b.guard(c, st, ExitBarrier, c.in.pc)
}

func (b *builder) getProp(c *cur, a, bb int, x uint32) (bool, error) {
	pc := c.in.pc
	s := b.fb.Site(pc)
	if !s.Kinds[1].Only(KObject | KArray | KFunction) {
		return b.unsupported(c)
	}
	o := b.object(c, bb)
	if o == nil {
		return b.unsupported(c)
	}
	ic := b.emit(c, OpICGuard, TPtr, b.icArgs(o)...)
	ic.Imm = int32(x >> 16)
	ic.prop = b.propName(x)
	b.guard(c, ic, ExitShape, pc)
	var v *Value
	switch kindType(s.Kinds[0]) {
	case TInt32:
		v = b.emit(c, OpLoadPropI, TInt32, o, ic)
		b.guard(c, v, ExitGuardKind, pc)
	case TDouble:
		v = b.emit(c, OpLoadPropD, TDouble, o, ic)
		b.guard(c, v, ExitGuardKind, pc)
	case TObject:
		v = b.emit(c, OpLoadPropObj, TObject, o, ic)
		b.guard(c, v, ExitGuardKind, pc)
	default:
		v = b.emit(c, OpLoadPropBox, TAny, o, ic)
		v.Reg = b.vr(a)
	}
	b.write(c, a, v)
	return false, nil
}

func (b *builder) setProp(c *cur, a, bb int, x uint32) (bool, error) {
	pc := c.in.pc
	s := b.fb.Site(pc)
	if !s.Kinds[1].Only(KObject | KArray | KFunction) {
		return b.unsupported(c)
	}
	o := b.object(c, a)
	if o == nil {
		return b.unsupported(c)
	}
	ic := b.emit(c, OpICGuard, TPtr, b.icArgs(o)...)
	ic.Imm = int32(x >> 16)
	ic.prop = b.propName(x)
	ic.Bits = 1 // a store: the holder must be the receiver (depth 0)
	b.guard(c, ic, ExitShape, pc)
	v := b.read(c, bb)
	var st *Value
	switch v.Type {
	case TInt32:
		st = b.emit(c, OpStorePropI, TNone, o, ic, v)
	case TDouble:
		st = b.emit(c, OpStorePropD, TNone, o, ic, v)
	case TObject:
		st = b.emit(c, OpStorePropObj, TNone, o, ic, v)
	case TBool:
		st = b.emit(c, OpStorePropBox, TNone, o, ic, b.boxed(c, bb, v))
	default:
		st = b.emit(c, OpStorePropBox, TNone, o, ic, v)
	}
	b.guard(c, st, ExitBarrier, pc)
	return false, nil
}

// --- environments ---

// env returns the environment depth levels out from the running
// function's (nil when the region cannot reach it): the frame's, through
// the context, or an inlined callee's, its closure's environment, through
// its function object (InlineConv.Env).
func (b *builder) env(c *cur, depth int) *Value {
	if depth > 2 {
		return nil
	}
	var env *Value
	if s := b.inl; s != nil {
		if b.opts.Conv.Call.Inline.Env <= 0 {
			return nil
		}
		env = b.emit(c, OpEnv, TPtr, s.fobj)
	} else {
		if b.opts.Conv.Env < 0 {
			return nil
		}
		env = b.emit(c, OpEnv, TPtr)
	}
	env.Imm = int32(depth)
	return env
}

func (b *builder) getEnv(c *cur, a, depth, slot int) (bool, error) {
	env := b.env(c, depth)
	if env == nil {
		return b.unsupported(c)
	}
	pc := c.in.pc
	s := b.fb.Site(pc)
	var v *Value
	switch kindType(s.Kinds[0]) {
	case TInt32:
		v = b.emit(c, OpLoadEnvI, TInt32, env)
		b.guard(c, v, ExitGuardKind, pc)
	case TDouble:
		v = b.emit(c, OpLoadEnvD, TDouble, env)
		b.guard(c, v, ExitGuardKind, pc)
	case TObject:
		v = b.emit(c, OpLoadEnvObj, TObject, env)
		b.guard(c, v, ExitGuardKind, pc)
	default:
		v = b.emit(c, OpLoadEnvBox, TAny, env)
		v.Reg = b.vr(a)
	}
	v.Imm = int32(slot)
	b.write(c, a, v)
	return false, nil
}

// envNumber loads the right operand of a compare-and-branch whose X word
// is an EnvOperand (slot of env^0) as a number, under a guard of the kind
// the feedback saw in the site's second position; nil when the feedback
// saw no number there, or the environment cannot be read.
func (b *builder) envNumber(c *cur, slot int) *Value {
	var op IROp
	t := kindType(b.fb.Site(c.in.pc).Kinds[2])
	switch t {
	case TInt32:
		op = OpLoadEnvI
	case TDouble:
		op = OpLoadEnvD
	default:
		return nil
	}
	env := b.env(c, 0)
	if env == nil {
		return nil
	}
	v := b.emit(c, op, t, env)
	v.Imm = int32(slot)
	b.guard(c, v, ExitGuardKind, c.in.pc)
	return v
}

func (b *builder) setEnv(c *cur, a, depth, slot int) (bool, error) {
	env := b.env(c, depth)
	if env == nil {
		return b.unsupported(c)
	}
	pc := c.in.pc
	v := b.read(c, a)
	var st *Value
	switch v.Type {
	case TInt32:
		st = b.emit(c, OpStoreEnvI, TNone, env, v)
	case TDouble:
		st = b.emit(c, OpStoreEnvD, TNone, env, v)
	case TObject:
		st = b.emit(c, OpStoreEnvObj, TNone, env, v)
	case TBool:
		st = b.emit(c, OpStoreEnvBox, TNone, env, b.boxed(c, a, v))
	default:
		st = b.emit(c, OpStoreEnvBox, TNone, env, v)
	}
	st.Imm = int32(slot)
	b.guard(c, st, ExitBarrier, pc)
	return false, nil
}
