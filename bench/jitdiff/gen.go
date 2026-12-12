// Package jitdiff is the differential test of moejs's JIT against its
// interpreter: a generator of random JavaScript programs that stay inside
// what the JIT compiles (plain functions; generators, async functions and
// direct eval only at the edges, calling into plain ones), a runner that
// records everything a program makes observable, servers that run programs
// in child processes with the JIT's run-time switches set per mode, and a
// minimizer for the programs whose transcripts differ.
//
// The JIT reads its switches (MOEJS_JIT, MOEJS_JIT_THRESHOLD,
// MOEJS_JIT_OPT) once per process, so each mode is a process of its own.
// Programs are deterministic: the same seed gives the same source, and the
// same source the same transcript under the interpreter (no clocks, no
// Math.random, no weak references). Every loop is bounded by a counter its
// body does not write or by a copy of what it walks, recursion by a depth
// argument or by the engine's call depth limit, calls by a global FUEL
// counter that every generated function decrements on entry, and loop
// iterations of the whole program by a global STEPS counter.
package jitdiff

import (
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"sort"
	"strings"
)

// Source is where the generator's choices come from.
type Source interface {
	// Intn returns a choice in [0, n); 0 when n <= 1.
	Intn(n int) int
}

type randSource struct{ r *rand.Rand }

// NewRandSource returns the choices of a PCG generator seeded with seed.
func NewRandSource(seed uint64) Source {
	return randSource{rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}
}

func (s randSource) Intn(n int) int {
	if n <= 1 {
		return 0
	}
	return s.r.IntN(n)
}

type byteSource struct {
	b    []byte
	i    int
	rest Source
}

// NewByteSource reads the choices from b, two bytes each, so that a small
// change of b (what a fuzzer mutates) changes one choice. Past the end of b
// they come from a PCG seeded with b's hash.
func NewByteSource(b []byte) Source {
	h := fnv.New64a()
	h.Write(b)
	return &byteSource{b: b, rest: NewRandSource(h.Sum64())}
}

func (s *byteSource) Intn(n int) int {
	if n <= 1 {
		return 0
	}
	if s.i+2 <= len(s.b) {
		v := int(s.b[s.i])<<8 | int(s.b[s.i+1])
		s.i += 2
		return v % n
	}
	return s.rest.Intn(n)
}

// Feature is a group of constructs the generator may emit.
type Feature uint32

const (
	FeatNumbers    Feature = 1 << iota // int32 edges, -0, NaN, overflow, typed arrays
	FeatShapes                         // property adds and deletes mid-loop, prototype changes
	FeatArrays                         // holes, length changes, push/pop, out-of-bounds writes
	FeatAccessors                      // getters and setters, also throwing ones
	FeatExceptions                     // throw and catch across calls, finally
	FeatRecursion                      // bounded recursion, trees, the call depth limit
	FeatClosures                       // closures over locals and loop bindings, nested functions
	FeatAlloc                          // allocation in loops
	FeatStrings                        // concatenation, slices, conversions
	FeatCoercion                       // valueOf and toString in arithmetic and concatenation
	FeatCallbacks                      // map, sort, reduce, call, apply, bind
	FeatMixed                          // generators, async functions, direct eval calling plain functions
	FeatArguments                      // the arguments object, missing and extra arguments
	FeatModern                         // classes, spread, destructuring, templates, regexps, ?? and ?., TDZ
	featEnd
	FeatAll = featEnd - 1
)

var featNames = []string{"numbers", "shapes", "arrays", "accessors", "exceptions", "recursion",
	"closures", "alloc", "strings", "coercion", "callbacks", "mixed", "arguments", "modern"}

func (f Feature) String() string {
	var s []string
	for i, n := range featNames {
		if f&(1<<i) != 0 {
			s = append(s, n)
		}
	}
	return strings.Join(s, ",")
}

// ParseFeatures reads a comma-separated list of feature names, or "all".
func ParseFeatures(s string) (Feature, error) {
	if s == "" || s == "all" {
		return FeatAll, nil
	}
	var f Feature
	for _, w := range strings.Split(s, ",") {
		found := false
		for i, n := range featNames {
			if n == w {
				f |= 1 << i
				found = true
			}
		}
		if !found {
			return 0, fmt.Errorf("jitdiff: no feature %q (have %s)", w, strings.Join(featNames, ","))
		}
	}
	return f, nil
}

// Config sizes a program.
type Config struct {
	Funcs    int     // plain functions f0..fN-1 (default 5)
	Stmts    int     // statements at the top of each body (default 8)
	Rounds   int     // times main calls each function (default 2)
	Features Feature // default FeatAll
	Strict   int     // 0: sloppy; 1: the whole program strict; 2: some functions strict
	Steps    int     // loop iterations of the whole program, STEPS (default 300000)
	Fuel     int     // calls of generated functions, FUEL (default 40000)
	Small    bool    // no call depth probes, small trees and loops: for the fuzz target
}

// SmallSeed is Seed with SmallConfig.
func SmallSeed(seed uint64, features Feature) string {
	src := NewRandSource(seed)
	return Generate(src, SmallConfig(src, features))
}

// SmallConfig is RandomConfig for the fuzz target: programs that run in
// tens of milliseconds even in a coverage-instrumented binary.
func SmallConfig(src Source, features Feature) Config {
	c := RandomConfig(src, features)
	c.Funcs = min(c.Funcs, 4)
	c.Stmts = min(c.Stmts, 7)
	c.Rounds = min(c.Rounds, 2)
	c.Steps, c.Fuel, c.Small = 20000, 4000, true
	return c
}

// RandomConfig picks a configuration from src.
func RandomConfig(src Source, features Feature) Config {
	c := Config{
		Funcs:  2 + src.Intn(7),
		Stmts:  3 + src.Intn(10),
		Rounds: 1 + src.Intn(4),
		Strict: [...]int{0, 0, 1, 2}[src.Intn(4)],
	}
	// Each feature with probability 3/4, so programs differ in mix.
	for i := range len(featNames) {
		if features&(1<<i) != 0 && src.Intn(4) != 0 {
			c.Features |= 1 << i
		}
	}
	if c.Features == 0 {
		c.Features = features
	}
	return c
}

// Seed returns the program of a seed: RandomConfig and Generate from
// NewRandSource(seed).
func Seed(seed uint64, features Feature) string {
	src := NewRandSource(seed)
	return Generate(src, RandomConfig(src, features))
}

type kind int

const (
	kNum kind = iota
	kObj
	kArr
	kStr
	kAny
)

type fnInfo struct {
	name  string
	arity int
}

type ctorInfo struct {
	name    string
	methods []string
	class   bool // a class (K0..): static has and make, an accessor g
}

type gen struct {
	s     Source
	cfg   Config
	b     strings.Builder
	ind   int
	uid   int
	fns   []fnInfo // the plain functions the current one may call
	ctors []ctorInfo
	recs  []string // bounded recursive functions R(d, k)
	trees []string // tree builders T(d)
	// The current function.
	vars      map[kind][]string
	params    []string
	loopVars  []string
	loopStack []bool // per enclosing loop: whether it pushed a counter on loopVars
	loops     int    // enclosing loops of the current statement (break, continue)
	work      int    // product of the enclosing loops' bounds
	depth     int    // statement nesting
	strict    bool
	sloppyFn  bool // the current function is sloppy (arguments are mapped, with is allowed)
	hasTyped  bool
}

// Generate writes the program cfg describes with the choices of src.
func Generate(src Source, cfg Config) string {
	if cfg.Funcs <= 0 {
		cfg.Funcs = 5
	}
	if cfg.Stmts <= 0 {
		cfg.Stmts = 8
	}
	if cfg.Rounds <= 0 {
		cfg.Rounds = 2
	}
	if cfg.Features == 0 {
		cfg.Features = FeatAll
	}
	if cfg.Steps <= 0 {
		cfg.Steps = 300000
	}
	if cfg.Fuel <= 0 {
		cfg.Fuel = 40000
	}
	g := &gen{s: src, cfg: cfg}
	g.program()
	return g.b.String()
}

func (g *gen) has(f Feature) bool { return g.cfg.Features&f != 0 }
func (g *gen) n(k int) int        { return g.s.Intn(k) }
func (g *gen) p(num, den int) bool {
	return g.s.Intn(den) < num
}
func (g *gen) pick(xs ...string) string { return xs[g.n(len(xs))] }
func (g *gen) id(prefix string) string {
	g.uid++
	return fmt.Sprintf("%s%d", prefix, g.uid)
}

