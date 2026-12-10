package opt_test

import (
	"testing"

	"github.com/MoeForge/moejs/internal/jit/opt"
)

// deadTailSrc: dt's loop has a cold arm that a delete (an instruction D
// does not cover: an exit) begins, and code after it that only that arm
// reaches (pcs 14-17). dt0 is the same loop without that code.
//
//	dt:  6 GetElem r8 r0 r4, 7 Add r3 r3 r8, 8 JmpNGt r3 -> 18 r5,
//	     10 DelPropSloppy r8 r1 x, 12 JmpNGt r3 -> 16 r6, 14 SubImm r3 1,
//	     15 Jmp -> 17, 16 AddImm r3 2, 17 Mul r3 r3 r7, 18 Inc r4,
//	     19 JmpLt r4 -> 6 r2
//	dt0: 4 GetElem r6 r0 r4, 5 Add r3 r3 r6, 6 JmpNGt r3 -> 10 r5,
//	     8 DelPropSloppy r6 r1 x, 10 Inc r4, 11 JmpLt r4 -> 4 r2
const deadTailSrc = `
function dt(a, o, n) {
  var s = 0;
  for (var i = 0; i < n; i++) {
    s = s + a[i];
    if (s > 1e9) {
      delete o.x;
      if (s > 2e9) s = s - 1; else s = s + 2;
      s = s * 3;
    }
  }
  return s;
}
function dt0(a, o, n) {
  var s = 0;
  for (var i = 0; i < n; i++) {
    s = s + a[i];
    if (s > 1e9) {
      delete o.x;
    }
  }
  return s;
}`

// TestDeadTail: the blocks only the exit's arm reaches are not lowered
// (the region lowers what dt0's does), and the region still covers the
// loop.
func TestDeadTail(t *testing.T) {
	dt, dt0 := compileJS(t, deadTailSrc, "dt"), compileJS(t, deadTailSrc, "dt0")
	kinds := map[int]opt.Kinds{0: opt.KArray, 1: opt.KObject, 2: opt.KInt32, 3: opt.KDouble, 4: opt.KInt32, 5: opt.KDouble, 6: opt.KDouble, 7: opt.KInt32, 8: opt.KDouble}
	o := testOptions()
	o.Dump = true
	r, err := opt.Compile(dt, &feedback{fn: dt, kinds: kinds, edges: 100000}, nil, o)
	if err != nil {
		t.Fatal(err)
	}
	r0, err := opt.Compile(dt0, &feedback{fn: dt0, kinds: kinds, edges: 100000}, nil, o)
	if err != nil {
		t.Fatal(err)
	}
	if r.Stats.Ops != r0.Stats.Ops || r.Stats.Ops == 0 {
		t.Fatalf("dt lowered %d ops, dt0 %d: want the same\n%s", r.Stats.Ops, r0.Stats.Ops, r.IR)
	}
	end := false
	for _, x := range r.Exits {
		if x.PC == 10 && x.Reason == opt.ExitEnd {
			end = true
		}
	}
	if !end {
		t.Fatalf("no exit at the delete (pc 10)\n%s", r.IR)
	}
}
