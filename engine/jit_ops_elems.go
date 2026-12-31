//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/masm"
)

// The element templates: dense
// arrays (and arguments objects) read in place, typed arrays read and
// written in place, array literals appended to. Everything else is the
// ExitOp's (getElemSlow, setElemSlow, Push's growth). Indices are taken
// when they are exact int32 values: run's int(f) takes any integer, but a
// larger one indexes no dense element and no typed array element in place
// (their lengths fit an int32 here), so the ExitOp gives the same result.

func init() {
	jitRegister(bytecode.GetElem, jitGetElem)
	jitRegister(bytecode.GetElemInc, jitGetElemInc)
	jitRegister(bytecode.GetElemRef, jitGetElemRef)
	jitRegister(bytecode.SetElem, jitSetElem)
	jitRegister(bytecode.ArrayPush, jitArrayPush)
	jitRegister(bytecode.NewArrayK, jitNewArrayK)
}

// joIndex branches to miss unless register k holds no pointer and its
// bits are a float64 that is exactly an int32 (-0 gives 0, as int(-0)
// does; the other scalars are NaNs, no int32), and leaves that int32,
// zero-extended, in i. A negative index branches to miss too: it names
// no element (run's unsigned bound), and its slow path reads a property
// named by the key.
func joIndex(L *Lower, i masm.Reg, k int, miss masm.Label) {
	joGuardScalar(L, f0, k, miss)
	L.A.BranchConvertDoubleToInt32(i, f0, miss, false)
	L.A.BranchCmpImm(masm.Lt, w32, i, 0, miss)
}

// joDenseRead branches to miss unless obj (an *Object) has inline
// elements and the uint32 i is below their count and indexes no hole;
// otherwise it loads the element into ptr:bits. i is an int32: a
// negative one branches to miss. Clobbers tmp.
func joDenseRead(L *Lower, obj, i, ptr, bits, tmp masm.Reg, miss masm.Label) {
	m := L.A
	m.BranchCmpImm(masm.Lt, w32, i, 0, miss)
	m.BranchTestMemImm(masm.Zero, w8, joMem(obj, joObjBits), int64(bitInlineElems), miss)
	m.BranchCmpMem(masm.BelowEq, w32, joMem(obj, joElemN), i, miss)
	m.Load(w64, tmp, joMem(obj, joElemP))
	m.ShlImm(w64, ptr, i, 4)
	m.Add(w64, tmp, tmp, ptr)
	m.LoadPair(ptr, bits, joMem(tmp, 0))
	joBranchHole(L, ptr, bits, miss)
}

// jitGetElem: GetElem A B C. A dense element first (run's order), then a
// typed array's element for a Number key. Every other case is run's call
// of getElemSlow, which the template's ExitHelper makes (jitGetElemSlow);
// the ExitOp is not used.
func jitGetElem(L *Lower) bool {
	a, b, c := L.A8(), L.B8(), L.C8()
	m := L.A
	typed, done, named := m.NewLabel(), m.NewLabel(), m.NewLabel()
	miss := L.ExitHelperAt(jitGetElemSlow, []int{b, c}, nil, done)
	joGuardObject(L, r0, r1, b, miss)
	joIndex(L, r2, c, named)
	m.BranchTestMemImm(masm.Zero, w8, joMem(r0, joObjBits), int64(bitInlineElems), typed)
	joDenseRead(L, r0, r2, r3, r4, r5, miss)
	L.StoreReg(a, r3, r4)
	m.Bind(done)
	m.Defer(func() {
		m.Bind(named)
		joAtomSlot(L, c, false, miss, miss)
		m.Load(w64, r4, joMem(r0, joObjSlots))
		m.LoadPair(r6, r7, masm.MemIdx(r4, r5, 1, 0))
		L.StoreReg(a, r6, r7)
		m.Jump(done)
		// The key is a number here: an int32 is no reserved NaN.
		m.Bind(typed)
		L.callShared(L.typedGetLabel())
		m.BranchCmpImm(masm.Eq, w64, r6, 0, miss)
		L.StoreScalar(a, r5)
		m.Jump(done)
	})
	return true
}

