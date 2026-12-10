package opt

import (
	"fmt"
	"math"
	"sort"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
)

// builder lowers the bytecode of one region to the IR.
type builder struct {
	fn   *bytecode.Function
	g    *cfg
	live []regSet
	rs   RegionSpec
	fb   Feedback
	opts Options
	f    *Func

	inRegion map[int]bool // pc -> in the region
	starts   map[int]bool // pc -> starts a block
	blockAt  map[int]*Block
	// spec is the speculated type of each register at the loop headers
	// of the region (the join of every kind the region's sites saw for
	// it) and at the region's entry.
	spec [256]Type
	// readIn and writtenIn are the registers the region reads and writes.
	readIn, writtenIn regSet
	entry             *Block
	entryVals         map[int]*Value // the values of the entry's loads, by register
	headers           map[int]bool   // pcs of loop headers in the region
	latches           map[int]bool
	hasCall           bool
	// hoisted element bases and lengths of loop-invariant arrays, by
	// register, computed in the entry block.
	hoisted map[int]*hoist
	stats   Stats
	err     error
	// inl is the inlining state of the instruction being lowered (nil
	// at the top level).
	inl       *inlineState
	loopCache []*loop
	// consts are the registers the bytecode proves constant at the
	// region's entry (constantsAt).
	consts map[int]float64
	// refs are the pointers the code embeds (Region.Refs).
	refs []unsafe.Pointer
	// inlined counts the callees inlined so far (each gets its own range
	// of IR registers, inline.go).
	inlined     int
	inlineCalls []int // the pc of the caller's Call of each inlined callee
	// inlineOps counts the bytecode instructions of the callees inlined
	// so far (maxInlineTotal bounds them).
	inlineOps int
	// inlineGuards are the callee guards of the inlined calls, by the
	// Call's pc: their write-backs are those of every exit inside the
	// callee (inlineState.exitWrites).
	inlineGuards map[int]*Value
	// noInline are the pcs of the Calls not to inline (a first build
	// found the callee not inlinable).
	noInline map[int]bool
	// cut is the first instruction the build ended the region at, outside
	// an inlined callee (unsupported).
	cut *cutAt
	// props numbers the property names of the IC guards (Value.prop),
	// over the region's function and its inlined callees.
	props map[string]int32
}

type hoist struct {
	base, length *Value
	typed        bool // a typed array (OpTABase) rather than an Array
	elem         uint8
}

func newBuilder(fn *bytecode.Function, rs RegionSpec, fb Feedback, opts Options) (*builder, error) {
	if len(rs.PCs) == 0 {
		return nil, ErrNoRegion
	}
	if fn.Generator || fn.Async {
		return nil, ErrUnsupported
	}
	b := &builder{fn: fn, rs: rs, fb: fb, opts: opts}
	b.g = buildCFG(fn)
	b.live = b.g.liveness()
	b.inRegion = make(map[int]bool, len(rs.PCs))
	for _, pc := range rs.PCs {
		if b.g.index[pc] < 0 {
			return nil, fmt.Errorf("jit/opt: region pc %d is inside an instruction", pc)
		}
		b.inRegion[pc] = true
		if opts.MaxExits > 0 && fb.Site(pc).Exits >= opts.MaxExits {
			return nil, ErrBlacklisted
		}
	}
	b.f = &Func{}
	b.f.paramType = func(r int) Type {
		// A caller register has the caller's speculated type, a register
		// of the callee being inlined the callee's (inline.go).
		t := TUnknown
		switch s := b.inl; {
		case r >= 0 && r < len(b.spec):
			t = b.spec[r]
		case s != nil && r >= s.off && r < s.off+len(s.spec):
			t = s.spec[r-s.off]
		}
		if t != TUnknown {
			return t
		}
		return TAny
	}
	b.blockAt = map[int]*Block{}
	b.entryVals = map[int]*Value{}
	b.headers = map[int]bool{}
	b.latches = map[int]bool{}
	b.hoisted = map[int]*hoist{}
	return b, nil
}

// insnAt returns the instruction at pc.
func (b *builder) insnAt(pc int) *insn { return &b.g.ins[b.g.index[pc]] }

// --- feedback positions ---

// SiteOperands returns the registers in the feedback positions of the
// instruction at pc of fn (see Site): the result register and the first
// and second operand registers, -1 for a position the instruction has no
// register in. The feedback collector records the kinds of the values in
// these registers: positions 1 and 2 before the instruction runs, position
// 0 after it completes. A compare-and-branch whose right operand is a slot
// of the environment (an EnvOperand X word) has no register in position 2:
// the collector records that slot's kind there instead (SiteEnvOperand).
func SiteOperands(fn *bytecode.Function, pc int) (res, p1, p2 int) {
	if pc < 0 || pc >= len(fn.Code) {
		return -1, -1, -1
	}
	op := bytecode.DecodeOp(fn.Code[pc])
	in := insn{pc: pc, op: op, w: fn.Code[pc]}
	for k := 0; k < op.ExtraWords() && pc+1+k < len(fn.Code); k++ {
		in.x[k] = fn.Code[pc+1+k]
	}
	return siteRegs(&in)
}

