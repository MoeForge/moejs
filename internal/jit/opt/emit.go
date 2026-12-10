package opt

import (
	"errors"
	"fmt"
	"math"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/masm"
	"github.com/MoeForge/moejs/internal/jit/masm/arch"
)

// The emitter writes a region's IR through the portable macro-assembler,
// so the package builds and generates code for every target masm has a
// backend for. Its own scratch registers are R0 and R1 (RetPtr and
// RetBits, which a call clobbers anyway) and F12, F13; the allocator never
// hands them out. masm keeps hidden scratch registers of its own for its
// composite operations, and its three-operand forms allow any aliasing,
// which is what lets two scratch registers suffice.
//
// Operand access: gpr/fpr return the register a value lives in, loading a
// spilled value or materializing a constant into the scratch register the
// caller names; dstGPR/dstFPR give the register to compute a result into
// (s0 / sf1 for a spilled result) and setGPR/setFPR store it when the
// result is spilled. A scratch register handed to gpr is only valid until
// the next gpr call with the same scratch; a spilled operand can always be
// reloaded by calling gpr again.

const (
	s0  = masm.R0
	s1  = masm.R1
	sf0 = masm.F12
	sf1 = masm.F13
)

func scratchGPR(r masm.Reg) bool  { return r == s0 || r == s1 }
func scratchFPR(f masm.FReg) bool { return f == sf0 || f == sf1 }

// allocatableRegs returns the registers the allocator may use: the
// assembler's registers less the emitter's scratch.
func allocatableRegs(a masm.Assembler) (gprs []uint8, fprs []uint8) {
	for _, r := range a.Regs() {
		if !scratchGPR(r) {
			gprs = append(gprs, uint8(r))
		}
	}
	for _, f := range a.FRegs() {
		if !scratchFPR(f) {
			fprs = append(fprs, uint8(f))
		}
	}
	return gprs, fprs
}

type emitter struct {
	a          masm.Assembler
	opts       Options
	bl         Baseline
	b          *builder
	f          *Func
	L          Layout
	C          Conv
	gprs, fprs []uint8 // the allocator's registers (allocatableRegs)
	labels     map[*Block]masm.Label
	exits      []*exitStub
	region     *Region
	guards     int // guards emitted so far (ForceExitAt)
	far        bool
	calls      []callSite
	trapLabel  *masm.Label
}

type exitStub struct {
	label  masm.Label
	writes []writeBack
	consts []writeBack // Value.constWrites
	pc     int
	reason Reason
	entry  bool
	index  int
	callee *bytecode.Function // Exit.Callee
}

func targetArch(t Target) string {
	switch t {
	case AMD64:
		return "amd64"
	case ARM64:
		return "arm64"
	}
	return ""
}

// errExitMode: only ExitCtx is implemented (the exit word in the context
// and a jump through the stub the context names).
var errExitMode = fmt.Errorf("%w: Conv.Exit must be ExitCtx", ErrUnsupported)

func newBackend(opts Options, bl Baseline) (*emitter, error) {
	a, err := arch.New(targetArch(opts.Target))
	if err != nil {
		return nil, ErrNoTarget
	}
	if opts.Conv.Exit != ExitCtx {
		return nil, errExitMode
	}
	e := &emitter{a: a, opts: opts, bl: bl, L: opts.Layout, C: opts.Conv, labels: map[*Block]masm.Label{}}
	e.gprs, e.fprs = allocatableRegs(a)
	return e, nil
}

func (e *emitter) emit(b *builder) (*Region, error) {
	f := b.f
	e.b, e.f = b, f
	if int(f.scratchWords)+1 > int(e.C.ScratchWords) { // one more for the allocation sequences
		return nil, ErrTooLarge
	}
	if err := frameSlotsInRange(f, int(b.fn.NumRegs)); err != nil {
		return nil, err
	}
	e.region = &Region{EntryPC: b.rs.Entry, Stats: b.stats}
	a := e.a
	for _, blk := range f.Blocks {
		e.labels[blk] = a.NewLabel()
	}
	for i, blk := range f.Blocks {
		a.Bind(e.labels[blk])
		var next *Block
		if i+1 < len(f.Blocks) {
			next = f.Blocks[i+1]
		}
		for _, v := range blk.Vals {
			if err := e.value(blk, v, next); err != nil {
				return nil, err
			}
		}
	}
	code, err := a.Finish()
	if errors.Is(err, masm.ErrRange) && !e.far {
		// Far branches everywhere, once more.
		a.Reset()
		a.SetFarBranches(true)
		e.far = true
		e.labels = map[*Block]masm.Label{}
		e.exits = nil
		e.guards = 0
		e.calls = nil
		e.trapLabel = nil
		return e.emit(b)
	}
	if err != nil {
		return nil, err
	}
	e.region.Code = append([]byte(nil), code...)
	for _, s := range e.exits {
		ex := Exit{PC: s.pc, Offset: uint32(a.LabelOffset(s.label)), Reason: s.reason, Entry: s.entry, Live: b.liveRegs(s.pc), Callee: s.callee}
		for _, w := range s.writes {
			ex.Writes = append(ex.Writes, uint8(w.Reg))
		}
		e.region.Exits = append(e.region.Exits, ex)
	}
	for _, c := range e.calls {
		e.region.Calls = append(e.region.Calls, CallSite{PC: c.pc, Return: uint32(a.LabelOffset(c.ret)), Live: c.live})
	}
	e.region.Refs = regionRefs(b.refs)
	e.region.Stats.CodeBytes = len(code)
	e.region.Stats.GuardSites = e.guards
	if e.opts.Dump {
		e.region.IR = f.String()
	}
	b.readIn.each(func(r int) { e.region.Reads = append(e.region.Reads, uint8(r)) })
	b.writtenIn.each(func(r int) { e.region.Writes = append(e.region.Writes, uint8(r)) })
	return e.region, nil
}

// frameSlotsInRange checks that every frame slot the code would touch is
// one of the function's own nregs registers: a boxed value (it is its
// slot) and an exit's write-back. The registers of an inlined callee
// (inlineRegs on) have no slot; checkInlined refuses a callee that would
// need one, so a value here is a compiler bug, and the region, which would
// write outside the frame, is not compiled.
func frameSlotsInRange(f *Func, nregs int) error {
	bad := func(v *Value) bool {
		return v != nil && v.Type == TAny && v.Reg >= nregs && v.Op != OpParam && v.Op != OpLoadSlot && v.Op != OpConstBox
	}
	for _, blk := range f.Blocks {
		for _, v := range blk.Vals {
			if bad(v) {
				return fmt.Errorf("%w: v%d (%s) is the slot of r%d, outside the frame", ErrUnsupported, v.ID, v.Op, v.Reg)
			}
			for _, x := range v.Args {
				if x != nil && x.Type == TAny && x.Reg >= nregs {
					return fmt.Errorf("%w: v%d reads the slot of r%d, outside the frame", ErrUnsupported, v.ID, x.Reg)
				}
			}
			for _, w := range v.Writes {
				if w.Reg >= nregs {
					return fmt.Errorf("%w: v%d writes back r%d, outside the frame", ErrUnsupported, v.ID, w.Reg)
				}
			}
		}
	}
	return nil
}

// retAddr returns the address a function region's end at a Ret or
// RetUndef jumps to directly (BaselineAddrs), false for any other exit.
func (e *emitter) retAddr(v *Value) (uintptr, bool) {
	if v.Reason != ExitEnd || v.Entry || e.b.rs.Loop {
		return 0, false
	}
	if op := bytecode.DecodeOp(e.b.fn.Code[v.PC]); op != bytecode.Ret && op != bytecode.RetUndef {
		return 0, false
	}
	bl, ok := e.bl.(BaselineAddrs)
	if !ok {
		return 0, false
	}
	return bl.NativeAddr(v.PC)
}