func (g *gen) line(format string, args ...any) {
	g.b.WriteString(strings.Repeat("  ", g.ind))
	fmt.Fprintf(&g.b, format, args...)
	g.b.WriteByte('\n')
}

const prelude = `var SINK = [];
var DEPTH = 0;
function dump(v, d) {
  if (d === undefined) d = 0;
  if (v === null) return "null";
  var t = typeof v;
  if (t === "number") return Object.is(v, -0) ? "-0" : String(v);
  if (t === "string") return JSON.stringify(v.length > 200 ? v.slice(0, 200) + "~" + v.length : v);
  if (t === "undefined" || t === "boolean") return String(v);
  if (t === "function") return "fn:" + v.name + "/" + v.length;
  if (t === "symbol" || t === "bigint") return t;
  if (d > 3) return "...";
  if (Array.isArray(v)) {
    var s = "[";
    for (var i = 0; i < v.length && i < 40; i++) s += (i ? "," : "") + (i in v ? dump(v[i], d + 1) : "<hole>");
    if (v.length > 40) s += ",~" + v.length;
    return s + "]";
  }
  if (ArrayBuffer.isView(v)) return "typed:" + Array.prototype.join.call(v, ",");
  var ks = Object.keys(v), o = "{";
  for (var j = 0; j < ks.length && j < 40; j++) {
    var g = Object.getOwnPropertyDescriptor(v, ks[j]);
    o += (j ? "," : "") + ks[j] + ":" + (g && "value" in g ? dump(g.value, d + 1) : "<accessor>");
  }
  return o + "}";
}
`

func (g *gen) program() {
	if g.cfg.Strict == 1 {
		g.line(`"use strict";`)
		g.strict = true
	}
	g.line("var FUEL = %d;", g.cfg.Fuel)
	g.line("var STEPS = %d;", g.cfg.Steps)
	g.b.WriteString(prelude)
	if g.has(FeatModern) {
		// Script-level lexical bindings (InitGlobal, global lexical reads
		// and writes).
		g.line("let LG = 0;")
		g.line("const LC = %s;", g.numLit())
	}
	nc := 1 + g.n(3)
	for range nc {
		g.ctor()
	}
	if g.has(FeatModern) {
		for range 1 + g.n(2) {
			g.class()
		}
	}
	if g.has(FeatRecursion) {
		for range 1 + g.n(2) {
			g.recursive()
		}
	}
	for range g.cfg.Funcs {
		g.plainFunc()
	}
	if g.has(FeatArguments) && len(g.fns) > 0 {
		// A forwarder: f.apply(this, arguments) with nothing else reading
		// arguments compiles to ApplyArguments, which passes the frame's
		// arguments without an arguments object.
		g.line("function W0() {")
		g.line(`  if (--FUEL < 0) throw new RangeError("out of fuel");`)
		g.line("  return %s.apply(this, arguments);", g.fns[g.n(len(g.fns))].name)
		g.line("}")
	}
	mixed := g.has(FeatMixed)
	if mixed {
		g.mixedFuncs()
	}
	if !g.strict && g.has(FeatModern) {
		// A function declared in a block of the script (Annex B: the
		// global var binding gets it when the block runs, SetGlobalVar).
		g.line("if (%s) { function zzBlockFn(z) { return z; } }", g.pick("true", "false", "FUEL > 0"))
		g.line("out(\"annexb global\", typeof zzBlockFn);")
	}
	g.mainFunc(mixed)
	g.line("out(dump(main()));")
	if g.p(1, 10) {
		// An uncaught throw from a few frames down: the host's error and
		// its stack text.
		g.line(`(function uncaught(v) { if (v > 0) return uncaught(v - 1) + 1; throw new %s("uncaught " + v); })(%d);`,
			g.pick("Error", "TypeError", "RangeError"), g.n(4))
	} else if len(g.fns) > 0 && g.p(1, 10) {
		f := g.fns[g.n(len(g.fns))]
		g.line("%s(%s);", f.name, g.literalArgs(f.arity))
	}
}

// ctor writes a constructor with methods and, with FeatAccessors, an
// accessor on its prototype.
func (g *gen) ctor() {
	name := fmt.Sprintf("P%d", len(g.ctors))
	c := ctorInfo{name: name}
	g.line("function %s(x, y) {", name)
	g.ind++
	g.line("this.a = x;")
	g.line("this.b = y;")
	if g.p(1, 2) {
		// A shape that depends on the arguments.
		g.line("if (typeof y === \"number\" && y > %d) this.c = x;", g.n(5))
	}
	if g.p(1, 3) {
		g.line("this.%s = %s;", g.pick("x", "y", "d"), g.pick("0", "null", "\"s\"", "x"))
	}
	g.ind--
	g.line("}")
	for i := range 1 + g.n(3) {
		m := fmt.Sprintf("m%d", i)
		c.methods = append(c.methods, m)
		switch g.n(4) {
		case 0:
			g.line("%s.prototype.%s = function (z) { return this.a + z; };", name, m)
		case 1:
			g.line("%s.prototype.%s = function (z) { this.b = z; return this; };", name, m)
		case 2:
			g.line("%s.prototype.%s = function (z) { return (this.b | 0) * z + (this.c === undefined ? 1 : 2); };", name, m)
		default:
			g.line("%s.prototype.%s = function (z) { var t = this.a; this.a = this.b; this.b = t; return z; };", name, m)
		}
	}
	if g.has(FeatAccessors) && g.p(1, 2) {
		g.line(`Object.defineProperty(%s.prototype, "g", { get: function () { return this.a * 2; }, set: function (v) { this.b = v; }, configurable: true });`, name)
	}
	g.ctors = append(g.ctors, c)
}

// class writes a class: a public and a private field, a private method,
// an accessor, methods and static methods; half of the time it extends a
// constructor or class written before it and calls through super.
func (g *gen) class() {
	name := fmt.Sprintf("K%d", len(g.ctors))
	c := ctorInfo{name: name, class: true}
	var base *ctorInfo
	if len(g.ctors) > 0 && g.p(1, 2) {
		b := g.ctors[g.n(len(g.ctors))]
		base = &b
	}
	if base != nil {
		g.line("class %s extends %s {", name, base.name)
	} else {
		g.line("class %s {", name)
	}
	g.ind++
	g.line("#p = %s;", g.numLit())
	if g.p(1, 2) {
		g.line("f = %s;", g.literal())
	}
	if base != nil {
		g.line("constructor(x, y) {")
		if g.p(1, 4) {
			g.line("  if (typeof y === \"number\" && y > %d) this.z = 1;", g.n(4)) // this before super: a ReferenceError
		}
		if g.p(1, 4) {
			g.line("  super(...[%s, y]);", g.pick("x", "y", "x + 1"))
		} else {
			g.line("  super(%s, y);", g.pick("x", "y", "x + 1"))
		}
		g.line("  this.c = x;")
		g.line("}")
	} else {
		g.line("constructor(x, y) { this.a = x; this.b = y; }")
	}
	g.line("#q(z) { return (this.b | 0) + z; }")
	g.line("get g() { return this.#p * 2; }")
	g.line("set g(v) { this.#p = v | 0; }")
	inherited := map[string]bool{}
	if base != nil {
		for _, m := range base.methods {
			inherited[m] = true
		}
	}
	for i := range 1 + g.n(3) {
		m := fmt.Sprintf("m%d", i)
		if inherited[m] && g.p(1, 2) {
			g.line("%s(z) { return super.%s(z) + 1; }", m, m)
			continue
		}
		switch g.n(4) {
		case 0:
			g.line("%s(z) { return this.a + z; }", m)
		case 1:
			g.line("%s(z) { this.#p = (this.#p + (z | 0)) | 0; return this.#p; }", m)
		case 2:
			g.line("%s(z) { return this.#q(z) * 2; }", m)
		default:
			g.line("%s(z) { var t = this.a; this.a = this.b; this.b = t; return z; }", m)
		}
		inherited[m] = true
	}
	g.line("static has(o) { return #p in o; }")
	g.line("static make(x) { return new this(x, x); }")
	g.ind--
	g.line("}")
	for m := range inherited {
		c.methods = append(c.methods, m)
	}
	sort.Strings(c.methods)
	g.ctors = append(g.ctors, c)
}

