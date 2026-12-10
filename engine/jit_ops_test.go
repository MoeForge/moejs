package engine

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/compiler"
	"github.com/MoeForge/moejs/syntax"
	"github.com/stretchr/testify/require"
)

// Differential tests of the JIT's per-opcode templates. Each case is a script whose functions
// drive one op family through every guard of its fast path both ways and
// through every exit: operands of each kind, inline-cache hits and misses,
// prototype epoch changes, holes, frozen and shared arrays, accessors,
// proxies, dictionary-mode objects, typed arrays of every element type,
// NaN payloads and -0. Its completion value, a trace of what each call
// returned or threw, is compared with the trace the interpreter recorded
// (testdata/jit_ops.golden, written by -jitops.update from a build or a
// run without the JIT).
//
// Run against the JIT with every eligible function compiled at its first
// call:
//
//	go test -tags moejs_jit -run 'TestJITOps' ./engine     # MOEJS_JIT_THRESHOLD=0
//
// and for the families that store pointers or allocate, also with
// GOGC=1 and GODEBUG=gccheckmark=1. Every case runs in four realms: a
// fresh one, a second fresh one over the same compiled code (the code is
// shared, so nothing realm-specific may be baked into it), one with shared
// intrinsics (frozen, flagShared) unless the case changes intrinsics, and
// one with a memory limit (the charging paths). Each realm has a global
// gc() that collects while JavaScript frames, compiled ones among them,
// are suspended in a call to Go.
//
// A case lists the ops it is for: the test fails when the compiler no
// longer emits one of them, so a case cannot silently stop testing its op.
//
// The golden traces are amd64's interpreter's (jitOpsBaseArch). Where
// another architecture's interpreter computes a different trace, the file
// holds that trace too, under the key with "@" and the architecture
// (arith/binary-numbers@arm64): Go's math.Pow, which ** calls, differs in
// the last bit between amd64 and arm64, and each architecture's JIT must
// match its own interpreter. -jitops.update on another architecture
// records only those differences.
//
// Each family runs in a child process of the test binary (jitOpsChild):
// the shared-intrinsics realms publish shapes into the process-wide shared
// shape tree, which is bounded for the whole process (maxSharedShapes), and
// in the package's own process they would leave too little of it for the
// tests that run after them (TestSharedShapeTree).

var jitOpsUpdate = flag.Bool("jitops.update", false, "rewrite testdata/jit_ops.golden from this run (interpreter only)")

const jitOpsGolden = "testdata/jit_ops.golden"

// jitOpsBaseArch is the architecture whose traces are the golden file's
// plain keys.
const jitOpsBaseArch = "amd64"

// jitOpsWant returns the golden trace of key for this architecture.
func jitOpsWant(golden map[string]string, key string) (string, bool) {
	if v, ok := golden[key+"@"+runtime.GOARCH]; ok {
		return v, true
	}
	v, ok := golden[key]
	return v, ok
}

// jitOpsCase is one differential program.
type jitOpsCase struct {
	name string
	ops  []bytecode.Op // ops the compiled script must contain
	src  string        // the body; the prelude comes first, main() is called, out joined
	// noShared skips the shared-intrinsics realm (the case changes an
	// intrinsic, which a shared realm refuses).
	noShared bool
	// rewrite replaces each op of the compiled code by another of the same
	// operand layout (SetProp's sloppy form by SetPropSloppy, ...): ops the
	// compiler no longer emits but bytecode may have.
	rewrite func(w uint32) uint32
}

// jitOpsPrelude renders values without ambiguity: -0, a NaN with other bits
// than the canonical ones, holes, and thrown errors with their messages.
const jitOpsPrelude = `
var __f64 = new Float64Array(1), __u32 = new Uint32Array(__f64.buffer);
function bits(x) { __f64[0] = x; return __u32[1].toString(16) + ":" + __u32[0].toString(16); }
function show(v) {
  switch (typeof v) {
  case "number":
    if (v !== v) { var b = bits(v); return b === "7ff80000:1" ? "NaN" : "NaN!" + b; }
    return Object.is(v, -0) ? "-0" : String(v);
  case "string": return JSON.stringify(v);
  case "bigint": return v + "n";
  case "symbol": return v.toString();
  case "function": return "fn:" + v.name;
  case "undefined": return "u";
  case "boolean": return v ? "T" : "F";
  }
  if (v === null) return "null";
  if (Array.isArray(v)) {
    var s = [];
    for (var i = 0; i < v.length; i++) s.push(i in v ? show(v[i]) : "_");
    return "[" + s.join(",") + "]";
  }
  var ks = Object.keys(v), p = [];
  for (var j = 0; j < ks.length; j++) p.push(ks[j] + ":" + show(v[ks[j]]));
  return "{" + p.join(",") + "}";
}
function t(f) {
  try { return show(f()); }
  catch (e) { return "!" + (e instanceof Error ? e.name + ":" + e.message : show(e)); }
}
var out = [];
// Strings go in as they are (t's results are shown already); any other
// value is shown, so that -0, NaN payloads and undefined survive the join.
out.push = function () {
  for (var i = 0; i < arguments.length; i++) { var a = arguments[i]; this[this.length] = typeof a === "string" ? a : show(a); }
  return this.length;
};
function log() { for (var i = 0; i < arguments.length; i++) out.push(show(arguments[i])); }
`

const jitOpsSuffix = "\nmain();\nout.join(\" \")\n"

// jitOpsRealms are the realm settings every case runs in.
var jitOpsRealms = []struct {
	name   string
	shared bool
	new    func() *Realm
}{
	{"fresh", false, NewRealm},
	{"again", false, NewRealm},
	{"shared", true, func() *Realm { return NewRealmWith(RealmOptions{SharedIntrinsics: true}) }},
	{"memlimit", false, func() *Realm { return NewRealmWith(RealmOptions{MemoryLimit: 1 << 32}) }},
}

// jitOpsGC installs gc(): a collection while the frames that called it,
// compiled or not, wait for Go.
func jitOpsGC(t *testing.T, r *Realm) {
	t.Helper()
	gc := r.NewNativeFunction(FromGoString("gc"), 0, func(*Realm, Value, []Value) (Value, error) {
		runtime.GC()
		return Undefined(), nil
	})
	require.NoError(t, r.Global.SetProp(r, InternKey("gc"), ObjectValue(gc)))
}

// jitOpsCompile compiles the case's script, applies its rewrite and checks
// that every op the case is for is there.
func jitOpsCompile(t *testing.T, c *jitOpsCase) *bytecode.Function {
	t.Helper()
	src := jitOpsPrelude + c.src + jitOpsSuffix
	s, err := syntax.ParseScript(c.name+".js", src, syntax.Options{})
	require.NoError(t, err)
	code, err := compiler.CompileScript(s)
	require.NoError(t, err)
	seen := map[bytecode.Op]bool{}
	var walk func(fn *bytecode.Function)
	walk = func(fn *bytecode.Function) {
		for pc := 0; pc < len(fn.Code); {
			w := fn.Code[pc]
			if c.rewrite != nil {
				w = c.rewrite(w)
				fn.Code[pc] = w
			}
			op := bytecode.Op(w)
			seen[op] = true
			pc += 1 + op.ExtraWords()
		}
		for _, ch := range fn.Children {
			walk(ch)
		}
	}
	walk(code)
	for _, op := range c.ops {
		require.True(t, seen[op], "the compiled case has no %s", op)
	}
	return code
}

// jitOpsRun runs the cases in every realm setting and compares their
// traces with the golden file, or records them there (-jitops.update).
func jitOpsRun(t *testing.T, family string, cases []jitOpsCase) {
	if !jitOpsChild(t) {
		return
	}
	golden := jitOpsReadGolden(t)
	got := map[string]string{}
	for i := range cases {
		c := &cases[i]
		key := family + "/" + c.name
		t.Run(c.name, func(t *testing.T) {
			code := jitOpsCompile(t, c)
			var first string
			for ri, rs := range jitOpsRealms {
				if rs.shared && c.noShared {
					continue
				}
				r := rs.new()
				jitOpsGC(t, r)
				v, err := r.RunScript(code)
				var res string
				if err != nil {
					res = "ERROR " + errorString(err)
				} else {
					res = v.String()
				}
				if ri == 0 {
					first = res
					got[key] = res
				}
				if *jitOpsUpdate {
					require.Equal(t, first, res, "realm %s differs from realm fresh", rs.name)
					continue
				}
				want, ok := jitOpsWant(golden, key)
				require.True(t, ok, "no golden trace for %s (go test -run %s -jitops.update without the JIT: no tag, or MOEJS_JIT=0)", key, t.Name())
				if res != want {
					t.Fatalf("realm %s: trace differs from the interpreter's\n%s", rs.name, jitOpsDiff(want, res))
				}
			}
		})
	}
	if *jitOpsUpdate {
		jitOpsWriteGolden(t, family, got)
	}
}

// jitOpsChildEnv marks the child process a TestJITOps* test runs its cases
// in.
const jitOpsChildEnv = "MOEJS_JITOPS_CHILD"

