// Package arm64 is an AArch64 (A64) machine-code encoder for the moejs JIT.
//
// The encoder (Asm) writes one 32-bit instruction per method into a byte
// buffer, with labels and PC-relative fixups resolved by Finish. Every
// emitted instruction is position independent once resolved: branches,
// ADR and jump-table entries are relative to the code itself, so the bytes
// can be copied to any 4-byte aligned address.
//
// The portable macro-assembler of internal/jit/masm is implemented on top
// of it (masm.go); engine templates should use that interface. The encoder
// is exported for the architecture-specific parts and for tests.
//
// The package is pure Go and builds on every GOOS/GOARCH; it only produces
// bytes. Executing them needs internal/jit/execmem.
package arm64

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Reg is a general-purpose register by hardware number. Register number 31
// is the zero register in most operand positions and the stack pointer in
// a few; the two are distinct values here (ZR, SP) and each instruction
// accepts only the one its encoding means.
type Reg uint8

// General-purpose registers.
const (
	X0 Reg = iota
	X1
	X2
	X3
	X4
	X5
	X6
	X7
	X8
	X9
	X10
	X11
	X12
	X13
	X14
	X15
	X16
	X17
	X18
	X19
	X20
	X21
	X22
	X23
	X24
	X25
	X26
	X27
	X28
	X29
	X30
	ZR // XZR / WZR (encoded as 31)
	SP // the stack pointer (encoded as 31)

	NoReg Reg = 0xFF
)

// LR is the link register.
const LR = X30

func (r Reg) String() string {
	switch {
	case r <= X30:
		return fmt.Sprintf("x%d", uint8(r))
	case r == ZR:
		return "xzr"
	case r == SP:
		return "sp"
	case r == NoReg:
		return "noreg"
	}
	return fmt.Sprintf("reg(%d)", uint8(r))
}

// VReg is a SIMD and floating-point register V0..V31.
type VReg uint8

func (v VReg) String() string { return fmt.Sprintf("v%d", uint8(v)) }

// Size is an operand width in bytes.
type Size uint8

// Operand widths.
const (
	S8  Size = 1
	S16 Size = 2
	S32 Size = 4
	S64 Size = 8
)

// Cond is an A64 condition code.
type Cond uint8

// Condition codes.
const (
	EQ Cond = 0x0 // Z
	NE Cond = 0x1
	HS Cond = 0x2 // C: unsigned >=
	LO Cond = 0x3 // !C: unsigned <
	MI Cond = 0x4 // N
	PL Cond = 0x5
	VS Cond = 0x6 // V
	VC Cond = 0x7
	HI Cond = 0x8 // C && !Z: unsigned >
	LS Cond = 0x9 // unsigned <=
	GE Cond = 0xA // N == V
	LT Cond = 0xB
	GT Cond = 0xC // !Z && N == V
	LE Cond = 0xD
	AL Cond = 0xE
	NV Cond = 0xF
)

var condNames = [16]string{"eq", "ne", "hs", "lo", "mi", "pl", "vs", "vc", "hi", "ls", "ge", "lt", "gt", "le", "al", "nv"}

func (c Cond) String() string { return condNames[c&15] }

// Invert returns the negated condition (not for AL, NV).
func (c Cond) Invert() Cond {
	if c >= AL {
		panic("arm64: inverting al/nv")
	}
	return c ^ 1
}

// Label is a position in the code, bound once with Bind. The zero Label is
// invalid; get labels from NewLabel.
type Label int32

// fixup kinds.
const (
	fixImm26   = iota // b, bl: word offset in bits 0..25
	fixImm19          // b.cond, cbz, cbnz: word offset in bits 5..23
	fixImm14          // tbz, tbnz: word offset in bits 5..18
	fixAdr            // adr: byte offset in immhi:immlo
	fixDiff32         // data word = target - base label
	fixMovPair        // movz, movk at at, at+4: imm16 halves of target - origin (int32)
)

type fixup struct {
	kind   uint8
	at     int32 // position of the instruction or data word
	origin int32 // fixMovPair: the position the offset is relative to
	label  Label
	base   Label // fixDiff32
}

// ErrRange is returned by Finish when a branch or ADR cannot reach its
// label.
var ErrRange = errors.New("arm64: branch out of range")

// Asm accumulates machine code.
type Asm struct {
	Code   []byte  // the code emitted so far
	labels []int32 // label-1 -> offset, -1 while unbound
	fixups []fixup
}

// New returns an empty assembler.
func New() *Asm { return &Asm{} }

// Reset empties the assembler for reuse, keeping its buffers.
func (a *Asm) Reset() {
	a.Code = a.Code[:0]
	a.labels = a.labels[:0]
	a.fixups = a.fixups[:0]
}

// Pos returns the current offset.
func (a *Asm) Pos() int { return len(a.Code) }

// NewLabel returns a fresh unbound label.
func (a *Asm) NewLabel() Label {
	a.labels = append(a.labels, -1)
	return Label(len(a.labels))
}

// Bind binds l to the current position. A label is bound once.
func (a *Asm) Bind(l Label) {
	a.checkLabel(l)
	if a.labels[l-1] >= 0 {
		panic(fmt.Sprintf("arm64: label %d bound twice", l))
	}
	a.labels[l-1] = int32(len(a.Code))
}

