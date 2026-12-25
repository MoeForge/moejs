//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/masm"
)

// The arithmetic and comparison templates. run computes on any two scalars (scalarFloat: the other
// scalars read as NaNs) and keeps a result that is not a NaN; the
// templates do the same, so that a NaN result, a string, a BigInt or an
// object leaves the native path, where run's case tells a number's NaN
// from the rest: through an ExitHelper of run's own Go call for the binary
// arithmetic, Eq, Ne and InstanceOf, through the instruction's ExitOp for
// the rest. Each reads its operands before it writes R[A], which may be
// one of them.

func init() {
	for _, op := range []bytecode.Op{bytecode.Add, bytecode.Sub, bytecode.Mul, bytecode.Div} {
		jitRegister(op, jitBinaryFloat)
	}
	jitRegister(bytecode.Mod, jitMod)
	jitRegister(bytecode.AddImm, jitImm)
	jitRegister(bytecode.SubImm, jitImm)
	jitRegister(bytecode.Inc, jitImm)
	jitRegister(bytecode.Dec, jitImm)
	jitRegister(bytecode.PostInc, jitPostIncDec)
	jitRegister(bytecode.PostDec, jitPostIncDec)
	jitRegister(bytecode.Neg, jitNeg)
	jitRegister(bytecode.Plus, jitPlus)
	jitRegister(bytecode.ToNumeric, jitToNumeric)
	jitRegister(bytecode.BitNot, jitBitNot)
	for _, op := range []bytecode.Op{bytecode.BitAnd, bytecode.BitOr, bytecode.BitXor, bytecode.Shl, bytecode.Shr, bytecode.UShr} {
		jitRegister(op, jitBitwise)
	}
	for _, op := range []bytecode.Op{bytecode.Lt, bytecode.Le, bytecode.Gt, bytecode.Ge} {
		jitRegister(op, jitRelational)
	}
	jitRegister(bytecode.StrictEq, jitStrictEq)
	jitRegister(bytecode.StrictNe, jitStrictEq)
	jitRegister(bytecode.Eq, jitLooseEq)
	jitRegister(bytecode.Ne, jitLooseEq)
	jitRegister(bytecode.Not, jitNot)
	jitRegister(bytecode.TypeofIs, jitTypeofIs)
	jitRegister(bytecode.Typeof, jitTypeof)
	jitRegister(bytecode.JmpTypeofIs, jitJmpTypeof)
	jitRegister(bytecode.JmpTypeofNot, jitJmpTypeof)
	jitRegister(bytecode.InstanceOf, jitInstanceOf)
}

// jitBinaryFloat: Add, Sub, Mul, Div A B C on two scalars. The other
// operands (two strings, a NaN result, objects) finish in Go through an
// ExitHelper of run's calls (jitAddSlow, jitArithSlow) rather than the
// ExitOp.
func jitBinaryFloat(L *Lower) bool {
	m := L.A
	done := m.NewLabel()
	miss := jitArithExit(L, done)
	joGuardScalar(L, f0, L.B8(), miss)
	joGuardScalar(L, f1, L.C8(), miss)
	switch L.Op() {
	case bytecode.Add:
		m.AddDouble(f0, f0, f1)
	case bytecode.Sub:
		m.SubDouble(f0, f0, f1)
	case bytecode.Mul:
		m.MulDouble(f0, f0, f1)
	default:
		m.DivDouble(f0, f0, f1)
	}
	m.BranchDouble(masm.FUnordered, f0, f0, miss)
	joStoreNumber(L, L.A8(), f0)
	m.Bind(done)
	return true
}

// jitArithExit lets the numeric helper run without publication under a
// memory limit. Add can concatenate strings and charge their storage.
func jitArithExit(L *Lower, done masm.Label) masm.Label {
	regs := []int{L.B8(), L.C8()}
	if L.Op() == bytecode.Add {
		return L.ExitLightAt(jitAddLight, L.A8(), jitAddSlow, regs, nil, done)
	}
	s := L.lightSite(jitArithLight, L.A8(), jitExitHelper, jitArithSlow, regs, done)
	s.noCharge = true
	return L.lightExitAt(s, nil)
}

