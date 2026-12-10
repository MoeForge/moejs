//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"fmt"
	"strings"
	"testing"
)

func TestJITShortStringBranches(t *testing.T) {
	for n := 0; n <= 17; n++ {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			literal := strings.Repeat("a", n)
			src := fmt.Sprintf(`
function eq(x) { if (x === %q) return 1; return 0; }
function ne(x) { if (x !== %q) return 1; return 0; }
function truth(x) { if (x) return 1; return 0; }
function falsey(x) { if (!x) return 1; return 0; }
var a=%q;
var values=[a,JSON.parse(JSON.stringify(a)),("!"+a).slice(1),a+"b",a.slice(1),"é", "\ud800",0,null,undefined,{},false,true];
var expected=values.map(function(x){return [x===a?1:0,x!==a?1:0,Boolean(x)?1:0,Boolean(x)?0:1]});
var ok=true;
for(var k=0;k<1100;k++)for(var j=0;j<values.length;j++){
 var x=values[j],e=expected[j];
 if(eq(x)!==e[0]||ne(x)!==e[1]||truth(x)!==e[2]||falsey(x)!==e[3])ok=false;
}
ok`, literal, literal, literal)
			v, err := jitRunSource(t, NewRealm(), src)
			if err != nil || v.String() != "true" {
				t.Fatalf("result %v, error %v", v, err)
			}
		})
	}
}

func TestJITArrayIsArrayNative(t *testing.T) {
	v, err := jitRunSource(t, NewRealm(), `function f(x){return Array.isArray(x)}
var revoked=Proxy.revocable([],{});revoked.revoke();
var values=[[],Object.freeze([]),Array.prototype,{},null,undefined,"",0,1n,new Uint8Array(2),new Proxy([],{}),new Proxy({}, {})];
var expected=[true,true,true,false,false,false,false,false,false,false,true,false];
var ok=true;
for(var k=0;k<1100;k++)for(var i=0;i<values.length;i++)if(f(values[i])!==expected[i])ok=false;
try{f(revoked.proxy);ok=false}catch(e){if(!(e instanceof TypeError))ok=false}
if(Array.isArray()!==false||Array.isArray([],1)!==true)ok=false;
var original=Array.isArray;Array.isArray=function(){return 42};if(f([])!==42)ok=false;Array.isArray=original;
ok`)
	if err != nil || v.String() != "true" {
		t.Fatalf("result %v, error %v", v, err)
	}
}
