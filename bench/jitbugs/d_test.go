package jitbugs

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/MoeForge/moejs/bench/jitdiff"
)

// dPrograms are the reproducers of the D tier's bugs, by the name their
// child process runs them under.
var dPrograms = map[string]string{
	// Regression , for-of: IterNext's record is r4..r6 in f0, and r5, r6 were
	// LoadInt 0 (Array.of's arguments) before it: the region at the inner
	// loop takes them as the constant 0 and every exit writes 0 back to
	// the iterator's index, so from the third call on the for-of runs
	// past the array's two elements.
	"iterator-forof": `function f0(p0) {
  var a0 = Array.of(0, 0);
  var k = 0;
  for (const v1 of a0.slice(0, 12)) {
    for (let i2 = 0; i2 < 11; i2++) { try {} catch (e) {} }
    out("L4", p0, k++);
  }
}
function* G0(n) { for (let i = 0; i < n; i++) { out("G", i); yield f0(i); } }
for (const v of G0(5)) ;`,
	// Regression , for-in (jitdiff seed 1667, minimized): ForInInit's record
	// is r10..r13 in f0, and r10 was LoadInt 3 (n0 /= 3) before it: the
	// region writes 3 back as the record's key list, and the next
	// ForInNext dereferences nil (an InternalError).
	"iterator-forin": `function P2(x, y) {
  this.a = x;
  this.b = y;
  this.y = 0;
}
P2.prototype.m0 = function (z) { return 0 * z + 0; };
P2.prototype.m1 = function (z) { return this.a + z; };
function f0(p0) {
  var n0 = 0, n1 = 255, n2 = Math.pow(1073741824, Math.round(5e-324)), o0 = { a: 1 }, o1 = new P2(3, "a"), a0 = new Array(4), s0 = "b".charAt(255), x0 = new P2(-0, [1.7976931348623157e308, , 2]);
  if (Object.is(+((n2 - 8)), -0)) {
  } else {
    n0 /= 3;
    for (var v1 in o1) {
      for (let i2 = 0, e3 = 12; i2 < e3; i2++) {
        o0 = Object.create(o0);
      }
    }
  }
  out("done", n0, Object.getPrototypeOf(o0) !== null);
}
f0(undefined);`,
	// Regression (jitdiff seed 3782, minimized): the region of the outer loop
	// takes in the for-in's body but not its header (ForInNext), so the
	// body's blocks have no predecessor, and the break's edge brings their
	// values into a phi after the switch: the emitter finds no register
	// for it (an InternalError at the region's compile).
	"unreachable-loop": `var FUEL = 40000;
var STEPS = 300000;
function f0() {
  var o1 = { a: 1 };
  for (let i1 = 267; i1 >= 0; i1--) {
    switch (0 & 3) {
    case 0:
      for (var v2 in o1) {
        if (--FUEL < 0 || --STEPS < 0) break;
      }
    default:
      if (i1 === 2) o1 = typeof [1, 2, 3];
    }
  }
}
f0(); f0();
out("fuel", FUEL, STEPS);`,
	// Regression (FuzzJITDiff, minimized): c4 += 1 on a const always throws, so
	// the outer loop goes on only through the catch; the entry-constant
	// analysis follows no handler edge, sees the loop's Dec r10 as dead,
	// and the region takes i1 (r10) as the constant 9: i1 === 1 is never
	// true there, and n0 keeps 65536 where the interpreter has an array.
	"handler-constants": `function f0(p0) {
  var n0 = 65536, n1 = 0, n2 = 0, o0 = { a: 1e21, b: 4 }, o1 = { a: 0, b: 8 }, a0 = [Math.floor(4294967295), null, 0], s0 = "".slice(-2147483649, 3), x0 = { a: 1 };
  for (let i1 = 9; i1 > 0; i1--) {
    var w3 = 8;
    while (w3-- > 0) {
      if (i1 === 1) n0 = [-2147483649, 6, n0];
    }
    {
      const c4 = x0;
      try { c4 += 1; } catch (e) { 0; }
    }
  }
  if (0 <= 0) throw (n1 ^ n0);
}
function main() {
  var res = [];
  for (let r = 0; r < 2; r++) {
    try { res.push(f0(r, 0)); } catch (e) { out("E f0", e); }
  }
}
main();`,
	// Regression: String(x0)'s argument register gets x0's entry constant by a
	// Move inside the region, and the exit to the call drops its
	// write-back: the call reads the slot's stale value (0).
	"argument-writeback": `function f(p) {
  var x0 = 1, o1 = 0;
  for (let i3 = 3; i3 >= 0; i3--) {
    for (let i8 = 0; i8 < 10; i8++) { if (i3 === 0) o1 = String(x0); }
  }
  out("o1", p, o1);
}
for (let r = 0; r < 4; r++) f(r);`,
	// Regression again (FuzzJITDiff, minimized): case 3's body is cut off by
	// the exit at TypeofIs (pc 34), its edge to pc 67 brings n1 (r2) of
	// the unreachable path into a double phi, and the compile panics
	// with "... has no floating-point register".
	"unreachable-fpr": `function f3(p0) {
  var n0 = 0, n1 = 0, n2 = 0x3fff, o0 = { b: null, a: 0, c: 8 }, o1 = { a: 0x3fff, b: [0, 1] }, a0 = [-2147483649, -Infinity, -Infinity], s0 = 0, x0 = (0).toString(2);
  for (let i30 = 54; i30 >= 0; i30--) {
    switch (0 & 3) {
    case 0:
      break;
    case 3:
      switch (((typeof p0 === "string") | 0) & 3) {
      case 0:
        o1 = o0 !== null && typeof o0 === "object" && Object.keys(o0).length < 50 ? { ...o0, a: Math.sign(n2) } : o0;
      }
      break;
    }
    for (let i35 = 0; i35 <= 1; i35++) {
      n1 /= 0;
    }
  }
}
function main() {
  var res = [];
  for (let r = 0; r < 2; r++) {
    try { res.push(f3(3, [, 1])); } catch (e) { 0; }
  }
}
main();`,
	// Regression: the compiler folds 0x3fff === 1e21 and jumps over the
	// branch's p, so that pc is dead bytecode; the region holds it, its
	// block has no predecessor and joins the reachable code, and the
	// phis there lose n1++'s results.
	"dead-bytecode": `function f(p) {
  var n1 = 2, s = 0;
  for (let i = 0; i < 40; i++) {
    s += n1++ + ((i & 1) === 0 && 0x3fff === 1e21 ? p : i);
  }
  out("n1", p, n1, s);
}
for (let r = 0; r < 3; r++) f(r);`,
	// Regression , a wrong result (FuzzJITDiff, minimized): in f0 the exit at
	// Math.trunc's call (pc 42) cuts off the blocks after it, and the
	// loop's latch takes i4 from them (addi v99 1, v99 a param of the
	// cut-off blocks): f0's loop ends after about one of its 9 rounds, so
	// f1's recursion goes deeper per STEPS and throws RangeError ("E f1
	// 0") where the interpreter ends.
	"unreachable-result": `var STEPS = 20000;
function f0() {
  var n0 = 0, n1 = 7, n2 = 0, o0 = { a: -1, b: false }, o1 = { a: 1 }, a0 = Array.of(4294967296, 0x3fff), s0 = typeof null, x0 = 0;
  for (let i4 = 0, e5 = 9; i4 <= e5 - 1; i4++) {
    if (--STEPS < 0) break;
    if (n0 === 2147483647 && n2 === 7) {
      if (Math.trunc(n1) != ((typeof x0 == "string" && 0 === 0 ? i4 : i4) << 0)) {
      }
    } else {
      x0 = 8;
    }
  }
}
function f1(p0, p1) {
  var n0 = 0, n1 = 0, n2 = 8, o0 = { a: 1 }, o1 = { a: Math.trunc(3), b: 0 }, a0 = [0, 1], s0 = ` + "`" + `t${6}` + "`" + `, x0 = [5e-324, 0, -1.5];
  for (let i7 = 58; i7 >= 0; i7--) {
  }
  o1 = { a: 0, b: f0() };
  o1 = { a: (s0.charCodeAt(n1) | 0), b: x0 };
  for (var v10 in o0) {
    for (let i11 = 7; i11 > 0; i11--) {
      if (--STEPS < 0) break;
      switch (0 & 3) {
      case 0:
        if (Object.is(f1(x0, x0), -0)) continue;
      }
    }
  }
}
function main() {
  var res = [];
  for (let r = 0; r < 2; r++) {
    try { res.push(f1(0xfffffff, r, 9)); } catch (e) { out("E f1", 0); }
  }
}
main();`,
	// Regression (FuzzJITDiff, minimized): the region at f1's outer
	// loop (pc 82) exits at once at pc 29, so the blocks from pc 30 on are
	// lowered but unreachable, and the fs19k loop among them keeps only its
	// back edge: header (pc 61), latch and the inlined closure's block each
	// have one predecessor. Sealing the reachable code reads r19 into that
	// cycle, readVarRec follows single predecessors round it forever, and
	// the process dies of a Go stack overflow (fatal, not a panic: no
	// recover, strict or not).
	"unreachable-cycle": `function dump(v, d) {
}
function f0(p0) {
}
function f1(p0) {
  var n0 = 0, n1 = 0.1, n2 = 0, o0 = { a: 1 }, o1 = { a: 1 }, a0 = [0, 1], s0 = "".slice(2147483647, 5), x0 = 3;
  var w14 = 10;
  while (w14-- > 0) {
    for (let i15 = 0; i15 < 6; i15++) {
      for (var v16 in o1) {
      }
      for (let i18 = 5; i18 >= 0; i18--) {
        var fs19 = [];
        for (let i20 = 0; i20 < 11; i20++) fs19.push(function () { return i20 * i20 + n2; });
        for (var fs19k = 0; fs19k < fs19.length; fs19k++) n1 += fs19[fs19k]();
      }
      out(dump({ a: 0, b: f0(x0) }));
    }
  }
}
function f2(p0, p1, p2) {
  for (let i24 = 8; i24 >= 0; i24--) {
    var w25 = 7;
    while (w25-- > 0) {
      p0 = f1(typeof 0);
    }
  }
}
function main() {
  var res = [];
  for (let r = 0; r < 2; r++) {
    try { res.push(f2(r, { a: 1, b: 2 }, r)); } catch (e) { 0; }
  }
}
main();`,
	// mergeRegion (internal/jit/opt/merge.go): a loop that reads one
	// property of one object in several blocks, stores it through another
	// register that holds the same object (and, on other rounds, another
	// object), stores other properties in between, and reads a global
	// that it also writes. A merge that let a load outlive a store of its
	// name through an alias prints other sums.
	"merge-alias": `var G = 1;
function run(a, b, n) {
  var s = 0;
  for (var i = 0; i < n; i++) {
    s = s + a.x;
    if ((i & 3) == 1) { b.x = b.x + i; }
    s = s + a.x * 2;
    if (i > 5) { a.y = s & 255; s = s + a.x + a.y; }
    b.y = i;
    s = s + a.y + G;
    G = G + (s & 1);
    s = s & 0xffffff;
  }
  return s;
}
function sched(q, n) {
  var s = 0;
  for (var k = 0; k < n; k++) {
    var c = q.cur;
    if (c.v > 2) { s = s + c.v; } else { s = s - 1; }
    q.id = c.v;
    var r = q.cur;
    r.v = (r.v + 3) & 7;
    s = s + q.cur.v + c.v;
    q.cur = c.next;
  }
  return s;
}
function main() {
  for (var r = 0; r < 4; r++) {
    var o = { x: 1, y: 2 }, p = { x: 5, y: 7 };
    out(run(o, o, 400) + " " + o.x + " " + o.y + " " + G);
    out(run(o, p, 400) + " " + o.x + " " + p.x + " " + G);
    var n3 = { v: 3, next: null }, n2 = { v: 2, next: n3 }, n1 = { v: 1, next: n2 };
    n3.next = n1;
    var q = { cur: n1, id: 0 };
    out(sched(q, 500) + " " + q.id + " " + n1.v + " " + n2.v + " " + n3.v);
  }
}
main();`,
	// Regression: a store of a number to a Uint32Array element in a region.
	"uint32-store": `function f(p) {
  var t = new Uint32Array(4);
  var vals = [5, -1, 4294967295, 4294967301, 1.5, -2.5, 2147483648, NaN];
  for (var k in {a: 1, b: 2}) {
    var w = 10;
    while (w-- > 0) { t[w & 3] = vals[(w + p) & 7]; t[0] = 5; }
  }
  out("t", p, t[0], t[1], t[2], t[3]);
}
function* G(n) { for (let i = 0; i < n; i++) yield f(i); }
for (const v of G(8)) ;`,
}

