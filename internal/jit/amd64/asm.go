// Package amd64 is an x86-64 machine-code encoder for the moejs JIT.
//
// The encoder (Asm) writes one instruction per method into a byte buffer,
// with labels and rel32/rel8 fixups resolved by Finish. Every emitted
// instruction is position independent once resolved: branches, calls,
// RIP-relative operands and jump-table entries are relative to the code
// itself, so the bytes can be copied to any address.
//
// The portable macro-assembler of internal/jit/masm is implemented on top
// of it (masm.go); engine templates should use that interface. The encoder
// is exported for the architecture-specific parts (trampoline checks,
// tests, disassembly helpers).
//
// The package is pure Go and builds on every GOOS/GOARCH; it only produces
// bytes. Executing them needs internal/jit/execmem.
package amd64

import (
	"errors"
	"fmt"
	"math"
)

// Reg is a general-purpose register by hardware number.
type Reg uint8

// General-purpose registers, in hardware order.
const (
	AX Reg = iota
	CX
	DX
	BX
	SP
	BP
	SI
	DI
	R8
	R9
	R10
	R11
	R12
	R13
	R14
	R15

	// NoReg marks an absent base or index register in a Mem.
	NoReg Reg = 0xFF
)

var regNames = [16]string{"rax", "rcx", "rdx", "rbx", "rsp", "rbp", "rsi", "rdi",
	"r8", "r9", "r10", "r11", "r12", "r13", "r14", "r15"}

// String returns the AT&T-style 64-bit name without the % sign.
func (r Reg) String() string {
	if r < 16 {
		return regNames[r]
	}
	if r == NoReg {
		return "noreg"
	}
	return fmt.Sprintf("reg(%d)", uint8(r))
}

// Xmm is an SSE register X0..X15.
type Xmm uint8

func (x Xmm) String() string { return fmt.Sprintf("xmm%d", uint8(x)) }

// Size is an operand width in bytes.
type Size uint8

// Operand widths.
const (
	S8  Size = 1
	S16 Size = 2
	S32 Size = 4
	S64 Size = 8
)

// Cond is an x86 condition code (the low nibble of Jcc/SETcc/CMOVcc).
type Cond uint8

// Condition codes.
const (
	CcO  Cond = 0x0 // overflow
	CcNO Cond = 0x1
	CcB  Cond = 0x2 // unsigned <, carry
	CcAE Cond = 0x3 // unsigned >=, no carry
	CcE  Cond = 0x4 // equal, zero
	CcNE Cond = 0x5
	CcBE Cond = 0x6 // unsigned <=
	CcA  Cond = 0x7 // unsigned >
	CcS  Cond = 0x8 // sign
	CcNS Cond = 0x9
	CcP  Cond = 0xA // parity (unordered after ucomisd)
	CcNP Cond = 0xB
	CcL  Cond = 0xC // signed <
	CcGE Cond = 0xD
	CcLE Cond = 0xE
	CcG  Cond = 0xF
)

// Invert returns the negated condition.
func (c Cond) Invert() Cond { return c ^ 1 }

var condNames = [16]string{"o", "no", "b", "ae", "e", "ne", "be", "a", "s", "ns", "p", "np", "l", "ge", "le", "g"}

func (c Cond) String() string { return condNames[c&15] }

// Alu selects a two-operand integer ALU operation. The value is the
// opcode's /digit in the immediate forms; the register forms are digit*8+1
// (r/m, r) and digit*8+3 (r, r/m).
type Alu uint8

// ALU operations.
const (
	AluAdd Alu = 0
	AluOr  Alu = 1
	AluAdc Alu = 2
	AluSbb Alu = 3
	AluAnd Alu = 4
	AluSub Alu = 5
	AluXor Alu = 6
	AluCmp Alu = 7
)

var aluNames = [8]string{"add", "or", "adc", "sbb", "and", "sub", "xor", "cmp"}

func (o Alu) String() string { return aluNames[o&7] }

// Shift selects a shift or rotate (the /digit of C1/D1/D3).
type Shift uint8

// Shifts and rotates.
const (
	Rol Shift = 0
	Ror Shift = 1
	Shl Shift = 4
	Shr Shift = 5
	Sar Shift = 7
)

func (s Shift) String() string {
	switch s {
	case Rol:
		return "rol"
	case Ror:
		return "ror"
	case Shl:
		return "shl"
	case Shr:
		return "shr"
	case Sar:
		return "sar"
	}
	return "shift?"
}

// Mem is a memory operand [Base + Index*Scale + Disp].
type Mem struct {
	Base  Reg   // NoReg is not supported (no absolute addressing)
	Index Reg   // NoReg for none; SP cannot be an index
	Scale uint8 // 1, 2, 4 or 8; ignored without an index
	Disp  int32
}