func (g *gen) recursive() {
	name := fmt.Sprintf("R%d", len(g.recs))
	g.line("function %s(d, k) {", name)
	g.ind++
	g.line(`if (--FUEL < 0) throw new RangeError("out of fuel");`)
	g.line("if (d <= 0) return k;")
	switch g.n(3) {
	case 0:
		g.line("return %s(d - 1, (k * 3 + d) | 0) + %s(d - 2, k);", name, name)
	case 1:
		g.line("var r = %s(d - 1, k + 0.5);", name)
		g.line("return r %s d;", g.pick("-", "*", "/", "%"))
	default:
		g.line("if ((d & 3) === %d) throw new Error(\"rec \" + d);", g.n(4))
		g.line("try { return %s(d - 1, k + d); } catch (e) { return -d; }", name)
	}
	g.ind--
	g.line("}")
	g.recs = append(g.recs, name)
	tname := fmt.Sprintf("T%d", len(g.trees))
	g.line("function %s(d) {", tname)
	g.ind++
	g.line(`if (--FUEL < 0) throw new RangeError("out of fuel");`)
	g.line("if (d <= 0) return null;")
	if len(g.ctors) > 0 && g.p(1, 2) {
		g.line("return new %s(%s(d - 1), %s(d - 1));", g.ctors[g.n(len(g.ctors))].name, tname, tname)
	} else {
		g.line("return { l: %s(d - 1), r: %s(d - 1), v: d };", tname, tname)
	}
	g.ind--
	g.line("}")
	g.trees = append(g.trees, tname)
}

func (g *gen) plainFunc() {
	name := fmt.Sprintf("f%d", len(g.fns))
	arity := g.n(4)
	g.params = g.params[:0]
	for i := range arity {
		g.params = append(g.params, fmt.Sprintf("p%d", i))
	}
	g.line("function %s(%s) {", name, strings.Join(g.params, ", "))
	g.ind++
	g.sloppyFn = !g.strict
	if g.cfg.Strict == 2 && g.p(1, 2) {
		g.line(`"use strict";`)
		g.sloppyFn = false
	}
	g.line(`if (--FUEL < 0) throw new RangeError("out of fuel");`)
	g.vars = nil
	g.loopVars = nil
	g.loopStack = nil
	g.hasTyped = false
	// Locals of each kind, initialized from the parameters, literals and
	// calls of the functions before this one.
	locals := []struct {
		name string
		k    kind
	}{{"n0", kNum}, {"n1", kNum}, {"n2", kNum}, {"o0", kObj}, {"o1", kObj}, {"a0", kArr}, {"s0", kStr}, {"x0", kAny}}
	decl := []string{}
	for _, v := range locals {
		decl = append(decl, v.name+" = "+g.expr(v.k, 2))
	}
	g.vars = map[kind][]string{}
	for _, v := range locals {
		g.vars[v.k] = append(g.vars[v.k], v.name)
	}
	g.line("var %s;", strings.Join(decl, ", "))
	if g.has(FeatNumbers) && g.p(1, 2) {
		g.line("var t0 = new %s(16);", g.pick("Float64Array", "Int32Array", "Uint8ClampedArray", "Uint32Array"))
		g.hasTyped = true
	}
	g.work = 1
	g.depth = 0
	g.loops = 0
	for range g.cfg.Stmts {
		g.stmt()
	}
	g.line("return %s;", g.expr(kAny, 1))
	g.ind--
	g.line("}")
	g.fns = append(g.fns, fnInfo{name, arity})
}

// mixedFuncs writes a generator, an async function and a function with a
// direct eval, each calling the plain functions; the JIT leaves them to
// the interpreter, so calls cross between the two.
func (g *gen) mixedFuncs() {
	if len(g.fns) == 0 {
		return
	}
	f := g.fns[g.n(len(g.fns))]
	g.line("function* G0(n) {")
	if g.p(1, 2) {
		g.line("  for (let i = 0; i < n; i++) yield %s(%s);", f.name, g.argsOf(f.arity, "i"))
	} else {
		g.line("  for (let i = 0; i < n; i++) yield* [%s(%s), i];", f.name, g.argsOf(f.arity, "i"))
	}
	g.line("}")
	f = g.fns[g.n(len(g.fns))]
	g.line("async function A0(v) {")
	g.line("  var r = await v;")
	g.line("  out(\"async\", dump(r));")
	g.line("  return %s(%s);", f.name, g.argsOf(f.arity, "r"))
	g.line("}")
	// An async generator and for await over it (and over G0, through
	// yield*): the async iteration ops, in the interpreter, calling a
	// plain function.
	f = g.fns[g.n(len(g.fns))]
	g.line("async function* AG0(n) {")
	g.line("  for (let i = 0; i < n; i++) yield await %s(%s);", f.name, g.argsOf(f.arity, "i"))
	g.line("  yield* G0(%d);", 1+g.n(3))
	g.line("}")
	g.line("async function AF0(n) {")
	g.line("  var s = 0;")
	g.line("  for await (const v of AG0(n)) s += typeof v === \"number\" ? v : 1;")
	g.line("  return s;")
	g.line("}")
	if !g.strict {
		f = g.fns[g.n(len(g.fns))]
		g.line("function E0(k) {")
		g.line("  var q = k + 1;")
		g.line("  return eval(\"q * 2 + (typeof %s)\") + %s(%s);", f.name, f.name, g.argsOf(f.arity, "q"))
		g.line("}")
	}
}

// depthProbes writes calls that reach the call depth limit: an unbounded
// recursion and one that ends near the limit. The depth reached must match.
func (g *gen) depthProbes() {
	g.line("function D0(d) { DEPTH = d; return D0(d + 1) + 1; }")
	g.line("try { D0(0); } catch (e) { out(\"deep\", DEPTH, String(e)); }")
	near := [...]int{100, 2000, 4000, 4090, 4094, 4095, 4096, 4097, 5000}
	g.line("function D1(d) { if (d <= 0) return 0; return D1(d - 1) + 1; }")
	g.line("try { out(\"near\", D1(%d)); } catch (e) { out(\"near\", String(e)); }", near[g.n(len(near))])
	if g.p(1, 3) {
		g.line("try { D0(0); } catch (e) { out(\"deep stack\", e.stack); }")
	}
}

func (g *gen) argsOf(arity int, v string) string {
	a := make([]string, arity)
	for i := range a {
		if i == 0 {
			a[i] = v
		} else {
			a[i] = fmt.Sprint(i)
		}
	}
	return strings.Join(a, ", ")
}

func (g *gen) literalArgs(arity int) string {
	a := make([]string, arity)
	for i := range a {
		a[i] = g.literal()
	}
	return strings.Join(a, ", ")
}

func (g *gen) mainFunc(mixed bool) {
	g.line("function main() {")
	g.ind++
	g.line("var res = [];")
	g.line("for (let r = 0; r < %d; r++) {", g.cfg.Rounds)
	g.ind++
	for _, f := range g.fns {
		args := make([]string, f.arity+g.n(2)) // sometimes one extra argument
		if len(args) > 0 && g.p(1, 6) {
			args = args[:len(args)-1] // or one missing
		}
		for i := range args {
			if g.p(1, 3) {
				args[i] = "r"
			} else {
				args[i] = g.literal()
			}
		}
		g.line("try { res.push(%s(%s)); } catch (e) { out(\"E %s\", String(e)); }", f.name, strings.Join(args, ", "), f.name)
	}
	g.ind--
	g.line("}")
	if g.has(FeatRecursion) {
		for _, r := range g.recs {
			g.line("try { res.push(%s(%d, %s)); } catch (e) { out(\"E %s\", String(e)); }", r, g.n(12), g.literal(), r)
		}
		for _, t := range g.trees {
			d := g.n(9)
			if g.cfg.Small {
				d = g.n(5)
			}
			g.line("try { var tr = %s(%d); out(\"tree\", dump(tr)); } catch (e) { out(\"E %s\", String(e)); }", t, d, t)
		}
		if !g.cfg.Small {
			g.depthProbes()
		}
	}
	if g.has(FeatArguments) && len(g.fns) > 0 {
		g.line("try { res.push(W0(%s)); res.push(W0.call(%s, %s)); } catch (e) { out(\"E W0\", String(e)); }", g.literalArgs(g.n(4)), g.literal(), g.literalArgs(g.n(3)))
	}
	if mixed && len(g.fns) > 0 {
		g.line("try { var gs = 0; for (const v of G0(%d)) gs += typeof v === \"number\" ? v : 1; out(\"gen\", gs); } catch (e) { out(\"E G0\", String(e)); }", 1+g.n(5))
		g.line("A0(%s).then(function (v) { out(\"then\", dump(v)); }, function (e) { out(\"rejected\", String(e)); });", g.literal())
		g.line("AF0(%d).then(function (v) { out(\"for await\", dump(v)); }, function (e) { out(\"for await rejected\", String(e)); });", 1+g.n(4))
		if !g.strict {
			g.line("try { res.push(E0(%s)); } catch (e) { out(\"E E0\", String(e)); }", g.literal())
		}
	}
	g.line("return res;")
	g.ind--
	g.line("}")
}

