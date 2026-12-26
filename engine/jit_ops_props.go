//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/masm"
)

// The property templates: named reads and writes through the inline
// caches. Each reproduces the
// fast path of run's case and leaves every other case to the instruction's
// ExitOp, which runs the case in Go: misses (the polymorphic swap happens
// there, so the next execution with the same shape hits here), accessors
// (their entries have an odd epoch and never pass the epoch test), deep
// holders, and every write while the collector marks that is not a scalar
// over a scalar. An entry is read through the context on every execution:
// Go may refill or move it between two.

func init() {
	jitRegister(bytecode.GetProp, jitGetProp)
	jitRegister(bytecode.GetLen, jitGetLen)
	jitRegister(bytecode.SetProp, func(L *Lower) bool { return jitSetProp(L, true) })
	jitRegister(bytecode.SetPropSloppy, func(L *Lower) bool { return jitSetProp(L, false) })
	jitRegister(bytecode.GetGlobal, jitGetGlobal)
	jitRegister(bytecode.GetGlobalOrUndef, jitGetGlobal)
	jitRegister(bytecode.SetGlobal, jitSetGlobal)
	jitRegister(bytecode.SetGlobalSloppy, jitSetGlobal)
	jitRegister(bytecode.DefineField, jitDefineField)
	jitRegister(bytecode.ToObject, jitToObject)
	jitRegister(bytecode.AddBrand, jitAddBrand)
	jitRegister(bytecode.DefPrivate, jitDefPrivate)
}

// jitGetProp: GetProp A B X. An object hits on its own shape; a string on
// String.prototype's (its methods). R[A] is written once the holder's slot
// is loaded. A receiver of another shape than the entry's tries the site's
// polyIC (joPolyProbe), and a plain function's prototype is read at a
// site with an empty entry (joFuncPrototype). Past those, an object's
// miss finishes in getPropSlow through an ExitHelper (run's call, without
// the ExitOp's copy of the frame); a string's and any other receiver's
// leave through the ExitOp.
func jitGetProp(L *Lower) bool {
	a, b, ic := L.A8(), L.B8(), int(L.X(0)>>16)
	proto := jitKeyIs(L, AtomPrototype) // here: the deferred code runs once L has moved on
	m := L.A
	miss := L.ExitOp()
	str, hit, poly, done, objMiss := m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel()
	slow := L.ExitLightAt(jitGetPropLight, a, jitGetPropSlow, []int{b}, nil, done)
	L.LoadReg(r0, r1, b)
	m.BranchCmpImm(masm.Ne, w64, r1, int64(tagObject), str)
	m.BranchCmpImm(masm.Eq, w64, r0, 0, miss)
	m.Bind(hit)
	e := joICGuard(L, r0, r2, r3, r4, ic, poly, objMiss)
	joHolderLoad(L, e, r0, r4, r5, r6)
	L.StoreReg(a, r5, r6)
	m.Bind(done)
	m.Defer(func() {
		m.Bind(str)
		m.BranchCmpImm(masm.Ne, w64, r1, int64(tagString), miss)
		m.BranchCmpImm(masm.Eq, w64, r0, 0, miss)
		L.LoadStringPrototype(r0)
		m.Jump(hit)

		// R1 still holds the receiver's tag: an object's miss is
		// getPropSlow's, a string's the ExitOp's (getStringProp).
		m.Bind(objMiss)
		m.BranchCmpImm(masm.Eq, w64, r1, int64(tagObject), slow)
		m.Jump(miss)

		// r0 = the holder search's start (the object, String.prototype),
		// r1 = the receiver's tag, r2 = r0's shape, r3 = the entry's base.
		m.Bind(poly)
		if proto {
			joFuncPrototype(L, e, a, done)
		}
		m.MoveImm(r5, int64(ic)+1)
		L.callShared(L.polyGetLabel())
		m.BranchCmpImm(masm.Eq, w64, r3, 0, objMiss)
		L.StoreReg(a, r6, r7)
		m.Jump(done)
	})
	return true
}

// jitKeyIs reports whether the instruction's name constant (the low half
// of its X word) is the atom k.
func jitKeyIs(L *Lower, k *String) bool {
	i := int(uint16(L.X(0)))
	return i < len(L.Code.Consts) && L.Code.Consts[i].Kind == bytecode.ConstString && L.Code.Consts[i].Str == k.String()
}

