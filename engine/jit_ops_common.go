//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"unsafe"

	"github.com/MoeForge/moejs/internal/jit/masm"
)

// What the op templates (engine/jit_ops_*.go) share: the offsets
// of the engine's fields they read, taken from the types so that they
// follow the layout, and the guards and stores every family uses.
//
// Every template here performs no visible effect before its last guard,
// so each of its guards leaves through the instruction's ExitOp, which
// runs the whole instruction in Go. None of them needs an ExitHelper.

// Offsets of engine fields.
const (
	joWord = int32(unsafe.Sizeof(uintptr(0)))

	joObjShape    = int32(unsafe.Offsetof(Object{}.shape))
	joObjSlots    = int32(unsafe.Offsetof(Object{}.slots)) // the slice's data pointer
	joObjSlotsLen = joObjSlots + joWord
	joObjSlotsCap = joObjSlots + 2*joWord
	joObjClass    = int32(unsafe.Offsetof(Object{}.class))
	joObjFlags    = int32(unsafe.Offsetof(Object{}.flags))
	joObjPKind    = int32(unsafe.Offsetof(Object{}.pkind))
	joObjBits     = int32(unsafe.Offsetof(Object{}.bits))
	joObjAux      = int32(unsafe.Offsetof(Object{}.aux))

	joElemP = int32(unsafe.Offsetof(inlineObject{}.el) + unsafe.Offsetof(elemStore{}.p))
	joElemN = int32(unsafe.Offsetof(inlineObject{}.el) + unsafe.Offsetof(elemStore{}.n))
	joElemC = int32(unsafe.Offsetof(inlineObject{}.el) + unsafe.Offsetof(elemStore{}.c))

	joShapeParent = int32(unsafe.Offsetof(Shape{}.parent))
	joShapeProto  = int32(unsafe.Offsetof(Shape{}.proto))

	joICShape = int32(unsafe.Offsetof(ICEntry{}.Shape))
	joICEpoch = int32(unsafe.Offsetof(ICEntry{}.Epoch))
	joICLoc   = int32(unsafe.Offsetof(ICEntry{}.loc))

	joStrLen = int32(unsafe.Offsetof(String{}.n))

	joTA       = int32(unsafe.Offsetof(typedArrayObject{}.ta))
	joTAData   = joTA + int32(unsafe.Offsetof(typedArray{}.view)+unsafe.Offsetof(dataView{}.data))
	joTAOffset = joTA + int32(unsafe.Offsetof(typedArray{}.view)+unsafe.Offsetof(dataView{}.offset))
	joTALength = joTA + int32(unsafe.Offsetof(typedArray{}.view)+unsafe.Offsetof(dataView{}.length))
	joTAKind   = joTA + int32(unsafe.Offsetof(typedArray{}.kind))

	joABData     = int32(unsafe.Offsetof(arrayBuffer{}.data))
	joABLen      = joABData + joWord
	joABDetached = int32(unsafe.Offsetof(arrayBuffer{}.detached))
)

// The templates read a slice as {data, len, cap}, an elemStore's n and c
// and a String's n as 32-bit words, an Object's class, flags, pkind and
// bits as bytes, and an elemType as a byte.
var (
	_ [0]struct{} = [unsafe.Sizeof([]Value(nil)) - 3*unsafe.Sizeof(uintptr(0))]struct{}{}
	_ [0]struct{} = [unsafe.Sizeof(elemStore{}.n) - 4]struct{}{}
	_ [0]struct{} = [unsafe.Sizeof(String{}.n) - 4]struct{}{}
	_ [0]struct{} = [unsafe.Sizeof(Object{}.aux) - 4]struct{}{}
	_ [0]struct{} = [unsafe.Sizeof(Class(0)) + unsafe.Sizeof(payloadKind(0)) + unsafe.Sizeof(elemType(0)) - 3]struct{}{}
	_ [0]struct{} = [unsafe.Sizeof(ICEntry{}.loc) + unsafe.Sizeof(ICEntry{}.Epoch) - 8]struct{}{}
	_ [0]struct{} = [unsafe.Sizeof(dataView{}.length) - 8]struct{}{}
)