// joAtomSlot looks up an atom (Object.keys hands these out) in the
// short own-property chain of R0. On success R5 holds the byte offset of
// a data slot. Only reaching the root proves absence, never exhausting
// the walk. A numeric string cannot hit a named slot, but the add must
// still check for one. A denormal can have tagString's bits.
func joAtomSlot(L *Lower, key int, write bool, absent, miss masm.Label) {
	m := L.A
	m.BranchCmpMemImm(masm.Ne, w8, joMem(r0, joObjClass), int64(ClassObject), miss)
	if write {
		const mask = flagExtensible | flagFrozen | flagSealed | flagDict | flagHasLazy | flagShared | flagIsPrototype
		m.Load(w8, r4, joMem(r0, joObjFlags))
		m.AndImm(w32, r4, r4, int64(mask))
		m.BranchCmpImm(masm.Ne, w32, r4, int64(flagExtensible), miss)
	} else {
		m.BranchTestMemImm(masm.NonZero, w8, joMem(r0, joObjFlags), int64(flagDict|flagHasLazy), miss)
	}
	L.LoadReg(r2, r3, key)
	m.BranchCmpImm(masm.Ne, w64, r3, int64(tagString), miss)
	m.BranchCmpImm(masm.Eq, w64, r2, 0, miss)
	m.BranchCmpMemImm(masm.Eq, w32, joMem(r2, jitStrAtom), 0, miss)
	m.Load(w64, r4, joMem(r0, joObjShape))
	m.BranchCmpMemImm(masm.Ne, w8, joMem(r4, int32(unsafe.Offsetof(Shape{}.noFill))), 0, miss)
	found := m.NewLabel()
	for range 8 {
		m.BranchCmpImm(masm.Eq, w64, r4, 0, absent)
		m.BranchCmpMem(masm.Eq, w64, joMem(r4, joShapeKey), r2, found)
		m.Load(w64, r4, joMem(r4, joShapeParent))
	}
	m.Jump(miss)
	m.Bind(found)
	m.BranchCmpMemImm(masm.Ne, w64, joMem(r4, joShapeKey+8), int64(tagString), miss)
	m.BranchTestMemImm(masm.NonZero, w8, joMem(r4, joShapeAttrs), int64(attrAccessor|attrLazy), miss)
	if write {
		m.BranchTestMemImm(masm.Zero, w8, joMem(r4, joShapeAttrs), int64(attrWritable), miss)
	}
	m.Load(w32, r5, joMem(r4, joShapeSlot))
	m.ShlImm(w64, r5, r5, 4)
}

// joTypedElem branches to miss unless obj (R0) is a typed array whose
// element i (R2, an int32 >= 0) is inFixed: the array has a fixed length,
// i is below its element count (length >> elemShift, as run computes it),
// the buffer is not detached and still holds the whole array. It then
// leaves the element's address in R3 and the element kind in R4.
// Float16, Float32 and the BigInt kinds branch to miss. Clobbers R1, R5
// and R8.
func joTypedElem(L *Lower, miss masm.Label) {
	m := L.A
	m.BranchCmpMemImm(masm.Ne, w8, joMem(r0, joObjClass), int64(ClassTypedArray), miss)
	m.BranchCmpMemImm(masm.Ne, w8, joMem(r0, joObjPKind), int64(kindTypedArray), miss)
	m.Load(w8, r4, joMem(r0, joTAKind))
	joElemShift(L, r1, r4, miss)
	m.Load(w64, r5, joMem(r0, joTALength))
	m.BranchCmpImm(masm.Lt, w64, r5, 0, miss)
	m.Shr(w64, r8, r5, r1)
	m.Move(w32, r3, r2)
	m.BranchCmp(masm.AboveEq, w64, r3, r8, miss)
	m.Shl(w64, r3, r3, r1)
	m.Load(w64, r8, joMem(r0, joTAOffset))
	m.Add(w64, r5, r5, r8)               // offset + length
	m.Add(w64, r3, r3, r8)               // offset + i<<shift
	m.Load(w64, r8, joMem(r0, joTAData)) // *arrayBuffer
	m.BranchCmpMemImm(masm.Ne, w8, joMem(r8, joABDetached), 0, miss)
	m.BranchCmpMem(masm.Lt, w64, joMem(r8, joABLen), r5, miss)
	m.Load(w64, r8, joMem(r8, joABData))
	m.Add(w64, r3, r3, r8)
}

