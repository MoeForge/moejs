package jitbugs

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// root is the repository root, two levels up from bench/jitbugs.
func root(t *testing.T) string {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(wd, "..", ".."))
}

// buildFor builds pkgs of the root module for goos/goarch with tags and
// returns the go command's output.
func buildFor(t *testing.T, goos, goarch, tags string, pkgs ...string) (string, error) {
	t.Helper()
	gocmd, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command")
	}
	args := append([]string{"build", "-tags", tags, "-o", os.DevNull}, pkgs...)
	cmd := exec.Command(gocmd, args...)
	cmd.Dir = root(t)
	cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0", "GOFLAGS=")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// The optimizer package must build on every supported target, with and
// without the JIT tag.
func TestBug1OptBuildsEverywhere(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-compiles")
	}
	if _, err := os.Stat(filepath.Join(root(t), "internal", "jit", "opt")); err != nil {
		t.Skip("no internal/jit/opt in this tree")
	}
	for _, tg := range [][2]string{{"linux", "arm64"}, {"linux", "386"}, {"windows", "amd64"}, {"darwin", "arm64"}, {"js", "wasm"}} {
		for _, tags := range []string{"", "moejs_jit"} {
			if out, err := buildFor(t, tg[0], tg[1], tags, "./internal/jit/..."); err != nil {
				t.Errorf("%s/%s tags=%q: %v\n%s", tg[0], tg[1], tags, err, out)
			}
		}
	}
}
