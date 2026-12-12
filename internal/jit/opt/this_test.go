package opt_test

import (
	"math"
	"strings"
	"testing"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/opt"
	"github.com/MoeForge/moejs/internal/jit/opt/exectest"
)

// thisSrc: two methods that read their frame's this, compiled as function
// regions (Entry 0): mth is sloppy (CoerceThis), smth strict (LoadThis).
//
//	mth:  0 CoerceThis r3, 1 GetProp r4 r3 x ic0, 3 Mul r1 r4 r0,
//	      4 GetProp r4 r3 y ic1, 6 Add r2 r4 r1, 7 LoadConst r5 0.5,
//	      8 Mul r4 r2 r5, 9 Ret r4
//	smth: 0 LoadThis r2, 1 GetProp r3 r2 x ic0, 3 Mul r1 r3 r0,
//	      4 GetProp r4 r2 y ic1, 6 Add r3 r4 r1, 7 Ret r3
const thisSrc = `
function mth(k) { var a = this.x * k; var b = this.y + a; return b * 0.5; }
function smth(k) { "use strict"; var a = this.x * k; return this.y + a; }`

var thisProps = props{"x": 0, "y": 1}

// thisCase is one of the methods, with the kinds its this was seen with.
type thisCase struct {
	name    string
	fn      *bytecode.Function
	fb      *feedback
	thisReg int
	want    func(x, y, k float64) float64
}

// newThisCase returns the case of method name, whose this read at pc 0
// saw this (its property reads saw objects).
func newThisCase(t *testing.T, name string, this opt.Kinds) *thisCase {
	c := &thisCase{name: name, fn: compileJS(t, thisSrc, name)}
	d := opt.KDouble
	switch name {
	case "mth":
		c.thisReg = 3
		c.fb = &feedback{fn: c.fn, kinds: map[int]opt.Kinds{0: d, 1: d, 2: d, 3: opt.KObject, 4: d, 5: d}}
		c.want = func(x, y, k float64) float64 { return (y + x*k) * 0.5 }
	default:
		c.thisReg = 2
		c.fb = &feedback{fn: c.fn, kinds: map[int]opt.Kinds{0: d, 1: d, 2: opt.KObject, 3: d, 4: d}}
		c.want = func(x, y, k float64) float64 { return y + x*k }
	}
	c.fb.result = map[int]opt.Kinds{0: this}
	return c
}

func (c *thisCase) region(t *testing.T, force int) (*opt.Region, *exectest.Code) {
	t.Helper()
	o := testOptions()
	o.ForceExitAt = force
	o.Dump = true
	r, code := region(t, c.fn, c.fb, o)
	if r.EntryPC != 0 {
		t.Fatalf("%s: a region at pc %d, want the function's", c.name, r.EntryPC)
	}
	return r, code
}

// thisState is an object {x, y} and a global object of the same shape.
type thisState struct {
	o, g exectest.Object
}

// setup makes this the frame's this and k the argument.
func (c *thisCase) setup(s *exectest.Session, st *thisState, this exectest.Value, k float64) {
	shape := &exectest.Shape{}
	st.o = exectest.Object{Shape: shape, Flags: 1, Slots: []exectest.Value{num(3), num(5)}}
	st.g = exectest.Object{Shape: shape, Flags: 1, Slots: []exectest.Value{num(-7), num(11)}}
	s.SetIC([]exectest.ICEntry{{Shape: shape, Epoch: 1, Loc: 0}, {Shape: shape, Epoch: 1, Loc: 1}})
	s.Ctx.Global = &st.g
	if this.Bits == 0 && this.Ptr == nil {
		this = objVal(&st.o)
	}
	s.Rec.This = this
	s.Frames[0] = num(k)
}

// result is the value of the Ret at retPC.
func (c *thisCase) result(s *exectest.Session, retPC int) float64 {
	return math.Float64frombits(s.Frames[int(bytecode.DecodeA(c.fn.Code[retPC]))].Bits)
}

