package opt_test

import (
	"math"
	"testing"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/opt"
	"github.com/MoeForge/moejs/internal/jit/opt/exectest"
)

// A loop whose bound is a binding closures share: the compiler reads it in
// the compare-and-branch itself (an EnvOperand X word, slot of env^0), as
// NavierStokes' loops over width and height do.
const envOpSrc = `
function mk(w) {
  var width = w;
  function ebound(x) { var s = 0; for (var i = 0; i < width; i++) s = s + x[i]; return s; }
  return ebound;
}`

// envOpSlot returns the env slot of fn's EnvOperand compare and its pc.
func envOpSlot(t *testing.T, fn *bytecode.Function) (pc, slot int) {
	for pc := 0; pc < len(fn.Code); pc += 1 + bytecode.DecodeOp(fn.Code[pc]).ExtraWords() {
		if s := opt.SiteEnvOperand(fn, pc); s >= 0 {
			return pc, s
		}
	}
	t.Fatal("ebound has no compare with an EnvOperand: the test no longer covers it")
	return 0, 0
}

func envOpKernel() kernel {
	return kernel{
		name: "envop", src: envOpSrc, fn: "ebound",
		fb: func(fn *bytecode.Function) *feedback {
			kinds := map[int]opt.Kinds{}
			for r := 1; r < int(fn.NumRegs); r++ {
				kinds[r] = opt.KInt32
			}
			kinds[0] = opt.KArray
			result := map[int]opt.Kinds{}
			ops := map[int][2]opt.Kinds{}
			for pc := 0; pc < len(fn.Code); pc += 1 + bytecode.DecodeOp(fn.Code[pc]).ExtraWords() {
				switch op := bytecode.DecodeOp(fn.Code[pc]); {
				case op == bytecode.GetElem:
					ops[pc] = [2]opt.Kinds{opt.KArray, opt.KInt32}
					result[pc] = opt.KInt32
				case opt.SiteEnvOperand(fn, pc) >= 0:
					ops[pc] = [2]opt.Kinds{opt.KInt32, opt.KInt32} // position 2: the env slot
				}
			}
			return &feedback{fn: fn, kinds: kinds, result: result, ops: ops, edges: 100000}
		},
		setup: func(t *testing.T, s *exectest.Session) func(*testing.T, *exectest.Session, int) {
			const N = 1000
			xs := make([]float64, N)
			var want float64
			for i := range xs {
				xs[i] = float64(i%17 - 8)
				want += xs[i]
			}
			_, slot := envOpSlot(t, curFn)
			env := &exectest.Env{N: 8}
			env.Slots[slot] = num(N)
			s.Ctx.Env = env
			s.Frames[0] = objVal(&newArray(xs).Obj)
			return func(t *testing.T, s *exectest.Session, retPC int) {
				gotV := s.Frames[int(bytecode.DecodeA(curFunc(t).Code[retPC]))]
				if gotV.Ptr != nil || math.Float64frombits(gotV.Bits) != want {
					t.Fatalf("ebound = %v, want %v", math.Float64frombits(gotV.Bits), want)
				}
			}
		},
	}
}

func TestEnvOperand(t *testing.T)            { runKernel(t, envOpKernel(), false) }
func TestEnvOperandForcedExits(t *testing.T) { runKernel(t, envOpKernel(), true) }

// TestEnvOperandNoFeedback: with no number seen in the env slot, the
// compare is not compiled (the region ends there).
func TestEnvOperandNoFeedback(t *testing.T) {
	fn := compileJS(t, envOpSrc, "ebound")
	pc, _ := envOpSlot(t, fn)
	fb := envOpKernel().fb(fn)
	delete(fb.ops, pc)
	fb.ops[pc] = [2]opt.Kinds{opt.KInt32, opt.KString}
	r, err := opt.Compile(fn, fb, nil, testOptions())
	if err == nil {
		for _, x := range r.Exits {
			if x.PC == pc && x.Reason == opt.ExitEnd {
				return
			}
		}
		t.Fatalf("the compare at pc %d was compiled with a string bound", pc)
	}
}
