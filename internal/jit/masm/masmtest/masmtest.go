// Package masmtest runs small masm programs on the host CPU, for the tests
// of the masm implementations and of code built on them.
//
// A program is entered through a trampoline (call_amd64.s, call_arm64.s)
// that loads every abstract register from a State, makes a machine call
// to the code and stores every register back. The code ends with
// masm.Ret (Build appends it). Hidden scratch registers are not part of
// the State.
//
// Programs that address memory get the address of a Go buffer in a
// register; keep the buffer alive (runtime.KeepAlive) until Run returns.
package masmtest

import (
	"errors"
	"testing"

	"github.com/MoeForge/moejs/internal/jit/execmem"
	"github.com/MoeForge/moejs/internal/jit/masm"
	"github.com/MoeForge/moejs/internal/jit/masm/arch"
)

// State is the register file seen by a program: R by abstract register
// number, F by float register number (float64 bits). Registers an
// implementation does not have are carried through unchanged.
//
// Reserved returns what the program left in registers masm must never
// write, which the trampoline loads with Canary0 and Canary1 before the
// call (amd64: BP, X15; arm64: X27, X29) and restores after it.
type State struct {
	R        [masm.NumRegs]uint64
	F        [masm.NumFRegs]uint64
	Reserved [2]uint64
}

// The values the trampoline puts in the reserved registers.
const (
	Canary0 = 0x5a5a00005a5a0001
	Canary1 = 0x5a5a00005a5a0002
)

// Supported reports whether programs can run here.
func Supported() bool { return trampoline && execmem.Available() }

// Prog is an executable program.
type Prog struct {
	Code  []byte
	Block *execmem.Block
	A     masm.Assembler
}

// Addr returns the address of byte off of the program.
func (p *Prog) Addr(off int) uintptr { return p.Block.Addr() + uintptr(off) }

// Assembler returns a fresh native assembler or skips the test.
func Assembler(t testing.TB) masm.Assembler {
	t.Helper()
	if !Supported() {
		t.Skip("masmtest: cannot run native code here")
	}
	a, err := arch.Native()
	if err != nil {
		t.Skip(err)
	}
	return a
}

// Build assembles emit followed by Ret and maps the code. The block is
// freed when the test ends.
func Build(t testing.TB, emit func(a masm.Assembler)) *Prog {
	t.Helper()
	a := Assembler(t)
	emit(a)
	a.Ret()
	return Load(t, a)
}

// Load finishes a and maps its code.
func Load(t testing.TB, a masm.Assembler) *Prog {
	t.Helper()
	p, err := LoadErr(t, a)
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	return p
}

// LoadErr is Load returning Finish's error instead of failing the test.
func LoadErr(t testing.TB, a masm.Assembler) (*Prog, error) {
	t.Helper()
	code, err := a.Finish()
	if err != nil {
		return nil, err
	}
	b, err := execmem.Alloc(code)
	if errors.Is(err, execmem.ErrUnavailable) {
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Free() })
	return &Prog{Code: append([]byte(nil), code...), Block: b, A: a}, nil
}

// Run executes the program with the registers in st and leaves the final
// registers there.
func (p *Prog) Run(st *State) { call(p.Block.Addr(), st) }

// RunAt executes from byte offset off of the program.
func (p *Prog) RunAt(off int, st *State) { call(p.Block.Addr()+uintptr(off), st) }
