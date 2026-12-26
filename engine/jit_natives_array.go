//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/masm"
)

// Array.prototype.push and pop in native code: a Call of the builtin (a
// FuncNative closure whose Go function is arrayProtoPush or arrayProtoPop)
// on a plain array is made at the head of the code's native stub
// (jcNativeStub), with no exit. DeltaBlue's OrderedCollection makes ~3,500
// of them an iteration, each a native exit and a call through Go
// (jitNatives, the frame's publication), which cost more than the
// interpreter's own call of the builtin (pushpop.js: 2784 instructions an
// iteration with B1, 2598 interpreted). Only the cases where the builtin
// changes nothing but the array's elements and length and the Call's
// register, and makes no pointer store that needs the barrier:
//
//   - push of one value into room the inline elements have (no growth, no
//     charge), while the collector does not mark: the store over the slot
//     past the length is a heap pointer store;
//   - pop of a non-empty array whose last element and the one below it are
//     no holes (a hole reads through the chain; removeIndex's
//     trimTrailingHoles would drop holes below the last), while the
//     collector does not mark: the last slot moves into the Call's
//     register (the frame: no barrier) and is cleared, a store over a
//     pointer word, whose barrier shades the old value while it marks.
//
// Both take the array as arrayProtoPush's fast path and Object.Push take
// it: an extensible ClassArray, not lazy, shared, a prototype (bumpEpoch),
// sealed or frozen, with inline elements, a writable length equal to their
// count and no ext (no sparse elements), and a prototype chain without
// indexed properties (indexFreeProtos). At MaxCallDepth the stub takes
// the call. These paths can skip publication even under a memory limit:
// neither can throw, run JavaScript, allocate or change the prototype
// epoch here. Growth always goes through the stub so Go can charge it.
//
// Every other case goes on into the stub as it was: R0, R1 and R3 are kept.
//
// Math.sqrt of a Number and Math.max and Math.min of two (jcNatMath) are
// made there too, as is Array.isArray for non-proxy arguments: they
// change nothing but the Call's register.

// jitNatPushFn and jitNatPopFn are the words a FunctionData's
// nat().native holds for the builtins: the funcvals of their Go functions.
var (
	jitNatPushFn    = jitFuncval(arrayProtoPush)
	jitNatPopFn     = jitFuncval(arrayProtoPop)
	jitNatKeysFn    = jitFuncval(objectKeys)
	jitNatIndexOfFn = jitFuncval(arrayProtoIndexOf)
	jitNatIsArrayFn = jitFuncval(arrayIsArray)
	jitNatSqrtFn    = jitMathFuncval(AtomSqrt)
	jitNatMaxFn     = jitMathFuncval(AtomMax)
	jitNatMinFn     = jitMathFuncval(AtomMin)
)

// jitMathFuncval returns the word of the Math function named name: its
// NativeFunc in mathFunctions, built once per process, which every realm's
// Math installs (keyDef.cell).
func jitMathFuncval(name *String) uintptr {
	for _, d := range mathFunctions {
		if d.name == name {
			return jitFuncval(d.fn)
		}
	}
	panic("engine: JIT: no Math." + name.GoString())
}

// jitFuncval returns the word of a NativeFunc value: its funcval's address,
// one per top-level function.
func jitFuncval(fn NativeFunc) uintptr { return *(*uintptr)(unsafe.Pointer(&fn)) }

// Offsets the paths read: a native function's Go function (its nativeState
// follows its FunctionData, which follows the Object header), and an ext's
// dense element count and sparse map.
const (
	jitNatFn       = jitFuncData + int32(unsafe.Sizeof(FunctionData{})) + int32(unsafe.Offsetof(nativeState{}.native))
	jitExtElemN    = int32(unsafe.Offsetof(objectExt{}.elements) + unsafe.Offsetof(elemStore{}.n))
	jitExtSparse   = int32(unsafe.Offsetof(objectExt{}.dictProps) + unsafe.Offsetof(dictProps{}.sparse))
	jitObjExt      = int32(unsafe.Offsetof(Object{}.ext))
	jitNatProtoMax = 8 // the longest chain walked; a longer one is the stub's
)

// jitNatIndexed lists indexedClasses (asserted).
var jitNatIndexed = [...]Class{ClassString, ClassProxy, ClassTypedArray, ClassArguments}

var _ [0]struct{} = [(1<<ClassString | 1<<ClassProxy | 1<<ClassTypedArray | 1<<ClassArguments) ^ indexedClasses]struct{}{}

