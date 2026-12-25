//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"errors"
	"fmt"
	"testing"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/execmem"
)

// Run the same program with and without native entries. Compile it
// afresh each time so a previous run cannot supply a warmed call site.
func jitPluginParity(t *testing.T, src string, opts RealmOptions) {
	t.Helper()
	saved := jitCfg
	defer func() { jitCfg = saved }()
	var want string
	for _, on := range []bool{false, true} {
		jitCfg.on, jitCfg.threshold = on, 0
		v, err := jitRunSource(t, NewRealmWith(opts), src)
		if err != nil {
			t.Fatalf("JIT %v: %v", on, err)
		}
		if !on {
			want = v.String()
		} else if got := v.String(); got != want {
			t.Fatalf("JIT %q, interpreter %q", got, want)
		}
	}
}

func TestJITPluginOps(t *testing.T) {
	for _, tc := range []struct{ name, src string }{
		{"atom", `
function put(o,k,v) { "use strict"; o[k] = v; return o[k] }
function run() {
  const k = Object.keys({name:0})[0], seen = [];
  function set(o, key=k) {
    try { seen.push(put(o,key,23), Object.keys(o).join(",")) }
    catch(e) { seen.push(e.name) }
  }
  const p = Object.create(null);
  set(Object.create(p));
  Object.defineProperty(p,k,{set(v){seen.push("set",v)},configurable:true});
  set(Object.create(p)); set(p);
  Object.defineProperty(p,k,{value:2,writable:false}); set(Object.create(p));
  set(Object.defineProperty({},k,{value:0}));
  set(Object.freeze({name:1})); set(Object.seal({name:1}));
  set(Object.preventExtensions({name:1})); set(Object.preventExtensions({}));
  set(Object.seal({})); set(Object.freeze({}));
  set({name:0,a:1,b:2,c:3,d:4,e:5,f:6,g:7,h:8});
  const big={}; for(let i=0;i<100;i++)big["k"+i]=i; set(big);
  set({},Object.keys({2:0})[0]); set({},5e-324);
  set({},"__proto__"); set({},"4294967295");
  set(new Proxy({}, {set(){seen.push("trap"); return false}}));
  const obj = {a:1}; put(obj,k,{p:2}); put(obj,k,{p:3});
  seen.push(obj.name.p);
  return JSON.stringify(seen)
}
run()`},
		{"indexOf", `
function run() {
  const v = [false,true,null,undefined,NaN,-0,5e-324,0,1,"a","π","\ud800","🍋",42n,{},Symbol()];
  const r = [];
  for (const x of v.concat(["xa".slice(1),"xπ".slice(1),"not present",Infinity,{},Symbol()])) {
    r.push(v.indexOf(x));
    for (const j of [-Infinity,-4294967295,-2147483649,-2147483648,-9.3,-1,-0,1.8,4294967296,NaN,Infinity,undefined,"1"]) r.push(v.indexOf(x,j));
  }
  const h=[,2,3], p=Object.create(Array.prototype);
  Object.defineProperty(p,"0",{get(){r.push("get");return 42}});
  Object.setPrototypeOf(h,p);
  r.push(h.indexOf(42),h.indexOf(undefined),[,].indexOf(undefined));
  r.push(h.indexOf(9,{valueOf(){r.push("from"); h[1]=9;return 1}}));
  r.push([undefined].indexOf(), [1].indexOf(1,0,7));
  const long=new Array(65).fill(1); long[64]=2; r.push(long.indexOf(2));
  return r.join()
}
run()`},
		{"keys", `
function keys(o) { return Object.keys(o).join() }
function run() {
  const o={a:0,get b(){throw 1},[Symbol()]:2};
  Object.defineProperty(o,"c",{value:3});
  const r=[keys(o), keys("abc"), keys([1,,3])];
  o[12]=2; o[3]=1; r.push(keys(o));
  r.push(keys(new Proxy(o,{ownKeys(){r.push("trap");return ["c","a"]}})));
  try { keys(null) } catch (e) { r.push(e.name) }
  return r.join("|")
}
run()`},
		{"map", `
function apply(a,cb) { return a.map(cb) }
function run() {
  const r=[];
  function cb(v,i,a) { "use strict"; r.push(arguments.length,this===undefined,i,a[0]); a.length=0; return v+1 }
  r.push(apply([3],cb), apply([4],cb), apply([],cb), 0 in apply([,],cb));
  try { apply([1],function boom(){throw Error("callback")}) } catch(e) {r.push(e.stack)}
  const a=[2]; a.constructor={[Symbol.species]:function(n){r.push(n);return {}}};
  r.push(apply(a,cb)[0]);
  r.push([3].map(function(){return this.x},{x:7}));
  r.push([1,2].map((v,i,a)=>{delete a[1];return v}));
  const p=Object.create(Array.prototype);p[0]=8;
  r.push(apply(Object.setPrototypeOf([,],p),cb));
  return JSON.stringify(r)
}
run()`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, opts := range []RealmOptions{{}, {SharedIntrinsics: true}, {MemoryLimit: 1 << 30}} {
				jitPluginParity(t, tc.src, opts)
			}
		})
	}
}

