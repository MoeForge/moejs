// Package masm is the portable macro-assembler of the moejs JIT.
//
// Templates (engine/jit_*.go) and the D optimizer (internal/jit/opt) are
// written once against the Assembler interface; internal/jit/amd64 and
// internal/jit/arm64 implement it. Get an implementation with
// masm/arch.New(goarch) or arch.Native().
//
// # Model
//
// The assembler emits straight-line code into a buffer. Every operation
// below is a complete unit: it reads its operands and writes its results,
// and nothing else is observable afterwards. In particular there is no
// shared condition-flag state: conditions are consumed only by the fused
// compare-and-branch, test-and-branch, arithmetic-and-branch, Set and
// Select operations. Any operation may clobber the hardware flags.
//
// Operations take a Size where the width matters. W32 operations read the
// low 32 bits of their register operands and write a 32-bit result
// zero-extended to 64 bits (the destination's upper half becomes zero) on
// both architectures. W64 operations use the full registers. Loads and
// stores also accept W8 and W16.
//
// Three-operand forms (dst = a op b) allow any aliasing between dst, a and
// b; the implementation inserts moves through its hidden scratch registers
// where the hardware form is two-operand.
//
// Immediates are int64. A W32 operation uses the low 32 bits of its
// immediate (so 0xFFFFFFFF and -1 are the same W32 immediate). W64
// operations accept every 64-bit value; the implementation picks the
// shortest encoding or materializes the constant in a hidden scratch.
//
// Memory operands are Addr values: [Base + Index*Scale + Disp] with a 32-bit
// signed displacement and scale 1, 2, 4 or 8 (Index NoReg for none). Every
// combination is accepted on both architectures; where the hardware cannot
// encode it directly (arm64 offset ranges, index plus displacement), the
// implementation computes the address in a hidden scratch first. Accesses
// need no particular alignment, but 16-byte Values are 8-byte aligned in
// the engine, and LoadPair/StorePair are single instructions on arm64 only
// for 8-byte aligned addresses (they work unaligned, but slower).
//
// # Registers
//
// Reg names an abstract general-purpose register and FReg a floating-point
// register. R0..R8 and F0..F13 exist on every architecture; Frame and Ctx
// are fixed roles (the JS frame base and the session context, never
// allocated to anything else). Some architectures have more registers
// (arm64: R9..R21, F14..F29); GeneralRegs and FloatRegs list what one
// implementation offers for allocation. Using a register an implementation
// does not have panics at emission time.
//
// Each implementation also keeps hidden scratch registers that no Reg
// names (amd64: R10, R11, X14; arm64: X16, X17, V30, V31). They are
// clobbered by any operation and never carry a value from one operation to
// the next. Registers the Go runtime owns are never named either (amd64:
// SP, BP, R14 = g, X15; arm64: SP, R18, R28 = g, R29 = FP, R30 = LR; the
// operations below never write them except as documented for Call).
//
// RetPtr:RetBits is the pair a compiled JS function returns its Value in
// (pointer word, bits word). Arg0..Arg3 are suggestions for helper
// conventions; the engine (engine/jit_calls.go) owns the native calling
// convention.
//
// Register mapping (abstract -> hardware):
//
//	          amd64   arm64
//	R0        AX      X0     RetPtr
//	R1        DX      X1     RetBits
//	R2        CX      X2     Arg0
//	R3        BX      X3     Arg1
//	R4        SI      X4     Arg2
//	R5        DI      X5     Arg3
//	R6        R8      X6
//	R7        R9      X7
//	R8        R15     X8
//	Frame     R12     X19
//	Ctx       R13     X20
//	R9..R21   -       X9..X15, X21..X26 (arm64 only)
//	F0..F13   X0..X13 V0..V13
//	F14..F29  -       V14..V29 (arm64 only)
//
// # Labels and code layout
//
// NewLabel makes a label, Bind places it at the current position (once).
// Branches may target labels bound before or after them. Defer queues a
// function that emits out-of-line code (slow paths, exits) after the main
// body; Finish runs every queued function (and those they queue) in order,
// then resolves the fixups. LabelOffset reports a bound label's byte
// offset; offsets are final once Finish has succeeded (use them for the
// baseline pc map, resume tables and entry points).
//
// All emitted code is position independent: branches, LoadLabelAddr and
// jump tables are relative, so the bytes can be copied anywhere.
//
// Finish returns ErrRange when a short-form branch cannot reach its label
// (arm64 conditional branches reach +-1 MiB, test-bit branches +-32 KiB,
// LoadLabelAddr +-1 MiB). Recompile with SetFarBranches(true), which makes
// every forward conditional branch an inverted short branch over an
// unconditional one (amd64 has no such limit and ignores it).
//
// # Errors
//
// Invalid operands (an unknown register, a bad scale, a label from another
// assembler, binding a label twice) are programming errors and panic.
// Finish returns an error for unbound labels and out-of-range branches.
package masm