var numLits = []string{
	"0", "-0", "1", "-1", "2", "3", "7", "31", "32", "255", "65535", "65536",
	"2147483647", "-2147483648", "2147483648", "-2147483649", "4294967295", "4294967296",
	"0.5", "-1.5", "1e21", "1e-7", "NaN", "Infinity", "-Infinity",
	"9007199254740991", "9007199254740992", "1.7976931348623157e308", "5e-324",
	"0x3fff", "0xfffffff", "1073741824", "-1073741825", "0.1", "100",
}

func (g *gen) numLit() string {
	if g.p(1, 2) {
		return fmt.Sprint(g.n(10))
	}
	return numLits[g.n(len(numLits))]
}

func (g *gen) literal() string {
	switch g.n(8) {
	case 0:
		return g.pick("null", "undefined", "true", "false")
	case 1:
		return g.pick(`"a"`, `""`, `"12"`, `"x y"`, `"-0"`)
	case 2:
		return g.pick("[1, 2, 3]", "[]", "[, 1]", "{ a: 1, b: 2 }", "{}")
	default:
		return g.numLit()
	}
}

func (g *gen) varOf(k kind) string {
	vs := g.vars[k]
	if k == kAny && g.p(1, 2) && len(g.params) > 0 {
		return g.params[g.n(len(g.params))]
	}
	if k == kNum && len(g.loopVars) > 0 && g.p(1, 3) {
		return g.loopVars[g.n(len(g.loopVars))]
	}
	if len(vs) == 0 {
		return g.literal()
	}
	return vs[g.n(len(vs))]
}

// assignable returns a variable of kind k that statements may write (no
// loop counter).
func (g *gen) assignable(k kind) string {
	vs := g.vars[k]
	if k == kAny && g.p(1, 3) && len(g.params) > 0 {
		return g.params[g.n(len(g.params))]
	}
	return vs[g.n(len(vs))]
}

func (g *gen) prop() string { return g.pick("a", "b", "c", "x", "y") }

func (g *gen) callExpr(d int) string {
	if len(g.fns) == 0 || d <= 0 {
		return g.numLit()
	}
	f := g.fns[g.n(len(g.fns))]
	n := f.arity
	if g.has(FeatArguments) && g.p(1, 4) {
		n += g.n(3) - 1
		n = max(n, 0)
	}
	args := make([]string, n)
	for i := range args {
		args[i] = g.expr(kAny, d-1)
	}
	return fmt.Sprintf("%s(%s)", f.name, strings.Join(args, ", "))
}

// expr returns an expression of (roughly) kind k; d bounds its depth.
func (g *gen) expr(k kind, d int) string {
	if d <= 0 {
		switch k {
		case kNum:
			if g.vars != nil && g.p(1, 2) {
				return g.varOf(kNum)
			}
			return g.numLit()
		case kStr:
			if g.vars != nil && g.p(1, 2) {
				return g.varOf(kStr)
			}
			return g.pick(`"a"`, `"b"`, `""`, `"10"`)
		case kObj:
			if g.vars != nil && g.p(2, 3) {
				return g.varOf(kObj)
			}
			return "{ a: 1 }"
		case kArr:
			if g.vars != nil && g.p(2, 3) {
				return g.varOf(kArr)
			}
			return "[0, 1]"
		default:
			if g.vars != nil && g.p(1, 2) {
				return g.varOf(kAny)
			}
			return g.literal()
		}
	}
	switch k {
	case kNum:
		return g.numExpr(d)
	case kStr:
		return g.strExpr(d)
	case kObj:
		return g.objExpr(d)
	case kArr:
		return g.arrExpr(d)
	}
	switch g.n(9) {
	case 0, 1:
		return g.numExpr(d)
	case 2:
		return g.strExpr(d)
	case 3:
		return g.objExpr(d)
	case 4:
		return g.arrExpr(d)
	case 5:
		return g.callExpr(d)
	case 6:
		return g.pick("null", "undefined", "true", "false")
	default:
		return g.expr(kAny, 0)
	}
}

func (g *gen) numExpr(d int) string {
	e := func() string { return g.expr(kNum, d-1) }
	switch g.n(25) {
	case 0, 1, 2:
		return fmt.Sprintf("(%s %s %s)", e(), g.pick("+", "-", "*", "+", "-"), e())
	case 3:
		return fmt.Sprintf("(%s %s %s)", e(), g.pick("/", "%"), e())
	case 4, 5:
		return fmt.Sprintf("(%s %s %s)", e(), g.pick("|", "&", "^", "<<", ">>", ">>>"), e())
	case 6:
		return fmt.Sprintf("((%s %s %s) | 0)", e(), g.pick("+", "*", "-"), e())
	case 7:
		return fmt.Sprintf("%s(%s)", g.pick("-", "~", "+", "!"), e())
	case 8:
		return fmt.Sprintf("Math.%s(%s)", g.pick("floor", "ceil", "round", "abs", "sqrt", "trunc", "sign"), e())
	case 9:
		return fmt.Sprintf("Math.%s(%s, %s)", g.pick("min", "max", "imul", "pow"), e(), e())
	case 10:
		return fmt.Sprintf("(%s ? %s : %s)", g.cond(d-1), e(), e())
	case 11:
		if g.vars != nil {
			v := g.assignable(kNum)
			return fmt.Sprintf("(%s%s)", v, g.pick("++", "--"))
		}
	case 12:
		if g.vars != nil {
			return fmt.Sprintf("%s.%s", g.varOf(kObj), g.prop())
		}
	case 13:
		if g.vars != nil {
			return fmt.Sprintf("(%s.%s | 0)", g.varOf(kObj), g.prop())
		}
	case 14:
		if g.vars != nil {
			return fmt.Sprintf("%s[%s]", g.varOf(kArr), g.index(d-1))
		}
	case 15:
		if g.vars != nil {
			return fmt.Sprintf("%s.length", g.pick(g.varOf(kArr), g.varOf(kStr)))
		}
	case 16:
		return g.callExpr(d)
	case 17:
		if g.vars != nil && len(g.ctors) > 0 {
			c := g.ctors[g.n(len(g.ctors))]
			o, m := g.varOf(kObj), c.methods[g.n(len(c.methods))]
			if g.p(1, 8) {
				return fmt.Sprintf("%s.%s(%s)", o, m, e())
			}
			return fmt.Sprintf("(typeof %s.%s === \"function\" ? %s.%s(%s) : %s)", o, m, o, m, e(), g.numLit())
		}
	case 18:
		if g.vars != nil && g.hasTyped {
			return fmt.Sprintf("t0[%s & 15]", e())
		}
	case 19:
		if g.has(FeatCoercion) {
			return g.pick(`("3" * "4")`, `(null + 1)`, `(undefined | 0)`, `(true + 1)`, `(+"0x1f")`, `(+" 12 ")`, `([2] * [3])`, `(+[])`, `(+{})`)
		}
	case 20:
		if g.vars != nil {
			return fmt.Sprintf("(%s.charCodeAt(%s) | 0)", g.varOf(kStr), e())
		}
	case 21:
		// Comparisons as values, not as branches.
		if !g.has(FeatNumbers) {
			break
		}
		switch g.n(4) {
		case 0:
			return fmt.Sprintf("((typeof %s === %q) | 0)", g.expr(kAny, 0), g.pick("number", "object", "string", "undefined", "function"))
		case 1:
			if len(g.ctors) > 0 {
				return fmt.Sprintf("((%s instanceof %s) | 0)", g.expr(kAny, 0), g.ctors[g.n(len(g.ctors))].name)
			}
		}
		return fmt.Sprintf("((%s %s %s) | 0)", e(), g.pick("<", "<=", ">", ">=", "!==", "===", "!=", "=="), e())
	case 22:
		if !g.has(FeatNumbers) {
			break
		}
		return fmt.Sprintf("((%s) ** (%s))", e(), g.pick("2", "0.5", "-1", "3", e()))
	case 23:
		if g.vars == nil {
			break
		}
		switch g.n(3) {
		case 0:
			// x[++k] of a register local k (GetElemInc).
			return fmt.Sprintf("(%s[++%s] | 0)", g.varOf(kArr), g.assignable(kNum))
		case 1:
			if g.has(FeatModern) {
				return "(LG + LC)"
			}
		default:
			if g.has(FeatModern) {
				return fmt.Sprintf("(%s?.%s ?? %s)", g.varOf(kAny), g.prop(), e())
			}
		}
	}
	return g.expr(kNum, 0)
}

