// Package asmoracle assembles reference code with an external GNU
// assembler, for the encoder tests of internal/jit/amd64 and arm64.
//
// Each case is assembled into its own section of one object file, so one
// assembler run checks thousands of instruction forms; the expected bytes
// are read back from the ELF object with debug/elf. Nothing is stored in
// the repository: the expected bytes come from the assembler at test time.
//
// The assembler is found through an environment variable
// (MOEJS_JIT_AS_AMD64, MOEJS_JIT_AS_ARM64) or on PATH ("as" on an x86-64
// host, "aarch64-linux-gnu-as"). Tests skip when none is found, unless
// MOEJS_JIT_ORACLE=require, which turns the skip into a failure.
package asmoracle

import (
	"bytes"
	"debug/elf"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// Find returns the GNU assembler for goarch ("amd64" or "arm64"), or skips
// the test (fails it under MOEJS_JIT_ORACLE=require).
func Find(t testing.TB, goarch string) string {
	t.Helper()
	env := "MOEJS_JIT_AS_" + strings.ToUpper(goarch)
	cands := []string{}
	if p := os.Getenv(env); p != "" {
		cands = append(cands, p)
	}
	switch goarch {
	case "amd64":
		cands = append(cands, "x86_64-linux-gnu-as")
		if runtime.GOARCH == "amd64" {
			cands = append(cands, "as")
		}
	case "arm64":
		cands = append(cands, "aarch64-linux-gnu-as")
		if runtime.GOARCH == "arm64" {
			cands = append(cands, "as")
		}
	}
	// The target line of "as --version" (untranslated under LC_ALL=C):
	// a plain "as" is the host's, which is not goarch's under an emulator.
	target := map[string]string{"amd64": "target of `x86_64", "arm64": "target of `aarch64"}[goarch]
	for _, c := range cands {
		p, err := exec.LookPath(c)
		if err != nil {
			continue
		}
		cmd := exec.Command(p, "--version")
		cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C", "LANGUAGE=")
		out, err := cmd.CombinedOutput()
		if err == nil && bytes.Contains(out, []byte("GNU")) && bytes.Contains(out, []byte(target)) {
			return p
		}
	}
	msg := fmt.Sprintf("no GNU assembler for %s (set %s)", goarch, env)
	if os.Getenv("MOEJS_JIT_ORACLE") == "require" {
		t.Fatal(msg)
	}
	t.Skip(msg)
	return ""
}

var lineRE = regexp.MustCompile(`\.s:(\d+):`)

// Assemble assembles prelude followed by every case in its own section and
// returns each case's bytes. A case must not need relocations (branches
// and rip-relative operands stay inside the case).
func Assemble(as, dir, prelude string, cases []string) ([][]byte, error) {
	var src strings.Builder
	src.WriteString(prelude)
	src.WriteString("\n")
	line := strings.Count(src.String(), "\n") + 1
	startLine := make([]int, len(cases))
	for i, c := range cases {
		fmt.Fprintf(&src, ".section .text.c%d,\"ax\"\n", i)
		line++
		startLine[i] = line
		src.WriteString(c)
		src.WriteString("\n")
		line += strings.Count(c, "\n") + 1
	}
	sfile := filepath.Join(dir, "oracle.s")
	ofile := filepath.Join(dir, "oracle.o")
	if err := os.WriteFile(sfile, []byte(src.String()), 0o644); err != nil {
		return nil, err
	}
	out, err := exec.Command(as, "-o", ofile, sfile).CombinedOutput()
	if err != nil {
		// Map the first few error lines back to cases.
		var b strings.Builder
		for _, l := range strings.SplitN(string(out), "\n", 20) {
			b.WriteString(l)
			if m := lineRE.FindStringSubmatch(l); m != nil {
				n, _ := strconv.Atoi(m[1])
				for i := len(startLine) - 1; i >= 0; i-- {
					if startLine[i] <= n {
						fmt.Fprintf(&b, "   [case %d: %q]", i, cases[i])
						break
					}
				}
			}
			b.WriteString("\n")
		}
		return nil, fmt.Errorf("%s: %v\n%s", as, err, b.String())
	}
	f, err := elf.Open(ofile)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	res := make([][]byte, len(cases))
	seen := make([]bool, len(cases))
	for _, s := range f.Sections {
		if strings.HasPrefix(s.Name, ".rela.text.c") || strings.HasPrefix(s.Name, ".rel.text.c") {
			return nil, fmt.Errorf("case section %s has relocations", strings.TrimPrefix(strings.TrimPrefix(s.Name, ".rela"), ".rel"))
		}
		if !strings.HasPrefix(s.Name, ".text.c") {
			continue
		}
		i, err := strconv.Atoi(strings.TrimPrefix(s.Name, ".text.c"))
		if err != nil || i < 0 || i >= len(cases) {
			continue
		}
		d, err := s.Data()
		if err != nil {
			return nil, err
		}
		res[i] = d
		seen[i] = true
	}
	for i, ok := range seen {
		if !ok {
			res[i] = []byte{}
		}
	}
	return res, nil
}

// Case is one oracle case: assembler source and the bytes the encoder
// under test produced for it.
type Case struct {
	Src string
	Got []byte
	Err error // the encoder's error, if any
}

// Check assembles every case and reports mismatches (at most 40 in
// detail). It returns the number of cases that matched.
func Check(t *testing.T, as, prelude string, cases []Case) int {
	t.Helper()
	srcs := make([]string, len(cases))
	for i, c := range cases {
		srcs[i] = c.Src
	}
	want, err := Assemble(as, t.TempDir(), prelude, srcs)
	if err != nil {
		t.Fatal(err)
	}
	ok, bad := 0, 0
	for i, c := range cases {
		if c.Err == nil && bytes.Equal(c.Got, want[i]) {
			ok++
			continue
		}
		bad++
		if bad <= 40 {
			t.Errorf("case %d %q:\n  got  % x (err %v)\n  want % x", i, c.Src, c.Got, c.Err, want[i])
		}
	}
	if bad > 40 {
		t.Errorf("... %d mismatches in total", bad)
	}
	t.Logf("%d/%d oracle cases match", ok, len(cases))
	return ok
}
