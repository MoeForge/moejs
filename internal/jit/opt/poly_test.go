package opt_test

import (
	"math"
	"testing"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/opt"
	"github.com/MoeForge/moejs/internal/jit/opt/exectest"
)

// polyConv is the test session's opt.PolyConv (exectest's model).
func polyConv() opt.PolyConv {
	return opt.PolyConv{
		Supported: true,
		RealmLazy: exectest.OffRealmLazy, LazyPoly: exectest.OffLazyPoly,
		TableSlots: exectest.OffPolySlots, TableWays: exectest.OffPolyWays,
		SlotSize: exectest.PolySlotSize, SlotSite: exectest.OffSlotSite, SlotWay: exectest.OffSlotWay,
		ICSize: exectest.PolyICSize, Ways: exectest.PolyWays,
		W: exectest.OffPolyW, Hits: exectest.OffPolyHits, Mega: exectest.OffPolyMega,
	}
}

// polyCase is driveI (k1iSrc) over a ring of nodes of two shapes, A and B,
// which lay out id, count and next alike. The site entries of its three
// property accesses (count, count's store, next) hold A; each site's
// polyIC holds B, unless the mode takes something away.
type polyCase struct {
	mode string
	// What the region must do: run to the Ret with no guard exit (hit),
	// or exit at a shape guard at pc exitPC.
	hit    bool
	exitPC int
}

const polyNodes = 64

type polyState struct {
	realm  exectest.PolyRealm
	lazy   exectest.PolyLazy
	table  exectest.PolyTable
	nodes  []exectest.Object
	a, b   *exectest.Shape
	shapeC *exectest.Shape
}

// setup fills s for the mode and returns the state the checks read.
func (c polyCase) setup(t *testing.T, s *exectest.Session, n int) *polyState {
	st := &polyState{a: &exectest.Shape{}, b: &exectest.Shape{}, shapeC: &exectest.Shape{}}
	st.nodes = make([]exectest.Object, polyNodes)
	for i := range st.nodes {
		st.nodes[i].Shape = st.a
		if i%2 == 1 {
			st.nodes[i].Shape = st.b
		}
		st.nodes[i].Flags = 1
		next := exectest.Value{Bits: bitsNull}
		if i+1 < polyNodes {
			next = objVal(&st.nodes[i+1])
		}
		// id is a number no count reaches: a probe that read the wrong
		// slot (an entry it must not take) shows in the counts.
		st.nodes[i].Slots = []exectest.Value{num(1e6 + float64(i)), num(0), next}
	}
	if c.mode == "third" {
		st.nodes[7].Shape = st.shapeC
	}
	s.SetIC([]exectest.ICEntry{
		{Shape: st.a, Epoch: 1, Loc: 1}, // count
		{Shape: st.a, Epoch: 1, Loc: 1}, // count (store)
		{Shape: st.a, Epoch: 1, Loc: 2}, // next
	})
	// Ways 0-2: the three sites' polyICs, with B among other shapes; way
	// 3: a polyIC of B whose entry names id (slot 0), which only a wrong
	// probe would take.
	st.table.Ways = make([]exectest.PolyIC, 4)
	st.table.Slots = make([]exectest.PolySlot, 8)
	locs := []uint32{1, 1, 2}
	for i, loc := range locs {
		w := &st.table.Ways[i]
		w.W[0] = exectest.ICEntry{Shape: &exectest.Shape{}, Epoch: 1, Loc: 0}
		w.W[2] = exectest.ICEntry{Shape: st.b, Epoch: 1, Loc: loc}
		st.table.Slots[(i+1)&7] = exectest.PolySlot{Site: uint32(i + 1), Way: uint32(i)}
	}
	st.table.Ways[3].W[0] = exectest.ICEntry{Shape: st.b, Epoch: 1, Loc: 0}
	switch c.mode {
	case "mega":
		st.table.Ways[0].Mega = true
	case "collision":
		// The site's first slot holds another site (whose polyIC is way
		// 3): the Go probe walks on, the native one exits.
		st.table.Slots[1] = exectest.PolySlot{Site: 9, Way: 3}
	case "epoch":
		st.table.Ways[0].W[2].Epoch = 2
		st.table.Ways[0].W[2].Loc = 0
	case "nolazy":
	case "notable":
		st.lazy.Poly = nil
	}
	if c.mode != "notable" {
		st.lazy.Poly = &st.table
	}
	if c.mode != "nolazy" {
		st.realm.Lazy = &st.lazy
	}
	s.Ctx.Realm = uintptr(unsafe.Pointer(&st.realm))
	s.Frames[0] = objVal(&st.nodes[0])
	s.Frames[1] = num(float64(n))
	return st
}

// check verifies the counts after n steps and the frame's result.
func (st *polyState) check(t *testing.T, s *exectest.Session, fn *bytecode.Function, retPC, n int) {
	t.Helper()
	got := s.Frames[int(bytecode.DecodeA(fn.Code[retPC]))]
	if got.Ptr != nil || math.Float64frombits(got.Bits) != float64(n) {
		t.Fatalf("driveI = %v, want %d", math.Float64frombits(got.Bits), n)
	}
	for i := range st.nodes {
		cnt := st.nodes[i].Slots[1]
		if cnt.Ptr != nil || math.Float64frombits(cnt.Bits) != float64(n/polyNodes) {
			t.Fatalf("node %d count = %v, want %d", i, math.Float64frombits(cnt.Bits), n/polyNodes)
		}
		if id := st.nodes[i].Slots[0]; math.Float64frombits(id.Bits) != 1e6+float64(i) {
			t.Fatalf("node %d id = %v: a probe took the wrong entry", i, math.Float64frombits(id.Bits))
		}
	}
}

