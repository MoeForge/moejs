// Package opt is the D tier of the moejs JIT: it compiles hot regions of a
// bytecode function (a loop, or a whole small function) to machine code in
// which int32 and double values live unboxed in machine registers, element
// accesses on dense arrays and typed arrays have their bounds checks
// hoisted, calls to a known callee jump to its code directly, and
// allocation sites of a known final shape take pre-shaped objects from a
// pool.
//
// The package is pure Go and builds on every target. It consumes the
// interfaces below, which the engine implements: the bytecode function,
// the observed operand kinds per pc (Feedback), the baseline's pc map and
// the frame and context conventions (Conv, Layout). It produces machine code for one
// region (Region) with its entry and side-exit metadata. The numbered
// conventions in this package's comments are the engine's (engine/jit_doc.go).
//
// Side exits (convention 8): every guard failure stores every live value
// back into its frame slot as a boxed Value and jumps to the baseline code
// for the exit pc. A region never calls Go and never resumes after an exit:
// the baseline re-enters the region the next time it reaches the region's
// entry pc. So the D tier needs no deoptimization machinery of its own.
package opt

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
)

// Kinds is a set of kinds of value observed at a feedback site.
type Kinds uint16

// The kinds. KInt32 and KDouble together are the numbers: a number whose
// value is an int32 other than -0 is observed as KInt32, any other number
// (fractions, |x| >= 2^31, -0, NaN, infinities) as KDouble.
const (
	KInt32      Kinds = 1 << iota // a number that is an int32 (not -0)
	KDouble                       // any other number
	KBool                         // true or false
	KUndefined                    // undefined
	KNull                         // null
	KString                       // a string
	KObject                       // an object of ClassObject with named properties in shape mode
	KArray                        // an Array with inline dense elements (bitInlineElems)
	KTypedArray                   // a typed array; Site.Elem has its element kind
	KFunction                     // a bytecode or native function object
	KOther                        // anything else (symbol, bigint, hole, proxy, exotic objects)
)

// KNumber is the kinds of a number of any value.
const KNumber = KInt32 | KDouble

// Has reports whether every kind of m is in k.
func (k Kinds) Has(m Kinds) bool { return k&m == m }

// Only reports whether k is not empty and holds no kind outside m.
func (k Kinds) Only(m Kinds) bool { return k != 0 && k&^m == 0 }

// String spells the set.
func (k Kinds) String() string {
	if k == 0 {
		return "none"
	}
	names := [...]string{"int32", "double", "bool", "undefined", "null", "string", "object", "array", "typedarray", "function", "other"}
	s := ""
	for i, n := range names {
		if k&(1<<i) != 0 {
			if s != "" {
				s += "|"
			}
			s += n
		}
	}
	return s
}

// ElemPoly is Site.Elem when typed arrays of more than one element kind
// were observed.
const ElemPoly = 0xFF

// ShapePoly and CalleePoly mark a Site whose shape or callee varied.
// They are compared against, never dereferenced, and each is the address
// of a variable of its own that is a valid object of the type the field
// otherwise holds, so a conversion that runs before the comparison (bug
// 19: inlineTargets converted Site.Callee to *bytecode.Function first; a
// one-byte marker is misaligned for it, and checkptr under -race stopped
// the process) reads a zero value instead of crashing. CalleePoly is a
// zero *bytecode.Function; the engine's shapes are not a type this
// package knows, so ShapePoly is a word-aligned block (nothing converts
// it: shapes are not recorded). The two differ: a site's shape and
// callee are two questions.
var (
	ShapePoly  = unsafe.Pointer(&shapePolyMarker)
	CalleePoly = unsafe.Pointer(&calleePolyMarker)

	shapePolyMarker  [32]uint64
	calleePolyMarker bytecode.Function
)

