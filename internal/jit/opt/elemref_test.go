package opt_test

import (
	"math"
	"testing"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/opt"
	"github.com/MoeForge/moejs/internal/jit/opt/exectest"
)

// A compound assignment to an element (x[i] += ...) reads it with
// GetElemRef, which keeps the key for the SetElem: NavierStokes' addFields.
const elemRefSrc = `
function addf(x, s, dt, n) {
  for (var i = 0; i < n; i++) x[i] += dt * s[i];
}`

func elemRefKernel() kernel {
	return kernel{
		name: "elemref", src: elemRefSrc, fn: "addf",
		fb: func(fn *bytecode.Function) *feedback {
			// r0 x, r1 s (arrays of doubles), r2 dt (double), r3 n, the
			// rest numbers.
			kinds := map[int]opt.Kinds{0: opt.KArray, 1: opt.KArray, 2: opt.KDouble}
			for r := 3; r < int(fn.NumRegs); r++ {
				kinds[r] = opt.KInt32
			}
			result := map[int]opt.Kinds{}
			ops := map[int][2]opt.Kinds{}
			seen := false
			for pc := 0; pc < len(fn.Code); pc += 1 + bytecode.DecodeOp(fn.Code[pc]).ExtraWords() {
				switch bytecode.DecodeOp(fn.Code[pc]) {
				case bytecode.GetElemRef:
					seen = true
					ops[pc] = [2]opt.Kinds{opt.KArray, opt.KInt32}
					result[pc] = opt.KDouble
				case bytecode.GetElem:
					ops[pc] = [2]opt.Kinds{opt.KArray, opt.KInt32}
					result[pc] = opt.KDouble
				case bytecode.Mul, bytecode.Add:
					ops[pc] = [2]opt.Kinds{opt.KDouble, opt.KDouble}
					result[pc] = opt.KDouble
				case bytecode.SetElem:
					ops[pc] = [2]opt.Kinds{opt.KArray, opt.KInt32}
					result[pc] = opt.KDouble
				}
			}
			if !seen {
				panic("addf has no GetElemRef: the test no longer covers it")
			}
			return &feedback{fn: fn, kinds: kinds, result: result, ops: ops, edges: 100000}
		},
		setup: func(t *testing.T, s *exectest.Session) func(*testing.T, *exectest.Session, int) {
			const N = 500
			xs, ss := make([]float64, N), make([]float64, N)
			want := make([]float64, N)
			for i := range xs {
				xs[i] = float64(i)*0.25 + 1
				ss[i] = float64(i%7) - 3.5
				want[i] = xs[i] + 0.5*ss[i]
			}
			x := newArray(xs)
			s.Frames[0] = objVal(&x.Obj)
			s.Frames[1] = objVal(&newArray(ss).Obj)
			s.Frames[2] = num(0.5)
			s.Frames[3] = num(N)
			return func(t *testing.T, s *exectest.Session, retPC int) {
				got := unsafe.Slice(x.P, x.N)
				for i := range want {
					if f := math.Float64frombits(got[i].Bits); got[i].Ptr != nil || f != want[i] {
						t.Fatalf("x[%d] = %v, want %v", i, f, want[i])
					}
				}
			}
		},
	}
}

func TestElemRef(t *testing.T)            { runKernel(t, elemRefKernel(), false) }
func TestElemRefForcedExits(t *testing.T) { runKernel(t, elemRefKernel(), true) }