// joElemShift sets s to the log2 of kind's element size (elemShift), and
// branches to miss for the kinds the templates do not read or write in
// place: Float16 and Float32 (masm has no single-precision operations
// yet) and the BigInt kinds.
func joElemShift(L *Lower, s, kind masm.Reg, miss masm.Label) {
	m := L.A
	done := m.NewLabel()
	m.MoveImm(s, 3)
	m.BranchCmpImm(masm.Eq, w32, kind, int64(elemFloat64), done)
	m.BranchCmpImm(masm.AboveEq, w32, kind, int64(elemFloat16), miss)
	m.MoveImm(s, 2)
	m.BranchCmpImm(masm.AboveEq, w32, kind, int64(elemInt32), done)
	m.MoveImm(s, 1)
	m.BranchCmpImm(masm.AboveEq, w32, kind, int64(elemInt16), done)
	m.MoveImm(s, 0)
	m.Bind(done)
}

// typedGetLabel returns the label of the code's typed array read, out of
// line, which callShared calls (GetElem's typed path, ~280 bytes of every
// site's out-of-line code when it was inline): R0 = the array, R2 = the
// index (an int32 >= 0). It returns R6 = 1 and in R5 the bits of the
// element as typedArrayGetNumber reads it in place, a number as
// NumberValue boxes it (every NaN the canonical one), or R6 = 0 where
// joTypedElem misses. Clobbers R1, R3..R5 and R8.
func (L *Lower) typedGetLabel() masm.Label {
	m := L.A
	if L.hasTypedGet {
		return L.typedGet
	}
	L.typedGet, L.hasTypedGet = m.NewLabel(), true
	m.Defer(func() {
		m.Bind(L.typedGet)
		miss := m.NewLabel()
		joTypedElem(L, miss)
		f64, i32, u32, i16, u16, i8, u8, conv, num, nan := m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel()
		m.JumpTable(r4, []masm.Label{
			elemInt8: i8, elemUint8: u8, elemUint8Clamped: u8, elemInt16: i16, elemUint16: u16,
			elemInt32: i32, elemUint32: u32, elemFloat16: miss, elemFloat32: miss, elemFloat64: f64,
		}, miss)
		m.Bind(f64)
		m.LoadDouble(f0, joMem(r3, 0))
		m.BranchDouble(masm.FUnordered, f0, f0, nan)
		m.Jump(num)
		m.Bind(i32)
		m.LoadSigned(w32, r5, joMem(r3, 0))
		m.Jump(conv)
		m.Bind(u32)
		m.Load(w32, r5, joMem(r3, 0))
		m.ConvertUint32ToDouble(f0, r5)
		m.Jump(num)
		m.Bind(i16)
		m.LoadSigned(w16, r5, joMem(r3, 0))
		m.Jump(conv)
		m.Bind(u16)
		m.Load(w16, r5, joMem(r3, 0))
		m.Jump(conv)
		m.Bind(i8)
		m.LoadSigned(w8, r5, joMem(r3, 0))
		m.Jump(conv)
		m.Bind(u8)
		m.Load(w8, r5, joMem(r3, 0))
		m.Bind(conv)
		m.ConvertInt32ToDouble(f0, r5)
		m.Bind(num)
		m.MoveDoubleToBits(r5, f0)
		m.MoveImm(r6, 1)
		m.Ret()
		m.Bind(nan)
		m.MoveImm(r5, int64(canonicalNaN))
		m.MoveImm(r6, 1)
		m.Ret()
		m.Bind(miss)
		m.MoveImm(r6, 0)
		m.Ret()
	})
	return L.typedGet
}

// jitGetElemInc: GetElemInc A B C, Inc C C then GetElem A B C, when the
// incremented key is an integer. Once that guard has passed, R[C] holds
// the incremented key: a dense miss can no longer leave through the
// ExitOp, which would increment again, and finishes in getElemSlow
// through an ExitHelper.
func jitGetElemInc(L *Lower) bool {
	a, b, c := L.A8(), L.B8(), L.C8()
	m := L.A
	miss := L.ExitOp()
	joGuardScalar(L, f0, c, miss)
	m.MoveDoubleImm(f1, 1)
	m.AddDouble(f0, f0, f1)
	m.BranchConvertDoubleToInt32(r2, f0, miss, false)
	m.StoreDouble(L.Reg(c, 1), f0) // a scalar over a scalar: the bits
	done := m.NewLabel()
	slow := L.ExitHelperAt(jitGetElemSlow, []int{b, c}, nil, done)
	joGuardObject(L, r0, r1, b, slow)
	joDenseRead(L, r0, r2, r3, r4, r5, slow)
	L.StoreReg(a, r3, r4)
	m.Bind(done)
	return true
}