// The paths read a NativeFunc's word and a map as one pointer word.
var (
	_ [0]struct{} = [unsafe.Sizeof(NativeFunc(nil)) - 8]struct{}{}
	_ [0]struct{} = [unsafe.Sizeof(map[uint32]propCell(nil)) - 8]struct{}{}
)

// jcNatArray emits array and math builtin paths at the head of the native stub:
// R0 = the call exit, R1 = the Call's word, R3 = its pc (all kept for the
// stub), ctx.arg[jitNatResume] = the address after the call. It falls
// through to the stub's code for every case it does not make. Clobbers R2,
// R4..R8 and F0.
func jcNatArray(L *Lower) {
	a := L.A
	stub, push := a.NewLabel(), a.NewLabel()
	// A Call with an undefined this (CallUndefThis) is the stub's: its
	// this is not R[A+1].
	a.BranchTestImm(masm.NonZero, w32, r1, int64(bytecode.CallUndefThis)<<24, stub)
	// R2 = the address of R[A]; R4 = the callee, a FuncNative closure
	// (jcNativeCall checked).
	a.ShrImm(w32, r2, r1, 8)
	a.AndImm(w32, r2, r2, 0xFF)
	a.ShlImm(w64, r2, r2, 4)
	a.Add(w64, r2, r2, masm.Frame)
	a.Load(w64, r4, joMem(r2, 0))
	a.Load(w64, r5, joMem(r4, jitNatFn))
	a.MovePtr(r6, jitNatPushFn)
	a.BranchCmp(masm.Eq, w64, r5, r6, push)
	a.MovePtr(r6, jitNatPopFn)
	pop := a.NewLabel()
	a.BranchCmp(masm.Eq, w64, r5, r6, pop)
	isArray := a.NewLabel()
	a.MovePtr(r6, jitNatIsArrayFn)
	a.BranchCmp(masm.Eq, w64, r5, r6, isArray)
	a.Defer(func() {
		a.Bind(isArray)
		// IsArray observes only the argument's class. Proxies can throw or
		// unwrap to an array, so keep them on the ordinary builtin path.
		jcNatArgc(L, 1, stub)
		no, yes, store := a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.BranchCmpMemImm(masm.Ne, w64, joMem(r2, 40), int64(tagObject), no)
		a.Load(w64, r4, joMem(r2, 32))
		a.BranchCmpImm(masm.Eq, w64, r4, 0, no)
		a.BranchCmpMemImm(masm.Eq, w8, joMem(r4, joObjClass), int64(ClassProxy), stub)
		a.BranchCmpMemImm(masm.Eq, w8, joMem(r4, joObjClass), int64(ClassArray), yes)
		a.Bind(no)
		a.MoveImm(r6, int64(bitsFalse))
		a.Jump(store)
		a.Bind(yes)
		a.MoveImm(r6, int64(bitsTrue))
		a.Bind(store)
		a.MoveImm(r7, 0)
		a.StorePair(joMem(r2, 0), r7, r6)
		a.JumpMem(L.Ctx(jitCtxArg + 8*jitNatResume))
	})
	// Object.keys can allocate the result in Go without publishing
	// the caller. jitCallBuiltin checks the argument before doing so.
	a.MovePtr(r6, jitNatKeysFn)
	a.BranchCmp(masm.Eq, w64, r5, r6, L.leaveLabel())
	indexOf := a.NewLabel()
	a.MovePtr(r6, jitNatIndexOfFn)
	a.BranchCmp(masm.Eq, w64, r5, r6, indexOf)
	a.Defer(func() {
		a.Bind(indexOf)
		jcNatIndexOf(L, stub)
	})
	jcNatMath(L, stub)
	a.Bind(pop)
	// pop: a plain array, not empty, no hole at its last element or the
	// one below it, the collector not marking (the clear overwrites a
	// pointer word: its barrier shades the value it held, which moves to
	// the frame, a stack the collector may have scanned already).
	jcNatPlainArray(L, stub)
	L.BranchWB(r7, stub)
	a.Load(w32, r6, joMem(r4, joElemN))
	a.BranchCmpImm(masm.Eq, w32, r6, 0, stub)
	a.SubImm(w32, r6, r6, 1)
	a.Load(w64, r7, joMem(r4, joElemP))
	a.ShlImm(w64, r8, r6, 4)
	a.Add(w64, r7, r7, r8)
	a.LoadPair(r5, r8, joMem(r7, 0))
	joBranchHole(L, r5, r8, stub)
	last := a.NewLabel()
	a.BranchCmpImm(masm.Eq, w32, r6, 0, last)
	a.LoadPair(r5, r8, joMem(r7, -16))
	joBranchHole(L, r5, r8, stub)
	a.Bind(last)
	a.Copy16(joMem(r2, 0), joMem(r7, 0))
	a.MoveImm(r5, 0)
	a.StorePair(joMem(r7, 0), r5, r5)
	a.Store(w32, joMem(r4, joElemN), r6)
	a.Store(w32, joMem(r4, joObjAux), r6)
	a.JumpMem(L.Ctx(jitCtxArg + 8*jitNatResume))
	a.Defer(func() {
		// push: one argument, a plain array, room in its elements, the
		// collector not marking.
		a.Bind(push)
		a.ShrImm(w32, r5, r1, 16)
		a.AndImm(w32, r5, r5, 0xFF)
		a.BranchCmpImm(masm.Ne, w32, r5, 1, stub)
		jcNatPlainArray(L, stub)
		a.Load(w32, r6, joMem(r4, joElemN))
		a.BranchCmpMem(masm.BelowEq, w32, joMem(r4, joElemC), r6, stub)
		L.BranchWB(r7, stub)
		a.Load(w64, r7, joMem(r4, joElemP))
		a.ShlImm(w64, r8, r6, 4)
		a.Add(w64, r7, r7, r8)
		a.Copy16(joMem(r7, 0), joMem(r2, 32))
		a.AddImm(w32, r6, r6, 1)
		a.Store(w32, joMem(r4, joElemN), r6)
		a.Store(w32, joMem(r4, joObjAux), r6)
		// R[A] = Uint32Value(the new length): a Number's bits, no pointer.
		a.ConvertUint32ToDouble(f0, r6)
		a.MoveDoubleToBits(r6, f0)
		a.MoveImm(r7, 0)
		a.StorePair(joMem(r2, 0), r7, r6)
		a.JumpMem(L.Ctx(jitCtxArg + 8*jitNatResume))
	})
	a.Bind(stub)
}

