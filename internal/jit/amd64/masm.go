package amd64

import (
	"fmt"
	"math"

	"github.com/MoeForge/moejs/internal/jit/masm"
)

// regMap maps abstract registers to hardware registers. R10 and R11 are
// the hidden scratch registers; SP, BP (Go's frame pointer), R14 (g) are
// never touched, nor is X15 (Go's zero register under ABIInternal).
var regMap = [masm.NumRegs]Reg{
	masm.R0:    AX,
	masm.R1:    DX,
	masm.R2:    CX,
	masm.R3:    BX,
	masm.R4:    SI,
	masm.R5:    DI,
	masm.R6:    R8,
	masm.R7:    R9,
	masm.R8:    R15,
	masm.Frame: R12,
	masm.Ctx:   R13,
	masm.R9:    NoReg, masm.R10: NoReg, masm.R11: NoReg, masm.R12: NoReg,
	masm.R13: NoReg, masm.R14: NoReg, masm.R15: NoReg, masm.R16: NoReg,
	masm.R17: NoReg, masm.R18: NoReg, masm.R19: NoReg, masm.R20: NoReg,
	masm.R21: NoReg,
}

// Hidden scratch registers of the masm layer.
const (
	scratch  = R10
	scratch2 = R11
	fscratch = Xmm(14)
)

// MapReg returns the hardware register of an abstract one (NoReg if the
// amd64 implementation does not have it).
func MapReg(r masm.Reg) Reg {
	if r >= masm.NumRegs {
		return NoReg
	}
	return regMap[r]
}

// MapFReg returns the XMM register of an abstract float register; only
// F0..F13 exist on amd64.
func MapFReg(f masm.FReg) (Xmm, bool) {
	if f > masm.F13 {
		return 0, false
	}
	return Xmm(f), true
}

// MAsm implements masm.Assembler for amd64.
type MAsm struct {
	A        Asm
	deferred []func()
	tables   []jumpTable
	far      bool
}

type jumpTable struct {
	at      Label
	targets []masm.Label
}

var _ masm.Assembler = (*MAsm)(nil)

// NewMasm returns an empty amd64 macro-assembler.
func NewMasm() *MAsm { return &MAsm{} }

func (m *MAsm) Arch() string { return "amd64" }

func (m *MAsm) Regs() []masm.Reg { return append([]masm.Reg(nil), masm.CommonRegs...) }

func (m *MAsm) FRegs() []masm.FReg { return append([]masm.FReg(nil), masm.CommonFRegs...) }

func (m *MAsm) HasReg(r masm.Reg) bool { return MapReg(r) != NoReg }

func (m *MAsm) HasFReg(f masm.FReg) bool { _, ok := MapFReg(f); return ok }

func (m *MAsm) r(r masm.Reg) Reg {
	h := MapReg(r)
	if h == NoReg {
		panic(fmt.Sprintf("masm/amd64: no register %v", r))
	}
	return h
}

func (m *MAsm) x(f masm.FReg) Xmm {
	x, ok := MapFReg(f)
	if !ok {
		panic(fmt.Sprintf("masm/amd64: no float register %v", f))
	}
	return x
}

func (m *MAsm) mem(a masm.Addr) Mem {
	mm := Mem{Base: m.r(a.Base), Index: NoReg, Scale: 1, Disp: a.Disp}
	if a.Index != masm.NoReg {
		mm.Index = m.r(a.Index)
		mm.Scale = a.Scale
		switch a.Scale {
		case 1, 2, 4, 8:
		default:
			panic(fmt.Sprintf("masm/amd64: bad scale %d", a.Scale))
		}
	}
	return mm
}

func lbl(l masm.Label) Label { return Label(l) }

func size(sz masm.Size) Size {
	switch sz {
	case masm.W32:
		return S32
	case masm.W64:
		return S64
	}
	panic(fmt.Sprintf("masm/amd64: size %v not allowed here", sz))
}

func anySize(sz masm.Size) Size {
	switch sz {
	case masm.W8:
		return S8
	case masm.W16:
		return S16
	case masm.W32:
		return S32
	case masm.W64:
		return S64
	}
	panic(fmt.Sprintf("masm/amd64: bad size %v", sz))
}

// imm32 returns imm as a sign-extended 32-bit immediate for width sz, and
// whether it fits (W32 immediates always fit: their low 32 bits are used).
func imm32(sz masm.Size, imm int64) (int32, bool) {
	if sz == masm.W32 || sz == masm.W16 || sz == masm.W8 {
		return int32(imm), true
	}
	return int32(imm), Fits32(imm)
}