// leave transfers to the baseline at pc: the exit word goes to the
// context and the stub the context names is entered (ExitCtx).
func (e *emitter) leave(pc int, entry bool, reason Reason, index int) {
	a := e.a
	w := uint64(uint32(pc)) | uint64(reason)<<ExitReasonShift | uint64(index)<<ExitIndexShift
	if entry {
		w |= ExitFlagEntry
	}
	a.MoveImm(s0, int64(w))
	a.Store(masm.W64, masm.Mem(masm.Ctx, e.C.ExitPC), s0)
	a.JumpMem(masm.Mem(masm.Ctx, e.C.ExitStub))
}

// exitLabel returns the label of a deferred exit stub for v (a guard or
// an exit value).
func (e *emitter) exitLabel(v *Value) masm.Label {
	s := &exitStub{label: e.a.NewLabel(), writes: v.Writes, consts: v.constWrites, pc: v.PC, reason: v.Reason, entry: v.Entry, index: len(e.exits)}
	e.exits = append(e.exits, s)
	e.a.Defer(func() {
		e.a.Bind(s.label)
		e.writeBacks(s.writes, s.consts)
		e.leave(s.pc, s.entry, s.reason, s.index)
	})
	return s.label
}

// slotHolds branches to l unless slot r holds the number whose boxed bits
// are bits (a nil pointer word and those bits).
func (e *emitter) slotHolds(r int, bits uint64, l masm.Label) {
	m := slot(r, 0)
	e.a.BranchCmpMemImm(masm.Ne, masm.W64, m.Offset(e.L.ValuePtr), 0, l)
	e.a.Load(masm.W64, s1, m.Offset(e.L.ValueBits))
	e.a.MoveImm(s0, int64(bits))
	e.a.BranchCmp(masm.Ne, masm.W64, s1, s0, l)
}

// checkConsts traps unless the slot of each write-back dropped for an
// entry constant holds the constant (Options.CheckConsts, after an exit's
// or a call's write-backs): the region never writes those registers, so
// their slots keep what the entry checked; a write-back dropped wrongly
// (say a copy of the constant in another register, which a call then
// reads) traps here.
func (e *emitter) checkConsts(ws []writeBack) {
	for _, w := range ws {
		bits := w.Val.Bits
		if w.Val.Op == OpConstI {
			bits = math.Float64bits(float64(w.Val.Imm))
		}
		e.slotHolds(w.Reg, bits, e.constTrap(0x200+w.Reg))
	}
}

// constTrap returns the label of a trap with code in s0 (Options.
// CheckConsts): a wrong entry constant stops the process, or the engine's
// session with an InternalError, where the region would have computed on
// a wrong value.
func (e *emitter) constTrap(code int) masm.Label {
	l := e.a.NewLabel()
	e.a.Defer(func() {
		e.a.Bind(l)
		e.a.MoveImm(s0, int64(code))
		e.a.Trap()
	})
	return l
}

// guardLabel returns the exit label of a guard and counts it.
func (e *emitter) guardLabel(v *Value) masm.Label {
	e.guards++
	return e.exitLabel(v)
}

// force emits an unconditional jump to l when the guard just emitted is
// the one Options.ForceExitAt names (tests of the exit paths).
func (e *emitter) force(l masm.Label) {
	if e.guards-1 == e.opts.ForceExitAt {
		e.a.Jump(l)
	}
}

// --- operand access ---

func slotOff(r int) int32 { return int32(r) * 16 }

func slot(r int, word int32) masm.Addr { return masm.Mem(masm.Frame, slotOff(r)+word) }

func (e *emitter) scratchAddr(slot int32) masm.Addr {
	return masm.Mem(masm.Ctx, e.C.Scratch+8*slot)
}

// locScratchReg marks a value temporarily held in the emitter's scratch
// register s1 or sf0 during a parallel move.
const locScratchReg locKind = 100

// gpr returns a general register holding v, loading a spilled value or a
// constant into scratch.
func (e *emitter) gpr(v *Value, scratch masm.Reg) masm.Reg {
	a := e.a
	switch v.loc.kind {
	case locGPR:
		return masm.Reg(v.loc.reg)
	case locScratch:
		a.Load(masm.W64, scratch, e.scratchAddr(v.loc.slot))
		return scratch
	case locScratchReg:
		return s1
	}
	if v.Op == OpConstI {
		a.MoveImm(scratch, int64(uint32(v.Imm)))
		return scratch
	}
	panic(fmt.Sprintf("jit/opt: value %v has no general register", v))
}

// fpr returns a floating-point register holding v.
func (e *emitter) fpr(v *Value, scratch masm.FReg) masm.FReg {
	a := e.a
	switch v.loc.kind {
	case locFPR:
		return masm.FReg(v.loc.reg)
	case locScratch:
		a.LoadDouble(scratch, e.scratchAddr(v.loc.slot))
		return scratch
	case locScratchReg:
		return sf0
	}
	if v.Op == OpConstD {
		a.MoveDoubleImm(scratch, math.Float64frombits(v.Bits))
		return scratch
	}
	panic(fmt.Sprintf("jit/opt: value %v has no floating-point register", v))
}

// dstGPR is the register to compute v into: its own, or s0 when it is
// spilled or unused (setGPR then stores it).
func (e *emitter) dstGPR(v *Value) masm.Reg {
	if v.loc.kind == locGPR {
		return masm.Reg(v.loc.reg)
	}
	return s0
}

func (e *emitter) dstFPR(v *Value) masm.FReg {
	if v.loc.kind == locFPR {
		return masm.FReg(v.loc.reg)
	}
	return sf1
}

// guardDst is dstGPR for a guarded operation that writes its result
// before its branch (the fused add, subtract, multiply, negate and
// shift): the result must not land on a value the exit writes back,
// which may be an operand sharing v's register. Then it goes to s0 first.
func (e *emitter) guardDst(v *Value) masm.Reg {
	r := e.dstGPR(v)
	if r == s0 || !v.Guarded {
		return r
	}
	for _, w := range v.Writes {
		if w.Val.loc.kind == locGPR && masm.Reg(w.Val.loc.reg) == r {
			return s0
		}
	}
	return r
}

// setGPR records the computed value in r as v's location.
func (e *emitter) setGPR(v *Value, r masm.Reg) {
	a := e.a
	switch v.loc.kind {
	case locGPR:
		if masm.Reg(v.loc.reg) != r {
			a.Move(masm.W64, masm.Reg(v.loc.reg), r)
		}
	case locScratch:
		a.Store(masm.W64, e.scratchAddr(v.loc.slot), r)
	}
}

func (e *emitter) setFPR(v *Value, x masm.FReg) {
	a := e.a
	switch v.loc.kind {
	case locFPR:
		if masm.FReg(v.loc.reg) != x {
			a.MoveDouble(masm.FReg(v.loc.reg), x)
		}
	case locScratch:
		a.StoreDouble(e.scratchAddr(v.loc.slot), x)
	}
}

// storeTyped stores the typed value in r (general) or x (floating point)
// boxed at m. It uses s0 and sf0 as scratch; m's base must be neither.
func (e *emitter) storeTyped(t Type, m masm.Addr, r masm.Reg, x masm.FReg) {
	a := e.a
	L := &e.L
	switch t {
	case TInt32:
		a.ConvertInt32ToDouble(sf0, r)
		a.StoreImm(masm.W64, m.Offset(L.ValuePtr), 0)
		a.StoreDouble(m.Offset(L.ValueBits), sf0)
	case TDouble:
		a.StoreImm(masm.W64, m.Offset(L.ValuePtr), 0)
		a.StoreDouble(m.Offset(L.ValueBits), x)
	case TBool:
		a.OrImm(masm.W64, s0, r, int64(L.BitsFalse))
		a.StoreImm(masm.W64, m.Offset(L.ValuePtr), 0)
		a.Store(masm.W64, m.Offset(L.ValueBits), s0)
	case TObject:
		a.Store(masm.W64, m.Offset(L.ValuePtr), r)
		a.StoreImm(masm.W64, m.Offset(L.ValueBits), int64(L.TagObject))
	default:
		panic(fmt.Sprintf("jit/opt: a %s value stored as a Value", t))
	}
}