// jcNatIndexOf searches short dense arrays. No prototype guard is
// needed: a hole leaves before any observable work, so Go can repeat
// the search, including HasProperty. Stay below the first interrupt
// poll and take only exact int32 fromIndex values.
// R2 points at R[A], R4 holds the array and R5 the index.
func jcNatIndexOf(L *Lower, stub masm.Label) {
	a := L.A
	a.BranchCmpMemImm(masm.Ne, w64, L.Ctx(jitCtxMemLim), 0, stub)
	a.Load(w64, r7, L.Ctx(jitCtxDepthAt))
	a.BranchCmpMemImm(masm.Ge, w32, joMem(r7, 0), MaxCallDepth, stub)
	a.BranchCmpMemImm(masm.Ne, w64, joMem(r2, 24), int64(tagObject), stub)
	a.Load(w64, r4, joMem(r2, 16))
	a.BranchCmpImm(masm.Eq, w64, r4, 0, stub)
	a.BranchCmpMemImm(masm.Ne, w8, joMem(r4, joObjClass), int64(ClassArray), stub)
	a.BranchTestMemImm(masm.Zero, w8, joMem(r4, joObjBits), int64(bitInlineElems), stub)
	a.Load(w32, r6, joMem(r4, joElemN))
	a.BranchCmpImm(masm.Above, w32, r6, min(64, interruptStride-1), stub)
	a.BranchCmpMem(masm.Ne, w32, joMem(r4, joObjAux), r6, stub)

	start, loop, next, found := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.MoveImm(r5, 0)
	a.ShrImm(w32, r7, r1, 16)
	a.AndImm(w32, r7, r7, 0xff)
	a.BranchCmpImm(masm.Eq, w32, r7, 1, start)
	a.BranchCmpImm(masm.Ne, w32, r7, 2, stub)
	jcNatNumber(L, r7, r8, 48, stub)
	a.MoveBitsToDouble(f0, r7)
	a.BranchConvertDoubleToInt32(r5, f0, stub, false)
	a.BranchCmpImm(masm.Ge, w32, r5, 0, start)
	a.Add(w32, r5, r5, r6)
	a.BranchCmpImm(masm.Ge, w32, r5, 0, start)
	a.MoveImm(r5, 0)
	a.Bind(start)
	a.BranchCmp(masm.Below, w32, r5, r6, loop)
	absent := a.NewLabel()
	a.Bind(absent)
	a.MoveImm(r5, -1)
	a.Bind(found)
	a.ConvertInt32ToDouble(f0, r5)
	jcNatStoreNumber(L)

	a.Bind(loop)
	a.Load(w64, r6, joMem(r4, joElemP))
	a.ShlImm(w64, r7, r5, 4)
	a.Add(w64, r6, r6, r7)
	a.LoadPair(r7, r8, joMem(r6, 0))
	joBranchHole(L, r7, r8, stub)
	scalar := a.NewLabel()
	a.BranchCmpImm(masm.Eq, w64, r7, 0, scalar)
	a.BranchCmpMem(masm.Ne, w64, joMem(r2, 40), r8, next)
	a.Load(w64, r6, joMem(r2, 32))
	a.BranchCmp(masm.Eq, w64, r6, r7, found)
	// Distinct string and BigInt pointers can still compare equal.
	jcSameBitsDiffer(L, r7, r8, r6, r8, next)
	a.Jump(stub)

	a.Bind(scalar)
	a.BranchCmpMemImm(masm.Ne, w64, joMem(r2, 32), 0, next)
	a.ShrImm(w64, r6, r8, 48)
	number := a.NewLabel()
	a.BranchCmpImm(masm.Ne, w32, r6, int64(reservedPrefix>>48), number)
	a.BranchCmpMem(masm.Eq, w64, joMem(r2, 40), r8, found)
	a.Jump(next)
	a.Bind(number)
	// Ordered equality joins the zeros and rejects NaN, including
	// the reserved NaNs used for non-number scalars.
	a.MoveBitsToDouble(f0, r8)
	a.LoadDouble(f1, joMem(r2, 40))
	a.BranchDouble(masm.FEq, f0, f1, found)
	a.Bind(next)
	a.AddImm(w32, r5, r5, 1)
	a.BranchCmpMem(masm.Above, w32, joMem(r4, joElemN), r5, loop)
	a.Jump(absent)
}