var condMap = [...]Cond{
	masm.Eq:      CcE,
	masm.Ne:      CcNE,
	masm.Lt:      CcL,
	masm.Ge:      CcGE,
	masm.Le:      CcLE,
	masm.Gt:      CcG,
	masm.Below:   CcB,
	masm.AboveEq: CcAE,
	masm.BelowEq: CcBE,
	masm.Above:   CcA,
}

func cc(c masm.Cond) Cond {
	if int(c) >= len(condMap) {
		panic("masm/amd64: bad Cond")
	}
	return condMap[c]
}

var resultMap = [...]Cond{
	masm.Zero:       CcE,
	masm.NonZero:    CcNE,
	masm.Signed:     CcS,
	masm.NotSigned:  CcNS,
	masm.Overflow:   CcO,
	masm.NoOverflow: CcNO,
}

func rcc(c masm.ResultCond, arith bool) Cond {
	if int(c) >= len(resultMap) {
		panic("masm/amd64: bad ResultCond")
	}
	if !arith && (c == masm.Overflow || c == masm.NoOverflow) {
		panic("masm/amd64: Overflow conditions need an arithmetic operation")
	}
	return resultMap[c]
}

// --- buffer and labels ---

func (m *MAsm) Reset() {
	m.A.Reset()
	m.deferred = m.deferred[:0]
	m.tables = m.tables[:0]
	m.far = false
}

func (m *MAsm) Pos() int                     { return m.A.Pos() }
func (m *MAsm) NewLabel() masm.Label         { return masm.Label(m.A.NewLabel()) }
func (m *MAsm) Bind(l masm.Label)            { m.A.Bind(lbl(l)) }
func (m *MAsm) Bound(l masm.Label) bool      { return m.A.Bound(lbl(l)) }
func (m *MAsm) LabelOffset(l masm.Label) int { return m.A.Offset(lbl(l)) }
func (m *MAsm) Defer(f func())               { m.deferred = append(m.deferred, f) }
func (m *MAsm) SetFarBranches(on bool)       { m.far = on }

func (m *MAsm) Align(n int) {
	if n > 64 {
		panic("masm/amd64: alignment above 64")
	}
	m.A.Align(n)
}

func (m *MAsm) Finish() ([]byte, error) {
	for i := 0; i < len(m.deferred); i++ {
		m.deferred[i]()
	}
	m.deferred = m.deferred[:0]
	for _, t := range m.tables {
		m.A.AlignData(4)
		m.A.Bind(t.at)
		for _, l := range t.targets {
			m.A.Data32Diff(lbl(l), t.at)
		}
	}
	m.tables = m.tables[:0]
	b, err := m.A.Finish()
	if err == ErrRange {
		return nil, masm.ErrRange
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", masm.ErrUnbound, err)
	}
	return b, nil
}

// jcc emits a conditional branch, short when the label is bound behind
// and in reach.
func (m *MAsm) jcc(c Cond, l masm.Label) {
	if off := m.A.Offset(lbl(l)); off >= 0 && Fits8(int64(off-(m.A.Pos()+2))) {
		m.A.Jcc8(c, lbl(l))
		return
	}
	m.A.Jcc(c, lbl(l))
}

func (m *MAsm) Jump(l masm.Label) {
	if off := m.A.Offset(lbl(l)); off >= 0 && Fits8(int64(off-(m.A.Pos()+2))) {
		m.A.Jmp8(lbl(l))
		return
	}
	m.A.Jmp(lbl(l))
}

// --- moves ---

func (m *MAsm) Move(sz masm.Size, dst, src masm.Reg) {
	d, s := m.r(dst), m.r(src)
	if d == s && sz == masm.W64 {
		return
	}
	m.A.MovRR(size(sz), d, s)
}

func (m *MAsm) movImm(d Reg, imm int64) {
	if imm == 0 {
		m.A.AluRR(S32, AluXor, d, d)
		return
	}
	m.A.MovImm(d, uint64(imm))
}

func (m *MAsm) MoveImm(dst masm.Reg, imm int64) { m.movImm(m.r(dst), imm) }

func (m *MAsm) MovePtr(dst masm.Reg, p uintptr) { m.movImm(m.r(dst), int64(p)) }

func (m *MAsm) Extend(dst, src masm.Reg, from masm.Size, signed bool) {
	d, s := m.r(dst), m.r(src)
	switch {
	case from == masm.W32 && !signed:
		m.A.MovRR(S32, d, s)
	case from == masm.W64:
		panic("masm/amd64: Extend from W64")
	case signed:
		m.A.MovsxRR(anySize(from), d, s)
	default:
		m.A.MovzxRR(anySize(from), d, s)
	}
}

func (m *MAsm) Swap(a, b masm.Reg) {
	x, y := m.r(a), m.r(b)
	if x != y {
		m.A.Xchg(x, y)
	}
}

// --- memory ---