// jitAddSlow finishes Add A B C past its scalar sum, as run does: two
// strings concatenate (concatTo), anything else is Realm.Add.
func jitAddSlow(r *Realm, x *jitExit) error {
	a, b := x.In[0], x.In[1]
	var res Value
	var err error
	if a.IsString() && b.IsString() {
		err = r.concatTo(&res, a.AsString(), b.AsString())
	} else {
		res, err = r.Add(a, b)
	}
	if err == nil {
		x.SetOut(0, int(bytecode.DecodeA(x.W)), res)
	}
	return err
}

// jitAddLight is jitAddSlow's case on two primitives, as a light helper
// (jitLight): a concatenation of two strings, or Realm.Add of primitives
// whose conversions run no JavaScript and cannot throw (jitPlainPrimitive).
// It declines objects, Symbols and BigInts, and an error (a string past
// the length limit): jitAddSlow then runs and throws it.
func jitAddLight(r *Realm, _ *jitSite, a, b Value, _ uint64, _ uint32) (Value, bool) {
	if a.IsString() && b.IsString() {
		var res Value
		if r.concatTo(&res, a.AsString(), b.AsString()) != nil {
			return Value{}, false
		}
		return res, true
	}
	if !jitPlainPrimitive(a) || !jitPlainPrimitive(b) {
		return Value{}, false
	}
	res, err := r.Add(a, b)
	return res, err == nil
}

// jitPlainPrimitive reports whether v is a primitive whose ToPrimitive,
// ToString and ToNumeric run no JavaScript and throw nothing: neither an
// object nor a Symbol nor a BigInt (which mixes with a Number only by
// throwing).
func jitPlainPrimitive(v Value) bool { return !v.IsObject() && !v.IsSymbol() && !v.IsBigInt() }

// jitArithLight is jitArithSlow's case of two numbers (the template's
// NaN results, the operands it does not convert), as a light helper.
func jitArithLight(_ *Realm, s *jitSite, a, b Value, _ uint64, _ uint32) (Value, bool) {
	if !a.IsNumber() || !b.IsNumber() {
		return Value{}, false
	}
	return NumberValue(numericOp(bytecode.Op(s.w), a.AsNumber(), b.AsNumber())), true
}

// jitArithSlow finishes Sub, Mul, Div and Mod A B C past the template's
// path, as run does: two numbers give numericOp's result (run's numberOp,
// where it applies, gives the same: x - y, x * y, x / y, and Mod's int64
// remainder of two integers in [1, 2^53], which jsMod computes alike),
// anything else is coldOp's arithSlow.
func jitArithSlow(r *Realm, x *jitExit) error {
	op, a, b := bytecode.Op(x.W), x.In[0], x.In[1]
	var res Value
	if a.IsNumber() && b.IsNumber() {
		res = NumberValue(numericOp(op, a.AsNumber(), b.AsNumber()))
	} else {
		var err error
		if res, err = r.arithSlow(op, a, b); err != nil {
			return err
		}
	}
	x.SetOut(0, int(bytecode.DecodeA(x.W)), res)
	return nil
}

// jitMod: Mod A B C. run's numberOp takes two integers in [1, 2^53] and
// computes their int64 remainder, which is not negative and never -0.
// The template takes the int32 part of that range (an exact conversion
// of each, then x >= 1 and y >= 1) and leaves the rest to jitArithSlow.
func jitMod(L *Lower) bool {
	m := L.A
	done := m.NewLabel()
	miss := jitArithExit(L, done)
	joGuardScalar(L, f0, L.B8(), miss)
	joGuardScalar(L, f1, L.C8(), miss)
	m.BranchConvertDoubleToInt32(r2, f0, miss, false)
	m.BranchConvertDoubleToInt32(r3, f1, miss, false)
	m.BranchCmpImm(masm.Lt, w32, r2, 1, miss)
	m.BranchCmpImm(masm.Lt, w32, r3, 1, miss)
	m.BranchDivMod(w32, masm.NoReg, r4, r2, r3, miss)
	m.ConvertInt32ToDouble(f0, r4)
	joStoreNumber(L, L.A8(), f0)
	m.Bind(done)
	return true
}