// SiteEnvOperand returns the slot of env^0 whose kind the feedback records
// in position 2 of the instruction at pc of fn (a JmpLt .. JmpNGe with an
// EnvOperand X word), or -1.
func SiteEnvOperand(fn *bytecode.Function, pc int) int {
	if pc < 0 || pc+1 >= len(fn.Code) {
		return -1
	}
	switch bytecode.DecodeOp(fn.Code[pc]) {
	case bytecode.JmpLt, bytecode.JmpLe, bytecode.JmpGt, bytecode.JmpGe, bytecode.JmpNLt, bytecode.JmpNLe,
		bytecode.JmpNGt, bytecode.JmpNGe:
		if x := fn.Code[pc+1]; x >= bytecode.EnvOperand {
			return int(uint8(x >> 8))
		}
	}
	return -1
}

// siteRegs returns the registers in the feedback positions of in: the
// result, the first and the second operand (-1 when none).
func siteRegs(in *insn) (res, p1, p2 int) {
	a, bb, c := int(bytecode.DecodeA(in.w)), int(bytecode.DecodeB(in.w)), int(bytecode.DecodeC(in.w))
	res, p1, p2 = -1, -1, -1
	switch in.op {
	case bytecode.LoadInt, bytecode.LoadConst, bytecode.LoadUndef, bytecode.LoadNull, bytecode.LoadTrue, bytecode.LoadFalse,
		bytecode.GetGlobal, bytecode.GetGlobalOrUndef, bytecode.NewObject, bytecode.NewArray, bytecode.Closure,
		bytecode.GetEnv, bytecode.GetEnv0, bytecode.GetEnv1, bytecode.GetEnv2, bytecode.GetEnvW, bytecode.LoadThis, bytecode.CoerceThis:
		res = a
	case bytecode.Move, bytecode.Inc, bytecode.Dec, bytecode.Neg, bytecode.Plus, bytecode.Not, bytecode.BitNot,
		bytecode.ToNumeric, bytecode.GetLen, bytecode.GetProp, bytecode.AddImm, bytecode.SubImm, bytecode.TypeofIs,
		bytecode.PostInc, bytecode.PostDec, bytecode.Typeof, bytecode.ToStr:
		res, p1 = a, bb
	case bytecode.Add, bytecode.Sub, bytecode.Mul, bytecode.Div, bytecode.Mod, bytecode.Exp, bytecode.BitAnd,
		bytecode.BitOr, bytecode.BitXor, bytecode.Shl, bytecode.Shr, bytecode.UShr, bytecode.Eq, bytecode.Ne,
		bytecode.StrictEq, bytecode.StrictNe, bytecode.Lt, bytecode.Le, bytecode.Gt, bytecode.Ge, bytecode.GetElem,
		bytecode.GetElemInc, bytecode.InstanceOf, bytecode.In, bytecode.Concat:
		res, p1, p2 = a, bb, c
	case bytecode.GetElemRef:
		res, p1, p2 = a, bb, int(uint8(in.x[0])) // the element; the object; the key (R[X])
	case bytecode.SetProp, bytecode.DefineField:
		res, p1 = bb, a // the value stored; the object
	case bytecode.SetElem:
		res, p1, p2 = c, a, bb // the value stored; the object; the key
	case bytecode.SetEnv:
		res = a
	case bytecode.JmpT, bytecode.JmpF, bytecode.JmpNullish, bytecode.JmpNotNullish, bytecode.JmpNotUndef,
		bytecode.JmpTypeofIs, bytecode.JmpTypeofNot, bytecode.JmpStrictEqK, bytecode.JmpStrictNeK, bytecode.JmpCaseK,
		bytecode.JmpLtI, bytecode.JmpLeI, bytecode.JmpGtI, bytecode.JmpGeI, bytecode.JmpNLtI, bytecode.JmpNLeI,
		bytecode.JmpNGtI, bytecode.JmpNGeI, bytecode.JmpStrictEqI, bytecode.JmpStrictNeI:
		p1 = a
	case bytecode.JmpLt, bytecode.JmpLe, bytecode.JmpGt, bytecode.JmpGe, bytecode.JmpNLt, bytecode.JmpNLe,
		bytecode.JmpNGt, bytecode.JmpNGe:
		p1 = a
		if in.x[0] < bytecode.EnvOperand {
			p2 = int(uint8(in.x[0]))
		}
	case bytecode.JmpStrictEq, bytecode.JmpStrictNe:
		p1, p2 = a, int(uint8(in.x[0]))
	case bytecode.Call:
		res, p1, p2 = a, a, a+1
	case bytecode.New:
		res, p1 = a, a
	case bytecode.Ret:
		p1 = a
	}
	return
}

// speculate computes spec: for every register the region reads or
// writes, the join of the kinds its sites observed.
func (b *builder) speculate() {
	b.spec, b.readIn, b.writtenIn, b.hasCall = b.speculateOver(b.rs.PCs)
}

