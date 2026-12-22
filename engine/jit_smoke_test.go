//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/compiler"
	"github.com/MoeForge/moejs/internal/jit/execmem"
	"github.com/MoeForge/moejs/syntax"
)

// jitRunSource compiles src as a script and runs it in r.
func jitRunSource(t *testing.T, r *Realm, src string) (Value, error) {
	t.Helper()
	s, err := syntax.ParseScript("jit.js", src, syntax.Options{})
	if err != nil {
		t.Fatal(err)
	}
	code, err := compiler.CompileScript(s)
	if err != nil {
		t.Fatal(err)
	}
	return r.RunScript(code)
}

// TestJITSmoke runs small programs through the JIT and the interpreter's
// results: loops, calls between compiled functions, closures, exceptions
// thrown and caught across native frames, fuel exits, and a collection
// while compiled frames wait in Go. It only checks anything with the JIT
// on (a tagged build's default); with MOEJS_JIT=0 it runs them interpreted.
func TestJITSmoke(t *testing.T) {
	cases := []struct{ name, src, want string }{
		{"loop", `function f(n){var s=0;for(var i=0;i<n;i++){s+=i}return s} f(100000)`, "4999950000"},
		{"calls", `function g(x){return x*2} function f(n){var s=0;for(var i=0;i<n;i++){s+=g(i)}return s} f(1000)`, "999000"},
		{"fib", `function fib(n){return n<2?n:fib(n-1)+fib(n-2)} fib(20)`, "6765"},
		{"closure", `function mk(){var c=0;return function(){c++;return c}} var f=mk(); for(var i=0;i<10;i++)f(); f()`, "11"},
		{"throw", `function t(x){if(x>5)throw new Error("big "+x);return x} function f(){var s=0;for(var i=0;i<10;i++){try{s+=t(i)}catch(e){s+=100}}return s} f()`, "415"},
		{"props", `function P(x,y){this.x=x;this.y=y} function f(){var s=0;for(var i=0;i<1000;i++){var p=new P(i,2);s+=p.x*p.y}return s} f()`, "999000"},
		{"elems", `function f(){var a=[];for(var i=0;i<100;i++)a.push(i*i);var s=0;for(var j=0;j<a.length;j++)s+=a[j];return s} f()`, "328350"},
		{"strings", `function f(){var s="";for(var i=0;i<10;i++)s+=i;return s} f()`, `0123456789`},
		{"switch", `function f(x){switch(x){case "a":return 1;case "b":return 2;default:return 3}} f("a")+f("b")+f("c")`, "6"},
		{"sloppythis", `function f(){return typeof this} f()`, "object"},
		{"forin", `function f(o){var s="";for(var k in o)s+=k;return s} f({a:1,b:2,c:3})`, "abc"},
		{"gc", `function f(){var a=[];for(var i=0;i<20000;i++)a.push({i:i,s:"x"+i});var s=0;for(var j=0;j<a.length;j++)s+=a[j].i;return s} f()`, "199990000"},
		{"stack", `function a(){return new Error("e").stack.split("\n").length} function b(){return a()} b()`, "4"},
		{"recurse", `function d(n){return n==0?0:1+d(n-1)} d(3000)`, "3000"},
		{"deep", `function d(n){return d(n+1)} try{d(0)}catch(e){e instanceof RangeError}`, "true"},
		// Native calls (jit_calls.go): throws through native frames to a
		// caller's handler, finally, a stack trace through native frames,
		// missing arguments, construct, arrow this, captured bindings at a
		// native entry, mutual recursion past the frame array.
		{"throwdeep", `function a(n){if(n==0)throw new Error("x");return a(n-1)+1} function f(){var s=0;for(var i=0;i<50;i++){try{s+=a(i%7)}catch(e){s+=1000}}return s} f()`, "50000"},
		{"catchmid", `function a(n){if(n==0)throw 7;return a(n-1)} function b(n){try{return a(n)}catch(e){return e+n}} function f(){var s=0;for(var i=0;i<30;i++)s+=b(i%5);return s} f()`, "270"},
		{"finally", `var log=""; function a(){throw 1} function b(){try{a()}finally{log+="f"}} function f(){for(var i=0;i<3;i++){try{b()}catch(e){log+=e}}return log} f()`, "f1f1f1"},
		{"stacknative", `function a(){return new Error("e").stack.split("\n").length} function b(){return a()} function c(){return b()} function f(){var s=0;for(var i=0;i<3;i++)s+=c();return s} f()`, "18"},
		{"missingargs", `function g(a,b,c){return String(a)+String(b)+String(c)} function f(){var s="";for(var i=0;i<2;i++)s+=g(1)+g(1,2)+g(1,2,3,4);return s} f()`, "1undefinedundefined12undefined1231undefinedundefined12undefined123"},
		{"ctor", `function P(x){this.x=x} P.prototype.get=function(){return this.x}; function f(){var s=0;for(var i=0;i<100;i++){var p=new P(i);s+=p.get()}return s} f()`, "4950"},
		{"ctorret", `function P(x){this.x=x;return {y:x}} function f(){var s=0;for(var i=0;i<10;i++)s+=new P(i).y;return s} f()`, "45"},
		{"arrowthis", `function O(){this.v=3;this.g=()=>this.v} function f(){var o=new O();var s=0;for(var i=0;i<10;i++)s+=o.g();return s} f()`, "30"},
		{"restargs", `var k; function g(a,...r){k=arguments;return k[1]+","+r.length+","+k.length+","+k[2]} function f(){var s="";for(var i=0;i<3;i++)s=g(1,2,3)+"|"+g(4);return s} f()`, "2,2,3,3|undefined,0,1,undefined"},
		// ForwardArguments frames (jcKeepArguments, jitApplyArguments,
		// jitArgsGet, jcCallAbove): Class.create's constructors, an
		// arguments list, apply of a builtin, absent indices, a stack
		// trace through apply, the depth limit through apply, more than
		// 255 arguments (interpreted), a rest parameter and captured
		// bindings (the env exit's copy), an arguments object made by a
		// key, -0, a throw through apply, calls without the overlap mark,
		// another apply, recursion through constructors.
		{"fwdctor", `var Class={create:function(){return function(){this.initialize.apply(this,arguments)}}}; var V=Class.create(); V.prototype={initialize:function(x,y,z){this.x=x;this.y=y;this.z=z}}; function f(){var s=0;for(var i=0;i<100;i++){var v=new V(i,1,2);s+=v.x+v.z}return s} f()`, "5150"},
		{"fwdlist", `function P(a,d){this.a=a;this.d=d} function list(){var r=null;var a=arguments;for(var i=a.length-1;i>=0;i--)r=new P(a[i],r);return r} function f(){var s=0;for(var i=0;i<50;i++){var l=list(i,2,3);while(l){s+=l.a;l=l.d}}return s} f()`, "1475"},
		{"fwdbuiltin", `function mx(){return Math.max.apply(Math,arguments)} function f(){var s=0;for(var i=0;i<20;i++)s+=mx(i,3,7);return s} f()`, "218"},
		{"fwdabsent", `function g(){return (arguments[5]===undefined)+arguments.length} function f(){var s=0;for(var i=0;i<10;i++)s+=g(1,2);return s} f()`, "30"},
		{"fwdstack", `function I(){this.n=new Error("x").stack.split("\n").slice(1,3).join("/")} var C=function(){I.apply(this,arguments)}; function f(){var s="";for(var i=0;i<3;i++)s=new C(1).n;return s} f()`, "    at C.I (jit.js:1:21)/    at new C (jit.js:1:95)"},
		{"fwddepth", `var m=0; function rec(n){m=n;return 1+fw(n+1)} function fw(){return rec.apply(null,arguments)} function f(){m=0;try{rec(0)}catch(e){return m+":"+(e instanceof RangeError)}return "no"} f()`, "1364:true"},
		{"fwdmany", `function cnt(){return arguments.length+(arguments[299]|0)} function f(){var big=[];for(var i=0;i<300;i++)big.push(i);var s=0;for(var j=0;j<3;j++)s+=cnt(...big)+cnt(1,2);return s} f()`, "1803"},
		{"fwdrest", `function g(a,...r){return arguments.length*10+r.length} function f(){var s=0;for(var i=0;i<5;i++)s+=g(1,2,3);return s} f()`, "160"},
		{"fwdcapture", `function g(a){var h=function(){return a};return h()+arguments.length} function f(){var s=0;for(var i=0;i<5;i++)s+=g(i,0);return s} f()`, "20"},
		{"fwdobject", `function g(){var k=arguments["len"+"gth"];return k+String(Array.prototype.slice.call(arguments))} function f(){var s="";for(var i=0;i<3;i++)s=g(1,2,i);return s} f()`, "31,2,2"},
		{"fwdnegzero", `function g(){var x=arguments[-0];return x+Math.min.apply(null,arguments)} function f(){var s=0;for(var i=0;i<5;i++)s+=g(i+4,i+1);return s} f()`, "45"},
		{"fwdthrow", `function th(x){if(x>2)throw new Error("t"+x);return x} function fw(){return th.apply(null,arguments)} function f(){var s=0;for(var i=0;i<6;i++){try{s+=fw(i)}catch(e){s+=100}}return s} f()`, "303"},
		{"fwdcalls", `function add3(a,b,c){return a+b+c} function fw(){var s=0;for(var i=0;i<arguments.length;i++)s+=add3(arguments[i],i,1);return s} function f(){var s=0;for(var i=0;i<10;i++)s+=fw(1,2,3,4,5,6,7,8,9,10,11,12);return s} f()`, "1560"},
		{"fwdother", `var o={apply:function(t,a){return a.length*7}}; function fw(){return o.apply(this,arguments)} function f(){var s=0;for(var i=0;i<5;i++)s+=fw(1,2,3);return s} f()`, "105"},
		{"fwdrecurse", `var Class={create:function(){return function(){this.initialize.apply(this,arguments)}}}; var D=Class.create(); D.prototype={initialize:function(n){this.c=n>0?new D(n-1).c+1:0}}; new D(500).c`, "500"},
		{"capture", `function mk(x){return function(){return x++}} function f(){var s=0;for(var i=0;i<10;i++){var c=mk(i);s+=c()+c()}return s} f()`, "100"},
		{"mutual", `function ev(n){return n==0?true:od(n-1)} function od(n){return n==0?false:ev(n-1)} ev(2000)+","+od(777)`, "true,true"},
		{"method", `var o={n:0,inc:function(k){this.n+=k;return this}}; function f(){for(var i=0;i<100;i++)o.inc(i).inc(1);return o.n} f()`, "5050"},
		// The object of a native New from the pool (jcNewThis) and its
		// declines: methods and instanceof through the prototype, a
		// constructor probing then given room, objects that grow past it,
		// F.prototype replaced (an object, Object.prototype, a primitive),
		// no property and more than four, and a builtin's call from a frame
		// whose native caller is dirty, with a stack trace through it.
		{"newproto", `function P(x){this.x=x;this.y=x+1} P.prototype.s=function(){return this.x+this.y}; function f(){var s=0;for(var i=0;i<200;i++){var p=new P(i);if(i%50==0)p.z=i;s+=p.s()+(p instanceof P)+(Object.getPrototypeOf(p)===P.prototype)}return s} f()`, "40400"},
		{"newreplace", `function P(x){this.x=x} function f(){var s="";for(var i=0;i<60;i++){if(i==20)P.prototype={t:"a"};if(i==40)P.prototype=Object.prototype;if(i==50)P.prototype=7;var p=new P(i);s+=(p.t||"-")+(Object.getPrototypeOf(p)===Object.prototype?"o":"")}return s} f()`, "--------------------aaaaaaaaaaaaaaaaaaaa-o-o-o-o-o-o-o-o-o-o-o-o-o-o-o-o-o-o-o-o"},
		{"newroom", `function E(){} function S(a,b,c,d,e,g){this.a=a;this.b=b;this.c=c;this.d=d;this.e=e;this.g=g} function f(){var s=0;for(var i=0;i<100;i++){var e=new E();e.k=i;var t=new S(i,1,2,3,4,5);s+=e.k+t.a+t.g}return s} f()`, "10400"},
		{"natdirty", `function cb(v){return new Error("e").stack.split("\n").slice(1).map(function(l){return l.trim().split(" ")[1]}).join("/")} function g(a){return a.map(cb)[0]+a.indexOf(2)} function f(){var s="";for(var i=0;i<30;i++)s+=g([i,2]).length;return s+g([1,2])} f()`, strings.Repeat("30", 30) + "cb/Array.map/g/f/jit.js:1:2531"},
		// Base class constructors (jcCtorEntry): a native New, a field
		// initializer, new.target read in the body, a [[Call]] that
		// throws (natively and from Go), Reflect.construct with another
		// new.target, a derived class whose super() constructs the base
		// with the subclass as new.target, an object returned, a
		// recursion past the frame array (refused entries: jitNewRest).
		{"classnew", `class K{#p=-1; constructor(x,y){this.a=x;this.b=y;this.t=new.target===K} get p(){return this.#p}} function f(){var s=0;for(var i=0;i<100;i++){var k=new K(i,2);s+=k.a+k.b+k.p+k.t}return s} f()`, "5150"},
		{"classcall", `class K{constructor(x){this.x=x}} function c(){return K(1)} function f(){var s="";for(var i=0;i<3;i++){try{c()}catch(e){s+=e instanceof TypeError}}try{K.call({},1)}catch(e){s+="|"+e.message}return s} f()`, "truetruetrue|Class constructor K cannot be invoked without 'new'"},
		{"classreflect", `class K{constructor(){this.n=new.target.name}} function G(){} function f(){var s="";for(var i=0;i<3;i++){var o=Reflect.construct(K,[],G);s+=o.n+(Object.getPrototypeOf(o)===G.prototype)}return s+new K().n} f()`, "GtrueGtrueGtrueK"},
		{"classderived", `class B{constructor(x){this.x=x;this.nt=new.target.name}} class D extends B{constructor(x){super(x*2);this.y=x}} function f(){var s="";for(var i=0;i<20;i++){var d=new D(i);s=d.x+d.y+d.nt+(d instanceof D)}return s} f()`, "57Dtrue"},
		{"classdeep", `class N{constructor(n){this.n=n>0?new N(n-1):null;this.t=new.target===N}} function f(){var c=0;for(var i=0;i<3;i++){for(var l=new N(400);l;l=l.n)c+=l.t}return c} f()`, "1203"},
		{"classret", `class K{constructor(x){if(x>1)return {r:x};this.x=x}} function f(){var s="";for(var i=0;i<4;i++){var o=new K(i);s+=(o.r||o.x)+":"+(o instanceof K)+","}return s} f()`, "0:true,1:true,2:false,3:false,"},
		{"interleave", `function g(x){return [1,2,3].map(function(y){return y*x}).reduce(function(a,b){return a+b})} function f(){var s=0;for(var i=0;i<10;i++)s+=g(i);return s} f()`, "270"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := NewRealm()
			v, err := jitRunSource(t, r, c.src)
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if got := v.String(); got != c.want {
				t.Fatalf("%s: got %s, want %s", c.name, got, c.want)
			}
		})
	}
	jitPrintStats()
}

