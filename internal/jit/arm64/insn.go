package arm64

import (
	"fmt"
	"math"
	"math/bits"
)

// Every method below emits exactly one 32-bit instruction unless its doc
// says otherwise. Width-taking methods accept S32 or S64; 32-bit (W)
// results zero-extend into the 64-bit register, as the hardware does.
// Register fields follow the hardware: where the encoding means the zero
// register for 31 the method accepts ZR, where it means the stack pointer
// it accepts SP, and it panics on the other.

// --- add and subtract ---

// AddSubOp selects ADD, ADDS, SUB or SUBS (the op:S bits).
type AddSubOp uint32

// Add/subtract operations.
const (
	OpAdd  AddSubOp = 0
	OpAdds AddSubOp = 1
	OpSub  AddSubOp = 2
	OpSubs AddSubOp = 3
)

var addSubNames = [4]string{"add", "adds", "sub", "subs"}

func (o AddSubOp) String() string { return addSubNames[o&3] }

func (o AddSubOp) bits() uint32 { return uint32(o&3) << 29 }

// setsFlags reports whether o writes NZCV (then Rd is the zero register
// for 31 instead of SP).
func (o AddSubOp) setsFlags() bool { return o&1 != 0 }

// AddSubImm: d = n op imm, imm < 4096, optionally shifted left by 12
// (ADD/SUB immediate). n may be SP; d may be SP unless o sets flags (then
// ZR: CMP and CMN).
func (a *Asm) AddSubImm(o AddSubOp, sz Size, d, n Reg, imm uint32, lsl12 bool) {
	if imm >= 4096 {
		panic(fmt.Sprintf("arm64: add/sub immediate %#x", imm))
	}
	w := sf(sz)<<31 | o.bits() | 0x11000000 | imm<<10 | rsp(n)<<5
	if lsl12 {
		w |= 1 << 22
	}
	if o.setsFlags() {
		w |= rz(d)
	} else {
		w |= rsp(d)
	}
	a.Word(w)
}

// AddSubImmOK reports whether v is an ADD/SUB immediate: v < 4096, or a
// multiple of 4096 below 2^24. It returns the imm12 field and the shift.
func AddSubImmOK(v uint64) (imm uint32, lsl12, ok bool) {
	switch {
	case v < 4096:
		return uint32(v), false, true
	case v&0xfff == 0 && v < 1<<24:
		return uint32(v >> 12), true, true
	}
	return 0, false, false
}

// Shift is the shift of a shifted-register operand.
type Shift uint32

// Shifts.
const (
	LSL Shift = 0
	LSR Shift = 1
	ASR Shift = 2
	ROR Shift = 3 // logical operations only
)

var shiftNames = [4]string{"lsl", "lsr", "asr", "ror"}

func (s Shift) String() string { return shiftNames[s&3] }

func checkAmount(sz Size, amount uint8) uint32 {
	if uint(amount) >= 8*uint(sz) {
		panic(fmt.Sprintf("arm64: shift amount %d at %d bits", amount, 8*sz))
	}
	return uint32(amount)
}

// AddSubReg: d = n op (m shift amount) (shifted register; ROR not
// allowed). All three are general registers or ZR.
func (a *Asm) AddSubReg(o AddSubOp, sz Size, d, n, m Reg, sh Shift, amount uint8) {
	if sh == ROR {
		panic("arm64: ror in add/sub")
	}
	a.Word(sf(sz)<<31 | o.bits() | 0x0B000000 | uint32(sh)<<22 | rz(m)<<16 | checkAmount(sz, amount)<<10 | rz(n)<<5 | rz(d))
}

// Extend is the extension of an extended-register operand or a register
// offset.
type Extend uint32

// Extensions.
const (
	UXTB Extend = 0
	UXTH Extend = 1
	UXTW Extend = 2
	UXTX Extend = 3 // LSL in register offsets
	SXTB Extend = 4
	SXTH Extend = 5
	SXTW Extend = 6
	SXTX Extend = 7
)

var extNames = [8]string{"uxtb", "uxth", "uxtw", "uxtx", "sxtb", "sxth", "sxtw", "sxtx"}

func (e Extend) String() string { return extNames[e&7] }

// AddSubExt: d = n op (extend(m) << amount), amount 0..4 (extended
// register). n may be SP; d may be SP unless o sets flags. m is read as a
// W register for the B, H and W extensions.
func (a *Asm) AddSubExt(o AddSubOp, sz Size, d, n, m Reg, ext Extend, amount uint8) {
	if amount > 4 {
		panic(fmt.Sprintf("arm64: extend amount %d", amount))
	}
	w := sf(sz)<<31 | o.bits() | 0x0B200000 | rz(m)<<16 | uint32(ext&7)<<13 | uint32(amount)<<10 | rsp(n)<<5
	if o.setsFlags() {
		w |= rz(d)
	} else {
		w |= rsp(d)
	}
	a.Word(w)
}

// Cmp: flags of n - m (SUBS ZR, n, m).
func (a *Asm) Cmp(sz Size, n, m Reg) { a.AddSubReg(OpSubs, sz, ZR, n, m, LSL, 0) }