// jitImm: AddImm and SubImm A B C (the int8 C), Inc and Dec A B: x + c
// or x - c, as run computes them (x - 0 keeps -0, x + 0 does not).
func jitImm(L *Lower) bool {
	m := L.A
	miss := L.ExitOp()
	imm, sub := 1.0, false
	switch L.Op() {
	case bytecode.AddImm:
		imm = float64(int8(L.C8()))
	case bytecode.SubImm:
		imm, sub = float64(int8(L.C8())), true
	case bytecode.Dec:
		sub = true
	}
	joGuardScalar(L, f0, L.B8(), miss)
	m.MoveDoubleImm(f1, imm)
	if sub {
		m.SubDouble(f0, f0, f1)
	} else {
		m.AddDouble(f0, f0, f1)
	}
	m.BranchDouble(masm.FUnordered, f0, f0, miss)
	joStoreNumber(L, L.A8(), f0)
	return true
}

// jitPostIncDec: PostInc and PostDec A B: R[A] = x, then R[B]'s bits
// become x ± 1 (run's order: when A is B, B's new value stays).
func jitPostIncDec(L *Lower) bool {
	m := L.A
	miss := L.ExitOp()
	a, b := L.A8(), L.B8()
	joGuardScalar(L, f0, b, miss)
	m.MoveDoubleImm(f1, 1)
	if L.Op() == bytecode.PostInc {
		m.AddDouble(f1, f0, f1)
	} else {
		m.SubDouble(f1, f0, f1)
	}
	m.BranchDouble(masm.FUnordered, f1, f1, miss)
	joStoreNumber(L, a, f0)
	m.StoreDouble(L.Reg(b, 1), f1)
	return true
}

// jitNeg: Neg A B of a number (coldOp's NumberValue(-x): the sign of a
// NaN flipped, then folded back to the canonical NaN).
func jitNeg(L *Lower) bool {
	m := L.A
	miss := L.ExitOp()
	joGuardNumber(L, r0, r1, L.B8(), miss)
	m.MoveBitsToDouble(f0, r0)
	m.NegDouble(f0, f0)
	joStoreNumberValue(L, L.A8(), f0)
	return true
}

// jitPlus: Plus A B of a number copies it.
func jitPlus(L *Lower) bool {
	miss := L.ExitOp()
	joGuardNumber(L, r0, r1, L.B8(), miss)
	L.StoreScalar(L.A8(), r0)
	return true
}

// jitToNumeric: ToNumeric A B of a number is NumberValue of it.
func jitToNumeric(L *Lower) bool {
	miss := L.ExitOp()
	joGuardNumber(L, r0, r1, L.B8(), miss)
	L.A.MoveBitsToDouble(f0, r0)
	joStoreNumberValue(L, L.A8(), f0)
	return true
}

// joToInt32 loads register i, a number, into dst as ToInt32 of it
// (ToInt32Float; zero-extended), and branches to miss for any other value
// and for the numbers whose truncation the hardware does not give (NaN on
// amd64, infinities, |x| >= 2^63), which Go converts.
func joToInt32(L *Lower, dst masm.Reg, i int, miss masm.Label) {
	joGuardNumber(L, dst, r8, i, miss)
	L.A.MoveBitsToDouble(f2, dst)
	L.A.BranchTruncateDoubleToInt32(dst, f2, miss)
}

// jitBitNot: BitNot A B of a number: IntValue(^ToInt32(x)).
func jitBitNot(L *Lower) bool {
	m := L.A
	miss := L.ExitOp()
	joToInt32(L, r0, L.B8(), miss)
	m.Not(w32, r0, r0)
	m.ConvertInt32ToDouble(f0, r0)
	joStoreNumber(L, L.A8(), f0)
	return true
}

// jitBitwise: BitAnd, BitOr, BitXor, Shl, Shr, UShr A B C of two numbers:
// run's two paths, int32 operands (bitwiseInt32) and other numbers
// (bitwiseOp, ToInt32 of each), give ToInt32 of each operand, which the
// template computes for every number the hardware truncates. Shift counts
// are taken modulo 32 by the W32 shifts, as b&31.
func jitBitwise(L *Lower) bool {
	m := L.A
	miss := L.ExitOp()
	joToInt32(L, r0, L.B8(), miss)
	joToInt32(L, r2, L.C8(), miss)
	switch L.Op() {
	case bytecode.BitAnd:
		m.And(w32, r0, r0, r2)
	case bytecode.BitOr:
		m.Or(w32, r0, r0, r2)
	case bytecode.BitXor:
		m.Xor(w32, r0, r0, r2)
	case bytecode.Shl:
		m.Shl(w32, r0, r0, r2)
	case bytecode.Shr:
		m.Sar(w32, r0, r0, r2)
	default:
		m.Shr(w32, r0, r0, r2)
		m.ConvertUint32ToDouble(f0, r0)
		joStoreNumber(L, L.A8(), f0)
		return true
	}
	m.ConvertInt32ToDouble(f0, r0)
	joStoreNumber(L, L.A8(), f0)
	return true
}