// dRegions is the count of D regions the JIT's counters report.
var dRegions = regexp.MustCompile(`moejs-jit: D regions (\d+)`)

// runD runs the program named name in two child processes, interpreted
// and under the JIT at threshold 1 with D regions (strict: a region
// compiler panic is not recovered), and returns both
// transcripts (the out lines, the outcome and the error) and how many D
// regions the JIT made (-1: it printed no D counters: no moejs_jit tag,
// or a tree without the D tier).
func runD(t *testing.T, name string) (interp, jit string, regions int) {
	t.Helper()
	child := func(env ...string) string {
		cmd, cancel := childCommand("-test.run", "^TestDChild$", "-test.count=1")
		defer cancel()
		cmd.Env = append(os.Environ(), "JITBUGS_CHILD="+name, "MOEJS_JIT_STATS=1")
		cmd.Env = append(cmd.Env, env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("child %s %v: %v\n%s", name, env, err, out)
		}
		return string(out)
	}
	transcript := func(out string) string {
		var b strings.Builder
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "| ") {
				b.WriteString(l[2:])
				b.WriteByte('\n')
			}
		}
		return b.String()
	}
	i := child("MOEJS_JIT=0")
	// MOEJS_JIT_STRICT=1: a panic of D's region compiler fails the run
	// (without it, a tree that recovers such panics makes no region and the
	// program matches whether the bug is there or not).
	j := child("MOEJS_JIT=1", "MOEJS_JIT_THRESHOLD=1", "MOEJS_JIT_OPT=1", "MOEJS_JIT_STRICT=1")
	regions = -1
	for _, m := range dRegions.FindAllStringSubmatch(j, -1) {
		n, _ := strconv.Atoi(m[1])
		regions = max(regions, n)
	}
	return transcript(i), transcript(j), regions
}