// TestFrameThis: a function region reads its frame's this from the
// record (Conv.This): CoerceThis and LoadThis of a this seen as an object
// are the object under a guard. A this that is no object leaves at pc 0
// with the argument in its slot; the baseline coerces undefined to the
// global object (mth), which the interpreter finishes with.
func TestFrameThis(t *testing.T) {
	skipNoExec(t)
	for _, name := range []string{"mth", "smth"} {
		c := newThisCase(t, name, opt.KObject)
		t.Run(name, func(t *testing.T) {
			r, code := c.region(t, -1)
			defer code.Free()
			if !strings.Contains(r.IR, "thisobj") || strings.Contains(r.IR, "thisbox") {
				t.Fatalf("no object this:\n%s", r.IR)
			}
			s := exectest.NewSession()
			var st thisState
			c.setup(s, &st, exectest.Value{}, 2)
			retPC, _ := runToRet(t, c.fn, s, r, code)
			if got, want := c.result(s, retPC), c.want(3, 5, 2); got != want {
				t.Fatalf("%s = %v, want %v", name, got, want)
			}
			// this undefined, and a number.
			for _, this := range []exectest.Value{{Bits: bitsUndefined}, num(7)} {
				s := exectest.NewSession()
				var st thisState
				c.setup(s, &st, this, 2)
				pc, _, reason, _ := run(s, r, code)
				if pc != 0 || reason != opt.ExitGuardKind {
					t.Fatalf("this %#x: exit at pc %d reason %s, want pc 0, kind", this.Bits, pc, reason)
				}
				if k := s.Frames[0]; k.Ptr != nil || math.Float64frombits(k.Bits) != 2 {
					t.Fatalf("this %#x: the argument is %#x after the exit", this.Bits, k.Bits)
				}
				if name == "mth" && this.Bits == bitsUndefined {
					retPC := interp(t, c.fn, s, thisProps, pc, -1)
					if got, want := c.result(s, retPC), c.want(-7, 11, 2); got != want {
						t.Fatalf("this undefined: %v, want %v (the global object's)", got, want)
					}
				}
			}
		})
	}
}

// TestFrameThisBoxed: a LoadThis whose site saw an object and undefined
// loads this boxed (thisbox, into its slot); its property reads unbox it
// under their own guards, which an undefined this leaves at, with this in
// its slot.
func TestFrameThisBoxed(t *testing.T) {
	skipNoExec(t)
	c := newThisCase(t, "smth", opt.KObject|opt.KUndefined)
	r, code := c.region(t, -1)
	defer code.Free()
	if !strings.Contains(r.IR, "thisbox") || strings.Contains(r.IR, "thisobj") {
		t.Fatalf("no boxed this:\n%s", r.IR)
	}
	s := exectest.NewSession()
	var st thisState
	c.setup(s, &st, exectest.Value{}, 4)
	retPC, _ := runToRet(t, c.fn, s, r, code)
	if got, want := c.result(s, retPC), c.want(3, 5, 4); got != want {
		t.Fatalf("smth = %v, want %v", got, want)
	}
	s = exectest.NewSession()
	c.setup(s, &st, exectest.Value{Bits: bitsUndefined}, 4)
	pc, _, reason, _ := run(s, r, code)
	if pc != 1 || reason != opt.ExitGuardKind {
		t.Fatalf("this undefined: exit at pc %d reason %s, want pc 1 (the GetProp), kind", pc, reason)
	}
	if th := s.Frames[c.thisReg]; th.Ptr != nil || th.Bits != bitsUndefined {
		t.Fatalf("this undefined: r%d is %#x after the exit", c.thisReg, th.Bits)
	}
}