// jitRelational: Lt, Le, Gt, Ge A B C on two scalars. An unordered pair
// (a NaN, or another scalar, which reads as one) is the ExitOp's: run
// sends it to coldOp when the comparison fails, which it always does
// unordered. Any other pair is two numbers, and the comparison's result
// is stored without a branch.
func jitRelational(L *Lower) bool {
	m := L.A
	miss := L.ExitOp()
	joGuardScalar(L, f0, L.B8(), miss)
	joGuardScalar(L, f1, L.C8(), miss)
	var c masm.FCond
	switch L.Op() {
	case bytecode.Lt:
		c = masm.FLt
	case bytecode.Le:
		c = masm.FLe
	case bytecode.Gt:
		c = masm.FGt
	default:
		c = masm.FGe
	}
	m.BranchDouble(masm.FUnordered, f0, f1, miss)
	m.SetDouble(c, r5, f0, f1)
	joStoreBool(L, L.A8(), r5)
	return true
}

// joNumbers branches to notNum unless both ptr:bits pairs are numbers,
// and otherwise loads them into f0 and f1. Clobbers tmp.
func joNumbers(L *Lower, xp, xb, yp, yb, tmp masm.Reg, notNum masm.Label) {
	m := L.A
	m.BranchCmpImm(masm.Ne, w64, xp, 0, notNum)
	m.BranchCmpImm(masm.Ne, w64, yp, 0, notNum)
	m.ShrImm(w64, tmp, xb, 48)
	m.BranchCmpImm(masm.Eq, w64, tmp, int64(reservedPrefix>>48), notNum)
	m.ShrImm(w64, tmp, yb, 48)
	m.BranchCmpImm(masm.Eq, w64, tmp, int64(reservedPrefix>>48), notNum)
	m.MoveBitsToDouble(f0, xb)
	m.MoveBitsToDouble(f1, yb)
}

// joBranchContent branches to l when bits is the tag of a string or a
// BigInt, whose sameness with a value of other storage compares contents
// (sameNonNumber), which Go does.
func joBranchContent(L *Lower, bits masm.Reg, l masm.Label) {
	L.A.BranchCmpImm(masm.Eq, w64, bits, int64(tagString), l)
	L.A.BranchCmpImm(masm.Eq, w64, bits, int64(tagBigInt), l)
}

// jitStrictEq: StrictEq and StrictNe A B C. Two numbers compare by value
// (NaN unequal, -0 equal to +0); other values by identity: different bits,
// or the same pointer, decide. Two strings or BigInts of different
// storage are the ExitOp's; any other pair of the same tag with different
// pointers differs.
func jitStrictEq(L *Lower) bool {
	m := L.A
	miss := L.ExitOp()
	eqOp := L.Op() == bytecode.StrictEq
	notNum, store := m.NewLabel(), m.NewLabel()
	L.LoadReg(r0, r1, L.B8())
	L.LoadReg(r2, r3, L.C8())
	joNumbers(L, r0, r1, r2, r3, r4, notNum)
	if eqOp {
		m.SetDouble(masm.FEq, r5, f0, f1)
	} else {
		m.SetDouble(masm.FNeOrUnordered, r5, f0, f1)
	}
	m.Bind(store)
	joStoreBool(L, L.A8(), r5)
	m.Defer(func() {
		m.Bind(notNum)
		differ, same := m.NewLabel(), m.NewLabel()
		m.BranchCmp(masm.Ne, w64, r1, r3, differ)
		m.BranchCmp(masm.Eq, w64, r0, r2, same)
		joBranchContent(L, r1, miss)
		m.Bind(differ)
		joSetEq(L, r5, false, eqOp)
		m.Jump(store)
		m.Bind(same)
		joSetEq(L, r5, true, eqOp)
		m.Jump(store)
	})
	return true
}

