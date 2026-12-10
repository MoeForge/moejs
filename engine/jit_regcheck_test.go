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

// TestJITStepRegCheck checks that the checked build checks the register
// accesses of the JIT's step interpreter (jit_step_regcheck.go, the
// checked copy of jitStepRun): with Concat's register layout narrowed to
// its result (and its first operand, the same register here), f's template
// literal, whose Concat native code runs through an ExitOp (Concat has no
// template), panics in jitStepRun on the second operand's access;
// interpreted, the same row panics in run; with the layouts as they are,
// both run.
func TestJITStepRegCheck(t *testing.T) {
	if !execmem.Available() {
		t.Skip("no executable memory")
	}
	if jitTemplates[bytecode.Concat] != nil {
		t.Fatal("Concat has a template now: pick an opcode that native code leaves for")
	}
	saved := jitCfg
	defer func() { jitCfg = saved }()
	t.Cleanup(func() { regSpans = bytecode.RegisterSpans })
	const src = "function f(o) { return `${o}x`; } var r = ''; for (var k = 0; k < 4; k++) r += f(k); r"
	run := func(jit bool) (v, msg, stack string) {
		defer func() {
			if p := recover(); p != nil {
				msg, stack = fmt.Sprint(p), string(debug.Stack())
			}
		}()
		jitCfg.on, jitCfg.threshold = jit, 0
		x, err := jitRunSource(t, NewRealm(), src)
		if err != nil {
			return "", err.Error(), ""
		}
		return x.String(), "", ""
	}
	a := func(w uint32) int { return int(bytecode.DecodeA(w)) }
	narrow := breakRow(bytecode.Concat, func(w uint32, r, k int, span func(r, k int)) {
		if r == a(w) {
			span(r, k)
		}
	})
	for _, jit := range []bool{true, false} {
		regSpans = bytecode.RegisterSpans
		if v, msg, _ := run(jit); v != "0x1x2x3x" || msg != "" {
			t.Fatalf("jit %v: got %q, %s; want 0x1x2x3x with the layouts as they are", jit, v, msg)
		}
		regSpans = narrow
		_, msg, stack := run(jit)
		regSpans = bytecode.RegisterSpans
		if !strings.Contains(msg, `engine: regcheck: Concat at "f"`) || !strings.Contains(msg, "which its register layout leaves out") {
			t.Fatalf("jit %v: the narrowed row went unnoticed: %q", jit, msg)
		}
		if in := strings.Contains(stack, ".jitStepRun("); in != jit {
			t.Errorf("jit %v: the check ran in jitStepRun %v, want %v:\n%s", jit, in, jit, stack)
		}
	}
}