import (
	"errors"
	"fmt"
)

// Reg is an abstract general-purpose register.
type Reg uint8

// The general-purpose registers. R0..R8, Frame and Ctx exist everywhere.
const (
	R0 Reg = iota
	R1
	R2
	R3
	R4
	R5
	R6
	R7
	R8
	Frame // JS frame base: register i of the current frame is at Frame + 16*i
	Ctx   // session context
	R9    // arm64 only from here on
	R10
	R11
	R12
	R13
	R14
	R15
	R16
	R17
	R18
	R19
	R20
	R21
	NumRegs // number of abstract register names

	NoReg Reg = 0xFF // no index register in an Addr
)

// Register roles.
const (
	RetPtr  = R0 // pointer word of a returned Value
	RetBits = R1 // bits word of a returned Value
	Arg0    = R2
	Arg1    = R3
	Arg2    = R4
	Arg3    = R5
)

// CommonRegs are the general registers every implementation has, Frame and
// Ctx excluded.
var CommonRegs = []Reg{R0, R1, R2, R3, R4, R5, R6, R7, R8}

func (r Reg) String() string {
	switch {
	case r <= R8:
		return fmt.Sprintf("r%d", uint8(r))
	case r == Frame:
		return "frame"
	case r == Ctx:
		return "ctx"
	case r < NumRegs:
		return fmt.Sprintf("r%d", uint8(r)-2)
	case r == NoReg:
		return "noreg"
	}
	return fmt.Sprintf("reg(%d)", uint8(r))
}

// FReg is an abstract floating-point register holding a float64.
type FReg uint8

// Floating-point registers. F0..F13 exist everywhere; F14..F29 on arm64.
const (
	F0 FReg = iota
	F1
	F2
	F3
	F4
	F5
	F6
	F7
	F8
	F9
	F10
	F11
	F12
	F13
	F14 // arm64 only from here on
	F15
	F16
	F17
	F18
	F19
	F20
	F21
	F22
	F23
	F24
	F25
	F26
	F27
	F28
	F29
	NumFRegs
)

// CommonFRegs are the float registers every implementation has.
var CommonFRegs = []FReg{F0, F1, F2, F3, F4, F5, F6, F7, F8, F9, F10, F11, F12, F13}

func (f FReg) String() string { return fmt.Sprintf("f%d", uint8(f)) }

// Size is an operand width.
type Size uint8

// Operand widths in bytes.
const (
	W8  Size = 1
	W16 Size = 2
	W32 Size = 4
	W64 Size = 8
)

func (s Size) String() string { return fmt.Sprintf("w%d", 8*int(s)) }

// Addr is a memory operand [Base + Index*Scale + Disp].
type Addr struct {
	Base  Reg
	Index Reg   // NoReg for none
	Scale uint8 // 1, 2, 4 or 8 (ignored without Index)
	Disp  int32
}

// Mem returns [base + disp].
func Mem(base Reg, disp int32) Addr { return Addr{Base: base, Index: NoReg, Scale: 1, Disp: disp} }

// MemIdx returns [base + index*scale + disp].
func MemIdx(base, index Reg, scale uint8, disp int32) Addr {
	return Addr{Base: base, Index: index, Scale: scale, Disp: disp}
}

// Slot returns the address of word w (0 = pointer word, 1 = bits word) of
// JS register i of the current frame: [Frame + 16*i + 8*w].
func Slot(i int, w int) Addr { return Mem(Frame, int32(16*i+8*w)) }

// Offset returns a copy of a with disp added to its displacement.
func (a Addr) Offset(disp int32) Addr { a.Disp += disp; return a }

func (a Addr) String() string {
	if a.Index == NoReg {
		return fmt.Sprintf("[%v%+d]", a.Base, a.Disp)
	}
	return fmt.Sprintf("[%v+%v*%d%+d]", a.Base, a.Index, a.Scale, a.Disp)
}

// Label is a code position. The zero Label is invalid.
type Label int32

// Cond is an integer comparison: BranchCmp(c, a, b) branches when a c b.
type Cond uint8

// Integer comparisons.
const (
	Eq      Cond = iota // a == b
	Ne                  // a != b
	Lt                  // signed a < b
	Ge                  // signed a >= b
	Le                  // signed a <= b
	Gt                  // signed a > b
	Below               // unsigned a < b
	AboveEq             // unsigned a >= b
	BelowEq             // unsigned a <= b
	Above               // unsigned a > b
	numConds
)

var condNames = [...]string{"eq", "ne", "lt", "ge", "le", "gt", "below", "aboveeq", "beloweq", "above"}