// Neg: d = -m (SUB d, ZR, m).
func (a *Asm) Neg(sz Size, d, m Reg) { a.AddSubReg(OpSub, sz, d, ZR, m, LSL, 0) }

// Negs: d = -m, setting flags (V when m is the minimum value).
func (a *Asm) Negs(sz Size, d, m Reg) { a.AddSubReg(OpSubs, sz, d, ZR, m, LSL, 0) }

// --- logical ---

// LogicOp selects a logical operation (opc and N bits of the shifted
// register form; the immediate form has no N, so the inverted ones are
// register-only).
type LogicOp uint32

// Logical operations.
const (
	OpAnd  LogicOp = 0
	OpBic  LogicOp = 1 // and not
	OpOrr  LogicOp = 2
	OpOrn  LogicOp = 3
	OpEor  LogicOp = 4
	OpEon  LogicOp = 5
	OpAnds LogicOp = 6
	OpBics LogicOp = 7
)

var logicNames = [8]string{"and", "bic", "orr", "orn", "eor", "eon", "ands", "bics"}

func (o LogicOp) String() string { return logicNames[o&7] }

// LogicReg: d = n op (m shift amount) (shifted register). All are general
// registers or ZR.
func (a *Asm) LogicReg(o LogicOp, sz Size, d, n, m Reg, sh Shift, amount uint8) {
	opc := uint32(o>>1) & 3
	nb := uint32(o) & 1
	a.Word(sf(sz)<<31 | opc<<29 | 0x0A000000 | uint32(sh&3)<<22 | nb<<21 | rz(m)<<16 | checkAmount(sz, amount)<<10 | rz(n)<<5 | rz(d))
}

// LogicImm: d = n op imm for AND, ORR, EOR and ANDS, imm a logical
// immediate of width sz (see EncodeLogical; panics otherwise). d may be SP
// except for ANDS (then ZR: TST).
func (a *Asm) LogicImm(o LogicOp, sz Size, d, n Reg, imm uint64) {
	if o&1 != 0 {
		panic(fmt.Sprintf("arm64: %v has no immediate form", o))
	}
	enc, ok := EncodeLogical(sz, imm)
	if !ok {
		panic(fmt.Sprintf("arm64: %#x is not a %d-bit logical immediate", imm, 8*sz))
	}
	opc := uint32(o>>1) & 3
	w := sf(sz)<<31 | opc<<29 | 0x12000000 | enc<<10 | rz(n)<<5
	if o == OpAnds {
		w |= rz(d)
	} else {
		w |= rsp(d)
	}
	a.Word(w)
}

// EncodeLogical returns the N:immr:imms field (N<<12 | immr<<6 | imms) of
// v as a logical immediate of width sz (the low 32 bits of v for S32), or
// false when v is not one: a rotated run of ones replicated over the
// register (all zeros and all ones are not).
func EncodeLogical(sz Size, v uint64) (uint32, bool) {
	if sz == S32 {
		v = uint64(uint32(v))
		v |= v << 32
	} else if sz != S64 {
		panic("arm64: logical immediate size")
	}
	if v == 0 || v == ^uint64(0) {
		return 0, false
	}
	e := uint(64) // the smallest element size v is a replication of
	for e > 2 {
		h := e / 2
		m := uint64(1)<<h - 1
		if v&m != (v>>h)&m {
			break
		}
		e = h
	}
	mask := ^uint64(0)
	if e < 64 {
		mask = 1<<e - 1
	}
	elem := v & mask
	rol1 := (elem<<1 | elem>>(e-1)) & mask
	starts := elem &^ rol1 // ones whose lower neighbour is zero
	if bits.OnesCount64(starts) != 1 {
		return 0, false
	}
	s := uint(bits.TrailingZeros64(starts))
	k := uint32(bits.OnesCount64(elem))
	immr := uint32((e - s) % e)
	if e == 64 {
		return 1<<12 | immr<<6 | (k - 1), true
	}
	return immr<<6 | (uint32(^(e*2-1))&0x3f | (k - 1)), true
}

// DecodeLogical is the inverse of EncodeLogical (the hardware's
// DecodeBitMasks for a valid field), for tests.
func DecodeLogical(sz Size, enc uint32) uint64 {
	n := enc >> 12 & 1
	immr := uint(enc >> 6 & 0x3f)
	imms := enc & 0x3f
	l := bits.Len32(n<<6 | (^imms & 0x3f)) // log2 of the element size + 1
	e := uint(1) << (l - 1)
	k := uint(imms)&(e-1) + 1
	elem := uint64(1)<<k - 1
	if k == 64 {
		elem = ^uint64(0)
	}
	mask := ^uint64(0)
	if e < 64 {
		mask = 1<<e - 1
	}
	r := immr & (e - 1)
	elem = (elem>>r | elem<<(e-r)) & mask
	v := uint64(0)
	for i := uint(0); i < 64; i += e {
		v |= elem << i
	}
	if sz == S32 {
		v = uint64(uint32(v))
	}
	return v
}