// TestJITInterruptThroughApply interrupts a loop in a function that native
// frames called through ApplyArguments (two depth counts each: apply's and
// the target's, jitCallDepth) and a forwarding constructor: the interrupt
// leaves no call depth behind.
func TestJITInterruptThroughApply(t *testing.T) {
	r := NewRealm()
	// Warmed up first, so that the interrupt finds one session of native
	// frames: d, d, d, C (New), fw and spin (ApplyArguments).
	if _, err := jitRunSource(t, r, `var stop=true;
		function spin(){var i=0;for(;;){i++;if(stop)return i}}
		function fw(){return spin.apply(null,arguments)}
		var C=function(){fw.apply(this,arguments)};
		function d(n){return n==0?new C(1,2):d(n-1)}
		for(var k=0;k<3;k++)d(2);
		stop=false`); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(20 * time.Millisecond)
		r.Interrupt("stop")
	}()
	_, err := jitRunSource(t, r, `d(2)`)
	<-done
	if _, ok := err.(*InterruptedError); !ok {
		t.Fatalf("got %v, want an interrupt", err)
	}
	r.ClearInterrupt()
	if r.callDepth != 0 {
		t.Fatalf("call depth %d after the interrupt, want 0", r.callDepth)
	}
	// The depth limit is where a fresh realm's is.
	const deep = `var m=0; function rec(n){m=n;return 1+fw2(n+1)} function fw2(){return rec.apply(null,arguments)} try{rec(0)}catch(e){} m`
	v, err := jitRunSource(t, r, deep)
	w, err2 := jitRunSource(t, NewRealm(), deep)
	if err != nil || err2 != nil || v.String() != w.String() {
		t.Fatalf("depth after the interrupt: %v %v, a fresh realm's %v %v", v, err, w, err2)
	}
}