// Assert the dispatch as well as the result. A generic builtin call
// could otherwise produce the right answer without exercising a guard.
func TestJITPluginDispatch(t *testing.T) {
	if !execmem.Available() || jitNoLight != nil {
		t.Skip("needs native code and light helpers")
	}
	saved := jitCfg
	defer func() { jitCfg = saved }()
	jitCfg.on, jitCfg.threshold, jitCfg.stats = true, 0, true
	native, maps := jitStats.exits[jitExitNative].Load(), jitStats.mapOne.Load()
	light, adds := jitStats.lightExits[bytecode.Call].Load(), jitStats.lightExits[bytecode.SetElem].Load()
	v, err := jitRunSource(t, NewRealm(), `
function inc(v){return v+1}
function f(a) {
  const k=Object.keys({name:1})[0], o={};
  o[k]=a.indexOf(k); o[k]=[o[k]].map(inc)[0];
  return o[k]
}
f(["id",Object.keys({name:1})[0]])`)
	if err != nil || v.String() != "2" {
		t.Fatalf("result %v, error %v", v, err)
	}
	if n := jitStats.exits[jitExitNative].Load() - native; n != 1 || jitStats.mapOne.Load() == maps {
		t.Fatalf("got %d native exits, want just the singleton map", n)
	}
	if jitStats.lightExits[bytecode.Call].Load() == light || jitStats.lightExits[bytecode.SetElem].Load() == adds {
		t.Fatal("missing light Object.keys or computed add")
	}
}

func TestJITPluginMemoryLimit(t *testing.T) {
	saved := jitCfg
	defer func() { jitCfg = saved }()
	for _, on := range []bool{false, true} {
		jitCfg.on, jitCfg.threshold = on, 0
		r := NewRealmWith(RealmOptions{MemoryLimit: 64 << 10})
		_, err := jitRunSource(t, r, `
function copy(n) {
  const k=Object.keys({field:1})[0], a=[k], keep=[];
  for (let i=0;i<n;i++) {
    const o={};
    o[k]=a.map(x=>a.indexOf(x));
    keep.push(o,Object.keys(o));
  }
  return keep;
}
copy(10000)`)
		if !errors.Is(err, ErrMemoryLimit) {
			t.Fatalf("JIT %v: got %v, want ErrMemoryLimit", on, err)
		}
	}
}

func FuzzJITPluginOps(f *testing.F) {
	for _, n := range []uint32{0, 1, 0xff, 0x5678, 0x12345678, 0xffffffff} {
		f.Add(n)
	}
	f.Fuzz(func(t *testing.T, n uint32) {
		jitPluginParity(t, fmt.Sprintf(`
function run(n) {
  const keys=Object.keys({"0":1,a:2,b:3,"π":4,"-0":5});
  const a=[0,-0,1,NaN,true,null,undefined,"a","π","-0"];
  const out={}, log=[];
  for(let i=0;i<16;i++){
    n=(Math.imul(n,1664525)+1013904223)>>>0;
    const k=keys[n%%keys.length], x=a[(n>>>5)%%a.length];
    const j=a.indexOf(x,(n>>>12)%%24-12);
    out[k]=[j].map(v=>v+i)[0];
    if(n&1)delete a[(n>>>7)%%a.length];
    log.push(out[k],a.indexOf(k),Object.keys(out).join());
  }
  return JSON.stringify([log,out])
}
run(%d)`, n), RealmOptions{})
	})
}