func (g *gen) index(d int) string {
	switch g.n(6) {
	case 0:
		return g.numLit()
	case 1:
		return fmt.Sprintf("(%s & 7)", g.expr(kNum, d))
	case 2:
		if g.vars != nil {
			return g.varOf(kArr) + ".length"
		}
	case 3:
		return g.pick("-1", `"1"`, "1.5", "4294967295")
	}
	if len(g.loopVars) > 0 {
		return g.loopVars[g.n(len(g.loopVars))]
	}
	return fmt.Sprint(g.n(6))
}

func (g *gen) cond(d int) string {
	e := func() string { return g.expr(kNum, d) }
	switch g.n(10) {
	case 0, 1, 2:
		return fmt.Sprintf("%s %s %s", e(), g.pick("<", "<=", ">", ">=", "==", "!=", "===", "!=="), e())
	case 3:
		return fmt.Sprintf("(%s & 1) === 0", e())
	case 4:
		v := g.expr(kNum, 0)
		return fmt.Sprintf("%s !== %s", v, v)
	case 5:
		return fmt.Sprintf("Object.is(%s, -0)", e())
	case 6:
		return fmt.Sprintf("typeof %s %s %q", g.expr(kAny, 0), g.pick("===", "!==", "==", "!="), g.pick("number", "object", "string", "undefined"))
	case 7:
		if g.vars != nil {
			return fmt.Sprintf("%q in %s", g.prop(), g.varOf(kObj))
		}
	case 8:
		return fmt.Sprintf("%s && %s", g.cond(0), g.cond(0))
	case 9:
		// Against an int32 immediate, also negated (the jump on the
		// condition, not on its negation).
		c := fmt.Sprintf("%s %s %s", e(), g.pick("<", "<=", ">", ">=", "===", "!=="), g.pick("0", "3", "-1", "100", "2147483647"))
		if g.p(1, 2) {
			return "!(" + c + ")"
		}
		return c
	}
	return fmt.Sprintf("!%s", g.expr(kAny, 0))
}

func (g *gen) strExpr(d int) string {
	switch g.n(9) {
	case 0, 1:
		return fmt.Sprintf("(%s + %s)", g.expr(kStr, d-1), g.expr(kAny, d-1))
	case 2:
		return fmt.Sprintf("String(%s)", g.expr(kAny, d-1))
	case 3:
		return fmt.Sprintf("`t${%s}`", g.expr(kNum, d-1))
	case 4:
		return fmt.Sprintf("%s.slice(%s, %s)", g.expr(kStr, 0), g.numLit(), g.numLit())
	case 5:
		return fmt.Sprintf("typeof %s", g.expr(kAny, d-1))
	case 6:
		if g.has(FeatNumbers) {
			return fmt.Sprintf("(%s).toString(%s)", g.expr(kNum, d-1), g.pick("2", "16", "36", "10"))
		}
	case 7:
		return fmt.Sprintf("%s.charAt(%s)", g.expr(kStr, 0), g.expr(kNum, 0))
	}
	return g.expr(kStr, 0)
}

func (g *gen) objExpr(d int) string {
	switch g.n(9) {
	case 0, 1:
		return fmt.Sprintf("{ a: %s, b: %s }", g.expr(kNum, d-1), g.expr(kAny, d-1))
	case 2:
		return fmt.Sprintf("{ b: %s, a: %s, c: %s }", g.expr(kAny, d-1), g.expr(kNum, d-1), g.expr(kNum, 0))
	case 3, 4:
		if len(g.ctors) > 0 {
			return fmt.Sprintf("new %s(%s, %s)", g.ctors[g.n(len(g.ctors))].name, g.expr(kNum, d-1), g.expr(kAny, d-1))
		}
	case 5:
		if g.vars != nil {
			return fmt.Sprintf("Object.create(%s)", g.varOf(kObj))
		}
	case 6:
		if g.has(FeatAccessors) && g.vars != nil {
			n0, n1 := g.varOf(kNum), g.assignable(kNum)
			if g.p(1, 4) {
				return fmt.Sprintf("{ get a() { throw new Error(\"getter \" + %s); }, b: %s }", n0, g.expr(kNum, 0))
			}
			return fmt.Sprintf("{ get a() { return %s + 1; }, set a(v) { %s = v | 0; }, b: %s }", n0, n1, g.expr(kNum, 0))
		}
	case 7:
		if g.has(FeatCoercion) && g.vars != nil {
			return fmt.Sprintf("{ valueOf: function () { out(\"valueOf\"); return %s; }, toString: function () { return \"ts\" + %s; } }", g.varOf(kNum), g.varOf(kNum))
		}
	}
	return g.expr(kObj, 0)
}

func (g *gen) arrExpr(d int) string {
	switch g.n(7) {
	case 0, 1:
		return fmt.Sprintf("[%s, %s, %s]", g.expr(kNum, d-1), g.expr(kAny, d-1), g.expr(kNum, d-1))
	case 2:
		if g.has(FeatArrays) {
			return fmt.Sprintf("[%s, , %s]", g.expr(kAny, d-1), g.expr(kNum, d-1))
		}
	case 3:
		if g.has(FeatArrays) {
			return fmt.Sprintf("new Array(%d)", g.n(6))
		}
	case 4:
		if g.vars != nil {
			return fmt.Sprintf("%s.slice(%d)", g.varOf(kArr), g.n(3))
		}
	case 5:
		return fmt.Sprintf("Array.of(%s, %s)", g.expr(kNum, d-1), g.expr(kNum, d-1))
	}
	return g.expr(kArr, 0)
}

// block writes stmts statements one level in.
func (g *gen) block(stmts int) {
	g.ind++
	g.depth++
	for range stmts {
		g.stmt()
	}
	g.depth--
	g.ind--
}

// loopBound picks a bound that keeps the product of the enclosing loops'
// bounds under 4000.
func (g *gen) loopBound() int {
	most := 4000 / g.work
	if most < 2 {
		return 1
	}
	if g.work == 1 && g.p(1, 3) {
		if g.cfg.Small {
			return min(most, 20+g.n(60))
		}
		return min(most, 50+g.n(300)) // a hot loop
	}
	return 1 + g.n(min(most, 12))
}

func (g *gen) inner() int {
	if g.depth >= 3 {
		return 1
	}
	return 1 + g.n(4)
}

func (g *gen) stmt() {
	for {
		if g.tryStmt() {
			return
		}
	}
}

