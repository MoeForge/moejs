package opt

import (
	"fmt"
	"sort"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/masm"
)

// Inlining (Options.MaxInlineOps, CallConv.Inline). A Call whose site saw
// one callee template, small and plain (no loop, no call, no closure
// environment, no arguments object, rest parameter or exception handler),
// is lowered in place: the region guards that R[A] is a closure of that
// template, of the running realm, with its inline caches bound, and that
// the call depth is below the limit (a real call would fail there), then
// lowers the callee's bytecode into the same IR, its registers renamed
// into a range of IR registers of their own (inlineRegs on) and its
// parameters the caller's argument values. The callee's Ret writes the
// result to the caller's R[A] and goes on after the Call.
//
// The callee has no frame: its registers live in machine registers or
// scratch words only, never in a frame slot. Every exit inside the inlined
// body (its guards and anything the region does not compile) therefore
// leaves to the caller's Call with the caller's frame as it was before the
// call: the write-backs of an inlined frame's exits are the caller's
// registers live at the Call (the callee, this and the arguments, and
// everything read after the call), and the baseline then makes the call
// itself. Its slots written back, nothing of the callee survives. For that
// to be right the inlined body must have had no effect before any of its
// exits: a store or an allocation of the callee may be followed by no
// guard (checkInlined), and a callee value that would need a frame slot
// (a boxed value: undefined, a string, a value of mixed kinds) is not
// inlined either. A call that turns out not inlinable this way is built
// again as a call (CompileRegion).

// inlineRegs is the first IR register of the inlined callees: callee k
// has the registers inlineRegs + 256*k + r.
const inlineRegs = 4096

// Nested inlining. A callee's own Call is inlined into it the same way, up
// to maxInlineLevels callees deep (the region's function's callee is level
// 0): an inlined body has no frame and cannot call, so a callee whose call
// is not inlinable is not inlined either. Every exit anywhere in the tree
// leaves to the caller's Call (the outermost), with its write-backs, and
// the effect rule (checkInlined) holds over the whole tree; any failure
// inside it names the caller's Call, which a rebuild then makes a call.
// maxInlineTotal bounds the instructions inlined into one region.
const (
	maxInlineLevels = 3
	maxInlineTotal  = 160
)

// inlineState is the state of a callee being inlined.
type inlineState struct {
	callee    *bytecode.Function
	callPC    int  // the caller's Call (the outermost of a nest)
	entry     bool // an exit at the Call is an entry exit
	a         int  // the IR register of the Call's A: the callee register, the result's
	parent    *inlineState
	level     int // 0 for a callee of the region's function, parent.level+1 below
	off       int // the IR register of the callee's R[0]
	undefThis bool
	this      *Value // R[A+1] at the call (nil with undefThis)
	fobj      *Value // the callee's function object (the guard)
	icBase    *Value // the callee's inline-cache entries (nil without)
	guard     *Value // the callee guard, whose write-backs every exit copies
	spec      [256]Type
	cont      *Block // the block after the call
}

// exitWrites returns the write-backs of an exit inside the inlined body:
// the caller's registers live at the Call, those of the callee guard (a
// copy: passes edit the lists in place, and replaceUses keeps the
// guard's current).
func (s *inlineState) exitWrites(b *builder, blk *Block, exclude *Value) []writeBack {
	return append([]writeBack(nil), s.guard.Writes...)
}

// inlineFailure reports that the call at pc cannot be inlined after all:
// CompileRegion builds the region again with the call as a call.
type inlineFailure struct{ pc int }

func (e *inlineFailure) Error() string {
	return fmt.Sprintf("jit/opt: the call at pc %d is not inlinable", e.pc)
}

// inlinedCall reports whether the call in is inlined. It depends only on
// the instruction, the feedback and the options, so that speculate (which
// needs to know whether the region calls) and the lowering agree.
func (b *builder) inlinedCall(in *insn) bool {
	return len(b.inlineTargets(in)) > 0
}