// jitGetElemSlow finishes GetElemInc A B C past the increment: R[A] =
// getElemSlow(R[B], R[C]).
func jitGetElemSlow(r *Realm, x *jitExit) error {
	res, err := r.getElemSlow(x.In[0], x.In[1])
	if err == nil {
		x.SetOut(0, int(bytecode.DecodeA(x.W)), res)
	}
	return err
}

// jitGetElemRef: GetElemRef A B C X, a dense element read whose Number
// key stays in R[C]: R[C] = R[X], then R[A] = the element (run's order,
// so that A wins when A is C).
func jitGetElemRef(L *Lower) bool {
	a, b, c, k := L.A8(), L.B8(), L.C8(), int(uint8(L.X(0)))
	m := L.A
	miss := L.ExitOp()
	joGuardObject(L, r0, r1, b, miss)
	joGuardNumber(L, r6, r7, k, miss)
	m.MoveBitsToDouble(f0, r6)
	m.BranchConvertDoubleToInt32(r2, f0, miss, false)
	joDenseRead(L, r0, r2, r3, r4, r5, miss) // unsigned: i >= 0 too
	L.StoreScalar(c, r6)
	L.StoreReg(a, r3, r4)
	return true
}

// jitSetElem: SetElem A B C. An existing element of an array that is not
// frozen, shared or lazy (whose elements may be shared) is overwritten in
// place; a typed array's element takes a Number in place (Float64: its
// bits; the integer kinds: the low bits of ToInt32, which are those of
// ToUint32 that numberToRaw stores; Uint8Clamped: clamped and rounded to
// even). Atom keys on ordinary objects use joAtomSlot. Every other case is run's call of setElemSlow, which the
// template's ExitHelper makes (jitSetElemSlow; for a typed array and a
// Number key that is typedArraySetNumber, run's own call there).
func jitSetElem(L *Lower) bool {
	a, b, c := L.A8(), L.B8(), L.C8()
	m := L.A
	typed, done, named := m.NewLabel(), m.NewLabel(), m.NewLabel()
	miss := L.ExitHelperAt(jitSetElemSlow, []int{a, b, c}, nil, done)
	joGuardObject(L, r0, r1, a, miss)
	joIndex(L, r2, b, named)
	m.BranchCmpMemImm(masm.Ne, w8, joMem(r0, joObjClass), int64(ClassArray), typed)
	m.BranchCmpMem(masm.BelowEq, w32, joMem(r0, joElemN), r2, miss)
	m.BranchTestMemImm(masm.NonZero, w8, joMem(r0, joObjFlags), int64(flagFrozen|flagShared|flagHasLazy|flagHostNode), miss)
	m.Load(w64, r5, joMem(r0, joElemP))
	m.ShlImm(w64, r3, r2, 4)
	m.Add(w64, r5, r5, r3)
	m.LoadPair(r3, r4, joMem(r5, 0))
	joBranchHole(L, r3, r4, miss)
	L.LoadReg(r6, r7, c)
	// A pointer store while the collector marks: Go makes it, with its
	// barrier (jitStoreElemLight), at the element's offset.
	marking := L.ExitLightAt(jitStoreElemLight, -1, jitSetElemSlowACB, []int{a, c, b}, func() {
		m.Load(w64, r8, joMem(r0, joElemP))
		m.Sub(w64, r8, r5, r8)
		L.SetArg(0, r8)
	}, done)
	joStoreValue(L, r5, r6, r7, r8, marking)
	m.Bind(done)
	add := L.ExitWideAt(jitAddElemLight, -1, jitSetElemSlow, []int{a, b, c}, nil, done)
	slotMarking := L.ExitLightAt(jitStoreSlotLight, -1, jitSetElemSlowACB, []int{a, c, b}, func() { L.SetArg(0, r5) }, done)
	m.Defer(func() {
		m.Bind(named)
		joAtomSlot(L, b, true, add, miss)
		m.Load(w64, r4, joMem(r0, joObjSlots))
		m.Add(w64, r4, r4, r5)
		L.LoadReg(r6, r7, c)
		joStoreValue(L, r4, r6, r7, r8, slotMarking)
		m.Jump(done)
		m.Bind(typed)
		joTypedWrite(L, c, miss)
		m.Jump(done)
	})
	return true
}