func (m *MAsm) Load(sz masm.Size, dst masm.Reg, a masm.Addr) {
	d, mm := m.r(dst), m.mem(a)
	switch sz {
	case masm.W8, masm.W16:
		m.A.Movzx(anySize(sz), d, mm)
	default:
		m.A.Load(size(sz), d, mm)
	}
}

func (m *MAsm) LoadSigned(sz masm.Size, dst masm.Reg, a masm.Addr) {
	m.A.Movsx(anySize(sz), m.r(dst), m.mem(a))
}

func (m *MAsm) Store(sz masm.Size, a masm.Addr, src masm.Reg) {
	m.A.Store(anySize(sz), m.mem(a), m.r(src))
}

func (m *MAsm) StoreImm(sz masm.Size, a masm.Addr, imm int64) {
	mm := m.mem(a)
	if v, ok := imm32(sz, imm); ok {
		m.A.StoreImm(anySize(sz), mm, v)
		return
	}
	m.A.MovImm(scratch, uint64(imm))
	m.A.Store(S64, mm, scratch)
}

func (m *MAsm) usesReg(mm Mem, r Reg) bool { return mm.Base == r || mm.Index == r }

// word1 returns the operand of the second 8-byte word at mm. When mm.Disp+8
// does not fit a disp32 it first computes mm's address into tmp.
func (m *MAsm) word1(mm Mem, tmp Reg) Mem {
	if mm.Disp <= math.MaxInt32-8 {
		return Mem{mm.Base, mm.Index, mm.Scale, mm.Disp + 8}
	}
	m.A.Lea(tmp, mm)
	return M(tmp, 8)
}

func (m *MAsm) LoadPair(d0, d1 masm.Reg, a masm.Addr) {
	r0, r1, mm := m.r(d0), m.r(d1), m.mem(a)
	if r0 == r1 {
		panic("masm/amd64: LoadPair into one register")
	}
	switch {
	case !m.usesReg(mm, r0):
		m.A.Load(S64, r0, mm)
		m.A.Load(S64, r1, m.word1(mm, scratch))
	case !m.usesReg(mm, r1):
		m.A.Load(S64, r1, m.word1(mm, scratch))
		m.A.Load(S64, r0, mm)
	default:
		m.A.Lea(scratch, mm)
		m.A.Load(S64, r0, M(scratch, 0))
		m.A.Load(S64, r1, M(scratch, 8))
	}
}

func (m *MAsm) StorePair(a masm.Addr, s0, s1 masm.Reg) {
	mm := m.mem(a)
	m.A.Store(S64, mm, m.r(s0))
	m.A.Store(S64, m.word1(mm, scratch), m.r(s1))
}

func (m *MAsm) Copy16(dst, src masm.Addr) {
	d, s := m.mem(dst), m.mem(src)
	m.A.Load(S64, scratch2, m.word1(s, scratch2))
	m.A.Load(S64, scratch, s)
	m.A.Store(S64, d, scratch)
	m.A.Store(S64, m.word1(d, scratch), scratch2)
}

func (m *MAsm) Lea(dst masm.Reg, a masm.Addr) { m.A.Lea(m.r(dst), m.mem(a)) }

func (m *MAsm) LoadLabelAddr(dst masm.Reg, l masm.Label) { m.A.LeaLabel(m.r(dst), lbl(l)) }

// --- integer arithmetic ---

// alu3 computes dst = a op b for a commutative or non-commutative op.
func (m *MAsm) alu3(sz masm.Size, op Alu, dst, a, b masm.Reg, commutative bool) {
	s := size(sz)
	d, x, y := m.r(dst), m.r(a), m.r(b)
	switch {
	case d == x:
		m.A.AluRR(s, op, d, y)
	case d == y && commutative:
		m.A.AluRR(s, op, d, x)
	case d == y:
		m.A.MovRR(S64, scratch, y)
		m.A.MovRR(s, d, x)
		m.A.AluRR(s, op, d, scratch)
	default:
		m.A.MovRR(s, d, x)
		m.A.AluRR(s, op, d, y)
	}
}

// aluImm computes dst = a op imm.
func (m *MAsm) aluImm(sz masm.Size, op Alu, dst, a masm.Reg, imm int64) {
	s := size(sz)
	d, x := m.r(dst), m.r(a)
	v, ok := imm32(sz, imm)
	if !ok {
		m.A.MovImm(scratch, uint64(imm))
		if d != x {
			m.A.MovRR(s, d, x)
		}
		m.A.AluRR(s, op, d, scratch)
		return
	}
	if d != x {
		m.A.MovRR(s, d, x)
	}
	m.A.AluRI(s, op, d, v)
}

func (m *MAsm) Add(sz masm.Size, dst, a, b masm.Reg) { m.alu3(sz, AluAdd, dst, a, b, true) }