// inlineTargets returns the templates the call in is inlined for (none:
// it is not). A site of one template (Site.Callee) inlines that one; a
// site of several (CalleePoly, PolyCalleeFeedback) dispatches on the
// template among up to MaxPolyCallees, all inlinable, and exits for any
// other callee (as the guard of one template does: the site's exits then
// make it a call, MaxExits).
func (b *builder) inlineTargets(in *insn) []*bytecode.Function {
	if in.op != bytecode.Call || b.opts.NoInline || b.opts.MaxInlineOps <= 0 {
		return nil
	}
	level := 0
	if b.inl != nil {
		level = b.inl.level + 1 // a Call inside an inlined callee (its pc is the callee's)
	} else if b.noInline[in.pc] {
		return nil
	}
	if level >= maxInlineLevels {
		return nil
	}
	if ic := &b.opts.Conv.Call.Inline; !ic.Supported || b.opts.Conv.Realm < 0 || ic.Depth < 0 || b.opts.Conv.Call.Identity <= 0 {
		return nil
	}
	s := b.fb.Site(in.pc)
	if s.Count == 0 || s.Callee == nil {
		return nil
	}
	if b.opts.MaxExits > 0 && s.Exits >= b.opts.MaxExits/2 {
		// The inlined body's exits count at the Call: past half the
		// blacklist mark, make the call a call (whose region lives on)
		// rather than have the region blacklisted.
		return nil
	}
	cf, ok := b.fb.(CalleeFeedback)
	if !ok {
		return nil
	}
	a, argc := int(bytecode.DecodeA(in.w)), int(bytecode.DecodeB(in.w))
	if a+2+argc > int(b.fn.NumRegs) {
		return nil
	}
	// The sentinel is compared, never converted: Site.Callee is a
	// template only when it is not CalleePoly.
	var fns []*bytecode.Function
	if s.Callee == CalleePoly {
		pf, ok := b.fb.(PolyCalleeFeedback)
		if !ok {
			return nil
		}
		if fns = pf.Callees(in.pc); len(fns) < 2 || len(fns) > MaxPolyCallees {
			return nil
		}
	} else {
		fns = []*bytecode.Function{(*bytecode.Function)(s.Callee)}
	}
	for _, fn := range fns {
		if !inlinable(fn, argc, b.opts.MaxInlineOps, level+1 < maxInlineLevels) || cf.CalleeFeedback(fn) == nil {
			return nil
		}
	}
	return fns
}

// inlinable reports whether fn, called with argc arguments, is a callee
// the region may inline: a plain function of at most max instructions
// with no loop or exception handler, and no call unless calls (its Calls
// are then inlined into it in turn, or it is not inlined), which takes
// all its parameters from the arguments.
func inlinable(fn *bytecode.Function, argc, max int, calls bool) bool {
	if fn.Generator || fn.Async || fn.HasRest || fn.HasArguments || fn.NewTarget || fn.ScriptOrModule ||
		len(fn.CaptureLayout) > 0 || fn.Extra != nil || len(fn.Handlers) > 0 || fn.NumRegs > 255 {
		return false
	}
	switch fn.Kind {
	case bytecode.KindNormal, bytecode.KindMethod, bytecode.KindArrow:
	default:
		return false
	}
	if int(fn.NumParams) > argc {
		return false // a missing parameter would be undefined: a boxed value
	}
	n := 0
	for pc := 0; pc < len(fn.Code); {
		w := fn.Code[pc]
		op := bytecode.DecodeOp(w)
		if n++; n > max {
			return false
		}
		switch op {
		case bytecode.Call:
			if !calls {
				return false
			}
		case bytecode.New, bytecode.CallSpread, bytecode.CallEval, bytecode.SuperCall,
			bytecode.SuperCallSpread, bytecode.Closure, bytecode.Throw:
			return false
		}
		if (op.Jumps() || op == bytecode.Jmp) && bytecode.DecodeSBx(w) < 0 {
			return false // a loop
		}
		pc += 1 + op.ExtraWords()
	}
	return true
}