// speculateOver computes the speculated types of the registers of the
// function being lowered (b.fn, b.fb) over the instructions at pcs, the
// registers they read and write, and whether one of them calls.
func (b *builder) speculateOver(pcs []int) (spec [256]Type, readIn, writtenIn regSet, hasCall bool) {
	var kinds [256]Kinds
	var seen regSet
	for _, pc := range pcs {
		in := b.insnAt(pc)
		i := b.g.index[pc]
		readIn = readIn.union(b.g.reads[i])
		writtenIn = writtenIn.union(b.g.writes[i])
		if (in.op == bytecode.Call || in.op == bytecode.New) && !b.inlinedCall(in) {
			// A call clobbers every machine register: no element base or
			// length stays hoisted in a region that calls. (An inlined
			// one touches no slot and no memory.)
			hasCall = true // (regRW: an overlapping call writes R[A+2] up)
		}
		s := b.fb.Site(pc)
		res, p1, p2 := siteRegs(in)
		for i, reg := range [3]int{res, p1, p2} {
			if reg < 0 {
				continue
			}
			kinds[reg] |= s.Kinds[i]
			seen.add(reg)
		}
		// A register an instruction writes without a recorded result kind
		// (Move copies its source's kind; the compare-and-branch and
		// loads of constants have known results) gets its kind from the
		// lowering; registers written by instructions the tier does not
		// model stay unknown.
	}
	// Constants and moves: fold the kinds of LoadInt/LoadConst/Move into
	// their destinations (and, for Move, the source's kinds into the
	// destination), iterated so that chains converge.
	for iter := 0; iter < 3; iter++ {
		for _, pc := range pcs {
			in := b.insnAt(pc)
			a, bb := int(bytecode.DecodeA(in.w)), int(bytecode.DecodeB(in.w))
			switch in.op {
			case bytecode.LoadInt:
				kinds[a] |= KInt32
			case bytecode.LoadConst:
				if k := b.fn.Consts[bytecode.DecodeBx(in.w)]; k.Kind == bytecode.ConstNumber {
					if _, ok := bytecode.ImmediateOperand(k.Num); ok {
						kinds[a] |= KInt32
					} else {
						kinds[a] |= KDouble
					}
				} else {
					kinds[a] |= KOther
				}
			case bytecode.LoadTrue, bytecode.LoadFalse:
				kinds[a] |= KBool
			case bytecode.LoadUndef:
				kinds[a] |= KUndefined
			case bytecode.LoadNull:
				kinds[a] |= KNull
			case bytecode.Move:
				kinds[a] |= kinds[bb]
			case bytecode.PostInc, bytecode.PostDec:
				// The old value goes to A; B gets the number.
				kinds[a] |= kinds[bb]
				kinds[bb] |= kinds[a] & KNumber
			case bytecode.GetElemInc:
				c := int(bytecode.DecodeC(in.w))
				kinds[c] |= kinds[c] & KNumber
			case bytecode.GetElemRef:
				// R[C] gets the key (a number key unconverted).
				kinds[int(bytecode.DecodeC(in.w))] |= kinds[int(uint8(in.x[0]))]
			}
		}
	}
	for r := 0; r < 256; r++ {
		spec[r] = kindType(kinds[r])
		if spec[r] == TUnknown && (readIn.has(r) || writtenIn.has(r)) {
			spec[r] = TAny
		}
	}
	return
}

// --- blocks ---

func (b *builder) findStarts() {
	b.starts = map[int]bool{b.rs.Entry: true}
	for _, pc := range b.rs.PCs {
		in := b.insnAt(pc)
		if in.op.Jumps() || in.op == bytecode.Jmp {
			for _, s := range in.successors() {
				if b.inRegion[s] {
					b.starts[s] = true
				}
			}
			if b.inRegion[in.next] {
				b.starts[in.next] = true
			}
		}
	}
	// Loop headers and latches inside the region.
	b.loopCache = b.g.loops()
	for _, l := range b.loopCache {
		h := b.g.ins[l.header].pc
		if b.inRegion[h] {
			b.headers[h] = true
			b.starts[h] = true
			b.latches[b.g.ins[l.latch].pc] = true
		}
	}
}

// entryValue returns the value of register reg at the region's entry: a
// load of its slot, unboxed to its speculated type under a guard.
func (b *builder) entryValue(reg int) *Value {
	if reg >= inlineRegs {
		// A register of an inlined callee read before the callee wrote
		// it on some path: not inlined (the caller's frame has no slot
		// for it).
		return b.poisoned(reg)
	}
	if v, ok := b.entryVals[reg]; ok {
		return v
	}
	e := b.entry
	if k, ok := b.consts[reg]; ok && !b.writtenIn.has(reg) {
		// The bytecode's reaching definitions make the register this
		// constant at the entry: no unboxing, no write-back to its own
		// slot (the region never writes the register, so the slot keeps
		// the constant). One check at the entry that the slot holds it
		// (OpGuardSlotK: a number's Value is its double's bits) turns a
		// wrong analysis into an exit, or a trap under
		// Options.CheckConsts.
		var v *Value
		if i, ok := bytecode.ImmediateOperand(k); ok {
			v = b.f.newValue(e, OpConstI, TInt32)
			v.Imm = i
		} else {
			v = b.f.newValue(e, OpConstD, TDouble)
			v.Bits = math.Float64bits(k)
		}
		v.Reg = reg
		v.PC = b.rs.Entry
		v.entryConst = true
		g := b.f.newValue(e, OpGuardSlotK, TNone)
		g.Reg = reg
		g.Bits = math.Float64bits(k)
		g.Guarded = true
		g.Reason = ExitEntryConst
		g.PC = b.rs.Entry
		g.Entry = true
		b.stats.Guards++
		e.Vals = append(e.Vals, g, v)
		b.entryVals[reg] = v
		return v
	}
	ld := b.f.newValue(e, OpLoadSlot, TAny)
	ld.Reg = reg
	ld.Imm = int32(reg)
	var v *Value
	t := b.spec[reg]
	if !b.readIn.has(reg) && !b.writtenIn.has(reg) {
		t = TAny // only written back: no reason to unbox
	}
	switch t {
	case TInt32:
		v = b.f.newValue(e, OpUnboxI, TInt32, ld)
	case TDouble:
		v = b.f.newValue(e, OpUnboxD, TDouble, ld)
	case TObject:
		v = b.f.newValue(e, OpUnboxObj, TObject, ld)
	case TBool:
		v = b.f.newValue(e, OpUnboxBool, TBool, ld)
	default:
		v = ld
	}
	if v != ld {
		v.Reg = reg
		v.Guarded = true
		v.Reason = ExitGuardKind
		v.PC = b.rs.Entry
		v.Entry = true
		b.stats.Guards++
	}
	// Entry values are inserted at the front of the entry block, before
	// the jump; the entry block has no other instructions.
	e.Vals = append(e.Vals, ld)
	if v != ld {
		e.Vals = append(e.Vals, v)
	}
	b.entryVals[reg] = v
	return v
}