func (m *MAsm) AddImm(sz masm.Size, dst, a masm.Reg, imm int64) {
	if v, ok := imm32(sz, imm); ok && m.r(dst) != m.r(a) {
		// lea: three operands in one instruction (W32 truncates).
		if sz == masm.W32 {
			m.A.Lea32(m.r(dst), M(m.r(a), v))
		} else {
			m.A.Lea(m.r(dst), M(m.r(a), v))
		}
		return
	}
	m.aluImm(sz, AluAdd, dst, a, imm)
}

func (m *MAsm) Sub(sz masm.Size, dst, a, b masm.Reg) { m.alu3(sz, AluSub, dst, a, b, false) }

func (m *MAsm) SubImm(sz masm.Size, dst, a masm.Reg, imm int64) {
	if imm != math.MinInt64 {
		if v, ok := imm32(sz, -imm); ok && m.r(dst) != m.r(a) {
			if sz == masm.W32 {
				m.A.Lea32(m.r(dst), M(m.r(a), v))
			} else {
				m.A.Lea(m.r(dst), M(m.r(a), v))
			}
			return
		}
	}
	m.aluImm(sz, AluSub, dst, a, imm)
}

func (m *MAsm) And(sz masm.Size, dst, a, b masm.Reg) { m.alu3(sz, AluAnd, dst, a, b, true) }
func (m *MAsm) AndImm(sz masm.Size, dst, a masm.Reg, imm int64) {
	m.aluImm(sz, AluAnd, dst, a, imm)
}
func (m *MAsm) Or(sz masm.Size, dst, a, b masm.Reg) { m.alu3(sz, AluOr, dst, a, b, true) }
func (m *MAsm) OrImm(sz masm.Size, dst, a masm.Reg, imm int64) {
	m.aluImm(sz, AluOr, dst, a, imm)
}
func (m *MAsm) Xor(sz masm.Size, dst, a, b masm.Reg) { m.alu3(sz, AluXor, dst, a, b, true) }
func (m *MAsm) XorImm(sz masm.Size, dst, a masm.Reg, imm int64) {
	m.aluImm(sz, AluXor, dst, a, imm)
}

func (m *MAsm) Mul(sz masm.Size, dst, a, b masm.Reg) {
	s := size(sz)
	d, x, y := m.r(dst), m.r(a), m.r(b)
	switch {
	case d == x:
		m.A.Imul(s, d, y)
	case d == y:
		m.A.Imul(s, d, x)
	default:
		m.A.MovRR(s, d, x)
		m.A.Imul(s, d, y)
	}
}

func (m *MAsm) Neg(sz masm.Size, dst, a masm.Reg) {
	s := size(sz)
	d, x := m.r(dst), m.r(a)
	if d != x {
		m.A.MovRR(s, d, x)
	}
	m.A.Neg(s, d)
}

func (m *MAsm) Not(sz masm.Size, dst, a masm.Reg) {
	s := size(sz)
	d, x := m.r(dst), m.r(a)
	if d != x {
		m.A.MovRR(s, d, x)
	}
	m.A.Not(s, d)
}

// shiftReg computes dst = a shift count through CL.
func (m *MAsm) shiftReg(sz masm.Size, op Shift, dst, a, count masm.Reg) {
	s := size(sz)
	d, x, c := m.r(dst), m.r(a), m.r(count)
	m.A.MovRR(S64, scratch, x)
	if c == CX {
		m.A.ShiftRCL(s, op, scratch)
	} else {
		m.A.MovRR(S64, scratch2, CX)
		m.A.MovRR(S32, CX, c)
		m.A.ShiftRCL(s, op, scratch)
		m.A.MovRR(S64, CX, scratch2)
	}
	m.A.MovRR(s, d, scratch)
}

func (m *MAsm) Shl(sz masm.Size, dst, a, count masm.Reg) { m.shiftReg(sz, Shl, dst, a, count) }
func (m *MAsm) Shr(sz masm.Size, dst, a, count masm.Reg) { m.shiftReg(sz, Shr, dst, a, count) }
func (m *MAsm) Sar(sz masm.Size, dst, a, count masm.Reg) { m.shiftReg(sz, Sar, dst, a, count) }

func (m *MAsm) shiftImm(sz masm.Size, op Shift, dst, a masm.Reg, n uint8) {
	s := size(sz)
	if int(n) >= 8*int(sz) {
		panic(fmt.Sprintf("masm/amd64: shift count %d at %v", n, sz))
	}
	d, x := m.r(dst), m.r(a)
	if d != x || (sz == masm.W32 && n == 0) {
		m.A.MovRR(s, d, x)
	}
	if n != 0 {
		m.A.ShiftRI(s, op, d, n)
	}
}

