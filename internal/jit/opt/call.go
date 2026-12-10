package opt

import (
	"fmt"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/masm"
)

// Calls (CallConv). A Call marked bytecode.CallOverlap becomes an OpCall:
// the region boxes every typed value the call or the code after it reads
// into its frame slot, guards the callee, and jumps to the callee's
// compiled entry; the result comes back boxed in R[A]'s slot. A call
// clobbers every machine register and the scratch words, so after it each
// register the bytecode still reads is redefined by an OpReload of its
// slot (the typed values) or left as its slot (the boxed ones), and the
// registers from R[A+2] up, which the callee's frame wrote over, become
// OpClobber values.
//
// A site that saw one callee template (Site.Callee) guards the callee's
// identity, the direct call; a site that saw several only that the callee
// is a function with compiled code, the generic call. Either exits
// (ExitCallee) at the Call, before any effect, when its guard fails: the
// baseline then makes the call.

// callConstruct is OpCall's Cond bit of a New.
const callConstruct = 2

// construct lowers New A B C (argc = B, flags = C): a direct call of the
// constructor's construct entry (CallConv.CtorEntry).
func (b *builder) construct(c *cur, a, argc, flags int) (bool, error) {
	if len(b.opts.Conv.Call.CtorEntry) == 0 {
		return b.unsupported(c)
	}
	return b.callOp(c, a, argc, flags, true)
}

// call lowers Call A B C (argc = B, flags = C): inlined (inline.go) or a
// direct call.
func (b *builder) call(c *cur, a, argc, flags int) (bool, error) {
	if b.inlinedCall(c.in) {
		return b.inlineCall(c, a, argc, flags)
	}
	return b.callOp(c, a, argc, flags, false)
}

func (b *builder) callOp(c *cur, a, argc, flags int, ctor bool) (bool, error) {
	cc := &b.opts.Conv.Call
	pc := c.in.pc
	s := b.fb.Site(pc)
	if !cc.Supported || b.opts.NoDirectCalls || flags&bytecode.CallOverlap == 0 || s.Count == 0 || b.inl != nil {
		return b.unsupported(c)
	}
	if a+2+argc > int(b.fn.NumRegs) || len(cc.Entry) == 0 {
		return b.unsupported(c)
	}
	if ctor {
		flags &^= bytecode.CallUndefThis // New reads no this
	}
	callee := s.Callee
	if callee == CalleePoly {
		callee = nil
	}
	undefThis := flags&bytecode.CallUndefThis != 0
	v := b.emit(c, OpCall, TAny)
	v.Reg = a
	v.Imm = int32(argc)
	v.Bits = uint64(uintptr(callee))
	if undefThis || ctor {
		v.Cond = 1 // R[A+1] is not read
	}
	if ctor {
		v.Cond |= callConstruct
	}
	v.Guarded = true
	v.Reason = ExitCallee
	v.PC = pc
	v.Entry = b.headers[pc] || pc == b.rs.Entry
	v.Writes = b.callWrites(c.blk, pc, a, undefThis || ctor)
	b.stats.Guards++
	if callee != nil {
		b.stats.DirectCalls++
		b.refs = append(b.refs, callee)
	}
	// After the call: the typed values the bytecode reads from here on
	// come back from their slots; R[A] is the result; the registers from
	// R[A+2] up are the callee's leftovers.
	next := b.g.index[c.in.next]
	var live regSet
	if next >= 0 && next < len(b.live) {
		live = b.live[next]
	}
	live.each(func(r int) {
		if r == a || r >= a+2 {
			return
		}
		d := b.read(c, r)
		switch d.Type {
		case TInt32, TDouble, TBool, TObject:
		default:
			return // a boxed value is its slot; nothing else lives in a register
		}
		if d.entryConst && d.Reg == r {
			return // the slot and the constant are unchanged (a copy in another register is reloaded)
		}
		rl := b.emit(c, OpReload, d.Type)
		rl.Reg = r
		rl.replaces = d
		b.f.writeVar(c.blk, r, rl)
	})
	b.f.writeVar(c.blk, a, v)
	for r := a + 2; r < int(b.fn.NumRegs); r++ {
		cl := b.emit(c, OpClobber, TAny)
		cl.Reg = r
		b.f.writeVar(c.blk, r, cl)
	}
	return false, nil
}

