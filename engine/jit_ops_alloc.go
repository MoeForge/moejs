//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/masm"
)

// The allocation templates:
// NewObject and NewObjectLit take a plain object from the context's
// allocation pool, which Go refills (convention 6). The pool's objects
// are those internal/jit/opt's Conv.Pool describes, which the session
// fills: class Object, flags extensible only, no shape yet, slots of
// length 0 over storage of their own (object4: room for four). A template
// sets the shape and the slots' length and fills the slots: stores into
// an object no one else has seen yet, but heap pointer stores all the
// same, so while the collector marks their pointer words are logged
// (joPoolBarrier, jit_wb.go: they overwrite nil words), or under
// MOEJS_JIT_WBEXIT=1 the pool is not used then (convention 6).
//
// Every other case leaves through the ExitOp, where Go allocates as run
// does: a realm with a memory limit (poolOK is clear: Go charges each object
// when it makes it, which charging the pool at refill time is not), the
// collector marking with the barrier log full, an empty pool, a pooled
// object with less room than the instruction asks for, a hint or a
// literal past the pool's room, and NewObjectLit's site without a shape
// of the literal's property count (objectLitSlow fills it). The pool never empties from native code: an
// object taken stays in its pool slot until Go overwrites it, so it is
// reachable from there until the frame holds it.
//
// The slots' room is part of what run makes: it decides when an add
// grows them and how far (Object.growSlots, the shape tree's tallies),
// which the engine's own tests and the allocator see. run gives a hint
// or a literal of one or two properties an object2 (NewObjectCap,
// objectLit), any other an object4; a template therefore takes an object
// of room 2 from the pool's object2s and any other from its object4s
// (joPoolPart), and sets the slots' capacity to that room (joRoom) after
// checking the pooled object has at least as much.

func init() {
	jitRegister(bytecode.NewObject, jitNewObject)
	jitRegister(bytecode.NewObjectLit, jitNewObjectLit)
	jitRegister(bytecode.NewRegExp, jitNewRegExp)
}

// joPoolSlots is the room of a pooled object (object4) the templates
// take at most: a larger hint or literal leaves through the ExitOp, where
// Go makes an object of the room it asks for.
const joPoolSlots = 4

// Offsets the allocation templates read.
const (
	joRealmPlainRoot = int32(unsafe.Offsetof(Realm{}.plainRoot))
	joShapeCount     = int32(unsafe.Offsetof(Shape{}.count))
)

var _ [0]struct{} = [unsafe.Sizeof(Shape{}.count) - 4]struct{}{}

// joPoolGuards branches to miss while the realm has a memory limit, and
// under MOEJS_JIT_WBEXIT=1 while the collector marks (convention 6;
// otherwise joPoolTake logs the object's first stores then). Clobbers tmp.
func joPoolGuards(L *Lower, tmp masm.Reg, miss masm.Label) {
	L.A.BranchCmpMemImm(masm.Eq, w64, L.Ctx(jitCtxPoolOK), 0, miss)
	if !jitWBBuffered() {
		L.BranchWB(tmp, miss)
	}
}

// joPoolBarrier is the write barrier rule of a pooled object's first
// stores, its shape and the pointer words at vals (frame registers'),
// made after it: while the collector marks they overwrite nil words (a
// pooled object is fresh, and taken once), so they are made natively and
// their pointers logged (jit_wb.go), or, when the log has no room, it
// branches to miss with nothing done. Clobbers lt, x and v (unused
// without vals).
func joPoolBarrier(L *Lower, lt, x, v, shape masm.Reg, vals []masm.Addr, miss masm.Label) {
	if !jitWBBuffered() {
		return // joPoolGuards left while marking
	}
	m := L.A
	marking, back := m.NewLabel(), m.NewLabel()
	L.BranchWB(lt, marking)
	m.Bind(back)
	m.Defer(func() {
		m.Bind(marking)
		n := 1 + len(vals)
		L.wbReserve(lt, n, miss)
		L.wbBase(x)
		m.Store(w64, wbAt(x, lt, n, 0), shape)
		for i, a := range vals {
			m.Load(w64, v, a)
			m.Store(w64, wbAt(x, lt, n, 1+i), v)
		}
		m.Jump(back)
	})
}