// TestJITFuelSafepoint checks that a native loop that takes only
// fuel exits must let a stop-the-world in at its fuel exits
// (jitSafepoint). With GOMAXPROCS=2 a goroutine collects every 10 ms
// while the loop runs for a second, first in the interpreter, then
// compiled. What a missing safe point delays is the stop itself, so the test reads the
// runtime's stopping latencies of those collections
// (/sched/pauses/stopping/gc:seconds), not their durations, which a
// loaded host or qemu stretches by their mark work (600 ms collections
// under qemu with the safe point working). The compiled loop's longest
// stop must stay within 100 ms plus four times the interpreter's, at most
// 200 ms in all. Under GODEBUG=gccheckmark=1 the interpreter's own loop
// gets one collection in minutes, so there the bound is 200 ms without
// the interpreter's run. Without the safe point a stop waited for most of
// the loop (about a second), or for ever under gccheckmark (the interrupt
// that ends the loop is a goroutine the pending stop keeps from running).
// The second loop calls a compiled function natively: its fuel runs out
// at the callee's entry as often as at the back edge.
func TestJITFuelSafepoint(t *testing.T) {
	if !execmem.Available() {
		t.Skip("no executable memory")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2))
	saved := jitCfg
	defer func() { jitCfg = saved }()
	for _, c := range []struct{ name, src string }{
		{"loop", `function f(){var s=0;for(;;){s=(s+1)|0}} f()`},
		{"calls", `function g(x){return (x+1)|0} function f(){var s=0;for(;;){s=g(s)}} f()`},
	} {
		t.Run(c.name, func(t *testing.T) {
			const base, most = 100 * time.Millisecond, 100 * time.Millisecond
			extra := most
			if !strings.Contains(os.Getenv("GODEBUG"), "gccheckmark=1") {
				jitCfg.on = false
				n0, l0, s0 := jitFuelSafepoint(t, c.src)
				t.Logf("interpreter %d collections, the longest %v, the longest stop %v", n0, l0, s0)
				extra = min(4*s0, most)
			}
			jitCfg.on, jitCfg.threshold = true, 0
			n1, l1, s1 := jitFuelSafepoint(t, c.src)
			t.Logf("JIT %d collections, the longest %v, the longest stop %v", n1, l1, s1)
			if bound := base + extra; s1 > bound {
				t.Fatalf("a collection's stop waited %v for the native loop (bound %v): its fuel exits are no safe point", s1, bound)
			}
		})
	}
}

// jitFuelSafepoint runs src, a loop that never ends, for a second beside
// a goroutine that collects every 10 ms (TestJITFuelSafepoint), and
// returns how many collections ran, the longest, and the longest time a
// collection took to stop the world (jitGCStops: the upper bound of the
// histogram bucket it fell in).
func jitFuelSafepoint(t *testing.T, src string) (int, time.Duration, time.Duration) {
	r := NewRealm()
	stop := make(chan struct{})
	var longest time.Duration
	var collections int
	gcDone := make(chan struct{})
	before := jitGCStops()
	go func() {
		defer close(gcDone)
		for {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
			t0 := time.Now()
			runtime.GC()
			longest = max(longest, time.Since(t0))
			collections++
		}
	}()
	go func() {
		time.Sleep(time.Second)
		r.Interrupt("stop")
	}()
	_, err := jitRunSource(t, r, src)
	close(stop)
	<-gcDone
	if _, ok := err.(*InterruptedError); !ok {
		t.Fatalf("got %v, want an interrupt", err)
	}
	after := jitGCStops()
	var stopped time.Duration
	for i := len(after.Counts) - 1; i >= 0; i-- {
		if after.Counts[i] > before.Counts[i] {
			sec := after.Buckets[i+1]
			if math.IsInf(sec, 1) {
				sec = after.Buckets[i]
			}
			stopped = time.Duration(sec * float64(time.Second))
			break
		}
	}
	return collections, longest, stopped
}

// jitGCStops reads the runtime's histogram of the time collections took
// to stop the world.
func jitGCStops() *metrics.Float64Histogram {
	s := []metrics.Sample{{Name: "/sched/pauses/stopping/gc:seconds"}}
	metrics.Read(s)
	if s[0].Value.Kind() != metrics.KindFloat64Histogram {
		panic("no /sched/pauses/stopping/gc:seconds")
	}
	return s[0].Value.Float64Histogram()
}