// joFuncPrototype reads F.prototype of a plain function F at a site whose
// entry is empty, and continues at done; anything else falls through. The
// function's shape is instanceOfPlain's (the realm's function shape plus
// its own prototype, a writable data property still marked lazy, never
// redefined): run's getPropSlow then finds no entry to fill (getFillIC and
// fillGetIC refuse a lazy slot) and reads the slot through getOwnCell,
// which only creates the prototype object while the slot holds the hole
// (that one falls through, to the helper). An entry that is not empty
// falls through too: run's miss on it may change the site's caches. r0 =
// F, r1 = its tag, r2 = its shape, r3 = the entry's base. Clobbers R4..R7.
func joFuncPrototype(L *Lower, e masm.Addr, a int, done masm.Label) {
	m := L.A
	skip := m.NewLabel()
	m.BranchCmpImm(masm.Ne, w64, r1, int64(tagObject), skip)
	m.BranchCmpMemImm(masm.Ne, w64, e.Offset(joICShape), 0, skip)
	L.LoadRealm(r4)
	m.Load(w64, r4, joMem(r4, joRealmFuncShape))
	m.BranchCmpMem(masm.Ne, w64, joMem(r2, joShapeParent), r4, skip)
	m.MovePtr(r4, uintptr(unsafe.Pointer(AtomPrototype))) // a static atom: the same in every realm
	m.BranchCmpMem(masm.Ne, w64, joMem(r2, joShapeKey), r4, skip)
	m.BranchCmpMemImm(masm.Ne, w64, joMem(r2, joShapeKey+8), int64(tagString), skip)
	m.BranchCmpMemImm(masm.Ne, w8, joMem(r2, joShapeAttrs), int64(attrWritable|attrLazy), skip)
	m.BranchTestMemImm(masm.NonZero, w8, joMem(r0, joObjFlags), int64(flagHasLazy|flagDict), skip)
	m.Load(w32, r4, joMem(r2, joShapeSlot))
	m.ShlImm(w64, r4, r4, 4)
	m.Load(w64, r5, joMem(r0, joObjSlots))
	m.Add(w64, r5, r5, r4)
	m.LoadPair(r6, r7, joMem(r5, 0))
	joBranchHole(L, r6, r7, skip)
	L.StoreReg(a, r6, r7)
	m.Jump(done)
	m.Bind(skip)
}

// jitGetPropSlow finishes GetProp A B X on an object that neither the
// site's entry nor its polyIC serves: R[A] = getPropSlow(R[B]), run's
// call, with the entry as it is now (r.ic may have moved).
func jitGetPropSlow(r *Realm, x *jitExit) error {
	v, xw := x.In[0], x.X(0)
	res, err := r.getPropSlow(v.AsObject(), v, x.FD.meta.keys[uint16(xw)], &r.ic[x.FD.icBase+xw>>16])
	if err == nil {
		x.SetOut(0, int(bytecode.DecodeA(x.W)), res)
	}
	return err
}

// jitGetPropLight is getPropSlow at a site whose entry is empty, on the
// chains getNamedSlow reads without JavaScript, as a light helper:
// getFillIC's walk, which fills the entry for a data property it finds
// before any object in dictionary mode, and from the first such object on,
// where getFillIC and fillGetIC give up and leave the entry empty, [[Get]]'s
// walk (Crypto: BigInteger's methods and constants live on a prototype in
// dictionary mode, so its sites never fill and every read is a miss). It
// also handles valid polymorphic data entries, including table collisions.
// It declines accessors, absent entries, stale epochs, pending lazy
// properties, proxies, shapes that refuse fills, length and index keys,
// and a key no object has before the
// first dictionary (getFillIC records it absent): getPropSlow then runs.
func jitGetPropLight(r *Realm, s *jitSite, a, _ Value, _ uint64, icBase uint32) (Value, bool) {
	o := a.AsObject()
	e := &r.ic[icBase+s.x>>16]
	key := s.meta.keys[uint16(s.x)]
	if e.Shape != nil {
		// Collisions beyond the native probe's first bucket still have
		// valid polymorphic entries. Preserve Go's swap and hit count
		// without publishing the native frames for a full helper exit.
		if !r.polyMiss(e, o.shape) {
			return Value{}, false
		}
		p := r.polyTable().find(r.icSite(e))
		if p == nil || p.mega {
			return Value{}, false
		}
		for i := range p.w {
			w := &p.w[i]
			if w.Shape == o.shape && w.Epoch == r.protoEpoch {
				*e, *w = *w, *e
				p.hits++
				return e.Holder(o).slots[e.Slot()], true
			}
		}
		return Value{}, false
	}
	if o.shape.noFill != 0 || key == lengthKey || key.IsIndex() || typedArrayKey(key) {
		return Value{}, false
	}
	h := o
	for depth := 0; h.flags&flagDict == 0; depth++ {
		if h.class == ClassProxy || depth > 255 || h.flags&flagHasLazy != 0 && h.lazyPending(key) {
			return Value{}, false
		}
		slot, attrs, found := h.shape.Lookup(key)
		if found {
			if attrs&(attrLazy|attrAccessor) != 0 {
				return Value{}, false
			}
			*e = newICEntry(o.shape, r.protoEpoch, slot, uint8(depth))
			return h.slots[slot], true
		}
		if h = h.Proto(); h == nil {
			return Value{}, false
		}
	}
	// [[Get]] (Object.Get) from h: the objects below it have no such own
	// property and nothing pending for it, which getOwnCell would resolve.
	for ; h != nil; h = h.Proto() {
		if h.class == ClassProxy || h.flags&flagHasLazy != 0 && h.lazyPending(key) {
			return Value{}, false
		}
		v, attrs, found := h.lookupNamed(key)
		if found {
			if attrs&(attrLazy|attrAccessor) != 0 {
				return Value{}, false
			}
			return *v, true
		}
	}
	return Undefined(), true
}

// Offsets of the polymorphic caches (icpoly.go) that joPolyProbe reads.
const (
	joRealmLazy  = int32(unsafe.Offsetof(Realm{}.lazy))
	joLazyPoly   = int32(unsafe.Offsetof(realmLazy{}.poly))
	joPolySlots  = int32(unsafe.Offsetof(polyTable{}.slots))
	joPolyWays   = int32(unsafe.Offsetof(polyTable{}.ways))
	joSlotSite   = int32(unsafe.Offsetof(polySlot{}.site))
	joSlotWay    = int32(unsafe.Offsetof(polySlot{}.way))
	joPolyW      = int32(unsafe.Offsetof(polyIC{}.w))
	joPolyHits   = int32(unsafe.Offsetof(polyIC{}.hits))
	joPolyMega   = int32(unsafe.Offsetof(polyIC{}.mega))
	joPolyICSize = int64(unsafe.Sizeof(polyIC{}))
)