// TestDChild is the child process of runD; it does nothing in a plain run.
func TestDChild(t *testing.T) {
	name := os.Getenv("JITBUGS_CHILD")
	src, ok := dPrograms[name]
	if !ok {
		t.Skip("the child of runD")
	}
	tr := jitdiff.Run(src, jitdiff.Options{})
	for _, l := range tr.Out {
		fmt.Printf("| %s\n", l)
	}
	fmt.Printf("| kind %s, result %s, error %s\n", tr.Kind, tr.Result, tr.Error)
	fmt.Println(tr.Stats)
}

// checkD runs each program under the interpreter and under D and fails when
// the transcripts differ. It skips when the JIT printed no D counters (no
// tag, or no D tier here), and when D made no region and nothing differs
// (a region whose compile panics is not counted as made).
func checkD(t *testing.T, names ...string) {
	if testing.Short() {
		t.Skip("child processes")
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			interp, jit, regions := runD(t, name)
			if regions < 0 {
				t.Skip("the JIT printed no D counters: build with -tags moejs_jit on a tree with the D tier")
			}
			if interp != jit {
				t.Errorf("the D tier (%d regions) differs from the interpreter\n--- interpreter\n%s--- MOEJS_JIT=1 MOEJS_JIT_THRESHOLD=1 MOEJS_JIT_STRICT=1\n%s", regions, interp, jit)
			} else if regions == 0 {
				t.Skip("D made no region, so the program checks nothing here")
			}
		})
	}
}