// Mov: d = m (ORR d, ZR, m). S32 zero-extends.
func (a *Asm) Mov(sz Size, d, m Reg) { a.LogicReg(OpOrr, sz, d, ZR, m, LSL, 0) }

// MovSP: d = n where either may be SP (ADD d, n, #0).
func (a *Asm) MovSP(d, n Reg) { a.AddSubImm(OpAdd, S64, d, n, 0, false) }

// Mvn: d = ^m (ORN d, ZR, m).
func (a *Asm) Mvn(sz Size, d, m Reg) { a.LogicReg(OpOrn, sz, d, ZR, m, LSL, 0) }

// Tst: flags of n & m (ANDS ZR, n, m).
func (a *Asm) Tst(sz Size, n, m Reg) { a.LogicReg(OpAnds, sz, ZR, n, m, LSL, 0) }

// TstImm: flags of n & imm (ANDS ZR, n, #imm).
func (a *Asm) TstImm(sz Size, n Reg, imm uint64) { a.LogicImm(OpAnds, sz, ZR, n, imm) }

// --- move wide ---

func (a *Asm) movWide(opc uint32, sz Size, d Reg, imm uint16, shift uint8) {
	if shift%16 != 0 || uint(shift) >= 8*uint(sz) {
		panic(fmt.Sprintf("arm64: move-wide shift %d", shift))
	}
	a.Word(sf(sz)<<31 | opc<<29 | 0x12800000 | uint32(shift/16)<<21 | uint32(imm)<<5 | rz(d))
}

// Movz: d = imm << shift (shift 0, 16, 32, 48; 0 or 16 for S32).
func (a *Asm) Movz(sz Size, d Reg, imm uint16, shift uint8) { a.movWide(2, sz, d, imm, shift) }

// Movn: d = ^(imm << shift).
func (a *Asm) Movn(sz Size, d Reg, imm uint16, shift uint8) { a.movWide(0, sz, d, imm, shift) }

// Movk: the 16 bits of d at shift = imm, the rest unchanged.
func (a *Asm) Movk(sz Size, d Reg, imm uint16, shift uint8) { a.movWide(3, sz, d, imm, shift) }

// MovImm sets all 64 bits of d to v with the shortest sequence of MOVZ,
// MOVN, MOVK or ORR (logical immediate): one to four instructions. Values
// below 2^32 use the W forms, which zero the upper half.
func (a *Asm) MovImm(d Reg, v uint64) {
	if v>>32 == 0 {
		lo, hi := uint16(v), uint16(v>>16)
		switch {
		case hi == 0:
			a.Movz(S32, d, lo, 0)
		case lo == 0:
			a.Movz(S32, d, hi, 16)
		case hi == 0xffff:
			a.Movn(S32, d, ^lo, 0)
		case lo == 0xffff:
			a.Movn(S32, d, ^hi, 16)
		default:
			if _, ok := EncodeLogical(S32, v); ok {
				a.LogicImm(OpOrr, S32, d, ZR, v)
				return
			}
			a.Movz(S32, d, lo, 0)
			a.Movk(S32, d, hi, 16)
		}
		return
	}
	zeros, ones := 0, 0
	for i := 0; i < 4; i++ {
		switch uint16(v >> (16 * i)) {
		case 0:
			zeros++
		case 0xffff:
			ones++
		}
	}
	if max(zeros, ones) < 3 {
		if _, ok := EncodeLogical(S64, v); ok {
			a.LogicImm(OpOrr, S64, d, ZR, v)
			return
		}
	}
	inv := ones > zeros
	skip := uint16(0)
	if inv {
		skip = 0xffff
	}
	first := true
	for i := 0; i < 4; i++ {
		h := uint16(v >> (16 * i))
		if h == skip {
			continue
		}
		switch {
		case !first:
			a.Movk(S64, d, h, uint8(16*i))
		case inv:
			a.Movn(S64, d, ^h, uint8(16*i))
		default:
			a.Movz(S64, d, h, uint8(16*i))
		}
		first = false
	}
	if first { // every halfword is 0xffff
		a.Movn(S64, d, 0, 0)
	}
}

// --- bitfield ---

func (a *Asm) bitfield(opc uint32, sz Size, d, n Reg, immr, imms uint8) {
	lim := uint8(8*sz - 1)
	if immr > lim || imms > lim {
		panic(fmt.Sprintf("arm64: bitfield %d, %d", immr, imms))
	}
	s := sf(sz)
	a.Word(s<<31 | opc<<29 | 0x13000000 | s<<22 | uint32(immr)<<16 | uint32(imms)<<10 | rz(n)<<5 | rz(d))
}

// Sbfm, Bfm, Ubfm are the bitfield moves (most shifts and extensions
// are their aliases).
func (a *Asm) Sbfm(sz Size, d, n Reg, immr, imms uint8) { a.bitfield(0, sz, d, n, immr, imms) }
func (a *Asm) Bfm(sz Size, d, n Reg, immr, imms uint8)  { a.bitfield(1, sz, d, n, immr, imms) }
func (a *Asm) Ubfm(sz Size, d, n Reg, immr, imms uint8) { a.bitfield(2, sz, d, n, immr, imms) }