// callWrites lists the values a call boxes into their slots first: the
// current definition of every register live at the call (which the call
// reads, or the code after it), except a plain call's this, which the
// call does not read.
func (b *builder) callWrites(blk *Block, pc, a int, undefThis bool) []writeBack {
	idx := b.g.index[pc]
	if idx < 0 {
		return nil
	}
	var after regSet
	if n := b.g.index[b.g.ins[idx].next]; n >= 0 && n < len(b.live) {
		after = b.live[n]
	}
	var ws []writeBack
	b.live[idx].each(func(r int) {
		if undefThis && r == a+1 && !after.has(r) {
			return
		}
		v := b.f.readVar(blk, r, b.entryValue)
		if v != nil {
			ws = append(ws, writeBack{Reg: r, Val: v})
		}
	})
	return ws
}

// callSpans checks that no value the allocator placed in a register or
// a scratch word is live across a call, which clobbers them all: the
// lowering redefines what the bytecode reads after a call as reloads, so
// such a value is a bug in the compiler, and the region is not compiled.
// Liveness is the IR's own (SSA, over the blocks): a value whose linear
// interval spans a call but which is dead there (a loop parameter used
// after the loop, whose register the back edge's moves set again) is fine.
func (f *Func) callSpans() error {
	has := false
	for _, blk := range f.Blocks {
		for _, v := range blk.Vals {
			if v.Op == OpCall {
				has = true
			}
		}
	}
	if !has {
		return nil
	}
	liveOut := f.liveOut()
	placed := func(v *Value) bool {
		switch v.loc.kind {
		case locGPR, locFPR, locScratch:
			return true
		}
		return false
	}
	for _, blk := range f.Blocks {
		live := map[*Value]bool{}
		for v := range liveOut[blk] {
			live[v] = true
		}
		for i := len(blk.Vals) - 1; i >= 0; i-- {
			v := blk.Vals[i]
			delete(live, v)
			if v.Op == OpCall {
				for x := range live {
					if placed(x) {
						return fmt.Errorf("%w: v%d (%s) lives across the call v%d", ErrUnsupported, x.ID, x.Op, v.ID)
					}
				}
			}
			if v.Op == OpParam {
				continue
			}
			for _, x := range valueUses(v) {
				live[x] = true
			}
		}
	}
	return nil
}

// valueUses lists the values v reads: its arguments and the values its
// exit writes back.
func valueUses(v *Value) []*Value {
	var out []*Value
	for _, a := range v.Args {
		if a != nil {
			out = append(out, a)
		}
	}
	for _, w := range v.Writes {
		out = append(out, w.Val)
	}
	return out
}

// liveOut computes the values live at the end of each block: those a
// successor reads before defining (a parameter's argument is read at the
// end of its predecessor).
func (f *Func) liveOut() map[*Block]map[*Value]bool {
	liveIn := map[*Block]map[*Value]bool{}
	liveOut := map[*Block]map[*Value]bool{}
	for _, blk := range f.Blocks {
		liveIn[blk] = map[*Value]bool{}
		liveOut[blk] = map[*Value]bool{}
	}
	for changed := true; changed; {
		changed = false
		for i := len(f.Blocks) - 1; i >= 0; i-- {
			blk := f.Blocks[i]
			out := liveOut[blk]
			for _, s := range blk.Succs {
				idx := -1
				for k, p := range s.Preds {
					if p == blk {
						idx = k
					}
				}
				for v := range liveIn[s] {
					if v.Op == OpParam && v.Block == s {
						continue
					}
					if !out[v] {
						out[v] = true
						changed = true
					}
				}
				for _, p := range s.Params {
					if idx >= 0 && idx < len(p.Args) && p.Args[idx] != p && !out[p.Args[idx]] {
						out[p.Args[idx]] = true
						changed = true
					}
				}
			}
			in := map[*Value]bool{}
			for v := range out {
				in[v] = true
			}
			for k := len(blk.Vals) - 1; k >= 0; k-- {
				v := blk.Vals[k]
				if v.Op != OpParam {
					delete(in, v)
					for _, x := range valueUses(v) {
						in[x] = true
					}
				}
			}
			for _, p := range blk.Params {
				in[p] = true // defined at the block's start, by its edges
			}
			if len(in) != len(liveIn[blk]) {
				changed = true
			}
			liveIn[blk] = in
		}
	}
	return liveOut
}

// --- emission ---

// callSite is a call the emitter wrote, for Region.Calls.
type callSite struct {
	pc   int
	ret  masm.Label
	live []uint8
}

