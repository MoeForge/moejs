//go:build moejs_jit && (amd64 || arm64)

package engine

import "testing"

func TestJITNamedElementRead(t *testing.T) {
	v, err := jitRunSource(t, NewRealm(), `
function read(o,k){return o[k]}
var objects=[{a:1,b:2},Object.create({a:3}),{get a(){return 4}},new Proxy({a:5},{}),Object.freeze({a:6}),{a:7}];
var dict={};for(var n=0;n<100;n++)dict['p'+n]=n;dict.a=8;objects.push(dict);
var keys=Object.keys({a:0,b:0,missing:0});
var ok=true;
for(var j=0;j<1200;j++)for(var i=0;i<objects.length;i++){
 var o=objects[i]; if(read(o,keys[0])!==[1,3,4,5,6,7,8][i])ok=false;
 if(read(o,keys[2])!==undefined)ok=false;
}
var o={a:9};if(read(o,keys[0])!==9)ok=false;
Object.defineProperty(o,'a',{get(){return 10}});if(read(o,keys[0])!==10)ok=false;
delete o.a;if(read(o,keys[0])!==undefined)ok=false;
var sym=Symbol();o[sym]=11;if(read(o,sym)!==11)ok=false;
var a=[12];if(read(a,'0')!==12||read('xy','1')!=='y')ok=false;
ok`)
	if err != nil || v.String() != "true" {
		t.Fatalf("result %v, error %v", v, err)
	}
}

func TestJITPolymorphicCollisionRead(t *testing.T) {
	r := NewRealm()
	src := `function read(o){return o.a} var objects=[{a:1},{b:0,a:2},{c:0,d:0,a:3}];
function check(){var sum=0;for(var j=0;j<1200;j++)sum+=read(objects[j%3]);return sum===2400} check()`
	v, err := jitRunSource(t, r, src)
	if err != nil || v.String() != "true" {
		t.Fatalf("warmup %v, %v", v, err)
	}
	if table := r.polyTable(); table != nil {
		old := append([]polySlot(nil), table.slots...)
		clear(table.slots)
		for _, s := range old {
			if s.site != 0 {
				// An unused site occupies this entry's first hash bucket.
				table.insert(polySlot{site: s.site + uint32(len(old))*100000, way: s.way})
				table.insert(s)
				break
			}
		}
		for _, s := range old {
			if s.site != 0 && table.find(s.site) == nil {
				table.insert(s)
			}
		}
	}
	v, err = jitRunSource(t, r, `check()`)
	if err != nil || v.String() != "true" {
		t.Fatalf("collision %v, %v", v, err)
	}
}
