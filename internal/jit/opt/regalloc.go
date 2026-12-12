package opt

import "sort"

// Linear-scan register allocation over the IR in block order. Every
// typed value (int32, bool, object, ptr in general registers; double in
// floating-point registers) gets an interval from its definition to its
// last use; values live across a back edge extend to the latch. The
// allocator assigns the target's free registers and spills, to a frame
// slot or a scratch word, what does not fit.
//
// Spill locations: every spilled value goes to a scratch word of the
// context (Conv.Scratch), never to a frame slot: a frame slot may be
// redefined by another value while the spilled one is still live through
// a Move that shared it. Scratch words hold no pointer the collector
// must see: native code is never a safe point and every exit writes the
// live values back into frame slots before Go runs. Boxed values (TAny)
// never occupy a machine register; they are their slot. Constants are
// not allocated either: the emitter materializes them at their uses.

// location is where a value lives after allocation.
type location struct {
	kind locKind
	reg  uint8 // machine register (GPR or FPR number by target)
	slot int32 // frame register (locSlot) or scratch word (locScratch)
}

type locKind uint8

const (
	locNone    locKind = iota
	locGPR             // a general register
	locFPR             // a floating-point register
	locSlot            // the frame slot of register slot, boxed
	locScratch         // scratch word slot of the context
)

// interval is a live range in instruction positions.
type interval struct {
	start, end int
	// uses are the positions of the value's uses, for spill decisions.
	uses []int
}

// targetRegs describes a target's allocatable registers: the macro-
// assembler's registers less the emitter's scratch (allocatableRegs),
// as abstract masm register numbers.
type targetRegs struct {
	gprs []uint8 // allocatable general registers, preferred first
	fprs []uint8
}

// number assigns positions: each value gets 2 positions (its inputs are
// read at the even one, its output defined at the odd one), blocks in
// order.
func (f *Func) number() {
	pos := 0
	for _, blk := range f.Blocks {
		blk.order = pos
		for _, v := range blk.Vals {
			v.interval = interval{start: pos + 1, end: pos + 1}
			pos += 2
		}
	}
}

// liveIntervals computes the intervals: a value lives from its definition
// to its last use; a use inside a loop the definition is outside of
// extends the value to the end of the loop (its latch), so that it stays
// allocated across the back edge. Block parameters live from their block's
// start; their arguments live to the end of the predecessor.
func (f *Func) liveIntervals() []loopExt {
	f.number()
	// Loop extents: the blocks of a loop are contiguous from its header
	// (layout), so a loop spans the header's start to the end of its
	// last block.
	var loops []loopExt
	for _, l := range f.loops {
		start, end := l.header.order, l.header.order
		for blk := range l.blocks {
			if e := blk.order + 2*len(blk.Vals); e > end {
				end = e
			}
		}
		loops = append(loops, loopExt{start, end})
	}
	// extend makes v live at pos; a real use (a read of the register,
	// as opposed to an exit's write-back, which reads a spilled value as
	// well) is recorded for the spill decisions.
	extend := func(v *Value, pos int, use bool) {
		if pos > v.interval.end {
			v.interval.end = pos
		}
		if pos < v.interval.start {
			v.interval.start = pos
		}
		if use {
			v.interval.uses = append(v.interval.uses, pos)
		}
	}
	for _, blk := range f.Blocks {
		for _, v := range blk.Vals {
			use := v.interval.start - 1
			for i, a := range v.Args {
				if a == nil || a.Type == TAny || a.Type == TNone {
					continue
				}
				if v.Op == OpParam {
					// Read at the end of predecessor i.
					p := blk.Preds[i]
					extend(a, p.order+2*len(p.Vals), true)
					continue
				}
				extend(a, use, true)
			}
			for _, w := range v.Writes {
				// The values an exit of v writes back must survive v's
				// own definition: a guarded operation may write its
				// result before it branches, so the result must not land
				// on a register a written-back value still needs.
				extend(w.Val, v.interval.start, false)
			}
		}
		for _, p := range blk.Params {
			// One past the block's start, where the edge moves read the
			// arguments: an argument whose last use is that move is free
			// when the parameter is allocated, so the parameter can take
			// its register and the edge needs no move.
			p.interval.start = blk.order + 1
		}
	}
	// Loop extension: a value defined before a loop and used inside it
	// lives through the whole loop.
	for _, blk := range f.Blocks {
		for _, v := range blk.Vals {
			if v.Type == TAny || v.Type == TNone {
				continue
			}
			for _, l := range loops {
				if v.interval.start < l.start && v.interval.end > l.start && v.interval.end < l.end {
					v.interval.end = l.end
				}
			}
		}
	}
	return loops
}