// joSetEq sets dst to the result of an equality op (eqOp: Eq or StrictEq,
// else the Ne forms) whose operands are equal or not.
func joSetEq(L *Lower, dst masm.Reg, equal, eqOp bool) {
	v := int64(0)
	if equal == eqOp {
		v = 1
	}
	L.A.MoveImm(dst, v)
}

// jitLooseEq: Eq and Ne A B C. Two numbers compare by value; a value and
// itself (the same bits and pointer) are equal; two values of the same
// pointer tag with different pointers compare as StrictEq's (in Go for
// strings and BigInts); undefined and null are equal to each other and
// to nothing else; every other pair converts, in Go: LooseEquals through
// an ExitHelper (coldOp's call; for two strings or BigInts it compares
// them as run's sameIs does).
func jitLooseEq(L *Lower) bool {
	m := L.A
	done := m.NewLabel()
	miss := L.ExitHelperAt(jitLooseEqSlow, []int{L.B8(), L.C8()}, nil, done)
	eqOp := L.Op() == bytecode.Eq
	notNum, store, differ := m.NewLabel(), m.NewLabel(), m.NewLabel()
	L.LoadReg(r0, r1, L.B8())
	L.LoadReg(r2, r3, L.C8())
	joNumbers(L, r0, r1, r2, r3, r4, notNum)
	if eqOp {
		m.SetDouble(masm.FEq, r5, f0, f1)
	} else {
		m.SetDouble(masm.FNeOrUnordered, r5, f0, f1)
	}
	m.Bind(store)
	joStoreBool(L, L.A8(), r5)
	m.Bind(done)
	m.Defer(func() {
		// run: if bits differ or either pointer is nil, equal only when
		// bits and pointer are the same (else coldOp converts); two
		// pointers of the same tag compare as sameIs.
		m.Bind(notNum)
		same, unequal := m.NewLabel(), m.NewLabel()
		m.BranchCmp(masm.Ne, w64, r1, r3, differ)
		m.BranchCmp(masm.Eq, w64, r0, r2, same)
		m.BranchCmpImm(masm.Eq, w64, r0, 0, miss)
		m.BranchCmpImm(masm.Eq, w64, r2, 0, miss)
		joBranchContent(L, r1, miss)
		m.Bind(unequal)
		joSetEq(L, r5, false, eqOp)
		m.Jump(store)
		m.Bind(same)
		joSetEq(L, r5, true, eqOp)
		m.Jump(store)

		// Different bits, not two numbers: LooseEquals takes undefined
		// and null as equal to each other and to nothing else (no case
		// of its switch converts either: a boolean becomes a number,
		// which neither equals). The rest is the helper's.
		xNul := m.NewLabel()
		m.Bind(differ)
		joBranchNullish(L, r0, r1, r4, xNul)
		joBranchNullish(L, r2, r3, r4, unequal)
		m.Jump(miss)
		m.Bind(xNul)
		joBranchNullish(L, r2, r3, r4, same)
		m.Jump(unequal)
	})
	return true
}

// joBranchNullish branches to l when ptr:bits is undefined or null (no
// pointer, and the bits are bitsUndefined or bitsNull, which differ in the
// low bit only). Clobbers tmp.
func joBranchNullish(L *Lower, ptr, bits, tmp masm.Reg, l masm.Label) {
	m := L.A
	no := m.NewLabel()
	m.BranchCmpImm(masm.Ne, w64, ptr, 0, no)
	m.OrImm(w64, tmp, bits, 1)
	m.BranchCmpImm(masm.Eq, w64, tmp, int64(bitsNull), l)
	m.Bind(no)
}

var _ [0]struct{} = [bitsNull - bitsUndefined - 1]struct{}{}
var _ [0]struct{} = [bitsUndefined & 1]struct{}{}

// jitLooseEqSlow finishes Eq and Ne A B C past the template's paths:
// coldOp's LooseEquals.
func jitLooseEqSlow(r *Realm, x *jitExit) error {
	res, err := r.LooseEquals(x.In[0], x.In[1])
	if err == nil {
		x.SetOut(0, int(bytecode.DecodeA(x.W)), Bool(res == (bytecode.Op(x.W) == bytecode.Eq)))
	}
	return err
}