// jitOpsChild reports whether the calling test runs its cases in this
// process: in the child, yes; in the parent it runs the test again, alone,
// in a child process of the test binary, with the same environment (the
// JIT's switches, GOGC, GODEBUG) and the subtest part of -test.run, and
// fails with the child's output when the child fails.
func jitOpsChild(t *testing.T) bool {
	t.Helper()
	if os.Getenv(jitOpsChildEnv) == "1" {
		return true
	}
	run := "^" + regexp.QuoteMeta(t.Name()) + "$"
	if f := flag.Lookup("test.run"); f != nil {
		if _, sub, ok := strings.Cut(f.Value.String(), "/"); ok {
			run += "/" + sub
		}
	}
	args := []string{"-test.run=" + run, "-test.count=1"}
	if testing.Verbose() {
		args = append(args, "-test.v")
	}
	if *jitOpsUpdate {
		args = append(args, "-jitops.update")
	}
	if d, ok := t.Deadline(); ok {
		args = append(args, "-test.timeout="+time.Until(d).Round(time.Second).String())
	}
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), jitOpsChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s in a child process: %v\n%s", t.Name(), err, out)
	}
	if testing.Verbose() {
		t.Logf("child process:\n%s", out)
	}
	return false
}

// jitOpsDiff names the first item of the space-separated traces that differs.
func jitOpsDiff(want, got string) string {
	w, g := strings.Split(want, " "), strings.Split(got, " ")
	for i := 0; i < len(w) || i < len(g); i++ {
		var a, b string
		if i < len(w) {
			a = w[i]
		}
		if i < len(g) {
			b = g[i]
		}
		if a != b {
			lo := max(0, i-3)
			return fmt.Sprintf("item %d: want %q, got %q\nwant ...%s\ngot  ...%s", i, a, b,
				strings.Join(w[lo:min(len(w), i+4)], " "), strings.Join(g[lo:min(len(g), i+4)], " "))
		}
	}
	return "equal"
}

func jitOpsReadGolden(t *testing.T) map[string]string {
	t.Helper()
	m := map[string]string{}
	f, err := os.Open(jitOpsGolden)
	if os.IsNotExist(err) && *jitOpsUpdate {
		return m
	}
	require.NoError(t, err)
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<24)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		k, v, ok := strings.Cut(line, "\t")
		require.True(t, ok, "golden line %q", line)
		s, err := strconv.Unquote(v)
		require.NoError(t, err, k)
		m[k] = s
	}
	require.NoError(t, sc.Err())
	return m
}

// jitOpsWriteGolden replaces the family's traces in the golden file: on
// jitOpsBaseArch its plain keys, elsewhere this architecture's keys, for
// the traces that differ from the plain ones.
func jitOpsWriteGolden(t *testing.T, family string, got map[string]string) {
	t.Helper()
	require.False(t, JITEnabled(), "record the golden traces with the interpreter (MOEJS_JIT=0)")
	m := jitOpsReadGolden(t)
	base := runtime.GOARCH == jitOpsBaseArch
	suffix := "@" + runtime.GOARCH
	for k := range m {
		if strings.HasPrefix(k, family+"/") && (base && !strings.Contains(k, "@") || !base && strings.HasSuffix(k, suffix)) {
			delete(m, k)
		}
	}
	for k, v := range got {
		switch {
		case base:
			m[k] = v
		case m[k] != v:
			_, ok := m[k]
			require.True(t, ok, "no %s trace for %s: record it on %s first", jitOpsBaseArch, k, jitOpsBaseArch)
			m[k+suffix] = v
		}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	sb.WriteString("# Traces of engine/jit_ops_test.go as the interpreter runs them (key@arch: another architecture's, where it differs); go test -run TestJITOps -jitops.update rewrites them.\n")
	for _, k := range keys {
		sb.WriteString(k + "\t" + strconv.Quote(m[k]) + "\n")
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(jitOpsGolden), 0o755))
	require.NoError(t, os.WriteFile(jitOpsGolden, []byte(sb.String()), 0o644))
}

// rewriteOp returns a rewrite that turns op from into op to when keep
// accepts the instruction word.
func rewriteOp(from, to bytecode.Op, keep func(w uint32) bool) func(uint32) uint32 {
	return func(w uint32) uint32 {
		if bytecode.Op(w) == from && (keep == nil || keep(w)) {
			return w&^0xFF | uint32(to)
		}
		return w
	}
}

// --- props ---------------------------------------------------------------------

