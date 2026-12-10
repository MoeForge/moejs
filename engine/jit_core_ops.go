//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"encoding/binary"
	"math"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/masm"
)

// The core templates: loads,
// moves, the closure environment, jumps and compare-and-jumps (calls and
// returns: jit_calls.go).
// Each reproduces run's case (interp_run.go) on its fast path and leaves
// through the instruction's ExitOp for the rest, before any effect.

func init() {
	jitRegister(bytecode.LoadConst, jcLoadConst)
	jitRegister(bytecode.LoadInt, func(L *Lower) bool {
		L.StoreScalarImm(L.A8(), math.Float64bits(float64(int16(L.W()>>16))))
		return true
	})
	for op, bits := range map[bytecode.Op]uint64{
		bytecode.LoadUndef: bitsUndefined, bytecode.LoadNull: bitsNull,
		bytecode.LoadTrue: bitsTrue, bytecode.LoadFalse: bitsFalse,
	} {
		jitRegister(op, func(L *Lower) bool { L.StoreScalarImm(L.A8(), bits); return true })
	}
	jitRegister(bytecode.LoadThis, func(L *Lower) bool {
		L.LoadThis(masm.R0, masm.R1)
		L.StoreReg(L.A8(), masm.R0, masm.R1)
		return true
	})
	jitRegister(bytecode.LoadCallee, func(L *Lower) bool {
		L.LoadCallee(masm.R0)
		L.A.MoveImm(masm.R1, int64(tagObject))
		L.StoreReg(L.A8(), masm.R0, masm.R1)
		return true
	})
	jitRegister(bytecode.CoerceThis, jcCoerceThis)
	jitRegister(bytecode.Closure, jcClosure)
	jitRegister(bytecode.Move, func(L *Lower) bool { L.MoveReg(L.A8(), L.B8()); return true })
	jitRegister(bytecode.UndefRange, func(L *Lower) bool {
		for i := range L.B8() {
			L.StoreScalarImm(L.A8()+i, bitsUndefined)
		}
		return true
	})

	jitRegister(bytecode.GetEnv0, func(L *Lower) bool { return jcGetEnv(L, 0) })
	jitRegister(bytecode.GetEnv1, func(L *Lower) bool { return jcGetEnv(L, 1) })
	jitRegister(bytecode.GetEnv2, func(L *Lower) bool { return jcGetEnv(L, 2) })
	jitRegister(bytecode.GetEnv, func(L *Lower) bool { return jcGetEnv(L, L.B8()) })
	jitRegister(bytecode.SetEnv, jcSetEnv)
	jitRegister(bytecode.PopEnv, jcPopEnv)

	jitRegister(bytecode.Jmp, func(L *Lower) bool {
		L.A.Jump(jcTake(L, bytecode.JumpTarget(L.PC(), L.W())))
		return true
	})
	jitRegister(bytecode.JmpT, jcJmpBool)
	jitRegister(bytecode.JmpF, jcJmpBool)
	jitRegister(bytecode.JmpNullish, jcJmpNullish)
	jitRegister(bytecode.JmpNotNullish, jcJmpNullish)
	jitRegister(bytecode.JmpNotUndef, jcJmpNotUndef)
	for op := bytecode.JmpLt; op <= bytecode.JmpNGe; op++ {
		jitRegister(op, jcJmpCompare)
	}
	for op := bytecode.JmpLtI; op <= bytecode.JmpNGeI; op++ {
		jitRegister(op, jcJmpCompare)
	}
	jitRegister(bytecode.JmpStrictEqI, jcJmpStrictEqI)
	jitRegister(bytecode.JmpStrictNeI, jcJmpStrictEqI)
	jitRegister(bytecode.JmpStrictEqK, jcJmpStrictEqK)
	jitRegister(bytecode.JmpStrictNeK, jcJmpStrictEqK)
	jitRegister(bytecode.JmpStrictEq, jcJmpStrictEq)
	jitRegister(bytecode.JmpStrictNe, jcJmpStrictEq)
}