// jitNot: Not A B, Bool(!ToBoolean(x)). A BigInt (zero or not) and the
// internal pointer tags are the ExitOp's.
func jitNot(L *Lower) bool {
	m := L.A
	miss := L.ExitOp()
	a := L.A8()
	ptr, num, str, store := m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel()
	L.LoadReg(r0, r1, L.B8())
	m.BranchCmpImm(masm.Ne, w64, r0, 0, ptr)
	m.ShrImm(w64, r2, r1, 48)
	m.BranchCmpImm(masm.Ne, w64, r2, int64(reservedPrefix>>48), num)
	// true is the only reserved scalar ToBoolean takes as true.
	m.SetImm(masm.Ne, w64, r5, r1, int64(bitsTrue))
	m.Bind(store)
	joStoreBool(L, a, r5)
	m.Defer(func() {
		m.Bind(num) // !(f != 0 && f == f)
		m.MoveBitsToDouble(f0, r1)
		m.MoveDoubleImm(f1, 0)
		m.SetDouble(masm.FEqOrUnordered, r5, f0, f1)
		m.Jump(store)

		m.Bind(ptr)
		m.BranchCmpImm(masm.Eq, w64, r1, int64(tagString), str)
		m.MoveImm(r5, 0)
		m.BranchCmpImm(masm.Eq, w64, r1, int64(tagObject), store)
		m.BranchCmpImm(masm.Eq, w64, r1, int64(tagSymbol), store)
		m.Jump(miss)
		m.Bind(str)
		m.Load(w32, r2, joMem(r0, joStrLen))
		m.SetImm(masm.Eq, w32, r5, r2, 0)
		m.Jump(store)
	})
	return true
}

// joTypeIndex loads register i into R0:R1 and sets R4 to the index of its
// type (bytecode.TypeName) as typeIs and TypeOf compute it: a hole and the
// internal tags are "undefined", null "object", an object "function" when
// callable (a function, or a proxy of a callable target). Clobbers R2.
func joTypeIndex(L *Lower, i int) {
	m := L.A
	ptr, done := m.NewLabel(), m.NewLabel()
	L.LoadReg(r0, r1, i)
	m.BranchCmpImm(masm.Ne, w64, r0, 0, ptr)
	m.MoveImm(r4, int64(bytecode.TypeNumber))
	m.ShrImm(w64, r2, r1, 48)
	m.BranchCmpImm(masm.Ne, w64, r2, int64(reservedPrefix>>48), done)
	m.MoveImm(r4, int64(bytecode.TypeObject))
	m.BranchCmpImm(masm.Eq, w64, r1, int64(bitsNull), done)
	m.MoveImm(r4, int64(bytecode.TypeBoolean))
	m.BranchCmpImm(masm.Eq, w64, r1, int64(bitsTrue), done)
	m.BranchCmpImm(masm.Eq, w64, r1, int64(bitsFalse), done)
	m.MoveImm(r4, int64(bytecode.TypeUndefined))
	m.Bind(done)
	m.Defer(func() {
		m.Bind(ptr)
		for _, t := range [...]struct {
			tag  uint64
			name uint8
		}{{tagString, bytecode.TypeString}, {tagSymbol, bytecode.TypeSymbol}, {tagBigInt, bytecode.TypeBigInt}} {
			m.MoveImm(r4, int64(t.name))
			m.BranchCmpImm(masm.Eq, w64, r1, int64(t.tag), done)
		}
		m.MoveImm(r4, int64(bytecode.TypeUndefined))
		m.BranchCmpImm(masm.Ne, w64, r1, int64(tagObject), done)
		m.MoveImm(r4, int64(bytecode.TypeFunction))
		m.Load(w8, r2, joMem(r0, joObjClass))
		m.BranchCmpImm(masm.Eq, w32, r2, int64(ClassFunction), done)
		m.MoveImm(r4, int64(bytecode.TypeObject))
		m.BranchCmpImm(masm.Ne, w32, r2, int64(ClassProxy), done)
		m.MoveImm(r4, int64(bytecode.TypeFunction))
		m.BranchCmpMemImm(masm.Eq, w8, joMem(r0, joObjPKind), int64(kindFunction), done)
		m.MoveImm(r4, int64(bytecode.TypeObject))
		m.Jump(done)
	})
}