var jitOpsPropsCases = []jitOpsCase{
	{name: "getprop-depth", ops: []bytecode.Op{bytecode.GetProp}, src: `
function get(o) { return o.x; }
function main() {
  var P = {x: "p1"}, Q = Object.create(P), R = Object.create(Q);
  var d = {x: "dict"};
  for (var i = 0; i < 80; i++) d["k" + i] = i;
  delete d.k3;
  var objs = [{x: 1}, {x: 2}, {y: 0, x: 3}, Object.create(P), Object.create(Q), Object.create(R),
    {}, [], function () {}, {y: 1}, d, Object.create(null),
    {get x() { return "getter"; }}, Object.create({get x() { return "pget"; }}),
    new Proxy({x: "px"}, {}), new Proxy({}, {get: function (t, k) { return "trap:" + String(k); }}),
    "abc", 5, true, Symbol.iterator, 7n, null, undefined];
  for (var round = 0; round < 3; round++) {
    for (var j = 0; j < objs.length; j++) {
      var o = objs[j];
      out.push(t(function () { return get(o); }));
    }
    gc();
  }
}`},
	{name: "getprop-epoch", ops: []bytecode.Op{bytecode.GetProp}, src: `
function get(o) { return o.x; }
function main() {
  var P = {x: 1, z: 0}, o = Object.create(P), r = [];
  r.push(get(o), get(o));
  P.x = 2; r.push(get(o));
  o.x = 3; r.push(get(o), get(o));
  delete o.x; r.push(get(o), get(o));
  Object.defineProperty(P, "x", {get: function () { return "g" + this.z; }, configurable: true});
  r.push(get(o), get(o));
  P.z = 5; r.push(get(o));
  delete P.x; r.push(get(o), get(o));
  var M = {x: "mid"}; Object.setPrototypeOf(M, P); Object.setPrototypeOf(o, M);
  r.push(get(o), get(o));
  M.x = "mid2"; r.push(get(o));
  Object.setPrototypeOf(o, null); r.push(get(o), get(o));
  Object.freeze(P); r.push(get(Object.create(P)));
  log(r);
}`},
	{name: "getprop-poly", ops: []bytecode.Op{bytecode.GetProp}, src: `
function get(o) { return o.v; }
function main() {
  var shapes = [];
  for (var i = 0; i < 10; i++) { var o = {}; o["p" + i] = i; o.v = i * 10; shapes.push(o); }
  var sum = 0;
  for (var r = 0; r < 100; r++) for (var j = 0; j < 2; j++) sum += get(shapes[j]);
  log(sum);
  for (var r = 0; r < 100; r++) for (var j = 0; j < 4; j++) sum += get(shapes[j]);
  log(sum);
  for (var r = 0; r < 100; r++) for (var j = 0; j < 10; j++) sum += get(shapes[j]);
  log(sum);
  shapes[3].v = "s"; log(get(shapes[3]), get(shapes[2]));
  var protos = [];
  for (var i = 0; i < 6; i++) { var p = {}; p["q" + i] = 1; p.v = "p" + i; protos.push(Object.create(p)); }
  var acc = "";
  for (var r = 0; r < 30; r++) for (var j = 0; j < 6; j++) acc += get(protos[j]);
  log(acc.length, acc.slice(0, 12));
}`},
	{name: "getprop-string-proto", noShared: true, ops: []bytecode.Op{bytecode.GetProp}, src: `
function get(s) { return s.x; }
function meth(s) { return s.slice; }
function main() {
  var r = [];
  for (var i = 0; i < 3; i++) r.push(get("abc"), meth("abc"), get(""));
  String.prototype.x = "sx"; r.push(get("abc"), get("abc"));
  Object.defineProperty(String.prototype, "x", {get: function () { return "len" + this.length; }, configurable: true});
  r.push(get("abcd"), get("ab"));
  delete String.prototype.x; r.push(get("abc"));
  Object.prototype.x = "ox"; r.push(get("abc"), get({}));
  delete Object.prototype.x; r.push(get("abc"), get({}));
  log(r);
}`},
	{name: "getlen", ops: []bytecode.Op{bytecode.GetLen}, src: `
function len(x) { return x.length; }
function argsLen() { return len(arguments); }
function main() {
  var a = [1, 2, 3], b = []; b[10] = 1;
  var rope = "ab".repeat(3) + String(a);
  var vals = [a, b, [], "hello", "héllo\u{1F600}", rope, "", {length: 7}, Object.create({length: "p"}),
    {get length() { return "g"; }}, new Int16Array(5), new Float64Array(new ArrayBuffer(64), 8),
    function (x, y) {}, new String("abc"), 5, true, Symbol("s"), null, undefined];
  for (var round = 0; round < 3; round++) {
    for (var i = 0; i < vals.length; i++) { var v = vals[i]; out.push(t(function () { return len(v); })); }
    out.push(argsLen(), argsLen(1, 2, 3));
  }
  a.push(4); out.push(len(a)); a.length = 1; out.push(len(a)); a[100] = 0; out.push(len(a));
  var sh = new Array(3); out.push(len(sh));
  var ab = new ArrayBuffer(16, {maxByteLength: 64}), ta = new Int32Array(ab);
  out.push(t(function () { return len(ta); })); ab.resize(32); out.push(t(function () { return len(ta); }));
}`},
	{name: "setprop-strict", ops: []bytecode.Op{bytecode.SetProp}, src: `
function setS(o, v) { "use strict"; o.x = v; return o.x; }
function main() {
  var P = {}; Object.create(P);
  var d = {}; for (var i = 0; i < 80; i++) d["k" + i] = i;
  var makers = [
    function () { return {x: 0}; }, function () { return {}; }, function () { return {a: 1, b: 2, c: 3, d: 4}; },
    function () { return Object.preventExtensions({}); }, function () { return Object.preventExtensions({x: 1}); },
    function () { return Object.freeze({x: 1}); }, function () { return Object.seal({x: 1}); },
    function () { return {get x() { return "g"; }}; }, function () { return {set x(v) { this.y = v; }, get x() { return this.y; }}; },
    function () { return Object.create({set x(v) { this.w = v; }}); },
    function () { return Object.create(Object.freeze({x: 1})); },
    function () { return []; }, function () { return function () {}; }, function () { return new Int8Array(2); },
    function () { return new Proxy({}, {set: function (t, k, v) { t[k] = "trap" + String(v); return true; }}); },
    function () { return d; }, function () { return Object.create(null); }, function () { return P; },
    function () { return new String("s"); },
    function () { return 5; }, function () { return "s"; }, function () { return null; }, function () { return undefined; }];
  var vals = [1, "str", 2.5, null, {k: 1}, -0];
  for (var m = 0; m < makers.length; m++) {
    for (var k = 0; k < vals.length; k++) {
      var o = makers[m](), v = vals[k];
      out.push(t(function () { return setS(o, v); }));
      out.push(t(function () { return setS(o, v); }));
    }
    if (m % 6 == 0) gc();
  }
}`},
	{name: "setprop-sloppy", ops: []bytecode.Op{bytecode.SetProp}, src: `
function setL(o, v) { o.x = v; return o.x; }
function main() {
  var makers = [
    function () { return {x: 0}; }, function () { return {}; }, function () { return Object.preventExtensions({}); },
    function () { return Object.freeze({x: 1}); }, function () { return {get x() { return "g"; }}; },
    function () { return Object.create(Object.freeze({x: 1})); }, function () { return []; },
    function () { return new Proxy({}, {set: function () { return false; }}); },
    function () { return 5; }, function () { return "s"; }, function () { return null; }];
  var vals = [1, "str", {k: 1}];
  for (var m = 0; m < makers.length; m++)
    for (var k = 0; k < vals.length; k++) {
      var o = makers[m](), v = vals[k];
      out.push(t(function () { return setL(o, v); }), t(function () { return setL(o, v); }));
    }
}`},
	{name: "setprop-sloppy-op", ops: []bytecode.Op{bytecode.SetPropSloppy},
		rewrite: rewriteOp(bytecode.SetProp, bytecode.SetPropSloppy, func(w uint32) bool { return bytecode.DecodeC(w) == bytecode.SetPropSloppyFlag }),
		src: `
function setL(o, v) { o.x = v; return o.x; }
function main() {
  var makers = [function () { return {x: 0}; }, function () { return {}; }, function () { return Object.freeze({x: 1}); },
    function () { return {set x(v) { this.y = v; }, get x() { return "y" + this.y; }}; }, function () { return 5; }, function () { return null; }];
  for (var m = 0; m < makers.length; m++) {
    var o = makers[m]();
    out.push(t(function () { return setL(o, 1); }), t(function () { return setL(o, "a"); }), t(function () { return setL(o, 2); }));
  }
}`},
	{name: "setprop-ctor-add", ops: []bytecode.Op{bytecode.SetProp}, src: `
function Pt(a, b, c) { this.a = a; this.b = b; this.c = c; }
function Big() { this.p0 = 0; this.p1 = 1; this.p2 = 2; this.p3 = 3; this.p4 = 4; this.p5 = 5; this.p6 = 6; this.p7 = 7; this.p8 = 8; }
function main() {
  var sum = 0, last;
  for (var i = 0; i < 300; i++) {
    var p = new Pt(i, "s" + i, {i: i});
    sum += p.a + p.c.i;
    last = p;
    if (i % 100 == 0) gc();
  }
  log(sum, last);
  var bs = 0;
  for (var i = 0; i < 50; i++) { var b = new Big(); bs += b.p8 + b.p0; }
  log(bs, Object.keys(new Big()).join());
  Pt.prototype.d = 1;
  var q = new Pt(1, 2, 3); log(q, q.d);
  Object.defineProperty(Pt.prototype, "b", {set: function (v) { this.bb = v; }, configurable: true});
  log(new Pt(1, 2, 3));
  globalThis.gsp = 1; var g = globalThis; g.gsp = 2; log(g.gsp);
}`},
	{name: "getglobal", ops: []bytecode.Op{bytecode.GetGlobal, bytecode.GetGlobalOrUndef}, src: `
var gv = 1;
let gl = 2;
const gk = 3;
Object.defineProperty(globalThis, "gacc", {get: function () { return "acc"; }, configurable: true});
function g1() { return gv; }
function g2() { return gl; }
function g3() { return gacc; }
function g4() { return missing; }
function g5() { return typeof missing; }
function g6() { return typeof gv; }
function g7() { return gd; }
function g8() { return gk; }
function main() {
  for (var i = 0; i < 3; i++) out.push(t(g1), t(g2), t(g3), t(g4), t(g5), t(g6), t(g8));
  gv = "changed"; out.push(t(g1));
  globalThis.gd = 5; out.push(t(g7), t(g7));
  delete globalThis.gd; out.push(t(g7), t(g7));
  globalThis.gd = 6; out.push(t(g7));
  Object.defineProperty(globalThis, "gd", {get: function () { return "gdacc"; }, configurable: true}); out.push(t(g7));
  for (var i = 0; i < 70; i++) globalThis["many" + i] = i;
  out.push(t(g1), t(g7), t(function () { return many69; }));
}`},
	{name: "setglobal", ops: []bytecode.Op{bytecode.SetGlobal}, src: `
var gv = 1;
let gl = 2;
const gk = 3;
var setLog = [];
Object.defineProperty(globalThis, "gset", {get: function () { return "get"; }, set: function (v) { setLog.push(v); }, configurable: true});
function s1(v) { "use strict"; gv = v; return gv; }
function s2(v) { "use strict"; missing2 = v; }
function s3(v) { sloppyNew = v; return sloppyNew; }
function s4(v) { "use strict"; NaN = v; }
function s5(v) { NaN = v; return NaN; }
function s6(v) { "use strict"; gl = v; return gl; }
function s7(v) { "use strict"; gk = v; }
function s8(v) { "use strict"; gset = v; return gset; }
function s9(v) { "use strict"; gw = v; return gw; }
function main() {
  var vals = [1, "s", {o: 1}, 2.5];
  for (var i = 0; i < vals.length; i++) {
    var v = vals[i];
    out.push(t(function () { return s1(v); }), t(function () { return s2(v); }), t(function () { return s3(v); }),
      t(function () { return s4(v); }), t(function () { return s5(v); }), t(function () { return s6(v); }),
      t(function () { return s7(v); }), t(function () { return s8(v); }));
    gc();
  }
  globalThis.gw = 0; out.push(t(function () { return s9(1); }), t(function () { return s9(2); }));
  Object.defineProperty(globalThis, "gw", {value: 9, writable: false, configurable: true});
  out.push(t(function () { return s9(3); }));
  delete globalThis.gw; out.push(t(function () { return s9(4); }));
  log(setLog);
}`},
	{name: "setglobal-sloppy-op", ops: []bytecode.Op{bytecode.SetGlobalSloppy},
		rewrite: rewriteOp(bytecode.SetGlobal, bytecode.SetGlobalSloppy, nil), src: `
var gv = 1;
function s3(v) { gv = v; sloppyNew2 = v; return gv + "/" + sloppyNew2; }
function s5(v) { NaN = v; return NaN; }
function main() { for (var i = 0; i < 3; i++) out.push(t(function () { return s3(i); }), t(function () { return s5(i); })); }`},
	{name: "definefield", ops: []bytecode.Op{bytecode.DefineField}, src: `
class A { x = 1; y = this.x + 1; static s = 4; }
class B extends A { z = this.y * 2; }
class Base { constructor(o) { return o; } }
class Der extends Base { f = 1; g = "two"; constructor(o) { super(o); } }
class G { set x(v) { log("setter called"); } }
class H extends G { x = 5; }
class M { a = 1; b = 2; c = 3; d = 4; e = 5; f = 6; g = 7; h = 8; i = 9; j = 10; k = 11; l = 12; m = 13; n = 14; o = 15; p = 16; q = 17; r = 18; }
function lit1(v) { return {a: v}; }
function main() {
  var s = 0;
  for (var i = 0; i < 100; i++) { var b = new B(); s += b.x + b.y + b.z; if (i == 50) gc(); }
  log(s, new B(), A.s);
  var targets = [function () { return {}; }, function () { return {f: "own"}; }, function () { return Object.preventExtensions({}); },
    function () { return Object.freeze({}); }, function () { return Object.seal({f: 0}); },
    function () { return new Proxy({}, {defineProperty: function (t, k, d) { log("trap " + k); return Reflect.defineProperty(t, k, d); }}); },
    function () { var d = {}; for (var i = 0; i < 80; i++) d["k" + i] = i; return d; },
    function () { return Object.defineProperty({}, "f", {value: 0, writable: false, configurable: false}); },
    function () { return []; }];
  for (var j = 0; j < targets.length; j++) {
    var tg = targets[j];
    out.push(t(function () { var o = new Der(tg()); return [o.f, o.g]; }), t(function () { var o = new Der(tg()); return [o.f, o.g]; }));
  }
  log(new H().x, Object.getOwnPropertyNames(new H()));
  var m = 0; for (var i = 0; i < 20; i++) m += new M().r; log(m, Object.keys(new M()).length);
  for (var i = 0; i < 3; i++) log(lit1(i), lit1("s" + i));
}`},
	{name: "super-delete-exits", ops: []bytecode.Op{bytecode.GetSuper, bytecode.SetSuper, bytecode.DelProp, bytecode.DelPropSloppy, bytecode.SetSuperSloppy}, src: `
class A { m() { return "A.m:" + this.k; } get g() { return "A.g"; } }
class B extends A { m() { return "B>" + super.m(); } setIt(v) { super.k = v; return this.k; } g2() { return super.g; } }
var objLit = { __proto__: { hi: function () { return "proto hi"; } }, hi() { return "own>" + super.hi(); }, put(v) { super.pv = v; return this.pv; } };
function del(o) { "use strict"; return delete o.x; }
function delS(o) { return delete o.x; }
function main() {
  var b = new B();
  for (var i = 0; i < 3; i++) out.push(t(function () { return b.setIt(i); }), t(function () { return b.m(); }), t(function () { return b.g2(); }));
  out.push(objLit.hi(), objLit.put(3));
  var objs = [{x: 1}, {}, Object.freeze({x: 1}), Object.defineProperty({}, "x", {value: 1}), [1], "s", 5];
  for (var j = 0; j < objs.length; j++) { var o = objs[j]; out.push(t(function () { return del(o); }), t(function () { return delS(o); })); }
  out.push(t(function () { return del(null); }), t(function () { return delS(undefined); }));
}`},
}