// loopExt is the extent of a loop in instruction positions.
type loopExt struct{ start, end int }

// nextUse returns the position of the first use of v after pos; with
// no use left in block order, the distance to its first use on the next
// iteration of the innermost loop v lives through (the loop's length
// added), or the end of its interval.
func nextUse(v *Value, pos int, loops []loopExt) int {
	first := -1
	for _, u := range v.interval.uses {
		if u > pos {
			return u
		}
		if first < 0 || u < first {
			first = u
		}
	}
	for _, l := range loops {
		if pos >= l.start && pos < l.end && v.interval.end >= l.end && first >= l.start {
			return first + (l.end - l.start)
		}
	}
	return v.interval.end + 1
}

// allocate assigns locations from the registers in tr.
func (f *Func) allocate(tr targetRegs) {
	loops := f.liveIntervals()
	var vals []*Value
	for _, blk := range f.Blocks {
		for _, v := range blk.Vals {
			if v.Type == TAny || v.Type == TNone || v.Type == TUnknown {
				if v.Type == TAny && v.Reg >= 0 {
					v.loc = location{kind: locSlot, slot: int32(v.Reg)}
				}
				continue
			}
			if v.Op == OpConstI || v.Op == OpConstD || v.uses == 0 {
				continue
			}
			vals = append(vals, v)
		}
	}
	sort.SliceStable(vals, func(i, j int) bool { return vals[i].interval.start < vals[j].interval.start })
	// Hints: a block parameter and its arguments share a register when
	// possible, so that the back edge needs no moves. Simple approach:
	// allocate parameters first among values starting at the same
	// position, and try the parameter's register for each argument
	// (and vice versa) when free.
	type active struct {
		v   *Value
		reg uint8
	}
	var gActive, fActive []active
	gFree := map[uint8]bool{}
	fFree := map[uint8]bool{}
	for _, r := range tr.gprs {
		gFree[r] = true
	}
	for _, r := range tr.fprs {
		fFree[r] = true
	}
	nextScratch := int32(0)
	expire := func(act []active, free map[uint8]bool, pos int) []active {
		out := act[:0]
		for _, a := range act {
			if a.v.interval.end < pos {
				free[a.reg] = true
				continue
			}
			out = append(out, a)
		}
		return out
	}
	hint := func(v *Value) (uint8, bool) {
		// A parameter: one of its arguments' registers, if allocated.
		if v.Op == OpParam {
			for _, a := range v.Args {
				if a != v && (a.loc.kind == locGPR || a.loc.kind == locFPR) {
					return a.loc.reg, true
				}
			}
		}
		// An argument of a parameter: the parameter's register.
		for _, blk := range f.Blocks {
			for _, p := range blk.Params {
				if p.loc.kind == locNone {
					continue
				}
				for _, a := range p.Args {
					if a == v {
						return p.loc.reg, true
					}
				}
			}
		}
		return 0, false
	}
	spill := func(v *Value) {
		v.loc = location{kind: locScratch, slot: nextScratch}
		nextScratch++
	}
	for _, v := range vals {
		pos := v.interval.start
		gActive = expire(gActive, gFree, pos)
		fActive = expire(fActive, fFree, pos)
		fp := v.Type == TDouble
		free, act, order := gFree, &gActive, tr.gprs
		kind := locGPR
		if fp {
			free, act, order = fFree, &fActive, tr.fprs
			kind = locFPR
		}
		var reg uint8
		found := false
		if h, ok := hint(v); ok && free[h] {
			reg, found = h, true
		} else {
			for _, r := range order {
				if free[r] {
					reg, found = r, true
					break
				}
			}
		}
		if !found {
			// Spill the value whose next use is farthest: one of the
			// active ones (not a block parameter: its register is what
			// the edge moves target) or v itself. A value with no use
			// left in block order but live to the end of a loop is used
			// again on the next iteration: its next use is its first
			// use in the loop, one loop length away.
			far := -1
			farUse := nextUse(v, pos, loops)
			for i, a := range *act {
				if a.v.Op == OpParam {
					continue
				}
				if u := nextUse(a.v, pos, loops); u > farUse {
					far, farUse = i, u
				}
			}
			if far >= 0 {
				sv := (*act)[far]
				spill(sv.v)
				reg = sv.reg
				*act = append((*act)[:far], (*act)[far+1:]...)
				found = true
			} else {
				spill(v)
				continue
			}
		}
		free[reg] = false
		v.loc = location{kind: kind, reg: reg}
		*act = append(*act, active{v, reg})
	}
	f.scratchWords = nextScratch
}