// jitTypeofIs: TypeofIs A B C, typeIs(R[B], C) with no exit.
func jitTypeofIs(L *Lower) bool {
	joTypeIndex(L, L.B8())
	L.A.SetImm(masm.Eq, w64, r5, r4, int64(L.C8()))
	joStoreBool(L, L.A8(), r5)
	return true
}

// jitJmpTypeof: JmpTypeofIs and JmpTypeofNot A sBx X, run's jumpIfType
// (typeIs(R[A], X)) with no exit.
func jitJmpTypeof(L *Lower) bool {
	op := masm.Eq
	if L.Op() == bytecode.JmpTypeofNot {
		op = masm.Ne
	}
	taken := jcTake(L, bytecode.JumpTarget(L.PC(), L.W()))
	joTypeIndex(L, L.A8())
	L.A.BranchCmpImm(op, w64, r4, int64(uint8(L.X(0))), taken)
	return true
}

// joTypeAtoms are TypeOf's results by type index (bytecode.TypeNames):
// static atoms, the same strings in every realm, so that a template may
// address the table (a package variable, which never moves) as an
// immediate.
var joTypeAtoms = [...]*String{
	bytecode.TypeUndefined: AtomUndefined,
	bytecode.TypeObject:    AtomTypeObject,
	bytecode.TypeBoolean:   AtomTypeBoolean,
	bytecode.TypeNumber:    AtomTypeNumber,
	bytecode.TypeString:    AtomTypeString,
	bytecode.TypeSymbol:    AtomTypeSymbol,
	bytecode.TypeBigInt:    AtomTypeBigint,
	bytecode.TypeFunction:  AtomTypeFunction,
}

// jitTypeof: Typeof A B, StringValue(TypeOf(R[B])) with no exit.
func jitTypeof(L *Lower) bool {
	m := L.A
	joTypeIndex(L, L.B8())
	m.MovePtr(r5, uintptr(unsafe.Pointer(&joTypeAtoms[0])))
	m.Load(w64, r5, masm.MemIdx(r5, r4, 8, 0))
	m.MoveImm(r6, int64(tagString))
	L.StoreReg(L.A8(), r5, r6)
	return true
}

// Offsets of instanceOfPlain's reads.
const (
	joRealmFuncShape = int32(unsafe.Offsetof(Realm{}.funcShape))
	joShapeKey       = int32(unsafe.Offsetof(Shape{}.key))
	joShapeSlot      = int32(unsafe.Offsetof(Shape{}.slot))
	joShapeAttrs     = int32(unsafe.Offsetof(Shape{}.attrs))
)