// canon canonicalizes a NaN in x when v's op may have produced one: the
// engine boxes every NaN as NaNBits. Values loaded from boxed numbers or
// converted from integers are exact already.
func (e *emitter) canon(v *Value, x masm.FReg) {
	switch v.Op {
	case OpI2D, OpConstD, OpUnboxD, OpLoadElemD, OpLoadPropD, OpLoadEnvD, OpLoadTA:
		return
	}
	a := e.a
	ok := a.NewLabel()
	a.BranchDouble(masm.FOrdered, x, x, ok)
	a.MoveDoubleImm(x, math.Float64frombits(e.L.NaNBits))
	a.Bind(ok)
}

// writeBacks boxes the listed values into their frame slots.
//
// consts are the write-backs dropped for entry constants in their own
// slots (Value.constWrites): Options.CheckConsts checks them after.
func (e *emitter) writeBacks(ws, consts []writeBack) {
	for _, w := range ws {
		v := w.Val
		m := slot(w.Reg, 0)
		switch v.Type {
		case TDouble:
			x := e.fpr(v, sf1)
			e.canon(v, x)
			e.storeTyped(TDouble, m, 0, x)
		default:
			e.storeTyped(v.Type, m, e.gpr(v, s1), 0)
		}
	}
	if e.opts.CheckConsts {
		e.checkConsts(consts)
	}
}

// --- moves at block edges ---

type move struct {
	src, dst *Value
}

func movesFor(from, to *Block) []move {
	idx := -1
	for i, p := range to.Preds {
		if p == from {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil
	}
	var out []move
	for _, p := range to.Params {
		if idx >= len(p.Args) {
			continue
		}
		s := p.Args[idx]
		if s == p || p.loc.kind == locNone || (p.loc == s.loc && s.loc.kind != locNone) {
			continue
		}
		out = append(out, move{s, p})
	}
	return out
}

// edgeMoves emits the parallel moves of the parameters of to for the edge
// from from.
func (e *emitter) edgeMoves(from, to *Block) {
	moves := movesFor(from, to)
	for len(moves) > 0 {
		progress := false
		for i := 0; i < len(moves); i++ {
			m := moves[i]
			blocked := false
			for j, o := range moves {
				if j != i && o.src.loc == m.dst.loc && o.src.loc.kind != locNone {
					blocked = true
					break
				}
			}
			if blocked {
				continue
			}
			e.moveLoc(m.src, m.dst)
			moves = append(moves[:i], moves[i+1:]...)
			progress = true
			i--
		}
		if !progress {
			// A cycle: save one destination in scratch and let the moves
			// that read its location read the copy. They are matched by
			// location, as the blocking test above matches them: a source
			// is often another value than the destination that shares its
			// register (the loop's next i and the parameter i).
			m := moves[0]
			if m.dst.Type == TDouble {
				e.a.MoveDouble(sf0, e.fpr(m.dst, sf0))
			} else {
				e.a.Move(masm.W64, s1, e.gpr(m.dst, s1))
			}
			saved := m.dst.loc
			e.moveLoc(m.src, m.dst)
			moves = moves[1:]
			for i := range moves {
				if moves[i].src.loc == saved {
					moves[i].src = &Value{Type: moves[i].src.Type, loc: location{kind: locScratchReg}}
				}
			}
		}
	}
}

// moveLoc moves the value of src into dst's location.
func (e *emitter) moveLoc(src, dst *Value) {
	if dst.Type == TDouble {
		e.setFPR(dst, e.fpr(src, sf1))
		return
	}
	e.setGPR(dst, e.gpr(src, s0))
}

// jumpTo emits the edge moves and the jump from blk to to; the jump is
// elided when to is next in layout.
func (e *emitter) jumpTo(blk, to, next *Block) {
	e.edgeMoves(blk, to)
	if to != next {
		e.a.Jump(e.labels[to])
	}
}

// --- helpers ---

// elemAddr forms the address of element idx (16-byte Values) of base in
// s0 and returns it; s1 is used for a spilled base.
func (e *emitter) elemAddr(base, idx *Value) masm.Addr {
	a := e.a
	ir := e.gpr(idx, s0)
	br := e.gpr(base, s1)
	// The index is zero-extended (non-negative after its bounds check).
	a.ShlImm(masm.W64, s0, ir, 4)
	a.Add(masm.W64, s0, s0, br)
	return masm.Mem(s0, 0)
}

// guardScalarAt exits unless the Value at m has a nil pointer word.
func (e *emitter) guardScalarAt(v *Value, m masm.Addr) {
	l := e.guardLabel(v)
	e.a.BranchCmpMemImm(masm.Ne, masm.W64, m.Offset(e.L.ValuePtr), 0, l)
	e.force(l)
}

// guardNumberBits exits unless the bits word in r is a number: its top
// 16 bits are not the reserved prefix. Clobbers r.
func (e *emitter) guardNumberBits(v *Value, r masm.Reg) {
	l := e.guardLabel(v)
	e.a.ShrImm(masm.W64, r, r, 48)
	e.a.BranchCmpImm(masm.Eq, masm.W32, r, int64(e.L.BitsUndefined>>48), l)
	e.force(l)
}

// exactI32 converts the double in x to an int32 in r, exiting to v unless
// it is exact and not -0.
func (e *emitter) exactI32(v *Value, r masm.Reg, x masm.FReg) {
	l := e.guardLabel(v)
	e.a.BranchConvertDoubleToInt32(r, x, l, true)
	e.force(l)
}

// icond maps an IR condition to masm's (unsigned when uns).
func icond(c Cond, uns bool) masm.Cond {
	if uns {
		return [...]masm.Cond{masm.Eq, masm.Ne, masm.Below, masm.BelowEq, masm.Above, masm.AboveEq}[c]
	}
	return [...]masm.Cond{masm.Eq, masm.Ne, masm.Lt, masm.Le, masm.Gt, masm.Ge}[c]
}

// fcond maps a double condition with JavaScript's NaN behaviour: every
// ordered comparison is false on NaN; != is true.
func fcond(c Cond) masm.FCond {
	return [...]masm.FCond{masm.FEq, masm.FNeOrUnordered, masm.FLt, masm.FLe, masm.FGt, masm.FGe}[c]
}

// icEntry leaves the address of the inline-cache entry v.Imm in s1
// (clobbers s0): of the running frame's function, or with base (an
// OpICBase) of an inlined callee's.
func (e *emitter) icEntry(v *Value, base *Value) {
	a := e.a
	if base != nil {
		if r := e.gpr(base, s1); r != s1 {
			a.Move(masm.W64, s1, r)
		}
	} else {
		a.Load(masm.W64, s1, masm.Mem(masm.Ctx, e.C.ICTable))
		a.Load(masm.W64, s0, masm.Mem(masm.Ctx, e.C.ICBase))
		a.Add(masm.W64, s1, s1, s0)
	}
	if d := v.Imm * e.L.ICSize; d != 0 {
		a.AddImm(masm.W64, s1, s1, int64(d))
	}
}

// polyProbe reports whether IC guards probe the site's polyIC on a shape
// miss (Conv.Poly): the realm word, a power-of-two entry size and a slot
// size an index register can scale by.
func (e *emitter) polyProbe() bool {
	P := &e.C.Poly
	if !P.Supported || e.C.Realm < 0 || P.Ways <= 0 || e.L.ICSize <= 0 || e.L.ICSize&(e.L.ICSize-1) != 0 {
		return false
	}
	switch P.SlotSize {
	case 1, 2, 4, 8:
		return true
	}
	return false
}

// polyIC emits the out-of-line probe of an IC guard's site's polyIC
// (Conv.Poly), entered at miss when the site's entry (in s1) holds another
// shape than the receiver's (in tmp). An entry of the polyIC with the
// receiver's shape and the context's epoch continues at found, in s1, as
// the site's entry would; anything else (no lazy state or polyTable, the
// site not in its first slot, no such entry, an entry of another epoch)
// goes to the guard's exit l. It uses s0, s1, sf0, sf1 and the temporary
// scratch word; with reload, the object lived in s0 and is loaded again.
func (e *emitter) polyIC(obj *Value, tmp masm.Reg, reload bool, miss, found, l masm.Label) {
	a, L, P := e.a, &e.L, &e.C.Poly
	W64, W32 := masm.W64, masm.W32
	shift := uint8(0)
	for 1<<shift < L.ICSize {
		shift++
	}
	a.Bind(miss)
	a.MoveBitsToDouble(sf1, tmp) // the receiver's shape
	a.Load(W64, s0, masm.Mem(masm.Ctx, e.C.ICTable))
	a.Sub(W64, s1, s1, s0)
	a.ShrImm(W64, s1, s1, shift)
	a.AddImm(W64, s1, s1, 1) // the site: 1 + the entry's index
	a.MoveBitsToDouble(sf0, s1)
	a.Load(W64, s0, masm.Mem(masm.Ctx, e.C.Realm))
	a.Load(W64, s0, masm.Mem(s0, P.RealmLazy))
	a.BranchCmpImm(masm.Eq, W64, s0, 0, l)
	a.Load(W64, s0, masm.Mem(s0, P.LazyPoly))
	a.BranchCmpImm(masm.Eq, W64, s0, 0, l)
	a.Store(W64, e.tempWord(), s0) // the polyTable
	a.Load(W64, s0, masm.Mem(s0, P.TableSlots+8))
	a.SubImm(W64, s0, s0, 1)
	a.And(W64, s0, s0, s1) // the first slot of the site
	a.Load(W64, s1, e.tempWord())
	a.Load(W64, s1, masm.Mem(s1, P.TableSlots))
	a.Lea(s1, masm.MemIdx(s1, s0, uint8(P.SlotSize), 0))
	a.MoveDoubleToBits(s0, sf0)
	a.BranchCmpMem(masm.Ne, W32, masm.Mem(s1, P.SlotSite), s0, l)
	a.Load(W32, s0, masm.Mem(s1, P.SlotWay))
	a.MoveImm(s1, int64(P.ICSize))
	a.Mul(W64, s0, s0, s1)
	a.Load(W64, s1, e.tempWord())
	a.Load(W64, s1, masm.Mem(s1, P.TableWays))
	a.Add(W64, s1, s1, s0) // the polyIC
	a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(s1, P.Mega), 0, l)
	a.MoveDoubleToBits(s0, sf1)
	for i := int32(0); i < P.Ways; i++ {
		next := a.NewLabel()
		d := P.W + i*L.ICSize
		a.BranchCmpMem(masm.Ne, W64, masm.Mem(s1, d+L.ICShape), s0, next)
		a.Load(W32, s0, masm.Mem(masm.Ctx, e.C.Epoch))
		a.BranchCmpMem(masm.Ne, W32, masm.Mem(s1, d+L.ICEpoch), s0, l)
		a.Load(W32, s0, masm.Mem(s1, P.Hits))
		a.AddImm(W32, s0, s0, 1)
		a.Store(W32, masm.Mem(s1, P.Hits), s0)
		if d != 0 {
			a.AddImm(W64, s1, s1, int64(d))
		}
		if reload {
			if r := e.gpr(obj, s0); r != s0 {
				a.Move(W64, s0, r)
			}
		}
		a.Jump(found)
		a.Bind(next)
	}
	a.Jump(l)
}