func (m *MAsm) ShlImm(sz masm.Size, dst, a masm.Reg, n uint8) { m.shiftImm(sz, Shl, dst, a, n) }
func (m *MAsm) ShrImm(sz masm.Size, dst, a masm.Reg, n uint8) { m.shiftImm(sz, Shr, dst, a, n) }
func (m *MAsm) SarImm(sz masm.Size, dst, a masm.Reg, n uint8) { m.shiftImm(sz, Sar, dst, a, n) }

func (m *MAsm) BranchDivMod(sz masm.Size, quot, rem, a, b masm.Reg, fail masm.Label) {
	s := size(sz)
	if quot == rem && quot != masm.NoReg {
		panic("masm/amd64: BranchDivMod with quot == rem")
	}
	x, y := m.r(a), m.r(b)
	m.A.TestRR(s, y, y)
	m.jcc(CcE, fail)
	ok := m.A.NewLabel()
	m.A.AluRI(s, AluCmp, y, -1)
	m.A.Jcc8(CcNE, ok)
	m.A.AluRI(s, AluCmp, x, 1) // a - 1 overflows only for the minimum
	m.jcc(CcO, fail)
	m.A.Bind(ok)
	m.A.MovRR(S64, scratch, y)
	if x != AX {
		m.A.MovRR(S64, AX, x)
	}
	m.A.Cdq(s)
	m.A.Idiv(s, scratch)
	m.A.MovRR(S64, scratch2, DX)
	if quot != masm.NoReg {
		m.A.MovRR(s, m.r(quot), AX)
	}
	if rem != masm.NoReg {
		m.A.MovRR(s, m.r(rem), scratch2)
	}
}

// --- arithmetic with a branch ---

func (m *MAsm) BranchAdd(sz masm.Size, rc masm.ResultCond, dst, a, b masm.Reg, l masm.Label) {
	m.alu3(sz, AluAdd, dst, a, b, true)
	m.jcc(rcc(rc, true), l)
}

func (m *MAsm) BranchAddImm(sz masm.Size, rc masm.ResultCond, dst, a masm.Reg, imm int64, l masm.Label) {
	m.aluImm(sz, AluAdd, dst, a, imm)
	m.jcc(rcc(rc, true), l)
}

func (m *MAsm) BranchSub(sz masm.Size, rc masm.ResultCond, dst, a, b masm.Reg, l masm.Label) {
	m.alu3(sz, AluSub, dst, a, b, false)
	m.jcc(rcc(rc, true), l)
}

func (m *MAsm) BranchSubImm(sz masm.Size, rc masm.ResultCond, dst, a masm.Reg, imm int64, l masm.Label) {
	m.aluImm(sz, AluSub, dst, a, imm)
	m.jcc(rcc(rc, true), l)
}

func (m *MAsm) BranchNeg(sz masm.Size, rc masm.ResultCond, dst, a masm.Reg, l masm.Label) {
	s := size(sz)
	d, x := m.r(dst), m.r(a)
	if d != x {
		m.A.MovRR(s, d, x)
	}
	m.A.Neg(s, d)
	m.jcc(rcc(rc, true), l)
}

func (m *MAsm) BranchMul(sz masm.Size, rc masm.ResultCond, dst, a, b masm.Reg, l masm.Label) {
	if rc != masm.Overflow && rc != masm.NoOverflow {
		panic("masm/amd64: BranchMul takes Overflow or NoOverflow")
	}
	m.Mul(sz, dst, a, b)
	m.jcc(rcc(rc, true), l)
}

func (m *MAsm) BranchAddMemImm(sz masm.Size, rc masm.ResultCond, a masm.Addr, imm int64, l masm.Label) {
	mm := m.mem(a)
	if v, ok := imm32(sz, imm); ok {
		m.A.AluMI(size(sz), AluAdd, mm, v)
	} else {
		m.A.MovImm64(scratch, uint64(imm))
		m.A.AluMR(size(sz), AluAdd, mm, scratch)
	}
	m.jcc(rcc(rc, true), l)
}

// --- compare and test ---

func (m *MAsm) cmpImm(sz masm.Size, x Reg, imm int64) {
	s := size(sz)
	if v, ok := imm32(sz, imm); ok {
		if v == 0 {
			m.A.TestRR(s, x, x)
			return
		}
		m.A.AluRI(s, AluCmp, x, v)
		return
	}
	m.A.MovImm64(scratch, uint64(imm))
	m.A.AluRR(s, AluCmp, x, scratch)
}

func (m *MAsm) BranchCmp(c masm.Cond, sz masm.Size, a, b masm.Reg, l masm.Label) {
	m.A.AluRR(size(sz), AluCmp, m.r(a), m.r(b))
	m.jcc(cc(c), l)
}

func (m *MAsm) BranchCmpImm(c masm.Cond, sz masm.Size, a masm.Reg, imm int64, l masm.Label) {
	m.cmpImm(sz, m.r(a), imm)
	m.jcc(cc(c), l)
}