func TestJITOpsProps(t *testing.T) { jitOpsRun(t, "props", jitOpsPropsCases) }

// --- elems ---------------------------------------------------------------------

// jitOpsKeys are keys of every kind GetElem's and SetElem's guards tell
// apart: integers in and out of range, -0, fractions, NaN and the reserved
// scalars that read as NaNs, numeric strings, symbols, objects with
// toString or valueOf, BigInts.
const jitOpsKeys = `
var KEYS = [0, 1, 2, 3, 5, -1, -0, 0.5, 1.5, 2 ** 31, 2 ** 32 - 1, 2 ** 32, 2 ** 53, -(2 ** 31), NaN, Infinity, -Infinity,
  "0", "1", "01", "-0", "length", "x", true, false, null, undefined, Symbol.iterator, 1n,
  {toString: function () { return "1"; }}, {valueOf: function () { return 2; }, toString: function () { return "x"; }}];
`

var jitOpsElemsCases = []jitOpsCase{
	{name: "getelem-dense", ops: []bytecode.Op{bytecode.GetElem}, src: jitOpsKeys + `
function get(o, k) { return o[k]; }
function args() { return arguments; }
function main() {
  var holes = [1, , 3]; holes[5] = 6;
  var frozen = Object.freeze([10, 20, 30]);
  var withProto = [1, , 3]; Object.setPrototypeOf(withProto, Object.assign(Object.create(Array.prototype), {1: "from proto"}));
  var acc = []; Object.defineProperty(acc, 1, {get: function () { return "elem getter"; }}); acc[0] = 0;
  var sparse = []; sparse[100000] = "far"; sparse[1] = "near";
  var objs = [[10, 20, 30], holes, frozen, withProto, acc, sparse, [1.5, -0, NaN, "s", {o: 1}, null, undefined],
    args(7, 8, 9), {0: "o0", 1: "o1", x: "ox"}, "str", new String("abc"), Object.create([1, 2, 3]),
    new Proxy([4, 5, 6], {}), new Proxy({}, {get: function (t, k) { return "trap:" + String(k); }}), 42, true, Symbol("q"), 3n];
  for (var round = 0; round < 2; round++) {
    for (var i = 0; i < objs.length; i++)
      for (var j = 0; j < KEYS.length; j++) {
        var o = objs[i], k = KEYS[j];
        out.push(t(function () { return get(o, k); }));
      }
    gc();
  }
  out.push(t(function () { return get(null, 0); }), t(function () { return get(undefined, "x"); }));
  var big = []; for (var i = 0; i < 1000; i++) big.push(i * 2);
  var s = 0; for (var i = 0; i < 1000; i++) s += get(big, i); out.push(s);
}`},
	{name: "getelem-typed", ops: []bytecode.Op{bytecode.GetElem}, src: jitOpsKeys + `
function get(o, k) { return o[k]; }
function main() {
  var buf = new ArrayBuffer(64);
  var u8 = new Uint8Array(buf); for (var i = 0; i < 64; i++) u8[i] = (i * 37 + 200) & 255;
  var tas = [new Int8Array(buf), new Uint8Array(buf), new Uint8ClampedArray(buf), new Int16Array(buf), new Uint16Array(buf),
    new Int32Array(buf), new Uint32Array(buf), new Float32Array(buf), new Float64Array(buf), new BigInt64Array(buf),
    new BigUint64Array(buf), new Float64Array(buf, 8, 2), new Int32Array(buf, 4)];
  if (typeof Float16Array == "function") tas.push(new Float16Array(buf));
  var nan = new Float64Array([NaN, -0, Infinity, -1.5]), nanu = new Uint32Array(nan.buffer);
  nanu[1] = 0x7ff00000; nanu[0] = 1; tas.push(nan);
  var f32n = new Float32Array(2), f32u = new Uint32Array(f32n.buffer); f32u[0] = 0x7fc00001; f32u[1] = 0xff800000; tas.push(f32n);
  for (var i = 0; i < tas.length; i++)
    for (var j = 0; j < KEYS.length; j++) { var a = tas[i], k = KEYS[j]; out.push(t(function () { return get(a, k); })); }
  var rab = new ArrayBuffer(16, {maxByteLength: 32}), ri = new Int32Array(rab), rf = new Int32Array(rab, 0, 2);
  ri[3] = 33;
  for (var n = 0; n < 2; n++) out.push(t(function () { return get(ri, 3); }), t(function () { return get(rf, 1); }));
  rab.resize(8); out.push(t(function () { return get(ri, 3); }), t(function () { return get(ri, 1); }), t(function () { return get(rf, 1); }));
  rab.resize(4); out.push(t(function () { return get(rf, 0); }));
  var det = new Float64Array(4); det[1] = 5; out.push(get(det, 1));
  if (typeof det.buffer.transfer == "function") { det.buffer.transfer(); out.push(t(function () { return get(det, 1); }), t(function () { return det.length; })); }
  var f = new Float64Array(1000); for (var i = 0; i < 1000; i++) f[i] = i / 4;
  var s = 0; for (var i = 0; i < 1000; i++) s += get(f, i); out.push(s);
  Object.defineProperty(Int32Array.prototype, 2, {value: "proto2", configurable: true});
  out.push(t(function () { return get(new Int32Array(1), 2); }));
}`, noShared: true},
	{name: "getelem-inc", ops: []bytecode.Op{bytecode.GetElemInc}, src: `
function walk(a, start) { var k = start, r = []; for (var n = 0; n < 4; n++) r.push(a[++k]); r.push(k); return r; }
function main() {
  var objs = [[0, 1, 2, 3, 4, 5], [0, , 2, , 4], Object.freeze([9, 8, 7]), "abcdef", {0: "a", 1: "b", 2: "c", 3: "d", 4: "e"},
    new Int16Array([5, 6, 7, 8, 9, 10]), new Proxy([1, 2, 3, 4, 5, 6], {get: function (t, k) { return "p" + String(k); }})];
  var starts = [-1, 0, 2, -0, 0.5, NaN, "1", "x", null, undefined, true, 2 ** 53, {valueOf: function () { return 1; }}, 3n, Symbol.iterator];
  for (var i = 0; i < objs.length; i++)
    for (var j = 0; j < starts.length; j++) { var o = objs[i], s = starts[j]; out.push(t(function () { return walk(o, s); })); }
  out.push(t(function () { return walk(null, 0); }));
}`},
	{name: "getelem-ref", ops: []bytecode.Op{bytecode.GetElemRef}, src: jitOpsKeys + `
function upd(o, k) { o[k] += 1; return o[k]; }
function upd2(o, k) { return o[k]++; }
function main() {
  for (var j = 0; j < KEYS.length; j++) {
    var k = KEYS[j];
    var objs = [[1, 2, 3, 4], [1, , 3], Object.freeze([1, 2, 3]), {0: 1, 1: "s", x: 5}, new Float64Array([1, 2, 3]), new Uint8Array([255, 0, 1]), "abc"];
    for (var i = 0; i < objs.length; i++) {
      var o = objs[i];
      out.push(t(function () { return upd(o, k); }), t(function () { return upd2(o, k); }));
    }
  }
  out.push(t(function () { return upd(null, 0); }));
  var conv = 0, key = {toString: function () { conv++; return "q"; }}, ob = {q: 1};
  upd(ob, key); upd2(ob, key); out.push(conv, ob.q);
  var nk = 0, nkey = {toString: function () { nk++; return "q"; }};
  out.push(t(function () { return upd(undefined, nkey); }), nk);
}`},
	{name: "setelem", ops: []bytecode.Op{bytecode.SetElem}, src: jitOpsKeys + `
function setS(o, k, v) { "use strict"; o[k] = v; return o[k]; }
function setL(o, k, v) { o[k] = v; return o[k]; }
function main() {
  var makers = [function () { return [1, 2, 3, 4]; }, function () { return [1, , 3]; }, function () { return Object.freeze([1, 2, 3]); },
    function () { return Object.seal([1, 2, 3]); }, function () { return Object.preventExtensions([1, 2, 3]); },
    function () { var a = [1, 2, 3]; Object.defineProperty(a, 1, {value: 2, writable: false}); return a; },
    function () { var a = [1, 2, 3]; Object.defineProperty(a, "length", {writable: false}); return a; },
    function () { var a = [1, 2, 3]; Object.defineProperty(a, 1, {set: function (v) { this.s = v; }, get: function () { return "acc"; }}); return a; },
    function () { return [1, 2, 3, 4, 5, 6, 7, 8]; },
    function () { return {0: 1, x: 2}; }, function () { return "str"; }, function () { return 5; },
    function () { return new Proxy([1, 2], {set: function (t, k, v) { t[k] = "trap"; return true; }}); },
    function () { var a = [0, 1, 2]; Object.setPrototypeOf(a, {set 1(v) { this.ps = v; }}); return a; }];
  var vals = [7, "v", {o: 1}, null, -0, NaN];
  for (var m = 0; m < makers.length; m++)
    for (var j = 0; j < KEYS.length; j += 2)
      for (var vi = 0; vi < vals.length; vi += 3) {
        var k = KEYS[j], v = vals[vi];
        var a = makers[m](), b = makers[m]();
        out.push(t(function () { return setS(a, k, v); }), t(function () { return setL(b, k, v); }));
      }
  out.push(t(function () { return setS(null, 0, 1); }), t(function () { return setL(undefined, 0, 1); }));
  var konst = [1, 2, 3]; out.push(t(function () { return setS(konst, 0, "w"); }), konst);
  var big = new Array(1000).fill(0);
  for (var i = 0; i < 1000; i++) setS(big, i, {i: i});
  gc();
  var s = 0; for (var i = 0; i < 1000; i++) s += big[i].i; out.push(s);
}`},
	{name: "setelem-typed", ops: []bytecode.Op{bytecode.SetElem}, src: jitOpsKeys + `
function setS(o, k, v) { "use strict"; o[k] = v; return o[k]; }
function main() {
  var ctors = [Int8Array, Uint8Array, Uint8ClampedArray, Int16Array, Uint16Array, Int32Array, Uint32Array, Float32Array, Float64Array];
  if (typeof Float16Array == "function") ctors.push(Float16Array);
  var vals = [1, -1, 255.5, 256, -0, NaN, 1e10, -1e10, 0.1, Infinity, "7", true, null, undefined, {valueOf: function () { return 3; }}, 2 ** 31];
  for (var c = 0; c < ctors.length; c++) {
    for (var j = 0; j < KEYS.length; j += 3)
      for (var vi = 0; vi < vals.length; vi++) {
        var a = new ctors[c](4), k = KEYS[j], v = vals[vi];
        out.push(t(function () { return setS(a, k, v); }));
      }
  }
  var bi = new BigInt64Array(2);
  out.push(t(function () { return setS(bi, 0, 5n); }), t(function () { return setS(bi, 1, 5); }), t(function () { return setS(bi, 2, 5n); }));
  var f = new Float64Array(3), u = new Uint32Array(f.buffer);
  setS(f, 0, NaN); setS(f, 1, -0); setS(f, 2, 1.5);
  out.push(u[1].toString(16), u[0].toString(16), u[3].toString(16), u[2].toString(16));
  var rab = new ArrayBuffer(16, {maxByteLength: 32}), ri = new Float64Array(rab);
  out.push(t(function () { return setS(ri, 1, 2); })); rab.resize(8); out.push(t(function () { return setS(ri, 1, 3); }), ri.length);
  var cnt = 0, vv = {valueOf: function () { cnt++; return 1; }};
  out.push(t(function () { return setS(new Int8Array(1), 5, vv); }), cnt);
}`},
	{name: "setelem-sloppy-op", ops: []bytecode.Op{bytecode.SetElemSloppy}, rewrite: rewriteOp(bytecode.SetElem, bytecode.SetElemSloppy, nil), src: `
function setL(o, k, v) { o[k] = v; return o[k]; }
function main() {
  var objs = [function () { return [1, 2]; }, function () { return Object.freeze([1, 2]); }, function () { return new Int8Array(2); }, function () { return 5; }];
  for (var i = 0; i < objs.length; i++) { var o = objs[i](); out.push(t(function () { return setL(o, 1, 9); }), t(function () { return setL(o, 5, 9); })); }
  out.push(t(function () { return setL(null, 0, 1); }));
}`},
	{name: "array-literals", ops: []bytecode.Op{bytecode.ArrayPush, bytecode.ArrayPushK, bytecode.NewArrayK, bytecode.ArrayHole, bytecode.AppendSpread, bytecode.NewArray}, src: `
function lit(a, b) { return [a, b, 1, 2, 3, , a, ...b, "k", "l"]; }
function konst() { return [1, "two", null, undefined, 3.5]; }
function many(x) { var r = []; for (var i = 0; i < 40; i++) r = [x, i, ...r.slice(0, 3)]; return r; }
function grow(n) { var r = [n]; for (var i = 0; i < n; i++) r.push(i); return r; }
function main() {
  for (var i = 0; i < 3; i++) out.push(t(function () { return lit(i, [i, i + 1]); }), t(function () { return lit("s", "ab"); }), t(function () { return lit(0, 5); }));
  var k1 = konst(), k2 = konst(); k1[0] = "w"; out.push(show(k1), show(k2), show(konst()));
  k2.push(9); out.push(show(k2), show(konst()));
  out.push(show(many("x")));
  for (var i = 0; i < 20; i++) out.push(grow(i * 7).length);
  gc();
  Object.defineProperty(Array.prototype, 3, {set: function (v) { log("proto setter " + v); }, configurable: true});
  out.push(show(lit(1, [2])));
  delete Array.prototype[3];
  var it = {}; it[Symbol.iterator] = function* () { yield 1; yield 2; };
  out.push(show(lit(0, it)));
}`, noShared: true},
	{name: "defineelem", ops: []bytecode.Op{bytecode.DefineElem}, src: `
function obj(k, v) { return {[k]: v, a: 1, [k + "2"]: v}; }
function main() {
  var keys = ["x", 0, 1.5, -0, Symbol.iterator, null, {toString: function () { return "ts"; }}];
  for (var i = 0; i < keys.length; i++) { var k = keys[i]; out.push(t(function () { var o = obj(k, i); return [Object.keys(o).join(), o[k]]; })); }
  Object.defineProperty(Object.prototype, "x", {set: function () { log("never"); }, configurable: true});
  out.push(t(function () { return obj("x", 1).x; }));
  delete Object.prototype.x;
}`, noShared: true},
}