// icBaseArg returns the OpICBase operand of an inline-cache access of an
// inlined callee (the second operand of OpICGuard, the last of an OpNewLit
// with Cond 1), or nil.
func icBaseArg(v *Value) *Value {
	switch {
	case v.Op == OpICGuard && len(v.Args) > 1:
		return v.Args[1]
	case v.Op == OpNewLit && v.Cond == 1:
		return v.Args[len(v.Args)-1]
	}
	return nil
}

// fusedBranch reports whether the compare v is consumed only by the
// branch that ends its block, which then emits the compare itself.
func fusedBranch(blk *Block, v *Value) bool {
	if v.uses != 1 || len(blk.Vals) < 2 {
		return false
	}
	term := blk.Vals[len(blk.Vals)-1]
	return term.Op == OpBranch && term.Args[0] == v && blk.Vals[len(blk.Vals)-2] == v
}

// barrierGuard exits while the write barrier is on (clobbers s1).
func (e *emitter) barrierGuard(v *Value) {
	l := e.guardLabel(v)
	e.a.Load(masm.W64, s1, masm.Mem(masm.Ctx, e.C.WBFlag))
	e.a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(s1, 0), 0, l)
	e.force(l)
}

// holeGuard exits when the scalar Value at m is the hole.
func (e *emitter) holeGuard(v *Value, m masm.Addr) {
	l := e.guardLabel(v)
	e.a.BranchCmpMemImm(masm.Eq, masm.W64, m.Offset(e.L.ValueBits), int64(e.L.BitsHole), l)
	e.force(l)
}

// storeValueAt stores val (a typed value, or a TAny slot) into the Value
// at m, with the hole check on the old value (elements only) and the
// write-barrier test when a pointer word is involved. m may use s0 as
// its base and must not use s1 (clobbered).
func (e *emitter) storeValueAt(v *Value, m masm.Addr, val *Value) {
	a := e.a
	L := &e.L
	elem := v.Op == OpStoreElemI || v.Op == OpStoreElemD || v.Op == OpStoreElemBox
	if elem && v.Bits == storeKnownScalar {
		// The old element is a number (cse): no pointer to shade, no
		// hole; the new one is a number.
		e.storeNumberAt(m, val, false)
		return
	}
	store := a.NewLabel()
	ptrPath := a.NewLabel()
	// The old pointer word: a pointer makes the store need the barrier
	// (the deletion barrier) and rules out a hole; a nil word may be a
	// hole (elements only), and then the barrier matters only when the
	// new value is a pointer.
	a.BranchCmpMemImm(masm.Ne, masm.W64, m.Offset(L.ValuePtr), 0, ptrPath)
	if elem {
		e.holeGuard(v, m)
	}
	switch val.Type {
	case TAny:
		a.BranchCmpMemImm(masm.Eq, masm.W64, slot(val.Reg, L.ValuePtr), 0, store)
	case TObject:
		// A pointer store: on to the barrier test.
	default:
		a.Jump(store)
	}
	a.Bind(ptrPath)
	e.barrierGuard(v)
	a.Bind(store)
	switch val.Type {
	case TInt32, TDouble:
		e.storeNumberAt(m, val, true)
	case TBool:
		a.OrImm(masm.W64, s1, e.gpr(val, s1), int64(L.BitsFalse))
		a.StoreImm(masm.W64, m.Offset(L.ValuePtr), 0)
		a.Store(masm.W64, m.Offset(L.ValueBits), s1)
	case TObject:
		a.Store(masm.W64, m.Offset(L.ValuePtr), e.gpr(val, s1))
		a.StoreImm(masm.W64, m.Offset(L.ValueBits), int64(L.TagObject))
	case TAny:
		a.Copy16(m, slot(val.Reg, 0))
	default:
		panic(fmt.Sprintf("jit/opt: a %s value stored as a Value", val.Type))
	}
}

// storeNumberAt stores the number val (int32 or double) boxed at m; the
// pointer word is cleared with clearPtr, else it is nil already (the old
// Value is a number). m must not use s1.
func (e *emitter) storeNumberAt(m masm.Addr, val *Value, clearPtr bool) {
	a := e.a
	L := &e.L
	x := sf0
	if val.Type == TInt32 {
		a.ConvertInt32ToDouble(sf0, e.gpr(val, s1))
	} else {
		x = e.fpr(val, sf0)
		e.canon(val, x)
	}
	if clearPtr {
		a.StoreImm(masm.W64, m.Offset(L.ValuePtr), 0)
	}
	a.StoreDouble(m.Offset(L.ValueBits), x)
}

// taShift is log2 of the element size of a typed array kind.
func taShift(elem uint8) uint8 {
	return [...]uint8{0, 0, 0, 1, 1, 2, 2, 1, 2, 3, 3, 3}[elem]
}

// taAddr returns the address of element idx of the typed array base:
// base in s1 and the index in s0 when they are not in registers.
func (e *emitter) taAddr(base, idx *Value, elem uint8) masm.Addr {
	br := e.gpr(base, s1)
	ir := e.gpr(idx, s0)
	return masm.MemIdx(br, ir, 1<<taShift(elem), 0)
}