// jcNatPlainArray branches to miss unless the call depth is below
// MaxCallDepth and R[A+1] (R2 = the address of R[A]) is a plain array
// (jcNatArray) whose prototype chain has no indexed properties, and
// leaves the array in R4. Clobbers R5, R7, R8.
func jcNatPlainArray(L *Lower, miss masm.Label) {
	a := L.A
	a.Load(w64, r7, L.Ctx(jitCtxDepthAt))
	a.BranchCmpMemImm(masm.Ge, w32, joMem(r7, 0), MaxCallDepth, miss)
	a.BranchCmpMemImm(masm.Ne, w64, joMem(r2, 16+8), int64(tagObject), miss)
	a.Load(w64, r4, joMem(r2, 16))
	a.BranchCmpImm(masm.Eq, w64, r4, 0, miss)
	a.BranchCmpMemImm(masm.Ne, w8, joMem(r4, joObjClass), int64(ClassArray), miss)
	a.Load(w8, r5, joMem(r4, joObjFlags))
	a.AndImm(w32, r5, r5, int64(flagExtensible|flagHasLazy|flagShared|flagIsPrototype|flagSealed|flagFrozen|flagHostNode))
	a.BranchCmpImm(masm.Ne, w32, r5, int64(flagExtensible), miss)
	a.Load(w8, r5, joMem(r4, joObjBits))
	a.AndImm(w32, r5, r5, int64(bitInlineElems|bitLengthReadOnly|bitHasExt|bitSharedElems|7<<hostKindShift))
	a.BranchCmpImm(masm.Ne, w32, r5, int64(bitInlineElems), miss)
	a.Load(w32, r5, joMem(r4, joElemN))
	a.BranchCmpMem(masm.Ne, w32, joMem(r4, joObjAux), r5, miss)
	// indexFreeProtos: R7 walks the chain, R8 counts.
	loop, done := a.NewLabel(), a.NewLabel()
	a.MoveImm(r8, jitNatProtoMax)
	a.Load(w64, r7, joMem(r4, joObjShape))
	a.Load(w64, r7, joMem(r7, joShapeProto))
	a.Bind(loop)
	a.BranchCmpImm(masm.Eq, w64, r7, 0, done)
	a.BranchSubImm(w64, masm.Signed, r8, r8, 1, miss)
	jcNatIndexFree(L, r7, r5, miss)
	a.Load(w64, r7, joMem(r7, joObjShape))
	a.Load(w64, r7, joMem(r7, joShapeProto))
	a.Jump(loop)
	a.Bind(done)
}