// joPolyProbe reads the site's polyIC as getPropSlow and setPropSlow do:
// the realm's polyTable (none: miss), the site's slot at its first probe
// (r.icSite: 1 + the entry's index in r.ic; any other slot, a collision
// the Go probe walks past, is a miss), a polyIC that is not megamorphic,
// and among its ways the entry of the shape in R2 (a shape match of
// another epoch is a miss, as it is Go's to fill again). It leaves the
// entry's address in R3 and the polyIC's in R4. It only reads: run swaps
// the entry it takes with the site's, which stores pointers, and a site
// whose entries stay where they are serves every shape of its polyIC from
// native code alike. The probe is a routine of the code, which a site
// calls (callShared): SetProp's polyLabel, GetProp's polyGetLabel (which
// loads the slot too). A probe inline was ~200 bytes of every such site's
// out-of-line code. Clobbers R3..R7.
func joPolyProbe(L *Lower, ic int, miss masm.Label) {
	m := L.A
	m.MoveImm(r5, int64(ic)+1)
	L.callShared(L.polyLabel())
	m.BranchCmpImm(masm.Eq, w64, r3, 0, miss)
}

// polyLabel returns the label of the code's polyIC probe (joPolyProbe),
// out of line, which callShared calls: R2 = the shape, R5 = the site's
// index in the function's entries plus one; it returns R3 = the entry and
// R4 = the polyIC, or R3 = 0 for a miss. Clobbers R5..R7.
func (L *Lower) polyLabel() masm.Label {
	m := L.A
	if L.hasPoly {
		return L.poly
	}
	L.poly, L.hasPoly = m.NewLabel(), true
	m.Defer(func() {
		m.Bind(L.poly)
		miss, found := m.NewLabel(), m.NewLabel()
		joPolyProbeBody(L, found, miss)
		m.Bind(found)
		m.Ret()
		m.Bind(miss)
		m.MoveImm(r3, 0)
		m.Ret()
	})
	return L.poly
}

// polyGetLabel returns the label of the code's polyIC read for GetProp,
// out of line, which callShared calls: polyLabel's probe (R2 = the shape,
// R5 = the site plus one), then on a hit joPolyHit and the holder's slot
// (joHolderLoad from R0, the holder search's start) into R6:R7, with R3
// the entry; R3 = 0 for a miss. Clobbers R0 on a hit, and R4..R8.
func (L *Lower) polyGetLabel() masm.Label {
	m := L.A
	if L.hasPolyGet {
		return L.polyGet
	}
	L.polyGet, L.hasPolyGet = m.NewLabel(), true
	m.Defer(func() {
		m.Bind(L.polyGet)
		miss, found := m.NewLabel(), m.NewLabel()
		joPolyProbeBody(L, found, miss)
		m.Bind(found)
		joPolyHit(L)
		joHolderLoad(L, joMem(r3, 0), r0, r5, r6, r7)
		m.Ret()
		m.Bind(miss)
		m.MoveImm(r3, 0)
		m.Ret()
	})
	return L.polyGet
}

// joPolyProbeBody is the probe of polyLabel and polyGetLabel: R2 = the
// shape, R5 = the site plus one; it continues at found with R3 = the
// entry and R4 = the polyIC, or branches to miss. Clobbers R5..R7.
func joPolyProbeBody(L *Lower, found, miss masm.Label) {
	m := L.A
	L.LoadRealm(r3)
	m.Load(w64, r3, joMem(r3, joRealmLazy))
	m.BranchCmpImm(masm.Eq, w64, r3, 0, miss)
	m.Load(w64, r3, joMem(r3, joLazyPoly))
	m.BranchCmpImm(masm.Eq, w64, r3, 0, miss)
	m.Load(w64, r6, L.Ctx(jitCtxICBase)) // fd.icBase * sizeof(ICEntry)
	m.ShrImm(w64, r6, r6, joICShift)
	m.Add(w32, r5, r5, r6) // the site
	m.Load(w64, r6, joMem(r3, joPolySlots+joWord))
	m.SubImm(w32, r6, r6, 1)
	m.And(w32, r6, r6, r5) // site & mask (len(slots) is a power of two)
	m.Load(w64, r7, joMem(r3, joPolySlots))
	m.BranchCmpMem(masm.Ne, w32, masm.MemIdx(r7, r6, 8, joSlotSite), r5, miss)
	m.Load(w32, r6, masm.MemIdx(r7, r6, 8, joSlotWay))
	m.MoveImm(r7, joPolyICSize)
	m.Mul(w64, r6, r6, r7)
	m.Load(w64, r4, joMem(r3, joPolyWays))
	m.Add(w64, r4, r4, r6)
	m.BranchCmpMemImm(masm.Ne, w8, joMem(r4, joPolyMega), 0, miss)
	m.Load(w32, r7, L.Ctx(jitCtxEpoch))
	for i := range int32(polyWays) {
		next := m.NewLabel()
		w := joPolyW + i*int32(unsafe.Sizeof(ICEntry{}))
		m.BranchCmpMem(masm.Ne, w64, joMem(r4, w+joICShape), r2, next)
		m.BranchCmpMem(masm.Ne, w32, joMem(r4, w+joICEpoch), r7, miss)
		m.AddImm(w64, r3, r4, int64(w))
		m.Jump(found)
		m.Bind(next)
	}
	m.Jump(miss)
}

