package opt

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/compiler"
	"github.com/MoeForge/moejs/syntax"
)

// loopsByDominance is loops as it was before the reverse-postorder test
// and the bit sets: every edge whose target dominates its source, by the
// walk up the dominator tree alone, and the body in a map.
func (g *cfg) loopsByDominance() []*loop {
	idom, _ := g.dominators()
	byHeader := map[int]*loop{}
	sets := map[*loop]map[int]bool{}
	var out []*loop
	for i := range g.ins {
		for _, s := range g.succ[i] {
			if idom[s] < 0 || !dominates(idom, s, i) {
				continue
			}
			l := byHeader[s]
			if l == nil {
				l = &loop{header: s, latch: i}
				sets[l] = map[int]bool{s: true}
				byHeader[s] = l
				out = append(out, l)
			} else if g.ins[i].pc > g.ins[l.latch].pc {
				l.latch = i
			}
			set := sets[l]
			stack := []int{i}
			for len(stack) > 0 {
				x := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if set[x] {
					continue
				}
				set[x] = true
				stack = append(stack, g.pred[x]...)
			}
		}
	}
	for _, l := range out {
		for i := range sets[l] {
			l.body = append(l.body, i)
		}
		sort.Ints(l.body)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].header < out[j].header })
	return out
}

// succPredBySlices is buildCFG's normal flow as it was: a slice per
// instruction from successors.
func succPredBySlices(fn *bytecode.Function, ins []insn, index []int) (succ, pred [][]int) {
	succ = make([][]int, len(ins))
	pred = make([][]int, len(ins))
	for i := range ins {
		for _, pc := range ins[i].successors() {
			if pc < 0 || pc > len(fn.Code) {
				continue
			}
			j := index[pc]
			if j < 0 || j >= len(ins) {
				continue
			}
			succ[i] = append(succ[i], j)
			pred[j] = append(pred[j], i)
		}
	}
	return
}

// loopsSame checks that loops finds what loopsByDominance does in every
// function of root.
func loopsSame(t *testing.T, name string, root *bytecode.Function) (fns, loops int) {
	t.Helper()
	var walk func(f *bytecode.Function)
	walk = func(f *bytecode.Function) {
		g := buildCFG(f)
		succ, pred := succPredBySlices(f, g.ins, g.index)
		if !reflect.DeepEqual(g.succ, succ) || !reflect.DeepEqual(g.pred, pred) {
			t.Errorf("%s: %s: flowCFG's edges differ from successors'", name, f.Name)
		}
		if h := flowCFG(f); !reflect.DeepEqual(h.succ, g.succ) || !reflect.DeepEqual(h.pred, g.pred) {
			t.Errorf("%s: %s: flowCFG and buildCFG differ", name, f.Name)
		}
		got, want := g.loops(), g.loopsByDominance()
		fns++
		loops += len(want)
		if len(got) != len(want) {
			t.Errorf("%s: %s: %d loops, want %d", name, f.Name, len(got), len(want))
		} else {
			for k := range got {
				a, b := got[k], want[k]
				if a.header != b.header || a.latch != b.latch || !reflect.DeepEqual(a.body, b.body) {
					t.Errorf("%s: %s: loop %d: header %d latch %d body %v, want header %d latch %d body %v",
						name, f.Name, k, a.header, a.latch, a.body, b.header, b.latch, b.body)
				}
				in := map[int]bool{}
				for _, i := range b.body {
					in[i] = true
				}
				for i := -1; i <= len(g.ins)+64; i++ {
					if a.has(i) != in[i] {
						t.Errorf("%s: %s: loop %d: has(%d) = %v", name, f.Name, k, i, a.has(i))
					}
				}
			}
		}
		for _, c := range f.Children {
			walk(c)
		}
	}
	walk(root)
	return
}