// tryStmt writes one statement, or returns false when the kind it drew is
// not enabled here.
func (g *gen) tryStmt() bool {
	switch g.n(44) {
	case 40, 41, 42, 43:
		return g.modernStmt()
	case 0, 1, 2:
		v := g.assignable(kNum)
		if g.p(1, 2) {
			g.line("%s = %s;", v, g.expr(kNum, 3))
		} else {
			g.line("%s %s= %s;", v, g.pick("+", "-", "*", "|", "&", "^", "<<", ">>", ">>>", "/", "%"), g.expr(kNum, 2))
		}
	case 3:
		g.line("%s = %s;", g.assignable(kAny), g.expr(kAny, 2))
	case 4, 5:
		// Prints in hot loops only now and then: the transcript keeps the
		// first 2000 lines.
		if g.work > 20 && g.p(3, 4) {
			return false
		}
		if g.p(1, 2) {
			g.line("out(dump(%s));", g.expr(kAny, 2))
		} else {
			g.line("out(%q, %s);", g.id("L"), g.expr(kNum, 2))
		}
	case 6, 7:
		if g.depth >= 4 {
			return false
		}
		g.line("if (%s) {", g.cond(2))
		g.block(g.inner())
		if g.p(1, 2) {
			g.line("} else {")
			g.block(g.inner())
		}
		g.line("}")
	case 8, 9, 10:
		if g.depth >= 4 {
			return false
		}
		b := g.loopBound()
		i := g.id("i")
		switch g.n(6) {
		case 0:
			g.line("for (let %s = %d; %s > 0; %s--) {", i, b, i, i)
		case 1:
			g.line("for (let %s = %d; %s >= 0; %s--) {", i, b-1, i, i)
		case 2:
			g.line("for (let %s = 0; %s <= %d; %s++) {", i, i, b-1, i)
		case 3:
			e := g.id("e")
			g.line("for (let %s = 0, %s = %d; %s %s; %s++) {", i, e, b, i, g.pick("< "+e, "<= "+e+" - 1"), i)
		default:
			g.line("for (let %s = 0; %s < %d; %s++) {", i, i, b, i)
		}
		g.enterLoop(i, b)
		g.line("  if (--STEPS < 0) break;")
		g.block(g.inner())
		g.leaveLoop(b)
		g.line("}")
	case 11:
		if g.depth >= 4 {
			return false
		}
		b := g.loopBound()
		w := g.id("w")
		g.line("var %s = %d;", w, b)
		if g.p(1, 2) {
			g.line("while (%s-- > 0) {", w)
			g.enterLoop("", b)
			g.line("  if (--STEPS < 0) break;")
			g.block(g.inner())
			g.leaveLoop(b)
			g.line("}")
		} else {
			g.line("do {")
			g.enterLoop("", b)
			g.line("  if (--STEPS < 0) break;")
			g.block(g.inner())
			g.leaveLoop(b)
			g.line("} while (--%s > 0);", w)
		}
	case 12:
		if g.loops == 0 {
			return false
		}
		g.line("if (%s) %s;", g.cond(1), g.pick("break", "continue"))
	case 13:
		if g.depth == 0 {
			return false
		}
		g.line("if (%s) return %s;", g.cond(1), g.expr(kAny, 1))
	case 14:
		if g.depth >= 4 {
			return false
		}
		if g.has(FeatStrings) && g.p(1, 3) {
			// Four or more cases on constants in a row: JmpCaseK.
			g.line("switch (%s) {", g.pick(g.varOf(kStr), g.varOf(kAny), "typeof "+g.varOf(kAny)))
			for _, k := range []string{`"a"`, `""`, `"10"`, `"number"`, `"x y"`, `"object"`}[:4+g.n(3)] {
				g.line("case %s:", k)
				g.block(1)
				if g.p(3, 4) {
					g.line("  break;")
				}
			}
		} else {
			g.line("switch (%s & 3) {", g.expr(kNum, 1))
			for c := range 1 + g.n(4) {
				g.line("case %d:", c)
				g.block(1)
				if g.p(3, 4) {
					g.line("  break;")
				}
			}
		}
		g.line("default:")
		g.block(1)
		g.line("}")
	case 15:
		// A type change of a variable inside a loop.
		if len(g.loopVars) == 0 {
			return false
		}
		k := kind(g.n(4))
		other := kind((int(k) + 1 + g.n(3)) % 4)
		g.line("if (%s === %d) %s = %s;", g.loopVars[g.n(len(g.loopVars))], g.n(4), g.assignable(k), g.expr(other, 1))
	case 16:
		g.line("%s = %s;", g.assignable(kAny), g.callExpr(2))
	case 17, 18:
		return g.shapeStmt()
	case 19, 20:
		return g.arrayStmt()
	case 21:
		if !g.has(FeatAccessors) {
			return false
		}
		o := g.varOf(kObj)
		if g.p(1, 2) {
			g.line("try { Object.defineProperty(%s, %q, { get: function () { return %s; }, set: function (v) { %s = v; }, configurable: true }); } catch (e) { out(\"dp\", String(e)); }", o, g.prop(), g.expr(kNum, 1), g.assignable(kNum))
		} else {
			g.line("%s = %s;", g.assignable(kObj), g.objExpr(2))
		}
	case 22, 23:
		return g.exceptionStmt()
	case 24:
		if !g.has(FeatRecursion) || len(g.recs) == 0 {
			return false
		}
		if g.p(1, 2) {
			g.line("%s = %s(%d, %s);", g.assignable(kAny), g.recs[g.n(len(g.recs))], g.n(10), g.expr(kNum, 1))
		} else {
			g.line("%s = %s(%d);", g.assignable(kAny), g.trees[g.n(len(g.trees))], g.n(7))
		}
	case 25, 26:
		return g.closureStmt()
	case 27:
		if !g.has(FeatAlloc) {
			return false
		}
		switch g.n(3) {
		case 0:
			g.line("SINK.push({ a: %s, b: [%s, %s] });", g.expr(kNum, 1), g.expr(kAny, 1), g.expr(kNum, 0))
			g.line("if (SINK.length > 300) SINK = [];")
		case 1:
			if len(g.ctors) == 0 {
				return false
			}
			g.line("%s = [];", g.assignable(kArr))
			b := g.loopBound()
			i := g.id("i")
			g.line("for (let %s = 0; %s < %d; %s++) %s.push(new %s(%s, %s));", i, i, b, i, g.vars[kArr][0], g.ctors[g.n(len(g.ctors))].name, i, g.expr(kAny, 0))
		default:
			s := g.assignable(kStr)
			g.line("%s += %s;", s, g.expr(kAny, 1))
			g.line("if (%s.length > 400) %s = %s.slice(0, %d);", s, s, s, g.n(20))
		}
	case 28:
		if !g.has(FeatStrings) {
			return false
		}
		s := g.assignable(kStr)
		switch g.n(4) {
		case 0:
			g.line("%s = %s;", s, g.strExpr(3))
		case 1:
			g.line("%s = %s.indexOf(%s);", g.assignable(kNum), g.varOf(kStr), g.expr(kStr, 1))
		case 2:
			g.line("%s = %s.split(%q).length;", g.assignable(kNum), g.varOf(kStr), g.pick(",", "", "a"))
		default:
			g.line("%s = (%s).toFixed(%d);", s, g.expr(kNum, 1), g.n(4))
		}
	case 29:
		if !g.has(FeatCoercion) {
			return false
		}
		o := g.assignable(kObj)
		g.line("%s = { valueOf: function () { out(\"valueOf\"); return %s; }, toString: function () { return \"ts\" + %s; } };", o, g.expr(kNum, 1), g.varOf(kNum))
		g.line("%s = %s %s %s;", g.assignable(kAny), o, g.pick("+", "*", "-", "<", "==", "+ \"\" +"), g.expr(kNum, 1))
	case 30, 31:
		return g.callbackStmt()
	case 32:
		if !g.has(FeatArguments) {
			return false
		}
		switch g.n(3) {
		case 0:
			g.line("%s = arguments.length + (arguments[%d] === undefined ? 0 : 1);", g.assignable(kNum), g.n(3))
		case 1:
			if !g.sloppyFn || len(g.params) == 0 {
				return false
			}
			// Mapped arguments: the write is seen through the parameter.
			g.line("arguments[0] = %s;", g.expr(kNum, 1))
			g.line("out(\"mapped\", dump(%s));", g.params[0])
		default:
			g.line("%s = Array.prototype.slice.call(arguments, %d);", g.assignable(kArr), g.n(2))
		}
	case 33:
		if !g.has(FeatNumbers) {
			return false
		}
		if g.hasTyped {
			g.line("t0[%s & 15] = %s;", g.expr(kNum, 1), g.expr(kNum, 2))
			return true
		}
		v := g.assignable(kNum)
		g.line("%s = %s;", v, g.pick(
			fmt.Sprintf("(%s * 65537) | 0", v),
			fmt.Sprintf("%s / 0", v),
			fmt.Sprintf("1 / %s", v),
			fmt.Sprintf("-%s", v),
			fmt.Sprintf("%s %% -1", v),
			fmt.Sprintf("(%s + 2147483647) | 0", v),
			fmt.Sprintf("%s >>> 0", v),
			fmt.Sprintf("%s * 0.1 + 0.2", v)))
	case 34:
		if g.depth >= 3 {
			return false
		}
		// for-of over a copy, for-in over an object: their bodies tick
		// FUEL, since the body may grow what they walk.
		v := g.id("v")
		if g.p(1, 2) {
			g.line("for (const %s of %s.slice(0, 12)) {", v, g.varOf(kArr))
		} else {
			g.line("for (var %s in %s) {", v, g.varOf(kObj))
		}
		g.line("  if (--FUEL < 0 || --STEPS < 0) break;")
		g.enterLoop("", 12)
		g.block(g.inner())
		g.leaveLoop(12)
		g.line("}")
	case 35:
		// with makes the whole function ineligible for the JIT (with and
		// direct eval stay in the interpreter), so it is rare:
		// one draw in 8 of this case, about 3 % of the functions.
		if !g.sloppyFn || g.depth >= 3 || !g.has(FeatMixed) || !g.p(1, 8) {
			return false
		}
		g.line("with (%s) {", g.varOf(kObj))
		g.block(1)
		g.line("}")
	default:
		g.line("%s = %s;", g.assignable(kObj), g.objExpr(2))
	}
	return true
}

func (g *gen) enterLoop(v string, b int) {
	g.loopStack = append(g.loopStack, v != "")
	if v != "" {
		g.loopVars = append(g.loopVars, v)
	}
	g.loops++
	g.work *= max(b, 1)
}

