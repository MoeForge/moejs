package opt

import (
	"strings"
	"testing"
)

// mergeIR builds small IRs by hand for mergeRegion's rules.
type mergeIR struct {
	f *Func
}

func newMergeIR() *mergeIR {
	f := &Func{}
	e := f.newBlock(-1)
	f.Entry = e
	return &mergeIR{f: f}
}

func (m *mergeIR) add(b *Block, op IROp, t Type, args ...*Value) *Value {
	v := m.f.newValue(b, op, t, args...)
	b.Vals = append(b.Vals, v)
	return v
}

// guard emits an IC guard of the property prop on o (a store's when st).
func (m *mergeIR) guard(b *Block, o *Value, prop int32, st bool) *Value {
	g := m.add(b, OpICGuard, TPtr, o)
	g.prop = prop
	g.Guarded = true
	if st {
		g.Bits = 1
	}
	return g
}

func (m *mergeIR) load(b *Block, o, g *Value) *Value {
	v := m.add(b, OpLoadPropI, TInt32, o, g)
	v.Guarded = true
	return v
}

func (m *mergeIR) store(b *Block, o, g, x *Value) *Value {
	v := m.add(b, OpStorePropI, TNone, o, g, x)
	v.Guarded = true
	return v
}

func has(b *Block, v *Value) bool { return hasValue(b.Vals, v) }