// Site is the feedback of one bytecode instruction, which the baseline
// code collects in a side table reached through the session context. The
// baseline records, when it runs the instruction, the kinds of the values
// in the operand positions below; a position an instruction has no operand
// for stays zero.
//
// Positions:
//
//	Kinds[0]: the result, the value the instruction wrote to its destination
//	          (R[A]); for SetElem, SetProp and DefineField the value stored.
//	Kinds[1]: the first register the instruction read: R[B] of an ABC or AB
//	          op, R[A] of a compare-and-branch, the object of GetElem,
//	          GetLen, GetProp, SetElem and SetProp, the callee of Call and New.
//	Kinds[2]: the second register read: R[C], R[X] of a compare-and-branch,
//	          the key of GetElem and SetElem, `this` of Call.
//
// Elem is the engine's element kind of the typed arrays seen in position 1
// (ElemPoly when several). Shape is, for New, NewObject and NewObjectLit,
// the shape the result had after the constructor or literal completed
// (ShapePoly when it varied, nil when not recorded). Callee is, for Call
// and New, the *bytecode.Function (the template, which every closure of
// one function literal shares, in every realm) of the one function seen
// as the callee; CalleePoly when calls saw several templates or a callee
// that is not a bytecode function; nil when none. The owner of the table
// keeps the shape and the callee alive while the table does; a compiled
// region embeds them (Region.Refs), so its owner keeps them alive as long
// as the region's code may run.
type Site struct {
	Count  uint32 // executions, saturating
	Exits  uint32 // side exits of D regions at this pc, saturating (Options.MaxExits)
	Kinds  [3]Kinds
	Elem   uint8
	Shape  unsafe.Pointer
	Callee unsafe.Pointer
}

// CalleeFeedback is implemented by a Feedback that can also give the
// feedback of a callee (Site.Callee), which inlining needs.
type CalleeFeedback interface {
	CalleeFeedback(callee *bytecode.Function) Feedback
}

// MaxPolyCallees is the most templates a polymorphic Call site's inlining
// dispatches on.
const MaxPolyCallees = 4

// PolyCalleeFeedback is implemented by a Feedback that can also give the
// templates a Call site whose Site.Callee is CalleePoly called: each one,
// in no particular order, when every callee seen was a closure of one of
// at most MaxPolyCallees templates; nil else (more templates, or a callee
// that is not a bytecode function). Inlining dispatches on them by
// template (inline.go).
type PolyCalleeFeedback interface {
	Callees(pc int) []*bytecode.Function
}

// Feedback is the observed behaviour of one bytecode function in the
// realm the region is compiled for.
type Feedback interface {
	// Site returns the feedback of the instruction at pc. A pc without
	// feedback (an instruction that never ran) returns the zero Site.
	Site(pc int) Site
	// BackEdges returns how many times the jump at pc, one whose offset
	// is negative (a loop's back edge in the bytecode), was taken; zero
	// for any other pc.
	BackEdges(pc int) uint32
}

// Baseline is the pc map of the baseline code of the same function
// (convention 8): where the baseline's native code for a bytecode pc
// starts, for every pc that is a branch target, an exception handler or a
// resume point. Side exits jump there.
type Baseline interface {
	// NativeOffset returns the offset, from the start of the baseline
	// code of the function, of the code for pc, and whether pc has one.
	NativeOffset(pc int) (off uint32, ok bool)
}

// ThisConv describes the running frame's this: the context word Rec holds
// the address of the frame's record, whose this, a Value, is at RecThis
// (an arrow function's record holds its captured this). Without
// Supported a region reads no this of its own frame (LoadThis and
// CoerceThis end it).
type ThisConv struct {
	Supported    bool
	Rec, RecThis int32
}

// BaselineAddrs is a Baseline whose code is in place: NativeAddr returns
// the address of the code for pc (its NativeOffset from the code's start).
// A function region's Ret then jumps to the baseline's code for the Ret
// itself, past the exit stub: its result is boxed in its slot, where the
// baseline's Ret reads it, and no exit word is written (the exit is not
// counted).
type BaselineAddrs interface {
	Baseline
	NativeAddr(pc int) (uintptr, bool)
}

// Target is the CPU the region is compiled for.
type Target uint8

const (
	AMD64 Target = iota + 1
	ARM64
)