// callShared makes a machine call to one of the code's shared routines,
// which returns (Ret) after the call. arm64 keeps its way back to Go in
// X30, which the call overwrites: ctx.lr holds it meanwhile.
func (L *Lower) callShared(l masm.Label) {
	L.A.SaveReturnAddress(L.Ctx(jitCtxLR))
	L.A.Call(l)
	L.A.RestoreReturnAddress(L.Ctx(jitCtxLR))
}

// joPolyHit counts a miss of the site's entry that its polyIC (R4) took,
// as run's swap does (polyIC.hits, which keeps a site that its polyIC
// serves from turning megamorphic). A uint32 store: no barrier. Clobbers
// R8.
func joPolyHit(L *Lower) {
	m := L.A
	m.Load(w32, r8, joMem(r4, joPolyHits))
	m.AddImm(w32, r8, r8, 1)
	m.Store(w32, joMem(r4, joPolyHits), r8)
}

// The polyTable's slots are 8 bytes ({site, way}) and r.ic's entries
// 1 << joICShift.
const joICShift = 4

var (
	_ [0]struct{} = [unsafe.Sizeof(polySlot{}) - 8]struct{}{}
	_ [0]struct{} = [unsafe.Sizeof(ICEntry{}) - 1<<joICShift]struct{}{}
	_ [0]struct{} = [unsafe.Sizeof(polyIC{}.hits) - 4]struct{}{}
)

// jitGetLen: GetLen A B X. An array's length is its aux; a string's its
// n; any other object reads length through the entry, as GetProp.
func jitGetLen(L *Lower) bool {
	a, b, ic := L.A8(), L.B8(), int(L.X(0)>>16)
	m := L.A
	miss := L.ExitOp()
	str, named, done := m.NewLabel(), m.NewLabel(), m.NewLabel()
	L.LoadReg(r0, r1, b)
	m.BranchCmpImm(masm.Ne, w64, r1, int64(tagObject), str)
	m.BranchCmpImm(masm.Eq, w64, r0, 0, miss)
	m.BranchCmpMemImm(masm.Ne, w8, joMem(r0, joObjClass), int64(ClassArray), named)
	m.Load(w32, r2, joMem(r0, joObjAux))
	m.ConvertUint32ToDouble(f0, r2)
	joStoreNumber(L, a, f0)
	m.Bind(done)
	m.Defer(func() {
		m.Bind(named)
		e := joICGuard(L, r0, r2, r3, r4, ic, miss, miss)
		joHolderLoad(L, e, r0, r4, r5, r6)
		L.StoreReg(a, r5, r6)
		m.Jump(done)

		m.Bind(str)
		m.BranchCmpImm(masm.Ne, w64, r1, int64(tagString), miss)
		m.BranchCmpImm(masm.Eq, w64, r0, 0, miss)
		m.LoadSigned(w32, r2, joMem(r0, joStrLen))
		m.ConvertInt32ToDouble(f0, r2)
		joStoreNumber(L, a, f0)
		m.Jump(done)
	})
	return true
}