// TestJITIdleSessions checks noteRun's rule on small code with a loop:
// Go's calls of a function that calls nothing and whose sessions run the
// loop's body at most jitIdleIters times (eight for a light body, twice
// for a heavier one) run it in run once jitIdleRuns of them came in a row, a
// session costing more than the native code saves; one whose sessions
// iterate more keeps its sessions, and so does one that calls (h: run
// would keep its callees in run, jitIdleFuel).
func TestJITIdleSessions(t *testing.T) {
	if !execmem.Available() {
		t.Skip("no executable memory")
	}
	saved, fast := jitCfg, jitOptFast
	defer func() { jitCfg, jitOptFast = saved, fast }()
	const heavy = "{s+=o.x*i+o.y;o.x=s&7}" // 3x the light body's instructions (js/sa/h<a>.js)
	// The rule holds with the D tier on too (jitCode.noteRun: its sessions
	// start on the fuel the template's last one left), on its own fuel:
	// the test mode's 64 (jitOptFast) runs out every few sessions, at the
	// entry or at a back edge depending on its phase, and a back edge's
	// fuel exit makes the loop a region at once, which keeps its sessions
	// (jitOptKeepSession).
	for _, d := range []bool{false, true} {
		if d && !(saved.opt && jitOptArch) {
			continue
		}
		jitOptFast = fast && !d
		for _, c := range []struct {
			body string
			a    int
			idle bool
		}{
			// The light body: a session breaks even at nine iterations.
			{"s+=i", 0, true}, {"s+=i", 1, true}, {"s+=i", 2, true}, {"s+=i", 8, true}, {"s+=i", 9, false},
			// The heavier one at three.
			{heavy, 0, true}, {heavy, 2, true}, {heavy, 3, false}, {heavy, 4, false},
			{"s+=h(i)", 0, false},
		} {
			src := fmt.Sprintf(`function h(x){return x}
function g(a,o){var s=0;for(var i=0;i<a;i++)%s;return s}
var r=0, o={x:1,y:2}; for (var k=0;k<200;k++) r+=g(%d,o); r`, c.body, c.a)
			jitCfg = saved
			jitCfg.on = false
			w, err := jitRunSource(t, NewRealm(), src)
			if err != nil {
				t.Fatal(err)
			}
			jitCfg.on, jitCfg.threshold, jitCfg.opt = true, 64, d
			r := NewRealm()
			v, err := jitRunSource(t, r, src)
			if err != nil {
				t.Fatal(err)
			}
			if v.String() != w.String() {
				t.Fatalf("D %v, %s, g(%d): got %v, want %v", d, c.body, c.a, v, w)
			}
			g, err := r.Global.GetProp(r, InternKey("g"))
			if err != nil {
				t.Fatal(err)
			}
			fd := g.AsObject().funcData()
			f := jitFuncOf(fd.meta)
			if f == nil || f.code.Load() == nil {
				t.Fatalf("D %v, %s, g(%d): not compiled", d, c.body, c.a)
			}
			if got := f.code.Load().inRun.Load(); got != c.idle {
				t.Errorf("D %v, %s, g(%d): inRun %v, want %v", d, c.body, c.a, got, c.idle)
			}
			if got := fd.kind == FuncBytecode; got != c.idle {
				t.Errorf("D %v, %s, g(%d): closure kind %v, want the plain kind %v", d, c.body, c.a, fd.kind, c.idle)
			}
		}
	}
}

// TestJITLoopLimit checks the size and density cutoffs and the extent
// of each loop, including its first instruction.
func TestJITLoopLimit(t *testing.T) {
	jitFreeze()
	saved := jitCfg
	defer func() { jitCfg = saved }()
	jitCfg.threshold = jitDefaultThreshold
	const early = jitDefaultThreshold >> 6
	check := func(code *bytecode.Function, want uint32) {
		t.Helper()
		if got := jitLimit(code); got != want {
			t.Fatalf("%d words: limit %d, want %d", len(code.Code), got, want)
		}
	}
	for _, tc := range []struct {
		words, steps int
		want         uint32
	}{
		{jitShortWords - 1, 8, early},
		{jitShortWords, 8, early},
		{jitShortWords + 1, 8, jitDefaultThreshold},
		{4 * jitTinyWords, 3, early},
		{4 * jitTinyWords, 4, jitDefaultThreshold},
		{4 * jitTinyWords, 5, jitDefaultThreshold},
	} {
		code := &bytecode.Function{Code: make([]uint32, tc.words)}
		for i := range code.Code {
			code.Code[i] = uint32(bytecode.LoadUndef)
		}
		for i := range tc.steps {
			code.Code[i] = uint32(bytecode.PushEnv)
		}
		check(code, jitDefaultThreshold)
		code.Code[tc.words-1] = bytecode.EncodeAsBx(bytecode.Jmp, 0, -int16(tc.words))
		check(code, tc.want)
	}

	// A cold prefix followed by a loop over native arithmetic.
	code := &bytecode.Function{Code: make([]uint32, 4*jitTinyWords)}
	w := code.Code
	for i := range w {
		w[i] = uint32(bytecode.Add)
	}
	for i := range 8 {
		w[i] = uint32(bytecode.PushEnv)
	}
	w[8], w[9] = uint32(bytecode.GetProp), bytecode.EncodeAsBx(bytecode.Jmp, 0, -2)
	check(code, jitDefaultThreshold) // data, not a jump
	w[9] = 255
	w[20] = bytecode.EncodeAsBx(bytecode.Jmp, 0, -11)
	check(code, early) // data, not an unknown opcode
	w[10] = uint32(bytecode.IterNext)
	check(code, jitDefaultThreshold)
	w[30] = bytecode.EncodeAsBx(bytecode.Jmp, 0, -10)
	check(code, early) // the second loop suffices
	w[31] = 255
	check(code, jitDefaultThreshold)
}

func TestJITLoopLimitMax(t *testing.T) {
	r := NewRealm()
	saved := jitCfg
	defer func() { jitCfg = saved }()
	jitCfg.on, jitCfg.threshold = true, math.MaxUint32
	v, err := jitRunSource(t, r, "(function f(x){return x+1})")
	if err != nil {
		t.Fatal(err)
	}
	fd := v.AsObject().funcData()
	f := jitFuncOf(fd.meta)
	for i := range 2 {
		if r.jitCodeFor(fd) != nil || f.limit.Load() != math.MaxUint32 || f.hot.Load() != uint32(i+1) {
			t.Fatalf("call %d: limit %d, hot %d", i+1, f.limit.Load(), f.hot.Load())
		}
	}
	if !execmem.Available() {
		return
	}
	// Stop one call short, then race through the saturated limit.
	// jitCodeFor only reads the closure and shares the template's atomics.
	f.hot.Store(math.MaxUint32 - 2)
	before := jitStats.compiled.Load()
	if r.jitCodeFor(fd) != nil || f.hot.Load() != math.MaxUint32-1 {
		t.Fatal("compiled before the saturated limit")
	}
	var results [8]*jitCode
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range results {
		wg.Go(func() {
			<-start
			results[i] = r.jitCodeFor(fd)
		})
	}
	close(start)
	wg.Wait()
	c := f.code.Load()
	if c == nil || jitStats.compiled.Load() != before+1 || f.limit.Load() != math.MaxUint32 {
		t.Fatalf("code %p, compilations %d, limit %d", c, jitStats.compiled.Load()-before, f.limit.Load())
	}
	// Calls that wrapped while compilation was pending may return nil.
	if !slices.Contains(results[:], c) || r.jitCodeFor(fd) != c {
		t.Fatal("missing compiled code at the saturated limit")
	}
}