func TestJITOpsElems(t *testing.T) { jitOpsRun(t, "elems", jitOpsElemsCases) }

// --- arith ---------------------------------------------------------------------

// jitOpsNums are the operands of the arithmetic and comparison cases:
// integers at the int32 and 2^53 edges, -0, NaN, the infinities, the
// smallest denormal, and the non-number values that read as NaN payloads
// (undefined, null, booleans) or go to the slow paths (strings, BigInts,
// objects with valueOf, symbols).
const jitOpsNums = `
var NUMS = [0, -0, 1, -1, 2, 3, 7, 0.5, -2.5, 2147483647, -2147483648, 2147483648, 4294967295, 4294967296, 2 ** 53, 2 ** 53 + 2, -(2 ** 53),
  1e308, 5e-324, NaN, Infinity, -Infinity, 31, 32, 33];
var OTHERS = [undefined, null, true, false, "", "3", "abc", "1e3", 1n, -3n, {valueOf: function () { return 4; }}, {toString: function () { return "5"; }}, [], [2], Symbol("s")];
var ALL = NUMS.concat(OTHERS);
`

var jitOpsArithCases = []jitOpsCase{
	{name: "binary-numbers", ops: []bytecode.Op{bytecode.Add, bytecode.Sub, bytecode.Mul, bytecode.Div, bytecode.Mod, bytecode.Exp}, src: jitOpsNums + `
function add(x, y) { return x + y; } function sub(x, y) { return x - y; } function mul(x, y) { return x * y; }
function div(x, y) { return x / y; } function mod(x, y) { return x % y; } function exp(x, y) { return x ** y; }
function main() {
  var fs = [add, sub, mul, div, mod, exp];
  for (var f = 0; f < fs.length; f++) {
    var fn = fs[f], row = [];
    for (var i = 0; i < NUMS.length; i++) for (var j = 0; j < NUMS.length; j++) row.push(show(fn(NUMS[i], NUMS[j])));
    out.push(fn.name + ":" + row.join(","));
  }
}`},
	{name: "binary-mixed", ops: []bytecode.Op{bytecode.Add, bytecode.Sub, bytecode.Mul, bytecode.Div, bytecode.Mod, bytecode.Exp}, src: jitOpsNums + `
function add(x, y) { return x + y; } function sub(x, y) { return x - y; } function mul(x, y) { return x * y; }
function div(x, y) { return x / y; } function mod(x, y) { return x % y; } function exp(x, y) { return x ** y; }
function main() {
  var fs = [add, sub, mul, div, mod, exp], small = [0, -0, 1, -2.5, NaN, 2 ** 53];
  for (var f = 0; f < fs.length; f++) {
    var fn = fs[f];
    for (var i = 0; i < ALL.length; i++)
      for (var j = 0; j < ALL.length; j++) {
        if (i < NUMS.length && j < NUMS.length && (small.indexOf(ALL[i]) < 0 || small.indexOf(ALL[j]) < 0)) continue;
        var x = ALL[i], y = ALL[j];
        out.push(t(function () { return fn(x, y); }));
      }
  }
}`},
	{name: "imm-inc", ops: []bytecode.Op{bytecode.AddImm, bytecode.SubImm, bytecode.Inc, bytecode.Dec, bytecode.PostInc, bytecode.PostDec, bytecode.ToNumeric}, src: jitOpsNums + `
function addi(x) { return x + 5; } function subi(x) { return x - 3; } function addn(x) { return x + -128; }
function inc(x) { return ++x; } function dec(x) { return --x; }
function pinc(x) { var y = x++; return [y, x]; } function pdec(x) { var y = x--; return [y, x]; }
function cinc() { const c = 1; c++; }
function loop(n) { var s = 0; for (var i = 0; i < n; i++) s += i; for (var j = n; j > 0; j--) s -= 0.5; return s; }
function main() {
  var fs = [addi, subi, addn, inc, dec, pinc, pdec];
  for (var f = 0; f < fs.length; f++) for (var i = 0; i < ALL.length; i++) { var fn = fs[f], x = ALL[i]; out.push(t(function () { return fn(x); })); }
  out.push(t(cinc), loop(1000), loop(0), t(function () { return loop("3"); }));
  var o = {n: 2 ** 53}; o.n++; o.n++; out.push(o.n);
}`},
	{name: "unary", ops: []bytecode.Op{bytecode.Neg, bytecode.Plus, bytecode.BitNot, bytecode.Not, bytecode.Typeof}, src: jitOpsNums + `
function neg(x) { return -x; } function plus(x) { return +x; } function bnot(x) { return ~x; } function not(x) { return !x; }
function tof(x) { return typeof x; }
function main() {
  var fs = [neg, plus, bnot, not, tof];
  var extra = [function () {}, class {}, new Proxy(function () {}, {}), new Proxy({}, {}), "x", 0n, new Boolean(false), document_all_like()];
  for (var f = 0; f < fs.length; f++) for (var i = 0; i < ALL.length + extra.length; i++) {
    var fn = fs[f], x = i < ALL.length ? ALL[i] : extra[i - ALL.length];
    out.push(t(function () { return fn(x); }));
  }
}
function document_all_like() { return Object.create(null); }`},
	{name: "bitwise", ops: []bytecode.Op{bytecode.BitAnd, bytecode.BitOr, bytecode.BitXor, bytecode.Shl, bytecode.Shr, bytecode.UShr}, src: jitOpsNums + `
function band(x, y) { return x & y; } function bor(x, y) { return x | y; } function bxor(x, y) { return x ^ y; }
function shl(x, y) { return x << y; } function shr(x, y) { return x >> y; } function ushr(x, y) { return x >>> y; }
function main() {
  var fs = [band, bor, bxor, shl, shr, ushr];
  for (var f = 0; f < fs.length; f++) {
    var fn = fs[f], row = [];
    for (var i = 0; i < NUMS.length; i++) for (var j = 0; j < NUMS.length; j++) row.push(show(fn(NUMS[i], NUMS[j])));
    out.push(fn.name + ":" + row.join(","));
    for (var i = NUMS.length; i < ALL.length; i++) { var x = ALL[i]; out.push(t(function () { return fn(x, 3); }), t(function () { return fn(-7, x); })); }
  }
  var h = 0; for (var i = 0; i < 1000; i++) h = (h * 31 + i) | 0; out.push(h);
  var u = 0xdeadbeef; for (var i = 0; i < 64; i++) u = (u >>> 1) ^ (u << 31); out.push(u);
}`},
	{name: "compare", ops: []bytecode.Op{bytecode.Lt, bytecode.Le, bytecode.Gt, bytecode.Ge, bytecode.Eq, bytecode.Ne, bytecode.StrictEq, bytecode.StrictNe}, src: jitOpsNums + `
function lt(x, y) { return x < y; } function le(x, y) { return x <= y; } function gt(x, y) { return x > y; } function ge(x, y) { return x >= y; }
function eq(x, y) { return x == y; } function ne(x, y) { return x != y; } function seq(x, y) { return x === y; } function sne(x, y) { return x !== y; }
function main() {
  var o = {}, s1 = "ab" + "c".repeat(3), s2 = "abccc", f = function () {};
  var vals = ALL.concat([o, s1, s2, "abccc", f, 10n, 10, "10", 2 ** 64, BigInt(2 ** 64)]);
  var fs = [lt, le, gt, ge, eq, ne, seq, sne];
  for (var k = 0; k < fs.length; k++) {
    var fn = fs[k], row = [];
    for (var i = 0; i < vals.length; i++) for (var j = 0; j < vals.length; j++) {
      var x = vals[i], y = vals[j];
      row.push(t(function () { return fn(x, y); }));
    }
    out.push(fn.name + ":" + row.join(""));
  }
  out.push(seq(o, o), eq(o, o), seq(s1, s2), eq(s1, s2), seq(1n, 1n), eq(1n, 1), seq(NaN, NaN), seq(-0, 0), eq(null, undefined), seq(null, undefined));
}`},
	{name: "typeofis-instanceof-in", ops: []bytecode.Op{bytecode.TypeofIs, bytecode.InstanceOf, bytecode.In}, src: `
function isNum(x) { var r = typeof x === "number"; return r; } function isFn(x) { var r = typeof x === "function"; return r; }
function isObj(x) { var r = typeof x === "object"; return r; } function isUnd(x) { var r = typeof x === "undefined"; return r; }
function isStr(x) { var r = typeof x === "string"; return r; } function isBig(x) { var r = typeof x === "bigint"; return r; }
function isSym(x) { var r = typeof x === "symbol"; return r; } function isBool(x) { var r = typeof x === "boolean"; return r; }
function inst(x, C) { return x instanceof C; }
function has(k, o) { return k in o; }
class A {} class B extends A {}
function F() {} F.prototype = {};
var bound = A.bind(null);
var custom = {}; custom[Symbol.hasInstance] = function (v) { return v === 1; };
function main() {
  var vals = [1, NaN, -0, "s", "", true, undefined, null, {}, [], function () {}, class {}, A, Symbol(), 2n,
    new Proxy({}, {}), new Proxy(function () {}, {}), new B(), new A(), new F(), Object.create(null)];
  var tf = [isNum, isFn, isObj, isUnd, isStr, isBig, isSym, isBool];
  for (var i = 0; i < vals.length; i++) { var row = ""; for (var k = 0; k < tf.length; k++) row += tf[k](vals[i]) ? "1" : "0"; out.push(row); }
  var ctors = [A, B, F, Object, Function, Array, bound, custom, new Proxy(A, {}), {}, 5, Symbol.iterator];
  for (var i = 0; i < vals.length; i++) for (var c = 0; c < ctors.length; c++) { var v = vals[i], C = ctors[c]; out.push(t(function () { return inst(v, C); })); }
  F.prototype = A.prototype; out.push(inst(new B(), F));
  var deep = new A(); for (var i = 0; i < 70; i++) deep = Object.create(deep); out.push(inst(deep, A), inst(deep, B));
  var objs = [{x: 1}, [1, 2], Object.create({x: 1}), new Proxy({}, {has: function (t, k) { return k === "x"; }}), "str", null];
  var ks = ["x", 0, 1, 2, "length", Symbol.iterator, -0];
  for (var i = 0; i < objs.length; i++) for (var j = 0; j < ks.length; j++) { var o = objs[i], k = ks[j]; out.push(t(function () { return has(k, o); })); }
}`},
	{name: "jmptypeof", ops: []bytecode.Op{bytecode.JmpTypeofIs, bytecode.JmpTypeofNot}, src: `
function kinds(x) {
  var s = "";
  if (typeof x === "number") s += "n"; if (typeof x !== "function") s += "F";
  if (typeof x === "object") s += "o"; if (typeof x === "undefined") s += "u";
  if (typeof x === "string") s += "s"; if (typeof x !== "bigint") s += "B";
  if (typeof x === "symbol") s += "y"; if (typeof x === "boolean") s += "b";
  if (typeof x === "function") s += "f";
  return s;
}
function unwrap(x) { var n = 0; do { x = x[0]; n++; } while (typeof x === "object" && x !== null); return n + ":" + typeof x; }
function count(a) { var n = 0; for (var i = 0; i < a.length; i++) { if (typeof a[i] !== "number") continue; n += a[i]; } return n; }
function main() {
  var vals = [1, NaN, -0, "s", "", true, false, undefined, null, {}, [], function () {}, class {}, Symbol(), 2n,
    new Proxy({}, {}), new Proxy(function () {}, {}), Object.create(null), [,][0]];
  for (var i = 0; i < vals.length; i++) out.push(kinds(vals[i]));
  out.push(unwrap([[[[1]]]]), unwrap([[["s"]]]), unwrap([[null]]), unwrap([undefined]), unwrap([[function () {}]]));
  out.push(count([1, "2", 3, null, 4, {}, 5n, 6]));
  var a = []; for (var i = 0; i < 1000; i++) a.push(i & 1 ? i : "s");
  var n = 0; a.forEach(function (v) { n += typeof v === "number" ? v : 1; }); out.push(n);
}`},
}