// loadBoxedNumber loads the number in the Value at m: as an exact int32
// into a general register (TInt32) or as a double. The pointer word must
// be nil and, for a double, the bits a number. m must not use s1.
func (e *emitter) loadBoxedNumber(v *Value, m masm.Addr) {
	a := e.a
	L := &e.L
	e.guardScalarAt(v, m)
	if v.Type == TInt32 && v.trunc {
		// Every use applies ToInt32 and no exit writes the value back
		// (truncateLoads): any number will do. A scalar that is not a
		// number (true, null, the hole) is a NaN as a double, which
		// amd64's truncation rejects; elsewhere the bits are tested.
		if e.opts.Target != AMD64 {
			a.Load(masm.W64, s1, m.Offset(L.ValueBits))
			e.guardNumberBits(v, s1)
		}
		a.LoadDouble(sf1, m.Offset(L.ValueBits))
		r := e.dstGPR(v)
		l := e.guardLabel(v)
		a.BranchTruncateDoubleToInt32(r, sf1, l)
		e.force(l)
		e.setGPR(v, r)
		return
	}
	if v.Type == TInt32 {
		a.LoadDouble(sf1, m.Offset(L.ValueBits))
		r := e.dstGPR(v)
		e.exactI32(v, r, sf1)
		e.setGPR(v, r)
		return
	}
	a.Load(masm.W64, s1, m.Offset(L.ValueBits))
	e.guardNumberBits(v, s1)
	x := e.dstFPR(v)
	a.LoadDouble(x, m.Offset(L.ValueBits))
	e.setFPR(v, x)
}

// loadBoxedObject loads the object pointer of the Value at m under the
// guard that it is an object: the tag in the bits word and a pointer word
// that is not nil (a number whose bits equal the tag, 1e-323 for the
// object tag 2, has a nil pointer word).
func (e *emitter) loadBoxedObject(v *Value, m masm.Addr) {
	a := e.a
	l := e.guardLabel(v)
	a.BranchCmpMemImm(masm.Ne, masm.W64, m.Offset(e.L.ValueBits), int64(e.L.TagObject), l)
	r := e.dstGPR(v)
	a.Load(masm.W64, r, m.Offset(e.L.ValuePtr))
	a.BranchCmpImm(masm.Eq, masm.W64, r, 0, l)
	e.force(l)
	e.setGPR(v, r)
}

// --- values ---