// jitSetProp: SetProp A B X (either C), and SetPropSloppy A B X, which
// has no cached add (coldOp's case). A hit stores into the slot the entry
// names, its depth ignored, as run does: a set entry is only filled for
// an own data property or an add, whose shape is the one after it. A
// cached add moves the object to the entry's shape and appends into room
// its slots have. A receiver neither hits nor adds from stores through
// the site's polyIC entry for its shape (setPropSlow's hit on one). An
// object's other cases (a miss, an add that grows the slots, any store
// while the collector marks) finish in Go through an ExitHelper, as run's
// call does (jitSetPropSlow); a receiver that is no object leaves through
// the ExitOp.
func jitSetProp(L *Lower, adds bool) bool {
	a, b, ic := L.A8(), L.B8(), int(L.X(0)>>16)
	m := L.A
	miss := L.ExitOp()
	done := m.NewLabel()
	slowH := jitSetPropSlow
	if !adds {
		slowH = jitSetPropSloppySlow
	}
	objMiss := L.ExitHelperAt(slowH, []int{a, b}, nil, done)
	if adds {
		// setPropSlow's cases that run no JavaScript (a store or an add
		// through the polyIC, a cached add), as a light helper first.
		objMiss = L.ExitLightAt(jitSetPropLight, -1, slowH, []int{a, b}, nil, done)
	}
	poly := m.NewLabel()
	add, addMarking := poly, masm.Label(0)
	if adds {
		// (Sites are made here, not in the deferred code below, which
		// runs once every instruction is lowered: L.PC is another's then.)
		add = m.NewLabel()
		addMarking = L.ExitLightAt(jitAppendSlotLight, -1, slowH, []int{a, b}, nil, done)
	}
	joGuardObject(L, r0, r1, a, miss)
	e := L.ICEntry(r3, ic)
	m.Load(w64, r2, joMem(r0, joObjShape))
	m.BranchCmpMem(masm.Ne, w64, e.Offset(joICShape), r2, add)
	L.BranchEpochNe(e.Offset(joICEpoch), r4, objMiss)
	m.BranchTestMemImm(masm.NonZero, w8, joMem(r0, joObjFlags), int64(flagHostNode), objMiss)
	m.Load(w32, r4, e.Offset(joICLoc))
	joSlotOffset(L, r4)
	m.Load(w64, r5, joMem(r0, joObjSlots))
	m.Add(w64, r5, r5, r4)
	L.LoadReg(r6, r7, b)
	// A pointer store while the collector marks: Go makes it, with its
	// barrier, at the slot's offset (r4).
	marking := L.ExitLightAt(jitStoreSlotLight, -1, slowH, []int{a, b}, func() { L.SetArg(0, r4) }, done)
	joStoreValue(L, r5, r6, r7, r8, marking)
	m.Bind(done)
	m.Defer(func() {
		if adds {
			// r0 = o, r2 = o.shape, r3 = the entry's base: s := e.Shape;
			// s != nil && s.parent == o.shape && epoch && depth == icAdd &&
			// len(o.slots) < cap(o.slots) && addsTo(o). An entry that adds
			// from another shape tries the polyIC, as setPropSlow does; a
			// guard past that is the ExitOp's (setPropSlow's slow add).
			m.Bind(add)
			m.Load(w64, r4, e.Offset(joICShape))
			m.BranchCmpImm(masm.Eq, w64, r4, 0, objMiss)
			m.BranchCmpMem(masm.Ne, w64, joMem(r4, joShapeParent), r2, poly)
			L.BranchEpochNe(e.Offset(joICEpoch), r5, objMiss)
			m.Load(w32, r5, e.Offset(joICLoc))
			m.BranchCmpImm(masm.Below, w32, r5, icAdd<<24, objMiss)
			joAddRoom(L, r0, r6, objMiss)
			m.Load(w8, r5, joMem(r0, joObjFlags))
			m.AndImm(w32, r5, r5, int64(flagExtensible|flagDict|flagHasLazy|flagIsPrototype|flagShared|flagHostNode))
			m.BranchCmpImm(masm.Ne, w32, r5, int64(flagExtensible), objMiss)
			m.Load(w8, r5, joMem(r0, joObjClass))
			for _, c := range []Class{ClassArray, ClassString, ClassTypedArray, ClassProxy} {
				m.BranchCmpImm(masm.Eq, w32, r5, int64(c), objMiss)
			}
			// Two pointer stores (the shape, the value; the length is no
			// pointer): while the collector marks they are logged
			// (joAppendBarrier), or Go makes them, with its barrier
			// (jitAppendSlotLight).
			joAppendBarrier(L, r0, r4, r6, r5, b, addMarking)
			joAppendSlot(L, r0, r4, r6, b)
			m.Jump(done)
		}

		// A store through the polyIC's entry for o's shape (setPropSlow's
		// hit on it: the slot it names, its depth ignored).
		m.Bind(poly)
		m.BranchTestMemImm(masm.NonZero, w8, joMem(r0, joObjFlags), int64(flagHostNode), objMiss)
		joPolyProbe(L, ic, objMiss)
		m.Load(w32, r5, joMem(r3, joICLoc))
		joSlotOffset(L, r5)
		m.Load(w64, r6, joMem(r0, joObjSlots))
		m.Add(w64, r6, r6, r5)
		L.LoadReg(r7, r8, b)
		joStoreValue(L, r6, r7, r8, r5, objMiss)
		joPolyHit(L)
		m.Jump(done)
	})
	return true
}

// jitSetPropLight is setPropSlow's cases that run no JavaScript, as a
// light helper, in setPropSlow's order and with its effects: a store or an
// add through the site's polyIC entry for o's shape, which becomes the
// site's entry (and counts a hit), and a cached add, into room the slots
// have or slots grown as addIC grows them. It tests all of a case before
// it changes anything, and declines every other case (a miss that fills
// or evicts an entry, a setter): setPropSlow then runs.
func jitSetPropLight(r *Realm, s *jitSite, a, b Value, _ uint64, icBase uint32) (Value, bool) {
	o, v := a.AsObject(), b
	if o.flags&flagHostNode != 0 {
		return Value{}, false
	}
	e := &r.ic[icBase+s.x>>16]
	key := s.meta.keys[uint16(s.x)]
	sh := e.Shape
	if sh == nil || sh.parent != o.shape {
		if !r.polyMiss(e, o.shape) {
			return Value{}, false
		}
		t := r.polyTable()
		if t == nil {
			return Value{}, false
		}
		site := r.icSite(e)
		if site == 0 {
			return Value{}, false
		}
		var p *polyIC
		if sl := t.slots[site&uint32(len(t.slots)-1)]; sl.site == site {
			p = &t.ways[sl.way]
		} else if sl.site != 0 {
			p = t.findNext(site)
		}
		if p == nil || p.mega {
			return Value{}, false
		}
		i := 0
		for ; i < polyWays; i++ {
			if sh = p.w[i].Shape; sh == o.shape || sh != nil && sh.parent == o.shape {
				break
			}
		}
		if i == polyWays {
			return Value{}, false
		}
		w := &p.w[i]
		if sh == o.shape {
			if w.Epoch != r.protoEpoch {
				return Value{}, false
			}
			*e, *w = *w, *e
			p.hits++
			o.slots[e.Slot()] = v
			return Value{}, true
		}
		if !jitAddsHere(r, w, sh, key, o) {
			return Value{}, false
		}
		*e, *w = *w, *e
		p.hits++
	} else if !jitAddsHere(r, e, sh, key, o) {
		return Value{}, false
	}
	// setPropSlow's add, or addIC's where the slots are full (growSlots
	// allocates; its charge measures only under a memory limit, where no
	// light exit runs): the shape first, which growSlots reads.
	o.shape = sh
	if len(o.slots) == cap(o.slots) {
		o.growSlots(r)
	}
	o.slots = append(o.slots, v)
	return Value{}, true
}

