package opt

import (
	"errors"
	"testing"
)

// TestReadVarCycle: a read of a register in a cycle of sealed blocks of
// one predecessor each (blocks no path from the entry reaches)
// panics with errSSAWalk instead of recursing until the goroutine's stack
// overflows (fatal, which no recover catches); a long chain of such blocks
// that does reach a definition is walked without recursion.
func TestReadVarCycle(t *testing.T) {
	entry := func(reg int) *Value { return &Value{Op: OpLoadSlot, Reg: reg} }
	f := &Func{}
	e := f.newBlock(-1)
	e.sealed = true
	f.Entry = e
	var cyc [3]*Block
	for i := range cyc {
		cyc[i] = f.newBlock(i)
	}
	for i := range cyc {
		addEdge(cyc[i], cyc[(i+1)%len(cyc)])
		cyc[i].sealed = true
	}
	func() {
		defer func() {
			p := recover()
			err, ok := p.(error)
			if !ok || !errors.Is(err, errSSAWalk) {
				t.Fatalf("read in a cycle: panic %v, want errSSAWalk", p)
			}
		}()
		f.readVar(cyc[0], 5, entry)
		t.Fatal("read in a cycle returned")
	}()

	// A chain of 200000 blocks from the entry: every block gets the
	// entry's value, with no recursion.
	f = &Func{}
	e = f.newBlock(-1)
	e.sealed = true
	f.Entry = e
	prev := e
	for i := 0; i < 200000; i++ {
		b := f.newBlock(i)
		addEdge(prev, b)
		b.sealed = true
		prev = b
	}
	v := f.readVar(prev, 7, entry)
	if v.Op != OpLoadSlot || v.Reg != 7 {
		t.Fatalf("chain: %v", v)
	}
	for _, b := range f.Blocks[1:] {
		if b.defs[7] != v {
			t.Fatalf("chain: b%d does not record the definition", b.ID)
		}
	}
}