func TestJITOpsArith(t *testing.T) { jitOpsRun(t, "arith", jitOpsArithCases) }

// --- alloc ---------------------------------------------------------------------

var jitOpsAllocCases = []jitOpsCase{
	{name: "object-literals", ops: []bytecode.Op{bytecode.NewObject, bytecode.NewObjectLit, bytecode.DefineField}, src: `
function o0() { return {}; }
function o2(a, b) { return {a: a + 0, b: b + 0}; }
function o3(a) { return {a: a, b: a + 1, c: [a]}; }
function o8(a) { return {a: a, b: a, c: a, d: a, e: a, f: a, g: a, h: a + "h"}; }
function o12(a) { return {a: a, b: 1, c: 2, d: 3, e: 4, f: 5, g: 6, h: 7, i: 8, j: 9, k: 10, l: {z: a}}; }
function main() {
  var keep = [];
  for (var i = 0; i < 400; i++) {
    keep.push(o0(), o2(i, i + 1), o3("s" + i), o8(i), o12(i));
    if (i % 97 == 0) gc();
  }
  var s = 0;
  for (var i = 0; i < keep.length; i += 5) s += keep[i + 1].a + keep[i + 1].b + keep[i + 3].a + keep[i + 4].l.z;
  log(s, keep[7], keep[keep.length - 1], keep[keep.length - 3]);
  var e = o0(); e.x = 1; e.y = 2; log(e, o0());
  var p = o2(1, 2); p.c = 3; delete p.a; log(p, o2(3, 4));
  Object.defineProperty(Object.prototype, "a", {set: function () { log("literal must not call me"); }, configurable: true});
  log(o2(5, 6), o3(1)); delete Object.prototype.a;
}`, noShared: true},
	{name: "closures-classes", ops: []bytecode.Op{bytecode.Closure, bytecode.CreateClass, bytecode.DefineMethod, bytecode.DefineAccessor, bytecode.DefineClassMethod, bytecode.SetHome, bytecode.LoadHome}, src: `
function mk(i) {
  var k = "m" + i;
  class C { constructor(x) { this.x = x; } get g() { return this.x * 2; } set g(v) { this.x = v; } static s() { return i; } [k]() { return k; } }
  var o = { get gx() { return i; }, set gx(v) { this.vx = v; }, [k]: function () { return "lit" + k; }, meth() { return super.toString === Object.prototype.toString; } };
  return [new C(i), C, o];
}
function main() {
  for (var i = 0; i < 30; i++) {
    var r = mk(i), c = r[0], C = r[1], o = r[2];
    c.g = i + 1;
    out.push(c.g, C.s(), c["m" + i](), o.gx, o["m" + i](), o.meth(), C.name, typeof C);
    if (i % 10 == 0) gc();
  }
  out.push(t(function () { class D extends null {} return new D(); }), t(function () { class D extends 5 {} }));
}`},
	{name: "regexp-template-proto", ops: []bytecode.Op{bytecode.NewRegExp, bytecode.GetTemplate, bytecode.SetProto, bytecode.RegExpTest}, src: `
function re(s) { return /a(b+)c/g.exec(s); }
function rt(s) { return /^x\d+$/.test(s); }
function tag(strs) { return strs; }
function tpl(v) { return tag` + "`a${v}b${v}c`" + `; }
function pr(p) { return {__proto__: p, own: 1}; }
function main() {
  for (var i = 0; i < 3; i++) out.push(show(re("xabbbc")), rt("x12"), rt("y"), rt(5));
  var t1 = tpl(1), t2 = tpl(2); out.push(t1 === t2, show(Array.from(t1)), show(Array.from(t1.raw)), Object.isFrozen(t1));
  var protos = [{q: 1}, null, 5, "s", Array.prototype];
  for (var i = 0; i < protos.length; i++) { var o = pr(protos[i]); out.push(Object.getPrototypeOf(o) === protos[i], o.q, o.own); }
  RegExp.prototype.test = function () { return "patched"; };
  out.push(rt("x1"));
}`, noShared: true},
	{name: "copy-data-props", ops: []bytecode.Op{bytecode.CopyDataProps, bytecode.CopyDataPropsEx}, src: `
function spread(o) { return {a: 0, ...o, z: 9}; }
function rest(o) { var {a, b, ...r} = o; return [a, b, r]; }
function main() {
  var srcs = [{a: 1, b: 2, c: 3}, [7, 8], "str", null, undefined, 5, {get c() { return "getter"; }},
    Object.defineProperty({x: 1}, "h", {value: 2, enumerable: false}), new Proxy({p: 1}, {ownKeys: function () { return ["p", "q"]; }, getOwnPropertyDescriptor: function (t, k) { return {value: k, enumerable: true, configurable: true}; }}),
    (function () { var s = {}; s[Symbol.iterator] = 1; s.k = 2; return s; })()];
  for (var i = 0; i < srcs.length; i++) { var s = srcs[i]; out.push(t(function () { return spread(s); }), t(function () { return rest(s); })); }
}`},
}

