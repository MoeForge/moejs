//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/masm"
)

// The iteration templates and the small checks: a for-of loop's step over
// an array in its fast mode, the kept arguments' count, and the checks
// that only throw. Everything else of the family (the other iterator ops,
// for-in, the private names, the spread calls, imports) is the ExitOp's:
// those ops register no template.
//
// The allocation ops' templates are in jit_ops_alloc.go.

func init() {
	jitRegister(bytecode.IterNext, jitIterNext)
	jitRegister(bytecode.ArgsLen, jitArgsLen)
	jitRegister(bytecode.ArgsGet, jitArgsGet)
	jitRegister(bytecode.ToStr, jitToStr)
	jitRegister(bytecode.RequireObjectCoercible, jitRequireObjectCoercible)
	jitRegister(bytecode.CheckSuper, jitCheckSuper)
}

// jitIterNext: IterNext A sBx in an array record's fast mode: R[A] an
// object, R[A+1] a number, its int i below the array's length and its
// inline element count (aux is zero without inline elements), and the
// element no hole: R[A+1] = i+1 (bits only), R[A+2] = the element, and
// the loop goes on at the next instruction. The rest, the done jump
// included, is iterNext's, through the ExitOp, which continues at the pc
// it returns.
func jitIterNext(L *Lower) bool {
	a := L.A8()
	m := L.A
	miss := L.ExitOp()
	joGuardObject(L, r0, r1, a, miss)
	joGuardNumber(L, r6, r7, a+1, miss)
	m.MoveBitsToDouble(f0, r6)
	// run's int(pos) truncates; an index the array has is an int32 >= 0,
	// and a fraction truncated to one would differ from run only in
	// i+1, so the template takes exact int32 positions alone.
	m.BranchConvertDoubleToInt32(r2, f0, miss, false)
	m.BranchCmpImm(masm.Lt, w32, r2, 0, miss)
	m.BranchCmpMem(masm.BelowEq, w32, joMem(r0, joObjAux), r2, miss)
	m.BranchCmpMem(masm.BelowEq, w32, joMem(r0, joElemN), r2, miss)
	m.Load(w64, r5, joMem(r0, joElemP))
	m.ShlImm(w64, r3, r2, 4)
	m.Add(w64, r5, r5, r3)
	m.LoadPair(r3, r4, joMem(r5, 0))
	joBranchHole(L, r3, r4, miss)
	m.AddImm(w64, r2, r2, 1) // i >= 0, zero-extended: i+1 is exact
	m.ConvertInt64ToDouble(f0, r2)
	m.StoreDouble(L.Reg(a+1, 1), f0)
	L.StoreReg(a+2, r3, r4)
	return true
}

// jitArgsLen: ArgsLen A B, the count the frame keeps in R[B] while no
// arguments object exists, a number: copied. An object (the arguments
// object) is the ExitOp's.
func jitArgsLen(L *Lower) bool {
	miss := L.ExitOp()
	joGuardNumber(L, r0, r1, L.B8(), miss)
	L.StoreScalar(L.A8(), r0)
	return true
}

// jitArgsGet: ArgsGet A B C X, arguments[k] in a ForwardArguments function,
// while R[B] is the count of the arguments the frame keeps (at most the
// record's kept count) and k = R[C] an int32 index below it (not -0, which
// argsGet's IsInt32 refuses): R[A] = the kept argument, right above the
// frame's registers. Any other case (the arguments object, another key)
// is the ExitOp's, argsGet's.
func jitArgsGet(L *Lower) bool {
	if !L.Code.ForwardArguments {
		return false
	}
	m := L.A
	miss := L.ExitOp()
	joGuardNumber(L, r0, r1, L.B8(), miss)
	m.MoveBitsToDouble(f0, r0)
	m.BranchConvertDoubleToInt32(r2, f0, miss, true)
	joGuardNumber(L, r3, r4, L.C8(), miss)
	m.MoveBitsToDouble(f1, r3)
	m.BranchConvertDoubleToInt32(r5, f1, miss, true)
	m.BranchCmp(masm.AboveEq, w32, r5, r2, miss) // unsigned: a negative index too
	L.loadRec(r6)
	m.Load(masm.W8, r6, joMem(r6, jitRecKept))
	m.BranchCmp(masm.Above, w32, r2, r6, miss)
	m.Extend(r5, r5, masm.W32, false)
	m.ShlImm(w64, r5, r5, 4)
	m.Add(w64, r5, r5, masm.Frame)
	m.LoadPair(r6, r7, joMem(r5, int32(16*int(L.Code.NumRegs))))
	L.StoreReg(L.A8(), r6, r7)
	return true
}

// jitToStr: ToStr A B of a string copies it.
func jitToStr(L *Lower) bool {
	m := L.A
	miss := L.ExitOp()
	L.LoadReg(r0, r1, L.B8())
	m.BranchCmpImm(masm.Ne, w64, r1, int64(tagString), miss)
	m.BranchCmpImm(masm.Eq, w64, r0, 0, miss)
	L.StoreReg(L.A8(), r0, r1)
	return true
}

// jitRequireObjectCoercible: RequireObjectCoercible A does nothing unless
// R[A] is undefined or null, which throws (the ExitOp).
func jitRequireObjectCoercible(L *Lower) bool {
	m := L.A
	miss := L.ExitOp()
	ok := m.NewLabel()
	a := L.A8()
	m.BranchCmpMemImm(masm.Ne, w64, L.Reg(a, 0), 0, ok)
	m.Load(w64, r0, L.Reg(a, 1))
	m.BranchCmpImm(masm.Eq, w64, r0, int64(bitsUndefined), miss)
	m.BranchCmpImm(masm.Eq, w64, r0, int64(bitsNull), miss)
	m.Bind(ok)
	return true
}

// jitCheckSuper: CheckSuper A does nothing while R[A], the raw this
// binding, is the hole; otherwise it throws (the ExitOp).
func jitCheckSuper(L *Lower) bool {
	m := L.A
	miss := L.ExitOp()
	a := L.A8()
	m.BranchCmpMemImm(masm.Ne, w64, L.Reg(a, 0), 0, miss)
	m.Load(w64, r0, L.Reg(a, 1))
	m.BranchCmpImm(masm.Ne, w64, r0, int64(bitsHole), miss)
	return true
}