// build lowers the region.
func (b *builder) build() error {
	b.speculate()
	b.consts = b.g.constantsAt(b.rs.Entry)
	for r, k := range b.consts {
		if b.writtenIn.has(r) || k != k {
			delete(b.consts, r) // (a NaN's boxed bits are the engine's canonical NaN, not the constant's)
			continue
		}
		// The bytecode proves the register holds this number at the
		// entry and the region never writes it: its type is the
		// constant's, whatever the sites recorded (nothing, when no site
		// reads it or none ran yet).
		if _, ok := bytecode.ImmediateOperand(b.consts[r]); ok {
			b.spec[r] = TInt32
		} else {
			b.spec[r] = TDouble
		}
	}
	b.findStarts()
	f := b.f
	b.entry = f.newBlock(-1)
	b.entry.sealed = true
	f.Entry = b.entry
	// One block per start, in pc order.
	var startPCs []int
	for pc := range b.starts {
		startPCs = append(startPCs, pc)
	}
	sort.Ints(startPCs)
	for _, pc := range startPCs {
		blk := f.newBlock(pc)
		b.blockAt[pc] = blk
		if b.headers[pc] {
			blk.Header = true
		}
	}
	first := b.blockAt[b.rs.Entry]
	addEdge(b.entry, first)
	// Lower the blocks the entry reaches, in pc order, a pass at a time:
	// a block is lowered once an edge from a lowered block reaches it
	// (edges are made as their block is lowered), and one that only a
	// later block reaches (an inner loop's body, entered at its condition
	// below it) in a later pass. The blocks an exit cut off from the
	// entry (a tail after an instruction the region does not cover, a
	// loop whose only entry was there) are never lowered: no compile time
	// or ops budget spent on code pruneUnreachable drops, and no cycle
	// without an entry for the SSA construction to walk.
	lowered := make(map[*Block]bool, len(startPCs))
	for more := true; more; {
		more = false
		for _, pc := range startPCs {
			blk := b.blockAt[pc]
			if lowered[blk] || len(blk.Preds) == 0 {
				continue
			}
			lowered[blk] = true
			more = true
			if err := b.lowerBlock(blk); err != nil {
				return err
			}
		}
	}
	// Drop the blocks no path from the entry reaches before sealing: a
	// loop whose entry edge an exit cut keeps only its back edge, a cycle
	// of blocks of one predecessor each that a read of a register would
	// walk forever. Their edges into reachable blocks go too;
	// the parameters waiting for those blocks' operands get none.
	f.pruneUnreachable()
	// Seal every block (the headers last: their back edges are known
	// once every block is lowered).
	for _, blk := range f.Blocks {
		if !blk.Header {
			f.seal(blk, b.entryValue)
		}
	}
	for _, blk := range f.Blocks {
		if blk.Header {
			f.seal(blk, b.entryValue)
		}
	}
	f.pruneUnreachable()
	b.typeParams()
	if b.err != nil {
		return b.err
	}
	b.fixupWrites()
	if b.inlined > 0 {
		if err := b.checkInlined(); err != nil {
			return err
		}
	}
	b.markLoops()
	b.layout()
	// The entry block jumps to the first block; its values (slot loads,
	// entry guards, hoisted bases) were appended while the other blocks
	// were lowered, so the jump goes last.
	j := f.newValue(b.entry, OpJump, TNone)
	b.entry.Vals = append(b.entry.Vals, j)
	if !b.backEdgeLowered() {
		// Name the first instruction that ended the loop's body
		// (unsupported), for the refusal's report.
		if b.cut != nil {
			return fmt.Errorf("%w: %v at pc %d cuts the loop", ErrUnsupported, b.cut.op, b.cut.pc)
		}
		return ErrUnsupported
	}
	b.stats.IRInstrs = 0
	for _, blk := range f.Blocks {
		b.stats.IRInstrs += len(blk.Vals)
	}
	return nil
}

// backEdgeLowered reports whether some latch of the region reaches its
// header in the IR (a loop region whose body cannot be lowered up to the
// back edge is not worth compiling).
func (b *builder) backEdgeLowered() bool {
	if !b.rs.Loop {
		return true
	}
	h := b.blockAt[b.rs.Entry]
	for _, p := range h.Preds {
		if p != b.entry {
			return true
		}
	}
	return false
}