func jcLoadConst(L *Lower) bool {
	k := int(bytecode.DecodeBx(L.W()))
	if k >= len(L.meta.consts) {
		return false
	}
	L.LoadConst(masm.R0, masm.R1, k)
	L.StoreReg(L.A8(), masm.R0, masm.R1)
	return true
}

// jcCoerceThis: an object this is R[A]'s as it is; the session coerces
// the others (jitCoerceThis) and keeps the result in the record.
func jcCoerceThis(L *Lower) bool {
	L.LoadThis(masm.R0, masm.R1)
	L.A.BranchCmpImm(masm.Ne, masm.W64, masm.R1, int64(tagObject), L.ExitOp())
	L.A.BranchCmpImm(masm.Eq, masm.W64, masm.R0, 0, L.ExitOp())
	L.StoreReg(L.A8(), masm.R0, masm.R1)
	return true
}

// jcClosure: Closure A Bx, R[A] = a closure of child Bx over the frame's
// environment and this: newClosure allocates, a light exit (the helper
// exit under a memory limit), whose Go reads the environment and this
// from the frame record.
func jcClosure(L *Lower) bool {
	done := L.A.NewLabel()
	L.emitExit(L.addSite(L.wideSite(jitClosureLight, L.A8(), jitExitHelper, jitClosureHelper, nil, done)))
	L.A.Bind(done)
	return true
}

func jitClosureHelper(r *Realm, x *jitExit) error {
	i := x.W >> 16
	o, fd := r.newClosure(x.FD.code.Children[i], x.FD.meta.children[i], x.Env, x.This)
	jitBindClosure(r, fd)
	x.SetOut(0, int(bytecode.DecodeA(x.W)), ObjectValue(o))
	return nil
}

func jitClosureLight(r *Realm, s *jitSite, in jitLightWideIn) (Value, bool) {
	i := s.w >> 16
	pfd := in.Fn.funcData()
	o, fd := r.newClosure(pfd.code.Children[i], pfd.meta.children[i], in.Env, in.This)
	jitBindClosure(r, fd)
	return ObjectValue(o), true
}

// jitBindClosure binds the inline caches of a closure made by native code
// when its template has them in the realm already: icBaseFor's lookup,
// which the closure's first call makes, without its allocation (a
// template that never ran in the realm still takes none). The native
// entry refuses an unbound closure, which costs a Go call and a session
// for each closure a loop makes and calls. Dynamic code binds its own
// (enterDynamic, which a reclaim round undoes).
func jitBindClosure(r *Realm, fd *FunctionData) {
	m := fd.meta
	if m.dyn&dynFlag != 0 {
		return
	}
	if bases := r.icTrees[m.root]; bases != nil {
		if b := bases[m.index]; b != 0 {
			fd.icBase = b - 1
		}
	}
}

// jcEnvAt loads into dst the environment depth levels out from the
// frame's.
func jcEnvAt(L *Lower, dst masm.Reg, depth int) {
	L.LoadEnv(dst)
	for range depth {
		L.A.Load(masm.W64, dst, masm.Mem(dst, jitEnvParent))
	}
}

// jcEnvSlot is the address of slot c of the environment in env.
func jcEnvSlot(env masm.Reg, c int) masm.Addr {
	return masm.Mem(env, jitEnvSlots+int32(16*c))
}

func jcGetEnv(L *Lower, depth int) bool {
	jcEnvAt(L, masm.R0, depth)
	L.A.Copy16(L.Reg(L.A8(), 0), jcEnvSlot(masm.R0, L.C8()))
	return true
}

