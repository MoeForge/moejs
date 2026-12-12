package opt

import "math/bits"

// mergeRegion removes, across the whole region, the inline-cache guards
// and the property and environment loads that recompute what an earlier
// instruction on every path to them already has: the guard of the same
// property of the same object (the object's shape has not changed since,
// so the same entry still hits it and gives the same slot), the load of
// the same slot that nothing since may have stored into. cse does the
// same inside a block with exact operands; this pass works on all paths
// (an available-values analysis: what every predecessor has at its end,
// intersected at joins, a loop's header included), and keys an IC guard
// on the property's name rather than its inline-cache entry, so that two
// sites reading one property of one object merge.
//
// What the region does in between decides what survives:
//   - A call (OpCall) may run anything, change any shape, store anything:
//     nothing survives it.
//   - A store of a property (StoreProp*) leaves every shape as it is (it
//     writes an existing slot through a guard of the receiver's shape),
//     so the guards survive; it may store into the slot of any object of
//     the same name (two registers may hold one object), so the loads of
//     that name on every object die. A store of another name writes
//     another slot: a slot belongs to one name of one object (the engine
//     gives each object its own slot storage).
//   - A store into an environment slot kills the loads of that slot in
//     every environment; the elements and typed arrays are other memory
//     than properties and environments.
//   - An allocation from the pool (OpNewLit, OpNewObj) makes an object no
//     one has seen, of a shape that exists already: nothing changes.
//   - Any instruction not listed in mergeEffect kills everything, so that
//     an op added later is safe until it is placed.
//
// The guards that merge keep their meaning: the merged guard's result is
// the slot's address, which depends only on the object, its shape (which
// the earlier guard checked and nothing changed) and the entry's loc for
// that shape. The prototype epoch is the one thing a guard checks that
// does not live in the object: it changes only when a prototype gets a
// property, in the engine, which a region reaches only through a call.
//
// A load guard may take the address from a store's guard (Bits 1: the
// holder is the receiver), never the other way round: a load's guard
// allows a holder up the prototype chain, which a store must not write.
func mergeRegion(f *Func, st *Stats) {
	// A load is keyed on its guard: it merges in the round after its
	// guard did. Each round only removes instructions; four reach the
	// fixed point of every region seen (guard, load, then a guard of the
	// loaded object, its load).
	for round := 0; round < 4; round++ {
		m := newMerger(f)
		if len(m.cands) == 0 {
			return
		}
		m.solve()
		if m.rewrite(st) == 0 {
			return
		}
	}
}

// mkey is what an instruction computes, for the merge.
type mkey struct {
	op    IROp // OpICGuard, OpLoadPropI/D/Obj, OpLoadEnvI/D/Obj
	t     Type
	a0    *Value // the object or the environment (canonical), the guard
	name  int32  // the property (Value.prop), the env slot
	store bool   // a store's guard (holder = receiver)
	extra uint64 // a truncating load (Value.trunc)
}

type merger struct {
	f     *Func
	cands []*Value       // the candidates, by index
	index map[*Value]int // candidate -> index
	keyOf []mkey
	// byName are the candidates that load a property of a name (any
	// object); byEnv those that load an env slot.
	byName map[int32][]int
	byEnv  map[int32][]int
	words  int
	in     map[*Block][]uint64
}

// mergeKey reports whether v is a candidate, and its key; canon maps
// the frame's this, the global object and the environments to the first
// value of each (they are the same object wherever the region reads
// them, so the guards on two of them merge; the values themselves stay:
// one load each, cheaper to compute again than to keep in a register).
func mergeKey(v *Value, canon func(*Value) *Value) (mkey, bool) {
	switch v.Op {
	case OpICGuard:
		if v.prop == 0 || len(v.Args) == 0 {
			return mkey{}, false
		}
		return mkey{op: OpICGuard, t: v.Type, a0: canon(v.Args[0]), name: v.prop, store: v.Bits == 1}, true
	case OpLoadPropI, OpLoadPropD, OpLoadPropObj:
		g := v.Args[1]
		if g.Op != OpICGuard || g.prop == 0 {
			return mkey{}, false
		}
		return mkey{op: v.Op, t: v.Type, a0: g, name: g.prop, extra: boolBit(v.trunc)}, true
	case OpLoadEnvI, OpLoadEnvD, OpLoadEnvObj:
		return mkey{op: v.Op, t: v.Type, a0: canon(v.Args[0]), name: v.Imm, extra: boolBit(v.trunc)}, true
	}
	return mkey{}, false
}

