package jitdiff

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The tests run programs in worker processes: this test binary, re-run
// with JITDIFF_SERVE=1, serves them in the mode its environment sets.
func TestMain(m *testing.M) {
	if os.Getenv("JITDIFF_SERVE") == "1" {
		lim, _ := time.ParseDuration(os.Getenv("JITDIFF_LIMIT"))
		ml, _ := strconv.ParseInt(os.Getenv("JITDIFF_MEMLIMIT"), 10, 64)
		if err := Serve(os.Stdin, os.Stdout, Options{Limit: lim, MemoryLimit: ml}); err != nil && err != ErrHardLimit {
			os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(2)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// env reads an integer setting of the tests.
func env(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

// pool is one worker per mode, shared by the tests of a process.
type pool struct {
	mu sync.Mutex
	ws []*Worker
}

var (
	poolOnce sync.Once
	thePool  *pool
	poolErr  error
)

// workers returns the reference worker (interp) and one per JIT mode in
// JITDIFF_MODES (default "jit0,jit1"), each with JITDIFF_ENV's settings.
func workers(t testing.TB) *pool {
	poolOnce.Do(func() {
		self, err := os.Executable()
		if err != nil {
			poolErr = err
			return
		}
		names := []string{"interp"}
		modes := os.Getenv("JITDIFF_MODES")
		if modes == "" {
			modes = "jit0,jit1"
		}
		names = append(names, strings.Split(modes, ",")...)
		ms, err := Modes(names, env("JITDIFF_TIER", 2))
		if err != nil {
			poolErr = err
			return
		}
		limit := os.Getenv("JITDIFF_LIMIT")
		if limit == "" {
			limit = "10s"
		}
		// JITDIFF_MEMLIMIT: the realms' memory limit in bytes (default
		// none; with one the JIT makes no native calls, see Options).
		memLimit := os.Getenv("JITDIFF_MEMLIMIT")
		if memLimit == "" {
			memLimit = "0"
		}
		extra := []string{"JITDIFF_SERVE=1", "JITDIFF_LIMIT=" + limit, "JITDIFF_MEMLIMIT=" + memLimit}
		if e := os.Getenv("JITDIFF_ENV"); e != "" {
			extra = append(extra, strings.Split(e, ",")...)
		}
		// JITDIFF_WORKER names a jitdiff command (go build -tags moejs_jit
		// ./jitdiff/cmd/jitdiff) to serve the programs instead of this test
		// binary. Under -fuzz this binary is instrumented for coverage, and
		// the engine runs a few times slower in it; the comparison does not
		// need the workers' coverage, only this process's.
		argv := []string{self, "-test.run=^$"}
		if wk := os.Getenv("JITDIFF_WORKER"); wk != "" {
			argv = []string{wk, "-serve", "-limit", limit, "-memlimit", memLimit}
		}
		p := &pool{}
		for _, m := range ms {
			w, err := NewWorker(argv, m, extra, 90*time.Second)
			if err != nil {
				poolErr = err
				return
			}
			p.ws = append(p.ws, w)
		}
		thePool = p
	})
	if poolErr != nil {
		t.Fatal(poolErr)
	}
	return thePool
}

// compare runs src in every mode and returns a description of the first
// difference from the interpreter, or "" when they agree (or the
// interpreter's run says nothing: compile error, time limit).
func (p *pool) compare(src string) (string, Transcript) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ref := p.ws[0].Run(src)
	if ref.Skippable() {
		return "", ref
	}
	for _, w := range p.ws[1:] {
		if got := w.Run(src); !got.TimedOut() && !ref.Equal(got) {
			return w.Mode.Name + " differs from interp:\n" + ref.Diff(got), ref
		}
	}
	return "", ref
}

// TestSeeds runs the programs of seeds 1..JITDIFF_SEEDS (default 40; -short
// 10) in every mode. A failure prints the seed: go run ./jitdiff/cmd/jitdiff
// -print <seed> gives the program and -replay a saved one.
func TestSeeds(t *testing.T) {
	n := env("JITDIFF_SEEDS", 40)
	if testing.Short() {
		n = min(n, 10)
	}
	first := uint64(env("JITDIFF_FIRST", 1))
	p := workers(t)
	kinds := map[string]int{}
	for i := range n {
		s := first + uint64(i)
		src := Seed(s, FeatAll)
		d, ref := p.compare(src)
		kinds[ref.Kind]++
		if d != "" {
			min := Minimize(src, func(c string) bool { x, _ := p.compare(c); return x != "" }, 400)
			t.Errorf("seed %d: %s\nminimized:\n%s", s, d, min)
		}
	}
	t.Logf("%d seeds from %d: interpreter outcomes %v", n, first, kinds)
	// Most programs must run to their end, or the generator tests little.
	if kinds["ok"]+kinds["throw"] < n*3/4 {
		t.Errorf("only %d of %d programs ran to the end or threw: %v", kinds["ok"]+kinds["throw"], n, kinds)
	}
}

// TestProgramsRun checks the generator: every program of the first seeds
// compiles, and the interpreter's transcript is the same twice.
func TestProgramsRun(t *testing.T) {
	for s := uint64(1); s <= 30; s++ {
		src := Seed(s, FeatAll)
		if Seed(s, FeatAll) != src {
			t.Fatalf("seed %d: two programs", s)
		}
		a := Run(src, Options{})
		if a.Kind == "compile" {
			t.Fatalf("seed %d does not compile: %s\n%s", s, a.Error, numbered(src))
		}
		if b := Run(src, Options{}); !a.Equal(b) && !a.Skippable() {
			t.Errorf("seed %d: two runs differ:\n%s", s, a.Diff(b))
		}
	}
}

func numbered(src string) string {
	var b strings.Builder
	for i, l := range strings.Split(src, "\n") {
		b.WriteString(strconv.Itoa(i+1) + "\t" + l + "\n")
	}
	return b.String()
}

// FuzzJITDiff mutates the generator's choices: the fuzzer's bytes are the
// choices, two bytes each (NewByteSource), so the program stays inside the
// generator's subset while the coverage of the engine guides the search.
// The seed corpus is generated from fixed seeds, so there are no corpus
// files in the repository. Its programs are small (SmallConfig): Go's
// fuzzing stops a worker whose input runs for 10 s, and the workers'
// programs run in the coverage-instrumented binary. Run it with a short
// per-program limit, so a slow program is skipped, not a hang:
//
//	go build -tags moejs_jit -o /tmp/jitdiff ./jitdiff/cmd/jitdiff
//	JITDIFF_WORKER=/tmp/jitdiff JITDIFF_LIMIT=2s go test -tags moejs_jit -run '^$' \
//		-fuzz FuzzJITDiff -fuzztime 10m -fuzzminimizetime 0 -parallel 4 ./jitdiff/
//
// The coverage that guides the fuzzer is then the generator's own (which
// choices led to new programs), not the engine's. -fuzzminimizetime 0
// matters: by default the fuzzer shrinks every input that finds new
// coverage, by running it again and again, and with workers of their own
// that leaves it at under 1 program a second (about 170 a second without).
// A failure is minimized as a program instead: run the failing input's
// program through jitdiff -replay.
func FuzzJITDiff(f *testing.F) {
	for s := uint64(1); s <= 24; s++ {
		var b bytes.Buffer
		x := s * 0x9e3779b97f4a7c15
		for range 64 {
			x ^= x << 13
			x ^= x >> 7
			x ^= x << 17
			_ = binary.Write(&b, binary.LittleEndian, x)
		}
		f.Add(b.Bytes())
	}
	// JITDIFF_FAILDIR, when set, gets each failing program as a .js file,
	// for jitdiff -replay (which minimizes it).
	failDir := os.Getenv("JITDIFF_FAILDIR")
	f.Fuzz(func(t *testing.T, data []byte) {
		src := NewByteSource(data)
		prog := Generate(src, SmallConfig(src, FeatAll))
		if d, _ := workers(t).compare(prog); d != "" {
			if failDir != "" {
				h := fnv.New64a()
				h.Write(data)
				_ = os.MkdirAll(failDir, 0o755)
				_ = os.WriteFile(filepath.Join(failDir, fmt.Sprintf("fuzz-%016x.js", h.Sum64())), []byte(prog), 0o644)
			}
			t.Fatalf("%s\nprogram:\n%s", d, prog)
		}
	})
}

// TestMinimize checks the minimizer on a fake failure: a program "fails"
// while it still has the line that prints BUG and compiles.
func TestMinimize(t *testing.T) {
	// A statement of its own at the top level, before the call of main.
	src := strings.Replace(Seed(7, FeatAll), "out(dump(main()));", "out(\"BUG\");\nout(dump(main()));", 1)
	fails := func(s string) bool {
		return strings.Contains(s, `out("BUG")`) && Run(s, Options{Limit: time.Second}).Kind != "compile"
	}
	if !fails(src) {
		t.Fatalf("the program with the BUG line does not compile:\n%s", numbered(src))
	}
	min := Minimize(src, fails, 3000)
	if !fails(min) {
		t.Fatalf("the minimized program lost the failure:\n%s", min)
	}
	if n := strings.Count(min, "\n"); n > 10 {
		t.Errorf("minimized to %d lines, want at most 10:\n%s", n, min)
	}
}

// TestWorkerEnv: a worker gets its mode's switches, not the parent's, but
// the parent's MOEJS_JIT_STATS passes through (it only prints counters).
func TestWorkerEnv(t *testing.T) {
	t.Setenv("MOEJS_JIT", "1")
	t.Setenv("MOEJS_JIT_OPT", "0")
	t.Setenv("MOEJS_JIT_THRESHOLD", "7")
	t.Setenv("MOEJS_JIT_STATS", "1")
	ms, err := Modes([]string{"interp", "jit1"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		got := map[string]int{}
		for _, e := range workerEnv(m, []string{"GOGC=1"}) {
			if strings.HasPrefix(e, "MOEJS_JIT") || strings.HasPrefix(e, "GOGC=") {
				got[e]++
			}
		}
		want := map[string]int{"MOEJS_JIT_STATS=1": 1, "GOGC=1": 1}
		for _, e := range m.Env {
			want[e]++
		}
		if len(got) != len(want) {
			t.Errorf("%s: worker env %v, want %v", m.Name, got, want)
			continue
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("%s: worker env %v, want %v", m.Name, got, want)
				break
			}
		}
	}
}

// TestMutantScope checks Mutant.mutate on a made-up file: the line is
// found inside its function only, a second one there is refused, and a
// line or function that is not there makes the mutant stale.
func TestMutantScope(t *testing.T) {
	src := "package p\n\nfunc a() {\n\tx := 1\n}\n\nfunc (r *R) b(n int) {\n\tif n > 0 {\n\t\tx := 1\n\t}\n}\n\nfunc c() {\n\tx := 1\n\tx := 1\n}\n"
	m := Mutant{Name: "t", Func: "b", Old: "x := 1", New: "x := 2"}
	got, err := m.mutate(src)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Replace(src, "\t\tx := 1", "\t\tx := 2", 1); got != want {
		t.Errorf("mutate in b:\n%s\nwant:\n%s", got, want)
	}
	// Several lines name a place, and New "" deletes them.
	e := Edit{Func: "c", Old: "x := 1\nx := 1", New: ""}
	if got, err := e.apply("del", src); err != nil {
		t.Error(err)
	} else if want := strings.Replace(src, "\tx := 1\n\tx := 1\n", "", 1); got != want {
		t.Errorf("delete in c:\n%s\nwant:\n%s", got, want)
	}
	e = Edit{Func: "b", Old: "if n > 0 {\nx := 1", New: "if n > 1 {\nx := 3"}
	if got, err := e.apply("two", src); err != nil {
		t.Error(err)
	} else if want := strings.Replace(src, "\tif n > 0 {\n\t\tx := 1", "\tif n > 1 {\n\tx := 3", 1); got != want {
		t.Errorf("two lines in b:\n%s\nwant:\n%s", got, want)
	}
	for _, bad := range []Mutant{
		{Name: "dup", Func: "c", Old: "x := 1", New: "x := 2"},
		{Name: "nofunc", Func: "d", Old: "x := 1", New: "x := 2"},
		{Name: "noline", Func: "a", Old: "y := 1", New: "x := 2"},
		{Name: "same", Func: "a", Old: "x := 1", New: "x := 1"},
	} {
		if _, err := bad.mutate(src); err == nil {
			t.Errorf("mutant %s applied", bad.Name)
		}
	}
}

// TestMutantsApply checks that every mutant still applies to the engine
// of the tree in JITDIFF_TREE (default this repository): the self-test
// fails on a stale one, and this says which. It skips on a tree with no
// JIT code.
func TestMutantsApply(t *testing.T) {
	tree := os.Getenv("JITDIFF_TREE")
	if tree == "" {
		tree = filepath.Join("..", "..")
	}
	if _, err := os.Stat(filepath.Join(tree, "engine", "jit_lower.go")); err != nil {
		t.Skip("no JIT code in the engine of " + tree)
	}
	names := map[string]bool{}
	for _, m := range Mutants {
		if names[m.Name] {
			t.Errorf("two mutants named %s", m.Name)
		}
		names[m.Name] = true
		files, err := m.Apply(tree)
		if err != nil {
			t.Error(err)
			continue
		}
		for p, b := range files {
			if _, added := m.Add[p]; added {
				continue
			}
			orig, err := os.ReadFile(filepath.Join(tree, p))
			if err != nil {
				t.Errorf("mutant %s: %v", m.Name, err)
				continue
			}
			if bytes.Equal(orig, b) {
				t.Errorf("mutant %s leaves %s as it is", m.Name, p)
			}
		}
	}
}

// TestSimplifications: a plain function's call becomes 0, a method's
// call, a declaration and a keyword's parentheses do not.
func TestSimplifications(t *testing.T) {
	got := simplifications(`try { res.push(f0(1, (a + b))); } catch (e) { out("E", String(e)); }`)
	for _, want := range []string{
		`try { res.push(f0(1, 0)); } catch (e) { out("E", String(e)); }`,
		`try { res.push(0); } catch (e) { out("E", String(e)); }`,
		`try { res.push(f0(1, (a + b))); } catch (e) { out("E", 0); }`,
		`try { res.push(1); } catch (e) { out("E", String(e)); }`,
	} {
		if !slices.Contains(got, want) {
			t.Errorf("simplifications lack\n\t%s\nhave\n\t%s", want, strings.Join(got, "\n\t"))
		}
	}
	for _, s := range got {
		if strings.Contains(s, "try { 0") || strings.Contains(s, "catch 0") || !strings.Contains(s, "res.push(") {
			t.Errorf("bad simplification %s", s)
		}
	}
	if got := simplifications("function f2(p0, p1) {"); len(got) != 0 {
		t.Errorf("a declaration simplified: %v", got)
	}
	if got := simplifications("out(dump(main()));"); !slices.Contains(got, "out(main());") {
		t.Errorf("out(dump(main())) does not become out(main()): %v", got)
	}
	if got := firstArg(` "a,b", [1, 2], c`); got != `"a,b"` {
		t.Errorf("firstArg: %q", got)
	}
	if got := simplifications("  m(z) {"); len(got) != 0 {
		t.Errorf("a method declaration simplified: %v", got)
	}
}

// TestLongTextCompared: a transcript keeps a long out line or thrown value
// small (compactText), and still tells two of them apart by their last
// character only.
func TestLongTextCompared(t *testing.T) {
	prog := func(last string) string {
		return `var s = "4294967295"; for (var i = 0; i < 17; i++) s += s;` + "\n" +
			`out("L", s + "` + last + `"); throw s + "` + last + `";`
	}
	a, b, a2 := Run(prog("a"), Options{}), Run(prog("b"), Options{}), Run(prog("a"), Options{})
	if a.Kind != "throw" || len(a.Out) != 1 {
		t.Fatalf("want one out line and a throw, got %s, %d lines: %.80q", a.Kind, len(a.Out), a.Error)
	}
	for _, s := range []string{a.Out[0], a.Error} {
		if len(s) > 2*1024 || !strings.Contains(s, "bytes, sha256 ") {
			t.Errorf("a long text of the transcript is not compacted (%d bytes): %.80q", len(s), s)
		}
	}
	if !a.Equal(a2) {
		t.Errorf("the same program's transcripts differ:\n%s", a.Diff(a2))
	}
	if a.Equal(b) || a.Out[0] == b.Out[0] || a.Error == b.Error {
		t.Errorf("transcripts that differ only in the last character of a 1.3 MB text compare equal")
	}
}