// LslImm: d = n << sh, 0 < sh < width (UBFM).
func (a *Asm) LslImm(sz Size, d, n Reg, sh uint8) {
	w := uint8(8 * sz)
	if sh == 0 || sh >= w {
		panic(fmt.Sprintf("arm64: lsl #%d", sh))
	}
	a.Ubfm(sz, d, n, w-sh, w-1-sh)
}

// LsrImm: d = n >> sh (logical), 0 < sh < width.
func (a *Asm) LsrImm(sz Size, d, n Reg, sh uint8) {
	if sh == 0 {
		panic("arm64: lsr #0")
	}
	a.Ubfm(sz, d, n, sh, uint8(8*sz-1))
}

// AsrImm: d = n >> sh (arithmetic), 0 < sh < width.
func (a *Asm) AsrImm(sz Size, d, n Reg, sh uint8) {
	if sh == 0 {
		panic("arm64: asr #0")
	}
	a.Sbfm(sz, d, n, sh, uint8(8*sz-1))
}

// Uxt: d = the low `from` bytes (S8 or S16) of n zero-extended (UXTB,
// UXTH; a W operation, so all 64 bits).
func (a *Asm) Uxt(from Size, d, n Reg) {
	switch from {
	case S8:
		a.Ubfm(S32, d, n, 0, 7)
	case S16:
		a.Ubfm(S32, d, n, 0, 15)
	default:
		panic("arm64: uxt size")
	}
}

// Sxt: d = the low `from` bytes (S8, S16, S32) of n sign-extended to 64
// bits (SXTB, SXTH, SXTW).
func (a *Asm) Sxt(from Size, d, n Reg) {
	switch from {
	case S8:
		a.Sbfm(S64, d, n, 0, 7)
	case S16:
		a.Sbfm(S64, d, n, 0, 15)
	case S32:
		a.Sbfm(S64, d, n, 0, 31)
	default:
		panic("arm64: sxt size")
	}
}

// --- data processing, two and three sources ---

func (a *Asm) dp2(opcode uint32, sz Size, d, n, m Reg) {
	a.Word(sf(sz)<<31 | 0x1AC00000 | rz(m)<<16 | opcode<<10 | rz(n)<<5 | rz(d))
}

// Udiv, Sdiv: d = n / m, truncating; division by zero gives 0 and the
// signed minimum divided by -1 gives the minimum (no trap).
func (a *Asm) Udiv(sz Size, d, n, m Reg) { a.dp2(2, sz, d, n, m) }
func (a *Asm) Sdiv(sz Size, d, n, m Reg) { a.dp2(3, sz, d, n, m) }

// Lslv, Lsrv, Asrv, Rorv: d = n shifted by m modulo the width.
func (a *Asm) Lslv(sz Size, d, n, m Reg) { a.dp2(8, sz, d, n, m) }
func (a *Asm) Lsrv(sz Size, d, n, m Reg) { a.dp2(9, sz, d, n, m) }
func (a *Asm) Asrv(sz Size, d, n, m Reg) { a.dp2(10, sz, d, n, m) }
func (a *Asm) Rorv(sz Size, d, n, m Reg) { a.dp2(11, sz, d, n, m) }

func (a *Asm) dp3(base uint32, d, n, m, ra Reg) {
	a.Word(base | rz(m)<<16 | rz(ra)<<10 | rz(n)<<5 | rz(d))
}

// Madd: d = ra + n*m. Msub: d = ra - n*m.
func (a *Asm) Madd(sz Size, d, n, m, ra Reg) { a.dp3(sf(sz)<<31|0x1B000000, d, n, m, ra) }
func (a *Asm) Msub(sz Size, d, n, m, ra Reg) { a.dp3(sf(sz)<<31|0x1B008000, d, n, m, ra) }

// Mul: d = n*m (low bits).
func (a *Asm) Mul(sz Size, d, n, m Reg) { a.Madd(sz, d, n, m, ZR) }

// Smulh, Umulh: d = the high 64 bits of the 128-bit product.
func (a *Asm) Smulh(d, n, m Reg) { a.dp3(0x9B400000, d, n, m, ZR) }
func (a *Asm) Umulh(d, n, m Reg) { a.dp3(0x9BC00000, d, n, m, ZR) }

// Smaddl: d = ra + int64(int32(n)) * int64(int32(m)); Smull with ra = ZR.
func (a *Asm) Smaddl(d, n, m, ra Reg) { a.dp3(0x9B200000, d, n, m, ra) }
func (a *Asm) Smull(d, n, m Reg)      { a.Smaddl(d, n, m, ZR) }

// Umaddl: d = ra + uint64(uint32(n)) * uint64(uint32(m)).
func (a *Asm) Umaddl(d, n, m, ra Reg) { a.dp3(0x9BA00000, d, n, m, ra) }

// --- data processing, one source ---

func (a *Asm) dp1(opcode uint32, sz Size, d, n Reg) {
	a.Word(sf(sz)<<31 | 0x5AC00000 | opcode<<10 | rz(n)<<5 | rz(d))
}

