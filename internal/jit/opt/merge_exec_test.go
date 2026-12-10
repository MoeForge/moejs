package opt_test

import (
	"math"
	"os"
	"testing"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/opt"
	"github.com/MoeForge/moejs/internal/jit/opt/exectest"
)

// mergeSrc is a Richards-shaped loop: this.cur is read in several blocks,
// a store of another property (this.id) and of one through another
// register (q.n, q === this.cur) sit between the reads. aliasSrc stores
// through one register what the loop reads through another.
const mergeSrc = `
function sched(n) {
  var s = 0, k = 0;
  while (k < n) {
    var c = this.cur;
    if (c.v > 2) { s = s + c.v; } else { s = s - 1; }
    this.id = c.v;
    var q = this.cur;
    q.n = q.n + 1;
    s = s + this.cur.n;
    this.cur = c.next;
    k = k + 1;
  }
  return s;
}
function alias(a, b, n) {
  var s = 0;
  for (var i = 0; i < n; i++) {
    s = s + a.x;
    if (i > 2) { b.x = i; }
    s = s + a.x;
  }
  return s;
}`

func TestMergeDis(t *testing.T) {
	if os.Getenv("MOEJS_JIT_OPT_DIS") == "" {
		t.Skip("set MOEJS_JIT_OPT_DIS=1")
	}
	for _, name := range []string{"sched", "alias"} {
		t.Log(bytecode.Disassemble(compileJS(t, mergeSrc, name)))
	}
}

// propFeedback gives every GetProp and SetProp object operands, the
// GetProps of the names in objs object results and the others int32
// ones; every other register int32.
func propFeedback(objs ...string) func(fn *bytecode.Function) *feedback {
	return func(fn *bytecode.Function) *feedback {
		kinds := map[int]opt.Kinds{}
		for r := 0; r < int(fn.NumRegs); r++ {
			kinds[r] = opt.KInt32
		}
		result := map[int]opt.Kinds{}
		ops := map[int][2]opt.Kinds{}
		for pc := 0; pc < len(fn.Code); pc += 1 + bytecode.DecodeOp(fn.Code[pc]).ExtraWords() {
			switch op := bytecode.DecodeOp(fn.Code[pc]); op {
			case bytecode.GetProp, bytecode.SetProp:
				ops[pc] = [2]opt.Kinds{opt.KObject, 0}
				if op == bytecode.SetProp {
					break
				}
				name := fn.Consts[fn.Code[pc+1]&0xFFFF].Str
				result[pc] = opt.KInt32
				for _, o := range objs {
					if o == name {
						result[pc] = opt.KObject
					}
				}
			}
		}
		return &feedback{fn: fn, kinds: kinds, result: result, ops: ops, edges: 100000}
	}
}

// propICs fills the function's inline caches: every GetProp and SetProp
// hits shape at the slot pr gives its name.
func propICs(s *exectest.Session, fn *bytecode.Function, shape *exectest.Shape, pr props) {
	ics := make([]exectest.ICEntry, fn.ICCount)
	for pc := 0; pc < len(fn.Code); pc += 1 + bytecode.DecodeOp(fn.Code[pc]).ExtraWords() {
		switch bytecode.DecodeOp(fn.Code[pc]) {
		case bytecode.GetProp, bytecode.SetProp:
			x := fn.Code[pc+1]
			ics[x>>16] = exectest.ICEntry{Shape: shape, Epoch: 1, Loc: uint32(pr[fn.Consts[x&0xFFFF].Str])}
		}
	}
	s.SetIC(ics)
}

// schedGo is sched on Go values: the reference.
type schedNode struct {
	v, n float64
	next int
}

func schedGo(nodes []schedNode, cur, n int) (s float64, id float64, end int) {
	for k := 0; k < n; k++ {
		c := cur
		if nodes[c].v > 2 {
			s += nodes[c].v
		} else {
			s--
		}
		id = nodes[c].v
		nodes[cur].n++
		s += nodes[cur].n
		cur = nodes[c].next
	}
	return s, id, cur
}