// Bound reports whether l is bound.
func (a *Asm) Bound(l Label) bool { a.checkLabel(l); return a.labels[l-1] >= 0 }

// Offset returns the offset l is bound at, or -1.
func (a *Asm) Offset(l Label) int { a.checkLabel(l); return int(a.labels[l-1]) }

func (a *Asm) checkLabel(l Label) {
	if l <= 0 || int(l) > len(a.labels) {
		panic(fmt.Sprintf("arm64: invalid label %d", l))
	}
}

// Reaches reports whether a branch with an imm field of `bits` bits (26,
// 19 or 14; word offsets) emitted at the current position reaches the
// bound label l. It is false for unbound labels.
func (a *Asm) Reaches(l Label, bits uint) bool {
	off := a.Offset(l)
	if off < 0 {
		return false
	}
	return fitsSigned(int64(off-len(a.Code))>>2, bits)
}

func fitsSigned(v int64, bits uint) bool {
	return v >= -(1<<(bits-1)) && v < 1<<(bits-1)
}

// Finish resolves every fixup and returns the code. The buffer is owned by
// the assembler until Reset.
func (a *Asm) Finish() ([]byte, error) {
	for _, f := range a.fixups {
		t := a.labels[f.label-1]
		if t < 0 {
			return nil, fmt.Errorf("arm64: label %d used but never bound", f.label)
		}
		w := a.word(int(f.at))
		d := int64(t - f.at)
		switch f.kind {
		case fixImm26:
			if !fitsSigned(d>>2, 26) {
				return nil, ErrRange
			}
			w |= uint32(d>>2) & (1<<26 - 1)
		case fixImm19:
			if !fitsSigned(d>>2, 19) {
				return nil, ErrRange
			}
			w |= (uint32(d>>2) & (1<<19 - 1)) << 5
		case fixImm14:
			if !fitsSigned(d>>2, 14) {
				return nil, ErrRange
			}
			w |= (uint32(d>>2) & (1<<14 - 1)) << 5
		case fixAdr:
			if !fitsSigned(d, 21) {
				return nil, ErrRange
			}
			w |= (uint32(d)&3)<<29 | (uint32(d>>2)&(1<<19-1))<<5
		case fixDiff32:
			b := a.labels[f.base-1]
			if b < 0 {
				return nil, fmt.Errorf("arm64: label %d used but never bound", f.base)
			}
			w = uint32(t - b)
		case fixMovPair:
			v := uint32(t - f.origin)
			w |= (v & 0xffff) << 5
			a.putWord(int(f.at)+4, a.word(int(f.at)+4)|(v>>16)<<5)
		}
		a.putWord(int(f.at), w)
	}
	return a.Code, nil
}

func (a *Asm) word(at int) uint32 { return binary.LittleEndian.Uint32(a.Code[at:]) }

func (a *Asm) putWord(at int, w uint32) { binary.LittleEndian.PutUint32(a.Code[at:], w) }

// Word emits one 32-bit little-endian word (an instruction or data).
func (a *Asm) Word(w uint32) { a.Code = binary.LittleEndian.AppendUint32(a.Code, w) }

// Bytes emits raw bytes (data; code positions stay 4-byte aligned only if
// the count is a multiple of 4).
func (a *Asm) Bytes(b ...byte) { a.Code = append(a.Code, b...) }

// Data64 emits a little-endian 64-bit word.
func (a *Asm) Data64(v uint64) { a.Code = binary.LittleEndian.AppendUint64(a.Code, v) }

// Data32Diff emits a 32-bit word l - base, resolved by Finish (jump-table
// entries).
func (a *Asm) Data32Diff(l, base Label) {
	a.checkLabel(l)
	a.checkLabel(base)
	a.fixups = append(a.fixups, fixup{kind: fixDiff32, at: int32(len(a.Code)), label: l, base: base})
	a.Word(0)
}

// branch emits w with a fixup of kind k to l.
func (a *Asm) branch(w uint32, k uint8, l Label) {
	a.checkLabel(l)
	a.fixups = append(a.fixups, fixup{kind: k, at: int32(len(a.Code)), label: l})
	a.Word(w)
}

// --- register operand checks ---

// rz returns the encoding of r in a field where 31 is the zero register.
func rz(r Reg) uint32 {
	if r <= ZR {
		return uint32(r) & 31
	}
	panic(fmt.Sprintf("arm64: %v not allowed here (general register or zr)", r))
}

// rsp returns the encoding of r in a field where 31 is the stack pointer.
func rsp(r Reg) uint32 {
	switch {
	case r <= X30:
		return uint32(r)
	case r == SP:
		return 31
	}
	panic(fmt.Sprintf("arm64: %v not allowed here (general register or sp)", r))
}

// rr returns the encoding of r in a field that takes X0..X30 only.
func rr(r Reg) uint32 {
	if r <= X30 {
		return uint32(r)
	}
	panic(fmt.Sprintf("arm64: %v not allowed here", r))
}

func vr(v VReg) uint32 {
	if v < 32 {
		return uint32(v)
	}
	panic(fmt.Sprintf("arm64: bad vector register %d", v))
}

// sf returns the sf bit (1 for 64-bit operations).
func sf(sz Size) uint32 {
	switch sz {
	case S32:
		return 0
	case S64:
		return 1
	}
	panic(fmt.Sprintf("arm64: size %d not allowed here", sz))
}
