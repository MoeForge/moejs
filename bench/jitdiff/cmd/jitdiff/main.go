// Command jitdiff runs random programs from bench/jitdiff under moejs's
// interpreter and under its JIT and reports every program whose transcripts
// differ, minimized. Build it with -tags moejs_jit; each mode runs in a
// worker process of this binary with the JIT's switches set for that mode.
//
//	go build -tags moejs_jit -o jitdiff ./jitdiff/cmd/jitdiff
//	./jitdiff -seed 1 -n 2000 -out fails/            # seeds 1..2000
//	./jitdiff -dur 10m -modes interp,jit0,jit1,tier  # random seeds for 10 minutes
//	./jitdiff -replay fails/seed-17.js               # one saved program
//	./jitdiff -print 17                              # the source of seed 17
//	./jitdiff -corpus 200 -out corpus/               # seeds 1..200 as .js files
//	./jitdiff -ops 500                               # the opcodes of seeds 1..500
//	./jitdiff -mutants                               # the self-test's planted miscompiles
//	./jitdiff -mutate shr-neg -tree ../ -out ov/     # one of them as a go build -overlay
//
// The first mode is the reference. A program whose reference transcript
// compiled with an error or hit the time limit is skipped. For a failure,
// -out gets seed-<n>.js (the program), seed-<n>.min.js (minimized against
// the first mode that differed) and seed-<n>.txt (the transcripts' diff).
// The exit status is 1 when any program differed.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moejs/bench/jitdiff"
	"github.com/MoeForge/moejs/bytecode"
)