// jitAddElemLight adds an absent named key to an extensible, non-prototype
// object (joAtomSlot). Recheck the prototype on every add, including on
// shape transition hits. Only a plain chain ending at the first prototype
// can take this path, so the probe cannot invoke traps or resolve lazy
// properties. addNamed grows the slots and uses Go's write barriers.
func jitAddElemLight(r *Realm, _ *jitSite, in jitLightWideIn) (Value, bool) {
	o := in.In[0].AsObject()
	key := r.KeyFromString(in.In[1].AsString())
	if key.IsIndex() {
		return Value{}, false
	}
	if p := o.Proto(); p != nil {
		if p.class != ClassObject || p.flags&flagHasLazy != 0 || p.Proto() != nil || !protoChainAdds(p, key) {
			return Value{}, false
		}
	}
	o.addNamed(r, key, propCell{value: in.In[2], attrs: attrDefault})
	return Value{}, true
}

// jitSetElemSlow finishes SetElem A B C past the template's paths:
// R[A][R[B]] = R[C] through setElemSlow, which reads the frame's function
// for its strictness (the session stores the frame's pc at every exit).
func jitSetElemSlow(r *Realm, x *jitExit) error {
	return r.setElemSlow(x.In[0], x.In[1], x.In[2])
}

// jitSetElemSlowACB is jitSetElemSlow on the registers A, C, B: the light
// exit's order (jitStoreElemLight gets the first two).
func jitSetElemSlowACB(r *Realm, x *jitExit) error {
	return r.setElemSlow(x.In[0], x.In[2], x.In[1])
}

// joTypedWrite stores register v, a Number, into element R2 of the typed
// array R0 in place (numberToRaw), or branches to miss.
func joTypedWrite(L *Lower, v int, miss masm.Label) {
	m := L.A
	joGuardNumber(L, r6, r7, v, miss)
	joTypedElem(L, miss)
	f64, w4, w2, w1, clamp := m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel()
	m.JumpTable(r4, []masm.Label{
		elemInt8: w1, elemUint8: w1, elemUint8Clamped: clamp, elemInt16: w2, elemUint16: w2,
		elemInt32: w4, elemUint32: w4, elemFloat16: miss, elemFloat32: miss, elemFloat64: f64,
	}, miss)
	done := m.NewLabel()
	m.Bind(f64)
	m.Store(w64, joMem(r3, 0), r6)
	m.Jump(done)
	m.Defer(func() {
		// numberToRaw's Uint8Clamped: !(f > 0) (NaN too) is 0, f >= 255
		// is 255, else RoundToEven(f): i = trunc(f) and d = f - i, exact
		// for f < 255; i+1 when d > 0.5, i rounded up to even when d is
		// 0.5. (Adding 0.5 before truncating would round
		// 0.49999999999999994 to 1.)
		low, high, up, store := m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel()
		m.Bind(clamp)
		m.MoveBitsToDouble(f0, r6)
		m.MoveDoubleImm(f1, 0)
		m.BranchDouble(masm.FLeOrUnordered, f0, f1, low)
		m.MoveDoubleImm(f1, 255)
		m.BranchDouble(masm.FGe, f0, f1, high)
		m.BranchTruncateDoubleToInt32(r5, f0, miss) // 0 < f < 255: never taken
		m.ConvertInt32ToDouble(f1, r5)
		m.SubDouble(f1, f0, f1)
		m.MoveDoubleImm(f2, 0.5)
		m.BranchDouble(masm.FLt, f1, f2, store)
		m.BranchDouble(masm.FGt, f1, f2, up)
		m.BranchTestImm(masm.Zero, w32, r5, 1, store) // a tie: even stays
		m.Bind(up)
		m.AddImm(w32, r5, r5, 1)
		m.Jump(store)
		m.Bind(low)
		m.MoveImm(r5, 0)
		m.Jump(store)
		m.Bind(high)
		m.MoveImm(r5, 255)
		m.Bind(store)
		m.Store(w8, joMem(r3, 0), r5)
		m.Jump(done)
	})
	ints := func(l masm.Label, sz masm.Size) {
		m.Bind(l)
		m.MoveBitsToDouble(f0, r6)
		m.BranchTruncateDoubleToInt32(r5, f0, miss)
		m.Store(sz, joMem(r3, 0), r5)
		m.Jump(done)
	}
	ints(w4, w32)
	ints(w2, w16)
	ints(w1, w8)
	m.Bind(done)
}