// TestJITFrequentSteps exercises noteRun with full steps on every trip
// (copying a captured binding, catching a throw) and with just the setup
// and end of a fast array iteration. Only Go's calls change course.
func TestJITFrequentSteps(t *testing.T) {
	if !execmem.Available() {
		t.Skip("no executable memory")
	}
	jitFreeze()
	saved, fast := jitCfg, jitOptFast
	defer func() { jitCfg, jitOptFast = saved, fast }()
	jitOptFast = false // measure with the normal fuel even under jit_test.sh
	const src = `function capture() {
		let n = 0;
		for (let i = 0; i < 12; i++) { const f = () => i; n += f(); }
		return n;
	}
	function caught() {
		let n = 0;
		for (let i = 0; i < 12; i++) { try { throw i; } catch (e) { n += e; } }
		return n;
	}
	function sum(a) { let n = 0; for (const x of a) n += x; return n; }
	var a = [0,1,2,3,4,5,6,7,8,9,10,11], total = 0;
	for (var k = 0; k < 100; k++) total += capture() + caught() + sum(a);
	total`
	for _, d := range []bool{false, true} {
		if d && !(saved.opt && jitOptArch) {
			continue
		}
		for _, threshold := range []uint32{64, 0} {
			jitCfg.on, jitCfg.opt, jitCfg.threshold = true, d, threshold
			r := NewRealm()
			v, err := jitRunSource(t, r, src)
			if err != nil || v.String() != "19800" {
				t.Fatalf("D %v, threshold %d: got %v, %v", d, threshold, v, err)
			}
			for _, name := range []string{"capture", "caught", "sum"} {
				g, err := r.Global.GetProp(r, InternKey(name))
				if err != nil {
					t.Fatal(err)
				}
				fd := g.AsObject().funcData()
				c := jitFuncOf(fd.meta).code.Load()
				if c == nil || atomic.LoadUint64(&jitSlotOf(fd.meta).bits) == 0 {
					t.Fatalf("%s: missing native call entry", name)
				}
				want := name != "sum" && threshold != 0
				if c.inRun.Load() != want || (fd.kind == FuncBytecode) != want {
					t.Errorf("D %v, threshold %d, %s: inRun %v, plain kind %v, want %v",
						d, threshold, name, c.inRun.Load(), fd.kind == FuncBytecode, want)
				}
			}
		}
	}
}

// Interrupted streaks of full steps must not move a function to run.
func TestJITStepStreak(t *testing.T) {
	var c jitCode
	s := jitSess{fuel0: 100, steps: 8}
	for range jitIdleRuns - 1 {
		c.noteRun(&s, 76) // exactly three ticks per step
	}
	if got := c.idle.Load(); got != jitIdleRuns-1 {
		t.Fatalf("at boundary: streak %d", got)
	}
	c.noteRun(&s, 75) // one tick too many
	if got := c.idle.Load(); got != 0 {
		t.Fatalf("over boundary: streak %d", got)
	}
	before := jitStats.stepDemoted.Load()
	for range jitIdleRuns {
		c.noteRun(&s, 76)
	}
	if !c.inRun.Load() || jitStats.stepDemoted.Load() != before+1 {
		t.Fatal("expected one demotion")
	}
	// A concurrent session may already have passed the inRun check.
	c.idle.Store(jitIdleRuns - 1)
	c.noteRun(&s, 76)
	c.noteRun(&s, 75)
	if c.idle.Load() != jitIdleRuns-1 || jitStats.stepDemoted.Load() != before+1 {
		t.Fatal("changed counters after demotion")
	}
}

// TestJITIdleRefill checks that a session Go refilled the fuel of is never
// idle: a small loop that calls nothing, called from Go with more
// iterations than the fuel holds, keeps its sessions whatever fuel its
// last refill left at the return. Without that, iteration counts that end
// a few ticks after a fuel exit (jitFuel - 1 up to jitFuel + 9 for this
// body, and 2 * jitFuel) read as idle sessions, and after jitIdleRuns of
// them Go's calls ran the loop in run (bench/jitkernels' K1i:
// driveI(head, 65536), B1 11 -> 24.3 ns a step).
func TestJITIdleRefill(t *testing.T) {
	if !execmem.Available() {
		t.Skip("no executable memory")
	}
	saved, fast := jitCfg, jitOptFast
	defer func() { jitCfg, jitOptFast = saved, fast }()
	const calls = jitIdleRuns + 8
	// With the D tier on too, on its own fuel (TestJITIdleSessions): its
	// sessions start on the fuel the last one left, and the loop's
	// region keeps them, but noteRun's verdict (inRun) is the rule's.
	for _, d := range []bool{false, true} {
		if d && !(saved.opt && jitOptArch) {
			continue
		}
		jitCfg = saved
		jitCfg.on, jitCfg.threshold, jitCfg.opt = true, 64, d
		jitOptFast = fast && !d
		for _, a := range []int{jitFuel - 2, jitFuel - 1, jitFuel, jitFuel + 1, jitFuel + 2, jitFuel + 9, jitFuel + 10, 2 * jitFuel} {
			src := fmt.Sprintf(`function g(a){var s=0;for(var i=0;i<a;i++)s+=i;return s}
var r=0; for (var k=0;k<%d;k++) r+=g(%d); r`, calls, a)
			r := NewRealm()
			v, err := jitRunSource(t, r, src)
			if err != nil {
				t.Fatal(err)
			}
			if want := fmt.Sprint(calls * (a * (a - 1) / 2)); v.String() != want {
				t.Fatalf("D %v, g(%d): got %v, want %s", d, a, v, want)
			}
			g, err := r.Global.GetProp(r, InternKey("g"))
			if err != nil {
				t.Fatal(err)
			}
			fd := g.AsObject().funcData()
			f := jitFuncOf(fd.meta)
			if f == nil || f.code.Load() == nil {
				t.Fatalf("D %v, g(%d): not compiled", d, a)
			}
			if f.code.Load().inRun.Load() || fd.kind == FuncBytecode {
				t.Errorf("D %v, g(%d): moved to run (inRun %v, closure kind %v), want its sessions kept", d, a, f.code.Load().inRun.Load(), fd.kind)
			}
		}
	}
}

// TestJITFramesOnStack proves that the sessions' frame arrays stay on the
// goroutine stack (convention 4): native code stores into them without
// write barriers, which is sound only for stack memory. It asks the
// compiler's escape analysis about jit_session.go and jit_calls.go (the
// session's Go code, which takes the array) and fails on any report
// that frames escapes or is moved to the heap.
func TestJITFramesOnStack(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the package")
	}
	gocmd, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command")
	}
	for _, goarch := range []string{"amd64", "arm64"} {
		t.Run(goarch, func(t *testing.T) { jitFramesOnStack(t, gocmd, goarch) })
	}
}