// jitAddsHere reports whether setPropSlow adds key to o through entry e of
// shape s itself (or addIC, when the slots are full): e is an add of key of
// the realm's epoch and o takes adds.
func jitAddsHere(r *Realm, e *ICEntry, s *Shape, key PropertyKey, o *Object) bool {
	return e.Epoch == r.protoEpoch && e.HolderDepth() == icAdd && s.key == key && addsTo(o)
}

// jitStoreSlotLight stores in.B into the slot at byte offset in.Arg
// of the object in.A, which a template found (an own data property,
// a cached hit) while the collector marks: Go's store, with its write
// barrier.
func jitStoreSlotLight(_ *Realm, _ *jitSite, a, b Value, arg uint64, _ uint32) (Value, bool) {
	o := a.AsObject()
	if o.flags&flagHostNode != 0 {
		return Value{}, false
	}
	*(*Value)(unsafe.Add(unsafe.Pointer(unsafe.SliceData(o.slots)), arg)) = b
	return Value{}, true
}

// jitAppendSlotLight is joAppendSlot in Go, with the write barrier, for a
// cached add (SetProp) or a definition (DefineField) the template found
// while the collector marks: the object
// in.A moves to the shape of the site's entry (whose parent is its
// shape: the template checked, and nothing ran since) and its slots take
// in.B in the room they have.
func jitAppendSlotLight(r *Realm, s *jitSite, a, b Value, _ uint64, icBase uint32) (Value, bool) {
	o := a.AsObject()
	if o.flags&flagHostNode != 0 || len(o.slots) == cap(o.slots) {
		return Value{}, false
	}
	o.shape = r.ic[icBase+s.x>>16].Shape
	o.slots = append(o.slots, b)
	return Value{}, true
}

// jitSetPropSlow finishes SetProp A B X on an object past the template's
// paths: run's setPropSlow, which reads the frame's instruction for the
// sloppy flag (the session stores the frame's pc at every exit).
func jitSetPropSlow(r *Realm, x *jitExit) error {
	xw := x.X(0)
	return r.setPropSlow(x.In[0].AsObject(), x.FD.meta.keys[uint16(xw)], x.In[1], &r.ic[x.FD.icBase+xw>>16])
}

// jitSetPropSloppySlow finishes SetPropSloppy A B X on an object, as
// coldOp's case does past its hit: setNamedSloppy.
func jitSetPropSloppySlow(r *Realm, x *jitExit) error {
	xw := x.X(0)
	return r.setNamedSloppy(x.In[0].AsObject(), x.FD.meta.keys[uint16(xw)], x.In[1], &r.ic[x.FD.icBase+xw>>16])
}

// joAddRoom loads len(o.slots) into n and branches to miss unless the
// slots have room for one more (len < cap).
func joAddRoom(L *Lower, o, n masm.Reg, miss masm.Label) {
	L.A.Load(w64, n, joMem(o, joObjSlotsLen))
	L.A.BranchCmpMem(masm.BelowEq, w64, joMem(o, joObjSlotsCap), n, miss)
}

// joAppendBarrier is the write barrier rule of joAppendSlot(o, s, n, v),
// which follows it. While the collector marks, the add is made here when
// it deletes no pointer: the shape word goes from o's shape to s, whose
// parent the caller checked is o's shape (still reachable from s), and
// the slot past the length (whose memory the collector scans) must hold a
// nil pointer word; s and the value's pointer word are logged
// (jit_wb.go). Otherwise, and when the log has no room (always under
// MOEJS_JIT_WBEXIT=1, convention 6), it branches to full with nothing
// done. Clobbers t, R7 and R8.
func joAppendBarrier(L *Lower, o, s, n, t masm.Reg, v int, full masm.Label) {
	m := L.A
	if !jitWBBuffered() {
		L.BranchWB(t, full)
		return
	}
	marking, back := m.NewLabel(), m.NewLabel()
	L.BranchWB(t, marking)
	m.Bind(back)
	m.Defer(func() {
		m.Bind(marking)
		m.Load(w64, r7, joMem(o, joObjSlots))
		m.ShlImm(w64, r8, n, 4)
		m.Add(w64, r7, r7, r8)
		m.BranchCmpMemImm(masm.Ne, w64, joMem(r7, 0), 0, full)
		L.wbReserve(t, 2, full)
		L.wbBase(r8)
		m.Store(w64, wbAt(r8, t, 2, 0), s)
		m.Load(w64, r7, L.Reg(v, 0))
		m.Store(w64, wbAt(r8, t, 2, 1), r7)
		m.Jump(back)
	})
}

// joAppendSlot moves o to shape s and appends register v to its slots,
// whose length n is (o.shape = s; o.slots = o.slots[:n+1];
// o.slots[n] = v). The caller has checked the room and the write barrier
// flag. Clobbers n, R7 and R8.
func joAppendSlot(L *Lower, o, s, n masm.Reg, v int) {
	m := L.A
	m.Store(w64, joMem(o, joObjShape), s)
	m.Load(w64, r7, joMem(o, joObjSlots))
	m.AddImm(w64, r8, n, 1)
	m.Store(w64, joMem(o, joObjSlotsLen), r8)
	m.ShlImm(w64, n, n, 4)
	m.Add(w64, r7, r7, n)
	m.Copy16(joMem(r7, 0), L.Reg(v, 0))
}