// emitCall emits an OpCall (see CallConv).
func (e *emitter) emitCall(v *Value) {
	a := e.a
	L := &e.L
	cc := &e.C.Call
	A := v.Reg
	// 1. The call block and everything read after the call, in the slots.
	e.writeBacks(v.Writes, v.constWrites)
	// 2. The callee: a function object (of the one template).
	// The exit writes nothing more: step 1 put the frame in its slots.
	s := &exitStub{label: a.NewLabel(), pc: v.PC, reason: v.Reason, entry: v.Entry, index: len(e.exits)}
	e.exits = append(e.exits, s)
	l := s.label
	a.Defer(func() {
		a.Bind(l)
		e.leave(s.pc, s.entry, s.reason, s.index)
	})
	e.guards++
	a.BranchCmpMemImm(masm.Ne, masm.W64, slot(A, L.ValueBits), int64(L.TagObject), l)
	a.Load(masm.W64, s0, slot(A, L.ValuePtr))
	a.BranchCmpImm(masm.Eq, masm.W64, s0, 0, l)
	a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(s0, L.ObjClass), int64(L.ClassFunction), l)
	if v.Bits != 0 {
		a.MovePtr(s1, uintptr(v.Bits))
		a.BranchCmpMem(masm.Ne, masm.W64, masm.Mem(s0, cc.Identity), s1, l)
	}
	// 3. Its compiled entry.
	entry := cc.Entry
	if v.Cond&callConstruct != 0 {
		entry = cc.CtorEntry
	}
	for _, off := range entry {
		a.Load(masm.W64, s0, masm.Mem(s0, off))
		a.BranchCmpImm(masm.Eq, masm.W64, s0, 0, l)
	}
	e.force(l)
	// 4. The return address, the call word, the callee's base.
	ret := a.NewLabel()
	a.LoadLabelAddr(s1, ret)
	a.Store(masm.W64, masm.Mem(masm.Ctx, cc.ReturnPC), s1)
	// The instruction word as the bytecode has it.
	w := e.b.fn.Code[v.PC]
	a.MoveImm(s1, int64(w))
	a.Store(masm.W64, masm.Mem(masm.Ctx, cc.CallWord), s1)
	a.AddImm(masm.W64, masm.Frame, masm.Frame, int64(16*(A+2)))
	a.JumpReg(s0)
	// 6. Back with the result.
	a.Bind(ret)
	a.Store(masm.W64, slot(A, L.ValuePtr), masm.Reg(cc.ResultPtr))
	a.Store(masm.W64, slot(A, L.ValueBits), masm.Reg(cc.ResultBits))
	var live []uint8
	for _, r := range e.b.liveRegs(e.b.g.ins[e.b.g.index[v.PC]].next) {
		if int(r) != A {
			live = append(live, r)
		}
	}
	e.calls = append(e.calls, callSite{pc: v.PC, ret: ret, live: live})
}

// emitReload emits an OpReload: the typed value of v.Reg from its slot,
// which holds it boxed (the call's write-back, or the slot as the region
// found it), so no guard.
func (e *emitter) emitReload(v *Value) {
	a := e.a
	L := &e.L
	m := slot(v.Reg, 0)
	switch v.Type {
	case TInt32:
		a.LoadDouble(sf1, m.Offset(L.ValueBits))
		r := e.dstGPR(v)
		a.BranchTruncateDoubleToInt32(r, sf1, e.trap())
		e.setGPR(v, r)
	case TDouble:
		x := e.dstFPR(v)
		a.LoadDouble(x, m.Offset(L.ValueBits))
		e.setFPR(v, x)
	case TBool:
		r := e.dstGPR(v)
		a.Load(masm.W64, r, m.Offset(L.ValueBits))
		a.AndImm(masm.W32, r, r, 1)
		e.setGPR(v, r)
	case TObject:
		r := e.dstGPR(v)
		a.Load(masm.W64, r, m.Offset(L.ValuePtr))
		e.setGPR(v, r)
	}
}

// trap returns a label of out-of-line code that faults: the target of a
// branch the compiler has proved never taken.
func (e *emitter) trap() masm.Label {
	if e.trapLabel == nil {
		l := e.a.NewLabel()
		e.trapLabel = &l
		e.a.Defer(func() {
			e.a.Bind(l)
			e.a.Trap()
		})
	}
	return *e.trapLabel
}

// regionRefs converts the builder's references for Region.Refs.
func regionRefs(refs []unsafe.Pointer) []unsafe.Pointer {
	if len(refs) == 0 {
		return nil
	}
	return append([]unsafe.Pointer(nil), refs...)
}