// jitFramesOnStack is TestJITFramesOnStack for one architecture: the
// escape analysis is the compiler's for each GOARCH the JIT builds for.
func jitFramesOnStack(t *testing.T, gocmd, goarch string) {
	cmd := exec.Command(gocmd, "build", "-tags", "moejs_jit", "-gcflags=-m", "-o", os.DevNull, ".")
	cmd.Env = append(os.Environ(), "GOFLAGS=", "GOARCH="+goarch, "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	var found int
	for _, l := range strings.Split(string(out), "\n") {
		if !strings.Contains(l, "jit_session.go") && !strings.Contains(l, "jit_calls.go") {
			continue
		}
		// "leaking param: frames to result ... level=1" is about the
		// values the array holds (a pointer read from a slot), as
		// "leaking param content" is; level=0, a leak to the heap or a
		// move is about the array itself.
		content := strings.Contains(l, "leaking param content: frames") ||
			strings.Contains(l, "leaking param: frames to result") && !strings.Contains(l, "level=0")
		if !content && (strings.Contains(l, "moved to heap: frames") || strings.Contains(l, "frames escapes") || strings.Contains(l, "leaking param: frames")) {
			t.Errorf("a session's frame array leaves the stack: %s", l)
		}
		if content || strings.Contains(l, "frames does not escape") {
			found++
		}
	}
	if found == 0 {
		t.Errorf("the compiler said nothing about the frames parameters of jit_session.go: the check checks nothing\n%s", out)
	}
}

// TestJITDifferentialStacks runs programs whose results show the frames
// Go sees while native frames run (stack traces with their positions, a
// throw's unwinding through native callers, the call depth limit) with the
// JIT off and then on at threshold 0, and compares the results. It turns
// the JIT on itself (jitCfg), so it checks something with MOEJS_JIT=0 too.
func TestJITDifferentialStacks(t *testing.T) {
	if !execmem.Available() {
		t.Skip("no executable memory")
	}
	progs := []string{
		"function a(){return new Error(\"e\").stack}\nfunction b(){var x=1;\nreturn a()}\nfunction c(){return [b(),\nb()].join(\"|\")}\nc()",
		"function a(n){if(n==0)throw new Error(\"deep\");return a(n-1)}\nfunction f(){try{a(5)}catch(e){return e.stack}}\nf()+f()",
		"function P(x){this.s=new Error(\"ctor\").stack}\nfunction f(){return new P(1).s}\nf()",
		"function g(){return (()=>new Error(\"arrow\").stack)()}\nfunction f(){return g()}\nf()",
		"function d(n){return d(n+1)}\nfunction f(){try{d(0)}catch(e){return e.constructor.name+\":\"+e.message}}\nf()",
		"var n=0;function d(){n++;d()}\ntry{d()}catch(e){}\nn",
		"function t(x){if(x%3==0)throw x;return x}\nfunction m(x){try{return t(x)}finally{log.push(x)}}\nvar log=[];var s=0;for(var i=0;i<20;i++){try{s+=m(i)}catch(e){s-=e}}\ns+\";\"+log.join()",
		"function P(x){this.x=x;if(x>3)this.y=new Error(\"in ctor\").stack}\nfunction f(){var s=[];for(var i=0;i<6;i++){var p=new P(i);s.push(p.x,p.y)}return s.join()}\nf()",
		"function P(x){if(x==2)throw new Error(\"ctor throws\");this.x=x}\nfunction f(){var s=0;for(var i=0;i<5;i++){try{s+=new P(i).x}catch(e){s+=100}}return s}\nf()",
		"function P(x){this.a=x;this.b=x;this.c=x;this.d=x;this.e=x;this.f=x}\nfunction f(){var s=0;for(var i=0;i<40;i++){var p=new P(i);s+=p.f}return s}\nf()",
		"function P(){return 5}\nfunction Q(){return [1]}\nfunction f(){return [typeof new P(),new Q().length,new P() instanceof P].join()}\nf()",
		"function A(){this.k=1}\nA.prototype={m:function(){return this.k+1}}\nfunction f(){var s=0;for(var i=0;i<10;i++)s+=new A().m();return s}\nf()",
		"function s(){var t=0;for(var i=0;i<arguments.length;i++)t+=arguments[i];return t+\":\"+arguments.length}\nfunction r(a,...b){return a+\"/\"+b.join(\"-\")}\nfunction f(){var o=[];for(var i=0;i<4;i++)o.push(s(1,2,i),s(),r(i),r(1,2,3,i));return o.join()}\nf()",
		"function m(a,b){arguments[0]=9;return a+b+arguments.length}\nfunction u(a,b){\"use strict\";arguments[0]=9;return a+b}\nfunction f(){var o=0;for(var i=0;i<5;i++)o+=m(1,2)+u(1,2)+m(1);return o}\nf()",
		"function c(){var k=arguments;return function(){return k[0]+k.length}}\nfunction f(){var o=\"\";for(var i=0;i<3;i++)o+=c(i,i)();return o}\nf()",
		"function mk(n){var w=n;function f(){var s=0;for(var i=0;i<=w;i++)for(var j=1;j<w;j++)s+=i*j;return s}return [f,function(v){w=v}]}\nvar p=mk(20),f=p[0],set=p[1];var o=[f()];set(\"7\");o.push(f());set(NaN);o.push(f());set({valueOf:function(){return 3}});o.push(f());o.join()",
		"var k=\"ab\";function f(x){var n=0;for(var i=0;i<30;i++){var s=(i%3?\"a\":\"x\")+\"b\";if(s===k)n++;if(s!==\"ab\")n+=100;if(s===x)n+=10000}return n}\nf(\"a\"+\"b\")+\",\"+f(\"xb\")",
		"function a(){return Error.captureStackTrace?1:0}\nfunction b(){var o={};Error.captureStackTrace&&Error.captureStackTrace(o);return String(o.stack)}\nfunction c(){return b()}\nc()",
		// A native callee whose frame table entry a callee with another
		// window base held before it (g, then h at the same depth): the
		// builtin's call must publish h's base, where the stack trace
		// reads map and its receiver.
		"function cb(){return new Error(\"cb\").stack}\nfunction g(a,b){return a+b}\nfunction h(){return [1].map(cb)[0]}\nfunction f(){var x=g(1,2);return \"a\"+(\"b\"+(\"c\"+h()))+x}\nf()+f()",
		"function cb(x){if(x>1)throw new Error(\"cb\");return x}\nfunction g(a,b){return a+b}\nfunction h(){try{return [1,2].map(cb).join()}catch(e){return e.stack}}\nfunction f(){var x=g(1,2),y=g(x,x);return [x,[y,[h()]]].join()}\nf()",
	}
	run := func(on bool) []string {
		saved := jitCfg
		defer func() { jitCfg = saved }()
		jitCfg.on, jitCfg.threshold = on, 0
		var out []string
		for _, src := range progs {
			r := NewRealm()
			v, err := jitRunSource(t, r, src)
			if err != nil {
				out = append(out, "error: "+err.Error())
				continue
			}
			out = append(out, v.String())
		}
		return out
	}
	want, got := run(false), run(true)
	for i := range progs {
		if got[i] != want[i] {
			t.Errorf("program %d differs with the JIT:\n%s\ninterpreter: %q\njit:         %q", i, progs[i], want[i], got[i])
		}
	}
}

// jitForcedMarking is the write barrier flag of TestJITForcedMarking's
// sessions: always set.
var jitForcedMarking = [8]byte{1}

// TestJITForcedMarking runs builtin calls, callbacks and stores with the
// write barrier flag that native code reads forced on (jitWBAddr), so that
// every path the collector's marking takes runs: the native stub's
// publication with Go's copy of the window (jitNatives), the stores and
// copies left to Go. The runtime's barrier stays off, so Go's stores are
// plain ones. It compares the results with the interpreter's.
func TestJITForcedMarking(t *testing.T) {
	if !execmem.Available() {
		t.Skip("no executable memory")
	}
	progs := []string{
		"function f(){var a=[3,1,2],o=[];for(var i=0;i<50;i++){o.push(a.indexOf(i%4),[i,i+1].concat([i+2]).join(\"-\"),\"x\".repeat(i%3))}return o.join()}\nf()",
		"function f(){var s=\"\";var re=/b(c)/;for(var i=0;i<30;i++){var m=re.exec(\"abcd\"+i);s+=m[1]+m.index+\"ab\".replace(/b/,String(i))}return s}\nf()",
		"function P(x){this.x=x}\nfunction f(){var a=[],o={};for(var i=0;i<40;i++){a.push(new P(i));a[i]={y:a[i].x,z:[i]};o[\"k\"+i]=a[i]}return JSON.stringify(a.slice(30))+Object.keys(o).length}\nf()",
		"function cb(x){return [x,x*2]}\nfunction f(){var s=0;for(var i=0;i<20;i++){s+=[1,2,3].map(cb).flat().reduce(function(a,b){return a+b},0)}return s}\nf()",
		"function g(){return new Error(\"g\").stack}\nfunction h(a,b,c){return [a,b,c].map(String).join()+g()}\nfunction f(){var o=[];for(var i=0;i<5;i++)o.push(h(i,{},\"s\"),Math.max(i,2,1),String.fromCharCode(65+i));return o.join(\"|\")}\nf()",
	}
	run := func(on bool) []string {
		saved, savedWB := jitCfg, jitWBAddr
		defer func() { jitCfg, jitWBAddr = saved, savedWB }()
		jitCfg.on, jitCfg.threshold = on, 0
		if on {
			jitWBAddr = uintptr(unsafe.Pointer(&jitForcedMarking[0]))
		}
		var out []string
		for _, src := range progs {
			r := NewRealm()
			v, err := jitRunSource(t, r, src)
			if err != nil {
				out = append(out, "error: "+err.Error())
				continue
			}
			out = append(out, v.String())
		}
		return out
	}
	want, got := run(false), run(true)
	for i := range progs {
		if got[i] != want[i] {
			t.Errorf("program %d differs with the JIT and the flag forced:\n%s\ninterpreter: %q\njit:         %q", i, progs[i], want[i], got[i])
		}
	}
}

// TestJITArrayPushPop checks Array.prototype.push and pop made at the
// native stub's head (jit_natives_array.go): every case gives the
// interpreter's result, the plain ones (push into room, pop of no hole)
// reach Go only for the array's growth, and while the collector marks
// (the flag forced) the stub makes none of them, push's store and pop's
// clear being heap pointer stores: every call reaches Go, with the D tier
// on and off.
//
// The calls that reach Go are counted at the builtins, whatever their way
// there: a native exit, a call exit, a frame or iteration the D tier's
// window runs in Go, a call after a region's exit. The test's stand-ins
// (jitTestPush, jitTestPop) are the realm's push and pop and the stub's
// words for them (jitNatPushFn, jitNatPopFn, read when code is emitted),
// so the stub makes their plain calls natively as the builtins', and
// every other call runs the stand-in, which counts it. Native exits alone
// miss the calls D's windows make in Go (97 of 1,200 at jit1 with D).
func TestJITArrayPushPop(t *testing.T) {
	if !execmem.Available() {
		t.Skip("no executable memory")
	}
	const edge = `var OUT = [];
function log(x) { OUT.push(String(x)); }
function f() {
  var a = [], i, s = 0;
  for (i = 0; i < 50; i++) s += a.push(i);
  for (i = 0; i < 20; i++) s += a.pop();
  log(s + " " + a.length);
  var h = [1, , 3]; log(h.pop() + " " + h.length + " " + Object.keys(h));
  var h2 = [1, 2, , ]; log(h2.pop() + " " + h2.length);
  log([].pop() + " " + [9].pop());
  var fr = Object.freeze([1, 2]), se = Object.seal([1, 2]), ro = [1, 2];
  Object.defineProperty(ro, "length", {writable: false});
  try { fr.push(3) } catch (x) { log("fr push " + x.name) }
  try { fr.pop() } catch (x) { log("fr pop " + x.name) }
  try { se.pop() } catch (x) { log("se pop " + x.name + " " + se.length) }
  try { ro.push(3) } catch (x) { log("ro push " + x.name) }
  try { ro.pop() } catch (x) { log("ro pop " + x.name + " " + ro.length) }
  Array.prototype[3] = "P";
  var q = [0, 1, 2]; log(q.push(9) + " " + q.pop() + " " + q.pop() + " " + q.length);
  q = [0, 1, 2, , ]; log(q.pop() + " " + q.length);
  delete Array.prototype[3];
  Object.prototype[1] = "O";
  q = [0, , 2]; log(q.pop() + " " + q.pop() + " " + q.length);
  delete Object.prototype[1];
  var o = {length: 2, 0: "a", 1: "b"};
  log(Array.prototype.pop.call(o) + " " + Array.prototype.push.call(o, "z") + " " + o[1]);
  var m = [1, 2, 3]; log(m.push(4, 5) + " " + m.push() + " " + m);
  var pf = m.push; try { pf(1) } catch (x) { log("unbound " + x.name) }
  var t = [], v = [{x: 1}, "s", null, undefined, 1.5, -0];
  for (i = 0; i < v.length; i++) t.push(v[i]);
  var b = []; while (t.length) b.push(t.pop());
  log(b.map(function (x) { return x && x.x ? "o" : Object.is(x, -0) ? "-0" : String(x) }));
  class A extends Array {}
  var sub = new A(); sub.push(1); sub.push(2); log(sub.pop() + " " + sub.length);
  var sp = []; sp.length = 3; log(sp.push(1) + " " + sp.pop() + " " + sp.length);
  var big = []; for (i = 0; i < 1000; i++) big.push([i]);
  for (i = 0; i < 990; i++) s += big.pop()[0];
  log(s + " " + big.length);
  return OUT.join("|");
}
f()`
	const plain = `function f(){var a=[],s=0;for(var k=0;k<100;k++){for(var i=0;i<6;i++)a.push(i);for(i=0;i<6;i++)s+=a.pop()}return s+a.length}
f()`
	saved := jitCfg
	// run runs src in a new realm with the stand-ins, the JIT on or off,
	// the D tier on or off, the marking flag forced or not; it returns the
	// result and the calls of push and pop that reached Go.
	run := func(src string, on, d, marking bool) (string, int64) {
		savedWB, push, pop := jitWBAddr, jitNatPushFn, jitNatPopFn
		defer func() { jitCfg, jitWBAddr, jitNatPushFn, jitNatPopFn = saved, savedWB, push, pop }()
		jitCfg.on, jitCfg.threshold, jitCfg.stats, jitCfg.opt = on, 0, true, d
		if marking {
			jitWBAddr = uintptr(unsafe.Pointer(&jitForcedMarking[0]))
		} else {
			// A collection that marks while the plain calls run makes the
			// stub take them all: none starts during the run.
			runtime.GC()
			defer debug.SetGCPercent(debug.SetGCPercent(-1))
		}
		jitNatPushFn, jitNatPopFn = jitFuncval(jitTestPush), jitFuncval(jitTestPop)
		r := NewRealm()
		ap, err := r.Global.GetProp(r, InternKey("Array"))
		if err != nil {
			t.Fatal(err)
		}
		proto, err := ap.AsObject().GetProp(r, InternKey("prototype"))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range []struct {
			name string
			fn   NativeFunc
		}{{"push", jitTestPush}, {"pop", jitTestPop}} {
			f, err := proto.AsObject().GetProp(r, InternKey(m.name))
			if err != nil {
				t.Fatal(err)
			}
			f.AsObject().funcData().nat().native = m.fn
		}
		n0 := jitTestPushPops.Load()
		v, err := jitRunSource(t, r, src)
		if err != nil {
			t.Fatal(err)
		}
		return v.String(), jitTestPushPops.Load() - n0
	}
	want, _ := run(edge, false, false, false)
	for _, d := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			if got, _ := run(edge, true, d, marking); got != want {
				t.Errorf("D %v, marking %v: got\n%s\nwant\n%s", d, marking, got, want)
			}
		}
		// a.push's first call grows the array (the stub's), and so does
		// its seventh: 1,200 calls, at most a few in Go. With the D tier
		// more: its windows run iterations in Go, and its regions leave
		// at the calls.
		v, n := run(plain, true, d, false)
		if v != "1500" || !d && n > 8 {
			t.Errorf("D %v, plain pushes and pops: %s with %d calls in Go, want 1500 and at most 8", d, v, n)
		}
		if d {
			t.Logf("D on, plain pushes and pops: %d of 1200 calls in Go", n)
		}
		if v, n := run(plain, true, d, true); v != "1500" || n != 1200 {
			t.Errorf("D %v, while marking: %s with %d of 1200 calls in Go, want 1500 and every call: the stub made the rest natively", d, v, n)
		}
	}
}