// Conv is the frame and context convention the baseline code runs under
// (JS registers as 16-byte Values in an array on the goroutine stack, a
// frame base and a context in fixed registers; native code never calls
// Go but exits to the session), which the region's code shares.
// Offsets are in bytes from the context register. A field that is -1 names
// a facility the context does not provide; the compiler then emits no
// code that needs it (no allocation-site shapes without a pool, no fuel
// check without a fuel counter).
type Conv struct {
	// FrameReg holds the base of the current frame: register i of the
	// frame is at FrameReg + 16*i. CtxReg holds the session context. On
	// amd64 these are machine register numbers (R12 = 12, R13 = 13).
	FrameReg, CtxReg uint8

	// Fuel is the context's int64 back-edge budget: the region decrements
	// it on every back edge and exits (to the baseline at the loop header,
	// which exits to Go for the fuel refill) when it goes negative.
	Fuel int32

	// Scratch is a raw area of ScratchWords 8-byte words in the context
	// where the region keeps values no frame slot holds (hoisted element
	// bases and lengths that did not get a register). Nothing in it is a
	// pointer the collector needs to see: every pointer kept there is a
	// copy of one a frame slot or an object the frame reaches still holds.
	Scratch      int32
	ScratchWords int32

	// WBFlag is the context word holding the address of the runtime's
	// write barrier flag (runtime.writeBarrier.enabled, a byte): a heap
	// pointer store tests it and side-exits while it is set, so that Go
	// performs the store with its barrier (convention 6).
	WBFlag int32

	// Pool, PoolIdx and PoolLen describe the Go-refilled allocation pool:
	// Pool holds the address of an array of PoolLen object pointers, of
	// which PoolIdx (an 8-byte word) have been taken. An allocation site
	// takes pool[PoolIdx] and increments PoolIdx; the region exits (at the
	// allocating pc, ExitPool) when the pool is empty, and Go refills it.
	// The objects in the pool are plain objects (class ClassObject, flags
	// FlagExtensible only, no shape yet) whose slots slice has length 0 and
	// capacity PoolSlots, its storage right after the header (the engine's
	// object4 class for PoolSlots 4). The region sets the shape and the
	// slots' length and fills them; the slots it does not fill stay zero,
	// as Go allocated them. Native code never clears a pool slot: an object
	// stays reachable from the pool until Go overwrites the slot.
	//
	// PoolOK is the context byte that is nonzero while the pool may be
	// used: the engine clears it for a realm with a memory limit, whose
	// objects are charged one by one when they are made (charging at
	// refill time is not the same), and the region then exits instead.
	//
	// PlainRoot is the context word holding the realm's root shape of
	// plain objects (r.plainRoot), the shape of NewObject's {}.
	Pool, PoolIdx, PoolLen int32
	PoolSlots              int32
	PoolOK                 int32
	PlainRoot              int32

	// Epoch is the context word holding the realm's protoEpoch (a uint32),
	// and ICTable the one holding the address of the realm's inline-cache
	// table (r.ic, which may move between entries). ICBase is the offset
	// of the running frame's IC base, in bytes, in the context (the
	// baseline keeps the function's icBase*16 there, per frame). An
	// inline cache entry of index i is then at [ICTable] + [ICBase] + 16*i.
	Epoch, ICTable, ICBase int32

	// Exit is how a side exit reaches the baseline: ExitReloc (the exit
	// jumps to an absolute address that the owner patches, see Reloc) or
	// ExitCtx (the exit writes the exit word to the context at ExitPC
	// and jumps to the address at ExitStub; the stub finds the baseline
	// code for the pc of the running frame's function). The exit word
	// is 8 bytes: the bytecode pc in its low 32 bits and ExitFlagEntry
	// in bit 32 when the exit is an entry exit (see Region.Exits): the
	// baseline must run the instruction at pc at least once before it
	// enters the region at that pc again, else the two would loop.
	Exit             ExitMode
	ExitPC, ExitStub int32

	// This is how a region reads its own frame's this (LoadThis and
	// CoerceThis outside an inlined callee, whose this is the call's).
	This ThisConv

	// Global is the context word holding the realm's global object
	// (r.Global), or -1: GetGlobal and SetGlobal then end the region.
	Global int32

	// Realm is the context word holding the running realm (*Realm), which
	// an inlined call compares with the callee's (CallConv.Inline), or -1.
	Realm int32

	// Env is the context word holding the running frame's closure
	// environment (*Env: a header Value whose pointer word is the parent,
	// followed by the slots), or -1 when the baseline keeps it elsewhere;
	// the region then compiles no environment access.
	Env int32

	// Call describes a direct call to another compiled function, which the
	// region emits when CallConv.Supported; see CallConv.
	Call CallConv

	// Poly describes the engine's polymorphic inline caches, which an IC
	// guard probes on a shape miss when PolyConv.Supported; see PolyConv.
	Poly PolyConv
}