// TestMergeRules checks what mergeRegion merges and what it keeps, one
// rule each, on IR built by hand.
func TestMergeRules(t *testing.T) {
	// Straight line: o.p, o.q, store o.q, then o.p and o.q again; a call;
	// o.p again.
	t.Run("kills", func(t *testing.T) {
		m := newMergeIR()
		b := m.f.Entry
		o := m.add(b, OpThisObj, TObject)
		x := m.add(b, OpConstI, TInt32)
		g1 := m.guard(b, o, 1, false)
		l1 := m.load(b, o, g1)
		g2 := m.guard(b, o, 2, false)
		l2 := m.load(b, o, g2)
		gs := m.guard(b, o, 2, true) // a store's guard after a load's: kept
		m.store(b, o, gs, x)
		g3 := m.guard(b, o, 1, false) // merges into g1
		l3 := m.load(b, o, g3)        // p not stored: merges into l1
		g4 := m.guard(b, o, 2, false) // merges (into g2)
		l4 := m.load(b, o, g4)        // q stored: kept
		m.add(b, OpCall, TAny)
		g5 := m.guard(b, o, 1, false) // after the call: kept
		l5 := m.load(b, o, g5)
		var st Stats
		mergeRegion(m.f, &st)
		for _, c := range []struct {
			v    *Value
			keep bool
			what string
		}{
			{g1, true, "the first guard"}, {l1, true, "the first load"}, {g2, true, "o.q's guard"}, {l2, true, "o.q's load"},
			{gs, true, "a store's guard after a load's"},
			{g3, false, "a second guard of o.p"}, {l3, false, "a load of o.p after a store of o.q"},
			{g4, false, "a second guard of o.q"}, {l4, true, "a load of o.q after a store of o.q"},
			{g5, true, "a guard after a call"}, {l5, true, "a load after a call"},
		} {
			if has(b, c.v) != c.keep {
				t.Errorf("%s: kept %v, want %v\n%s", c.what, has(b, c.v), c.keep, m.f)
			}
		}
		if st.Merged != 3 {
			t.Errorf("Merged = %d, want 3\n%s", st.Merged, m.f)
		}
	})

	// Aliasing: a store of o2.p kills the loads of p on o (o2 may be o),
	// not the guards (a store keeps every shape).
	t.Run("alias", func(t *testing.T) {
		m := newMergeIR()
		b := m.f.Entry
		o := m.add(b, OpThisObj, TObject)
		s := m.add(b, OpLoadSlot, TAny)
		o2 := m.add(b, OpUnboxObj, TObject, s)
		x := m.add(b, OpConstI, TInt32)
		g1 := m.guard(b, o, 1, false)
		l1 := m.load(b, o, g1)
		gs := m.guard(b, o2, 1, true)
		m.store(b, o2, gs, x)
		g2 := m.guard(b, o, 1, false)
		l2 := m.load(b, o, g2)
		mergeRegion(m.f, &Stats{})
		if has(b, g2) || !has(b, l2) || !has(b, l1) {
			t.Errorf("want the guard merged, the load kept\n%s", m.f)
		}
	})

	// Across blocks: what the entry computes reaches the join of a
	// diamond. A guard on each arm does not: they are two values, and
	// merging them would take a block parameter, which the pass does not
	// place (Richards' guards are in the blocks that dominate the arms).
	t.Run("join", func(t *testing.T) {
		for _, both := range []bool{true, false} {
			m := newMergeIR()
			e := m.f.Entry
			o := m.add(e, OpThisObj, TObject)
			c := m.add(e, OpConstI, TInt32)
			g0 := m.guard(e, o, 7, false)
			m.load(e, o, g0)
			m.add(e, OpBranch, TNone, c)
			l, r, j := m.f.newBlock(1), m.f.newBlock(2), m.f.newBlock(3)
			addEdge(e, l)
			addEdge(e, r)
			addEdge(l, j)
			addEdge(r, j)
			gl := m.guard(l, o, 1, false)
			m.load(l, o, gl)
			m.add(l, OpJump, TNone)
			if both {
				gr := m.guard(r, o, 1, false)
				m.load(r, o, gr)
			}
			m.add(r, OpJump, TNone)
			gj := m.guard(j, o, 1, false)
			lj := m.load(j, o, gj)
			gj0 := m.guard(j, o, 7, false) // the entry's: every path
			mergeRegion(m.f, &Stats{})
			if !has(j, gj) || !has(j, lj) {
				t.Errorf("both arms %v: join's guard kept %v, load kept %v\n%s", both, has(j, gj), has(j, lj), m.f)
			}
			if has(j, gj0) {
				t.Errorf("the entry's guard does not reach the join\n%s", m.f)
			}
		}
	})

	// A loop: the header's guard merges into the entry's when the back
	// edge brings it too, and the body's into the header's; a call in
	// the body before its guard keeps both.
	t.Run("loop", func(t *testing.T) {
		for _, call := range []bool{false, true} {
			m := newMergeIR()
			e := m.f.Entry
			o := m.add(e, OpThisObj, TObject)
			g0 := m.guard(e, o, 1, false)
			m.add(e, OpJump, TNone)
			h, body := m.f.newBlock(1), m.f.newBlock(2)
			addEdge(e, h)
			addEdge(h, body)
			addEdge(body, h)
			gh := m.guard(h, o, 1, false)
			m.add(h, OpJump, TNone)
			if call {
				m.add(body, OpCall, TAny)
			}
			gb := m.guard(body, o, 1, false)
			m.add(body, OpJump, TNone)
			mergeRegion(m.f, &Stats{})
			if has(h, gh) != call || has(body, gb) != call || !has(e, g0) {
				t.Errorf("call %v: header's guard kept %v, body's %v; want %v\n%s", call, has(h, gh), has(body, gb), call, m.f)
			}
		}
	})

	// A load's guard does not serve a store (its holder may be a
	// prototype); a store's serves a load.
	t.Run("store guard", func(t *testing.T) {
		m := newMergeIR()
		b := m.f.Entry
		o := m.add(b, OpThisObj, TObject)
		x := m.add(b, OpConstI, TInt32)
		g1 := m.guard(b, o, 1, false)
		m.load(b, o, g1)
		gs := m.guard(b, o, 1, true)
		m.store(b, o, gs, x)
		gs2 := m.guard(b, o, 2, true)
		m.store(b, o, gs2, x)
		g2 := m.guard(b, o, 2, false)
		m.load(b, o, g2)
		mergeRegion(m.f, &Stats{})
		if !has(b, gs) || has(b, g2) {
			t.Errorf("want the store's guard kept, the load's after a store's merged\n%s", m.f)
		}
	})

	// The global object read twice: one object, the guards merge.
	t.Run("global", func(t *testing.T) {
		m := newMergeIR()
		b := m.f.Entry
		g1o := m.add(b, OpGlobal, TObject)
		g1 := m.guard(b, g1o, 1, false)
		m.load(b, g1o, g1)
		g2o := m.add(b, OpGlobal, TObject)
		g2 := m.guard(b, g2o, 1, false)
		m.load(b, g2o, g2)
		mergeRegion(m.f, &Stats{})
		if has(b, g2) {
			t.Errorf("want the second global guard merged\n%s", m.f)
		}
	})

	// An environment store kills the loads of its slot in every
	// environment, not of other slots.
	t.Run("env", func(t *testing.T) {
		m := newMergeIR()
		b := m.f.Entry
		e0 := m.add(b, OpEnv, TPtr)
		x := m.add(b, OpConstI, TInt32)
		la := m.add(b, OpLoadEnvI, TInt32, e0)
		la.Imm = 1
		lb := m.add(b, OpLoadEnvI, TInt32, e0)
		lb.Imm = 2
		e1 := m.add(b, OpEnv, TPtr)
		e1.Imm = 1
		st := m.add(b, OpStoreEnvI, TNone, e1, x)
		st.Imm = 1
		la2 := m.add(b, OpLoadEnvI, TInt32, e0)
		la2.Imm = 1
		lb2 := m.add(b, OpLoadEnvI, TInt32, e0)
		lb2.Imm = 2
		mergeRegion(m.f, &Stats{})
		if !has(b, la2) || has(b, lb2) {
			t.Errorf("want slot 1's second load kept, slot 2's merged\n%s", m.f)
		}
	})

	// An op the pass does not know kills everything.
	t.Run("unknown op", func(t *testing.T) {
		m := newMergeIR()
		b := m.f.Entry
		o := m.add(b, OpThisObj, TObject)
		g1 := m.guard(b, o, 1, false)
		m.load(b, o, g1)
		m.add(b, IROp(250), TNone)
		g2 := m.guard(b, o, 1, false)
		mergeRegion(m.f, &Stats{})
		if !has(b, g2) {
			t.Errorf("an unknown op must kill\n%s", m.f)
		}
		if effectOf(&Value{Op: OpCall}) != effAll {
			t.Error("a call must kill everything")
		}
	})
}

// TestMergeEffectsComplete fails when an IR op is added without a place
// in effectOf: every op from OpParam to the last is placed or a kill by
// choice (OpCall).
func TestMergeEffectsComplete(t *testing.T) {
	for op := OpParam; op <= OpGuardSlotK; op++ {
		if strings.HasPrefix(op.String(), "irop(") {
			t.Fatalf("op %d has no name: the IR's op list changed, review effectOf", op)
		}
		g := &Value{Op: OpICGuard, prop: 1}
		if effectOf(&Value{Op: op, Args: []*Value{{}, g, {}}}) == effAll && op != OpCall {
			t.Errorf("%s kills every available value: place it in effectOf", op)
		}
	}
}
