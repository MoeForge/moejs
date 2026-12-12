package masm

// Assembler is the portable macro-assembler. See the package doc for the
// model (no shared flags, W32 results zero-extend, aliasing allowed,
// hidden scratch registers, deferred code, position independence).
//
// Conventions in the method docs: a, b are register operands, imm an
// immediate, m an Addr, l a Label. "wN" is the operand width. Unless a
// method says otherwise it accepts W32 and W64 only.
type Assembler interface {
	// --- information ---

	// Arch returns the GOARCH this assembler targets ("amd64", "arm64").
	Arch() string
	// Regs returns the general registers available for allocation, in
	// preference order (Frame and Ctx excluded).
	Regs() []Reg
	// FRegs returns the float registers available for allocation.
	FRegs() []FReg
	// HasReg / HasFReg report whether the register exists here.
	HasReg(r Reg) bool
	HasFReg(f FReg) bool

	// --- buffer and labels ---

	// Reset empties the assembler for reuse (labels, deferred code, bytes).
	Reset()
	// Pos returns the current code offset in bytes.
	Pos() int
	// NewLabel returns a fresh unbound label.
	NewLabel() Label
	// Bind binds l to the current position. Panics if l is already bound.
	Bind(l Label)
	// Bound reports whether l has been bound.
	Bound(l Label) bool
	// LabelOffset returns the byte offset l is bound at (-1 if unbound).
	// Offsets are final once Finish has succeeded.
	LabelOffset(l Label) int
	// Defer queues f to emit out-of-line code after the main body. Finish
	// runs queued functions in FIFO order, including those queued by
	// deferred functions, before resolving fixups. Deferred code is
	// ordinary code: it must end in a jump, return or exit.
	Defer(f func())
	// Align pads with no-op instructions to a multiple of n bytes (a
	// power of two, at most 64).
	Align(n int)
	// SetFarBranches makes every conditional branch emitted afterwards
	// reach the whole code buffer (arm64: an inverted short branch over an
	// unconditional one). Use it to retry after Finish returns ErrRange.
	SetFarBranches(on bool)
	// Finish emits the deferred code and the jump-table data, resolves
	// every fixup and returns the code. The slice stays owned by the
	// assembler until Reset. Errors: ErrRange, an ErrUnbound wrap.
	Finish() ([]byte, error)

	// --- moves ---

	// Move: dst = src (W32: low 32 bits, zero-extended).
	Move(sz Size, dst, src Reg)
	// MoveImm: dst = imm, all 64 bits. Any value; shortest encoding.
	MoveImm(dst Reg, imm int64)
	// MovePtr: dst = p. Use only for addresses that do not depend on a
	// realm (compiled code is shared by every realm running its template, so
	// no realm data is baked into it).
	MovePtr(dst Reg, p uintptr)
	// Extend: dst = src's low `from` bytes (W8, W16 or W32) sign- or
	// zero-extended to 64 bits.
	Extend(dst, src Reg, from Size, signed bool)
	// Swap exchanges two registers (64 bits).
	Swap(a, b Reg)

	// --- memory ---

	// Load: dst = [m], `sz` bytes (W8..W64), zero-extended to 64 bits.
	Load(sz Size, dst Reg, m Addr)
	// LoadSigned: dst = [m], `sz` bytes (W8, W16, W32), sign-extended to
	// 64 bits.
	LoadSigned(sz Size, dst Reg, m Addr)
	// Store: [m] = low `sz` bytes of src (W8..W64).
	Store(sz Size, m Addr, src Reg)
	// StoreImm: [m] = low `sz` bytes of imm (W8..W64; any imm).
	StoreImm(sz Size, m Addr, imm int64)
	// LoadPair: d0 = [m], d1 = [m+8] (64-bit words, a Value's pointer and
	// bits words). d0 != d1. The address is computed before either load,
	// so d0 or d1 may be m's base or index.
	LoadPair(d0, d1 Reg, m Addr)
	// StorePair: [m] = s0, [m+8] = s1 (64-bit words).
	StorePair(m Addr, s0, s1 Reg)
	// Copy16: the 16 bytes at src are copied to dst through a hidden
	// scratch (each 8-byte word is copied whole). Both addresses are
	// computed from the registers as they are before the copy.
	Copy16(dst, src Addr)
	// Lea: dst = the address of m (64 bits).
	Lea(dst Reg, m Addr)
	// LoadLabelAddr: dst = the absolute address of l in the copied code
	// (lea rip-relative / adr). Usable before l is bound.
	LoadLabelAddr(dst Reg, l Label)

	// --- integer arithmetic (dst = a op b; any aliasing) ---

	Add(sz Size, dst, a, b Reg)
	AddImm(sz Size, dst, a Reg, imm int64)
	Sub(sz Size, dst, a, b Reg) // dst = a - b
	SubImm(sz Size, dst, a Reg, imm int64)
	And(sz Size, dst, a, b Reg)
	AndImm(sz Size, dst, a Reg, imm int64)
	Or(sz Size, dst, a, b Reg)
	OrImm(sz Size, dst, a Reg, imm int64)
	Xor(sz Size, dst, a, b Reg)
	XorImm(sz Size, dst, a Reg, imm int64)
	// Mul: dst = low `sz` bits of a * b.
	Mul(sz Size, dst, a, b Reg)
	// Neg: dst = -a (two's complement, wraps).
	Neg(sz Size, dst, a Reg)
	// Not: dst = ^a.
	Not(sz Size, dst, a Reg)
	// Shl, Shr (logical), Sar (arithmetic): dst = a shifted by the count
	// register taken modulo the width (32 or 64), as JavaScript's shifts
	// on int32 want for W32.
	Shl(sz Size, dst, a, count Reg)
	Shr(sz Size, dst, a, count Reg)
	Sar(sz Size, dst, a, count Reg)
	// ShlImm, ShrImm, SarImm: shift by n, 0 <= n < width (panics else).
	ShlImm(sz Size, dst, a Reg, n uint8)
	ShrImm(sz Size, dst, a Reg, n uint8)
	SarImm(sz Size, dst, a Reg, n uint8)
	// BranchDivMod: signed truncating division. Branches to fail without
	// writing quot or rem when b == 0, or when a is the minimum value and
	// b == -1 (the quotient overflows). Otherwise quot = a / b and
	// rem = a - quot*b (sign of a), either may be NoReg. Clobbers R0 and
	// R1 (RetPtr, RetBits) unless they are quot or rem: callers must not
	// keep values there across it. quot and rem must differ.
	BranchDivMod(sz Size, quot, rem, a, b Reg, fail Label)

	// --- arithmetic with a branch on the result ---
	//
	// dst = a op b is always written, whether or not the branch is taken
	// (on overflow it holds the wrapped result). When the caller needs
	// the operands after an overflow, dst must not alias them.
	// rc may be Zero, NonZero, Signed, NotSigned, Overflow, NoOverflow
	// (Signed is the result's sign at the operation's width; Overflow is
	// signed overflow at that width).

	BranchAdd(sz Size, rc ResultCond, dst, a, b Reg, l Label)
	BranchAddImm(sz Size, rc ResultCond, dst, a Reg, imm int64, l Label)
	BranchSub(sz Size, rc ResultCond, dst, a, b Reg, l Label)
	BranchSubImm(sz Size, rc ResultCond, dst, a Reg, imm int64, l Label)
	// BranchNeg: dst = -a; Overflow means a was the minimum value.
	BranchNeg(sz Size, rc ResultCond, dst, a Reg, l Label)
	// BranchMul: dst = low bits of a * b; rc must be Overflow or
	// NoOverflow (the full signed product does not fit the width).
	BranchMul(sz Size, rc ResultCond, dst, a, b Reg, l Label)
	// BranchAddMemImm: [m] += imm (W32 or W64), then branch on rc of the
	// new value. The read-modify-write is not atomic. Use it for fuel and
	// hotness counters.
	BranchAddMemImm(sz Size, rc ResultCond, m Addr, imm int64, l Label)

	// --- compare and test ---

	// Jump: unconditional branch to l.
	Jump(l Label)
	// BranchCmp branches to l when a c b at width sz.
	BranchCmp(c Cond, sz Size, a, b Reg, l Label)
	// BranchCmpImm branches when a c imm (imm is truncated to the width
	// for W32, as described in the package doc).
	BranchCmpImm(c Cond, sz Size, a Reg, imm int64, l Label)
	// BranchCmpMem branches when [m] c b.
	BranchCmpMem(c Cond, sz Size, m Addr, b Reg, l Label)
	// BranchCmpMemImm branches when [m] c imm. Also accepts W8 and W16,
	// with the memory value and imm zero-extended: then only Eq, Ne and
	// the unsigned conditions are allowed.
	BranchCmpMemImm(c Cond, sz Size, m Addr, imm int64, l Label)
	// BranchTest branches when (a & b) satisfies rc (Zero, NonZero,
	// Signed, NotSigned).
	BranchTest(rc ResultCond, sz Size, a, b Reg, l Label)
	// BranchTestImm branches when (a & imm) satisfies rc.
	BranchTestImm(rc ResultCond, sz Size, a Reg, imm int64, l Label)
	// BranchTestMemImm branches when ([m] & imm) satisfies rc; W8..W64.
	BranchTestMemImm(rc ResultCond, sz Size, m Addr, imm int64, l Label)
	// BranchBit branches when bit n (0..63) of a is set (set) or clear.
	BranchBit(a Reg, n uint8, set bool, l Label)
	// Set: dst = 1 if a c b else 0 (64 bits).
	Set(c Cond, sz Size, dst, a, b Reg)
	// SetImm: dst = 1 if a c imm else 0.
	SetImm(c Cond, sz Size, dst, a Reg, imm int64)
	// Select: dst = (a c b) ? t : f, 64 bits, any aliasing.
	Select(c Cond, sz Size, dst, a, b, t, f Reg)

	// --- control ---

	// JumpReg jumps to the address in r.
	JumpReg(r Reg)
	// JumpMem jumps to the address stored at m (64-bit word).
	JumpMem(m Addr)
	// JumpTable jumps to targets[index] when index (64 bits, unsigned) is
	// below len(targets), else to dflt. The table is position independent
	// data placed after the deferred code.
	JumpTable(index Reg, targets []Label, dflt Label)
	// Call / CallReg are machine calls: amd64 pushes the return address
	// below SP (8 bytes of Go stack, back at Ret), arm64 writes the link
	// register X30. Native code entered by a NOFRAME trampoline keeps its
	// way back to Go in X30 on arm64, so it must save X30 before a Call
	// and restore it before its final Ret; on amd64 the pushes must be
	// balanced before any exit to Go. Prefer jumps with a stored return
	// address (LoadLabelAddr) for JS calls.
	Call(l Label)
	CallReg(r Reg)
	// Ret returns through the machine return address (amd64: pops it from
	// SP; arm64: branches to X30).
	Ret()
	// SaveReturnAddress stores the machine return address of the current
	// machine call to the 8-byte slot m (arm64: str x30), and
	// RestoreReturnAddress reloads it (ldr x30). On amd64 the return
	// address lives on the machine stack, so both emit nothing and m is
	// never touched. Code that makes machine Calls brackets them with the
	// pair so that its own Ret still works on arm64.
	SaveReturnAddress(m Addr)
	RestoreReturnAddress(m Addr)
	// Trap emits an instruction that faults (ud2 / brk), for unreachable
	// code.
	Trap()
	// Nop emits one no-op instruction.
	Nop()

	// --- floating point (float64; dst = a op b; any aliasing) ---

	MoveDouble(dst, src FReg)
	// MoveDoubleImm: dst = v, bit exact (including -0 and NaN payloads).
	MoveDoubleImm(dst FReg, v float64)
	// MoveBitsToDouble: dst = the float64 with the bits of src.
	MoveBitsToDouble(dst FReg, src Reg)
	// MoveDoubleToBits: dst = the bits of src.
	MoveDoubleToBits(dst Reg, src FReg)
	LoadDouble(dst FReg, m Addr)
	StoreDouble(m Addr, src FReg)
	// AddDouble .. DivDouble and SqrtDouble round to nearest even. A NaN
	// result's payload is the hardware's: an input NaN propagates
	// (quieted); an invalid operation gives the default NaN, which is
	// 0xFFF8000000000000 on amd64 and 0x7FF8000000000000 on arm64.
	// Canonicalize before boxing a result as a Value when it matters.
	AddDouble(dst, a, b FReg)
	SubDouble(dst, a, b FReg)
	MulDouble(dst, a, b FReg)
	DivDouble(dst, a, b FReg)
	SqrtDouble(dst, a FReg)
	// NegDouble flips the sign bit (also of NaN and zero); AbsDouble
	// clears it.
	NegDouble(dst, a FReg)
	AbsDouble(dst, a FReg)
	// BranchDouble branches to l when a c b (see FCond for NaN).
	BranchDouble(c FCond, a, b FReg, l Label)
	// SetDouble: dst = 1 if a c b else 0.
	SetDouble(c FCond, dst Reg, a, b FReg)
	// ConvertInt32ToDouble: dst = float64(int32(low 32 bits of src)).
	ConvertInt32ToDouble(dst FReg, src Reg)
	// ConvertUint32ToDouble: dst = float64(uint32(low 32 bits of src)).
	ConvertUint32ToDouble(dst FReg, src Reg)
	// ConvertInt64ToDouble: dst = float64(int64(src)), rounded to nearest.
	ConvertInt64ToDouble(dst FReg, src Reg)
	// BranchConvertDoubleToInt32: if src is exactly an int32 value, dst =
	// that value (zero-extended to 64 bits); otherwise branch to fail
	// (fractions, out of range, NaN, infinities), with dst unchanged.
	// With negZeroFails, -0 also branches to fail; else -0 gives 0.
	BranchConvertDoubleToInt32(dst Reg, src FReg, fail Label, negZeroFails bool)
	// BranchTruncateDoubleToInt32: dst = ToInt32(src) (ECMAScript: the
	// truncated value modulo 2^32, as int32, zero-extended to 64 bits).
	// Branches to fail with dst unchanged when src is infinite or
	// |src| >= 2^63, and may do so for NaN (amd64 does; arm64 yields
	// ToInt32(NaN) = 0). The slow path computes ToInt32 in Go.
	BranchTruncateDoubleToInt32(dst Reg, src FReg, fail Label)
}
