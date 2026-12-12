//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"errors"
	"runtime"
	"testing"
)

// jitProtoSrc defines n methods on one default prototype, more than
// maxShapeProps, and returns the prototype.
const jitProtoSrc = `
function F() {}
for (let i = 0; i < 600; i++) F.prototype["m" + i] = function () { return i; };
F.prototype`

// jitProtoHot calls three of the methods through their inline caches,
// 2000 times each.
const jitProtoHot = `
var direct = 0, o = new F();
for (var k = 0; k < 2000; k++) direct += o.m599() + o.m70() + o.m3();
direct`

// jitProtoRest calls them all, deletes one in the middle, adds it again
// and calls them again.
const jitProtoRest = `
function sum() { var o = new F(), s = 0; for (var i = 0; i < 600; i++) s += o["m" + i](); return s; }
var s1 = sum();
delete F.prototype.m300;
var gone = typeof new F().m300;
F.prototype.m300 = function () { return -1; };
[s1, gone, sum()].join()`

// TestJITProtoKeepShape: a default prototype past maxShapeProps is built
// in a dictionary, with jitProtoKeepShape (the JIT on) as without: the
// build costs the same. Calls of its methods through inline caches, which
// a dictionary holder refuses (fillGetIC), move it to shape mode once the
// refusals pass twice its entries (protoDictMiss): an owned chain of one
// shape per property past the limit. Without the flag it stays a
// dictionary. Its methods stay right through a deletion in the middle
// (the chain becomes a dictionary again) and a re-add. Its memory: the
// retained heap after the build (equal) and after the calls, and both
// under a MemoryLimit, which must be charged and enforced either way. The
// memory is what the realm retains (MeasureLive), which no other
// goroutine's allocation moves.
func TestJITProtoKeepShape(t *testing.T) {
	old := jitProtoKeepShape
	defer func() { jitProtoKeepShape = old }()
	built, called := map[bool]int64{}, map[bool]int64{}
	for _, keep := range []bool{false, true} {
		jitProtoKeepShape = keep
		r := NewRealm()
		// What the realm retains (MeasureLive: the walk from its roots
		// that a memory limit's measurement makes), not the process's
		// heap, which other goroutines move (the GC matrix's churn).
		before := r.MeasureLive(nil)
		v, err := jitRunSource(t, r, jitProtoSrc)
		if err != nil {
			t.Fatal(err)
		}
		built[keep] = r.MeasureLive(nil) - before
		p := v.AsObject()
		if p.flags&flagDict == 0 {
			t.Fatalf("keep %v: the prototype of 601 properties, only built, is in shape mode", keep)
		}
		d, err := jitRunSource(t, r, jitProtoHot)
		if err != nil {
			t.Fatal(err)
		}
		if d.String() != "1344000" {
			t.Fatalf("keep %v: calls %s, want 1344000", keep, d.String())
		}
		called[keep] = r.MeasureLive(nil) - before
		if got := p.flags&flagDict == 0; got != keep {
			t.Fatalf("keep %v: the prototype after its methods' calls in shape mode = %v", keep, got)
		}
		if keep {
			if !p.shape.owned || p.shape.count != 601 || p.shape.shared || !p.keepsShape() {
				t.Fatalf("owned %v count %d shared %v keeps %v, want an owned chain of 601", p.shape.owned, p.shape.count, p.shape.shared, p.keepsShape())
			}
			n := 0
			for s := p.shape; s != nil && s.owned; s = s.parent {
				n++
			}
			if n != 601-maxShapeProps {
				t.Fatalf("%d owned shapes, want %d (one per property past maxShapeProps)", n, 601-maxShapeProps)
			}
		}
		got, err := jitRunSource(t, r, jitProtoRest)
		if err != nil {
			t.Fatal(err)
		}
		if want := "179700,undefined,179399"; got.String() != want {
			t.Fatalf("keep %v: %s, want %s", keep, got.String(), want)
		}
		runtime.KeepAlive(r)

		// Under a limit: the same program runs with room, and fails with
		// ErrMemoryLimit (no panic, no hang) without.
		big := NewRealmWith(RealmOptions{MemoryLimit: 1 << 30})
		if _, err := jitRunSource(t, big, jitProtoSrc+";"+jitProtoHot+";"+jitProtoRest); err != nil {
			t.Fatalf("keep %v, limit 1 GiB: %v", keep, err)
		}
		small := NewRealmWith(RealmOptions{MemoryLimit: 64 << 10})
		if _, err := jitRunSource(t, small, jitProtoSrc); !errors.Is(err, ErrMemoryLimit) {
			t.Fatalf("keep %v, limit 64 KiB: %v, want ErrMemoryLimit", keep, err)
		}
	}
	t.Logf("what the realm retains of 600 methods on one prototype: built %d B (keep off) / %d B (on), after the calls %d B / %d B",
		built[false], built[true], called[false], called[true])
	// Only built, the prototype is the same dictionary either way.
	if built[true] != built[false] {
		t.Fatalf("built: %d B with the flag, %d B without", built[true], built[false])
	}
	// The shape mode keeps one shape per property past the limit: more
	// than a dictionary, bounded by a small multiple of the program's own
	// retained heap.
	if called[true] <= built[true] || called[true] > 2*called[false]+256<<10 {
		t.Fatalf("shape mode retains %d B against the dictionary's %d B (built: %d B)", called[true], called[false], built[true])
	}
}