func (c Cond) String() string {
	if c < numConds {
		return condNames[c]
	}
	return fmt.Sprintf("cond(%d)", uint8(c))
}

// Invert returns the negation of c.
func (c Cond) Invert() Cond { return c ^ 1 }

// Swap returns the condition c' with (a c b) == (b c' a).
func (c Cond) Swap() Cond {
	switch c {
	case Lt:
		return Gt
	case Gt:
		return Lt
	case Le:
		return Ge
	case Ge:
		return Le
	case Below:
		return Above
	case Above:
		return Below
	case BelowEq:
		return AboveEq
	case AboveEq:
		return BelowEq
	}
	return c
}

// Eval computes the condition on 64-bit values a and b (as the hardware
// does for a W64 compare). It is the reference semantics for the tests.
func (c Cond) Eval(a, b uint64) bool {
	switch c {
	case Eq:
		return a == b
	case Ne:
		return a != b
	case Lt:
		return int64(a) < int64(b)
	case Ge:
		return int64(a) >= int64(b)
	case Le:
		return int64(a) <= int64(b)
	case Gt:
		return int64(a) > int64(b)
	case Below:
		return a < b
	case AboveEq:
		return a >= b
	case BelowEq:
		return a <= b
	case Above:
		return a > b
	}
	panic("masm: bad Cond")
}

// ResultCond is a condition on the result of an operation: a test
// (a & mask) or an arithmetic result.
type ResultCond uint8

// Result conditions.
const (
	Zero       ResultCond = iota // result == 0
	NonZero                      // result != 0
	Signed                       // the result's top bit (of its width) is set
	NotSigned                    // the result's top bit is clear
	Overflow                     // signed overflow (arithmetic only)
	NoOverflow                   // no signed overflow (arithmetic only)
	numResultConds
)

var resultCondNames = [...]string{"zero", "nonzero", "signed", "notsigned", "overflow", "nooverflow"}

func (c ResultCond) String() string {
	if c < numResultConds {
		return resultCondNames[c]
	}
	return fmt.Sprintf("resultcond(%d)", uint8(c))
}

// Invert returns the negation of c.
func (c ResultCond) Invert() ResultCond { return c ^ 1 }

// FCond is a float64 comparison with explicit NaN behaviour:
// BranchDouble(c, a, b) branches when a c b. The ordered conditions are
// false when either operand is NaN; the ...OrUnordered conditions are true.
// -0 and +0 compare equal.
type FCond uint8

// Float comparisons. Each condition and its Invert are adjacent.
const (
	FEq            FCond = iota // ordered and a == b
	FNeOrUnordered              // a != b or unordered (the negation of FEq)
	FLt                         // ordered and a < b
	FGeOrUnordered              // !(a < b)
	FLe                         // ordered and a <= b
	FGtOrUnordered              // !(a <= b)
	FGt                         // ordered and a > b
	FLeOrUnordered              // !(a > b)
	FGe                         // ordered and a >= b
	FLtOrUnordered              // !(a >= b)
	FNe                         // ordered and a != b
	FEqOrUnordered              // a == b or unordered
	FOrdered                    // neither is NaN
	FUnordered                  // at least one is NaN
	numFConds
)

var fcondNames = [...]string{"feq", "fne|u", "flt", "fge|u", "fle", "fgt|u", "fgt", "fle|u", "fge", "flt|u", "fne", "feq|u", "ford", "funord"}

func (c FCond) String() string {
	if c < numFConds {
		return fcondNames[c]
	}
	return fmt.Sprintf("fcond(%d)", uint8(c))
}

// Invert returns the negation of c (NaN cases included).
func (c FCond) Invert() FCond { return c ^ 1 }

// Eval is the reference semantics of c.
func (c FCond) Eval(a, b float64) bool {
	unord := a != a || b != b
	switch c {
	case FEq:
		return !unord && a == b
	case FNeOrUnordered:
		return unord || a != b
	case FLt:
		return !unord && a < b
	case FGeOrUnordered:
		return unord || a >= b
	case FLe:
		return !unord && a <= b
	case FGtOrUnordered:
		return unord || a > b
	case FGt:
		return !unord && a > b
	case FLeOrUnordered:
		return unord || a <= b
	case FGe:
		return !unord && a >= b
	case FLtOrUnordered:
		return unord || a < b
	case FNe:
		return !unord && a != b
	case FEqOrUnordered:
		return unord || a == b
	case FOrdered:
		return !unord
	case FUnordered:
		return unord
	}
	panic("masm: bad FCond")
}

// ErrRange is returned by Finish when a short branch or label address
// cannot reach its target; retry with SetFarBranches(true).
var ErrRange = errors.New("masm: branch target out of range")

// ErrUnbound is wrapped by Finish when a label was used but never bound.
var ErrUnbound = errors.New("masm: label used but never bound")