// jcNatIndexFree branches to miss when the prototype p (an *Object) has
// what indexFreeProtos takes for indexed properties: an ext with dense
// elements or a sparse map (here: any map, whose count native code does
// not read), an array with a length, an indexed class (indexedClasses), a
// lazy object (indexFreeProtos takes only a host sentinel; every lazy one
// here). Clobbers tmp.
func jcNatIndexFree(L *Lower, p, tmp masm.Reg, miss masm.Label) {
	a := L.A
	a.BranchTestMemImm(masm.NonZero, w8, joMem(p, joObjFlags), int64(flagHasLazy), miss)
	noExt := a.NewLabel()
	a.BranchTestMemImm(masm.Zero, w8, joMem(p, joObjBits), int64(bitHasExt), noExt)
	a.Load(w64, tmp, joMem(p, jitObjExt))
	a.BranchCmpMemImm(masm.Ne, w32, joMem(tmp, jitExtElemN), 0, miss)
	a.BranchCmpMemImm(masm.Ne, w64, joMem(tmp, jitExtSparse), 0, miss)
	a.Bind(noExt)
	a.Load(w8, tmp, joMem(p, joObjClass))
	for _, c := range jitNatIndexed {
		a.BranchCmpImm(masm.Eq, w32, tmp, int64(c), miss)
	}
	ok := a.NewLabel()
	a.BranchCmpImm(masm.Ne, w32, tmp, int64(ClassArray), ok)
	a.BranchCmpMemImm(masm.Ne, w32, joMem(p, joObjAux), 0, miss)
	a.Bind(ok)
}

// jcNatMath emits Math.sqrt of one Number and Math.max and Math.min of two
// at the stub's head, after push and pop (R2 = the address of R[A], R5 =
// the callee's Go function): the result, a Number, into R[A], and native
// code goes on after the call. RayTrace makes ~8,000 of them an
// iteration. A NaN result is the canonical one (NumberValue); max and min
// order -0 below +0 (mathMax, mathMin). Any other callee, argument count
// or argument, and the call depth limit (callAt's RangeError), go on to
// the stub (stub). The Math object as this is not read. Clobbers R6, R7,
// R8 and F0, F1.
func jcNatMath(L *Lower, stub masm.Label) {
	a := L.A
	sqrt, two := a.NewLabel(), a.NewLabel()
	a.MovePtr(r6, jitNatSqrtFn)
	a.BranchCmp(masm.Eq, w64, r5, r6, sqrt)
	a.MovePtr(r6, jitNatMaxFn)
	a.BranchCmp(masm.Eq, w64, r5, r6, two)
	a.MovePtr(r6, jitNatMinFn)
	a.BranchCmp(masm.Ne, w64, r5, r6, stub)
	a.Bind(two)
	a.Defer(func() {
		// Math.sqrt(x), x a Number.
		a.Bind(sqrt)
		jcNatArgc(L, 1, stub)
		jcNatNumber(L, r6, r7, 32, stub)
		a.MoveBitsToDouble(f0, r6)
		a.SqrtDouble(f0, f0)
		jcNatStoreNumber(L)
	})
	// Math.max(x, y) and Math.min(x, y), both Numbers; R5 tells which.
	jcNatArgc(L, 2, stub)
	jcNatNumber(L, r6, r7, 32, stub)
	jcNatNumber(L, r8, r7, 48, stub)
	a.MoveBitsToDouble(f0, r6)
	a.MoveBitsToDouble(f1, r8)
	nan, equal, done := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.MovePtr(r7, jitNatMaxFn) // R5 == R7: max
	a.BranchDouble(masm.FUnordered, f0, f1, nan)
	a.BranchDouble(masm.FEq, f0, f1, equal)
	isMax, takeY := a.NewLabel(), a.NewLabel()
	a.BranchCmp(masm.Eq, w64, r5, r7, isMax)
	a.BranchDouble(masm.FLt, f1, f0, takeY) // min: y < x
	a.Jump(done)
	a.Bind(isMax)
	a.BranchDouble(masm.FGt, f1, f0, takeY) // max: y > x
	a.Jump(done)
	a.Bind(takeY)
	a.Move(w64, r6, r8)
	a.Jump(done)
	a.Bind(equal)
	// Equal: the same bits, or +0 and -0 (the sign bit only): max takes
	// the bits ANDed (+0 when either is), min ORed (-0 when either is).
	or := a.NewLabel()
	a.BranchCmp(masm.Ne, w64, r5, r7, or)
	a.And(w64, r6, r6, r8)
	a.Jump(done)
	a.Bind(or)
	a.Or(w64, r6, r6, r8)
	a.Jump(done)
	a.Bind(nan)
	a.MoveImm(r6, int64(canonicalNaN))
	a.Bind(done)
	a.MoveBitsToDouble(f0, r6)
	jcNatStoreNumber(L)
}