func (e *emitter) value(blk *Block, v *Value, next *Block) error {
	a := e.a
	L := &e.L
	W32, W64 := masm.W32, masm.W64
	switch v.Op {
	case OpParam, OpLoadSlot, OpConstBox:
		// Params are placed by the edge moves; a slot load is the slot.
	case OpConstI:
		if v.loc.kind != locNone {
			r := e.dstGPR(v)
			a.MoveImm(r, int64(uint32(v.Imm)))
			e.setGPR(v, r)
		}
	case OpConstD:
		if v.loc.kind != locNone {
			x := e.dstFPR(v)
			a.MoveDoubleImm(x, math.Float64frombits(v.Bits))
			e.setFPR(v, x)
		}
	case OpStoreBox:
		a.StoreImm(W64, slot(v.Reg, L.ValuePtr), 0)
		a.StoreImm(W64, slot(v.Reg, L.ValueBits), int64(v.Bits))
	case OpCopySlot:
		if src := v.Args[0]; src.Reg != v.Reg {
			a.Copy16(slot(v.Reg, 0), slot(src.Reg, 0))
		}

	// --- unboxing from a slot ---
	case OpUnboxI, OpUnboxD:
		e.loadBoxedNumber(v, slot(v.Args[0].Reg, 0))
	case OpUnboxObj:
		e.loadBoxedObject(v, slot(v.Args[0].Reg, 0))
	case OpUnboxBool:
		m := slot(v.Args[0].Reg, 0)
		e.guardScalarAt(v, m)
		r := e.dstGPR(v)
		a.Load(W64, r, m.Offset(L.ValueBits))
		a.SubImm(W64, r, r, int64(L.BitsFalse))
		l := e.guardLabel(v)
		a.BranchCmpImm(masm.Above, W64, r, 1, l)
		e.force(l)
		e.setGPR(v, r)

	// --- boxing into a slot ---
	case OpBoxI:
		e.storeTyped(TInt32, slot(v.Reg, 0), e.gpr(v.Args[0], s1), 0)
	case OpBoxD:
		x := e.fpr(v.Args[0], sf1)
		e.canon(v.Args[0], x)
		e.storeTyped(TDouble, slot(v.Reg, 0), 0, x)
	case OpBoxObj:
		e.storeTyped(TObject, slot(v.Reg, 0), e.gpr(v.Args[0], s1), 0)
	case OpBoxBool:
		e.storeTyped(TBool, slot(v.Reg, 0), e.gpr(v.Args[0], s1), 0)

	// --- conversions ---
	case OpI2D:
		x := e.dstFPR(v)
		a.ConvertInt32ToDouble(x, e.gpr(v.Args[0], s0))
		e.setFPR(v, x)
	case OpD2IX:
		x := e.fpr(v.Args[0], sf1)
		r := e.dstGPR(v)
		e.exactI32(v, r, x)
		e.setGPR(v, r)
	case OpD2I:
		x := e.fpr(v.Args[0], sf1)
		r := e.dstGPR(v)
		l := e.guardLabel(v)
		a.BranchTruncateDoubleToInt32(r, x, l)
		e.force(l)
		e.setGPR(v, r)

	// --- int32 arithmetic ---
	case OpAddI, OpSubI:
		x, y := v.Args[0], v.Args[1]
		r := e.guardDst(v)
		xr := e.gpr(x, s0)
		imm := y.Op == OpConstI && y.loc.kind == locNone
		var yr masm.Reg
		if !imm {
			yr = e.gpr(y, s1)
		}
		if v.Guarded {
			l := e.guardLabel(v)
			switch {
			case imm && v.Op == OpAddI:
				a.BranchAddImm(W32, masm.Overflow, r, xr, int64(y.Imm), l)
			case imm:
				a.BranchSubImm(W32, masm.Overflow, r, xr, int64(y.Imm), l)
			case v.Op == OpAddI:
				a.BranchAdd(W32, masm.Overflow, r, xr, yr, l)
			default:
				a.BranchSub(W32, masm.Overflow, r, xr, yr, l)
			}
			e.force(l)
		} else {
			switch {
			case imm && v.Op == OpAddI:
				a.AddImm(W32, r, xr, int64(y.Imm))
			case imm:
				a.SubImm(W32, r, xr, int64(y.Imm))
			case v.Op == OpAddI:
				a.Add(W32, r, xr, yr)
			default:
				a.Sub(W32, r, xr, yr)
			}
		}
		e.setGPR(v, r)
	case OpMulI:
		x, y := v.Args[0], v.Args[1]
		r := e.guardDst(v)
		xr := e.gpr(x, s0)
		yr := e.gpr(y, s1)
		if !v.Guarded {
			a.Mul(W32, r, xr, yr)
			e.setGPR(v, r)
			break
		}
		l := e.guardLabel(v)
		if r != xr && r != yr {
			// A zero product is -0 when an operand is negative: the
			// operands survive the multiply, so the test of the product
			// for zero is the only one in line.
			zero, ok := a.NewLabel(), a.NewLabel()
			a.BranchMul(W32, masm.Overflow, r, xr, yr, l)
			a.BranchCmpImm(masm.Eq, W32, r, 0, zero)
			a.Bind(ok)
			e.force(l)
			tmp := s0
			if r == s0 {
				tmp = s1 // nothing reads y after the multiply
			}
			a.Defer(func() {
				a.Bind(zero)
				a.Or(W32, tmp, xr, yr)
				a.BranchTestImm(masm.Signed, W32, tmp, 1<<31, l)
				a.Jump(ok)
			})
			e.setGPR(v, r)
			break
		}
		// The product overwrites an operand: a negative operand takes the
		// out-of-line test of the other being zero before the multiply.
		neg, ok := a.NewLabel(), a.NewLabel()
		a.BranchTestImm(masm.Signed, W32, xr, 1<<31, neg)
		a.BranchTestImm(masm.Signed, W32, yr, 1<<31, neg)
		a.Bind(ok)
		a.BranchMul(W32, masm.Overflow, r, xr, yr, l)
		e.force(l)
		a.Defer(func() {
			a.Bind(neg)
			a.BranchCmpImm(masm.Eq, W32, xr, 0, l)
			a.BranchCmpImm(masm.Eq, W32, yr, 0, l)
			a.Jump(ok)
		})
		e.setGPR(v, r)
	case OpModI:
		x, y := v.Args[0], v.Args[1]
		xr := e.gpr(x, s0)
		yr := e.gpr(y, s1)
		l := e.guardLabel(v)
		// A negative dividend or a non-positive divisor: the result may
		// be -0, NaN or a sign the int32 cannot carry.
		a.BranchTestImm(masm.NonZero, W32, xr, 1<<31, l)
		a.BranchCmpImm(masm.Le, W32, yr, 0, l)
		e.force(l)
		// BranchDivMod reads its operands before it clobbers R0 and R1
		// (s0, s1); the remainder may go to s0 itself.
		r := e.dstGPR(v)
		a.BranchDivMod(W32, masm.NoReg, r, xr, yr, l)
		e.setGPR(v, r)
	case OpNegI:
		r := e.guardDst(v)
		xr := e.gpr(v.Args[0], s0)
		if v.Guarded {
			l := e.guardLabel(v)
			a.BranchNeg(W32, masm.Overflow, r, xr, l)
			a.BranchCmpImm(masm.Eq, W32, r, 0, l) // -0
			e.force(l)
		} else {
			a.Neg(W32, r, xr)
		}
		e.setGPR(v, r)
	case OpAnd, OpOr, OpXor:
		x, y := v.Args[0], v.Args[1]
		r := e.dstGPR(v)
		xr := e.gpr(x, s0)
		if y.Op == OpConstI && y.loc.kind == locNone {
			switch v.Op {
			case OpAnd:
				a.AndImm(W32, r, xr, int64(y.Imm))
			case OpOr:
				a.OrImm(W32, r, xr, int64(y.Imm))
			default:
				a.XorImm(W32, r, xr, int64(y.Imm))
			}
		} else {
			yr := e.gpr(y, s1)
			switch v.Op {
			case OpAnd:
				a.And(W32, r, xr, yr)
			case OpOr:
				a.Or(W32, r, xr, yr)
			default:
				a.Xor(W32, r, xr, yr)
			}
		}
		e.setGPR(v, r)
	case OpNot:
		r := e.dstGPR(v)
		a.Not(W32, r, e.gpr(v.Args[0], s0))
		e.setGPR(v, r)
	case OpShl, OpShr, OpUShr:
		x, y := v.Args[0], v.Args[1]
		r := e.guardDst(v)
		xr := e.gpr(x, s0)
		if y.Op == OpConstI && y.loc.kind == locNone {
			n := uint8(y.Imm) & 31
			switch v.Op {
			case OpShl:
				a.ShlImm(W32, r, xr, n)
			case OpShr:
				a.SarImm(W32, r, xr, n)
			default:
				a.ShrImm(W32, r, xr, n)
			}
		} else {
			yr := e.gpr(y, s1)
			switch v.Op {
			case OpShl:
				a.Shl(W32, r, xr, yr)
			case OpShr:
				a.Sar(W32, r, xr, yr)
			default:
				a.Shr(W32, r, xr, yr)
			}
		}
		if v.Op == OpUShr && v.Type == TDouble {
			x := e.dstFPR(v)
			a.ConvertUint32ToDouble(x, r)
			e.setFPR(v, x)
			break
		}
		if v.Op == OpUShr && v.Guarded {
			l := e.guardLabel(v)
			a.BranchTestImm(masm.NonZero, W32, r, 1<<31, l)
			e.force(l)
		}
		e.setGPR(v, r)

	// --- double arithmetic ---
	case OpAddD, OpSubD, OpMulD, OpDivD:
		x := e.fpr(v.Args[0], sf0)
		y := e.fpr(v.Args[1], sf1)
		d := e.dstFPR(v)
		switch v.Op {
		case OpAddD:
			a.AddDouble(d, x, y)
		case OpSubD:
			a.SubDouble(d, x, y)
		case OpMulD:
			a.MulDouble(d, x, y)
		default:
			a.DivDouble(d, x, y)
		}
		e.setFPR(v, d)
	case OpNegD:
		d := e.dstFPR(v)
		a.NegDouble(d, e.fpr(v.Args[0], sf0))
		e.setFPR(v, d)

	// --- comparisons ---
	case OpCmpI:
		x, y := v.Args[0], v.Args[1]
		if v.Guarded {
			// A guarded compare exits unless it holds (a bounds check:
			// uint(idx) < len).
			l := e.guardLabel(v)
			xr := e.gpr(x, s0)
			c := icond(v.Cond, v.Imm == 1).Invert()
			switch {
			case y.Op == OpConstI && y.loc.kind == locNone:
				a.BranchCmpImm(c, W32, xr, int64(y.Imm), l)
			case y.loc.kind == locScratch:
				a.BranchCmpMem(c.Swap(), W32, e.scratchAddr(y.loc.slot), xr, l)
			default:
				a.BranchCmp(c, W32, xr, e.gpr(y, s1), l)
			}
			e.force(l)
			break
		}
		if v.uses == 0 || fusedBranch(blk, v) {
			break
		}
		xr := e.gpr(x, s0)
		r := e.dstGPR(v)
		if y.Op == OpConstI && y.loc.kind == locNone {
			a.SetImm(icond(v.Cond, v.Imm == 1), W32, r, xr, int64(y.Imm))
		} else {
			a.Set(icond(v.Cond, v.Imm == 1), W32, r, xr, e.gpr(y, s1))
		}
		e.setGPR(v, r)
	case OpCmpObj:
		if v.uses == 0 || fusedBranch(blk, v) {
			break
		}
		xr := e.gpr(v.Args[0], s0)
		yr := e.gpr(v.Args[1], s1)
		r := e.dstGPR(v)
		a.Set(icond(v.Cond, false), W64, r, xr, yr)
		e.setGPR(v, r)
	case OpCmpD:
		if v.uses == 0 || fusedBranch(blk, v) {
			break
		}
		r := e.dstGPR(v)
		a.SetDouble(fcond(v.Cond), r, e.fpr(v.Args[0], sf0), e.fpr(v.Args[1], sf1))
		e.setGPR(v, r)
	case OpCmpBoxK:
		m := slot(v.Args[0].Reg, 0)
		r := e.dstGPR(v)
		done := a.NewLabel()
		a.MoveImm(r, 0)
		a.BranchCmpMemImm(masm.Ne, W64, m.Offset(L.ValuePtr), 0, done)
		a.Load(W64, s1, m.Offset(L.ValueBits))
		a.SetImm(masm.Eq, W64, r, s1, int64(v.Bits))
		a.Bind(done)
		if v.Cond == CondNe {
			a.XorImm(W32, r, r, 1)
		}
		e.setGPR(v, r)
	case OpGuardSlotK:
		var l masm.Label
		if e.opts.CheckConsts {
			e.guards++
			l = e.constTrap(0x100 + v.Reg)
		} else {
			l = e.guardLabel(v)
		}
		e.slotHolds(v.Reg, v.Bits, l)
		e.force(l)
	case OpIsNullish, OpIsUndef:
		m := slot(v.Args[0].Reg, 0)
		r := e.dstGPR(v)
		done := a.NewLabel()
		a.MoveImm(r, 0)
		a.BranchCmpMemImm(masm.Ne, W64, m.Offset(L.ValuePtr), 0, done)
		a.Load(W64, s1, m.Offset(L.ValueBits))
		a.SubImm(W64, s1, s1, int64(L.BitsUndefined))
		if v.Op == OpIsUndef {
			a.SetImm(masm.Eq, W64, r, s1, 0)
		} else {
			a.SetImm(masm.BelowEq, W64, r, s1, 1)
		}
		a.Bind(done)
		e.setGPR(v, r)
	case OpNotB:
		r := e.dstGPR(v)
		a.XorImm(W32, r, e.gpr(v.Args[0], s0), 1)
		e.setGPR(v, r)

	// --- arrays ---
	case OpElemBase:
		o := e.gpr(v.Args[0], s0)
		l := e.guardLabel(v)
		a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(o, L.ObjClass), int64(L.ClassArray), l)
		a.BranchTestMemImm(masm.NonZero, masm.W8, masm.Mem(o, L.ObjFlags), int64(L.FlagFrozen|L.FlagShared|L.FlagHasLazy), l)
		// The elements must be the inline store (every array's are).
		a.BranchTestMemImm(masm.Zero, masm.W8, masm.Mem(o, L.ObjBits), int64(L.BitInlineElems), l)
		e.force(l)
		r := e.dstGPR(v)
		a.Load(W64, r, masm.Mem(o, L.ElemPtr))
		e.setGPR(v, r)
	case OpElemLen:
		o := e.gpr(v.Args[0], s0)
		r := e.dstGPR(v)
		a.Load(W32, r, masm.Mem(o, L.ElemN))
		e.setGPR(v, r)
	case OpArrayLen:
		o := e.gpr(v.Args[0], s0)
		if v.Guarded {
			l := e.guardLabel(v)
			a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(o, L.ObjClass), int64(L.ClassArray), l)
			e.force(l)
		}
		r := e.dstGPR(v)
		a.Load(W32, r, masm.Mem(o, L.ObjAux))
		e.setGPR(v, r)
	case OpLoadElemI, OpLoadElemD:
		e.loadBoxedNumber(v, e.elemAddr(v.Args[0], v.Args[1]))
	case OpLoadElemObj:
		e.loadBoxedObject(v, e.elemAddr(v.Args[0], v.Args[1]))
	case OpLoadElemBox:
		m := e.elemAddr(v.Args[0], v.Args[1])
		notScalar := a.NewLabel()
		a.BranchCmpMemImm(masm.Ne, W64, m.Offset(L.ValuePtr), 0, notScalar)
		e.holeGuard(v, m)
		a.Bind(notScalar)
		a.Copy16(slot(v.Reg, 0), m)
	case OpStoreElemI, OpStoreElemD, OpStoreElemBox:
		e.storeValueAt(v, e.elemAddr(v.Args[0], v.Args[1]), v.Args[2])
	case OpTABase:
		// The typed array's element base, under the guards that it is one
		// of the expected kind over an attached buffer, with a fixed
		// length within the buffer: 0 <= length and offset <= len(data)
		// - length. A length-tracking view (length < 0) exits: its length
		// follows the buffer's.
		obj := v.Args[0]
		o := e.gpr(obj, s0)
		l := e.guardLabel(v)
		a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(o, L.ObjClass), int64(L.ClassTypedArray), l)
		a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(o, L.TAKind), int64(uint8(v.Imm)), l)
		a.Load(W64, s1, masm.Mem(o, L.TAViewData)) // *arrayBuffer
		a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(s1, L.ABDetached), 0, l)
		a.Load(W64, s1, masm.Mem(s1, L.ABDataLen))
		a.Load(W64, s0, masm.Mem(o, L.TAViewLength)) // o survives unless it was s0
		a.BranchCmpImm(masm.Lt, W64, s0, 0, l)
		a.Sub(W64, s1, s1, s0) // len(data) - length
		o = e.gpr(obj, s0)     // reloaded when spilled
		a.Load(W64, s0, masm.Mem(o, L.TAViewOffset))
		a.BranchCmp(masm.Gt, W64, s0, s1, l)
		e.force(l)
		o = e.gpr(obj, s1)
		a.Load(W64, s1, masm.Mem(o, L.TAViewData))
		a.Load(W64, s1, masm.Mem(s1, L.ABDataPtr))
		r := e.dstGPR(v)
		a.Add(W64, r, s0, s1)
		e.setGPR(v, r)
	case OpTALen:
		o := e.gpr(v.Args[0], s0)
		r := e.dstGPR(v)
		a.Load(W64, r, masm.Mem(o, L.TAViewLength))
		if sh := taShift(uint8(v.Imm)); sh > 0 {
			a.SarImm(W64, r, r, sh)
		}
		e.setGPR(v, r)
	case OpLoadTA:
		m := e.taAddr(v.Args[0], v.Args[1], uint8(v.Imm))
		switch uint8(v.Imm) {
		case ElemInt8, ElemInt16:
			r := e.dstGPR(v)
			sz := masm.W8
			if uint8(v.Imm) == ElemInt16 {
				sz = masm.W16
			}
			a.LoadSigned(sz, r, m)
			a.Move(W32, r, r) // zero-extend the int32
			e.setGPR(v, r)
		case ElemUint8, ElemUint8Clamped, ElemUint16, ElemInt32:
			r := e.dstGPR(v)
			sz := masm.W8
			switch uint8(v.Imm) {
			case ElemUint16:
				sz = masm.W16
			case ElemInt32:
				sz = W32
			}
			a.Load(sz, r, m)
			e.setGPR(v, r)
		case ElemUint32:
			x := e.dstFPR(v)
			a.Load(W32, s0, m)
			a.ConvertUint32ToDouble(x, s0)
			e.setFPR(v, x)
		case ElemFloat64:
			x := e.dstFPR(v)
			a.LoadDouble(x, m)
			e.setFPR(v, x)
		default:
			return ErrUnsupported // Float32 needs a conversion masm lacks
		}
	case OpStoreTA:
		a.Lea(s0, e.taAddr(v.Args[0], v.Args[1], uint8(v.Imm)))
		m := masm.Mem(s0, 0)
		val := v.Args[2]
		switch uint8(v.Imm) {
		case ElemInt8, ElemUint8:
			a.Store(masm.W8, m, e.gpr(val, s1))
		case ElemInt16, ElemUint16:
			a.Store(masm.W16, m, e.gpr(val, s1))
		case ElemInt32, ElemUint32:
			a.Store(W32, m, e.gpr(val, s1))
		case ElemFloat64:
			a.StoreDouble(m, e.fpr(val, sf0))
		default:
			return ErrUnsupported
		}

	// --- properties ---
	case OpICGuard:
		// r = the address of the property's slot in its holder: the
		// receiver's shape and the cache's epoch match the entry, and
		// the holder is `depth` prototypes up (at most 2; a store's
		// holder is the receiver). s1 holds the entry, then the loc.
		obj := v.Args[0]
		e.icEntry(v, icBaseArg(v))
		o := e.gpr(obj, s0)
		r := e.dstGPR(v)
		tmp := s0
		if o == s0 && r != s0 && r != o {
			tmp = r
		}
		l := e.guardLabel(v)
		miss := l
		var found masm.Label
		if e.polyProbe() {
			miss, found = a.NewLabel(), a.NewLabel()
			e.region.Stats.PolyGuards++
			reload := o == s0 && tmp != s0 // s0 holds the object past the guard
			a.Defer(func() { e.polyIC(obj, tmp, reload, miss, found, l) })
		}
		a.Load(W64, tmp, masm.Mem(o, L.ObjShape))
		a.BranchCmpMem(masm.Ne, W64, masm.Mem(s1, L.ICShape), tmp, miss)
		a.Load(W32, tmp, masm.Mem(s1, L.ICEpoch))
		a.BranchCmpMem(masm.Ne, W32, masm.Mem(masm.Ctx, e.C.Epoch), tmp, l)
		if found != 0 {
			a.Bind(found)
		}
		a.Load(W32, s1, masm.Mem(s1, L.ICLoc)) // loc: slot | depth << ICDepthShift
		if tmp == s0 && o == s0 {
			o = e.gpr(obj, s0) // reloaded: spilled, and s0 was the temp
		}
		if r != o {
			a.Move(W64, r, o)
		}
		depth := int64(1) << L.ICDepthShift
		if v.Bits == 1 {
			a.BranchCmpImm(masm.AboveEq, W32, s1, depth, l)
		} else {
			done := a.NewLabel()
			a.BranchCmpImm(masm.Below, W32, s1, depth, done)
			a.Load(W64, r, masm.Mem(r, L.ObjShape))
			a.Load(W64, r, masm.Mem(r, L.ShapeProto))
			a.BranchCmpImm(masm.Below, W32, s1, 2*depth, done)
			a.Load(W64, r, masm.Mem(r, L.ObjShape))
			a.Load(W64, r, masm.Mem(r, L.ShapeProto))
			a.BranchCmpImm(masm.AboveEq, W32, s1, 3*depth, l)
			a.Bind(done)
		}
		e.force(l)
		a.Load(W64, r, masm.Mem(r, L.ObjSlotsPtr))
		a.AndImm(W32, s1, s1, int64(L.ICSlotMask))
		a.ShlImm(W64, s1, s1, 4)
		a.Add(W64, r, r, s1)
		e.setGPR(v, r)
	case OpLoadPropI, OpLoadPropD:
		e.loadBoxedNumber(v, masm.Mem(e.gpr(v.Args[1], s0), 0))
	case OpLoadPropObj:
		e.loadBoxedObject(v, masm.Mem(e.gpr(v.Args[1], s0), 0))
	case OpLoadPropBox:
		a.Copy16(slot(v.Reg, 0), masm.Mem(e.gpr(v.Args[1], s0), 0))
	case OpStorePropI, OpStorePropD, OpStorePropObj, OpStorePropBox:
		e.storeValueAt(v, masm.Mem(e.gpr(v.Args[1], s0), 0), v.Args[2])

	case OpGlobal:
		r := e.dstGPR(v)
		a.Load(W64, r, masm.Mem(masm.Ctx, e.C.Global))
		e.setGPR(v, r)
	case OpThisObj:
		a.Load(W64, s0, masm.Mem(masm.Ctx, e.C.This.Rec))
		e.loadBoxedObject(v, masm.Mem(s0, e.C.This.RecThis))
	case OpThisBox:
		a.Load(W64, s0, masm.Mem(masm.Ctx, e.C.This.Rec))
		a.Copy16(slot(v.Reg, 0), masm.Mem(s0, e.C.This.RecThis))

	// --- environments ---
	case OpEnv:
		r := e.dstGPR(v)
		if len(v.Args) > 0 {
			// An inlined callee's: its closure's environment.
			a.Load(W64, r, masm.Mem(e.gpr(v.Args[0], s0), e.C.Call.Inline.Env))
		} else {
			a.Load(W64, r, masm.Mem(masm.Ctx, e.C.Env))
		}
		for i := int32(0); i < v.Imm; i++ {
			a.Load(W64, r, masm.Mem(r, L.ValuePtr)) // the parent
		}
		e.setGPR(v, r)
	case OpLoadEnvI, OpLoadEnvD:
		e.loadBoxedNumber(v, masm.Mem(e.gpr(v.Args[0], s0), 16+v.Imm*16))
	case OpLoadEnvObj:
		e.loadBoxedObject(v, masm.Mem(e.gpr(v.Args[0], s0), 16+v.Imm*16))
	case OpLoadEnvBox:
		a.Copy16(slot(v.Reg, 0), masm.Mem(e.gpr(v.Args[0], s0), 16+v.Imm*16))
	case OpStoreEnvI, OpStoreEnvD, OpStoreEnvObj, OpStoreEnvBox:
		e.storeValueAt(v, masm.Mem(e.gpr(v.Args[0], s0), 16+v.Imm*16), v.Args[1])

	// --- control ---
	case OpFuel:
		l := e.guardLabel(v)
		a.BranchAddMemImm(W64, masm.Signed, masm.Mem(masm.Ctx, e.C.Fuel), -1, l)
		e.force(l)
	case OpJump:
		e.jumpTo(blk, blk.Succs[0], next)
	case OpBranch:
		e.branch(blk, v, next)
	case OpExit:
		s := &exitStub{label: a.NewLabel(), pc: v.PC, reason: v.Reason, entry: v.Entry, index: len(e.exits), callee: v.cold}
		e.exits = append(e.exits, s)
		a.Bind(s.label)
		e.writeBacks(v.Writes, v.constWrites)
		if addr, ok := e.retAddr(v); ok {
			a.MovePtr(s0, addr)
			a.JumpReg(s0)
			break
		}
		e.leave(v.PC, v.Entry, v.Reason, s.index)
	case OpRet:
		return ErrUnsupported
	case OpCall:
		e.emitCall(v)
	case OpReload:
		if v.loc.kind != locNone {
			e.emitReload(v)
		}
	case OpClobber:
		// The callee wrote over the slot: no code.
	case OpNewLit, OpNewObj:
		e.emitAlloc(v)
	case OpCalleeGuard:
		e.emitCalleeGuard(v)
	case OpICBase:
		e.emitICBase(v)
	case OpCalleeIs:
		// The dispatch's test is always its branch's (inlineCall).
		if v.uses != 0 && !fusedBranch(blk, v) {
			return fmt.Errorf("jit/opt: %s not fused with its branch", v.Op)
		}
	default:
		return fmt.Errorf("jit/opt: cannot emit %s", v.Op)
	}
	return nil
}