// The registers the templates use. Each template starts with all of them
// free and leaves none live (jit_lower.go).
const (
	r0 = masm.R0
	r1 = masm.R1
	r2 = masm.R2
	r3 = masm.R3
	r4 = masm.R4
	r5 = masm.R5
	r6 = masm.R6
	r7 = masm.R7
	r8 = masm.R8
	f0 = masm.F0
	f1 = masm.F1
	f2 = masm.F2

	w8  = masm.W8
	w16 = masm.W16
	w32 = masm.W32
	w64 = masm.W64
)

// joMem returns [base + disp].
func joMem(base masm.Reg, disp int32) masm.Addr { return masm.Mem(base, disp) }

// joGuardObject loads register i into ptr:bits and branches to miss unless
// it is an object (Value.IsObject: the object tag with a pointer; a number
// may have the tag's bits with no pointer). ptr then holds the *Object.
func joGuardObject(L *Lower, ptr, bits masm.Reg, i int, miss masm.Label) {
	L.LoadReg(ptr, bits, i)
	L.A.BranchCmpImm(masm.Ne, w64, bits, int64(tagObject), miss)
	L.A.BranchCmpImm(masm.Eq, w64, ptr, 0, miss)
}

// joGuardScalar branches to miss unless register i holds no pointer
// (Value.isScalar) and loads its bits as a float64 into f
// (Value.scalarFloat): a number, or a NaN for the other scalars.
func joGuardScalar(L *Lower, f masm.FReg, i int, miss masm.Label) {
	L.A.BranchCmpMemImm(masm.Ne, w64, L.Reg(i, 0), 0, miss)
	L.A.LoadDouble(f, L.Reg(i, 1))
}

// joGuardNumber branches to miss unless register i is a number
// (Value.IsNumber: no pointer, and not the reserved NaN prefix of the
// other scalars) and loads its bits into bits. Clobbers tmp.
func joGuardNumber(L *Lower, bits, tmp masm.Reg, i int, miss masm.Label) {
	L.A.BranchCmpMemImm(masm.Ne, w64, L.Reg(i, 0), 0, miss)
	L.A.Load(w64, bits, L.Reg(i, 1))
	L.A.ShrImm(w64, tmp, bits, 48)
	L.A.BranchCmpImm(masm.Eq, w64, tmp, int64(reservedPrefix>>48), miss)
}

// joStoreNumber stores f, which is not a NaN, into register i as a number
// (numberNotNaN, setScalar): its bits as they are, -0 included.
func joStoreNumber(L *Lower, i int, f masm.FReg) {
	L.A.StoreImm(w64, L.Reg(i, 0), 0)
	L.A.StoreDouble(L.Reg(i, 1), f)
}

// joStoreNumberValue stores f into register i as NumberValue boxes it:
// every NaN becomes the canonical one.
func joStoreNumberValue(L *Lower, i int, f masm.FReg) {
	a := L.A
	nan, done := a.NewLabel(), a.NewLabel()
	a.BranchDouble(masm.FUnordered, f, f, nan)
	joStoreNumber(L, i, f)
	a.Jump(done)
	a.Bind(nan)
	L.StoreScalarImm(i, canonicalNaN)
	a.Bind(done)
}

// joStoreBool stores Bool(b) into register i, b being 0 or 1 in a
// register (bitsTrue is bitsFalse | 1). Clobbers b.
func joStoreBool(L *Lower, i int, b masm.Reg) {
	L.A.OrImm(w64, b, b, int64(bitsFalse))
	L.StoreScalar(i, b)
}

// joICGuard tests the inline cache entry ic of the running frame against
// obj: it loads the entry's base into eb and obj's shape into sh, branches
// to shapeMiss when the entry's shape is not obj's and to epochMiss when
// its epoch is not the realm's (run's o.shape == e.Shape &&
// r.protoEpoch == e.Epoch). It returns the entry's address, which stays
// valid while eb does. Clobbers tmp.
func joICGuard(L *Lower, obj, sh, eb, tmp masm.Reg, ic int, shapeMiss, epochMiss masm.Label) masm.Addr {
	e := L.ICEntry(eb, ic)
	L.A.Load(w64, sh, joMem(obj, joObjShape))
	L.A.BranchCmpMem(masm.Ne, w64, e.Offset(joICShape), sh, shapeMiss)
	L.BranchEpochNe(e.Offset(joICEpoch), tmp, epochMiss)
	return e
}

