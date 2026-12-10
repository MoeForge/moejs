package opt

import "math"

// Range analysis of int32 values. A range is a constant interval
// [lo, hi], optionally with a symbolic upper bound: hi <= sym + off for a
// loop-invariant int32 value sym (a hoisted array length). It drops
// overflow guards whose result provably fits an int32, and bounds guards
// whose index is provably within the length they are checked against.

type irange struct {
	lo, hi int64
	sym    *Value // when not nil, the value is <= sym + off besides <= hi
	off    int64
	known  bool
}

const (
	minI32 = math.MinInt32
	maxI32 = math.MaxInt32
)

func full() irange { return irange{lo: minI32, hi: maxI32, known: true} }

func (r irange) fits() bool { return r.known && r.lo >= minI32 && r.hi <= maxI32 }

func rangeAnalysis(b *builder) {
	f := b.f
	ranges := map[*Value]irange{}
	get := func(v *Value) irange {
		if r, ok := ranges[v]; ok {
			return r
		}
		if v.Type == TInt32 {
			return full()
		}
		return irange{}
	}
	// Loop invariance: a value defined in the entry block, or a constant.
	invariant := func(v *Value) bool {
		return v.Block == f.Entry || v.Op == OpConstI
	}
	// Induction variables: a header param with args (init, p + c).
	type iv struct {
		p    *Value
		step int64
	}
	ivs := map[*Value]iv{}
	for _, blk := range f.Blocks {
		if !blk.Header {
			continue
		}
		for _, p := range blk.Params {
			if p.Type != TInt32 || len(p.Args) != 2 {
				continue
			}
			for _, a := range p.Args {
				if a == p || (a.Op != OpAddI && a.Op != OpSubI) {
					continue
				}
				var step int64
				switch {
				case a.Args[0] == p && a.Args[1].Op == OpConstI:
					step = int64(a.Args[1].Imm)
				case a.Op == OpAddI && a.Args[1] == p && a.Args[0].Op == OpConstI:
					step = int64(a.Args[0].Imm)
				default:
					continue
				}
				if a.Op == OpSubI {
					step = -step
				}
				ivs[p] = iv{p, step}
			}
		}
	}
	// The header's exit condition bounds the IV inside the body: a branch
	// in the header on cmp(p, bound) whose taken (or not taken) side stays
	// in the loop. The loop's blocks are those between the header and
	// its latch in block order (the builder lays loops out contiguously
	// by pc), so "stays in the loop" is: the successor is a region block
	// other than an exit block, at a pc >= the header's.
	inLoop := func(h *Block, s *Block) bool {
		return h.loop != nil && h.loop.blocks[s]
	}
	bound := map[*Value]irange{} // the IV's range inside the body
	for _, blk := range f.Blocks {
		if !blk.Header || len(blk.Vals) == 0 {
			continue
		}
		term := blk.Vals[len(blk.Vals)-1]
		if term.Op != OpBranch || len(blk.Succs) != 2 {
			continue
		}
		cmp := term.Args[0]
		if cmp.Op != OpCmpI || cmp.Imm != 0 {
			continue
		}
		x, y := cmp.Args[0], cmp.Args[1]
		cond := cmp.Cond
		// Normalize to iv on the left.
		if _, ok := ivs[x]; !ok {
			if _, ok := ivs[y]; !ok {
				continue
			}
			x, y = y, x
			cond = [...]Cond{CondEq, CondNe, CondGt, CondGe, CondLt, CondLe}[cond]
		}
		if !invariant(y) {
			continue
		}
		// Which side stays in the loop?
		var holds bool
		switch {
		case inLoop(blk, blk.Succs[0]) && !inLoop(blk, blk.Succs[1]):
			holds = true
		case inLoop(blk, blk.Succs[1]) && !inLoop(blk, blk.Succs[0]):
			holds = false
		default:
			continue
		}
		if !holds {
			cond = cond.negate()
		}
		r := full()
		ry := get(y)
		switch cond {
		case CondLt:
			r.hi = ry.hi - 1
			if y.Op != OpConstI {
				r.sym, r.off = y, -1
			}
		case CondLe:
			r.hi = ry.hi
			if y.Op != OpConstI {
				r.sym, r.off = y, 0
			}
		case CondGt:
			r.lo = ry.lo + 1
		case CondGe:
			r.lo = ry.lo
		default:
			continue
		}
		bound[x] = r
	}
	// Forward propagation in block order, a few rounds.
	for round := 0; round < 3; round++ {
		for _, blk := range f.Blocks {
			for _, v := range blk.Vals {
				if v.Type != TInt32 {
					continue
				}
				var r irange
				switch v.Op {
				case OpConstI:
					r = irange{lo: int64(v.Imm), hi: int64(v.Imm), known: true}
				case OpParam:
					if iv, ok := ivs[v]; ok {
						init := v.Args[0]
						if init == v {
							init = v.Args[1]
						}
						ri := get(init)
						r = full()
						if br, ok := bound[v]; ok {
							// Inside the body the IV is within the bound on
							// the way in; the step moves it one step past at
							// most before the next test.
							r = br
							if iv.step > 0 {
								r.lo = ri.lo
							} else {
								r.hi = ri.hi
								r.sym = nil
							}
						}
						// The value at the header itself may be one step
						// past the bound (the test comes after); the body
						// sees it only after the test, so uses inside the
						// loop get the bounded range through the branch. We
						// keep the bounded range for the param: its uses
						// outside the taken path are after the loop exit.
						ranges[v] = r
						continue
					}
					r = full()
					first := true
					for _, a := range v.Args {
						if a == v {
							continue
						}
						ra := get(a)
						if !ra.known {
							r = full()
							break
						}
						if first {
							r, first = ra, false
							r.sym = nil
						} else {
							r.lo = min(r.lo, ra.lo)
							r.hi = max(r.hi, ra.hi)
						}
					}
				case OpAddI, OpSubI:
					rx, ry := get(v.Args[0]), get(v.Args[1])
					if v.Op == OpAddI {
						r = irange{lo: rx.lo + ry.lo, hi: rx.hi + ry.hi, known: true}
						if rx.sym != nil && ry.lo == ry.hi {
							r.sym, r.off = rx.sym, rx.off+ry.lo
						}
					} else {
						r = irange{lo: rx.lo - ry.hi, hi: rx.hi - ry.lo, known: true}
						if rx.sym != nil && ry.lo == ry.hi {
							r.sym, r.off = rx.sym, rx.off-ry.lo
						}
					}
				case OpMulI:
					rx, ry := get(v.Args[0]), get(v.Args[1])
					c := [4]int64{rx.lo * ry.lo, rx.lo * ry.hi, rx.hi * ry.lo, rx.hi * ry.hi}
					r = irange{lo: c[0], hi: c[0], known: true}
					for _, x := range c[1:] {
						r.lo, r.hi = min(r.lo, x), max(r.hi, x)
					}
				case OpAnd:
					rx, ry := get(v.Args[0]), get(v.Args[1])
					r = full()
					if ry.lo >= 0 {
						r = irange{lo: 0, hi: ry.hi, known: true}
					} else if rx.lo >= 0 {
						r = irange{lo: 0, hi: rx.hi, known: true}
					}
				case OpShr:
					if v.Args[1].Op == OpConstI {
						k := uint(v.Args[1].Imm) & 31
						rx := get(v.Args[0])
						r = irange{lo: rx.lo >> k, hi: rx.hi >> k, known: true}
					} else {
						r = full()
					}
				case OpUShr:
					r = irange{lo: 0, hi: maxI32, known: true}
				case OpElemLen, OpTALen, OpArrayLen:
					r = irange{lo: 0, hi: maxI32, known: true}
				case OpUnboxI, OpD2IX, OpD2I, OpLoadElemI, OpLoadPropI, OpLoadEnvI, OpLoadTA:
					r = full()
					if v.Op == OpLoadTA {
						switch uint8(v.Imm) {
						case ElemInt8:
							r = irange{lo: -128, hi: 127, known: true}
						case ElemUint8, ElemUint8Clamped:
							r = irange{lo: 0, hi: 255, known: true}
						case ElemInt16:
							r = irange{lo: -32768, hi: 32767, known: true}
						case ElemUint16:
							r = irange{lo: 0, hi: 65535, known: true}
						}
					}
				default:
					r = full()
				}
				// Clamp to the int32 range: the value is an int32 once its
				// guard (if any) has passed.
				if r.known {
					r.lo = max(r.lo, minI32)
					r.hi = min(r.hi, maxI32)
				}
				ranges[v] = r
			}
		}
	}
	// Drop guards.
	for _, blk := range f.Blocks {
		for _, v := range blk.Vals {
			if !v.Guarded {
				continue
			}
			switch v.Op {
			case OpAddI, OpSubI:
				rx, ry := get(v.Args[0]), get(v.Args[1])
				var lo, hi int64
				if v.Op == OpAddI {
					lo, hi = rx.lo+ry.lo, rx.hi+ry.hi
				} else {
					lo, hi = rx.lo-ry.hi, rx.hi-ry.lo
				}
				if rx.known && ry.known && lo >= minI32 && hi <= maxI32 {
					v.Guarded = false
					v.Writes = nil
					b.stats.Guards--
				}
			case OpMulI:
				rx, ry := get(v.Args[0]), get(v.Args[1])
				if !rx.known || !ry.known {
					continue
				}
				c := [4]int64{rx.lo * ry.lo, rx.lo * ry.hi, rx.hi * ry.lo, rx.hi * ry.hi}
				lo, hi := c[0], c[0]
				for _, x := range c[1:] {
					lo, hi = min(lo, x), max(hi, x)
				}
				// -0: a zero product of a negative operand. Keep the guard
				// unless both operands are positive or the product cannot
				// be zero.
				noNegZero := rx.lo > 0 && ry.lo > 0 || lo > 0 || hi < 0
				if lo >= minI32 && hi <= maxI32 && noNegZero {
					v.Guarded = false
					v.Writes = nil
					b.stats.Guards--
				}
			case OpCmpI:
				if v.Imm != 1 || v.Reason != ExitBounds {
					continue
				}
				idx, ln := v.Args[0], v.Args[1]
				ri := get(idx)
				if ri.known && ri.lo >= 0 && ri.sym == ln && ri.off <= -1 {
					v.Guarded = false
					v.Writes = nil
					b.stats.Guards--
					b.stats.HoistedBounds++
				}
			}
		}
	}
}