// jcSetEnv stores R[A] into an environment's slot, a heap store: while
// the collector marks, a store over a nil pointer word is made here (a
// scalar stores its bits word only; a pointer is logged, jit_wb.go), and
// Go makes a store over a pointer, or one the log has no room for (under
// MOEJS_JIT_WBEXIT=1 every one but a scalar over a scalar, convention 6),
// with its barrier, through a light exit (jcSetEnvLight; the ExitOp under
// a memory limit), before anything is written.
func jcSetEnv(L *Lower) bool {
	a := L.A
	jcEnvAt(L, masm.R0, L.B8())
	slot := jcEnvSlot(masm.R0, L.C8())
	L.LoadReg(masm.R1, masm.R2, L.A8())
	marking, done := a.NewLabel(), a.NewLabel()
	L.BranchWB(masm.R3, marking)
	a.StorePair(slot, masm.R1, masm.R2)
	a.Bind(done)
	exit := L.ExitWideAt(jcSetEnvLight, -1, nil, []int{L.A8()}, nil, done)
	a.Defer(func() {
		a.Bind(marking)
		if !jitWBBuffered() {
			a.BranchCmpImm(masm.Ne, masm.W64, masm.R1, 0, exit)
			a.BranchCmpMemImm(masm.Ne, masm.W64, slot, 0, exit)
			a.Store(masm.W64, slot.Offset(8), masm.R2)
			a.Jump(done)
			return
		}
		scalar := a.NewLabel()
		a.BranchCmpMemImm(masm.Ne, masm.W64, slot, 0, exit)
		a.BranchCmpImm(masm.Eq, masm.W64, masm.R1, 0, scalar)
		L.wbReserve(masm.R3, 1, exit)
		a.StorePair(slot, masm.R1, masm.R2)
		L.wbBase(masm.R4)
		a.Store(masm.W64, wbAt(masm.R4, masm.R3, 1, 0), masm.R1)
		a.Jump(done)
		a.Bind(scalar)
		a.Store(masm.W64, slot.Offset(8), masm.R2)
		a.Jump(done)
	})
	return true
}

// jcSetEnvLight is SetEnv's store (run's case) as a light helper: R[A]
// into the slot of the frame's environment the instruction names.
func jcSetEnvLight(_ *Realm, s *jitSite, in jitLightWideIn) (Value, bool) {
	*in.Env.slotAt(s.w) = in.In[0]
	return Value{}, true
}

// jcPopEnv leaves the frame's innermost block environment: the record's
// environment becomes its parent and its depth one less (stack memory: no
// barrier).
func jcPopEnv(L *Lower) bool {
	a := L.A
	L.loadRec(masm.R0)
	a.Load(masm.W64, masm.R1, masm.Mem(masm.R0, jitRecEnv))
	a.Load(masm.W64, masm.R1, masm.Mem(masm.R1, jitEnvParent))
	a.Store(masm.W64, masm.Mem(masm.R0, jitRecEnv), masm.R1)
	a.Load(masm.W16, masm.R2, masm.Mem(masm.R0, jitRecDepth))
	a.SubImm(masm.W32, masm.R2, masm.R2, 1)
	a.Store(masm.W16, masm.Mem(masm.R0, jitRecDepth), masm.R2)
	return true
}

// jcTake returns the label a taken jump to pc branches to: the target's
// code, or for a back edge an out-of-line block that takes the edge's fuel
// first (convention 7; run checks for an interrupt there, the fuel exit
// does).
func jcTake(L *Lower, pc int) masm.Label {
	t := L.Target(pc)
	if pc > L.PC() || L.noBack {
		return t // forward, or the fuel was taken at the instruction's start (jitRegionHeaderFuel)
	}
	a := L.A
	l := a.NewLabel()
	a.Defer(func() {
		a.Bind(l)
		L.BackEdgeTo(pc)
		a.Jump(t)
	})
	return l
}

// jcJmpBool: JmpT and JmpF on a boolean, a number, undefined, null or an
// object or string; BigInts and symbols leave (jumpIfBoolean).
func jcJmpBool(L *Lower) bool {
	a := L.A
	taken := jcTake(L, bytecode.JumpTarget(L.PC(), L.W()))
	truthy, falsy := taken, L.Target(L.Next())
	if L.Op() == bytecode.JmpF {
		truthy, falsy = falsy, taken
	}
	L.LoadReg(masm.R0, masm.R1, L.A8())
	scalar := a.NewLabel()
	a.BranchCmpImm(masm.Eq, masm.W64, masm.R0, 0, scalar)
	a.BranchCmpImm(masm.Eq, masm.W64, masm.R1, int64(tagObject), truthy)
	a.BranchCmpImm(masm.Ne, masm.W64, masm.R1, int64(tagString), L.ExitOp())
	a.BranchCmpMemImm(masm.Eq, masm.W32, masm.Mem(masm.R0, jitStrLen), 0, falsy)
	a.Jump(truthy)
	a.Bind(scalar)
	// A number but 0 and NaN is true; false, undefined and null are NaNs;
	// true is a NaN too, tested first.
	a.BranchCmpImm(masm.Eq, masm.W64, masm.R1, int64(bitsTrue), truthy)
	a.MoveBitsToDouble(masm.F0, masm.R1)
	a.MoveDoubleImm(masm.F1, 0)
	a.BranchDouble(masm.FEqOrUnordered, masm.F0, masm.F1, falsy)
	a.Jump(truthy)
	return true
}

