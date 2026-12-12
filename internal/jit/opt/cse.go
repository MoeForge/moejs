package opt

// cse removes, inside each block, the instructions that recompute a value
// an earlier instruction of the block already has: pure arithmetic, bounds
// checks and other guards on the same operands (the earlier guard passed,
// so the later one would), and loads of the same element or property that
// no store or call in between may have changed. The block is the unit, so
// the earlier instruction always dominates the later one.
//
// It also marks the stores of a number into an element (StoreElemI/D)
// whose old value is known to be a number: the element was loaded as a
// number, or stored as one, earlier in the block with nothing in between
// that could store a pointer or a hole there. Such a store needs neither
// the hole test nor the barrier test (Value.Bits = storeKnownScalar).
func cse(f *Func) {
	type key struct {
		op         IROp
		t          Type
		a0, a1, a2 *Value
		imm        int32
		bits       uint64
		cond       Cond
		guarded    bool
	}
	type elemKey struct{ base, idx *Value }
	for _, blk := range f.Blocks {
		seen := map[key]*Value{}
		scalar := map[elemKey]bool{}
		var drop []*Value
		killMemory := func() {
			for k := range seen {
				if isMemoryRead(k.op) {
					delete(seen, k)
				}
			}
		}
		for _, v := range blk.Vals {
			switch {
			case v.Op == OpCall:
				// The callee may change anything: shapes, elements,
				// classes and flags of objects.
				seen = map[key]*Value{}
				scalar = map[elemKey]bool{}
				continue
			case isStore(v.Op):
				killMemory()
				switch v.Op {
				case OpStoreElemI, OpStoreElemD:
					k := elemKey{v.Args[0], v.Args[1]}
					if scalar[k] {
						v.Bits = storeKnownScalar
						v.Guarded = false
						v.Writes = nil
					}
					scalar[k] = true
				case OpStorePropI, OpStorePropD, OpStoreTA, OpStoreEnvI, OpStoreEnvD:
					// A number stored anywhere leaves every known
					// number element a number.
				default:
					scalar = map[elemKey]bool{}
				}
				continue
			}
			if !cseable(v.Op) {
				continue
			}
			k := key{op: v.Op, t: v.Type, imm: v.Imm, bits: v.Bits, cond: v.Cond, guarded: v.Guarded}
			if len(v.Args) > 3 {
				continue
			}
			for i, a := range v.Args {
				switch i {
				case 0:
					k.a0 = a
				case 1:
					k.a1 = a
				case 2:
					k.a2 = a
				}
			}
			if v.Op == OpLoadElemI || v.Op == OpLoadElemD {
				scalar[elemKey{v.Args[0], v.Args[1]}] = true
			}
			if w, ok := seen[k]; ok && w.Type == v.Type {
				drop = append(drop, v)
				f.replaceUses(v, w)
				continue
			}
			seen[k] = v
		}
		_ = drop
	}
}

// storeKnownScalar is the Bits of a StoreElemI/D whose old element is
// known to be a number (cse).
const storeKnownScalar = 1

// cseable reports whether two instructions of op with the same operands
// compute the same value, so that the later may be dropped.
func cseable(op IROp) bool {
	switch op {
	case OpAddI, OpSubI, OpMulI, OpAnd, OpOr, OpXor, OpShl, OpShr, OpUShr, OpNot, OpNegI,
		OpI2D, OpD2I, OpD2IX, OpAddD, OpSubD, OpMulD, OpDivD, OpNegD,
		OpCmpI, OpCmpD, OpCmpObj, OpNotB,
		OpElemBase, OpElemLen, OpArrayLen, OpTABase, OpTALen, OpICGuard, OpEnv, OpGlobal, OpCalleeGuard, OpICBase:
		return true
	}
	return isMemoryRead(op)
}

// isMemoryRead reports whether op reads memory a store may change.
func isMemoryRead(op IROp) bool {
	switch op {
	case OpLoadElemI, OpLoadElemD, OpLoadElemObj, OpLoadTA, OpLoadPropI, OpLoadPropD, OpLoadPropObj, OpLoadEnvI, OpLoadEnvD, OpLoadEnvObj:
		return true
	}
	return false
}

// isStore reports whether op writes memory other than frame slots.
func isStore(op IROp) bool {
	switch op {
	case OpStoreElemI, OpStoreElemD, OpStoreElemBox, OpStoreTA, OpStorePropI, OpStorePropD, OpStorePropObj, OpStorePropBox,
		OpStoreEnvI, OpStoreEnvD, OpStoreEnvObj, OpStoreEnvBox:
		return true
	}
	return false
}