// jitTestPushPops counts the calls of TestJITArrayPushPop's stand-ins for
// Array.prototype.push and pop, which run the builtins.
var jitTestPushPops atomic.Int64

func jitTestPush(r *Realm, this Value, args []Value) (Value, error) {
	jitTestPushPops.Add(1)
	return arrayProtoPush(r, this, args)
}

func jitTestPop(r *Realm, this Value, args []Value) (Value, error) {
	jitTestPushPops.Add(1)
	return arrayProtoPop(r, this, args)
}

// TestJITNewArray checks the light exit of `new Array()` and `new
// Array(n)` (jcNewArraySite): every case gives the interpreter's result,
// at the call depth limit too, and the plain ones make no call exit.
func TestJITNewArray(t *testing.T) {
	if !execmem.Available() {
		t.Skip("no executable memory")
	}
	const edge = `var OUT = [];
function log(x) { OUT.push(String(x)); }
function f() {
  var a = new Array(); log(a.length + " " + (Object.getPrototypeOf(a) === Array.prototype));
  a = new Array(3); log(a.length + " " + (1 in a) + " " + Object.keys(a));
  a = new Array(-0); log(a.length);
  a = new Array(2000); log(a.length);
  try { new Array(-1) } catch (x) { log(x.name) }
  try { new Array(1.5) } catch (x) { log(x.name) }
  a = new Array("3"); log(a.length + " " + a[0]);
  a = new Array(undefined); log(a.length);
  a = new Array(1, 2); log(a);
  var A = Array; a = new A(2); log(a.length);
  class S extends Array {} a = new S(); log((a instanceof S) + " " + a.length);
  var saved = Array; Array = function (n) { this.n = n }; a = new Array(4); log(a.n); Array = saved;
  var caught = 0;
  function deep() { try { return deep() } catch (x) { caught++; return new Array() } }
  log(deep().length + " " + caught);
  return OUT.join("|");
}
f()`
	const plain = `function f(){var s=0;for(var i=0;i<300;i++){s+=new Array().length+new Array(i%4).length}return s}
f()`
	run := func(src string, on bool) (string, int64) {
		saved := jitCfg
		defer func() { jitCfg = saved }()
		jitCfg.on, jitCfg.threshold, jitCfg.stats = on, 0, true
		n0 := jitStats.exits[jitExitCall].Load()
		v, err := jitRunSource(t, NewRealm(), src)
		if err != nil {
			return "error: " + err.Error(), 0
		}
		return v.String(), jitStats.exits[jitExitCall].Load() - n0
	}
	if want, got := func() string { s, _ := run(edge, false); return s }(), func() string { s, _ := run(edge, true); return s }(); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if v, n := run(plain, true); v != "450" || n > 2 {
		t.Errorf("plain: %s with %d call exits, want 450 and at most 2", v, n)
	}
}