// joRoom is the room run's object has for a hint or a literal of n
// properties, n <= joPoolSlots: NewObjectCap's object2 or object4.
func joRoom(n int) int {
	if n == 1 || n == 2 {
		return 2
	}
	return 4
}

// joPoolPart is the offset from ctx.pool of the pool part an object of
// room takes from: the object2s' for room 2, else the object4s' (0).
// The part's index and length follow at the object4s' distances.
func joPoolPart(room int) int32 {
	if room == 2 {
		return jitCtxPool2 - jitCtxPool
	}
	return 0
}

// joPoolTake takes the next object of the pool's part for room
// (joPoolPart) into o and gives its slots the capacity room, or branches
// to miss when that part is empty, that object's slots have less room or,
// while the collector marks, the barrier log has no room for the object's
// first stores (joPoolBarrier: shape and vals). It is the template's last
// guard: it commits the take. Clobbers t, lt, x and v.
func joPoolTake(L *Lower, o, t masm.Reg, room int, miss masm.Label, lt, x, v, shape masm.Reg, vals []masm.Addr) {
	m := L.A
	d := joPoolPart(room)
	m.Load(w64, t, L.Ctx(jitCtxPoolIdx+d))
	m.BranchCmpMem(masm.BelowEq, w64, L.Ctx(jitCtxPoolLen+d), t, miss)
	m.Load(w64, o, L.Ctx(jitCtxPool+d))
	m.Load(w64, o, masm.MemIdx(o, t, 8, 0))
	m.BranchCmpMemImm(masm.Below, w64, joMem(o, joObjSlotsCap), int64(room), miss)
	joPoolBarrier(L, lt, x, v, shape, vals, miss)
	m.AddImm(w64, t, t, 1)
	m.Store(w64, L.Ctx(jitCtxPoolIdx+d), t)
	m.StoreImm(w64, joMem(o, joObjSlotsCap), int64(room)) // no pointer: no barrier
}

// jitNewObject: NewObject A Bx, R[A] = an object of the realm's plain
// root shape (r.plainRoot, read through the context's realm) with the
// room NewObjectCap(Bx) gives, Bx <= joPoolSlots.
func jitNewObject(L *Lower) bool {
	a, hint := L.A8(), int(bytecode.DecodeBx(L.W()))
	m := L.A
	done := m.NewLabel()
	// Every other case (a memory limit, a full barrier log, an empty
	// pool, a larger hint) makes the object in Go: NewObjectCap, a light
	// helper, or the ExitOp under a memory limit.
	miss := L.ExitLightAt(jitNewObjectLight, a, nil, nil, nil, done)
	if hint > joPoolSlots {
		m.Jump(miss)
		m.Bind(done)
		return true
	}
	joPoolGuards(L, r1, miss)
	L.LoadRealm(r2)
	m.Load(w64, r2, joMem(r2, joRealmPlainRoot))
	joPoolTake(L, r0, r1, joRoom(hint), miss, r3, r4, masm.NoReg, r2, nil)
	m.Store(w64, joMem(r0, joObjShape), r2)
	m.MoveImm(r1, int64(tagObject))
	L.StoreReg(a, r0, r1)
	m.Bind(done)
	return true
}

// jitNewObjectLight is run's NewObject as a light helper: an allocation.
func jitNewObjectLight(r *Realm, s *jitSite, _, _ Value, _ uint64, _ uint32) (Value, bool) {
	return ObjectValue(r.NewObjectCap(int(bytecode.DecodeBx(s.w)))), true
}