// PolyConv describes where the engine keeps the further entries of a
// polymorphic property site (its polyIC), so that an IC guard whose site's
// entry holds another shape probes them before it exits. The chain is
// read at run time from the realm (Conv.Realm): realm.lazy (a pointer, nil
// before the realm needs one) -> lazy.poly (the polyTable, nil while no
// site is polymorphic) -> the table's slots and ways slices. The site of
// the entry at index i of the realm's IC table is i+1; its polyIC is
// ways[slot.way] when slots[site & (len(slots)-1)].site is the site (the
// first slot of the open addressing: a site whose polyIC sits further
// along exits, as one with none does). Each polyIC begins with Ways
// entries of Layout.ICSize bytes, in the layout of the site's own entry:
// one whose shape is the receiver's and whose epoch is the context's is
// used exactly as the site's own entry would be (the holder depth and
// slot from its loc). A megamorphic polyIC (its Mega byte set) is not
// probed; a hit counts in its Hits word (a uint32, as the engine's swap
// counts the misses its polyIC took). The probe writes nothing else: the
// engine's slow path keeps moving the entry it hits into the site's.
type PolyConv struct {
	Supported bool
	// RealmLazy is the offset of the lazy pointer in the realm, LazyPoly
	// that of the polyTable pointer in what it points to.
	RealmLazy, LazyPoly int32
	// TableSlots and TableWays are the offsets in the polyTable of the
	// two slices (data pointer, then the length 8 bytes on).
	TableSlots, TableWays int32
	// SlotSize is a slot's size, SlotSite and SlotWay the offsets of its
	// two uint32 fields.
	SlotSize, SlotSite, SlotWay int32
	// ICSize is a polyIC's size, Ways its entries, at W; Hits and Mega
	// the offsets of its hit count (uint32) and megamorphic flag (byte).
	ICSize, Ways  int32
	W, Hits, Mega int32
}

// ExitMode selects how a side exit transfers to the baseline.
type ExitMode uint8

// The exit word (ExitCtx): the bytecode pc in the low 32 bits,
// ExitFlagEntry in bit 32, the Reason in bits 40-47 and the index of the
// exit in Region.Exits in bits 48-63 (statistics and tests).
const (
	ExitFlagEntry   = uint64(1) << 32
	ExitReasonShift = 40
	ExitIndexShift  = 48
)

const (
	ExitReloc ExitMode = iota
	ExitCtx
)

// CallConv describes the baseline's JS-to-JS call protocol, which a region
// follows for a direct call to a known compiled callee: a Call A B C
// marked bytecode.CallOverlap whose site saw one callee template
// (Site.Callee). Any other call ends the region at the call.
//
// The region, at the Call:
//
//  1. boxes into its frame slot every register the call reads (R[A], the
//     this R[A+1] and the arguments R[A+2 ..]) and every register the
//     baseline reads after the call: the callee may clobber every machine
//     register and the context's scratch words, and the stack walk and
//     the collector read the frame while it runs;
//  2. guards the callee: R[A] is an object of class Layout.ClassFunction
//     whose word at Identity is Site.Callee, else it exits (ExitCallee) at
//     the Call with the frame as the baseline expects it;
//  3. loads the callee's compiled entry by following Entry from the
//     function object, and exits (ExitCallee) when it is zero (not
//     compiled, or the code was dropped);
//  4. stores the return address (the instruction after the jump) at
//     ReturnPC and the Call's instruction word (as the bytecode encodes
//     it: A, the argument count in B, CallUndefThis and CallOverlap in C)
//     at CallWord, both 8-byte context words, moves FrameReg to the
//     callee's base, its own plus 16*(A+2) (CallOverlap: the callee's
//     registers start at the first argument), and jumps to the entry. A
//     call with CallUndefThis leaves R[A+1] as it is: the callee takes its
//     this from the call word;
//  5. the callee writes nothing below its base (R[A] and R[A+1] stay the
//     caller's, as the bytecode says of an overlap call); its entry does
//     what the baseline's own calls get from it
//     (the return record from ReturnPC and CallWord, the call depth, the
//     fuel, the parameters a short call lacks, the context's per-frame
//     words), and returns with the result Value in ResultPtr:ResultBits,
//     FrameReg back at the caller's base, CtxReg kept and the context's
//     per-frame words (ICBase, Env) restored to the caller's; every other
//     register is clobbered;
//  6. the region stores the result into R[A] and goes on; the typed values
//     it needs after the call are reloaded from the slots step 1 wrote
//     (the registers from R[A+2] up are dead after an overlap call, which
//     the compiler proved).
//
// An exception in the callee does not come back to the region: the engine
// unwinds the native frames and goes on at the handler, in the baseline or
// in Go. A callee that leaves its native code for the baseline returns to
// the address it was given, in the region, as a native callee would; the
// engine maps that address to the Call through Region.Calls (stack traces,
// unwinding). So the region keeps nothing in a register or a scratch word
// across a call, and keeps no element base, length or typed array view
// hoisted out of a loop that calls (the callee may change them).
type CallConv struct {
	Supported bool
	// Identity is the offset in the callee's function object (the *Object
	// R[A] holds) of the word the region compares with Site.Callee: in the
	// engine, FunctionData.code, the *bytecode.Function of the closure (48:
	// the first word after the object header; nil for the native and
	// bound kinds, so a match is a bytecode closure of that template).
	Identity int32
	// Entry locates the compiled entry address: from the function object,
	// each offset but the last names a pointer word to follow, and the
	// last the word holding the entry (0 when not compiled).
	Entry []int32
	// CtorEntry locates the construct entry of the callee as Entry does
	// the call entry, for New A B marked CallOverlap: the region writes the
	// New's instruction word at CallWord and jumps there with the same
	// protocol; the construct entry makes `this` (OrdinaryCreateFromConstructor:
	// the constructor's prototype, its allocation-site room, the pool, as
	// the engine sees fit), runs the body and returns the result of the
	// [[Construct]] (the body's object, or `this`). nil when the engine has
	// none: New ends the region.
	CtorEntry []int32
	// ReturnPC and CallWord are the context words receiving the return
	// address and the Call's instruction word.
	ReturnPC, CallWord int32
	// ResultPtr and ResultBits are the masm registers in which the callee
	// returns the result Value's pointer and bits words (masm.R0, masm.R1).
	ResultPtr, ResultBits uint8

	// Inline describes what inlining a callee needs; see InlineConv.
	Inline InlineConv
}