// jcJmpNullish: JmpNullish and JmpNotNullish.
func jcJmpNullish(L *Lower) bool {
	a := L.A
	taken := jcTake(L, bytecode.JumpTarget(L.PC(), L.W()))
	nullish, other := taken, L.Target(L.Next())
	if L.Op() == bytecode.JmpNotNullish {
		nullish, other = other, taken
	}
	L.LoadReg(masm.R0, masm.R1, L.A8())
	a.BranchCmpImm(masm.Ne, masm.W64, masm.R0, 0, other)
	a.BranchCmpImm(masm.Eq, masm.W64, masm.R1, int64(bitsUndefined), nullish)
	a.BranchCmpImm(masm.Eq, masm.W64, masm.R1, int64(bitsNull), nullish)
	a.Jump(other)
	return true
}

func jcJmpNotUndef(L *Lower) bool {
	a := L.A
	taken := jcTake(L, bytecode.JumpTarget(L.PC(), L.W()))
	L.LoadReg(masm.R0, masm.R1, L.A8())
	a.BranchCmpImm(masm.Ne, masm.W64, masm.R0, 0, taken)
	a.BranchCmpImm(masm.Ne, masm.W64, masm.R1, int64(bitsUndefined), taken)
	return true
}

// jcJmpCompare: JmpLt .. JmpNGe against a register or, with an X of
// EnvOperand or more, against slot X>>8&0xff of the frame's innermost
// environment (a loop bound closures share), JmpLtI .. JmpNGeI against the
// X word's integer. Two scalars compare as numbers; a NaN leaves (run's
// cold path tells a number's NaN from the other values), as do other
// operands.
func jcJmpCompare(L *Lower) bool {
	a := L.A
	var k bytecode.Op
	imm := L.Op() >= bytecode.JmpLtI && L.Op() <= bytecode.JmpNGeI
	if imm {
		k = L.Op() - bytecode.JmpLtI
	} else {
		k = L.Op() - bytecode.JmpLt
	}
	x := L.X(0)
	exit := L.ExitOp()
	a.BranchCmpMemImm(masm.Ne, masm.W64, L.Reg(L.A8(), 0), 0, exit)
	a.LoadDouble(masm.F0, L.Reg(L.A8(), 1))
	switch {
	case imm:
		a.MoveDoubleImm(masm.F1, float64(int32(x)))
	case x >= bytecode.EnvOperand:
		jcEnvAt(L, masm.R0, 0)
		slot := jcEnvSlot(masm.R0, int(uint8(x>>8)))
		a.BranchCmpMemImm(masm.Ne, masm.W64, slot, 0, exit)
		a.LoadDouble(masm.F1, slot.Offset(8))
	default:
		y := int(uint8(x))
		a.BranchCmpMemImm(masm.Ne, masm.W64, L.Reg(y, 0), 0, exit)
		a.LoadDouble(masm.F1, L.Reg(y, 1))
	}
	conds := [4]masm.FCond{masm.FLt, masm.FLe, masm.FGt, masm.FGe}
	c := conds[k&3]
	target := bytecode.JumpTarget(L.PC(), L.W())
	a.BranchDouble(masm.FUnordered, masm.F0, masm.F1, exit)
	yes, no := L.Target(target), L.Target(L.Next())
	yesPC, noPC := target, L.Next()
	if k >= 4 {
		yes, no = no, yes
		yesPC, noPC = noPC, yesPC
	}
	if target <= L.PC() {
		// A rotated loop's back edge: run checks the interrupt flag
		// whichever way the compare goes (a NaN left above; its cold
		// path checks too).
		hold := a.NewLabel()
		a.BranchDouble(c, masm.F0, masm.F1, hold)
		L.BackEdgeTo(noPC)
		a.Jump(no)
		a.Bind(hold)
		L.BackEdgeTo(yesPC)
		a.Jump(yes)
		return true
	}
	a.BranchDouble(c, masm.F0, masm.F1, yes)
	a.Jump(no)
	return true
}