// leaveLoop ends the innermost loop; its counter goes out of scope with it.
func (g *gen) leaveLoop(b int) {
	g.loops--
	g.work /= max(b, 1)
	n := len(g.loopStack) - 1
	if g.loopStack[n] {
		g.loopVars = g.loopVars[:len(g.loopVars)-1]
	}
	g.loopStack = g.loopStack[:n]
}

func (g *gen) shapeStmt() bool {
	if !g.has(FeatShapes) {
		return false
	}
	o := g.varOf(kObj)
	switch g.n(9) {
	case 0, 1:
		g.line("%s.%s = %s;", o, g.prop(), g.expr(kAny, 2))
	case 2:
		g.line("delete %s.%s;", o, g.prop())
	case 3:
		g.line("%s[%s] = %s;", o, g.pick(`"a"`, `"z" + (`+g.expr(kNum, 0)+` & 1)`, g.expr(kNum, 0)), g.expr(kNum, 1))
	case 4:
		if len(g.ctors) == 0 {
			return false
		}
		c := g.ctors[g.n(len(g.ctors))]
		// A method replaced while objects of the constructor are in use.
		g.line("%s.prototype.%s = function (z) { return %s; };", c.name, c.methods[g.n(len(c.methods))], g.pick("z - (this.b | 0)", "this.a", "z * 2", "typeof this.a"))
	case 5:
		g.line("try { Object.setPrototypeOf(%s, %s); } catch (e) { out(\"proto\", String(e)); }", o, g.pick(g.varOf(kObj), "null", "Array.prototype"))
	case 6:
		g.line("Object.%s(%s);", g.pick("freeze", "preventExtensions", "seal"), o)
	case 7:
		g.line("%s = %s.%s;", g.assignable(kAny), o, g.prop())
	default:
		if len(g.ctors) == 0 {
			return false
		}
		c := g.ctors[g.n(len(g.ctors))]
		m := c.methods[g.n(len(c.methods))]
		if g.p(1, 8) {
			g.line("%s = %s.%s(%s);", g.assignable(kAny), o, m, g.expr(kNum, 1))
		} else {
			g.line("if (typeof %s.%s === \"function\") %s = %s.%s(%s);", o, m, g.assignable(kAny), o, m, g.expr(kNum, 1))
		}
	}
	return true
}

func (g *gen) arrayStmt() bool {
	if !g.has(FeatArrays) {
		return false
	}
	a := g.varOf(kArr)
	switch g.n(10) {
	case 0, 1:
		g.line("%s[%s] = %s;", a, g.index(1), g.expr(kAny, 1))
	case 2:
		g.line("%s.length = %d;", a, g.n(9))
	case 3:
		g.line("%s.push(%s);", a, g.expr(kAny, 1))
	case 4:
		g.line("%s = %s.pop();", g.assignable(kAny), a)
	case 5:
		g.line("delete %s[%s];", a, g.index(0))
	case 6:
		g.line("%s = %s.concat([%s]);", g.assignable(kArr), a, g.expr(kNum, 1))
	case 7:
		g.line("%s += %s[%s] | 0;", g.assignable(kNum), a, g.index(1))
	case 8:
		g.line("%s.%s();", a, g.pick("reverse", "shift", "sort"))
	default:
		g.line("%s = %s.indexOf(%s);", g.assignable(kNum), a, g.expr(kAny, 0))
	}
	if g.p(1, 3) {
		g.line("if (%s.length > 64) %s.length = 8;", a, a)
	}
	return true
}

func (g *gen) exceptionStmt() bool {
	if !g.has(FeatExceptions) {
		return false
	}
	if g.depth >= 4 || g.p(1, 3) {
		g.line("if (%s) throw %s;", g.cond(1), g.pick(
			fmt.Sprintf("new %s(\"t\" + %s)", g.pick("Error", "TypeError", "RangeError"), g.expr(kNum, 1)),
			g.expr(kAny, 1)))
		return true
	}
	g.line("try {")
	g.ind++
	g.depth++
	switch g.n(4) {
	case 0:
		g.line("%s = %s.%s.%s;", g.assignable(kAny), g.varOf(kObj), g.prop(), g.prop())
	case 1:
		g.line("%s = %s;", g.assignable(kAny), g.callExpr(2))
	case 2:
		if !g.strict && g.sloppyFn {
			g.line("out(zzUndeclared%d);", g.n(3))
		} else {
			g.line("%s = null.%s;", g.assignable(kAny), g.prop())
		}
	}
	g.depth--
	g.ind--
	g.block(g.inner())
	g.line("} catch (e) {")
	if g.p(1, 4) {
		g.line("  out(\"stack\", e && e.stack);")
	} else {
		g.line("  out(\"caught\", String(e));")
	}
	g.block(g.n(2))
	if g.p(1, 3) {
		g.line("} finally {")
		g.block(1)
	}
	g.line("}")
	return true
}

func (g *gen) closureStmt() bool {
	if !g.has(FeatClosures) {
		return false
	}
	switch g.n(5) {
	case 0:
		c := g.id("c")
		g.line("var %s = function (z) { %s += z | 0; return %s * z; };", c, g.assignable(kNum), g.varOf(kNum))
		g.line("%s = %s(%s) + %s(%s);", g.assignable(kNum), c, g.expr(kNum, 1), c, g.expr(kNum, 0))
	case 1:
		// Closures over per-iteration bindings, called after the loop.
		fs, i := g.id("fs"), g.id("i")
		b := min(g.loopBound(), 20)
		g.line("var %s = [];", fs)
		g.line("for (let %s = 0; %s < %d; %s++) %s.push(function () { return %s * %s + %s; });", i, i, b, i, fs, i, i, g.varOf(kNum))
		g.line("for (var %sk = 0; %sk < %s.length; %sk++) %s += %s[%sk]();", fs, fs, fs, fs, g.assignable(kNum), fs, fs)
	case 2:
		// Nested functions reading variables two and three levels out.
		g.line("%s = (function (y) { var q = y + 1; return (function (z) { return (function () { return q + z + %s; })(); })(%s); })(%s);",
			g.assignable(kNum), g.varOf(kNum), g.expr(kNum, 1), g.expr(kNum, 1))
	case 3:
		g.line("%s = ((z) => z %s %s)(%s);", g.assignable(kNum), g.pick("+", "*", "-"), g.varOf(kNum), g.expr(kNum, 1))
	default:
		c := g.id("cnt")
		g.line("var %s = (function () { var k = %s; return { inc: function () { return ++k; }, get: function () { return k; } }; })();", c, g.expr(kNum, 0))
		g.line("%s.inc(); %s = %s.get() + %s.inc();", c, g.assignable(kNum), c, c)
	}
	return true
}

func (g *gen) callbackStmt() bool {
	if !g.has(FeatCallbacks) {
		return false
	}
	a := g.varOf(kArr)
	switch g.n(8) {
	case 0:
		g.line("%s = %s.map(function (v, i) { return (v | 0) + i * %s; });", g.assignable(kArr), a, g.varOf(kNum))
	case 1:
		g.line("%s.sort(function (x, y) { return (x | 0) - (y | 0); });", a)
	case 2:
		g.line("%s = %s.reduce(function (s, v) { return s + (v | 0); }, %s);", g.assignable(kNum), a, g.expr(kNum, 0))
	case 3:
		g.line("%s.forEach(function (v) { %s += typeof v === \"number\" ? v : 1; });", a, g.assignable(kNum))
	case 4:
		if len(g.fns) == 0 {
			return false
		}
		f := g.fns[g.n(len(g.fns))]
		g.line("%s = %s.call(%s, %s, %s);", g.assignable(kAny), f.name, g.varOf(kObj), g.expr(kAny, 1), g.expr(kNum, 0))
	case 5:
		if len(g.fns) == 0 {
			return false
		}
		f := g.fns[g.n(len(g.fns))]
		g.line("%s = %s.apply(null, %s);", g.assignable(kAny), f.name, a)
	case 6:
		if len(g.fns) == 0 {
			return false
		}
		f := g.fns[g.n(len(g.fns))]
		g.line("%s = %s.bind(%s, %s)(%s);", g.assignable(kAny), f.name, g.varOf(kObj), g.expr(kNum, 0), g.expr(kAny, 1))
	default:
		g.line("try { %s = JSON.stringify(%s); } catch (e) { out(\"json\", String(e)); }", g.assignable(kStr), g.varOf(kObj))
	}
	return true
}

