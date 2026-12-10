package opt

import (
	"github.com/MoeForge/moejs/internal/jit/masm"
)

// Allocation sites (Conv.Pool). NewObjectLit of a site whose inline cache
// holds the literal's shape, and NewObject with a small property hint,
// take a pre-made plain object from the Go-refilled pool instead of
// leaving for Go's allocator: the region sets the shape, the slots'
// length and the values, all of them stores into an object no one else
// has seen yet, under the write-barrier test that every heap pointer
// store takes (convention 6).
//
// The shape comes from the site's own inline cache entry, read through
// the context at run time as the interpreter reads it: nothing realm-
// specific is in the code (convention 3), and a site whose entry is
// empty or names a shape of another property count exits, so the
// baseline's objectLit fills it.
//
// MemoryLimit: the engine charges an object to the realm when it makes
// it, one by one; charging the pool when Go refills it is not the same
// (the limit would trip at another point, or objects would be charged
// that are never used). The pool is therefore used only while the
// context's PoolOK byte is set, which the engine clears for a realm with a
// memory limit; the region exits otherwise and the baseline allocates.

// poolUsable reports whether the conv has a pool an allocation of n
// properties fits.
func (b *builder) poolUsable(n int) bool {
	cv := &b.opts.Conv
	return !b.opts.NoAllocSites && cv.Pool >= 0 && cv.PoolIdx >= 0 && cv.PoolLen >= 0 && cv.PoolOK >= 0 &&
		n >= 0 && n <= int(cv.PoolSlots)
}

// newObjectLit lowers NewObjectLit A B C +X.
func (b *builder) newObjectLit(c *cur, a, bb, n int, x uint32) (bool, error) {
	if n < 1 || !b.poolUsable(n) || bb+n > int(b.fn.NumRegs) {
		return b.unsupported(c)
	}
	args := make([]*Value, n)
	for i := range args {
		args[i] = b.read(c, bb+i)
		if args[i].Type == TPtr || args[i].Type == TNone || args[i].Type == TUnknown {
			return b.unsupported(c)
		}
	}
	if s := b.inl; s != nil {
		// The callee's inline-cache entries, last (Cond 1).
		if s.icBase == nil {
			return b.unsupported(c)
		}
		args = append(args, s.icBase)
	}
	v := b.emit(c, OpNewLit, TObject, args...)
	v.Imm = int32(x >> 16)
	if b.inl != nil {
		v.Cond = 1
	}
	b.guard(c, v, ExitPool, c.in.pc)
	b.stats.AllocSites++
	b.write(c, a, v)
	return false, nil
}

// newObject lowers NewObject A Bx.
func (b *builder) newObject(c *cur, a, hint int) (bool, error) {
	if !b.poolUsable(hint) || b.opts.Conv.PlainRoot < 0 {
		return b.unsupported(c)
	}
	v := b.emit(c, OpNewObj, TObject)
	b.guard(c, v, ExitPool, c.in.pc)
	b.stats.AllocSites++
	b.write(c, a, v)
	return false, nil
}

// --- emission ---

// stubFor returns the label of an exit stub for v with the given reason
// (an instruction whose several guards have several reasons); it counts
// as a guard site.
func (e *emitter) stubFor(v *Value, reason Reason) masm.Label {
	s := &exitStub{label: e.a.NewLabel(), writes: v.Writes, consts: v.constWrites, pc: v.PC, reason: reason, entry: v.Entry, index: len(e.exits)}
	e.exits = append(e.exits, s)
	e.a.Defer(func() {
		e.a.Bind(s.label)
		e.writeBacks(s.writes, s.consts)
		e.leave(s.pc, s.entry, s.reason, s.index)
	})
	e.guards++
	return s.label
}

// tempWord is the scratch word the allocation sequences keep the new
// object in while they fill it: the one past those the allocator used.
func (e *emitter) tempWord() masm.Addr { return e.scratchAddr(e.f.scratchWords) }

// emitAlloc emits OpNewLit and OpNewObj.
func (e *emitter) emitAlloc(v *Value) {
	a := e.a
	L := &e.L
	C := &e.C
	W64 := masm.W64
	args := v.Args
	icb := icBaseArg(v)
	if icb != nil {
		args = args[:len(args)-1]
	}
	n := len(args)
	// The guards, before any effect.
	lb := e.stubFor(v, ExitBarrier)
	a.Load(W64, s1, masm.Mem(masm.Ctx, C.WBFlag))
	a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(s1, 0), 0, lb)
	e.force(lb)
	lp := e.stubFor(v, ExitPool)
	a.BranchCmpMemImm(masm.Eq, masm.W8, masm.Mem(masm.Ctx, C.PoolOK), 0, lp)
	if v.Op == OpNewLit {
		ls := e.stubFor(v, ExitShape)
		e.icEntry(v, icb) // s1 = the entry (clobbers s0)
		a.Load(W64, s1, masm.Mem(s1, L.ICShape))
		a.BranchCmpImm(masm.Eq, W64, s1, 0, ls)
		a.BranchCmpMemImm(masm.Ne, masm.W32, masm.Mem(s1, L.ShapeCount), int64(n), ls)
		e.force(ls)
	} else {
		a.Load(W64, s1, masm.Mem(masm.Ctx, C.PlainRoot))
	}
	a.Store(W64, e.tempWord(), s1) // the shape
	a.Load(W64, s0, masm.Mem(masm.Ctx, C.PoolIdx))
	a.BranchCmpMem(masm.BelowEq, W64, masm.Mem(masm.Ctx, C.PoolLen), s0, lp)
	e.force(lp)
	// Take the object.
	a.Load(W64, s1, masm.Mem(masm.Ctx, C.Pool))
	a.Load(W64, s1, masm.MemIdx(s1, s0, 8, 0))
	a.AddImm(W64, s0, s0, 1)
	a.Store(W64, masm.Mem(masm.Ctx, C.PoolIdx), s0)
	a.Load(W64, s0, e.tempWord())
	a.Store(W64, masm.Mem(s1, L.ObjShape), s0)
	a.StoreImm(W64, masm.Mem(s1, L.ObjSlotsLen), int64(n))
	a.Store(W64, e.tempWord(), s1) // the object
	if n > 0 {
		a.Load(W64, s1, masm.Mem(s1, L.ObjSlotsPtr))
		for i, x := range args {
			m := masm.Mem(s1, int32(16*i))
			switch x.Type {
			case TAny:
				a.Copy16(m, slot(x.Reg, 0))
			case TDouble:
				f := e.fpr(x, sf1)
				e.canon(x, f)
				e.storeTyped(TDouble, m, 0, f)
			default:
				e.storeTyped(x.Type, m, e.gpr(x, s0), 0)
			}
		}
	}
	r := e.dstGPR(v)
	a.Load(W64, r, e.tempWord())
	e.setGPR(v, r)
}
