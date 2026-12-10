package opt

import (
	"testing"

	"github.com/MoeForge/moejs/internal/jit/masm"
)

// moveAsm is an assembler that only runs register moves, on a register
// file it keeps: enough for edgeMoves between registers.
type moveAsm struct {
	masm.Assembler
	gpr map[masm.Reg]int64
	fpr map[masm.FReg]int64
}

func (a *moveAsm) Move(_ masm.Size, dst, src masm.Reg) { a.gpr[dst] = a.gpr[src] }
func (a *moveAsm) MoveDouble(dst, src masm.FReg)       { a.fpr[dst] = a.fpr[src] }

// TestEdgeMovesCycles checks the parallel moves of an edge whose
// parameters permute their registers, with each source a different value
// from the parameter in the same register (as a loop's next i and the
// parameter i are): the moves must read the values as they were before
// the edge, whatever the order the cycle is broken in.
func TestEdgeMovesCycles(t *testing.T) {
	type mv struct {
		src, dst uint8 // registers (GPRs, or FPRs when double)
	}
	for _, tc := range []struct {
		name   string
		double bool
		moves  []mv
	}{
		{"swap", false, []mv{{3, 5}, {5, 3}}},
		{"swap reversed", false, []mv{{5, 3}, {3, 5}}},
		{"3-cycle", false, []mv{{3, 5}, {5, 6}, {6, 3}}},
		{"3-cycle and a reader", false, []mv{{3, 5}, {5, 6}, {6, 3}, {5, 7}}},
		{"two swaps", false, []mv{{3, 5}, {5, 3}, {6, 7}, {7, 6}}},
		{"double swap", true, []mv{{3, 5}, {5, 3}}},
		{"double 3-cycle", true, []mv{{3, 5}, {5, 6}, {6, 3}}},
	} {
		a := &moveAsm{gpr: map[masm.Reg]int64{}, fpr: map[masm.FReg]int64{}}
		kind, typ := locGPR, TInt32
		if tc.double {
			kind, typ = locFPR, TDouble
		}
		from, to := &Block{}, &Block{}
		to.Preds = []*Block{from}
		want := map[uint8]int64{}
		for i, m := range tc.moves {
			// The source: a value of its own in register m.src (not the
			// parameter living there).
			src := &Value{Type: typ, loc: location{kind: kind, reg: m.src}}
			p := &Value{Type: typ, loc: location{kind: kind, reg: m.dst}, Args: []*Value{src}}
			to.Params = append(to.Params, p)
			want[m.dst] = int64(100 + m.src)
			_ = i
		}
		for r := uint8(0); r < 16; r++ {
			a.gpr[masm.Reg(r)] = int64(100 + r)
			a.fpr[masm.FReg(r)] = int64(100 + r)
		}
		e := &emitter{a: a}
		e.edgeMoves(from, to)
		for dst, v := range want {
			got := a.gpr[masm.Reg(dst)]
			if tc.double {
				got = a.fpr[masm.FReg(dst)]
			}
			if got != v {
				t.Errorf("%s: register %d holds the value of %d after the edge, want %d's", tc.name, dst, got-100, v-100)
			}
		}
	}
}