// M returns [base + disp].
func M(base Reg, disp int32) Mem { return Mem{Base: base, Index: NoReg, Scale: 1, Disp: disp} }

// MX returns [base + index*scale + disp].
func MX(base, index Reg, scale uint8, disp int32) Mem {
	return Mem{Base: base, Index: index, Scale: scale, Disp: disp}
}

// Label is a position in the code, bound once with Bind. The zero Label is
// invalid; get labels from NewLabel.
type Label int32

// fixup kinds.
const (
	fixRel32  = iota // int32 at at, relative to end
	fixRel8          // int8 at at, relative to end
	fixDiff32        // int32 at at = target - base label
)

type fixup struct {
	kind  uint8
	at    int32 // position of the field
	end   int32 // position the relative value is taken from
	label Label
	base  Label // fixDiff32
}

// ErrRange is returned by Finish when a rel8 branch cannot reach its label.
var ErrRange = errors.New("amd64: branch out of range")

// Asm accumulates machine code.
type Asm struct {
	B      []byte
	labels []int32 // label-1 -> offset, -1 while unbound
	fixups []fixup
}

// New returns an empty assembler.
func New() *Asm { return &Asm{} }

// Reset empties the assembler for reuse, keeping its buffers.
func (a *Asm) Reset() {
	a.B = a.B[:0]
	a.labels = a.labels[:0]
	a.fixups = a.fixups[:0]
}

// Pos returns the current offset.
func (a *Asm) Pos() int { return len(a.B) }

// NewLabel returns a fresh unbound label.
func (a *Asm) NewLabel() Label {
	a.labels = append(a.labels, -1)
	return Label(len(a.labels))
}

// Bind binds l to the current position. A label is bound once.
func (a *Asm) Bind(l Label) {
	a.checkLabel(l)
	if a.labels[l-1] >= 0 {
		panic(fmt.Sprintf("amd64: label %d bound twice", l))
	}
	a.labels[l-1] = int32(len(a.B))
}

// Bound reports whether l is bound.
func (a *Asm) Bound(l Label) bool { a.checkLabel(l); return a.labels[l-1] >= 0 }

// Offset returns the offset l is bound at, or -1.
func (a *Asm) Offset(l Label) int { a.checkLabel(l); return int(a.labels[l-1]) }

func (a *Asm) checkLabel(l Label) {
	if l <= 0 || int(l) > len(a.labels) {
		panic(fmt.Sprintf("amd64: invalid label %d", l))
	}
}

// Finish resolves every fixup and returns the code. The buffer is owned by
// the assembler until Reset.
func (a *Asm) Finish() ([]byte, error) {
	for _, f := range a.fixups {
		t := a.labels[f.label-1]
		if t < 0 {
			return nil, fmt.Errorf("amd64: label %d used but never bound", f.label)
		}
		switch f.kind {
		case fixRel32:
			put32(a.B[f.at:], int32(t-f.end))
		case fixRel8:
			d := t - f.end
			if d < -128 || d > 127 {
				return nil, ErrRange
			}
			a.B[f.at] = byte(int8(d))
		case fixDiff32:
			b := a.labels[f.base-1]
			if b < 0 {
				return nil, fmt.Errorf("amd64: label %d used but never bound", f.base)
			}
			put32(a.B[f.at:], t-b)
		}
	}
	return a.B, nil
}

func put32(b []byte, v int32) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
	b[3] = byte(v >> 24)
}

func (a *Asm) emit(bs ...byte) { a.B = append(a.B, bs...) }
func (a *Asm) emit1(b byte)    { a.B = append(a.B, b) }
func (a *Asm) imm8(v int8)     { a.B = append(a.B, byte(v)) }
func (a *Asm) imm16(v int16)   { a.B = append(a.B, byte(v), byte(v>>8)) }
func (a *Asm) imm32(v int32) {
	a.B = append(a.B, byte(v), byte(v>>8), byte(v>>16), byte(v>>24))
}
func (a *Asm) imm64(v uint64) {
	for i := 0; i < 8; i++ {
		a.B = append(a.B, byte(v>>(8*i)))
	}
}

// Fits8 reports whether v fits a sign-extended imm8.
func Fits8(v int64) bool { return v >= -128 && v <= 127 }

// Fits32 reports whether v fits a sign-extended imm32.
func Fits32(v int64) bool { return v >= math.MinInt32 && v <= math.MaxInt32 }

// --- prefixes and operands ---

const (
	pNone = 0
	p66   = 0x66
	pF2   = 0xF2
	pF3   = 0xF3
)