func TestJITOpsAlloc(t *testing.T) { jitOpsRun(t, "alloc", jitOpsAllocCases) }

// --- iter and the rest ---------------------------------------------------------

var jitOpsIterCases = []jitOpsCase{
	{name: "for-of", ops: []bytecode.Op{bytecode.IterInit, bytecode.IterNext, bytecode.IterClose}, src: `
function sum(it) { var s = 0; for (var v of it) { if (v === "stop") break; s += v; } return s; }
function main() {
  var holes = [1, , 3]; var proto = [1, 2]; Object.setPrototypeOf(proto, Object.create(Array.prototype));
  var withIter = [1, 2]; withIter[Symbol.iterator] = function* () { yield 10; yield 20; };
  var mutated = [1, 2, 3];
  var gen = function* () { yield 1; yield "stop"; yield 3; };
  var srcs = [[1, 2, 3], holes, proto, withIter, "abc", new Set([4, 5]), new Map([[1, 2]]), new Int8Array([1, 2]), gen(), [1, "stop", 2], {}, 5, null];
  for (var i = 0; i < srcs.length; i++) { var s = srcs[i]; out.push(t(function () { return sum(s); })); }
  out.push(t(function () { var r = 0; for (var v of mutated) { if (r == 0) mutated.push(4); r += v; } return r; }));
  var closed = 0, it = {[Symbol.iterator]: function () { return {next: function () { return {value: "stop", done: false}; }, return: function () { closed++; return {}; }}; }};
  out.push(t(function () { return sum(it); }), closed);
  var a = []; for (var i = 0; i < 2000; i++) a.push(i);
  out.push(sum(a));
}`},
	{name: "destructure", ops: []bytecode.Op{bytecode.IterValue, bytecode.IterRest, bytecode.RequireObjectCoercible, bytecode.IterThrow}, src: `
function arr(x) { var [a, , b = "d", ...r] = x; return [a, b, r]; }
function obj(x) { var {} = x; return "ok"; }
function main() {
  var srcs = [[1, 2, 3, 4, 5], [1], [], "hello", new Set([1, 2, 3]), {}, null, 5, undefined];
  for (var i = 0; i < srcs.length; i++) { var s = srcs[i]; out.push(t(function () { return arr(s); }), t(function () { return obj(s); })); }
  var closed = 0;
  var thrower = {[Symbol.iterator]: function () { return {next: function () { return {value: 1, done: false}; }, return: function () { closed++; return {}; }}; }};
  out.push(t(function () { var [a = (function () { throw new Error("in default"); })()] = [undefined]; }));
  out.push(t(function () { for (var [x] of [thrower]) {} return closed; }));
}`},
	{name: "for-in", ops: []bytecode.Op{bytecode.ForInInit, bytecode.ForInNext}, src: `
function keys(o) { var r = []; for (var k in o) r.push(k); return r.join(); }
function main() {
  var del = {a: 1, b: 2, c: 3};
  var dict = {}; for (var i = 0; i < 80; i++) dict["k" + i] = i;
  var srcs = [{a: 1, b: 2}, Object.create({p: 1, q: 2}), [1, , 3], "str", new String("ab"), dict, null, undefined, 5,
    new Proxy({x: 1, y: 2}, {}), Object.defineProperty({v: 1}, "hid", {value: 1, enumerable: false}), new Int8Array(3)];
  for (var i = 0; i < srcs.length; i++) { var s = srcs[i]; out.push(t(function () { return keys(s); })); }
  out.push(t(function () { var r = []; for (var k in del) { r.push(k); delete del.b; } return r.join(); }));
}`},
	{name: "arguments", ops: []bytecode.Op{bytecode.ArgsLen, bytecode.ArgsGet, bytecode.ApplyArguments}, src: `
function n() { return arguments.length; }
function at(i) { return arguments[i]; }
function fwd() { return Math.max.apply(Math, arguments); }
function fwd2() { return at.apply(null, arguments); }
function sloppyMap(a) { a = 9; return arguments[0]; }
function main() {
  out.push(n(), n(1), n(1, 2, 3), at(0, "x"), at(1, "x"), at(2, "x"), at(-1), at("0"), at(0.5, 1), at(NaN), fwd(1, 5, 3), fwd(), fwd2(1, "a"), sloppyMap(1));
  for (var i = 0; i < 3; i++) out.push(at(i, "a", "b", "c"));
}`},
	{name: "strings-keys", ops: []bytecode.Op{bytecode.ToStr, bytecode.Concat, bytecode.ToPropertyKey}, src: `
function tpl(a, b) { return ` + "`<${a}|${b}>`" + `; }
function key(k) { return {[k]: String(k).length}; }
function cls(k) { class C { [k]() { return 1; } } return Object.getOwnPropertyNames(C.prototype).join(); }
function main() {
  var vals = [1, -0, "s", null, undefined, true, 2n, {toString: function () { return "ts"; }}, [1, 2], Symbol("x"), {valueOf: function () { return 1; }, toString: null}];
  for (var i = 0; i < vals.length; i++) { var v = vals[i]; out.push(t(function () { return tpl(v, v); }), t(function () { return Object.keys(key(v)).join(); }), t(function () { return cls(v); })); }
}`},
	{name: "class-ops", ops: []bytecode.Op{bytecode.LoadNewTarget, bytecode.GetProtoOf, bytecode.CheckSuper, bytecode.SuperCall, bytecode.DerivedResult, bytecode.CtorEntry, bytecode.SuperCallSpread}, src: `
class A { constructor(x) { this.x = x; this.nt = new.target === undefined ? "u" : new.target.name; } }
class B extends A { constructor(x) { super(x); } }
class C extends A { constructor(...a) { super(...a); } }
class D extends A { constructor(x) { if (x) super(x); } }
class E extends A { constructor() { super(1); return {e: 1}; } }
class F extends A { constructor() { super(1); return 5; } }
class G extends A { constructor() { super(1); super(2); } }
function plain() { return new.target === undefined; }
function main() {
  out.push(t(function () { return new B(1); }), t(function () { return new C(2, 3); }), t(function () { return new D(0); }), t(function () { return new D(4); }),
    t(function () { return new E(); }), t(function () { return new F(); }), t(function () { return new G(); }), t(function () { return A(1); }), plain(), t(function () { return new plain(); }));
}`},
	{name: "private", ops: []bytecode.Op{bytecode.NewPrivateName, bytecode.GetPrivate, bytecode.SetPrivate, bytecode.DefPrivate, bytecode.AddBrand, bytecode.InPrivate, bytecode.SetPrivateMethod}, src: `
class P {
  #x = 1; #y; static #s = 5;
  #m() { return this.#x * 10; }
  get #g() { return "g" + this.#x; } set #g(v) { this.#x = v; }
  constructor(y) { this.#y = y; }
  get() { return [this.#x, this.#y, this.#m(), this.#g]; }
  set(v) { this.#g = v; return this.#x; }
  static has(o) { return #x in o; }
  static peek(o) { return o.#x; }
  static poke(o) { o.#x = 1; }
  static callM(o) { return o.#m(); }
  static s() { return P.#s; }
}
function main() {
  var p = new P("y");
  for (var i = 0; i < 3; i++) out.push(show(p.get()), p.set(i + 2), P.has(p), P.has({}), P.s());
  out.push(t(function () { return P.peek({}); }), t(function () { return P.poke({}); }), t(function () { return P.callM({}); }), t(function () { return P.has(5); }));
  out.push(t(function () { return P.peek(new Proxy(p, {})); }));
}`},
	{name: "throws", ops: []bytecode.Op{bytecode.ThrowError, bytecode.ThrowConstAssign, bytecode.Throw}, src: `
function f1() { const c = 1; c = 2; }
function f2(x) { throw x; }
function f3() { f1() = 1; }
function main() {
  out.push(t(f1), t(function () { return f2(5); }), t(function () { return f2(new TypeError("te")); }), t(f3));
  out.push(t(function () { try { f2("a"); } catch (e) { return "caught " + e; } finally { out.push("fin"); } }));
}`},
	{name: "spread-calls", ops: []bytecode.Op{bytecode.CallSpread, bytecode.NewSpread}, src: `
function sum() { var s = 0; for (var i = 0; i < arguments.length; i++) s += arguments[i]; return s; }
function Pt(a, b) { this.a = a; this.b = b; }
function main() {
  var srcs = [[1, 2, 3], [], "12", new Set([4, 5]), null, 5];
  for (var i = 0; i < srcs.length; i++) { var s = srcs[i]; out.push(t(function () { return sum(...s); }), t(function () { return new Pt(...s); })); }
  var big = []; for (var i = 0; i < 5000; i++) big.push(1); out.push(sum(...big));
  out.push(t(function () { return (5)(...[1]); }), t(function () { return new (5)(...[1]); }));
}`},
	{name: "switch-case", ops: []bytecode.Op{bytecode.JmpCaseK}, src: `
function sw(x) { switch (x) { case "a": return 1; case "b": return 2; case "c" + "": return 3; case null: return 4; case undefined: return 5; default: return 0; } }
function main() {
  var vals = ["a", "b", "c", "ab".slice(1), "a".concat(""), null, undefined, "d", 1, {}, ["a"]];
  for (var r = 0; r < 2; r++) for (var i = 0; i < vals.length; i++) out.push(sw(vals[i]));
}`},
	{name: "globals-script", ops: []bytecode.Op{bytecode.ResolveGlobal, bytecode.SetGlobalRef, bytecode.DelGlobal, bytecode.ToObject}, src: `
function res(v) { "use strict"; undeclared = v(); }
function res2(v) { "use strict"; gvar = v(); return gvar; }
var gvar = 0;
function delg() { return delete gdel; }
class WithFields { a = this; }
function main() {
  out.push(t(function () { return res(function () { return 1; }); }), t(function () { return res2(function () { return 2; }); }));
  out.push(t(function () { return res(function () { globalThis.undeclared = "made"; return 7; }); }), globalThis.undeclared);
  delete globalThis.undeclared;
  globalThis.undeclared = 0; out.push(t(function () { return res(function () { return 3; }); }), globalThis.undeclared);
  globalThis.gdel = 1; out.push(delg(), typeof gdel, delg());
  out.push(new WithFields().a instanceof WithFields);
}`},
	{name: "global-lexical", ops: []bytecode.Op{bytecode.GetGlobal, bytecode.GetGlobalOrUndef}, src: `
let LX = 1; const LC = 2; class LK { constructor(v) { this.v = v; } }
function rd() { return LX + LC; }
function mk(i) { return new LK(i).v; }
function tdz() { return LT; }
function tdzOr() { return typeof LT; }
function undeclared() { return typeof notDeclaredAnywhere; }
var early = [t(tdz), t(tdz), t(tdzOr), t(tdzOr), rd(), rd()];
let LT = 5;
function main() {
  out.push(early.join(" "));
  for (var i = 0; i < 3; i++) out.push(rd(), mk(i), tdz(), tdzOr(), undeclared());
  LX = 10; out.push(rd());
  globalThis.notDeclaredAnywhere = 1; out.push(undeclared());
}`},
	{name: "global-var-annexb", ops: []bytecode.Op{bytecode.SetGlobalVar}, src: `
{ function annexB() { return "b"; } }
function main() { out.push(typeof annexB, annexB()); }`},
	{name: "delete-elem", ops: []bytecode.Op{bytecode.DelElem, bytecode.DelElemSloppy}, src: `
function del(o, k) { "use strict"; return delete o[k]; }
function delS(o, k) { return delete o[k]; }
function main() {
  var objs = [function () { return [1, 2, 3]; }, function () { return Object.freeze([1, 2]); }, function () { return {a: 1}; }, function () { return "str"; }, function () { return new Int8Array(2); }];
  var ks = [0, 1, "a", "length", 5];
  for (var i = 0; i < objs.length; i++) for (var j = 0; j < ks.length; j++) {
    var k = ks[j], o1 = objs[i](), o2 = objs[i]();
    out.push(t(function () { return del(o1, k); }), t(function () { return delS(o2, k); }));
  }
  out.push(t(function () { return del(null, 0); }));
}`},
}