func compileScript(t *testing.T, name, src string) *bytecode.Function {
	t.Helper()
	s, err := syntax.ParseScript(name, src, syntax.Options{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := compiler.CompileScript(s)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// TestLoopsRPO: the reverse-postorder test in loops drops no back edge.
// The programs are hand-written shapes (nested, rotated, continue and
// break, labelled, switch, handlers, do-while, unreachable code), random
// nests of them, and the V8 suite's files when they are on disk
// ($MOEJS_V8_DIR or ~/.cache/moejs/v8-v7).
func TestLoopsRPO(t *testing.T) {
	fixed := []string{
		`function a(n) { var s = 0; for (var i = 0; i < n; i++) for (var j = 0; j < i; j++) s += j; return s; }`,
		`function b(n) { var i = 0; while (i < n) { if (i & 1) { i += 3; continue; } if (i > 50) break; i++; } do { i--; } while (i > 0); return i; }`,
		`function c(o) { var s = 0; outer: for (var k in o) { for (var j = 0; j < 3; j++) { if (j === 2) continue outer; if (k === "x") break outer; s++; } } return s; }`,
		`function d(n) { var s = 0; for (;;) { try { if (n-- < 0) break; s += n; } catch (e) { s = -1; } finally { s++; } } return s; }`,
		`function e(n) { var s = 0; for (var i = 0; i < n; i++) { switch (i % 4) { case 0: s++; break; case 1: continue; case 2: s += 2; default: s--; } } return s; }`,
		`function f(n) { while (true) { return n; } for (var i = 0; i < n; i++) n++; return 0; }`,
		`function g(a) { var s = 0; for (const x of a) { for (let y = x; y > 0; y--) { if (y === 3) break; s += y; } } return s; }`,
		`function h(n) { var s = 0, i = 0; l1: while (i < n) { var j = 0; l2: do { j++; if (j > 5) continue l1; if (j === i) break l2; s += j; } while (j < 10); i++; } return s; }`,
	}
	var fns, loops int
	for k, src := range fixed {
		a, b := loopsSame(t, fmt.Sprintf("fixed %d", k), compileScript(t, "fixed.js", src))
		fns, loops = fns+a, loops+b
	}
	rng := rand.New(rand.NewSource(1))
	for seed := 0; seed < 300; seed++ {
		src := "function r(n, o) { var s = 0, i = 0, j = 0, k = 0;\n" + randomLoops(rng, 4) + "\nreturn s; }"
		a, b := loopsSame(t, fmt.Sprintf("random %d", seed), compileScript(t, "random.js", src))
		fns, loops = fns+a, loops+b
	}
	dir := os.Getenv("MOEJS_V8_DIR")
	if dir == "" {
		if h, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(h, ".cache", "moejs", "v8-v7")
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.js"))
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		s, err := syntax.ParseScript(f, string(src), syntax.Options{})
		if err != nil {
			continue
		}
		root, err := compiler.CompileScript(s)
		if err != nil {
			continue
		}
		a, b := loopsSame(t, filepath.Base(f), root)
		fns, loops = fns+a, loops+b
	}
	t.Logf("%d functions, %d loops (%d V8 files)", fns, loops, len(files))
}

// randomLoops returns a random nest of loops and branches, depth deep at
// most.
func randomLoops(rng *rand.Rand, depth int) string {
	var b strings.Builder
	n := 1 + rng.Intn(3)
	for range n {
		v := []string{"i", "j", "k"}[rng.Intn(3)]
		body := "s++;"
		if depth > 0 && rng.Intn(3) != 0 {
			body = randomLoops(rng, depth-1)
		}
		switch rng.Intn(8) {
		case 0:
			fmt.Fprintf(&b, "for (%s = 0; %s < n; %s++) { %s }\n", v, v, v, body)
		case 1:
			fmt.Fprintf(&b, "while (%s++ < n) { if (s > 9) break; %s }\n", v, body)
		case 2:
			fmt.Fprintf(&b, "do { %s; if (s & 1) continue; s--; } while (%s-- > 0);\n", body, v)
		case 3:
			fmt.Fprintf(&b, "if (s > %d) { %s } else { s--; }\n", rng.Intn(5), body)
		case 4:
			fmt.Fprintf(&b, "try { %s } catch (e) { s = 0; }\n", body)
		case 5:
			fmt.Fprintf(&b, "for (var q in o) { if (q === 'a') continue; %s }\n", body)
		case 6:
			fmt.Fprintf(&b, "switch (s %% 3) { case 0: %s break; case 1: s++; default: s--; }\n", body)
		default:
			fmt.Fprintf(&b, "for (;;) { if (%s++ > n) break; %s }\n", v, body)
		}
	}
	return b.String()
}

type allHot struct{}

func (allHot) Site(int) Site        { return Site{Count: 1} }
func (allHot) BackEdges(int) uint32 { return 1 }

// BenchmarkSelectRegionsV8 is the D tier's work at each compile
// (engine.jitNewD): SelectRegions with every loop hot, over every function
// of the V8 suite's file $MOEJS_V8_FILE (regexp.js by default).
func BenchmarkSelectRegionsV8(b *testing.B) {
	dir := os.Getenv("MOEJS_V8_DIR")
	if dir == "" {
		h, _ := os.UserHomeDir()
		dir = filepath.Join(h, ".cache", "moejs", "v8-v7")
	}
	name := os.Getenv("MOEJS_V8_FILE")
	if name == "" {
		name = "regexp.js"
	}
	src, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		b.Skip(err)
	}
	s, err := syntax.ParseScript(name, string(src), syntax.Options{})
	if err != nil {
		b.Fatal(err)
	}
	root, err := compiler.CompileScript(s)
	if err != nil {
		b.Fatal(err)
	}
	var fns []*bytecode.Function
	var walk func(f *bytecode.Function)
	walk = func(f *bytecode.Function) {
		fns = append(fns, f)
		for _, c := range f.Children {
			walk(c)
		}
	}
	walk(root)
	o := Options{MinBackEdges: 1}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		for _, f := range fns {
			SelectRegions(f, allHot{}, o)
		}
	}
}