// rex emits a REX prefix if one is needed. force8 marks an 8-bit register
// operand whose number is 4..7 (SPL, BPL, SIL, DIL need an empty REX).
func (a *Asm) rex(w bool, reg, index, base byte, force bool) {
	r := byte(0x40)
	if w {
		r |= 8
	}
	if reg&8 != 0 {
		r |= 4
	}
	if index != byte(NoReg) && index&8 != 0 {
		r |= 2
	}
	if base != byte(NoReg) && base&8 != 0 {
		r |= 1
	}
	if r != 0x40 || force {
		a.emit1(r)
	}
}

func (m Mem) check() {
	if m.Base > R15 {
		panic("amd64: memory operand without a base register")
	}
	if m.Index != NoReg {
		if m.Index == SP {
			panic("amd64: rsp cannot be an index register")
		}
		if m.Index > R15 {
			panic("amd64: bad index register")
		}
		switch m.Scale {
		case 1, 2, 4, 8:
		default:
			panic(fmt.Sprintf("amd64: bad scale %d", m.Scale))
		}
	}
}

// opMem emits prefix, REX, opcode bytes and the ModRM/SIB/disp of m with
// reg in the ModRM reg field. force8 asks for a REX for byte registers.
func (a *Asm) opMem(pfx byte, w bool, op []byte, reg byte, m Mem, force8 bool) {
	m.check()
	if pfx != pNone {
		a.emit1(pfx)
	}
	idx := byte(NoReg)
	if m.Index != NoReg {
		idx = byte(m.Index)
	}
	a.rex(w, reg, idx, byte(m.Base), force8 && reg&8 == 0 && reg >= 4)
	a.emit(op...)
	a.modrmMem(reg, m)
}

func (a *Asm) modrmMem(reg byte, m Mem) {
	base := byte(m.Base) & 7
	var mod byte
	switch {
	case m.Disp == 0 && base != 5:
		mod = 0
	case Fits8(int64(m.Disp)):
		mod = 1
	default:
		mod = 2
	}
	if m.Index == NoReg && base != 4 {
		a.emit1(mod<<6 | (reg&7)<<3 | base)
	} else {
		a.emit1(mod<<6 | (reg&7)<<3 | 4)
		idx := byte(4) // none
		var ss byte
		if m.Index != NoReg {
			idx = byte(m.Index) & 7
			switch m.Scale {
			case 2:
				ss = 1
			case 4:
				ss = 2
			case 8:
				ss = 3
			}
		}
		a.emit1(ss<<6 | idx<<3 | base)
	}
	switch mod {
	case 1:
		a.imm8(int8(m.Disp))
	case 2:
		a.imm32(m.Disp)
	}
}

// opRR emits prefix, REX, opcode and a register-direct ModRM (reg, rm).
// forceRex asks for a REX prefix even when no bit is set (byte registers
// SPL, BPL, SIL, DIL); the caller decides when it is needed.
func (a *Asm) opRR(pfx byte, w bool, op []byte, reg, rm byte, forceRex bool) {
	if pfx != pNone {
		a.emit1(pfx)
	}
	a.rex(w, reg, byte(NoReg), rm, forceRex)
	a.emit(op...)
	a.emit1(3<<6 | (reg&7)<<3 | rm&7)
}

// opRip emits a RIP-relative operand for reg resolved to l. trail is the
// number of immediate bytes that follow the disp32.
func (a *Asm) opRip(pfx byte, w bool, op []byte, reg byte, l Label, trail int) {
	if pfx != pNone {
		a.emit1(pfx)
	}
	a.rex(w, reg, byte(NoReg), byte(NoReg), false)
	a.emit(op...)
	a.emit1((reg&7)<<3 | 5)
	at := int32(len(a.B))
	a.fixups = append(a.fixups, fixup{kind: fixRel32, at: at, end: at + 4 + int32(trail), label: l})
	a.imm32(0)
}

func (a *Asm) rel32(l Label) {
	a.checkLabel(l)
	at := int32(len(a.B))
	a.fixups = append(a.fixups, fixup{kind: fixRel32, at: at, end: at + 4, label: l})
	a.imm32(0)
}

func (a *Asm) rel8(l Label) {
	a.checkLabel(l)
	at := int32(len(a.B))
	a.fixups = append(a.fixups, fixup{kind: fixRel8, at: at, end: at + 1, label: l})
	a.emit1(0)
}

func wide(sz Size) bool {
	switch sz {
	case S32:
		return false
	case S64:
		return true
	}
	panic(fmt.Sprintf("amd64: size %d not allowed here", sz))
}

// sized emits the operand-size prefix for 16-bit and returns (w, opcode for
// 8-bit or wider) choices: op8 is used for S8, op otherwise.
func (a *Asm) sizePrefix(sz Size) (pfx byte, w bool) {
	switch sz {
	case S8, S32:
		return pNone, false
	case S16:
		return p66, false
	case S64:
		return pNone, true
	}
	panic(fmt.Sprintf("amd64: bad size %d", sz))
}