// InlineConv describes the function objects and the realm state an
// inlined call reads (inline.go). A Call whose site saw one small, plain
// callee template (Site.Callee, with its feedback from CalleeFeedback) is
// lowered in place, under a guard that does what the engine's call entry
// would refuse or do first:
//
//   - R[A] is an object of class Layout.ClassFunction whose word at
//     CallConv.Identity is the template (a bytecode closure of it);
//   - its realm, the pointer word at Realm in the function object, is the
//     running one, the context word Conv.Realm (a closure of another
//     realm fails its call: errForeignFrame);
//   - when the callee has inline caches, its IC base, the uint32 at ICBase
//     in the function object, is bound (not ICUnbound: the first call
//     binds it); the callee's entries are then at the context's ICTable
//     plus 16 (Layout.ICSize) times the base, as the interpreter has them;
//   - the realm's call depth, the int32 at the address the context word
//     Depth holds, is below MaxDepth (the call would throw a RangeError).
//
// The inlined body makes no call, so the depth is not raised. An exit in
// the inlined body leaves at the Call with the caller's frame as it was
// before the call, and the baseline makes the call. Supported false (or
// Options.NoInline) turns inlining off.
type InlineConv struct {
	Supported bool
	// Realm and ICBase are offsets in the function object (the engine's
	// FunctionData.realm, at 48+32 = 80, and FunctionData.icBase, a
	// uint32 at 48+56 = 104).
	Realm, ICBase int32
	// Env is the offset in the function object of the closure's
	// environment (FunctionData.env, 48+8 = 56), which an inlined callee
	// reads its enclosing bindings from (GetEnv, SetEnv) as its frame
	// would (a callee that is inlined has no environment of its own); 0
	// when callees reading bindings are not inlined.
	Env int32
	// ICUnbound is the IC base of a function whose caches are not bound
	// (the engine's icUnbound, 0xFFFFFFFF).
	ICUnbound uint32
	// Depth is the context word holding the address of the realm's call
	// depth (Realm.callDepth, an int32) and MaxDepth the limit
	// (MaxCallDepth).
	Depth    int32
	MaxDepth int32
}