// jitInstanceOf: InstanceOf A B C when instanceOfPlain answers: R[C] a
// function whose shape is the realm's function shape plus its own
// prototype (a data property, writable, still lazy: never redefined),
// whose value is an object; R[B] not an object gives false, else its chain
// is walked (64 links at most, no proxy on it) for that object. The rest
// (a bound function, @@hasInstance, a proxy, a longer chain, the throws)
// is coldOp's, through an ExitHelper (jitInstanceOfSlow).
func jitInstanceOf(L *Lower) bool {
	m := L.A
	yes, no, store, loop, done := m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel()
	miss := L.ExitLightAt(jitInstanceOfLight, L.A8(), jitInstanceOfSlow, []int{L.B8(), L.C8()}, nil, done)
	joGuardObject(L, r0, r1, L.C8(), miss)
	m.Load(w64, r2, joMem(r0, joObjShape))
	L.LoadRealm(r3)
	m.Load(w64, r3, joMem(r3, joRealmFuncShape))
	m.BranchCmpMem(masm.Ne, w64, joMem(r2, joShapeParent), r3, miss)
	m.MovePtr(r3, uintptr(unsafe.Pointer(AtomPrototype))) // a static atom: the same in every realm
	m.BranchCmpMem(masm.Ne, w64, joMem(r2, joShapeKey), r3, miss)
	m.BranchCmpMemImm(masm.Ne, w64, joMem(r2, joShapeKey+8), int64(tagString), miss)
	m.BranchCmpMemImm(masm.Ne, w8, joMem(r2, joShapeAttrs), int64(attrWritable|attrLazy), miss)
	m.Load(w32, r3, joMem(r2, joShapeSlot))
	m.ShlImm(w64, r3, r3, 4)
	m.Load(w64, r4, joMem(r0, joObjSlots))
	m.Add(w64, r4, r4, r3)
	m.LoadPair(r5, r6, joMem(r4, 0)) // the prototype p
	m.BranchCmpImm(masm.Ne, w64, r6, int64(tagObject), miss)
	m.BranchCmpImm(masm.Eq, w64, r5, 0, miss)
	L.LoadReg(r0, r1, L.B8())
	m.BranchCmpImm(masm.Ne, w64, r1, int64(tagObject), no)
	m.BranchCmpImm(masm.Eq, w64, r0, 0, no)
	m.MoveImm(r7, instanceOfWalk)
	m.Bind(loop)
	m.BranchCmpMemImm(masm.Eq, w8, joMem(r0, joObjClass), int64(ClassProxy), miss)
	m.Load(w64, r0, joMem(r0, joObjShape))
	m.Load(w64, r0, joMem(r0, joShapeProto))
	m.BranchCmp(masm.Eq, w64, r0, r5, yes)
	m.BranchCmpImm(masm.Eq, w64, r0, 0, no)
	m.BranchSubImm(w64, masm.NonZero, r7, r7, 1, loop)
	m.Jump(miss)
	m.Bind(yes)
	m.MoveImm(r2, 1)
	m.Jump(store)
	m.Bind(no)
	m.MoveImm(r2, 0)
	m.Bind(store)
	joStoreBool(L, L.A8(), r2)
	m.Bind(done)
	return true
}

// jitInstanceOfLight is InstanceOf A B C where it runs no JavaScript and
// cannot throw: instanceOfPlain's targets, and a function object (not
// bound) under Function.prototype without an own @@hasInstance
// (hasInstanceMethod's test: it inherits Function.prototype's, which is
// non-writable and non-configurable and runs OrdinaryHasInstance), whose
// own prototype is a data property holding an object (a builtin
// constructor: Array, Object), for a value whose chain has no proxy within
// instanceOfWalk links. Every other case declines to jitInstanceOfSlow.
func jitInstanceOfLight(r *Realm, _ *jitSite, a, b Value, _ uint64, _ uint32) (Value, bool) {
	v, target := a, b
	if res, ok := r.instanceOfPlain(v, target); ok {
		return Bool(res), true
	}
	if !target.IsObject() {
		return Value{}, false
	}
	c := target.AsObject()
	if c.class != ClassFunction || c.Proto() != r.FunctionPrototype || c.flags&(flagDict|flagHasLazy) != 0 && !c.onlyLegacyPending() {
		return Value{}, false
	}
	if _, _, ok := c.shape.Lookup(SymbolKey(SymHasInstance)); ok {
		return Value{}, false
	}
	if fd := c.FunctionData(); fd == nil || fd.kind == FuncBound {
		return Value{}, false
	}
	if !v.IsObject() {
		return Bool(false), true // OrdinaryHasInstance, before it reads the prototype
	}
	slot, attrs, ok := c.shape.Lookup(StringKey(AtomPrototype))
	if !ok || attrs&attrAccessor != 0 {
		return Value{}, false
	}
	pv := c.slots[slot]
	if !pv.IsObject() {
		return Value{}, false
	}
	p, o := pv.AsObject(), v.AsObject()
	for range instanceOfWalk {
		if o.class == ClassProxy {
			return Value{}, false
		}
		if o = o.shape.proto; o == p || o == nil {
			return Bool(o != nil), true
		}
	}
	return Value{}, false
}

// jitInstanceOfSlow finishes InstanceOf A B C as coldOp does:
// instanceOfPlain, then instanceOfSlow where that does not answer.
func jitInstanceOfSlow(r *Realm, x *jitExit) error {
	res, ok := r.instanceOfPlain(x.In[0], x.In[1])
	if !ok {
		var err error
		if res, err = r.instanceOfSlow(x.In[0], x.In[1]); err != nil {
			return err
		}
	}
	x.SetOut(0, int(bytecode.DecodeA(x.W)), Bool(res))
	return nil
}
