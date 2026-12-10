package jitbugs

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// jitEngineTests runs the engine's tests matching run with -tags
// moejs_jit and the JIT on at threshold 0 (MOEJS_JIT_OPT=opt), and returns
// the output and whether they passed. It skips on a tree whose engine has
// no JIT session code yet (engine/jit_session.go).
func jitEngineTests(t *testing.T, run, opt string) (string, bool) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(root(t), "engine", "jit_session.go")); err != nil {
		t.Skip("no engine/jit_session.go in this tree: the JIT does not run")
	}
	gocmd, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command")
	}
	cmd := exec.Command(gocmd, "test", "-count=1", "-tags", "moejs_jit", "-run", run, "./engine")
	cmd.Dir = root(t)
	cmd.Env = append(os.Environ(), "GOFLAGS=", "MOEJS_JIT=1", "MOEJS_JIT_THRESHOLD=0", "MOEJS_JIT_OPT="+opt)
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

// failLines are a go test log's failure lines and the first lines of each
// assertion message.
func failLines(out string) string {
	var b strings.Builder
	for _, l := range strings.Split(out, "\n") {
		s := strings.TrimSpace(l)
		if strings.HasPrefix(s, "--- FAIL") || strings.HasPrefix(s, "expected") || strings.HasPrefix(s, "actual") ||
			strings.HasPrefix(s, "Messages:") || strings.HasPrefix(s, "Error:") {
			b.WriteString(l + "\n")
		}
	}
	return b.String()
}

// The allocation pool must release objects it has handed out when a
// session returns it, so it does not keep otherwise dead objects alive.
func TestBug6PoolKeepsTakenObjects(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the engine's tests")
	}
	for _, opt := range []string{"0", "1"} {
		if out, ok := jitEngineTests(t, "^TestWeakRefFromScript$", opt); !ok {
			t.Errorf("MOEJS_JIT_OPT=%s: TestWeakRefFromScript fails at threshold 0:\n%s", opt, failLines(out))
		}
	}
}

// Pooled objects must use the same slot capacity as the interpreter,
// including when a shape transition determines the required capacity.
func TestBug7PoolSlotRoom(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the engine's tests")
	}
	const run = "^(TestObjectLitShapes|TestObjectLitSizes|TestSlotsGrowDownTrunk|TestSlotsTrunkBounded|TestSlotsTrunkTypical)$"
	for _, opt := range []string{"0", "1"} {
		if out, ok := jitEngineTests(t, run, opt); !ok {
			t.Errorf("MOEJS_JIT_OPT=%s: the engine's slot-room tests fail at threshold 0:\n%s", opt, failLines(out))
		}
	}
}