// jitGetGlobal: GetGlobal and GetGlobalOrUndef A X, the global object's
// entry, or out of line a global lexical binding's (globalLex.lookup's
// hit: the entry's shape is globalLexShape, its slot the binding's), which
// run reads through getGlobalSlow. A miss (an accessor, a binding in its
// temporal dead zone, an absent name) is run's call of getGlobalSlow,
// through an ExitHelper.
func jitGetGlobal(L *Lower) bool {
	a, ic := L.A8(), int(L.X(0)>>16)
	m := L.A
	done, lex := m.NewLabel(), m.NewLabel()
	miss := L.ExitHelperAt(jitGetGlobalSlow, nil, nil, done)
	L.LoadGlobal(r0)
	e := joICGuard(L, r0, r2, r3, r4, ic, lex, miss)
	joHolderLoad(L, e, r0, r4, r5, r6)
	L.StoreReg(a, r5, r6)
	m.Bind(done)
	m.Defer(func() {
		m.Bind(lex)
		m.MovePtr(r4, uintptr(unsafe.Pointer(globalLexShape))) // a package variable's shape: the same in every realm
		m.BranchCmpMem(masm.Ne, w64, e.Offset(joICShape), r4, miss)
		L.BranchEpochNe(e.Offset(joICEpoch), r4, miss)
		m.Load(w32, r4, e.Offset(joICLoc))
		m.AndImm(w32, r4, r4, 0xFFFFFF)
		L.LoadRealm(r0)
		m.Load(w64, r0, joMem(r0, joRealmLazy))
		m.BranchCmpImm(masm.Eq, w64, r0, 0, miss)
		m.Load(w64, r0, joMem(r0, joLazyLex))
		m.BranchCmpImm(masm.Eq, w64, r0, 0, miss)
		m.BranchCmpMem(masm.BelowEq, w64, joMem(r0, joLexSlots+8), r4, miss)
		m.Load(w64, r0, joMem(r0, joLexSlots))
		m.ShlImm(w64, r4, r4, 4)
		m.LoadPair(r5, r6, masm.MemIdx(r0, r4, 1, 0))
		joBranchHole(L, r5, r6, miss)
		L.StoreReg(a, r5, r6)
		m.Jump(done)
	})
	return true
}

// Offsets of jitGetGlobal's read of a global lexical binding.
const (
	joLazyLex  = int32(unsafe.Offsetof(realmLazy{}.lex))
	joLexSlots = int32(unsafe.Offsetof(globalLex{}.slots))
)

func jitGetGlobalSlow(r *Realm, x *jitExit) error {
	xw := x.X(0)
	v, err := r.getGlobalSlow(x.FD.meta.keys[uint16(xw)], &r.ic[x.FD.icBase+xw>>16], bytecode.Op(x.W) == bytecode.GetGlobalOrUndef)
	if err == nil {
		x.SetOut(0, int(bytecode.DecodeA(x.W)), v)
	}
	return err
}

// jitSetGlobal: SetGlobal and SetGlobalSloppy A X store into the global
// object's slot on a hit (both forms differ only past it). A miss is
// run's call of setGlobalSlow (sloppyOp's setGlobalSloppy for
// SetGlobalSloppy), through an ExitHelper; a hit that stores a pointer
// while the collector marks leaves through the ExitOp (run's hit, with
// Go's barrier).
func jitSetGlobal(L *Lower) bool {
	a, ic := L.A8(), int(L.X(0)>>16)
	m := L.A
	done := m.NewLabel()
	h := jitSetGlobalSlow
	if L.Op() == bytecode.SetGlobalSloppy {
		h = jitSetGlobalSloppySlow
	}
	miss := L.ExitHelperAt(h, []int{a}, nil, done)
	L.LoadGlobal(r0)
	e := joICGuard(L, r0, r2, r3, r4, ic, miss, miss)
	m.Load(w32, r4, e.Offset(joICLoc))
	joSlotOffset(L, r4)
	m.Load(w64, r5, joMem(r0, joObjSlots))
	m.Add(w64, r5, r5, r4)
	L.LoadReg(r6, r7, a)
	// A pointer store while the collector marks: Go makes it, with its
	// barrier (run's hit), at the slot's offset (r4).
	marking := L.ExitLightAt(jitStoreGlobalLight, -1, nil, []int{a}, func() { L.SetArg(0, r4) }, done)
	joStoreValue(L, r5, r6, r7, r8, marking)
	m.Bind(done)
	return true
}

// jitStoreGlobalLight stores in.A into the global object's slot at
// byte offset in.Arg, which SetGlobal's template found while the
// collector marks.
func jitStoreGlobalLight(r *Realm, _ *jitSite, a, _ Value, arg uint64, _ uint32) (Value, bool) {
	*(*Value)(unsafe.Add(unsafe.Pointer(unsafe.SliceData(r.Global.slots)), arg)) = a
	return Value{}, true
}

// jitSetGlobalSlow is SetGlobal's miss: setGlobalSlow, which reads the
// frame's function for its strictness (the session binds it).
func jitSetGlobalSlow(r *Realm, x *jitExit) error {
	xw := x.X(0)
	return r.setGlobalSlow(x.FD.meta.keys[uint16(xw)], x.In[0], &r.ic[x.FD.icBase+xw>>16])
}