// inlineCall lowers the Call at c (A, argc, flags) by inlining its
// callee: one template behind a callee guard, or several dispatched on
// the template (inlineTargets) behind a guard of any template, each body
// behind a guard of its inline caches, and for any other callee an exit
// at the Call. Every body goes on in one block after the Call.
func (b *builder) inlineCall(c *cur, a, argc, flags int) (bool, error) {
	pc := c.in.pc
	fns := b.inlineTargets(c.in)
	parent := b.inl
	root, level, entry := pc, 0, b.headers[pc] || pc == b.rs.Entry
	if parent != nil {
		root, level, entry = parent.callPC, parent.level+1, parent.entry
	}
	fail := &inlineFailure{pc: root}
	fv := b.read(c, a)
	if fv.Type != TAny && fv.Type != TObject {
		return true, fail
	}
	cont := b.f.newBlock(c.in.next)
	cont.joinTypes = true
	if parent != nil {
		cont.inlCall = root + 1 // a block of the enclosing callee
	}
	in := inlineState{a: b.vr(a), parent: parent, level: level, callPC: root, entry: entry,
		undefThis: flags&bytecode.CallUndefThis != 0, cont: cont}
	if !in.undefThis {
		in.this = b.read(c, a+1)
	}
	// The guard, at the Call: the caller's frame is what an exit writes.
	// At level k the real calls would run k frames deeper: the depth
	// limit is checked k lower (Imm bits 8 up).
	g := b.emit(c, OpCalleeGuard, TObject, fv)
	g.Imm = int32(level) << 8
	poly := b.fb.Site(pc).Callee == CalleePoly
	if !poly {
		g.Bits = uint64(uintptr(unsafe.Pointer(fns[0])))
		if fns[0].ICCount > 0 {
			g.Imm |= 1 // and its inline caches bound
		}
	}
	b.guard(c, g, ExitCallee, pc)
	in.guard = g
	if parent != nil {
		in.guard = parent.guard // the caller's Call's write-backs
	} else {
		if b.inlineGuards == nil {
			b.inlineGuards = map[int]*Value{}
		}
		b.inlineGuards[pc] = g
	}
	if !poly {
		if err := b.inlineBody(c, fns[0], &in, g, fail); err != nil {
			return true, err
		}
	} else {
		b.stats.PolyCalls++
		for _, fn := range fns {
			t := b.emit(c, OpCalleeIs, TBool, g)
			t.Bits = uint64(uintptr(unsafe.Pointer(fn)))
			b.emit(c, OpBranch, TNone, t)
			body, next := b.f.newBlock(pc), b.f.newBlock(pc)
			if parent != nil {
				body.inlCall, next.inlCall = root+1, root+1
			}
			addEdge(c.blk, body)
			addEdge(c.blk, next)
			b.f.seal(body, b.entryValue)
			b.f.seal(next, b.entryValue)
			c.blk = body
			fo := g
			if fn.ICCount > 0 {
				// The template is known; its inline caches are not.
				fo = b.emit(c, OpCalleeGuard, TObject, g)
				fo.Bits = uint64(uintptr(unsafe.Pointer(fn)))
				fo.Imm = 3
				b.guard(c, fo, ExitCallee, pc)
			}
			if err := b.inlineBody(c, fn, &in, fo, fail); err != nil {
				return true, err
			}
			c.blk = next
		}
		// Any other callee: an exit at the Call (the outermost one in a
		// nest), before anything of the call.
		b.exitTo(c, pc, ExitCallee)
	}
	if len(cont.Preds) == 0 {
		return true, fail // never returns
	}
	b.f.seal(cont, b.entryValue)
	c.blk = cont
	return false, nil
}