// modernStmt writes a statement of FeatModern: destructuring, spread,
// tagged templates, regular expressions, computed keys and super in an
// object literal, the temporal dead zone, a const written, a compound
// assignment to a computed member, global writes and deletes.
func (g *gen) modernStmt() bool {
	if !g.has(FeatModern) {
		return false
	}
	switch g.n(15) {
	case 14:
		switch g.n(3) {
		case 0:
			// An empty object pattern still requires an object.
			g.line("try { ({} = %s); out(\"coercible\"); } catch (e) { out(\"coercible\", String(e)); }", g.pick(g.varOf(kAny), "null", "undefined", g.varOf(kObj)))
		case 1:
			// A call as an assignment target: sloppy code runs the call,
			// then throws a ReferenceError; strict code does not parse.
			if !g.sloppyFn || g.strict || len(g.fns) == 0 {
				return false
			}
			f := g.fns[g.n(len(g.fns))]
			g.line("try { %s(%s) = 1; } catch (e) { out(\"target\", String(e)); }", f.name, g.literalArgs(f.arity))
		default:
			// A function declared in a block (Annex B in sloppy code: the
			// function's var binding gets it when the block runs).
			h := g.id("h")
			g.line("if (%s) {", g.cond(0))
			g.line("  function %s(z) { return (z | 0) + %d; }", h, g.n(9))
			g.line("  %s = %s(%s);", g.assignable(kNum), h, g.expr(kNum, 0))
			g.line("}")
			if g.sloppyFn {
				g.line("out(\"annexb\", typeof %s);", h)
			}
		}
	case 0:
		// Bounded copies: an array's length may be 2^31 after a write far
		// out, and a spread walks every index.
		d1, d2, d3 := g.id("d"), g.id("d"), g.id("d")
		g.line("var [%s, %s = %s, ...%s] = %s.slice(0, 8);", d1, d2, g.expr(kNum, 1), d3, g.varOf(kArr))
		g.line("%s = (%s | 0) + (%s | 0) + %s.length;", g.assignable(kNum), d1, d2, d3)
	case 1:
		d1, d2, d3 := g.id("d"), g.id("d"), g.id("d")
		g.line("var { a: %s, b: %s = %s, ...%s } = %s;", d1, d2, g.expr(kNum, 0), d3, g.varOf(kObj))
		g.line("%s = %s; %s = %s;", g.assignable(kAny), d1, g.assignable(kAny), d3)
		g.line("%s = %s | 0;", g.assignable(kNum), d2)
	case 2:
		a := g.varOf(kArr)
		switch g.n(3) {
		case 0:
			if len(g.fns) == 0 {
				return false
			}
			g.line("%s = %s(...%s.slice(0, 6));", g.assignable(kAny), g.fns[g.n(len(g.fns))].name, a)
		case 1:
			if len(g.ctors) == 0 {
				return false
			}
			g.line("%s = new %s(...%s.slice(0, 3));", g.assignable(kObj), g.ctors[g.n(len(g.ctors))].name, a)
		default:
			g.line("%s = Math.%s(...%s.slice(0, 6), %s);", g.assignable(kNum), g.pick("max", "min", "hypot"), a, g.expr(kNum, 0))
		}
	case 3:
		a, o := g.varOf(kArr), g.varOf(kObj)
		if g.p(1, 2) {
			g.line("%s = [%s, ...%s.slice(0, 8), ...%q];", g.assignable(kArr), g.expr(kAny, 1), a, g.pick("", "ab"))
		} else {
			g.line("%s = %s !== null && typeof %s === \"object\" && Object.keys(%s).length < 50 ? { ...%s, a: %s } : %s;", g.assignable(kObj), o, o, o, o, g.expr(kNum, 1), o)
		}
	case 4:
		// A tagged template: the same template object at every evaluation.
		// The result may hold the string it read: cut it, as a loop may
		// run this a thousand times.
		s := g.assignable(kStr)
		g.line("%s = ((s, ...v) => s.raw.join(\"|\") + s.length + v.join(\",\"))`a${%s}\\n${%s}`.slice(-%d);", s, g.expr(kNum, 1), g.varOf(kStr), 20+g.n(200))
	case 5:
		s := g.varOf(kStr)
		switch g.n(3) {
		case 0:
			// /lit/.test(local): RegExpTest.
			g.line("%s = /%s/.test(%s) ? %d : %d;", g.assignable(kNum), g.pick("a+", "^1", "\\d", "[xy] ?", "b|$"), s, g.n(9), g.n(9))
		case 1:
			// $&$& doubles what matches: cut the result, a loop may run this.
			g.line("%s = String(%s).replace(/%s/g, %q).slice(0, %d);", g.assignable(kStr), s, g.pick("a", "\\d", "[^a]"), g.pick("x", "$&$&", ""), 20+g.n(200))
		default:
			g.line("%s = (String(%s).match(/%s/g) || []).length;", g.assignable(kNum), s, g.pick("a", "\\w", "1"))
		}
	case 6:
		o := g.varOf(kAny)
		if g.p(1, 2) {
			g.line("%s = %s?.%s?.%s ?? %s;", g.assignable(kAny), o, g.prop(), g.prop(), g.expr(kAny, 1))
		} else {
			g.line("%s = %s ?? %s;", g.assignable(kAny), o, g.expr(kNum, 1))
		}
	case 7:
		// Computed keys, __proto__ and super in an object literal's method.
		o := g.assignable(kObj)
		g.line("%s = { [%s]: %s, [\"k\" + (%s & 3)]() { return 1; }, __proto__: %s, m() { super.%s = 1; return super.%s; } };",
			o, g.varOf(kStr), g.expr(kNum, 1), g.expr(kNum, 0), g.pick(g.varOf(kObj), "null", "Array.prototype"), g.prop(), g.prop())
		g.line("try { %s = %s.m(); } catch (e) { out(\"super\", String(e)); }", g.assignable(kAny), o)
	case 8:
		// The temporal dead zone: of a binding in a register (r), and of
		// one a closure reads (z).
		z, r, f := g.id("z"), g.id("r"), g.id("tf")
		g.line("{")
		g.line("  let %s = () => %s;", f, z)
		g.line("  if (%s) { try { out(\"tdz\", %s); } catch (e) { out(\"tdz\", String(e)); } }", g.cond(0), r)
		g.line("  try { out(\"tdz\", %s()); } catch (e) { out(\"tdz\", String(e)); }", f)
		g.line("  let %s = %s, %s = %s;", z, g.expr(kNum, 1), r, g.expr(kNum, 0))
		g.line("  %s = %s() + %s;", g.assignable(kNum), f, r)
		g.line("}")
	case 9:
		c := g.id("c")
		g.line("{")
		g.line("  const %s = %s;", c, g.varOf(kAny))
		g.line("  try { %s%s; } catch (e) { out(\"const\", String(e)); }", c, g.pick("++", "--", " += 1", " = 2"))
		g.line("}")
	case 10:
		// A compound assignment to a computed member: the key converted once.
		// On an array the key stays small (index): a write at 2^31 makes
		// the array that long, and a later concat walks every index.
		if g.p(1, 2) {
			g.line("%s[%s] %s= %s;", g.varOf(kArr), g.pick(g.index(1), `"`+fmt.Sprint(g.n(4))+`"`), g.pick("+", "|", "-", "*"), g.expr(kNum, 1))
		} else {
			g.line("%s[%s]%s;", g.varOf(kObj), g.pick(g.varOf(kNum), g.varOf(kStr), g.varOf(kAny)), g.pick("++", "--"))
		}
	case 11:
		g.line("LG = (LG + %s) | 0;", g.expr(kNum, 1))
	case 12:
		if g.sloppyFn {
			// A sloppy write creates a global; delete removes it again.
			v := fmt.Sprintf("zzG%d", g.n(3))
			g.line("%s = %s;", v, g.expr(kNum, 1))
			g.line("out(\"del\", delete %s, typeof %s);", v, v)
		} else {
			g.line("try { zzR%d = %s; } catch (e) { out(\"ref\", String(e)); }", g.n(3), g.expr(kNum, 1))
		}
	default:
		var ks []ctorInfo
		for _, c := range g.ctors {
			if c.class {
				ks = append(ks, c)
			}
		}
		if len(ks) == 0 {
			return false
		}
		k, o := ks[g.n(len(ks))], g.varOf(kObj)
		switch g.n(3) {
		case 0:
			g.line("try { %s = %s.has(%s) ? 1 : 0; } catch (e) { out(\"has\", String(e)); }", g.assignable(kNum), k.name, o)
		case 1:
			g.line("try { %s.g = %s; %s = %s.g; } catch (e) { out(\"acc\", String(e)); }", o, g.expr(kNum, 1), g.assignable(kAny), o)
		default:
			g.line("%s = %s.make(%s);", g.assignable(kObj), k.name, g.expr(kNum, 1))
		}
	}
	return true
}