// jitArrayPush: ArrayPush A B, the append of an array literal's element
// (Object.Push of one value): into room the inline elements have, when
// the array is extensible, not lazy, shared or a prototype (whose push
// bumps the epoch), has a writable length equal to its element count and
// no sparse elements (no ext at all, here). The element store is a heap
// pointer store: while the collector marks it is made here over a nil
// pointer word (the slot past the length), its pointer logged (jit_wb.go);
// otherwise, and when the log has no room (always under
// MOEJS_JIT_WBEXIT=1, convention 6), it leaves through the ExitOp.
func jitArrayPush(L *Lower) bool {
	a, b := L.A8(), L.B8()
	m := L.A
	miss := L.ExitOp()
	joGuardObject(L, r0, r1, a, miss)
	m.BranchCmpMemImm(masm.Ne, w8, joMem(r0, joObjClass), int64(ClassArray), miss)
	m.Load(w8, r2, joMem(r0, joObjFlags))
	m.AndImm(w32, r2, r2, int64(flagExtensible|flagHasLazy|flagShared|flagIsPrototype))
	m.BranchCmpImm(masm.Ne, w32, r2, int64(flagExtensible), miss)
	m.Load(w8, r2, joMem(r0, joObjBits))
	m.AndImm(w32, r2, r2, int64(bitInlineElems|bitLengthReadOnly|bitHasExt|bitSharedElems))
	m.BranchCmpImm(masm.Ne, w32, r2, int64(bitInlineElems), miss)
	m.Load(w32, r3, joMem(r0, joElemN))
	m.BranchCmpMem(masm.Ne, w32, joMem(r0, joObjAux), r3, miss)
	m.BranchCmpMem(masm.BelowEq, w32, joMem(r0, joElemC), r3, miss)
	m.Load(w64, r4, joMem(r0, joElemP))
	m.ShlImm(w64, r5, r3, 4)
	m.Add(w64, r4, r4, r5)
	if jitWBBuffered() {
		marking, back := m.NewLabel(), m.NewLabel()
		L.BranchWB(r2, marking)
		m.Bind(back)
		m.Defer(func() {
			m.Bind(marking)
			m.BranchCmpMemImm(masm.Ne, w64, joMem(r4, 0), 0, miss)
			m.Load(w64, r5, L.Reg(b, 0))
			m.BranchCmpImm(masm.Eq, w64, r5, 0, back)
			L.wbReserve(r2, 1, miss)
			L.wbBase(r1)
			m.Store(w64, wbAt(r1, r2, 1, 0), r5)
			m.Jump(back)
		})
	} else {
		L.BranchWB(r2, miss)
	}
	m.Copy16(joMem(r4, 0), L.Reg(b, 0))
	m.AddImm(w32, r3, r3, 1)
	m.Store(w32, joMem(r0, joElemN), r3)
	m.Store(w32, joMem(r0, joObjAux), r3)
	return true
}

// jitNewArrayK: NewArrayK A X, an array literal of constants, made in Go
// as coldOp makes it (newArrayConsts over the function's constants,
// shared unless the code is dynamic) through an ExitHelper: no frame
// copy, no second dispatch.
func jitNewArrayK(L *Lower) bool {
	m := L.A
	cont := m.NewLabel()
	m.Jump(L.ExitLightAt(jitNewArrayKLight, L.A8(), jitNewArrayKSlow, nil, nil, cont))
	m.Bind(cont)
	return true
}

// jitNewArrayKLight makes NewArrayK's array as a light helper: an
// allocation over the template's constants (the meta is the code's own).
func jitNewArrayKLight(r *Realm, s *jitSite, _, _ Value, _ uint64, _ uint32) (Value, bool) {
	lo, n := int(uint16(s.x)), int(s.x>>16)
	return ObjectValue(r.newArrayConsts(s.meta.consts[lo:lo+n:lo+n], s.meta.dyn&dynFlag == 0)), true
}

// jitStoreElemLight stores the value in.B into the element at byte offset
// in.Arg of the array in.A (SetElem's registers A, C, B, which its full
// helper, jitSetElemSlowACB, reads too), which the template found in
// place while the collector marks: Go's store, with its write barrier.
func jitStoreElemLight(_ *Realm, _ *jitSite, a, b Value, arg uint64, _ uint32) (Value, bool) {
	el := &(*inlineObject)(unsafe.Pointer(a.AsObject())).el
	*(*Value)(unsafe.Add(unsafe.Pointer(el.p), arg)) = b
	return Value{}, true
}

func jitNewArrayKSlow(r *Realm, x *jitExit) error {
	meta, xw := x.FD.meta, x.X(0)
	lo, n := int(uint16(xw)), int(xw>>16)
	x.SetOut(0, int(bytecode.DecodeA(x.W)), ObjectValue(r.newArrayConsts(meta.consts[lo:lo+n:lo+n], meta.dyn&dynFlag == 0)))
	return nil
}