func main() {
	serve := flag.Bool("serve", false, "be a worker: run programs from stdin (internal)")
	seed := flag.Uint64("seed", 1, "the first seed")
	n := flag.Int("n", 0, "seeds to run (0: until -dur ends)")
	dur := flag.Duration("dur", 0, "run random seeds for this long, from -seed up")
	modes := flag.String("modes", "interp,jit0,jit1", "modes, the reference first: interp, jit0, jit1, tier")
	tier := flag.Int("tier", 2, "MOEJS_JIT_THRESHOLD of the tier mode")
	feats := flag.String("features", "all", "the features programs use: "+jitdiff.FeatAll.String())
	small := flag.Bool("small", false, "small programs, as the fuzz target makes (SmallConfig)")
	par := flag.Int("j", max(1, runtime.GOMAXPROCS(0)/2), "programs in parallel (each with one worker per mode)")
	out := flag.String("out", "", "directory for the failing programs")
	minimize := flag.Bool("minimize", true, "minimize failing programs")
	limit := flag.Duration("limit", 10*time.Second, "interrupt a program after this long")
	memLimit := flag.Int64("memlimit", 0, "the realms' memory limit in bytes (0: none; with one the JIT makes no native calls and has no allocation pool)")
	heapGuard := flag.Int64("heapguard", 512<<20, "interrupt a program when its worker's live heap passes this many bytes (-1: never)")
	hang := flag.Duration("hang", 60*time.Second, "kill a worker that gives no answer for this long")
	replay := flag.String("replay", "", "run one program file (or a directory of .js files) in every mode")
	printSeed := flag.Int64("print", -1, "print the program of this seed and exit")
	corpus := flag.Int("corpus", 0, "write the programs of this many seeds from -seed to -out and exit")
	extraEnv := flag.String("env", "", "more environment for the workers, comma-separated (GOGC=1,GODEBUG=gccheckmark=1)")
	maxFails := flag.Int("maxfails", 20, "stop after this many failing programs")
	verbose := flag.Bool("v", false, "print every program's outcome")
	outcomes := flag.Bool("outcomes", false, "tally the reference's errors by their text (a check of the generator)")
	worker := flag.String("worker", "", "the worker command, space-separated (default this binary; for example \"qemu-aarch64 jitdiff-arm64\")")
	ops := flag.Int("ops", 0, "compile the programs of this many seeds from -seed, print how often each opcode occurs, and exit")
	listMutants := flag.Bool("mutants", false, "list the self-test's mutants (planted miscompiles) and exit")
	mutate := flag.String("mutate", "", "write the overlay of this mutant of the -tree to the -out directory and exit")
	tree := flag.String("tree", "", "the moejs tree -mutate mutates")
	flag.Parse()

	opts := jitdiff.Options{Limit: *limit, MemoryLimit: *memLimit, HeapGuard: *heapGuard}
	if *serve {
		if err := jitdiff.Serve(os.Stdin, os.Stdout, opts); err != nil && err != jitdiff.ErrHardLimit {
			fatal(err)
		}
		return
	}
	if *listMutants {
		// name, kind (diff: the differential test catches it; tests:
		// the engine tests of the third column must fail), tests, what.
		for _, m := range jitdiff.Mutants {
			kind := "diff"
			if !m.Differential() {
				kind = "tests"
			}
			fmt.Printf("%s\t%s\t%s\t%s\n", m.Name, kind, m.Tests, m.What)
		}
		return
	}
	if *mutate != "" {
		if *tree == "" || *out == "" {
			fatal(fmt.Errorf("-mutate needs -tree and -out"))
		}
		check(writeOverlay(*mutate, *tree, *out))
		return
	}
	features, err := jitdiff.ParseFeatures(*feats)
	check(err)
	seedOf := func(s uint64) string {
		if *small {
			return jitdiff.SmallSeed(s, features)
		}
		return jitdiff.Seed(s, features)
	}
	if *printSeed >= 0 {
		fmt.Print(seedOf(uint64(*printSeed)))
		return
	}
	if *corpus > 0 {
		if *out == "" {
			fatal(fmt.Errorf("-corpus needs -out"))
		}
		check(os.MkdirAll(*out, 0o755))
		for i := range *corpus {
			s := *seed + uint64(i)
			check(os.WriteFile(filepath.Join(*out, fmt.Sprintf("seed-%d.js", s)), []byte(seedOf(s)), 0o644))
		}
		return
	}
	if *ops > 0 {
		var c jitdiff.OpCensus
		for i := range *ops {
			c.Add(seedOf(*seed + uint64(i)))
		}
		printCensus(&c)
		return
	}
	ms, err := jitdiff.Modes(strings.Split(*modes, ","), *tier)
	check(err)
	if len(ms) < 2 {
		fatal(fmt.Errorf("-modes needs a reference and at least one more mode"))
	}
	var argv []string
	if *worker != "" {
		argv = strings.Fields(*worker)
	} else {
		self, err := os.Executable()
		check(err)
		argv = []string{self}
	}
	argv = append(argv, "-serve", "-limit", limit.String(), "-memlimit", fmt.Sprint(*memLimit), "-heapguard", fmt.Sprint(*heapGuard))
	var extra []string
	if *extraEnv != "" {
		extra = strings.Split(*extraEnv, ",")
	}
	if *out != "" {
		check(os.MkdirAll(*out, 0o755))
	}

	type job struct {
		name string
		seed uint64
		src  string
	}
	jobs := make(chan job)
	var (
		ran, skipped, failed, slow, heavy atomic.Int64
		mu                                sync.Mutex
		stats                             = map[string][]string{}
		kinds                             = map[string]int{}
		errs                              = map[string]int{}
		lastStats                         = map[string]string{}
	)
	stop := make(chan struct{})
	var stopOnce sync.Once
	var wg sync.WaitGroup
	for range max(*par, 1) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ws := make([]*jitdiff.Worker, len(ms))
			for i, m := range ms {
				w, err := jitdiff.NewWorker(argv, m, extra, *hang)
				check(err)
				ws[i] = w
			}
			defer func() {
				for _, w := range ws {
					_ = w.Close()
					mu.Lock()
					stats[w.Mode.Name] = append(stats[w.Mode.Name], w.Stats...)
					mu.Unlock()
				}
			}()
			for j := range jobs {
				ts := make([]jitdiff.Transcript, len(ws))
				for i, w := range ws {
					ts[i] = w.Run(j.src)
				}
				ref := ts[0]
				mu.Lock()
				for i, t := range ts {
					if t.Stats != "" {
						lastStats[ms[i].Name] = t.Stats
					}
				}
				kinds[ref.Kind]++
				if *outcomes && ref.Error != "" {
					errs[ref.Kind+": "+errClass(ref.Error+" "+firstLine(ref.Stack))]++
				}
				mu.Unlock()
				if ref.Skippable() {
					skipped.Add(1)
					if *verbose {
						fmt.Printf("%s: skipped (%s: %s)\n", j.name, ref.Kind, firstLine(ref.Error))
					}
					continue
				}
				ran.Add(1)
				bad := -1
				for i := 1; i < len(ts); i++ {
					if ts[i].OverHeap() {
						heavy.Add(1)
						fmt.Printf("%s: %s passed the heap guard (%d MiB live), the reference finished in %v\n", j.name, ms[i].Name, *heapGuard>>20, time.Duration(ref.Nanos).Round(time.Millisecond))
						continue
					}
					if ts[i].TimedOut() {
						slow.Add(1)
						fmt.Printf("%s: %s hit the time limit (%v), the reference ran %v\n", j.name, ms[i].Name, *limit, time.Duration(ref.Nanos).Round(time.Millisecond))
						continue
					}
					if !ref.Equal(ts[i]) {
						bad = i
						break
					}
				}
				if bad < 0 {
					if *verbose {
						fmt.Printf("%s: ok (%s, %d lines)\n", j.name, ref.Kind, len(ref.Out))
					}
					continue
				}
				k := failed.Add(1)
				report := fmt.Sprintf("%s: %s differs from %s\n%s", j.name, ms[bad].Name, ms[0].Name, ref.Diff(ts[bad]))
				minSrc := ""
				if *minimize {
					rw, tw := ws[0], ws[bad]
					minSrc = jitdiff.Minimize(j.src, func(s string) bool {
						a := rw.Run(s)
						if a.Skippable() {
							return false
						}
						b := tw.Run(s)
						// The same kind of failure: a crash stays a crash.
						if (ts[bad].Kind == "crash" || ts[bad].Kind == "hang" || ts[bad].Kind == "internal") && b.Kind != ts[bad].Kind {
							return false
						}
						return !a.Equal(b)
					}, 1500)
					a, b := rw.Run(minSrc), tw.Run(minSrc)
					report += fmt.Sprintf("minimized to %d lines; its diff:\n%s", strings.Count(minSrc, "\n"), a.Diff(b))
				}
				mu.Lock()
				fmt.Print(report)
				if minSrc != "" {
					fmt.Printf("--- minimized program\n%s---\n", minSrc)
				}
				mu.Unlock()
				if *out != "" {
					base := filepath.Join(*out, j.name)
					_ = os.WriteFile(base+".js", []byte(j.src), 0o644)
					_ = os.WriteFile(base+".txt", []byte(report), 0o644)
					if minSrc != "" {
						_ = os.WriteFile(base+".min.js", []byte(minSrc), 0o644)
					}
				}
				if int(k) >= *maxFails {
					stopOnce.Do(func() { close(stop) })
				}
			}
		}()
	}

	start := time.Now()
	feed := func(j job) bool {
		select {
		case jobs <- j:
			return true
		case <-stop:
			return false
		}
	}
	if *replay != "" {
		files := []string{*replay}
		if fi, err := os.Stat(*replay); err == nil && fi.IsDir() {
			files, err = filepath.Glob(filepath.Join(*replay, "*.js"))
			check(err)
		}
		for _, f := range files {
			b, err := os.ReadFile(f)
			check(err)
			if !feed(job{strings.TrimSuffix(filepath.Base(f), ".js"), 0, string(b)}) {
				break
			}
		}
	} else {
		for i := uint64(0); ; i++ {
			if *n > 0 && i >= uint64(*n) {
				break
			}
			if *n == 0 && (*dur == 0 || time.Since(start) >= *dur) {
				break
			}
			s := *seed + i
			if !feed(job{fmt.Sprintf("seed-%d", s), s, seedOf(s)}) {
				break
			}
		}
	}
	close(jobs)
	wg.Wait()
	ml := "no memory limit"
	if *memLimit > 0 {
		ml = fmt.Sprintf("memory limit %d", *memLimit)
	}
	fmt.Printf("jitdiff: %d programs compared, %d skipped, %d differ, %d slow, %d over the heap guard, in %v (modes %s, %s; reference outcomes %v)\n",
		ran.Load(), skipped.Load(), failed.Load(), slow.Load(), heavy.Load(), time.Since(start).Round(time.Second), *modes, ml, kinds)
	if *outcomes {
		keys := make([]string, 0, len(errs))
		for k := range errs {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return errs[keys[i]] > errs[keys[j]] })
		for _, k := range keys {
			fmt.Printf("%6d  %s\n", errs[k], k)
		}
	}
	for _, m := range ms {
		if s := lastStats[m.Name]; s != "" {
			fmt.Printf("JIT counters of a %s worker at its last program: %s\n", m.Name, s)
		}
	}
	for _, m := range ms {
		if s := stats[m.Name]; len(s) > 0 {
			fmt.Printf("stderr of the %s workers (first):\n%s\n", m.Name, indent(s[0]))
		}
	}
	if failed.Load() > 0 {
		os.Exit(1)
	}
}