// inlineBody lowers the callee into c's block, in which fo is its
// function object (a guard's result): its registers renamed into a range
// of their own, its parameters the Call's arguments, its returns going on
// in the state's cont (inlineRet).
func (b *builder) inlineBody(c *cur, callee *bytecode.Function, in *inlineState, fo *Value, fail *inlineFailure) error {
	if b.inlineOps += countOps(callee); b.inlineOps > maxInlineTotal {
		return fail
	}
	cfb := b.fb.(CalleeFeedback).CalleeFeedback(callee)
	s := new(inlineState)
	*s = *in
	s.callee, s.fobj = callee, fo
	s.off = inlineRegs + 256*b.inlined
	if callee.ICCount > 0 {
		s.icBase = b.emit(c, OpICBase, TPtr, fo)
	}
	b.inlined++
	b.inlineCalls = append(b.inlineCalls, s.callPC)
	a := int(bytecode.DecodeA(c.in.w))
	// The callee's parameters are the arguments' values; its other
	// registers are defined here too, as values of no slot, so that a
	// read of one the callee did not write (refused by checkInlined)
	// stops here instead of reaching into the caller's blocks.
	for i := 0; i < int(callee.NumRegs); i++ {
		if i < int(callee.NumParams) {
			b.f.writeVar(c.blk, s.off+i, b.read(c, a+2+i))
		} else {
			b.f.writeVar(c.blk, s.off+i, b.poisoned(s.off+i))
		}
	}
	// Lower the callee with the builder's per-function state its own.
	saved := *b
	restore := func() {
		blocks, stats, refs, inlined, calls, ops, err := b.f.Blocks, b.stats, b.refs, b.inlined, b.inlineCalls, b.inlineOps, b.err
		*b = saved
		b.f.Blocks, b.stats, b.refs, b.inlined, b.inlineCalls, b.inlineOps, b.err = blocks, stats, refs, inlined, calls, ops, err
	}
	b.fn, b.fb = callee, cfb
	b.g = buildCFG(callee)
	b.live = b.g.liveness()
	b.inRegion = map[int]bool{}
	var pcs []int
	for _, in := range b.g.ins {
		b.inRegion[in.pc] = true
		pcs = append(pcs, in.pc)
	}
	b.inl = s
	s.spec, _, _, _ = b.speculateOver(pcs)
	b.starts = map[int]bool{0: true}
	for _, in := range b.g.ins {
		if in.op.Jumps() || in.op == bytecode.Jmp {
			for _, t := range in.successors() {
				b.starts[t] = true
			}
		}
	}
	b.headers, b.latches, b.loopCache = map[int]bool{}, map[int]bool{}, nil
	b.blockAt = map[int]*Block{}
	var starts []int
	for p := range b.starts {
		if p < len(callee.Code) && b.g.index[p] >= 0 {
			starts = append(starts, p)
		}
	}
	sort.Ints(starts)
	for _, p := range starts {
		blk := b.f.newBlock(p)
		blk.inlCall = s.callPC + 1
		// No loop: a join's arguments are all known when its parameter
		// is made, so it takes their join (no guarded conversion, which
		// would exit to the Call).
		blk.joinTypes = true
		b.blockAt[p] = blk
	}
	b.emit(c, OpJump, TNone)
	addEdge(c.blk, b.blockAt[0])
	// Every edge of the callee goes forward (no loop): a block's
	// predecessors are all known when its turn comes, so it is sealed
	// first; one without any is unreachable and dropped.
	for _, p := range starts {
		blk := b.blockAt[p]
		if len(blk.Preds) == 0 {
			b.f.Blocks = removeBlock(b.f.Blocks, blk)
			continue
		}
		b.f.seal(blk, b.entryValue)
		if err := b.lowerBlock(blk); err != nil {
			restore()
			return err
		}
	}
	restore()
	b.stats.Inlined++
	b.refs = append(b.refs, unsafe.Pointer(callee))
	return nil
}

// countOps returns the number of instructions of fn.
func countOps(fn *bytecode.Function) int {
	n := 0
	for pc := 0; pc < len(fn.Code); pc += 1 + bytecode.DecodeOp(fn.Code[pc]).ExtraWords() {
		n++
	}
	return n
}

func removeBlock(bs []*Block, blk *Block) []*Block {
	for i, x := range bs {
		if x == blk {
			return append(bs[:i:i], bs[i+1:]...)
		}
	}
	return bs
}

// inlineRet lowers the Ret (or RetUndef) of an inlined callee: the result
// becomes the caller's R[A], and the block goes on after the Call.
func (b *builder) inlineRet(c *cur, op bytecode.Op, r int) (bool, error) {
	s := b.inl
	var v *Value
	if op == bytecode.Ret {
		v = b.read(c, r)
		switch v.Type {
		case TInt32, TDouble, TBool, TObject:
		case TAny:
			if v.Op == OpConstBox && v.Reg >= inlineRegs {
				// undefined or null (inlineConstBox): into R[A].
				x := b.emit(c, OpStoreBox, TAny)
				x.Bits = v.Bits
				x.Reg = s.a
				v = x
				break
			}
			if v.Reg >= inlineRegs {
				return true, &inlineFailure{pc: s.callPC}
			}
			if v.Reg != s.a {
				// A value of the caller's (an argument, this): its slot.
				cp := b.emit(c, OpCopySlot, TAny, v)
				cp.Reg = s.a
				v = cp
			}
		default:
			return true, &inlineFailure{pc: s.callPC}
		}
	} else {
		v = b.emit(c, OpStoreBox, TAny)
		v.Bits = b.opts.Layout.BitsUndefined
		v.Reg = s.a
	}
	b.f.writeVar(c.blk, s.a, v)
	b.emit(c, OpJump, TNone)
	addEdge(c.blk, s.cont)
	return true, nil
}