// typeParams inserts, in the predecessors, the conversions the arguments
// of every parameter need to the parameter's type (the speculated type of
// its register). An argument that cannot be converted (an object where a
// number was speculated) fails the region.
func (b *builder) typeParams() {
	f := b.f
	for _, blk := range f.Blocks {
		for _, p := range append([]*Value(nil), blk.Params...) {
			if p.Type == TUnknown {
				p.Type = TAny
			}
			for i, a := range p.Args {
				if a == p || a.Type == p.Type {
					continue
				}
				if !convertible(a.Type, p.Type) {
					b.err = ErrNoSpeculation
					if blk.inlCall != 0 {
						b.err = &inlineFailure{pc: blk.inlCall - 1}
					}
					return
				}
				pred := blk.Preds[i]
				if n := len(pred.Vals); n > 0 && pred.Vals[n-1].Op == OpBranch {
					pred = b.splitEdge(pred, blk, i)
				}
				p.Args[i] = b.convertAtEnd(pred, a, p.Type, p.Reg, blk.PC)
			}
		}
	}
}

func convertible(from, to Type) bool {
	switch {
	case from == to, to == TAny:
		return true
	case from == TAny:
		return to == TInt32 || to == TDouble || to == TObject || to == TBool
	case from.isNumber() && to.isNumber():
		return true
	}
	return false
}

// splitEdge inserts a block on the edge from pred (which ends in a
// branch) to blk, whose predecessor i is pred, and returns it.
func (b *builder) splitEdge(pred, blk *Block, i int) *Block {
	nb := b.f.newBlock(blk.PC)
	nb.sealed = true
	nb.Latch = pred.Latch
	nb.inlCall = blk.inlCall // an edge inside an inlined callee
	for k, s := range pred.Succs {
		if s == blk {
			pred.Succs[k] = nb
			break
		}
	}
	nb.Preds = []*Block{pred}
	nb.Succs = []*Block{blk}
	blk.Preds[i] = nb
	j := b.f.newValue(nb, OpJump, TNone)
	nb.Vals = append(nb.Vals, j)
	// The new block's definitions are pred's.
	for r, d := range pred.defs {
		nb.defs[r] = d
	}
	return nb
}

// convertAtEnd inserts, before the terminator of blk, a conversion of v
// to type t for register reg; a guarded conversion exits to pc.
func (b *builder) convertAtEnd(blk *Block, v *Value, t Type, reg int, pc int) *Value {
	f := b.f
	if blk.inlCall != 0 {
		// The end of a block of an inlined callee: a guarded conversion
		// exits to the caller's Call.
		pc = blk.inlCall - 1
	}
	var c *Value
	switch {
	case t == TDouble && v.Type == TInt32:
		c = f.newValue(blk, OpI2D, TDouble, v)
	case t == TInt32 && v.Type == TDouble:
		c = f.newValue(blk, OpD2IX, TInt32, v)
		c.Guarded, c.Reason = true, ExitGuardKind
	case t == TAny:
		switch v.Type {
		case TInt32:
			c = f.newValue(blk, OpBoxI, TAny, v)
		case TDouble:
			c = f.newValue(blk, OpBoxD, TAny, v)
		case TObject:
			c = f.newValue(blk, OpBoxObj, TAny, v)
		case TBool:
			c = f.newValue(blk, OpBoxBool, TAny, v)
		default:
			return v
		}
	case v.Type == TAny:
		switch t {
		case TInt32:
			c = f.newValue(blk, OpUnboxI, TInt32, v)
		case TDouble:
			c = f.newValue(blk, OpUnboxD, TDouble, v)
		case TObject:
			c = f.newValue(blk, OpUnboxObj, TObject, v)
		case TBool:
			c = f.newValue(blk, OpUnboxBool, TBool, v)
		default:
			return v
		}
		c.Guarded, c.Reason = true, ExitGuardKind
	default:
		// Incompatible (an object joining a number): the param should
		// have been typed any.
		return v
	}
	c.Reg = reg
	c.PC = pc
	if c.Guarded {
		c.Entry = b.headers[pc]
		b.stats.Guards++
		c.Writes = b.exitWrites(blk, pc, nil)
		if blk.inlCall != 0 {
			c.Entry = b.headers[pc] || pc == b.rs.Entry
			c.Writes = append([]writeBack(nil), b.inlineGuards[pc].Writes...)
		}
	}
	// Insert before the terminator, if the block has one yet.
	n := len(blk.Vals)
	if n > 0 && isTerminator(blk.Vals[n-1].Op) {
		blk.Vals = append(blk.Vals, nil)
		copy(blk.Vals[n:], blk.Vals[n-1:n])
		blk.Vals[n-1] = c
	} else {
		blk.Vals = append(blk.Vals, c)
	}
	return c
}

func isTerminator(op IROp) bool {
	return op == OpJump || op == OpBranch || op == OpExit || op == OpRet
}

// fixupWrites completes the write-back lists of the guards built while
// their blocks were unsealed (a parameter placed then may have been
// replaced since) and drops the write-backs an exit does not need: boxed
// values (they are their slot), constants the entry knows a register to
// hold in their own slot, and values their register's slot holds already
// (synced).
func (b *builder) fixupWrites() {
	synced := b.syncedValues()
	for _, blk := range b.f.Blocks {
		for _, v := range blk.Vals {
			ws := v.Writes[:0]
			for _, w := range v.Writes {
				if w.Val.Type == TAny || w.Val.Type == TNone || w.Val.Type == TUnknown || w.Val.Type == TPtr {
					continue
				}
				if w.Val.entryConst && w.Val.Reg == w.Reg {
					// Its own slot holds it. A copy into another
					// register (a Move to a call's argument) is written
					// back like any value.
					v.constWrites = append(v.constWrites, w)
					continue
				}
				if synced[w.Val] && w.Val.Reg == w.Reg {
					continue
				}
				ws = append(ws, w)
			}
			v.Writes = ws
		}
	}
}