// writeOverlay writes the files of mutant name of tree into dir, and
// dir/overlay.json, which go build -overlay reads.
func writeOverlay(name, tree, dir string) error {
	m, ok := jitdiff.FindMutant(name)
	if !ok {
		return fmt.Errorf("no mutant %q", name)
	}
	tree, err := filepath.Abs(tree)
	if err != nil {
		return err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return err
	}
	files, err := m.Apply(tree)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	replace := map[string]string{}
	for p, b := range files {
		dst := filepath.Join(dir, strings.ReplaceAll(p, "/", "_"))
		if err := os.WriteFile(dst, b, 0o644); err != nil {
			return err
		}
		replace[filepath.Join(tree, filepath.FromSlash(p))] = dst
	}
	b, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "overlay.json"), append(b, '\n'), 0o644)
}

// errClass is an error's text with its numbers and quoted parts removed.
func errClass(s string) string {
	s = firstLine(s)
	var b strings.Builder
	digits := false
	for _, r := range s {
		if r >= '0' && r <= '9' {
			if !digits {
				b.WriteByte('N')
			}
			digits = true
			continue
		}
		digits = false
		b.WriteRune(r)
	}
	t := b.String()
	if len(t) > 90 {
		t = t[:90]
	}
	return t
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}

func indent(s string) string {
	return "  " + strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n  ")
}

func check(err error) {
	if err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "jitdiff:", err)
	os.Exit(2)
}

// printCensus prints the opcodes by how many functions hold them, then the
// ones no program reached.
func printCensus(c *jitdiff.OpCensus) {
	fmt.Printf("%d programs (%d did not compile), %d functions\n", c.Programs, c.Errors, c.Functions)
	var used, unused []bytecode.Op
	for i := range bytecode.OpCount {
		op := bytecode.Op(i)
		if c.Ops[i] > 0 {
			used = append(used, op)
		} else {
			unused = append(unused, op)
		}
	}
	sort.SliceStable(used, func(a, b int) bool { return c.FuncsWith[used[a]] > c.FuncsWith[used[b]] })
	fmt.Printf("%-20s %10s %10s\n", "op", "count", "functions")
	for _, op := range used {
		fmt.Printf("%-20s %10d %10d\n", op, c.Ops[op], c.FuncsWith[op])
	}
	names := make([]string, len(unused))
	for i, op := range unused {
		names[i] = op.String()
	}
	fmt.Printf("%d of %d opcodes never occur: %s\n", len(unused), bytecode.OpCount, strings.Join(names, " "))
}