func schedKernel() kernel {
	// The scheduler object (this): cur 0, id 1; the nodes: v 0, n 1,
	// next 2. One shape for all, as the interpreter's props are one map.
	pr := props{"cur": 0, "id": 1, "v": 0, "n": 1, "next": 2}
	return kernel{
		name: "sched", src: mergeSrc, fn: "sched", props: pr,
		fb: propFeedback("cur", "next"),
		setup: func(t *testing.T, s *exectest.Session) func(*testing.T, *exectest.Session, int) {
			const M, N = 7, 5000
			shape := &exectest.Shape{}
			nodes := make([]exectest.Object, M)
			ref := make([]schedNode, M)
			for i := range nodes {
				ref[i] = schedNode{v: float64(i % 5), n: float64(i), next: (i + 3) % M}
			}
			for i := range nodes {
				nodes[i].Shape = shape
				nodes[i].Flags = 1
				nodes[i].Slots = []exectest.Value{num(ref[i].v), num(ref[i].n), objVal(&nodes[ref[i].next])}
			}
			// A third slot, so that the scheduler takes the nodes' shape.
			sch := &exectest.Object{Shape: shape, Flags: 1, Slots: []exectest.Value{objVal(&nodes[0]), num(0), num(0)}}
			propICs(s, curFn, shape, pr)
			s.Rec.This = objVal(sch)
			s.Frames[0] = num(N)
			want, wantID, wantCur := schedGo(ref, 0, N)
			return func(t *testing.T, s *exectest.Session, retPC int) {
				gotV := s.Frames[int(bytecode.DecodeA(curFunc(t).Code[retPC]))]
				if gotV.Ptr != nil || math.Float64frombits(gotV.Bits) != want {
					t.Fatalf("sched = %v, want %v", math.Float64frombits(gotV.Bits), want)
				}
				if id := math.Float64frombits(sch.Slots[1].Bits); id != wantID {
					t.Fatalf("this.id = %v, want %v", id, wantID)
				}
				if sch.Slots[0].Ptr != (objVal(&nodes[wantCur])).Ptr {
					t.Fatalf("this.cur is not node %d", wantCur)
				}
				for i := range nodes {
					if n := math.Float64frombits(nodes[i].Slots[1].Bits); n != ref[i].n {
						t.Fatalf("node %d n = %v, want %v", i, n, ref[i].n)
					}
				}
			}
		},
	}
}

// aliasKernel runs alias(o, o, n): the store of b.x writes the property
// the loop reads as a.x. A merge that kept a.x's first load past the
// store would add the old value.
func aliasKernel(same bool) kernel {
	pr := props{"x": 0}
	name := "alias"
	if !same {
		name = "alias2"
	}
	return kernel{
		name: name, src: mergeSrc, fn: "alias", props: pr,
		fb: propFeedback(),
		setup: func(t *testing.T, s *exectest.Session) func(*testing.T, *exectest.Session, int) {
			const N = 1000
			shape := &exectest.Shape{}
			a := &exectest.Object{Shape: shape, Flags: 1, Slots: []exectest.Value{num(5)}}
			b := a
			if !same {
				b = &exectest.Object{Shape: shape, Flags: 1, Slots: []exectest.Value{num(7)}}
			}
			propICs(s, curFn, shape, pr)
			s.Frames[0] = objVal(a)
			s.Frames[1] = objVal(b)
			s.Frames[2] = num(N)
			// The reference, on Go values.
			ax, bx := 5.0, 7.0
			var want float64
			for i := 0; i < N; i++ {
				want += ax
				if i > 2 {
					if same {
						ax = float64(i)
					} else {
						bx = float64(i)
					}
				}
				want += ax
			}
			_ = bx
			return func(t *testing.T, s *exectest.Session, retPC int) {
				gotV := s.Frames[int(bytecode.DecodeA(curFunc(t).Code[retPC]))]
				if gotV.Ptr != nil || math.Float64frombits(gotV.Bits) != want {
					t.Fatalf("alias = %v, want %v", math.Float64frombits(gotV.Bits), want)
				}
			}
		},
	}
}

func TestMergeSched(t *testing.T)            { runKernel(t, schedKernel(), false) }
func TestMergeSchedForcedExits(t *testing.T) { runKernel(t, schedKernel(), true) }
func TestMergeAlias(t *testing.T)            { runKernel(t, aliasKernel(true), false) }
func TestMergeAliasForcedExits(t *testing.T) { runKernel(t, aliasKernel(true), true) }
func TestMergeAlias2(t *testing.T)           { runKernel(t, aliasKernel(false), false) }

// TestMergeStats checks that the pass merges in sched (the guards of
// this.cur at pcs 20 and 27 into pc 5's, among others) and that NoMerge
// turns it off.
func TestMergeStats(t *testing.T) {
	skipNoExec(t)
	fn := compileJS(t, mergeSrc, "sched")
	curFn = fn
	fb := propFeedback("cur", "next")(fn)
	o := testOptions()
	o.Dump = true
	r, c := region(t, fn, fb, o)
	c.Free()
	o.NoMerge = true
	r0, c0 := region(t, fn, fb, o)
	c0.Free()
	t.Logf("merged %d: guards %d -> %d, IR %d -> %d, code %d -> %d bytes\n%s", r.Stats.Merged, r0.Stats.Guards, r.Stats.Guards,
		r0.Stats.IRInstrs, r.Stats.IRInstrs, len(r0.Code), len(r.Code), r.IR)
	if r.Stats.Merged < 4 || r0.Stats.Merged != 0 || r.Stats.Guards >= r0.Stats.Guards {
		t.Fatalf("merged %d (off: %d), guards %d vs %d off", r.Stats.Merged, r0.Stats.Merged, r.Stats.Guards, r0.Stats.Guards)
	}
}