// Layout is where the fields of the engine's objects are. The D tier reads
// objects and arrays in place, so it needs the offsets the engine uses;
// the engine checks DefaultLayout against its types at build time
// (engine/jit_opt_layout_test.go).
type Layout struct {
	// Value: the pointer word at ValuePtr, the bits word at ValueBits.
	ValueSize, ValuePtr, ValueBits int32
	// The bits word of the special values and the tag of an object.
	BitsUndefined, BitsNull, BitsTrue, BitsFalse, BitsHole uint64
	TagObject, TagString                                   uint64
	// NaNBits is the canonical NaN the engine boxes every NaN as.
	NaNBits uint64

	// Object.
	ObjShape, ObjSlotsPtr, ObjSlotsLen, ObjSlotsCap int32
	ObjClass, ObjFlags, ObjBits, ObjAux             int32
	ObjSize                                         int32
	ClassObject, ClassArray, ClassTypedArray        uint8
	ClassFunction                                   uint8
	BitInlineElems, BitSharedElems                  uint8
	FlagFrozen, FlagShared, FlagHasLazy             uint8
	FlagExtensible                                  uint8

	// Inline element store (after the object header): p, n, c.
	ElemPtr, ElemN, ElemC int32

	// Typed array payload (after the object header): view.buf, view.data,
	// view.offset, view.length, kind; the buffer's data slice and detached
	// flag.
	TAViewBuf, TAViewData, TAViewOffset, TAViewLength, TAKind int32
	ABDataPtr, ABDataLen, ABDetached                          int32

	// Shape.proto and Shape.count, and the inline cache entry.
	ShapeProto, ShapeCount   int32
	ICShape, ICEpoch, ICLoc  int32
	ICSize                   int32
	ICSlotMask, ICDepthShift uint32
	ICAddDepth               uint32

	// A function object: FunctionData follows the header.
	FuncData int32
}

// DefaultLayout is the engine's layout (engine's TestJITOptLayout checks
// it against the engine's types).
func DefaultLayout() Layout {
	return Layout{
		ValueSize: 16, ValuePtr: 0, ValueBits: 8,
		BitsUndefined: 0x7FFA<<48 | 2, BitsNull: 0x7FFA<<48 | 3,
		BitsTrue: 0x7FFA<<48 | 1, BitsFalse: 0x7FFA << 48, BitsHole: 0x7FFA<<48 | 4,
		TagObject: 2, TagString: 1,
		NaNBits: 0x7FF8000000000001,

		ObjShape: 0, ObjSlotsPtr: 8, ObjSlotsLen: 16, ObjSlotsCap: 24,
		ObjClass: 32, ObjFlags: 33, ObjBits: 35, ObjAux: 36,
		ObjSize:     48,
		ClassObject: 0, ClassArray: 1, ClassTypedArray: 29, ClassFunction: 2,
		BitInlineElems: 1 << 1, BitSharedElems: 1 << 4,
		FlagFrozen: 1 << 1, FlagShared: 1 << 6, FlagHasLazy: 1 << 5, FlagExtensible: 1,

		ElemPtr: 48, ElemN: 56, ElemC: 60,

		TAViewBuf: 48, TAViewData: 56, TAViewOffset: 64, TAViewLength: 72, TAKind: 80,
		ABDataPtr: 0, ABDataLen: 8, ABDetached: 32,

		ShapeProto: 8, ShapeCount: 40,
		ICShape: 0, ICEpoch: 8, ICLoc: 12, ICSize: 16,
		ICSlotMask: 0xFFFFFF, ICDepthShift: 24, ICAddDepth: 0xFF,

		FuncData: 48,
	}
}

// Element kinds of typed arrays, as the engine numbers them (elemType).
const (
	ElemInt8 uint8 = iota
	ElemUint8
	ElemUint8Clamped
	ElemInt16
	ElemUint16
	ElemInt32
	ElemUint32
	ElemFloat16
	ElemFloat32
	ElemFloat64
	ElemBigInt64
	ElemBigUint64
)