func TestJITOpsIter(t *testing.T) { jitOpsRun(t, "iter", jitOpsIterCases) }

// TestJITOpsModule covers the module ops: GetImport, GetImportW and
// ImportMeta. Its trace goes through the same golden file.
func TestJITOpsModule(t *testing.T) {
	srcs := map[string]string{
		"dep":  `export let live = 1; export function bump() { live++; } export const k = "k"; export let tdz = (() => { try { return early(); } catch (e) { return e.name; } })(); import { late as early } from "dep2";`,
		"dep2": `export function late() { return lazy; } export let lazy = "set";`,
		"main": `import { live, bump, k, tdz } from "dep"; import * as ns from "dep2";
function read() { return [live, k, tdz, ns.lazy, typeof import.meta]; }
let r = []; for (let i = 0; i < 3; i++) { r.push(read().join()); bump(); }
export const out = r.join(" ");`,
	}
	golden := jitOpsReadGolden(t)
	_, g, err := evalGraph(t, srcs, "main")
	require.NoError(t, err)
	r := NewRealm()
	_, p, err := r.EvaluateGraph(g)
	if err == nil && p != nil {
		err = r.ModuleEvaluationError(p, nil)
	}
	require.NoError(t, err)
	b, ok := g.Binding("out")
	require.True(t, ok)
	v, ok := r.GraphBinding(g, b)
	require.True(t, ok)
	got := v.String()
	if *jitOpsUpdate {
		jitOpsWriteGolden(t, "module", map[string]string{"module/imports": got})
		return
	}
	want, ok := jitOpsWant(golden, "module/imports")
	require.True(t, ok)
	require.Equal(t, want, got)
}