// jitProtoMixedSrc builds a prototype past maxShapeProps with an accessor,
// a read-only property and an indexed one among its methods, calls
// through it until it goes to shape mode, then checks what it holds.
const jitProtoMixedSrc = `
function G() {}
var P = G.prototype;
for (let i = 0; i < 100; i++) {
  P["m" + i] = function () { return i; };
  if (i === 30) Object.defineProperty(P, "acc", { get: function () { return this.base + 1; }, configurable: true, enumerable: false });
  if (i === 70) Object.defineProperty(P, "ro", { value: 9, writable: false, enumerable: true, configurable: true });
  if (i === 80) P[5] = "five";
}
var before = Object.getOwnPropertyNames(P).join() + "|" + Object.keys(P).length;
var g = new G(), s = 0;
g.base = 41;
for (var k = 0; k < 1000; k++) s += g.m99() + g.m1();
P.ro = 10;
P.added = function () { return 3; };
[before === Object.getOwnPropertyNames(P).slice(0, -1).join() + "|" + (Object.keys(P).length - 1), s, g.acc, P.ro, P[5], g.added(),
 Object.getOwnPropertyDescriptor(P, "acc").enumerable, typeof Object.getOwnPropertyDescriptor(P, "acc").get].join()`

// TestJITProtoToShapeChain: the move to shape mode keeps the properties'
// order, their attributes (an accessor, a read-only one), the indexed
// properties in the dictProps, and an add after it goes on in the chain.
func TestJITProtoToShapeChain(t *testing.T) {
	old := jitProtoKeepShape
	defer func() { jitProtoKeepShape = old }()
	for _, keep := range []bool{false, true} {
		jitProtoKeepShape = keep
		r := NewRealm()
		v, err := jitRunSource(t, r, jitProtoMixedSrc)
		if err != nil {
			t.Fatal(err)
		}
		if want := "true,100000,42,9,five,3,false,function"; v.String() != want {
			t.Fatalf("keep %v: %s, want %s", keep, v.String(), want)
		}
		p, err := jitRunSource(t, r, "P")
		if err != nil {
			t.Fatal(err)
		}
		o := p.AsObject()
		if got := o.flags&flagDict == 0; got != keep {
			t.Fatalf("keep %v: the prototype in shape mode = %v", keep, got)
		}
		if keep && (!o.shape.owned || o.shape.count != 104) {
			t.Fatalf("owned %v count %d, want an owned chain of 104", o.shape.owned, o.shape.count)
		}
	}
}