// Options tune the compiler.
type Options struct {
	Target Target
	Conv   Conv
	Layout Layout

	// MaxExits is the Site.Exits count at which a pc is blacklisted: a
	// region whose pcs include a blacklisted one is not compiled.
	MaxExits uint32
	// MinBackEdges is the back-edge count a loop needs to be a region.
	MinBackEdges uint32
	// MaxFunctionOps bounds a whole-function region.
	MaxFunctionOps int
	// MaxInlineOps bounds the bytecode of a callee inlined into a region.
	MaxInlineOps int
	// NoInline, NoDirectCalls, NoAllocSites and NoMerge turn the
	// respective optimizations off (testing).
	NoInline, NoDirectCalls, NoAllocSites, NoMerge bool
	// Dump, when set, fills Region.IR with the IR after allocation.
	Dump bool
	// Verify checks the IR after it is built and after the analyses
	// (Func.verify) and panics when it is not well formed: a compiler
	// bug, which would otherwise show in the emitter or not at all. The
	// package's tests always verify.
	Verify bool
	// CheckConsts makes a wrong entry constant trap instead of exit: the
	// entry's check of each constant (OpGuardSlotK), and a check at every
	// exit that the slots of the registers it does not write back because
	// they hold an entry constant do hold it. A trap is the assembler's
	// Trap with 0x100 plus the register in the first scratch register at
	// the entry, 0x200 plus the register at an exit: the differential
	// tests fail loudly where the region would have computed on a wrong
	// value.
	CheckConsts bool
	// ForceExitAt, when >= 0, makes the guard with that index (in the
	// order the region's code has them, 0 .. Stats.Guards-1) exit
	// unconditionally: the differential tests run every region through
	// each of its side exits in turn.
	ForceExitAt int
}

// DefaultOptions returns the options of a production compile for target.
func DefaultOptions(target Target) Options {
	return Options{
		Target:         target,
		Layout:         DefaultLayout(),
		MaxExits:       64,
		MinBackEdges:   1000,
		MaxFunctionOps: 200,
		MaxInlineOps:   40,
		ForceExitAt:    -1,
	}
}

// Region is the compiled code of one region.
type Region struct {
	// EntryPC is the bytecode pc the region is entered at (a loop header,
	// or 0 for a whole function), and EntryOffset the offset of its entry
	// in Code. The baseline jumps there with FrameReg and CtxReg set and
	// every other register free; the entry reads the live registers from
	// their frame slots and guards their kinds.
	EntryPC     int
	EntryOffset uint32
	// Code is position-independent machine code; its exits reach the
	// baseline as Conv.Exit says.
	Code []byte
	// Exits lists the side exits, for statistics and tests.
	Exits []Exit
	// Relocs are the words of Code to patch with absolute addresses
	// before the code runs (ExitReloc).
	Relocs []Reloc
	// Reads and Writes are the bytecode registers the region reads before
	// writing and may write.
	Reads, Writes []uint8
	// Stats of the compile.
	Stats Stats
	// IR is the region's IR text (Options.Dump).
	IR string
	// Refs are the pointers Code embeds (Site.Callee of direct calls and
	// inlined callees, shapes of allocation sites), which the owner keeps
	// alive as long as the code may run: they are compared for identity,
	// so an address reused by another object would pass a guard.
	Refs []unsafe.Pointer
	// Calls lists the direct calls (CallConv): the offset in Code of each
	// call's return address and the pc of its Call instruction, so that
	// the engine can map a native return address in the region back to
	// the bytecode (stack traces, a side exit of the callee, unwinding).
	Calls []CallSite
}

// CallSite is one direct call of a region.
type CallSite struct {
	PC     int    // the pc of the Call instruction
	Return uint32 // the offset in Region.Code of the return address
	// Live lists the frame registers the baseline reads after the call
	// (from the next pc on, R[A] excluded): the region stores each of
	// them into its slot before the call.
	Live []uint8
}

// Exit is one side exit.
type Exit struct {
	PC     int    // bytecode pc the baseline resumes at
	Offset uint32 // offset of the exit's code in Region.Code
	Reason Reason
	// Entry marks an exit the baseline must not re-enter the region
	// from before running the instruction at PC once (ExitFlagEntry).
	Entry bool
	// Writes lists the frame registers the exit stores before leaving.
	Writes []uint8
	// Live lists the frame registers the baseline reads from PC on: after
	// the exit, these hold valid boxed Values (written back, or untouched
	// since entry). Every other register may hold anything.
	Live []uint8
	// Callee is, for ExitCold, the inlined template whose instruction the
	// region reached: its feedback lacks the path (the engine asks its
	// next windows to record more of its frames).
	Callee *bytecode.Function
}

// Reason is why an exit was taken.
type Reason uint8

const (
	ExitGuardKind  Reason = iota + 1 // a value's kind was not the speculated one
	ExitOverflow                     // an int32 result overflowed
	ExitBounds                       // an element index was out of bounds, or the element a hole
	ExitShape                        // an inline cache did not hit
	ExitFuel                         // the back-edge budget ran out
	ExitBarrier                      // the write barrier is on
	ExitPool                         // the allocation pool is empty
	ExitCallee                       // the callee was not the one expected, or is not compiled
	ExitEnd                          // the region's code ends (a pc the region does not cover)
	ExitForced                       // Options.ForceExit
	ExitEntryConst                   // a register did not hold the constant the bytecode's analysis found at the entry (OpGuardSlotK)
	ExitCold                         // an inlined callee reached an instruction its recorded frames never ran (Exit.Callee); it leaves at the caller's Call
)