// jcJmpStrictEqI: R[A]'s bits as a number against the X word's integer;
// a value that is not a number reads as a NaN payload or a denormal (run).
func jcJmpStrictEqI(L *Lower) bool {
	a := L.A
	taken := jcTake(L, bytecode.JumpTarget(L.PC(), L.W()))
	a.LoadDouble(masm.F0, L.Reg(L.A8(), 1))
	a.MoveDoubleImm(masm.F1, float64(int32(L.X(0))))
	if L.Op() == bytecode.JmpStrictEqI {
		a.BranchDouble(masm.FEq, masm.F0, masm.F1, taken)
	} else {
		a.BranchDouble(masm.FNeOrUnordered, masm.F0, masm.F1, taken)
	}
	return true
}

// jcJmpStrictEqK: R[A] against a string, null or undefined constant:
// different bits are different values, the same pointer the same value;
// short flat ASCII strings compare their contents directly. Other strings
// with different storage that jcSameBitsDiffer cannot tell apart leave
// (jumpIfSame).
func jcJmpStrictEqK(L *Lower) bool {
	a := L.A
	k := int(L.X(0))
	if k >= len(L.meta.consts) {
		return false
	}
	taken := jcTake(L, bytecode.JumpTarget(L.PC(), L.W()))
	eq, ne := taken, L.Target(L.Next())
	if L.Op() == bytecode.JmpStrictNeK {
		eq, ne = ne, taken
	}
	L.LoadReg(masm.R0, masm.R1, L.A8())
	L.LoadConst(masm.R2, masm.R3, k)
	a.BranchCmp(masm.Ne, masm.W64, masm.R1, masm.R3, ne)
	a.BranchCmp(masm.Eq, masm.W64, masm.R0, masm.R2, eq)
	jcSameBitsDiffer(L, masm.R0, masm.R1, masm.R2, masm.R4, ne)
	// Short ASCII constants compare directly when the other string is
	// flat ASCII too. The guards above have already checked its length.
	// Lazy, UTF-16 and rope representations keep the general exit path.
	if v := L.meta.consts[k]; v.bits == uint64(tagString) && v.ptr != nil {
		str := (*String)(v.ptr)
		if str.kind == strASCII && len(str.s) <= 16 {
			a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(masm.R0, int32(unsafe.Offsetof(String{}.kind))), int64(strASCII), L.ExitOp())
			a.Load(masm.W64, masm.R4, masm.Mem(masm.R0, int32(unsafe.Offsetof(String{}.s))))
			for i := 0; i < len(str.s); {
				width, n, value := masm.W8, 1, int64(str.s[i])
				if len(str.s)-i >= 8 {
					width, n, value = masm.W64, 8, int64(binary.LittleEndian.Uint64([]byte(str.s[i:i+8])))
				} else if len(str.s)-i >= 4 {
					width, n, value = masm.W32, 4, int64(binary.LittleEndian.Uint32([]byte(str.s[i:i+4])))
				} else if len(str.s)-i >= 2 {
					width, n, value = masm.W16, 2, int64(binary.LittleEndian.Uint16([]byte(str.s[i:i+2])))
				}
				a.BranchCmpMemImm(masm.Ne, width, masm.Mem(masm.R4, int32(i)), value, ne)
				i += n
			}
			a.Jump(eq)
			return true
		}
	}
	a.Jump(L.ExitOp())
	return true
}