// Rbit reverses the bits, Clz counts leading zeros, Rev reverses the
// bytes.
func (a *Asm) Rbit(sz Size, d, n Reg) { a.dp1(0, sz, d, n) }
func (a *Asm) Clz(sz Size, d, n Reg)  { a.dp1(4, sz, d, n) }
func (a *Asm) Rev(sz Size, d, n Reg) {
	if sz == S64 {
		a.dp1(3, sz, d, n)
	} else {
		a.dp1(2, sz, d, n)
	}
}

// --- conditional select and compare ---

func (a *Asm) csel(base uint32, sz Size, d, n, m Reg, c Cond) {
	a.Word(sf(sz)<<31 | base | rz(m)<<16 | uint32(c&15)<<12 | rz(n)<<5 | rz(d))
}

// Csel: d = c ? n : m. Csinc: d = c ? n : m+1. Csinv: d = c ? n : ^m.
// Csneg: d = c ? n : -m.
func (a *Asm) Csel(sz Size, d, n, m Reg, c Cond)  { a.csel(0x1A800000, sz, d, n, m, c) }
func (a *Asm) Csinc(sz Size, d, n, m Reg, c Cond) { a.csel(0x1A800400, sz, d, n, m, c) }
func (a *Asm) Csinv(sz Size, d, n, m Reg, c Cond) { a.csel(0x5A800000, sz, d, n, m, c) }
func (a *Asm) Csneg(sz Size, d, n, m Reg, c Cond) { a.csel(0x5A800400, sz, d, n, m, c) }

// Cset: d = c ? 1 : 0 (CSINC d, ZR, ZR, !c).
func (a *Asm) Cset(sz Size, d Reg, c Cond) { a.Csinc(sz, d, ZR, ZR, c.Invert()) }

// Ccmp: if c then flags of n - m else flags = nzcv (CCMP register).
// Ccmn: the same with n + m.
func (a *Asm) Ccmp(sz Size, n, m Reg, nzcv uint8, c Cond) {
	a.Word(sf(sz)<<31 | 0x7A400000 | rz(m)<<16 | uint32(c&15)<<12 | rz(n)<<5 | uint32(nzcv&15))
}
func (a *Asm) Ccmn(sz Size, n, m Reg, nzcv uint8, c Cond) {
	a.Word(sf(sz)<<31 | 0x3A400000 | rz(m)<<16 | uint32(c&15)<<12 | rz(n)<<5 | uint32(nzcv&15))
}

// CcmpImm: if c then flags of n - imm (imm < 32) else nzcv.
func (a *Asm) CcmpImm(sz Size, n Reg, imm uint8, nzcv uint8, c Cond) {
	if imm >= 32 {
		panic("arm64: ccmp immediate")
	}
	a.Word(sf(sz)<<31 | 0x7A400800 | uint32(imm)<<16 | uint32(c&15)<<12 | rz(n)<<5 | uint32(nzcv&15))
}

// --- loads and stores ---

// MemOp is a load or store kind: the size, V and opc bits shared by the
// immediate, unscaled and register-offset forms.
type MemOp uint32

func ls(size, v, opc uint32) MemOp { return MemOp(size<<30 | v<<26 | opc<<22) }

// Load and store kinds. The integer loads zero-extend (LDRB, LDRH, LDRW to
// 64 bits); the LDRS..X forms sign-extend to 64 bits.
var (
	STRB   = ls(0, 0, 0)
	LDRB   = ls(0, 0, 1)
	LDRSBX = ls(0, 0, 2)
	LDRSBW = ls(0, 0, 3)
	STRH   = ls(1, 0, 0)
	LDRH   = ls(1, 0, 1)
	LDRSHX = ls(1, 0, 2)
	LDRSHW = ls(1, 0, 3)
	STRW   = ls(2, 0, 0)
	LDRW   = ls(2, 0, 1)
	LDRSW  = ls(2, 0, 2)
	STRX   = ls(3, 0, 0)
	LDRX   = ls(3, 0, 1)
	STRS   = ls(2, 1, 0) // float32
	LDRS   = ls(2, 1, 1)
	STRD   = ls(3, 1, 0) // float64
	LDRD   = ls(3, 1, 1)
	STRQ   = ls(0, 1, 2) // 128 bits
	LDRQ   = ls(0, 1, 3)
)

// Vector reports whether the kind transfers a SIMD&FP register.
func (k MemOp) Vector() bool { return k>>26&1 != 0 }

// Log2Size returns log2 of the bytes transferred.
func (k MemOp) Log2Size() uint {
	if k.Vector() && k>>30 == 0 && k>>23&1 != 0 {
		return 4
	}
	return uint(k >> 30)
}

// ImmOK reports whether off is encodable in the scaled unsigned-offset
// form of k.
func (k MemOp) ImmOK(off int64) bool {
	s := k.Log2Size()
	return off >= 0 && off&(1<<s-1) == 0 && off>>s < 4096
}

// UnscaledOK reports whether off fits the unscaled (LDUR/STUR) form.
func UnscaledOK(off int64) bool { return off >= -256 && off < 256 }

func (k MemOp) rt(t uint8) uint32 {
	if k.Vector() {
		return vr(VReg(t))
	}
	return rz(Reg(t))
}

