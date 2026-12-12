package jitbugs

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// engineTests runs the engine package's tests matching run (go test
// -run run ./engine) in the root module, with the given environment, and
// returns the output and whether they passed.
func engineTests(t *testing.T, run string, env ...string) (string, bool) {
	t.Helper()
	gocmd, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command")
	}
	cmd := exec.Command(gocmd, "test", "-count=1", "-run", run, "./engine")
	cmd.Dir = root(t)
	cmd.Env = append(append(os.Environ(), "GOFLAGS="), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

// engineTestNames lists the engine's tests in the order the package runs
// them.
func engineTestNames(t *testing.T) []string {
	t.Helper()
	cmd := exec.Command("go", "test", "-list", ".", "./engine")
	cmd.Dir = root(t)
	cmd.Env = append(os.Environ(), "GOFLAGS=")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go test -list: %v", err)
	}
	var names []string
	for _, l := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(l, "Test") {
			names = append(names, l)
		}
	}
	return names
}

// Opcode tests must not exhaust the process-wide shared shape tree and
// leave later tests unable to publish their shapes.
func TestBug2JITOpsFillSharedShapes(t *testing.T) {
	if testing.Short() {
		t.Skip("runs most of the engine's tests")
	}
	if _, err := os.Stat(filepath.Join(root(t), "engine", "jit_ops_test.go")); err != nil {
		t.Skip("no engine/jit_ops_test.go in this tree")
	}
	names := engineTestNames(t)
	var before []string
	for _, n := range names {
		if n == "TestSharedShapeTree" {
			break
		}
		before = append(before, regexp.QuoteMeta(n))
	}
	run := "^(" + strings.Join(before, "|") + "|TestSharedShapeTree)$"
	out, ok := engineTests(t, run)
	if !ok {
		var b bytes.Buffer
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "--- FAIL") || strings.Contains(l, "expected") || strings.Contains(l, "actual") {
				b.WriteString(l + "\n")
			}
		}
		t.Fatalf("the engine's tests up to TestSharedShapeTree fail:\n%s", b.String())
	}
}

// Arithmetic traces must compare portably across architectures: math.Pow
// may differ in its last bit between amd64 and arm64.
func TestBug4JITOpsGoldenIsAmd64(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-compiles and runs under QEMU")
	}
	qemu := os.Getenv("JITBUGS_QEMU")
	if qemu == "" {
		t.Skip("JITBUGS_QEMU (a qemu-aarch64 binary) not set")
	}
	if _, err := os.Stat(filepath.Join(root(t), "engine", "jit_ops_test.go")); err != nil {
		t.Skip("no engine/jit_ops_test.go in this tree")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "engine-arm64.test")
	cmd := exec.Command("go", "test", "-c", "-tags", "moejs_jit", "-o", bin, "./engine")
	cmd.Dir = root(t)
	cmd.Env = append(os.Environ(), "GOFLAGS=", "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go test -c for linux/arm64: %v\n%s", err, out)
	}
	// The case runs itself again in a child process (os.Args[0]): with
	// QEMU's -0, argv[0] is a wrapper that starts it under QEMU again.
	wrap := filepath.Join(dir, "engine-arm64.sh")
	script := "#!/bin/sh\nexec '" + qemu + "' -0 '" + wrap + "' '" + bin + "' \"$@\"\n"
	if err := os.WriteFile(wrap, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	run := exec.Command(wrap, "-test.run", "^TestJITOpsArith$", "-test.count=1")
	run.Dir = filepath.Join(root(t), "engine")
	run.Env = append(os.Environ(), "MOEJS_JIT=0")
	out, err := run.CombinedOutput()
	if err != nil {
		s := string(out)
		if i := strings.Index(s, "item "); i >= 0 {
			s = s[i:min(len(s), i+300)]
		}
		t.Fatalf("TestJITOpsArith on linux/arm64 with the JIT off: %v\n%s", err, s)
	}
}