// branch emits the conditional branch v ending blk: Succs[0] is taken
// when the condition holds. Edge moves of a successor go on a stub when
// the branch needs them on one arm only.
func (e *emitter) branch(blk *Block, v *Value, next *Block) {
	a := e.a
	cond := v.Args[0]
	taken, fall := blk.Succs[0], blk.Succs[1]
	takenMoves := len(movesFor(blk, taken)) > 0
	fallMoves := len(movesFor(blk, fall)) > 0
	// The branch goes to the taken block; when that one is next in
	// layout and the not-taken one is not, the condition is inverted so
	// that the taken block is the fall-through.
	invert := taken == next && !takenMoves && (fall != next)
	br, fl := taken, fall
	brMoves, flMoves := takenMoves, fallMoves
	if invert {
		br, fl = fall, taken
		brMoves, flMoves = fallMoves, takenMoves
	}
	tl := e.labels[br]
	var stub masm.Label
	if brMoves {
		stub = a.NewLabel()
		tl = stub
	}
	ic := func(c masm.Cond) masm.Cond {
		if invert {
			return c.Invert()
		}
		return c
	}
	fc := func(c masm.FCond) masm.FCond {
		if invert {
			return c.Invert()
		}
		return c
	}
	switch {
	case fusedBranch(blk, cond) && cond.Op == OpCmpI:
		x, y := cond.Args[0], cond.Args[1]
		xr := e.gpr(x, s0)
		if y.Op == OpConstI && y.loc.kind == locNone {
			a.BranchCmpImm(ic(icond(cond.Cond, cond.Imm == 1)), masm.W32, xr, int64(y.Imm), tl)
		} else {
			a.BranchCmp(ic(icond(cond.Cond, cond.Imm == 1)), masm.W32, xr, e.gpr(y, s1), tl)
		}
	case fusedBranch(blk, cond) && cond.Op == OpCmpObj:
		a.BranchCmp(ic(icond(cond.Cond, false)), masm.W64, e.gpr(cond.Args[0], s0), e.gpr(cond.Args[1], s1), tl)
	case fusedBranch(blk, cond) && cond.Op == OpCmpD:
		a.BranchDouble(fc(fcond(cond.Cond)), e.fpr(cond.Args[0], sf0), e.fpr(cond.Args[1], sf1), tl)
	case fusedBranch(blk, cond) && cond.Op == OpCalleeIs:
		f := e.gpr(cond.Args[0], s0)
		a.MovePtr(s1, uintptr(cond.Bits))
		a.BranchCmpMem(ic(masm.Eq), masm.W64, masm.Mem(f, e.C.Call.Identity), s1, tl)
	default:
		a.BranchCmpImm(ic(masm.Ne), masm.W32, e.gpr(cond, s0), 0, tl)
	}
	if flMoves {
		e.edgeMoves(blk, fl)
	}
	if fl != next || brMoves {
		a.Jump(e.labels[fl])
	}
	if brMoves {
		a.Bind(stub)
		e.edgeMoves(blk, br)
		a.Jump(e.labels[br])
	}
}