func (m *MAsm) BranchCmpMem(c masm.Cond, sz masm.Size, a masm.Addr, b masm.Reg, l masm.Label) {
	m.A.AluMR(size(sz), AluCmp, m.mem(a), m.r(b))
	m.jcc(cc(c), l)
}

func (m *MAsm) BranchCmpMemImm(c masm.Cond, sz masm.Size, a masm.Addr, imm int64, l masm.Label) {
	mm := m.mem(a)
	switch sz {
	case masm.W8, masm.W16:
		switch c {
		case masm.Eq, masm.Ne, masm.Below, masm.AboveEq, masm.BelowEq, masm.Above:
		default:
			panic("masm/amd64: signed compare of a W8/W16 memory operand")
		}
		if imm < 0 || imm >= 1<<(8*uint(sz)) {
			panic("masm/amd64: W8/W16 immediate out of range")
		}
		m.A.AluMI(anySize(sz), AluCmp, mm, int32(imm))
	default:
		if v, ok := imm32(sz, imm); ok {
			m.A.AluMI(size(sz), AluCmp, mm, v)
		} else {
			m.A.MovImm64(scratch, uint64(imm))
			m.A.AluMR(size(sz), AluCmp, mm, scratch)
		}
	}
	m.jcc(cc(c), l)
}

func (m *MAsm) BranchTest(rc masm.ResultCond, sz masm.Size, a, b masm.Reg, l masm.Label) {
	m.A.TestRR(size(sz), m.r(a), m.r(b))
	m.jcc(rcc(rc, false), l)
}

func (m *MAsm) BranchTestImm(rc masm.ResultCond, sz masm.Size, a masm.Reg, imm int64, l masm.Label) {
	x := m.r(a)
	s := size(sz)
	switch v, ok := imm32(sz, imm); {
	case ok:
		m.A.TestRI(s, x, v)
	case uint64(imm)>>32 == 0 && (rc == masm.Zero || rc == masm.NonZero):
		// A mask within the low word: a 32-bit test gives the same Z.
		m.A.TestRI(S32, x, int32(uint32(imm)))
	default:
		m.A.MovImm(scratch, uint64(imm))
		m.A.TestRR(s, x, scratch)
	}
	m.jcc(rcc(rc, false), l)
}

func (m *MAsm) BranchTestMemImm(rc masm.ResultCond, sz masm.Size, a masm.Addr, imm int64, l masm.Label) {
	mm := m.mem(a)
	switch v, ok := imm32(sz, imm); {
	case ok:
		m.A.TestMI(anySize(sz), mm, v)
	case uint64(imm)>>32 == 0 && (rc == masm.Zero || rc == masm.NonZero):
		m.A.TestMI(S32, mm, int32(uint32(imm)))
	default:
		m.A.MovImm(scratch, uint64(imm))
		m.A.TestMR(S64, mm, scratch)
	}
	m.jcc(rcc(rc, false), l)
}

func (m *MAsm) BranchBit(a masm.Reg, n uint8, set bool, l masm.Label) {
	if n > 63 {
		panic("masm/amd64: bit index above 63")
	}
	m.A.Bt(S64, m.r(a), n)
	if set {
		m.jcc(CcB, l)
	} else {
		m.jcc(CcAE, l)
	}
}

func (m *MAsm) setcc(c Cond, dst Reg) {
	m.A.Setcc(c, scratch)
	m.A.MovzxRR(S8, dst, scratch)
}

func (m *MAsm) Set(c masm.Cond, sz masm.Size, dst, a, b masm.Reg) {
	m.A.AluRR(size(sz), AluCmp, m.r(a), m.r(b))
	m.setcc(cc(c), m.r(dst))
}

func (m *MAsm) SetImm(c masm.Cond, sz masm.Size, dst, a masm.Reg, imm int64) {
	m.cmpImm(sz, m.r(a), imm)
	m.setcc(cc(c), m.r(dst))
}

func (m *MAsm) Select(c masm.Cond, sz masm.Size, dst, a, b, t, f masm.Reg) {
	m.A.AluRR(size(sz), AluCmp, m.r(a), m.r(b))
	m.A.MovRR(S64, scratch, m.r(f))
	m.A.Cmov(S64, cc(c), scratch, m.r(t))
	m.A.MovRR(S64, m.r(dst), scratch)
}

// --- control ---

func (m *MAsm) JumpReg(r masm.Reg) { m.A.JmpR(m.r(r)) }

func (m *MAsm) JumpMem(a masm.Addr) { m.A.JmpM(m.mem(a)) }