// LdSt transfers register t (a Reg, or a VReg for the vector kinds) at
// [n + off], off a scaled unsigned offset (k.ImmOK). n may be SP.
func (a *Asm) LdSt(k MemOp, t uint8, n Reg, off int64) {
	if !k.ImmOK(off) {
		panic(fmt.Sprintf("arm64: offset %d for an immediate %#x access", off, uint32(k)))
	}
	a.Word(uint32(k) | 0x39000000 | uint32(off>>k.Log2Size())<<10 | rsp(n)<<5 | k.rt(t))
}

// LdStUnscaled is the unscaled form (LDUR, STUR...), -256 <= off < 256.
func (a *Asm) LdStUnscaled(k MemOp, t uint8, n Reg, off int64) {
	if !UnscaledOK(off) {
		panic(fmt.Sprintf("arm64: unscaled offset %d", off))
	}
	a.Word(uint32(k) | 0x38000000 | (uint32(off)&0x1ff)<<12 | rsp(n)<<5 | k.rt(t))
}

// LdStReg transfers at [n + ext(m) << s], where s is the access's log2
// size when shifted, else 0. ext is UXTX (LSL), SXTX, UXTW or SXTW (m a W
// register for the last two).
func (a *Asm) LdStReg(k MemOp, t uint8, n, m Reg, ext Extend, shifted bool) {
	switch ext {
	case UXTW, UXTX, SXTW, SXTX:
	default:
		panic("arm64: register offset extension")
	}
	var s uint32
	if shifted {
		s = 1
	}
	a.Word(uint32(k) | 0x38200800 | rz(m)<<16 | uint32(ext)<<13 | s<<12 | rsp(n)<<5 | k.rt(t))
}

// PairOK reports whether off fits LDP/STP of 64-bit registers.
func PairOK(off int64) bool { return off&7 == 0 && off >= -512 && off <= 504 }

func (a *Asm) pair(base uint32, scale uint, t1, t2 uint32, n Reg, off int64) {
	if off&(1<<scale-1) != 0 || off>>scale < -64 || off>>scale > 63 {
		panic(fmt.Sprintf("arm64: pair offset %d", off))
	}
	a.Word(base | (uint32(off>>scale)&0x7f)<<15 | t2<<10 | rsp(n)<<5 | t1)
}

// Ldp: t1 = [n + off], t2 = [n + off + 8] (64-bit; off a multiple of 8 in
// -512..504). t1 != t2.
func (a *Asm) Ldp(t1, t2, n Reg, off int64) {
	if t1 == t2 {
		panic("arm64: ldp into one register")
	}
	a.pair(0xA9400000, 3, rz(t1), rz(t2), n, off)
}

// Stp: [n + off] = t1, [n + off + 8] = t2.
func (a *Asm) Stp(t1, t2, n Reg, off int64) { a.pair(0xA9000000, 3, rz(t1), rz(t2), n, off) }

// LdpD, StpD: the same with two float64 registers.
func (a *Asm) LdpD(t1, t2 VReg, n Reg, off int64) {
	if t1 == t2 {
		panic("arm64: ldp into one register")
	}
	a.pair(0x6D400000, 3, vr(t1), vr(t2), n, off)
}
func (a *Asm) StpD(t1, t2 VReg, n Reg, off int64) { a.pair(0x6D000000, 3, vr(t1), vr(t2), n, off) }

// --- branches ---

// B jumps to l (imm26: +-128 MiB).
func (a *Asm) B(l Label) { a.branch(0x14000000, fixImm26, l) }

// Bl calls l: X30 = the return address.
func (a *Asm) Bl(l Label) { a.branch(0x94000000, fixImm26, l) }

// Bcond branches to l on c (imm19: +-1 MiB).
func (a *Asm) Bcond(c Cond, l Label) { a.branch(0x54000000|uint32(c&15), fixImm19, l) }

// Cbz / Cbnz branch to l when t (at width sz) is zero / non-zero.
func (a *Asm) Cbz(sz Size, t Reg, l Label)  { a.branch(sf(sz)<<31|0x34000000|rz(t), fixImm19, l) }
func (a *Asm) Cbnz(sz Size, t Reg, l Label) { a.branch(sf(sz)<<31|0x35000000|rz(t), fixImm19, l) }

// Tbz / Tbnz branch to l when bit b (0..63) of t is zero / one (imm14:
// +-32 KiB).
func (a *Asm) Tbz(t Reg, b uint8, l Label)  { a.tb(0x36000000, t, b, l) }
func (a *Asm) Tbnz(t Reg, b uint8, l Label) { a.tb(0x37000000, t, b, l) }

func (a *Asm) tb(base uint32, t Reg, b uint8, l Label) {
	if b > 63 {
		panic("arm64: test bit above 63")
	}
	a.branch(base|uint32(b>>5)<<31|uint32(b&31)<<19|rz(t), fixImm14, l)
}