// Entry-constant analysis must invalidate all iterator record writes,
// including multi-register writes and overlapping call windows.
func TestBug10DEntryConstantsMissIteratorWrites(t *testing.T) {
	checkD(t, "iterator-forof", "iterator-forin")
}

// Uint32Array stores need integer conversion even though loads use
// doubles to represent the full unsigned range.
func TestBug11DUint32StoreDouble(t *testing.T) {
	checkD(t, "uint32-store")
}

// Blocks cut off by exits must be removed with their phi operands before
// register allocation; their values have no reachable definitions.
func TestBug12DLoopBodyWithoutHeader(t *testing.T) {
	checkD(t, "unreachable-loop", "unreachable-fpr", "unreachable-result")
}

// Entry-constant analysis must follow exception edges and invalidate the
// handler register, including writes before an instruction throws.
func TestBug13DEntryConstantsMissHandlerEdges(t *testing.T) {
	checkD(t, "handler-constants")
}

// An entry constant moved to another register still needs write-back.
// Only a value remaining in its original slot can omit the store.
func TestBug14DEntryConstantMovedNotWrittenBack(t *testing.T) {
	checkD(t, "argument-writeback")
}

// Unreachable bytecode must not contribute phi operands or overwrite
// values produced by reachable blocks.
func TestBug15DDeadBytecodeInRegion(t *testing.T) {
	checkD(t, "dead-bytecode")
}

// Prune unreachable blocks before sealing SSA: a cycle with no reachable
// entry otherwise recurses through its predecessors indefinitely.
func TestBug17DSealWalksUnreachableCycle(t *testing.T) {
	checkD(t, "unreachable-cycle")
}

// TestDMergeAlias checks opt's merge of guards and loads across a region
// (mergeRegion) against the interpreter: stores through an alias of the
// object a loop reads, stores of other properties, a global read and
// written in the loop. The planted mutant that skips the kill of a
// property's loads at a store of that name (merge.go, step) makes it
// differ.
func TestDMergeAlias(t *testing.T) {
	checkD(t, "merge-alias")
}