// syncedValues returns the typed values that the frame slot of their
// register (Value.Reg) holds, boxed, wherever they are that register's
// definition, so that an exit need not write them back: the unboxing of
// a register at the region's entry when the region never writes the
// register, the reload of a register after a call (whose slot the call
// left as it was), and a parameter whose every argument is such a value
// of the same register. A write-back that is dropped also keeps the value
// from living on to the exits: a register read only before a loop is
// then free in it.
func (b *builder) syncedValues() map[*Value]bool {
	synced := map[*Value]bool{}
	var params []*Value
	for _, blk := range b.f.Blocks {
		for _, v := range blk.Vals {
			switch {
			case isEntryUnbox(v) && v.Reg < inlineRegs && !b.writtenIn.has(v.Reg):
				synced[v] = true
			case v.Op == OpReload:
				synced[v] = true
			case v.Op == OpParam && v.Type != TAny && v.Reg >= 0:
				synced[v] = true // optimistic; refuted below
				params = append(params, v)
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, p := range params {
			if !synced[p] {
				continue
			}
			for _, a := range p.Args {
				if a != p && !(synced[a] && a.Reg == p.Reg) {
					delete(synced, p)
					changed = true
					break
				}
			}
		}
	}
	return synced
}

// isEntryUnbox reports whether v is the region entry's unboxing of the
// value of its register's slot.
func isEntryUnbox(v *Value) bool {
	switch v.Op {
	case OpUnboxI, OpUnboxD, OpUnboxObj, OpUnboxBool:
		return v.Args[0].Op == OpLoadSlot && v.Args[0].Reg == v.Reg
	}
	return false
}

// truncateLoads marks the int32 loads of boxed numbers whose every use
// applies ToInt32 to them (the bitwise operators) and which no exit writes
// back: such a load may take any number and convert it as ToInt32 does
// (Value.trunc), since a double, or -0, gives its uses the same int32 and
// is observable nowhere else. It saves the exactness test of the load.
func truncateLoads(f *Func) {
	exact := map[*Value]bool{}
	for _, blk := range f.Blocks {
		for _, v := range blk.Vals {
			if v.Op == OpReload && v.replaces != nil {
				// The reload reads the register's slot as the replaced
				// value's type: the slot must hold an exact one.
				exact[v.replaces] = true
			}
			for _, a := range v.Args {
				if a != nil && !toInt32Use(v.Op) {
					exact[a] = true
				}
			}
			for _, w := range v.Writes {
				exact[w.Val] = true
			}
		}
	}
	for _, blk := range f.Blocks {
		for _, v := range blk.Vals {
			switch v.Op {
			case OpUnboxI, OpLoadElemI, OpLoadPropI, OpLoadEnvI:
				v.trunc = !exact[v] && v.uses > 0
			}
		}
	}
}

// toInt32Use reports whether an instruction of op reads its operands
// through ToInt32 (or ToUint32, which has the same low 32 bits).
func toInt32Use(op IROp) bool {
	switch op {
	case OpAnd, OpOr, OpXor, OpNot, OpShl, OpShr, OpUShr:
		return true
	}
	return false
}

// --- lowering ---

// cur is the lowering position.
type cur struct {
	blk *Block
	in  *insn
}

func (b *builder) emit(c *cur, op IROp, t Type, args ...*Value) *Value {
	v := b.f.newValue(c.blk, op, t, args...)
	v.PC = c.in.pc
	c.blk.Vals = append(c.blk.Vals, v)
	return v
}

// guard marks v as an instruction that may exit at pc with reason, and
// records the write-backs the exit needs.
func (b *builder) guard(c *cur, v *Value, reason Reason, pc int) *Value {
	v.Guarded = true
	v.Reason = reason
	v.Writes = b.exitWrites(c.blk, pc, v)
	v.PC, v.Entry = b.exitAt(pc)
	b.stats.Guards++
	return v
}

// exitAt returns the pc an exit at the instruction at pc resumes the
// baseline at, and whether it is an entry exit (see Region.Exits): pc
// itself, or inside an inlined callee the caller's Call.
func (b *builder) exitAt(pc int) (int, bool) {
	if s := b.inl; s != nil {
		return s.callPC, s.entry
	}
	return pc, b.headers[pc] || pc == b.rs.Entry
}

// exitWrites lists the typed values of the registers live at pc, which an
// exit there boxes into their frame slots. exclude is the value being
// defined (its register's previous definition is what the baseline must
// see, since the instruction has not completed).
func (b *builder) exitWrites(blk *Block, pc int, exclude *Value) []writeBack {
	var ws []writeBack
	if b.inl != nil {
		return b.inl.exitWrites(b, blk, exclude)
	}
	idx := b.g.index[pc]
	if idx < 0 {
		return nil
	}
	b.live[idx].each(func(r int) {
		v := b.f.readVar(blk, r, b.entryValue)
		if v == nil || v == exclude {
			return
		}
		ws = append(ws, writeBack{Reg: r, Val: v})
	})
	return ws
}

// liveRegs lists the registers the baseline reads at pc and after.
func (b *builder) liveRegs(pc int) []uint8 {
	if pc < 0 || pc >= len(b.g.index) {
		return nil
	}
	idx := b.g.index[pc]
	if idx < 0 {
		return nil
	}
	var rs []uint8
	b.live[idx].each(func(r int) { rs = append(rs, uint8(r)) })
	return rs
}

// exitTo ends blk with an exit to pc.
func (b *builder) exitTo(c *cur, pc int, reason Reason) *Value {
	v := b.emit(c, OpExit, TNone)
	v.Reason = reason
	v.Writes = b.exitWrites(c.blk, pc, nil)
	v.PC, v.Entry = b.exitAt(pc)
	return v
}

// read returns the current value of register r at c.
func (b *builder) read(c *cur, r int) *Value {
	return b.f.readVar(c.blk, b.vr(r), b.entryValue)
}

// vr maps bytecode register r of the function being lowered to its IR
// register: r itself, or in an inlined callee r in the callee's range.
func (b *builder) vr(r int) int {
	if s := b.inl; s != nil {
		return r + s.off
	}
	return r
}

// def makes v the current definition of bytecode register r at c, with
// no slot copy (v's own register is set by the caller).
func (b *builder) def(c *cur, r int, v *Value) {
	b.f.writeVar(c.blk, b.vr(r), v)
}

// write makes v the current value of register r. A TAny value is
// materialized in its slot by its own instruction; a typed value lives in
// a machine register.
func (b *builder) write(c *cur, r int, v *Value) {
	r = b.vr(r)
	if b.inl != nil && v.Type == TAny && v.Reg >= 0 {
		// A boxed value into a register of an inlined callee, which has
		// no slot: the register names the value's own slot (a caller's
		// register, which the callee does not write; a callee's makes
		// checkInlined refuse the inlining).
		b.f.writeVar(c.blk, r, v)
		return
	}
	if v.Reg < 0 {
		v.Reg = r
	} else if v.Reg != r && v.Type == TAny {
		// A boxed value defined for another register: copy the slot.
		cp := b.emit(c, OpCopySlot, TAny, v)
		cp.Reg = r
		v = cp
	}
	b.f.writeVar(c.blk, r, v)
}

// typedRead reads register r as a typed number, object or boolean,
// converting or guarding as needed; it returns nil when r cannot have
// the type (then the instruction is unsupported here).
func (b *builder) number(c *cur, r int) *Value {
	v := b.read(c, r)
	switch v.Type {
	case TInt32, TDouble:
		return v
	case TAny:
		want := b.operandType(c, r)
		if !want.isNumber() {
			return nil
		}
		// Unbox under a guard, by the speculated type.
		if want == TInt32 {
			u := b.emit(c, OpUnboxI, TInt32, v)
			u.Reg = b.vr(r)
			b.guard(c, u, ExitGuardKind, c.in.pc)
			b.def(c, r, u)
			return u
		}
		u := b.emit(c, OpUnboxD, TDouble, v)
		u.Reg = b.vr(r)
		b.guard(c, u, ExitGuardKind, c.in.pc)
		b.def(c, r, u)
		return u
	}
	return nil
}

func (b *builder) object(c *cur, r int) *Value {
	v := b.read(c, r)
	switch v.Type {
	case TObject:
		return v
	case TAny:
		if b.operandType(c, r) != TObject {
			return nil
		}
		u := b.emit(c, OpUnboxObj, TObject, v)
		u.Reg = b.vr(r)
		b.guard(c, u, ExitGuardKind, c.in.pc)
		b.def(c, r, u)
		return u
	}
	return nil
}

func (b *builder) boolean(c *cur, r int) *Value {
	v := b.read(c, r)
	switch v.Type {
	case TBool:
		return v
	case TAny:
		if b.operandType(c, r) != TBool {
			return nil
		}
		u := b.emit(c, OpUnboxBool, TBool, v)
		u.Reg = b.vr(r)
		b.guard(c, u, ExitGuardKind, c.in.pc)
		b.def(c, r, u)
		return u
	}
	return nil
}

// operandType is the type to unbox register r to at the instruction of
// c: the register's speculated type when it has one, else what the site
// observed for r as its operand (a register that holds an object at one
// site and null at another, as a list walker's cursor does, is unboxed
// under a guard where the site only ever saw the object).
func (b *builder) operandType(c *cur, r int) Type {
	if t := b.specAt(r); t != TAny && t != TUnknown {
		return t
	}
	s := b.fb.Site(c.in.pc)
	_, p1, p2 := siteRegs(c.in)
	switch r {
	case p1:
		return kindType(s.Kinds[1])
	case p2:
		return kindType(s.Kinds[2])
	}
	return TAny
}

// specAt is the speculated type of bytecode register r of the function
// being lowered (the caller's, or an inlined callee's).
func (b *builder) specAt(r int) Type {
	if s := b.inl; s != nil {
		return s.spec[r]
	}
	return b.spec[r]
}

// toDouble converts a number value to a double.
func (b *builder) toDouble(c *cur, v *Value) *Value {
	if v.Type == TDouble {
		return v
	}
	if v.Op == OpConstI {
		return b.constD(c, float64(v.Imm))
	}
	return b.emit(c, OpI2D, TDouble, v)
}

func (b *builder) constI(c *cur, i int32) *Value {
	v := b.emit(c, OpConstI, TInt32)
	v.Imm = i
	return v
}

func (b *builder) constD(c *cur, f float64) *Value {
	v := b.emit(c, OpConstD, TDouble)
	v.Bits = math.Float64bits(f)
	return v
}

// resultType is the type the site at pc says its result has, given the
// operands produced t (the widest the operation can yield).
func (b *builder) resultType(pc int, t Type) Type {
	k := b.fb.Site(pc).Kinds[0]
	rt := kindType(k)
	if rt == TUnknown {
		return t
	}
	if t == TInt32 && rt == TDouble {
		return TDouble // the site saw doubles: compute in doubles
	}
	if t == TDouble && rt == TInt32 {
		return TInt32 // the site saw only int32 results: convert exactly
	}
	if rt != TInt32 && rt != TDouble {
		return t
	}
	return rt
}

// lowerBlock lowers the instructions of blk, from its pc to the next
// block start, a terminator or the region's end.
func (b *builder) lowerBlock(blk *Block) error {
	c := &cur{blk: blk}
	pc := blk.PC
	for {
		if !b.inRegion[pc] {
			c.in = &insn{pc: pc}
			b.exitTo(c, pc, ExitEnd)
			return nil
		}
		in := b.insnAt(pc)
		c.in = in
		done, err := b.lower(c)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		b.stats.Ops++
		pc = in.next
		if b.starts[pc] {
			// Fall through into the next block. (c.blk is no longer blk
			// when an inlined call ended it and went on in a block of its
			// own.)
			j := b.emit(c, OpJump, TNone)
			_ = j
			if b.latches[in.pc] || !b.inRegion[pc] {
				if b.inRegion[pc] && b.headers[pc] {
					b.backEdge(c, pc)
					return nil
				}
			}
			if !b.inRegion[pc] {
				// A fall-through out of the region.
				c.blk.Vals = c.blk.Vals[:len(c.blk.Vals)-1]
				c.in = &insn{pc: pc}
				b.exitTo(c, pc, ExitEnd)
				return nil
			}
			addEdge(c.blk, b.blockAt[pc])
			return nil
		}
	}
}

// backEdge ends blk with the fuel check and the jump to the header at pc.
// The jump was emitted by the caller; the fuel check goes before it.
func (b *builder) backEdge(c *cur, pc int) {
	blk := c.blk
	j := blk.Vals[len(blk.Vals)-1]
	blk.Vals = blk.Vals[:len(blk.Vals)-1]
	b.fuel(c, pc)
	blk.Vals = append(blk.Vals, j)
	blk.Latch = true
	addEdge(blk, b.blockAt[pc])
}

// fuel emits the back-edge fuel check of the loop whose header is at pc.
func (b *builder) fuel(c *cur, pc int) {
	if b.opts.Conv.Fuel < 0 {
		return
	}
	fuel := b.emit(c, OpFuel, TNone)
	fuel.Reason = ExitFuel
	fuel.PC = pc
	fuel.Entry = true
	fuel.Writes = b.exitWrites(c.blk, pc, nil)
	fuel.Guarded = true
	b.stats.Guards++
}

// jumpTo adds the edge from blk to the block at pc, for the terminator
// just emitted (a jump or a branch arm). A target outside the region is
// an exit; a back edge gets its fuel check: before the jump when the
// terminator is unconditional, else in a latch block of its own on the
// arm, so that the loop's exit arm does not pay for it.
func (b *builder) jumpTo(c *cur, pc int) *Block {
	if !b.inRegion[pc] {
		eb := b.f.newBlock(pc)
		eb.sealed = true
		addEdge(c.blk, eb)
		ec := &cur{blk: eb, in: c.in}
		b.exitTo(ec, pc, ExitEnd)
		return eb
	}
	t := b.blockAt[pc]
	if t == nil {
		panic(fmt.Sprintf("jit/opt: no block at pc %d", pc))
	}
	if b.headers[pc] && b.isBackEdge(c.in.pc, pc) {
		term := c.blk.Vals[len(c.blk.Vals)-1]
		if term.Op == OpJump {
			c.blk.Vals = c.blk.Vals[:len(c.blk.Vals)-1]
			b.fuel(c, pc)
			c.blk.Vals = append(c.blk.Vals, term)
			c.blk.Latch = true
			addEdge(c.blk, t)
			return t
		}
		lb := b.f.newBlock(pc)
		lb.sealed = true
		lb.Latch = true
		addEdge(c.blk, lb)
		lc := &cur{blk: lb, in: c.in}
		b.fuel(lc, pc)
		b.emit(lc, OpJump, TNone)
		addEdge(lb, t)
		return lb
	}
	addEdge(c.blk, t)
	return t
}

// isBackEdge reports whether the edge from pc to target is a loop back
// edge of the function.
func (b *builder) isBackEdge(pc, target int) bool {
	if b.loopCache == nil {
		b.loopCache = b.g.loops()
	}
	for _, l := range b.loopCache {
		if b.g.ins[l.header].pc == target {
			if b.g.ins[l.latch].pc == pc {
				return true
			}
			for _, i := range l.body {
				if b.g.ins[i].pc == pc {
					for _, s := range b.g.succ[i] {
						if s == l.header {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

// branch ends blk with a conditional branch on cond: taken to tpc, not
// taken to fpc.
func (b *builder) branch(c *cur, cond *Value, tpc, fpc int) {
	br := b.emit(c, OpBranch, TNone, cond)
	_ = br
	blk := c.blk
	// Successor order: [0] taken, [1] not taken. jumpTo appends edges in
	// call order.
	tb := b.jumpTo(c, tpc)
	fb := b.jumpTo(c, fpc)
	_ = tb
	_ = fb
	if len(blk.Succs) != 2 {
		panic("jit/opt: branch without two successors")
	}
}