// inlineThis lowers LoadThis and CoerceThis A: in an inlined callee, the
// call's this (an object), or the global object for a sloppy callee
// called with an undefined this; anything else is not inlined. Outside an
// inlined callee neither is compiled.
func (b *builder) inlineThis(c *cur, r int) (bool, error) {
	s := b.inl
	if s == nil {
		return b.unsupported(c)
	}
	fail := func() (bool, error) { return true, &inlineFailure{pc: s.callPC} }
	if s.callee.Kind == bytecode.KindArrow {
		return fail() // the closure's captured this
	}
	if s.undefThis {
		if c.in.op != bytecode.CoerceThis || b.opts.Conv.Global < 0 {
			return fail()
		}
		g := b.global(c)
		g.Reg = b.vr(r)
		b.def(c, r, g)
		return false, nil
	}
	t := s.this
	switch t.Type {
	case TObject:
		b.def(c, r, t)
	case TAny:
		u := b.emit(c, OpUnboxObj, TObject, t)
		u.Reg = b.vr(r)
		b.guard(c, u, ExitGuardKind, c.in.pc)
		b.def(c, r, u)
	default:
		return fail()
	}
	return false, nil
}

// inlineConstBox defines register r of an inlined callee as the boxed
// constant bits: a boolean is a typed constant; undefined and null have no
// typed form and no slot to live in, so they are a value outside the
// block's code that checkInlined refuses wherever it is used.
func (b *builder) inlineConstBox(c *cur, r int, bits uint64) {
	L := &b.opts.Layout
	var v *Value
	switch bits {
	case L.BitsTrue, L.BitsFalse:
		v = b.emit(c, OpConstI, TBool)
		if bits == L.BitsTrue {
			v.Imm = 1
		}
	default:
		v = b.f.newValue(c.blk, OpConstBox, TAny)
		v.Bits = bits
		v.PC = c.in.pc
	}
	v.Reg = b.vr(r)
	b.def(c, r, v)
}

// icArgs returns the operands of an inline-cache access of the object o:
// o, and in an inlined callee the callee's inline-cache entries.
func (b *builder) icArgs(o *Value) []*Value {
	if s := b.inl; s != nil {
		if s.icBase == nil {
			panic("jit/opt: an inline cache access in a callee without inline caches")
		}
		return []*Value{o, s.icBase}
	}
	return []*Value{o}
}

// poisoned returns the value of the register reg of an inlined callee
// that no definition reaches: a boxed value of no slot, which
// checkInlined rejects wherever it is used.
func (b *builder) poisoned(reg int) *Value {
	v := b.f.newValue(b.entry, OpLoadSlot, TAny)
	v.Reg = reg
	return v
}

// inlinedCallOf returns the pc of the Call whose callee has the IR
// register reg.
func (b *builder) inlinedCallOf(reg int) int {
	return b.inlineCalls[(reg-inlineRegs)/256]
}