// jitNewObjectLit: NewObjectLit A B C +X with 1 <= C <= joPoolSlots, as
// objectLit makes it once the site's entry has the literal's shape: the
// entry's shape s with s.count == C (objectLit tests neither the epoch
// nor the depth: the entry is only ever filled with the shape such a
// literal ends in), slots R[B..B+C-1] in the room NewObjectCap(C) gives.
// R[A] is written last: it may be one of them.
func jitNewObjectLit(L *Lower) bool {
	a, b, n, ic := L.A8(), L.B8(), L.C8(), int(L.X(0)>>16)
	m := L.A
	if n < 1 || n > joPoolSlots {
		m.Jump(L.ExitOp())
		return true
	}
	// Every other case makes the object in Go: objectLit's object of the
	// entry's shape as a light helper (a full barrier log, an empty
	// pool), or the ExitOp (a memory limit, an entry without the shape:
	// objectLitSlow).
	done := m.NewLabel()
	regs := make([]int, n)
	for i := range regs {
		regs[i] = b + i
	}
	var miss masm.Label
	if n <= 2 {
		miss = L.ExitLightAt(jitNewObjectLitLight, a, nil, regs, nil, done)
	} else {
		miss = L.ExitWideAt(jitNewObjectLitWide, a, nil, regs, nil, done)
	}
	joPoolGuards(L, r1, miss)
	e := L.ICEntry(r3, ic)
	m.Load(w64, r2, e.Offset(joICShape))
	m.BranchCmpImm(masm.Eq, w64, r2, 0, miss)
	m.BranchCmpMemImm(masm.Ne, w32, joMem(r2, joShapeCount), int64(n), miss)
	vals := make([]masm.Addr, n)
	for i := range vals {
		vals[i] = L.Reg(b+i, 0)
	}
	joPoolTake(L, r0, r1, joRoom(n), miss, r3, r4, r5, r2, vals)
	m.Store(w64, joMem(r0, joObjShape), r2)
	m.StoreImm(w64, joMem(r0, joObjSlotsLen), int64(n))
	m.Load(w64, r1, joMem(r0, joObjSlots))
	for i := range n {
		m.Copy16(joMem(r1, int32(16*i)), L.Reg(b+i, 0))
	}
	m.MoveImm(r1, int64(tagObject))
	L.StoreReg(a, r0, r1)
	m.Bind(done)
	return true
}

// jitNewObjectLitLight is objectLit's object of the site's entry's shape
// (n <= joPoolSlots values) as a light helper: newLiteral makes the object
// objectLit makes for each n (NewObjectCap's room, the values appended).
// An entry without the literal's shape declines: the ExitOp runs
// objectLitSlow.
func jitNewObjectLitLight(r *Realm, s *jitSite, a, b Value, _ uint64, icBase uint32) (Value, bool) {
	n := int(bytecode.DecodeC(s.w))
	sh := r.ic[icBase+s.x>>16].Shape
	if sh == nil || sh.count != uint32(n) {
		return Value{}, false
	}
	vals := [2]Value{a, b}
	return ObjectValue(r.newLiteral(sh, vals[:n:n])), true
}

// jitNewObjectLitWide is jitNewObjectLitLight for the literals of 3 or 4
// values.
func jitNewObjectLitWide(r *Realm, s *jitSite, in jitLightWideIn) (Value, bool) {
	n := int(bytecode.DecodeC(s.w))
	sh := r.ic[in.ICBase+s.x>>16].Shape
	if sh == nil || sh.count != uint32(n) {
		return Value{}, false
	}
	return ObjectValue(r.newLiteral(sh, in.In[:n:n])), true
}

// jitNewRegExp: NewRegExp A Bx, R[A] = a RegExp of the literal's pattern
// and flags (ConstRegExp Bx) as coldOp makes it (NewRegExp, whose compiled
// program the realm caches), as a light exit: it only allocates. One that
// fails (a pattern that does not compile, which the first evaluation
// finds) declines to the ExitOp, which throws the SyntaxError.
func jitNewRegExp(L *Lower) bool {
	done := L.A.NewLabel()
	L.emitExit(L.addSite(L.lightSite(jitNewRegExpLight, L.A8(), jitExitOp, nil, nil, done)))
	L.A.Bind(done)
	return true
}

func jitNewRegExpLight(r *Realm, s *jitSite, _, _ Value, _ uint64, _ uint32) (Value, bool) {
	rx, err := r.NewRegExp(s.meta.regexpConst(s.w >> 16))
	if err != nil {
		return Value{}, false
	}
	return ObjectValue(rx), true
}
