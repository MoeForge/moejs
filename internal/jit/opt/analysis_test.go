package opt

import (
	"testing"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/compiler"
	"github.com/MoeForge/moejs/syntax"
)

func compileFn(t *testing.T, src, name string) *bytecode.Function {
	t.Helper()
	s, err := syntax.ParseScript("test.js", src, syntax.Options{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := compiler.CompileScript(s)
	if err != nil {
		t.Fatal(err)
	}
	var find func(f *bytecode.Function) *bytecode.Function
	find = func(f *bytecode.Function) *bytecode.Function {
		if f.Name == name {
			return f
		}
		for _, c := range f.Children {
			if r := find(c); r != nil {
				return r
			}
		}
		return nil
	}
	fn := find(root)
	if fn == nil {
		t.Fatalf("no function %q", name)
	}
	bytecode.MarkOverlapCalls(fn)
	return fn
}

// TestConstantsAtHandlerEdges: the assignment to a const always
// throws, so the outer loop's decrement of i runs only after the handler;
// following the normal flow alone, it looked dead and i stayed 9 at the
// inner loop's header.
func TestConstantsAtHandlerEdges(t *testing.T) {
	fn := compileFn(t, `function f(g) {
		for (let i = 9; i > 0; i--) {
			var w = 8;
			while (w-- > 0) { if (i === 1) g(); }
			{ const c = 1; try { c += 1; } catch (e) { 0; } }
		}
	}`, "f")
	g := buildCFG(fn)
	ls := g.loops()
	if len(ls) == 0 {
		t.Fatal("no loop")
	}
	for _, l := range ls {
		pc := g.ins[l.header].pc
		for r, k := range g.constantsAt(pc) {
			if k == 9 {
				t.Errorf("r%d is 9 at the loop header at pc %d, though the handler's path decrements i", r, pc)
			}
		}
	}
}

// TestConstantsAtPaths: a register is a constant at a pc only when every
// path from the entry defines it with that constant. A parameter set on
// one path (x) is not, since the entry defines every register as varying;
// a constant on both paths (k) and one set before the branch (c) are; two
// constants that differ (d) or the same constant on one path and a
// variable on the other (v) are not.
func TestConstantsAtPaths(t *testing.T) {
	fn := compileFn(t, `function f(a, x, y) {
		var c = 3, k, d, v;
		if (a) { x = 5; k = 7; d = 1; v = 2; } else { k = 7; d = 2; v = y; }
		for (var i = 0; i < 3; i++) a = a + x + c + k + d + v;
		return a;
	}`, "f")
	g := buildCFG(fn)
	ls := g.loops()
	if len(ls) != 1 {
		t.Fatalf("%d loops", len(ls))
	}
	got := map[float64]bool{}
	for _, k := range g.constantsAt(g.ins[ls[0].header].pc) {
		got[k] = true
	}
	for k, want := range map[float64]bool{5: false, 3: true, 7: true, 1: false, 2: false} {
		if got[k] != want {
			t.Errorf("%v constant at the loop header: %v, want %v (all: %v)\n%s", k, got[k], want, got, bytecode.Disassemble(fn))
		}
	}
}

// TestLivenessFixpoint checks that liveness solves its equations on loops
// around nested protected ranges: every instruction's live-in holds what
// it reads, what its normal successors need that it does not write, and
// everything its handlers need.
func TestLivenessFixpoint(t *testing.T) {
	fn := compileFn(t, `function f(g, n) {
		var a = 0, b = 1, c = 2, d = 3, e = 4, s = 0;
		for (let i = 0; i < n; i++) {
			try {
				for (let j = 0; j < n; j++) {
					try {
						try { s += g(a); } catch (x1) { a = b; continue; }
						try { s += g(b); } finally { b = c; }
					} catch (x2) { c = d; if (j > 3) break; }
				}
				try { s += g(c); } catch (x3) { d = e; }
			} catch (x4) { e = s; }
		}
		return a + b + c + d + e + s;
	}`, "f")
	g := buildCFG(fn)
	if g.exc == nil {
		t.Fatal("no handler edges")
	}
	live := g.liveness()
	for i := range g.ins {
		want := g.reads[i]
		for _, s := range g.succ[i] {
			want = want.union(live[s].minus(g.writes[i]))
		}
		for _, e := range g.excOf(i) {
			want = want.union(live[e.to])
		}
		if want.minus(live[i]) != (regSet{}) {
			t.Errorf("pc %d (%v): live-in %v lacks %v", g.ins[i].pc, g.ins[i].op, live[i], want.minus(live[i]))
		}
	}
}