func (m *MAsm) JumpTable(index masm.Reg, targets []masm.Label, dflt masm.Label) {
	x := m.r(index)
	m.cmpImm(masm.W64, x, int64(len(targets)))
	m.A.Jcc(CcAE, lbl(dflt))
	t := m.A.NewLabel()
	m.A.LeaLabel(scratch, t)
	m.A.Movsx(S32, scratch2, MX(scratch, x, 4, 0))
	m.A.AluRR(S64, AluAdd, scratch, scratch2)
	m.A.JmpR(scratch)
	m.tables = append(m.tables, jumpTable{at: t, targets: append([]masm.Label(nil), targets...)})
}

func (m *MAsm) Call(l masm.Label)  { m.A.Call(lbl(l)) }
func (m *MAsm) CallReg(r masm.Reg) { m.A.CallR(m.r(r)) }
func (m *MAsm) Ret()               { m.A.Ret() }

// SaveReturnAddress emits nothing: the return address is on the stack.
func (m *MAsm) SaveReturnAddress(masm.Addr) {}

// RestoreReturnAddress emits nothing.
func (m *MAsm) RestoreReturnAddress(masm.Addr) {}
func (m *MAsm) Trap()                          { m.A.Ud2() }
func (m *MAsm) Nop()                           { m.A.Nop() }

// --- floating point ---

func (m *MAsm) movsd(d, s Xmm) { m.A.Movapd(d, s) }

func (m *MAsm) MoveDouble(d, s masm.FReg) {
	if m.x(d) != m.x(s) {
		m.movsd(m.x(d), m.x(s))
	}
}

func (m *MAsm) MoveDoubleImm(dst masm.FReg, v float64) {
	d := m.x(dst)
	bits := math.Float64bits(v)
	if bits == 0 {
		m.A.Xorpd(d, d)
		return
	}
	m.A.MovImm(scratch, bits)
	m.A.MovqXR(d, scratch)
}

func (m *MAsm) MoveBitsToDouble(dst masm.FReg, src masm.Reg) { m.A.MovqXR(m.x(dst), m.r(src)) }
func (m *MAsm) MoveDoubleToBits(dst masm.Reg, src masm.FReg) { m.A.MovqRX(m.r(dst), m.x(src)) }
func (m *MAsm) LoadDouble(dst masm.FReg, a masm.Addr)        { m.A.MovsdLoad(m.x(dst), m.mem(a)) }
func (m *MAsm) StoreDouble(a masm.Addr, src masm.FReg)       { m.A.MovsdStore(m.mem(a), m.x(src)) }

// sd3 computes dst = a op b with a two-operand SSE instruction.
func (m *MAsm) sd3(op func(x, y Xmm), dst, a, b masm.FReg, commutative bool) {
	m.sd3x(op, m.x(dst), m.x(a), m.x(b), commutative)
}

func (m *MAsm) sd3x(op func(x, y Xmm), d, x, y Xmm, commutative bool) {
	switch {
	case d == x:
		op(d, y)
	case d == y && commutative:
		op(d, x)
	case d == y:
		m.movsd(fscratch, y)
		m.movsd(d, x)
		op(d, fscratch)
	default:
		m.movsd(d, x)
		op(d, y)
	}
}

func (m *MAsm) AddDouble(dst, a, b masm.FReg) { m.sd3(m.A.Addsd, dst, a, b, true) }
func (m *MAsm) SubDouble(dst, a, b masm.FReg) { m.sd3(m.A.Subsd, dst, a, b, false) }
func (m *MAsm) MulDouble(dst, a, b masm.FReg) { m.sd3(m.A.Mulsd, dst, a, b, true) }
func (m *MAsm) DivDouble(dst, a, b masm.FReg) { m.sd3(m.A.Divsd, dst, a, b, false) }

func (m *MAsm) SqrtDouble(dst, a masm.FReg) { m.A.Sqrtsd(m.x(dst), m.x(a)) }

// signOp applies op (xorpd or andpd) with a mask in the low lane: the
// upper lane of dst ends up op'ed with zero, which no double operation
// reads.
func (m *MAsm) signOp(op func(x, y Xmm), dst, a masm.FReg, mask uint64) {
	d, x := m.x(dst), m.x(a)
	m.A.MovImm64(scratch, mask)
	m.A.MovqXR(fscratch, scratch)
	if d != x {
		m.movsd(d, x)
	}
	op(d, fscratch)
}

func (m *MAsm) NegDouble(dst, a masm.FReg) { m.signOp(m.A.Xorpd, dst, a, 1<<63) }
func (m *MAsm) AbsDouble(dst, a masm.FReg) { m.signOp(m.A.Andpd, dst, a, 1<<63-1) }

// ucomi compares for c and returns the flags condition(s) to use: the
// branch is taken when cond1 holds, or (for two-condition cases) when
// cond2 holds (or2) or when cond1 and not cond2 (and2: cond2 is the
// "parity clear" requirement).
type fplan struct {
	swap bool
	c1   Cond
	c2   Cond
	kind uint8 // 0: c1; 1: c1 || c2; 2: c1 && c2
}