// jcSameBitsDiffer branches to ne when x and y, the pointer words of two
// Values whose bits words are equal (bits is x's) and whose pointer words
// differ, are different values without reading a string's or a BigInt's
// contents (sameNonNumber): a nil pointer word is a number (a denormal
// whose bits are a tag's), other than the other value; two objects,
// symbols or other pointer kinds are different by identity; two strings
// differ when String.Equals tells them apart without their contents
// (different lengths, both interned: one String per content, or both
// hashed with different hashes). Two BigInts and two strings it cannot
// tell apart fall through. Clobbers tmp.
func jcSameBitsDiffer(L *Lower, x, bits, y, tmp masm.Reg, ne masm.Label) {
	a := L.A
	done := a.NewLabel()
	a.BranchCmpImm(masm.Eq, masm.W64, x, 0, ne)
	a.BranchCmpImm(masm.Eq, masm.W64, y, 0, ne)
	a.BranchCmpImm(masm.Eq, masm.W64, bits, int64(tagBigInt), done)
	a.BranchCmpImm(masm.Ne, masm.W64, bits, int64(tagString), ne)
	a.Load(masm.W32, tmp, masm.Mem(x, jitStrLen))
	a.BranchCmpMem(masm.Ne, masm.W32, masm.Mem(y, jitStrLen), tmp, ne)
	both := a.NewLabel()
	a.BranchCmpMemImm(masm.Eq, masm.W32, masm.Mem(x, jitStrAtom), 0, both)
	a.BranchCmpMemImm(masm.Ne, masm.W32, masm.Mem(y, jitStrAtom), 0, ne)
	a.Bind(both)
	a.Load(masm.W32, tmp, masm.Mem(x, jitStrHash))
	a.BranchCmpImm(masm.Eq, masm.W32, tmp, 0, done)
	a.BranchCmpMemImm(masm.Eq, masm.W32, masm.Mem(y, jitStrHash), 0, done)
	a.BranchCmpMem(masm.Ne, masm.W32, masm.Mem(y, jitStrHash), tmp, ne)
	a.Bind(done)
}

// jcJmpStrictEq: two numbers by value, other values by identity; strings
// and BigInts with different storage that jcSameBitsDiffer cannot tell
// apart leave (jumpIfSame).
func jcJmpStrictEq(L *Lower) bool {
	a := L.A
	y := int(uint8(L.X(0)))
	taken := jcTake(L, bytecode.JumpTarget(L.PC(), L.W()))
	eq, ne := taken, L.Target(L.Next())
	if L.Op() == bytecode.JmpStrictNe {
		eq, ne = ne, taken
	}
	L.LoadReg(masm.R0, masm.R1, L.A8())
	L.LoadReg(masm.R2, masm.R3, y)
	notNum := a.NewLabel()
	jcBranchNotNumber(L, masm.R0, masm.R1, masm.R4, notNum)
	jcBranchNotNumber(L, masm.R2, masm.R3, masm.R4, notNum)
	a.MoveBitsToDouble(masm.F0, masm.R1)
	a.MoveBitsToDouble(masm.F1, masm.R3)
	a.BranchDouble(masm.FEq, masm.F0, masm.F1, eq)
	a.Jump(ne)
	a.Bind(notNum)
	a.BranchCmp(masm.Ne, masm.W64, masm.R1, masm.R3, ne)
	a.BranchCmp(masm.Eq, masm.W64, masm.R0, masm.R2, eq)
	jcSameBitsDiffer(L, masm.R0, masm.R1, masm.R2, masm.R4, ne)
	a.Jump(L.ExitOp())
	return true
}

// jcBranchNotNumber branches to l unless ptr:bits is a number
// (Value.IsNumber). Clobbers tmp.
func jcBranchNotNumber(L *Lower, ptr, bits, tmp masm.Reg, l masm.Label) {
	L.A.BranchCmpImm(masm.Ne, masm.W64, ptr, 0, l)
	L.A.ShrImm(masm.W64, tmp, bits, 48)
	L.A.BranchCmpImm(masm.Eq, masm.W64, tmp, int64(reservedPrefix>>48), l)
}