// jitSetGlobalSloppySlow is SetGlobalSloppy's: setGlobalSloppy.
func jitSetGlobalSloppySlow(r *Realm, x *jitExit) error {
	xw := x.X(0)
	return r.setGlobalSloppy(x.FD.meta.keys[uint16(xw)], x.In[0], &r.ic[x.FD.icBase+xw>>16])
}

// jitDefineField: DefineField A B X, a class field's or an object
// literal's definition on the instance in R[A]. run tests neither the
// epoch nor the depth: after := e.Shape; after != nil && after.parent ==
// o.shape && o.flags&(isPrototype|extensible|dict) == extensible. The
// template appends only into room the slots have (run's append may grow
// them, which allocates: the ExitOp's). The verifier proves R[A] an
// object; the template tests it anyway, at no cost to correctness.
func jitDefineField(L *Lower) bool {
	a, b, ic := L.A8(), L.B8(), int(L.X(0)>>16)
	m := L.A
	miss := L.ExitOp()
	joGuardObject(L, r0, r1, a, miss)
	e := L.ICEntry(r3, ic)
	m.Load(w64, r4, e.Offset(joICShape))
	m.BranchCmpImm(masm.Eq, w64, r4, 0, miss)
	m.Load(w64, r2, joMem(r0, joObjShape))
	m.BranchCmpMem(masm.Ne, w64, joMem(r4, joShapeParent), r2, miss)
	m.Load(w8, r5, joMem(r0, joObjFlags))
	m.AndImm(w32, r5, r5, int64(flagIsPrototype|flagExtensible|flagDict))
	m.BranchCmpImm(masm.Ne, w32, r5, int64(flagExtensible), miss)
	joAddRoom(L, r0, r6, miss)
	cont := m.NewLabel()
	joAppendBarrier(L, r0, r4, r6, r5, b, L.ExitLightAt(jitAppendSlotLight, -1, nil, []int{a, b}, nil, cont))
	joAppendSlot(L, r0, r4, r6, b)
	m.Bind(cont)
	return true
}

// A class's member initializers start with ToObject of their this, then
// AddBrand (the class has private methods) and DefPrivate for each private
// field, once per object constructed (compiler loadThisObject). ToObject
// of an object is a copy here; AddBrand and DefPrivate add the element to
// a plain object as addPrivate does, through light exits. The rest (a
// wrapper to make, an element already there, an object that is shared, a
// prototype, lazy, a dictionary or at maxShapeProps) is the ExitOp's,
// which throws run's errors.

// jitToObject: ToObject A B: R[A] = R[B] when it is an object.
func jitToObject(L *Lower) bool {
	joGuardObject(L, r0, r1, L.B8(), L.ExitOp())
	L.StoreReg(L.A8(), r0, r1)
	return true
}

// jitAddBrand: AddBrand A B, the brand R[B] on the instance R[A]
// (jitAddBrandLight).
func jitAddBrand(L *Lower) bool {
	m := L.A
	done := m.NewLabel()
	m.Jump(L.ExitLightAt(jitAddBrandLight, -1, nil, []int{L.A8(), L.B8()}, nil, done))
	m.Bind(done)
	return true
}

// jitDefPrivate: DefPrivate A B C, the private field R[B] of the instance
// R[A] with the value R[C] (jitDefPrivateLight).
func jitDefPrivate(L *Lower) bool {
	m := L.A
	done := m.NewLabel()
	m.Jump(L.ExitWideAt(jitDefPrivateLight, -1, nil, []int{L.A8(), L.B8(), L.C8()}, nil, done))
	m.Bind(done)
	return true
}

// jitPrivateTarget returns the instance and the private name of AddBrand
// or DefPrivate (a, b) when the light helpers take the case: an object and
// a private name (run's privateArg and objectArg pass), the object without
// the element (privateDefine and privateAddBrand throw), not shared and
// not lazy (addPrivate's errors and materialization), not a prototype (an
// add would move the prototype epoch, which the context caches), with a
// shape of its own short of maxShapeProps (addNamed's first case, which
// changes the object only).
func jitPrivateTarget(a, b Value) (*Object, *PrivateName, bool) {
	if !a.IsObject() || !b.isPrivate() {
		return nil, nil, false
	}
	o, pn := a.AsObject(), b.asPrivate()
	if o.flags&(flagShared|flagHasLazy|flagDict|flagIsPrototype) != 0 || o.shape.shared || o.shape.count >= maxShapeProps {
		return nil, nil, false
	}
	if o.privateSlot(pn) != nil {
		return nil, nil, false
	}
	return o, pn, true
}

// jitAddBrandLight is AddBrand's privateAddBrand on a plain instance
// (jitPrivateTarget), or declines.
func jitAddBrandLight(r *Realm, _ *jitSite, a, b Value, _ uint64, _ uint32) (Value, bool) {
	o, pn, ok := jitPrivateTarget(a, b)
	if !ok {
		return Value{}, false
	}
	o.addNamed(r, PrivateKey(pn), propCell{value: Undefined(), attrs: 0})
	return Value{}, true
}

// jitDefPrivateLight is DefPrivate's privateDefine on a plain instance
// (jitPrivateTarget), or declines.
func jitDefPrivateLight(r *Realm, _ *jitSite, in jitLightWideIn) (Value, bool) {
	o, pn, ok := jitPrivateTarget(in.In[0], in.In[1])
	if !ok {
		return Value{}, false
	}
	o.addNamed(r, PrivateKey(pn), propCell{value: in.In[2], attrs: attrWritable})
	return Value{}, true
}