// Br jumps to the address in n; Blr calls it; Ret returns through n
// (X30 normally).
func (a *Asm) Br(n Reg)  { a.Word(0xD61F0000 | rr(n)<<5) }
func (a *Asm) Blr(n Reg) { a.Word(0xD63F0000 | rr(n)<<5) }
func (a *Asm) Ret(n Reg) { a.Word(0xD65F0000 | rr(n)<<5) }

// Adr: d = the address of l (+-1 MiB).
func (a *Asm) Adr(d Reg, l Label) { a.branch(0x10000000|rz(d), fixAdr, l) }

// AdrFar sets d to the address of l anywhere within +-2 GiB, with tmp as a
// temporary (four instructions: ADR d, .; MOVZ/MOVK tmp, offset; ADD d, d,
// tmp, SXTW). d and tmp must differ.
func (a *Asm) AdrFar(d, tmp Reg, l Label) {
	if d == tmp {
		panic("arm64: AdrFar with d == tmp")
	}
	a.checkLabel(l)
	origin := int32(len(a.Code))
	a.Word(0x10000000 | rz(d)) // adr d, .
	a.fixups = append(a.fixups, fixup{kind: fixMovPair, at: int32(len(a.Code)), origin: origin, label: l})
	a.Movz(S32, tmp, 0, 0)
	a.Movk(S32, tmp, 0, 16)
	a.AddSubExt(OpAdd, S64, d, d, tmp, SXTW, 0)
}

// --- system ---

// Nop is the no-op (HINT #0).
func (a *Asm) Nop() { a.Word(0xD503201F) }

// Brk raises a breakpoint exception (SIGTRAP on Linux).
func (a *Asm) Brk(imm uint16) { a.Word(0xD4200000 | uint32(imm)<<5) }

// Udf is a permanently undefined instruction (SIGILL).
func (a *Asm) Udf(imm uint16) { a.Word(uint32(imm)) }

// Isb, DmbIsh, DsbIsh are the barriers.
func (a *Asm) Isb()    { a.Word(0xD5033FDF) }
func (a *Asm) DmbIsh() { a.Word(0xD5033BBF) }
func (a *Asm) DsbIsh() { a.Word(0xD5033B9F) }

// Align pads with NOPs to a multiple of n bytes (a power of two; 1, 2
// and 4 are no-ops since code is 4-byte aligned).
func (a *Asm) Align(n int) {
	if n <= 0 || n&(n-1) != 0 {
		panic(fmt.Sprintf("arm64: bad alignment %d", n))
	}
	for len(a.Code)%n != 0 {
		a.Nop()
	}
}

// --- floating point (double precision) ---

func (a *Asm) fp1(base uint32, d, n VReg) { a.Word(base | vr(n)<<5 | vr(d)) }
func (a *Asm) fp2(base uint32, d, n, m VReg) {
	a.Word(base | vr(m)<<16 | vr(n)<<5 | vr(d))
}

// FmovReg: d = n (64-bit lane, the upper lane cleared).
func (a *Asm) FmovReg(d, n VReg) { a.fp1(0x1E604000, d, n) }

// FmovToGP: d = the bits of n (FMOV Xd, Dn).
func (a *Asm) FmovToGP(d Reg, n VReg) { a.Word(0x9E660000 | vr(n)<<5 | rz(d)) }

// FmovFromGP: d = the float64 with the bits of n (FMOV Dd, Xn).
func (a *Asm) FmovFromGP(d VReg, n Reg) { a.Word(0x9E670000 | rz(n)<<5 | vr(d)) }

// FmovImm: d = the float64 of an 8-bit FMOV immediate (see FmovImmOK).
func (a *Asm) FmovImm(d VReg, v float64) {
	imm, ok := FmovImmOK(v)
	if !ok {
		panic(fmt.Sprintf("arm64: %v is not an fmov immediate", v))
	}
	a.Word(0x1E601000 | uint32(imm)<<13 | vr(d))
}

// FmovImmOK returns the 8-bit immediate of v if FMOV can encode it:
// +-(16..31)/16 * 2^(-3..4).
func FmovImmOK(v float64) (uint8, bool) {
	b := math.Float64bits(v)
	if b&(1<<48-1) != 0 {
		return 0, false
	}
	e := b >> 52 & 0x7ff
	mid := e >> 2 & 0xff // exponent bits 9..2: all equal
	if mid != 0 && mid != 0xff {
		return 0, false
	}
	if e>>10 == e>>9&1 { // bit 10 must be the inverse of bit 9
		return 0, false
	}
	return uint8(b>>63<<7 | (e>>9&1)<<6 | (e&3)<<4 | b>>48&15), true
}

// Movi0: d = 0 (all 128 bits; MOVI Dd, #0).
func (a *Asm) Movi0(d VReg) { a.Word(0x2F00E400 | vr(d)) }

