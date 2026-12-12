package opt_test

import (
	"math"
	"regexp"
	"strconv"
	"testing"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/opt"
	"github.com/MoeForge/moejs/internal/jit/opt/exectest"
)

// TestEntryConstGuard checks the entry's check of an entry constant (the
// bytecode's analysis says k is 3 at the loop's header): with k's slot
// holding another number at the entry (the analysis gone wrong), the region exits there (ExitEntryConst) instead of running on
// 3; with 3 it runs to the end.
func TestEntryConstGuard(t *testing.T) {
	fn := compileJS(t, `function f(n) { var s = 0, k = 3; for (var i = 0; i < n; i++) s = s + k; return s; }`, "f")
	kinds := map[int]opt.Kinds{}
	for r := 0; r < int(fn.NumRegs); r++ {
		kinds[r] = opt.KInt32
	}
	fb := &feedback{fn: fn, kinds: kinds, edges: 100000}
	o := testOptions()
	o.Dump = true
	r, c := region(t, fn, fb, o)
	defer c.Free()
	m := regexp.MustCompile(`guardslotk bits=(0x[0-9a-f]+) r(\d+)`).FindStringSubmatch(r.IR)
	if m == nil {
		t.Fatalf("no entry constant's check:\n%s", r.IR)
	}
	bits, _ := strconv.ParseUint(m[1], 0, 64)
	k, _ := strconv.Atoi(m[2])
	if math.Float64frombits(bits) != 3 {
		t.Fatalf("the check's constant is %v, want 3:\n%s", math.Float64frombits(bits), r.IR)
	}
	s := exectest.NewSession()
	s.Frames[0] = num(10)
	interpPrologue(t, fn, s, r.EntryPC)
	s.Frames[k] = num(4)
	s.Ctx.Fuel = 1 << 20
	if pc, entry, reason, _ := run(s, r, c); reason != opt.ExitEntryConst || !entry || pc != r.EntryPC {
		t.Fatalf("k = 4 at the entry: exit pc %d entry %v reason %v, want the entry's check at pc %d", pc, entry, reason, r.EntryPC)
	}
	s.Frames[k] = num(3)
	exitPC, _ := runToRet(t, fn, s, r, c)
	got := s.Frames[int(bytecode.DecodeA(fn.Code[exitPC]))]
	if got.Ptr != nil || math.Float64frombits(got.Bits) != 30 {
		t.Fatalf("f(10) = %v, want 30", math.Float64frombits(got.Bits))
	}
}