var fplans = [...]fplan{
	masm.FEq:            {c1: CcE, c2: CcNP, kind: 2},
	masm.FNeOrUnordered: {c1: CcNE, c2: CcP, kind: 1},
	masm.FLt:            {swap: true, c1: CcA},
	masm.FGeOrUnordered: {swap: true, c1: CcBE},
	masm.FLe:            {swap: true, c1: CcAE},
	masm.FGtOrUnordered: {swap: true, c1: CcB},
	masm.FGt:            {c1: CcA},
	masm.FLeOrUnordered: {c1: CcBE},
	masm.FGe:            {c1: CcAE},
	masm.FLtOrUnordered: {c1: CcB},
	masm.FNe:            {c1: CcNE}, // unordered sets ZF, so NE is ordered
	masm.FEqOrUnordered: {c1: CcE},
	masm.FOrdered:       {c1: CcNP},
	masm.FUnordered:     {c1: CcP},
}

func (m *MAsm) fcmp(c masm.FCond, a, b masm.FReg) fplan {
	if int(c) >= len(fplans) {
		panic("masm/amd64: bad FCond")
	}
	p := fplans[c]
	if p.swap {
		m.A.Ucomisd(m.x(b), m.x(a))
	} else {
		m.A.Ucomisd(m.x(a), m.x(b))
	}
	return p
}

func (m *MAsm) BranchDouble(c masm.FCond, a, b masm.FReg, l masm.Label) {
	p := m.fcmp(c, a, b)
	switch p.kind {
	case 0:
		m.jcc(p.c1, l)
	case 1:
		m.jcc(p.c1, l)
		m.jcc(p.c2, l)
	case 2:
		skip := m.A.NewLabel()
		m.A.Jcc8(p.c2.Invert(), skip)
		m.jcc(p.c1, l)
		m.A.Bind(skip)
	}
}

func (m *MAsm) SetDouble(c masm.FCond, dst masm.Reg, a, b masm.FReg) {
	p := m.fcmp(c, a, b)
	d := m.r(dst)
	m.A.Setcc(p.c1, scratch)
	switch p.kind {
	case 1:
		m.A.Setcc(p.c2, scratch2)
		m.A.AluRR8(AluOr, scratch, scratch2)
	case 2:
		m.A.Setcc(p.c2, scratch2)
		m.A.AluRR8(AluAnd, scratch, scratch2)
	}
	m.A.MovzxRR(S8, d, scratch)
}

func (m *MAsm) ConvertInt32ToDouble(dst masm.FReg, src masm.Reg) {
	d := m.x(dst)
	m.A.Xorpd(d, d) // break the dependency on d's old value
	m.A.Cvtsi2sd(S32, d, m.r(src))
}

func (m *MAsm) ConvertUint32ToDouble(dst masm.FReg, src masm.Reg) {
	d := m.x(dst)
	m.A.MovRR(S32, scratch, m.r(src))
	m.A.Xorpd(d, d)
	m.A.Cvtsi2sd(S64, d, scratch)
}

func (m *MAsm) ConvertInt64ToDouble(dst masm.FReg, src masm.Reg) {
	d := m.x(dst)
	m.A.Xorpd(d, d)
	m.A.Cvtsi2sd(S64, d, m.r(src))
}

func (m *MAsm) BranchConvertDoubleToInt32(dst masm.Reg, src masm.FReg, fail masm.Label, negZeroFails bool) {
	x := m.x(src)
	m.A.Cvttsd2si(S32, scratch, x)
	m.A.Xorpd(fscratch, fscratch)
	m.A.Cvtsi2sd(S32, fscratch, scratch)
	m.A.Ucomisd(x, fscratch)
	m.jcc(CcNE, fail)
	m.jcc(CcP, fail)
	if negZeroFails {
		ok := m.A.NewLabel()
		m.A.TestRR(S32, scratch, scratch)
		m.A.Jcc8(CcNE, ok)
		m.A.Movmskpd(scratch2, x)
		m.A.TestRI(S32, scratch2, 1)
		m.jcc(CcNE, fail)
		m.A.Bind(ok)
	}
	m.A.MovRR(S32, m.r(dst), scratch)
}

func (m *MAsm) BranchTruncateDoubleToInt32(dst masm.Reg, src masm.FReg, fail masm.Label) {
	m.A.Cvttsd2si(S64, scratch, m.x(src))
	m.A.AluRI(S64, AluCmp, scratch, 1) // overflows only for 0x8000000000000000
	m.jcc(CcO, fail)
	m.A.MovRR(S32, m.r(dst), scratch)
}