// Fadd .. Fminnm: d = n op m.
func (a *Asm) Fadd(d, n, m VReg)   { a.fp2(0x1E602800, d, n, m) }
func (a *Asm) Fsub(d, n, m VReg)   { a.fp2(0x1E603800, d, n, m) }
func (a *Asm) Fmul(d, n, m VReg)   { a.fp2(0x1E600800, d, n, m) }
func (a *Asm) Fdiv(d, n, m VReg)   { a.fp2(0x1E601800, d, n, m) }
func (a *Asm) Fmax(d, n, m VReg)   { a.fp2(0x1E604800, d, n, m) }
func (a *Asm) Fmin(d, n, m VReg)   { a.fp2(0x1E605800, d, n, m) }
func (a *Asm) Fmaxnm(d, n, m VReg) { a.fp2(0x1E606800, d, n, m) }
func (a *Asm) Fminnm(d, n, m VReg) { a.fp2(0x1E607800, d, n, m) }
func (a *Asm) Fnmul(d, n, m VReg)  { a.fp2(0x1E608800, d, n, m) }

// Fsqrt, Fneg, Fabs: d = op n. Fneg and Fabs only change the sign bit
// (NaN payloads, signaling ones included, are kept).
func (a *Asm) Fsqrt(d, n VReg) { a.fp1(0x1E61C000, d, n) }
func (a *Asm) Fneg(d, n VReg)  { a.fp1(0x1E614000, d, n) }
func (a *Asm) Fabs(d, n VReg)  { a.fp1(0x1E60C000, d, n) }

// Frint rounds to an integral double: Z toward zero, M down, P up, N to
// nearest even, A to nearest away, X and I by the current mode (X raises
// Inexact).
func (a *Asm) Frintz(d, n VReg) { a.fp1(0x1E65C000, d, n) }
func (a *Asm) Frintm(d, n VReg) { a.fp1(0x1E654000, d, n) }
func (a *Asm) Frintp(d, n VReg) { a.fp1(0x1E64C000, d, n) }
func (a *Asm) Frintn(d, n VReg) { a.fp1(0x1E644000, d, n) }
func (a *Asm) Frinta(d, n VReg) { a.fp1(0x1E664000, d, n) }
func (a *Asm) Frintx(d, n VReg) { a.fp1(0x1E674000, d, n) }
func (a *Asm) Frinti(d, n VReg) { a.fp1(0x1E67C000, d, n) }

// Fcmp sets the flags from n compared with m: equal Z=C=1, less N=1,
// greater C=1, unordered C=V=1.
func (a *Asm) Fcmp(n, m VReg) { a.Word(0x1E602000 | vr(m)<<16 | vr(n)<<5) }

// FcmpZero compares n with +0.
func (a *Asm) FcmpZero(n VReg) { a.Word(0x1E602008 | vr(n)<<5) }

// Fcsel: d = c ? n : m.
func (a *Asm) Fcsel(d, n, m VReg, c Cond) {
	a.Word(0x1E600C00 | vr(m)<<16 | uint32(c&15)<<12 | vr(n)<<5 | vr(d))
}

// Scvtf: d = float64 of the signed integer n (S32: a W register).
// Ucvtf: unsigned.
func (a *Asm) Scvtf(sz Size, d VReg, n Reg) { a.Word(sf(sz)<<31 | 0x1E620000 | rz(n)<<5 | vr(d)) }
func (a *Asm) Ucvtf(sz Size, d VReg, n Reg) { a.Word(sf(sz)<<31 | 0x1E630000 | rz(n)<<5 | vr(d)) }

// Float-to-integer conversions to a W (S32) or X (S64) register,
// saturating, NaN gives 0: Fcvtzs toward zero, Fcvtzu unsigned toward zero,
// Fcvtns to nearest even, Fcvtms down, Fcvtps up, Fcvtas to nearest away.
func (a *Asm) Fcvtzs(sz Size, d Reg, n VReg) { a.Word(sf(sz)<<31 | 0x1E780000 | vr(n)<<5 | rz(d)) }
func (a *Asm) Fcvtzu(sz Size, d Reg, n VReg) { a.Word(sf(sz)<<31 | 0x1E790000 | vr(n)<<5 | rz(d)) }
func (a *Asm) Fcvtns(sz Size, d Reg, n VReg) { a.Word(sf(sz)<<31 | 0x1E600000 | vr(n)<<5 | rz(d)) }
func (a *Asm) Fcvtms(sz Size, d Reg, n VReg) { a.Word(sf(sz)<<31 | 0x1E700000 | vr(n)<<5 | rz(d)) }
func (a *Asm) Fcvtps(sz Size, d Reg, n VReg) { a.Word(sf(sz)<<31 | 0x1E680000 | vr(n)<<5 | rz(d)) }
func (a *Asm) Fcvtas(sz Size, d Reg, n VReg) { a.Word(sf(sz)<<31 | 0x1E640000 | vr(n)<<5 | rz(d)) }

// Fjcvtzs: d = ECMAScript ToInt32(n) (FEAT_JSCVT, Armv8.3; Z set when the
// conversion was exact). Check the CPU feature before using it.
func (a *Asm) Fjcvtzs(d Reg, n VReg) { a.Word(0x1E7E0000 | vr(n)<<5 | rz(d)) }

// FcvtDS: d (float64) = n (float32). FcvtSD: d (float32) = n (float64).
func (a *Asm) FcvtDS(d, n VReg) { a.fp1(0x1E22C000, d, n) }
func (a *Asm) FcvtSD(d, n VReg) { a.fp1(0x1E624000, d, n) }