// TestJITMathNative checks Math.sqrt, Math.max and Math.min made at the
// native stub's head (jcNatMath) against the interpreter: signed zeros,
// NaNs, infinities, non-Numbers (the stub's), other argument counts, a
// replaced Math.max, and that plain calls make no native exit.
func TestJITMathNative(t *testing.T) {
	if !execmem.Available() {
		t.Skip("no executable memory")
	}
	const edge = `function show(v) { return Object.is(v, -0) ? "-0" : String(v) }
function f() {
  var xs = [0, -0, 1, -1, 2.5, NaN, Infinity, -Infinity, 1e-310, 4], out = [];
  for (var i = 0; i < xs.length; i++) {
    out.push(show(Math.sqrt(xs[i])));
    for (var j = 0; j < xs.length; j++) out.push(show(Math.max(xs[i], xs[j])) + show(Math.min(xs[i], xs[j])));
  }
  out.push(show(Math.sqrt("4")), show(Math.max("3", 2)), show(Math.min(1, {valueOf: function () { return -5 }})));
  out.push(show(Math.max()), show(Math.min()), show(Math.max(1)), show(Math.max(1, 2, 3)), show(Math.min(3, 2, 1)), show(Math.sqrt()));
  out.push(show(Math.sqrt(4, 9)), show(Math.max(true, null)), show(Math.min(undefined, 1)));
  var m = Math.max; out.push(show(m(1, 2)));
  var saved = Math.max; Math.max = function () { return "R" }; out.push(Math.max(1, 2)); Math.max = saved;
  var o = {sqrt: Math.sqrt}; out.push(show(o.sqrt(9)));
  var fa = new Float64Array(3); fa[0] = Math.sqrt(-1); fa[1] = Math.max(NaN, 1); fa[2] = Math.min(-Infinity, NaN);
  out.push(new Uint8Array(fa.buffer).join(" "));
  return out.join(",");
}
f()`
	const plain = `function f(){var s=0;for(var i=0;i<300;i++){s+=Math.sqrt(i)+Math.max(i,7)-Math.min(i,3)}return Math.round(s)}
f()`
	run := func(src string, on bool) (string, int64) {
		saved := jitCfg
		defer func() { jitCfg = saved }()
		jitCfg.on, jitCfg.threshold, jitCfg.stats = on, 0, true
		n0 := jitStats.exits[jitExitNative].Load()
		v, err := jitRunSource(t, NewRealm(), src)
		if err != nil {
			return "error: " + err.Error(), 0
		}
		return v.String(), jitStats.exits[jitExitNative].Load() - n0
	}
	want, _ := run(edge, false)
	if got, _ := run(edge, true); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	pw, _ := run(plain, false)
	if v, n := run(plain, true); v != pw || n > 1 {
		t.Errorf("plain: %s with %d native exits, want %s and at most 1 (Math.round)", v, n, pw)
	}
}