// joHolderLoad reads the property an entry that obj hits records: it walks
// the holder's depth up from obj (ICEntry.Holder: as many prototypes as the
// entry's depth, which run trusts the entry for) and loads
// holder.slots[slot] into ptr:bits. obj and loc are clobbered; e's base
// must still be live when it starts.
func joHolderLoad(L *Lower, e masm.Addr, obj, loc, ptr, bits masm.Reg) {
	a := L.A
	near, deep, walk := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(w32, loc, e.Offset(joICLoc))
	// An own property (depth 0) falls through; the walk is out of line.
	a.BranchCmpImm(masm.AboveEq, w32, loc, 1<<24, deep)
	a.Bind(near)
	a.Defer(func() {
		a.Bind(deep)
		a.ShrImm(w32, ptr, loc, 24) // the depth, 1..255
		a.AndImm(w32, loc, loc, 0xFFFFFF)
		a.Bind(walk)
		a.Load(w64, obj, joMem(obj, joObjShape))
		a.Load(w64, obj, joMem(obj, joShapeProto))
		a.BranchSubImm(w32, masm.NonZero, ptr, ptr, 1, walk)
		a.Jump(near)
	})
	// loc is the slot here (depth 0, or masked on the walk): joSlotOffset
	// without its mask.
	a.ShlImm(w64, loc, loc, 4)
	a.Load(w64, obj, joMem(obj, joObjSlots))
	a.LoadPair(ptr, bits, masm.MemIdx(obj, loc, 1, 0))
}

// joSlotOffset turns the entry's loc in loc into the byte offset of its
// slot (ICEntry.Slot * 16).
func joSlotOffset(L *Lower, loc masm.Reg) {
	L.A.AndImm(w32, loc, loc, 0xFFFFFF)
	L.A.ShlImm(w64, loc, loc, 4)
}

// joStoreValue stores ptr:bits into the heap Value at [at] (an object's
// slot, an element) with the write barrier rule: while the collector
// marks, a store over a nil pointer word is made here (a scalar stores its
// bits word only; a pointer is logged, jit_wb.go), and a store over a
// pointer, or one the log has no room for (and every one but a scalar
// over a scalar under MOEJS_JIT_WBEXIT=1, convention 6), branches to miss
// before writing anything. Clobbers tmp, and bits once stored.
func joStoreValue(L *Lower, at, ptr, bits, tmp masm.Reg, miss masm.Label) {
	a := L.A
	marking, done := a.NewLabel(), a.NewLabel()
	L.BranchWB(tmp, marking)
	a.StorePair(joMem(at, 0), ptr, bits)
	a.Bind(done)
	a.Defer(func() {
		a.Bind(marking)
		if !jitWBBuffered() {
			a.BranchCmpImm(masm.Ne, w64, ptr, 0, miss)
			a.BranchCmpMemImm(masm.Ne, w64, joMem(at, 0), 0, miss)
			a.Store(w64, joMem(at, 8), bits)
			a.Jump(done)
			return
		}
		scalar := a.NewLabel()
		a.BranchCmpMemImm(masm.Ne, w64, joMem(at, 0), 0, miss)
		a.BranchCmpImm(masm.Eq, w64, ptr, 0, scalar)
		L.wbReserve(tmp, 1, miss)
		a.StorePair(joMem(at, 0), ptr, bits)
		L.wbBase(bits)
		a.Store(w64, wbAt(bits, tmp, 1, 0), ptr)
		a.Jump(done)
		a.Bind(scalar)
		a.Store(w64, joMem(at, 8), bits)
		a.Jump(done)
	})
}

// joIsHole branches to l when ptr:bits is the hole (Value.IsHole).
func joBranchHole(L *Lower, ptr, bits masm.Reg, l masm.Label) {
	a := L.A
	not := a.NewLabel()
	a.BranchCmpImm(masm.Ne, w64, bits, int64(bitsHole), not)
	a.BranchCmpImm(masm.Eq, w64, ptr, 0, l)
	a.Bind(not)
}