func (r Reason) String() string {
	names := [...]string{"?", "kind", "overflow", "bounds", "shape", "fuel", "barrier", "pool", "callee", "end", "forced", "entryconst", "cold"}
	if int(r) < len(names) {
		return names[r]
	}
	return "Reason(?)"
}

// Reloc is an absolute address to patch into Code: the 8 bytes at Offset
// receive the address of the baseline's code for PC (its NativeOffset
// added to the baseline code's base address).
type Reloc struct {
	Offset uint32
	PC     int
	// Entry: the address must be that of the baseline's code for PC past
	// its region-entry check (see Exit.Entry).
	Entry bool
}

// Stats counts what the compile did.
type Stats struct {
	Ops           int // bytecode instructions in the region
	IRInstrs      int
	Guards        int
	Spills        int
	HoistedBounds int
	DirectCalls   int
	Inlined       int
	AllocSites    int
	CodeBytes     int
	// Hoisted counts the array bases and lengths loaded once at entry.
	Hoisted int
	// PolyGuards counts the IC guards that probe the site's polyIC on a
	// shape miss (Conv.Poly).
	PolyGuards int
	// PolyCalls counts the Calls inlined by dispatch on the template
	// (several callees; Inlined counts each one inlined).
	PolyCalls int
	// Merged counts the IC guards and the property and environment loads
	// mergeRegion removed: an earlier one on every path computes them.
	Merged int
	// GuardSites is the number of guard branches in the code (several
	// per guarded value where one value has several checks); it is the
	// range of Options.ForceExitAt.
	GuardSites int
}

// Errors of Compile.
var (
	ErrNoRegion      = errors.New("jit/opt: no hot region")
	ErrUnsupported   = errors.New("jit/opt: unsupported instruction in region")
	ErrBlacklisted   = errors.New("jit/opt: region side-exited too often")
	ErrNoTarget      = errors.New("jit/opt: no backend for target")
	ErrTooLarge      = errors.New("jit/opt: region too large")
	ErrNoSpeculation = errors.New("jit/opt: feedback gives no speculation")
)

// Compile selects the hottest region of fn (the loop with the most back
// edges, or the whole function when it is small and has no loop) and
// compiles it. bl may be nil when Conv.Exit is ExitCtx.
func Compile(fn *bytecode.Function, fb Feedback, bl Baseline, opts Options) (*Region, error) {
	regs := SelectRegions(fn, fb, opts)
	if len(regs) == 0 {
		return nil, ErrNoRegion
	}
	var firstErr error
	for _, rs := range regs {
		r, err := CompileRegion(fn, rs, fb, bl, opts)
		if err == nil {
			return r, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, firstErr
}

// CompileRegion compiles the region rs of fn.
func CompileRegion(fn *bytecode.Function, rs RegionSpec, fb Feedback, bl Baseline, opts Options) (*Region, error) {
	var noInline map[int]bool
	var b *builder
	for {
		var err error
		b, err = newBuilder(fn, rs, fb, opts)
		if err != nil {
			return nil, err
		}
		b.noInline = noInline
		err = b.build()
		if err == nil {
			break
		}
		// A callee that turned out not inlinable: build again with the
		// call as a call.
		var inf *inlineFailure
		if !errors.As(err, &inf) || noInline[inf.pc] {
			if inf != nil {
				err = ErrUnsupported
			}
			return nil, err
		}
		if noInline == nil {
			noInline = map[int]bool{}
		}
		noInline[inf.pc] = true
	}
	be, err := newBackend(opts, bl)
	if err != nil {
		return nil, err
	}
	verify := opts.Verify || verifyIR
	if verify {
		b.f.mustVerify("built")
	}
	b.analyze(targetRegs{gprs: be.gprs, fprs: be.fprs})
	if verify {
		b.f.mustVerify("analyzed")
	}
	if err := b.f.callSpans(); err != nil {
		if opts.Dump {
			return nil, fmt.Errorf("%w\n%s", err, b.f)
		}
		return nil, err
	}
	return be.emit(b)
}