// checkInlined checks the built IR of the inlined callees: no boxed value
// of a callee register (it would need a frame slot the callee does not
// have) is defined or used, and no exit follows a store or an allocation
// of a callee (the baseline would make the call again, and its effect
// twice).
func (b *builder) checkInlined() error {
	bad := func(v *Value) bool { return v != nil && v.Type == TAny && v.Reg >= inlineRegs }
	for _, blk := range b.f.Blocks {
		for _, v := range blk.Vals {
			if bad(v) {
				return &inlineFailure{pc: b.inlinedCallOf(v.Reg)}
			}
			for _, x := range valueUses(v) {
				if bad(x) {
					return &inlineFailure{pc: b.inlinedCallOf(x.Reg)}
				}
			}
		}
	}
	// An effect: a store to memory, an allocation from the pool, or a
	// write of a caller's frame slot (the Ret's write of R[A]; the callee
	// writes no other caller register). An exit after one would leave the
	// effect made and the baseline would make it again (or call a callee
	// register that holds the result).
	effect := func(v *Value) bool {
		if isStore(v.Op) || v.Op == OpNewLit || v.Op == OpNewObj {
			return true
		}
		switch v.Op {
		case OpParam, OpLoadSlot, OpConstBox:
			return false
		}
		return v.Type == TAny && v.Reg >= 0 && v.Reg < inlineRegs
	}
	exits := func(v *Value) bool { return v.Guarded || v.Op == OpExit || v.Op == OpFuel }
	storedOut := map[*Block]bool{}
	for changed := true; changed; {
		changed = false
		for _, blk := range b.f.Blocks {
			if blk.inlCall == 0 {
				continue
			}
			st := false
			for _, p := range blk.Preds {
				st = st || storedOut[p]
			}
			for _, v := range blk.Vals {
				if exits(v) && st {
					return &inlineFailure{pc: blk.inlCall - 1}
				}
				st = st || effect(v)
			}
			if st != storedOut[blk] {
				storedOut[blk] = st
				changed = true
			}
		}
	}
	return nil
}

// --- emission ---

// emitCalleeGuard emits an OpCalleeGuard (see InlineConv).
func (e *emitter) emitCalleeGuard(v *Value) {
	a := e.a
	L := &e.L
	cc := &e.C.Call
	in := &cc.Inline
	W64 := masm.W64
	l := e.guardLabel(v)
	x := v.Args[0]
	r := e.dstGPR(v)
	if v.Imm&2 != 0 {
		// A dispatched callee: Args[0] is the function object, of the
		// template, the realm and the depth checked; its inline caches
		// are left.
		if xr := e.gpr(x, s0); xr != r {
			a.Move(W64, r, xr)
		}
		a.BranchCmpMemImm(masm.Eq, masm.W32, masm.Mem(r, in.ICBase), int64(in.ICUnbound), l)
		e.force(l)
		e.setGPR(v, r)
		return
	}
	switch x.Type {
	case TObject:
		if xr := e.gpr(x, s0); xr != r {
			a.Move(W64, r, xr)
		}
	default:
		m := slot(x.Reg, 0)
		a.BranchCmpMemImm(masm.Ne, W64, m.Offset(L.ValueBits), int64(L.TagObject), l)
		a.Load(W64, r, m.Offset(L.ValuePtr))
		a.BranchCmpImm(masm.Eq, W64, r, 0, l)
	}
	a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(r, L.ObjClass), int64(L.ClassFunction), l)
	if v.Bits != 0 {
		a.MovePtr(s1, uintptr(v.Bits))
		a.BranchCmpMem(masm.Ne, W64, masm.Mem(r, cc.Identity), s1, l)
	}
	a.Load(W64, s1, masm.Mem(masm.Ctx, e.C.Realm))
	a.BranchCmpMem(masm.Ne, W64, masm.Mem(r, in.Realm), s1, l)
	if v.Imm&1 != 0 {
		a.BranchCmpMemImm(masm.Eq, masm.W32, masm.Mem(r, in.ICBase), int64(in.ICUnbound), l)
	}
	a.Load(W64, s1, masm.Mem(masm.Ctx, in.Depth))
	a.BranchCmpMemImm(masm.Ge, masm.W32, masm.Mem(s1, 0), int64(in.MaxDepth)-int64(v.Imm>>8), l)
	e.force(l)
	e.setGPR(v, r)
}

// emitICBase emits an OpICBase: the context's inline-cache table plus
// the function object's IC base times the entry size.
func (e *emitter) emitICBase(v *Value) {
	a := e.a
	f := e.gpr(v.Args[0], s0)
	a.Load(masm.W32, s1, masm.Mem(f, e.C.Call.Inline.ICBase))
	sz := e.L.ICSize
	if sz <= 0 || sz&(sz-1) != 0 {
		panic("jit/opt: inline-cache entry size not a power of two")
	}
	sh := uint8(0)
	for int32(1)<<sh < sz {
		sh++
	}
	a.ShlImm(masm.W64, s1, s1, sh)
	r := e.dstGPR(v)
	a.Load(masm.W64, r, masm.Mem(masm.Ctx, e.C.ICTable))
	a.Add(masm.W64, r, r, s1)
	e.setGPR(v, r)
}
