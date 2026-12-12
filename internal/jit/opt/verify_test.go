package opt

import (
	"strings"
	"testing"
)

// Every compile of the package's tests verifies its IR (Options.Verify).
func init() { verifyIR = true }

// TestPruneUnreachable builds the shape of a region whose inner loop's
// header lowered as an exit: the loop's body has no predecessor, but its
// break still joins the code after the loop, whose parameter takes a value
// from it. verify reports the unreachable block; pruneUnreachable drops it
// with its edge and the parameter's operand.
func TestPruneUnreachable(t *testing.T) {
	f := &Func{}
	entry := f.newBlock(-1)
	f.Entry = entry
	head := f.newBlock(0) // reached: the outer loop's code
	body := f.newBlock(5) // the inner loop's body: no predecessor
	after := f.newBlock(9)
	addEdge(entry, head)
	addEdge(head, after)
	addEdge(body, after)
	x := f.newValue(head, OpConstI, TInt32)
	head.Vals = append(head.Vals, x, f.newValue(head, OpJump, TNone))
	y := f.newValue(body, OpConstI, TInt32)
	y.Imm = 1
	body.Vals = append(body.Vals, y, f.newValue(body, OpJump, TNone))
	entry.Vals = append(entry.Vals, f.newValue(entry, OpJump, TNone))
	p := f.newValue(after, OpParam, TInt32, x, y)
	after.Params = append(after.Params, p)
	after.Vals = append(after.Vals, p)
	if err := f.verify(); err == nil || !strings.Contains(err.Error(), "not reached") {
		t.Fatalf("verify: %v, want the unreachable block", err)
	}
	f.pruneUnreachable()
	if err := f.verify(); err != nil {
		t.Fatalf("after pruneUnreachable: %v\n%s", err, f)
	}
	if len(f.Blocks) != 3 || len(after.Preds) != 1 || after.Preds[0] != head || len(p.Args) != 1 || p.Args[0] != x {
		t.Fatalf("after pruneUnreachable:\n%s", f)
	}
}

// TestVerifyCatches checks that verify reports a parameter without one
// operand per predecessor and an operand no block defines.
func TestVerifyCatches(t *testing.T) {
	f := &Func{}
	entry := f.newBlock(-1)
	f.Entry = entry
	b := f.newBlock(0)
	addEdge(entry, b)
	entry.Vals = append(entry.Vals, f.newValue(entry, OpJump, TNone))
	ghost := &Value{ID: 99, Op: OpConstI, Type: TInt32}
	p := f.newValue(b, OpParam, TInt32)
	b.Params = append(b.Params, p)
	b.Vals = append(b.Vals, p)
	if err := f.verify(); err == nil || !strings.Contains(err.Error(), "operands") {
		t.Fatalf("verify: %v, want the parameter's operands", err)
	}
	p.Args = []*Value{ghost}
	if err := f.verify(); err == nil || !strings.Contains(err.Error(), "no block defines") {
		t.Fatalf("verify: %v, want the undefined operand", err)
	}
}

// TestParamKeptWhileFilled: sealing a loop header H
// reads the loop's register through the latch L and a join B4 whose second
// predecessor J joins two paths that define nothing (the entry's value on
// both). J's parameter is trivial and replaced while H's and B4's
// parameters still lack operands; neither may be taken for trivial then
// (each had one operand, which made it look so), else the loop-carried
// value is lost and B4 keeps reading a parameter no block holds.
func TestParamKeptWhileFilled(t *testing.T) {
	f := &Func{paramType: func(int) Type { return TInt32 }}
	e := f.newBlock(-1)
	f.Entry = e
	h, b2, b4, j, u1, u2, l := f.newBlock(0), f.newBlock(1), f.newBlock(2), f.newBlock(3), f.newBlock(4), f.newBlock(5), f.newBlock(6)
	h.Header = true
	e.sealed = true
	for _, ed := range [][2]*Block{{e, h}, {h, b2}, {b2, b4}, {j, b4}, {u1, j}, {u2, j}, {b4, l}, {l, h}} {
		addEdge(ed[0], ed[1])
	}
	ev := f.newValue(e, OpConstI, TInt32)
	e.Vals = append(e.Vals, ev)
	entry := func(int) *Value { return ev }
	const r = 3
	f.seal(b2, entry)
	x := f.readVar(b2, r, entry) // H's parameter, incomplete
	one := f.newValue(b2, OpConstI, TInt32)
	one.Imm = 1
	w := f.newValue(b2, OpAddI, TInt32, x, one)
	b2.Vals = append(b2.Vals, one, w)
	f.writeVar(b2, r, w)
	for _, blk := range []*Block{b4, j, u1, u2, l} {
		f.seal(blk, entry)
	}
	f.seal(h, entry)
	if x.Op != OpParam || !hasValue(h.Params, x) || w.Args[0] != x {
		t.Fatalf("H lost its parameter:\n%s", f)
	}
	if len(x.Args) != 2 || x.Args[0] != ev || x.Args[1].Op != OpParam || !hasValue(b4.Params, x.Args[1]) {
		t.Fatalf("H's parameter does not take B4's:\n%s", f)
	}
	f.pruneUnreachable()
	if err := f.verify(); err != nil {
		t.Fatalf("%v\n%s", err, f)
	}
}