// TestFrameThisForcedExits forces each guard of both regions in turn and
// finishes in the interpreter.
func TestFrameThisForcedExits(t *testing.T) {
	skipNoExec(t)
	for _, name := range []string{"mth", "smth"} {
		c := newThisCase(t, name, opt.KObject)
		r0, c0 := c.region(t, -1)
		c0.Free()
		if r0.Stats.GuardSites < 3 {
			t.Fatalf("%s: %d guard sites, want this's and the two property reads'", name, r0.Stats.GuardSites)
		}
		for g := 0; g < r0.Stats.GuardSites; g++ {
			r, code := c.region(t, g)
			s := exectest.NewSession()
			var st thisState
			c.setup(s, &st, exectest.Value{}, 3)
			pc, entry, reason, index := run(s, r, code)
			ex := r.Exits[index]
			if ex.PC != pc || ex.Entry != entry || ex.Reason != reason {
				t.Fatalf("%s guard %d: exit %d is %+v, got pc %d entry %v reason %s", name, g, index, ex, pc, entry, reason)
			}
			retPC := pc
			if op := bytecode.DecodeOp(c.fn.Code[pc]); op != bytecode.Ret {
				retPC = interp(t, c.fn, s, thisProps, pc, -1)
			}
			if got, want := c.result(s, retPC), c.want(3, 5, 3); got != want {
				t.Fatalf("%s guard %d (exit at pc %d): %v, want %v", name, g, pc, got, want)
			}
			code.Free()
		}
		t.Logf("%s: %d forced exits", name, r0.Stats.GuardSites)
	}
}

// TestFrameThisUnsupported: without Conv.This, neither LoadThis nor
// CoerceThis is compiled outside an inlined callee: the region ends at
// pc 0 and reads no this.
func TestFrameThisUnsupported(t *testing.T) {
	for _, name := range []string{"mth", "smth"} {
		c := newThisCase(t, name, opt.KObject)
		o := testOptions()
		o.Conv.This = opt.ThisConv{}
		o.Dump = true
		r, err := opt.Compile(c.fn, c.fb, nil, o)
		if err != nil {
			continue // no region at all
		}
		if strings.Contains(r.IR, "thisobj") || strings.Contains(r.IR, "thisbox") {
			t.Fatalf("%s: a this read without Conv.This:\n%s", name, r.IR)
		}
		for _, x := range r.Exits {
			if x.PC != 0 {
				t.Fatalf("%s: an exit at pc %d, want the region to end at pc 0", name, x.PC)
			}
		}
	}
}

// stubBaseline is a baseline whose code for every pc is the exit stub
// (opt.BaselineAddrs): a jump there returns the context's exit word as it
// is.
type stubBaseline struct{}

func (stubBaseline) NativeOffset(int) (uint32, bool) { return 0, true }
func (stubBaseline) NativeAddr(int) (uintptr, bool)  { return exectest.ExitStubAddr(), true }

// TestFunctionRegionDirectRet: with a baseline in place
// (opt.BaselineAddrs), a function region's Ret jumps to the baseline's
// code for the Ret itself, with its result in its slot and no exit word
// written (the stub returns the word the test left in the context); its
// guards still leave through the stub with theirs. Without one, the Ret
// leaves through the stub.
func TestFunctionRegionDirectRet(t *testing.T) {
	skipNoExec(t)
	const sentinel = 0xbeef
	c := newThisCase(t, "mth", opt.KObject)
	for _, direct := range []bool{false, true} {
		o := testOptions()
		var bl opt.Baseline
		if direct {
			bl = stubBaseline{}
		}
		r, err := opt.Compile(c.fn, c.fb, bl, o)
		if err != nil {
			t.Fatal(err)
		}
		code, err := exectest.Exec(r.Code)
		if err != nil {
			t.Skip(err)
		}
		s := exectest.NewSession()
		var st thisState
		c.setup(s, &st, exectest.Value{}, 2)
		s.Ctx.Exit = sentinel
		pc, _, reason, _ := run(s, r, code)
		if direct && pc != sentinel || !direct && (pc != 9 || reason != opt.ExitEnd) {
			t.Fatalf("direct %v: exit word pc %d reason %s", direct, pc, reason)
		}
		if got, want := c.result(s, 9), c.want(3, 5, 2); got != want {
			t.Fatalf("direct %v: the Ret's slot holds %v, want %v", direct, got, want)
		}
		// A this that is no object: the guard's exit writes its word.
		s = exectest.NewSession()
		c.setup(s, &st, num(1), 2)
		s.Ctx.Exit = sentinel
		if pc, _, reason, _ := run(s, r, code); pc != 0 || reason != opt.ExitGuardKind {
			t.Fatalf("direct %v: the guard's exit at pc %d reason %s", direct, pc, reason)
		}
		code.Free()
	}
}