func polyRegion(t *testing.T, fn *bytecode.Function, poly bool, force int) (*opt.Region, *exectest.Code) {
	t.Helper()
	o := testOptions()
	if poly {
		o.Conv.Poly = polyConv()
	}
	o.ForceExitAt = force
	o.Dump = true
	return region(t, fn, k1iKernel().fb(fn), o)
}

// TestPolyIC: the IC guards of a region probe their site's polyIC on a
// shape miss (Conv.Poly). With B in each site's polyIC the region walks
// the whole ring without an exit, and each polyIC counts its hits; every
// condition the probe tests (megamorphic, the site not in its first slot,
// an entry of another epoch, no lazy state, no polyTable, a shape in no
// entry) exits at the guard, before any effect, and the baseline (the
// test's interpreter) finishes with the right counts. The refusals use
// entries that would give a wrong count if the probe took them.
func TestPolyIC(t *testing.T) {
	skipNoExec(t)
	fn := compileJS(t, k1iSrc, "driveI")
	const n = 4 * polyNodes * 64
	cases := []polyCase{
		{mode: "hit", hit: true},
		{mode: "mega", exitPC: 3},
		{mode: "collision", exitPC: 3},
		{mode: "epoch", exitPC: 3},
		{mode: "nolazy", exitPC: 3},
		{mode: "notable", exitPC: 3},
		{mode: "third", exitPC: 3},
	}
	for _, c := range cases {
		t.Run(c.mode, func(t *testing.T) {
			r, code := polyRegion(t, fn, true, -1)
			defer code.Free()
			if r.Stats.PolyGuards != 3 {
				t.Fatalf("poly guards %d, want 3\n%s", r.Stats.PolyGuards, r.IR)
			}
			s := exectest.NewSession()
			st := c.setup(t, s, n)
			interpPrologue(t, fn, s, r.EntryPC)
			if c.hit {
				retPC, exits := runToRet(t, fn, s, r, code)
				st.check(t, s, fn, retPC, n)
				if exits != 1 {
					t.Fatalf("%d exits, want the Ret's only", exits)
				}
				for i := 0; i < 3; i++ {
					if h := st.table.Ways[i].Hits; h != n/2 {
						t.Fatalf("polyIC %d: %d hits, want %d", i, h, n/2)
					}
				}
				return
			}
			pc, _, reason, _ := run(s, r, code)
			if pc != c.exitPC || reason != opt.ExitShape {
				t.Fatalf("exit at pc %d reason %s, want pc %d shape; frame:%s", pc, reason, c.exitPC, frameDump(s, int(fn.NumRegs)))
			}
			retPC := interp(t, fn, s, k1iKernel().props, pc, -1)
			st.check(t, s, fn, retPC, n)
		})
	}
	// Without Conv.Poly the guards exit at B, as before.
	t.Run("noconv", func(t *testing.T) {
		r, code := polyRegion(t, fn, false, -1)
		defer code.Free()
		if r.Stats.PolyGuards != 0 {
			t.Fatalf("poly guards %d without Conv.Poly", r.Stats.PolyGuards)
		}
		s := exectest.NewSession()
		st := polyCase{mode: "hit"}.setup(t, s, n)
		interpPrologue(t, fn, s, r.EntryPC)
		pc, _, reason, _ := run(s, r, code)
		if pc != 3 || reason != opt.ExitShape {
			t.Fatalf("exit at pc %d reason %s, want pc 3 shape", pc, reason)
		}
		retPC := interp(t, fn, s, k1iKernel().props, pc, -1)
		st.check(t, s, fn, retPC, n)
	})
}

// TestPolyICForcedExits forces each guard of the polymorphic region in
// turn, with the polyICs serving B, and finishes in the interpreter.
func TestPolyICForcedExits(t *testing.T) {
	skipNoExec(t)
	fn := compileJS(t, k1iSrc, "driveI")
	const n = 4 * polyNodes * 64
	r, code := polyRegion(t, fn, true, -1)
	code.Free()
	for g := 0; g < r.Stats.GuardSites; g++ {
		rg, cg := polyRegion(t, fn, true, g)
		s := exectest.NewSession()
		st := polyCase{mode: "hit"}.setup(t, s, n)
		interpPrologue(t, fn, s, rg.EntryPC)
		pc, entry, reason, index := run(s, rg, cg)
		ex := rg.Exits[index]
		if ex.PC != pc || ex.Entry != entry || ex.Reason != reason {
			t.Fatalf("guard %d: exit %d is %+v, got pc %d entry %v reason %s", g, index, ex, pc, entry, reason)
		}
		retPC := interp(t, fn, s, k1iKernel().props, pc, -1)
		st.check(t, s, fn, retPC, n)
		cg.Free()
	}
	t.Logf("%d forced exits", r.Stats.GuardSites)
}