// canonKey is what makes two of the values canon merges the same.
type canonKey struct {
	op  IROp
	a0  *Value
	imm int32
}

func boolBit(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

// mergeEffect is what an instruction that is not a candidate does to the
// available values.
type mergeEffect uint8

const (
	effNone     mergeEffect = iota // computes in registers or frame slots only
	effPropName                    // stores the property v.Args[1].prop (any object)
	effEnvSlot                     // stores env slot v.Imm (any environment)
	effAll                         // may change anything
)

func effectOf(v *Value) mergeEffect {
	switch v.Op {
	case OpParam, OpConstI, OpConstD, OpConstBox, OpLoadSlot, OpUnboxI, OpUnboxD, OpUnboxObj, OpUnboxBool,
		OpBoxI, OpBoxD, OpBoxObj, OpBoxBool, OpCopySlot, OpStoreBox,
		OpI2D, OpD2I, OpD2IX, OpAddI, OpSubI, OpMulI, OpModI, OpNegI, OpAnd, OpOr, OpXor, OpShl, OpShr, OpUShr, OpNot,
		OpAddD, OpSubD, OpMulD, OpDivD, OpNegD, OpCmpI, OpCmpD, OpCmpObj, OpCmpBoxK, OpNotB, OpIsNullish, OpIsUndef,
		OpElemBase, OpElemLen, OpLoadElemI, OpLoadElemD, OpLoadElemBox, OpLoadElemObj,
		OpStoreElemI, OpStoreElemD, OpStoreElemBox, OpArrayLen, OpTABase, OpTALen, OpLoadTA, OpStoreTA,
		OpICGuard, OpLoadPropI, OpLoadPropD, OpLoadPropObj, OpLoadPropBox,
		OpGlobal, OpThisObj, OpThisBox, OpEnv, OpLoadEnvI, OpLoadEnvD, OpLoadEnvObj, OpLoadEnvBox,
		OpJump, OpBranch, OpExit, OpFuel, OpRet, OpReload, OpClobber, OpNewLit, OpNewObj,
		OpCalleeGuard, OpICBase, OpCalleeIs, OpGuardSlotK:
		return effNone
	case OpStorePropI, OpStorePropD, OpStorePropObj, OpStorePropBox:
		if g := v.Args[1]; g.Op == OpICGuard && g.prop != 0 {
			return effPropName
		}
		return effAll
	case OpStoreEnvI, OpStoreEnvD, OpStoreEnvObj, OpStoreEnvBox:
		return effEnvSlot
	}
	return effAll // OpCall, and any op not placed here yet
}

func newMerger(f *Func) *merger {
	m := &merger{f: f, index: map[*Value]int{}, byName: map[int32][]int{}, byEnv: map[int32][]int{}}
	first := map[canonKey]*Value{}
	canon := func(v *Value) *Value {
		var k canonKey
		switch {
		case (v.Op == OpGlobal || v.Op == OpThisObj) && len(v.Args) == 0:
			k = canonKey{op: v.Op}
		case v.Op == OpEnv && len(v.Args) == 0:
			k = canonKey{op: v.Op, imm: v.Imm}
		case v.Op == OpEnv && len(v.Args) == 1:
			k = canonKey{op: v.Op, a0: v.Args[0], imm: v.Imm}
		default:
			return v
		}
		if w, ok := first[k]; ok {
			return w
		}
		first[k] = v
		return v
	}
	for _, blk := range f.Blocks {
		for _, v := range blk.Vals {
			k, ok := mergeKey(v, canon)
			if !ok {
				continue
			}
			i := len(m.cands)
			m.cands = append(m.cands, v)
			m.index[v] = i
			m.keyOf = append(m.keyOf, k)
			switch k.op {
			case OpLoadPropI, OpLoadPropD, OpLoadPropObj:
				m.byName[k.name] = append(m.byName[k.name], i)
			case OpLoadEnvI, OpLoadEnvD, OpLoadEnvObj:
				m.byEnv[k.name] = append(m.byEnv[k.name], i)
			}
		}
	}
	m.words = (len(m.cands) + 63) / 64
	return m
}

// transfer applies blk's instructions to the set s (in place): a
// candidate becomes available, an effect kills.
func (m *merger) transfer(blk *Block, s []uint64) {
	for _, v := range blk.Vals {
		m.step(v, s)
	}
}

func (m *merger) step(v *Value, s []uint64) {
	switch effectOf(v) {
	case effAll:
		clear(s)
		return
	case effPropName:
		for _, i := range m.byName[v.Args[1].prop] {
			s[i/64] &^= 1 << (i % 64)
		}
	case effEnvSlot:
		for _, i := range m.byEnv[v.Imm] {
			s[i/64] &^= 1 << (i % 64)
		}
	}
	if i, ok := m.index[v]; ok {
		s[i/64] |= 1 << (i % 64)
	}
}

// solve computes the candidates available at each block's start: the
// entry has none; elsewhere the intersection of the predecessors' ends,
// from all-available down to the fixed point.
func (m *merger) solve() {
	f := m.f
	m.in = make(map[*Block][]uint64, len(f.Blocks))
	out := make(map[*Block][]uint64, len(f.Blocks))
	// All candidates and no bit past them (find indexes by the bits).
	full := func() []uint64 {
		s := make([]uint64, m.words)
		for i := range s {
			s[i] = ^uint64(0)
		}
		if r := len(m.cands) % 64; r != 0 {
			s[len(s)-1] = 1<<r - 1
		}
		return s
	}
	for _, blk := range f.Blocks {
		if blk == f.Entry {
			m.in[blk] = make([]uint64, m.words)
		} else {
			m.in[blk] = full()
		}
		out[blk] = full()
	}
	tmp := make([]uint64, m.words)
	all := full()
	for changed := true; changed; {
		changed = false
		for _, blk := range f.Blocks {
			in := m.in[blk]
			if blk != f.Entry {
				copy(tmp, all)
				for _, p := range blk.Preds {
					for i, w := range out[p] {
						tmp[i] &= w
					}
				}
				if len(blk.Preds) == 0 {
					clear(tmp)
				}
				copy(in, tmp)
			}
			copy(tmp, in)
			m.transfer(blk, tmp)
			o := out[blk]
			for i := range o {
				if o[i] != tmp[i] {
					copy(o, tmp)
					changed = true
					break
				}
			}
		}
	}
}

// rewrite walks each block from its available set and replaces every
// candidate an available one computes. The candidate replaced first takes
// the place of the later ones, so the pass reaches its fixed point in
// rounds: a load keyed on a guard merges once its guard has.
func (m *merger) rewrite(st *Stats) int {
	f := m.f
	s := make([]uint64, m.words)
	n := 0
	for _, blk := range f.Blocks {
		copy(s, m.in[blk])
		// A copy: replaceUses removes the merged value from blk.Vals, and
		// may simplify a parameter of this block too; every remaining
		// instruction must still take its effect.
		for _, v := range append([]*Value(nil), blk.Vals...) {
			if i, ok := m.index[v]; ok {
				if w := m.find(i, s); w != nil {
					n++
					st.Merged++
					if v.Guarded {
						st.Guards--
					}
					f.replaceUses(v, w)
					delete(m.index, v)
					continue
				}
			}
			m.step(v, s)
		}
	}
	return n
}

// find returns an available candidate that computes what candidate i
// does (nil when none).
func (m *merger) find(i int, s []uint64) *Value {
	k := m.keyOf[i]
	for w, word := range s {
		for word != 0 {
			b := bits.TrailingZeros64(word)
			word &^= 1 << b
			j := w*64 + b
			if j == i || j >= len(m.cands) {
				continue
			}
			if m.same(k, m.keyOf[j]) {
				c := m.cands[j]
				if _, live := m.index[c]; live {
					return c
				}
			}
		}
	}
	return nil
}

// same reports whether an available candidate of key a computes what one
// of key want does.
func (m *merger) same(want, a mkey) bool {
	if want.op != a.op || want.t != a.t || want.name != a.name || want.extra != a.extra {
		return false
	}
	if want.op == OpICGuard {
		// A store's guard serves a load (the receiver is the holder);
		// a load's guard does not serve a store.
		if want.store && !a.store {
			return false
		}
		return want.a0 == a.a0
	}
	return want.a0 == a.a0
}