// jcNatArgc branches to stub unless the Call (its word in R1) passes n
// arguments, and at the call depth limit (callAt's RangeError).
func jcNatArgc(L *Lower, n int64, stub masm.Label) {
	a := L.A
	a.ShrImm(w32, r7, r1, 16)
	a.AndImm(w32, r7, r7, 0xFF)
	a.BranchCmpImm(masm.Ne, w32, r7, n, stub)
	a.Load(w64, r7, L.Ctx(jitCtxDepthAt))
	a.BranchCmpMemImm(masm.Ge, w32, joMem(r7, 0), MaxCallDepth, stub)
}

// jcNatNumber loads into bits the bits of the Number at R2+off (an
// argument register of the Call), or branches to stub when it holds no
// Number. Clobbers tmp.
func jcNatNumber(L *Lower, bits, tmp masm.Reg, off int32, stub masm.Label) {
	a := L.A
	a.BranchCmpMemImm(masm.Ne, w64, joMem(r2, off), 0, stub)
	a.Load(w64, bits, joMem(r2, off+8))
	a.ShrImm(w64, tmp, bits, 48)
	a.BranchCmpImm(masm.Eq, w64, tmp, int64(reservedPrefix>>48), stub)
}

// jcNatStoreNumber stores F0 into R[A] (R2) as NumberValue boxes it (a NaN
// as the canonical one) and goes on after the call.
func jcNatStoreNumber(L *Lower) {
	a := L.A
	num, store := a.NewLabel(), a.NewLabel()
	a.MoveDoubleToBits(r6, f0)
	a.BranchDouble(masm.FUnordered, f0, f0, num) // FUnordered: a NaN
	a.Jump(store)
	a.Bind(num)
	a.MoveImm(r6, int64(canonicalNaN))
	a.Bind(store)
	a.MoveImm(r7, 0)
	a.StorePair(joMem(r2, 0), r7, r6)
	a.JumpMem(L.Ctx(jitCtxArg + 8*jitNatResume))
}

// jitMapOne specializes a published map call with a single argument on
// a one-element array. Keep the frame and the fourth argument slot:
// callback stack traces include Array.map, and a callback may enable
// memory accounting. With default species and one present element there
// is no next lookup, even if the callback mutates the receiver.
func (r *Realm) jitMapOne(this Value, args []Value) (Value, error) {
	if !this.IsObject() || !args[0].IsObject() || r.callDepth >= MaxCallDepth {
		return arrayProtoMap(r, this, args)
	}
	o, fn := this.AsObject(), args[0].AsObject()
	if o.class != ClassArray || o.arrayLen() != 1 || o.shape != r.arrayRoot || o.lazyOrDict() || fn.class != ClassFunction {
		return arrayProtoMap(r, this, args)
	}
	fd := fn.funcData()
	v, ok := denseElement(o, 0)
	if !ok || fd.kind != FuncBytecode && fd.kind != funcJIT || !r.speciesIntact() {
		return arrayProtoMap(r, this, args)
	}
	if jitCfg.stats {
		jitStats.mapOne.Add(1)
	}
	a := r.NewArrayLen(1)
	argv := r.pushArgs(4)
	argv[0], argv[1], argv[2], argv[3] = v, IntValue(0), this, ObjectValue(a)
	// CallObject with the builtin still counted, so no job drain. A
	// callback that runs in the interpreter stays there.
	r.callDepth++
	var val Value
	var err error
	if fd.kind == FuncBytecode {
		val, err = r.enterFrame(fn, fd, Undefined(), argv[:3])
	} else {
		val, err = r.jitEnterFrame(fn, fd, Undefined(), argv[:3])
	}
	r.callDepth--
	r.popArgs(4)
	if err != nil {
		return Undefined(), err
	}
	a.elems()[0] = val
	return ObjectValue(a), nil
}
