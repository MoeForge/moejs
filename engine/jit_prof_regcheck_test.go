//go:build moejs_jit && (amd64 || arm64) && moejsregcheck

package engine

import (
	"fmt"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/execmem"
)

// TestJITProfRegCheck checks that the checked build checks the register
// accesses of the D tier's profiling interpreter (jit_prof_regcheck.go,
// the checked copy of jitProfRun): with Mul's register layout narrowed to
// its result, g's loop, which native code runs (Mul has a template), panics
// in jitProfRun on the operands' access once a profiling window records
// the loop; without the D tier the same program runs, natively, and
// interpreted the row panics in run. With the layouts as they are, all
// three run.
func TestJITProfRegCheck(t *testing.T) {
	jitFreeze()
	if !execmem.Available() || !jitCfg.opt || !jitOptArch || jitDStubAddr == 0 {
		t.Skip("needs the D tier (MOEJS_JIT_OPT=1)")
	}
	if jitTemplates[bytecode.Mul] == nil {
		t.Fatal("Mul has no template: native code would leave for it (jitStepRun), pick another opcode")
	}
	saved, fast := jitCfg, jitOptFast
	defer func() { jitCfg, jitOptFast = saved, fast }()
	t.Cleanup(func() { regSpans = bytecode.RegisterSpans })
	const src = `function g(n) { var s = 1; for (var i = 0; i < n; i++) s = (s * 31 + i) | 0; return s; }
var r = 0; for (var k = 0; k < 40; k++) r = (r + g(300)) | 0; r`
	run := func(jit, d bool) (v, msg, stack string) {
		defer func() {
			if p := recover(); p != nil {
				msg, stack = fmt.Sprint(p), string(debug.Stack())
			}
		}()
		jitCfg = saved
		jitCfg.on, jitCfg.threshold, jitCfg.opt = jit, 0, d
		jitOptFast = true // a window at the loop's first sample
		x, err := jitRunSource(t, NewRealm(), src)
		if err != nil {
			return "", err.Error(), ""
		}
		return x.String(), "", ""
	}
	want, msg, _ := run(false, false)
	if msg != "" {
		t.Fatalf("interpreted: %s", msg)
	}
	a := func(w uint32) int { return int(bytecode.DecodeA(w)) }
	narrow := breakRow(bytecode.Mul, func(w uint32, r, k int, span func(r, k int)) {
		if r == a(w) {
			span(r, k)
		}
	})
	for _, c := range []struct {
		name    string
		jit, d  bool
		fails   bool
		inFrame string
	}{
		{"D", true, true, true, ".jitProfRun("},
		{"B1", true, false, false, ""},
		{"interpreted", false, false, true, ".run("},
	} {
		regSpans = bytecode.RegisterSpans
		if v, msg, _ := run(c.jit, c.d); v != want || msg != "" {
			t.Fatalf("%s: got %q, %s; want %s with the layouts as they are", c.name, v, msg, want)
		}
		w0 := jitDStats.Windows.Load()
		regSpans = narrow
		v, msg, stack := run(c.jit, c.d)
		regSpans = bytecode.RegisterSpans
		if !c.fails {
			if v != want || msg != "" {
				t.Errorf("%s: got %q, %s; want %s (native code runs Mul)", c.name, v, msg, want)
			}
			continue
		}
		if !strings.Contains(msg, `engine: regcheck: Mul at "g"`) || !strings.Contains(msg, "which its register layout leaves out") {
			t.Fatalf("%s: the narrowed row went unnoticed: %q", c.name, msg)
		}
		if !strings.Contains(stack, c.inFrame) {
			t.Errorf("%s: the check did not run in %s:\n%s", c.name, strings.Trim(c.inFrame, ".("), stack)
		}
		if c.d && jitDStats.Windows.Load() == w0 {
			t.Errorf("%s: no profiling window opened", c.name)
		}
	}
}
