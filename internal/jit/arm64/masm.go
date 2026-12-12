package arm64

import (
	"fmt"
	"math"

	"github.com/MoeForge/moejs/internal/jit/masm"
)

// regMap maps abstract registers to hardware registers. X16 and X17 (the
// intra-procedure-call scratch registers) and V30, V31 are the hidden
// scratch registers. X18 (platform), X27 (Go's assembler temporary), X28
// (g), X29 (frame pointer), X30 (link register) and SP are never named.
var regMap = [masm.NumRegs]Reg{
	masm.R0:    X0,
	masm.R1:    X1,
	masm.R2:    X2,
	masm.R3:    X3,
	masm.R4:    X4,
	masm.R5:    X5,
	masm.R6:    X6,
	masm.R7:    X7,
	masm.R8:    X8,
	masm.Frame: X19,
	masm.Ctx:   X20,
	masm.R9:    X9,
	masm.R10:   X10,
	masm.R11:   X11,
	masm.R12:   X12,
	masm.R13:   X13,
	masm.R14:   X14,
	masm.R15:   X15,
	masm.R16:   X21,
	masm.R17:   X22,
	masm.R18:   X23,
	masm.R19:   X24,
	masm.R20:   X25,
	masm.R21:   X26,
}

// Hidden scratch registers of the masm layer.
const (
	scratch   = X16
	scratch2  = X17
	fscratch  = VReg(30)
	fscratch2 = VReg(31)
)

// MapReg returns the hardware register of an abstract one (NoReg if r is
// not a register).
func MapReg(r masm.Reg) Reg {
	if r >= masm.NumRegs {
		return NoReg
	}
	return regMap[r]
}

// MapFReg returns the vector register of an abstract float register
// (F0..F29 are V0..V29).
func MapFReg(f masm.FReg) (VReg, bool) {
	if f >= masm.NumFRegs {
		return 0, false
	}
	return VReg(f), true
}

// MAsm implements masm.Assembler for arm64.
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

// NewMasm returns an empty arm64 macro-assembler.
func NewMasm() *MAsm { return &MAsm{} }

func (m *MAsm) Arch() string { return "arm64" }

var allRegs = []masm.Reg{
	masm.R0, masm.R1, masm.R2, masm.R3, masm.R4, masm.R5, masm.R6, masm.R7, masm.R8,
	masm.R9, masm.R10, masm.R11, masm.R12, masm.R13, masm.R14, masm.R15,
	masm.R16, masm.R17, masm.R18, masm.R19, masm.R20, masm.R21,
}

func (m *MAsm) Regs() []masm.Reg { return append([]masm.Reg(nil), allRegs...) }

func (m *MAsm) FRegs() []masm.FReg {
	fs := make([]masm.FReg, 0, masm.NumFRegs)
	for f := masm.FReg(0); f < masm.NumFRegs; f++ {
		fs = append(fs, f)
	}
	return fs
}

func (m *MAsm) HasReg(r masm.Reg) bool { return MapReg(r) != NoReg }

func (m *MAsm) HasFReg(f masm.FReg) bool { _, ok := MapFReg(f); return ok }

func (m *MAsm) r(r masm.Reg) Reg {
	h := MapReg(r)
	if h == NoReg {
		panic(fmt.Sprintf("masm/arm64: no register %v", r))
	}
	return h
}

func (m *MAsm) v(f masm.FReg) VReg {
	v, ok := MapFReg(f)
	if !ok {
		panic(fmt.Sprintf("masm/arm64: no float register %v", f))
	}
	return v
}

func size(sz masm.Size) Size {
	switch sz {
	case masm.W32:
		return S32
	case masm.W64:
		return S64
	}
	panic(fmt.Sprintf("masm/arm64: size %v not allowed here", sz))
}

// log2Size returns log2 of an access of sz bytes (W8..W64).
func log2Size(sz masm.Size) uint {
	switch sz {
	case masm.W8:
		return 0
	case masm.W16:
		return 1
	case masm.W32:
		return 2
	case masm.W64:
		return 3
	}
	panic(fmt.Sprintf("masm/arm64: bad size %v", sz))
}

func scaleShift(s uint8) uint8 {
	switch s {
	case 1:
		return 0
	case 2:
		return 1
	case 4:
		return 2
	case 8:
		return 3
	}
	panic(fmt.Sprintf("masm/arm64: bad scale %d", s))
}

// trunc returns imm truncated to the width (all 64 bits for W64).
func trunc(sz masm.Size, imm int64) uint64 {
	if sz == masm.W64 {
		return uint64(imm)
	}
	return uint64(imm) & (1<<(8*uint(sz)) - 1)
}

func ones(s Size) uint64 {
	if s == S64 {
		return ^uint64(0)
	}
	return 1<<32 - 1
}

var condMap = [...]Cond{
	masm.Eq:      EQ,
	masm.Ne:      NE,
	masm.Lt:      LT,
	masm.Ge:      GE,
	masm.Le:      LE,
	masm.Gt:      GT,
	masm.Below:   LO,
	masm.AboveEq: HS,
	masm.BelowEq: LS,
	masm.Above:   HI,
}

func cc(c masm.Cond) Cond {
	if int(c) >= len(condMap) {
		panic("masm/arm64: bad Cond")
	}
	return condMap[c]
}

var resultMap = [...]Cond{
	masm.Zero:       EQ,
	masm.NonZero:    NE,
	masm.Signed:     MI,
	masm.NotSigned:  PL,
	masm.Overflow:   VS,
	masm.NoOverflow: VC,
}

func rcc(c masm.ResultCond, arith bool) Cond {
	if int(c) >= len(resultMap) {
		panic("masm/arm64: bad ResultCond")
	}
	if !arith && (c == masm.Overflow || c == masm.NoOverflow) {
		panic("masm/arm64: Overflow conditions need an arithmetic operation")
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
func (m *MAsm) Bind(l masm.Label)            { m.A.Bind(Label(l)) }
func (m *MAsm) Bound(l masm.Label) bool      { return m.A.Bound(Label(l)) }
func (m *MAsm) LabelOffset(l masm.Label) int { return m.A.Offset(Label(l)) }
func (m *MAsm) Defer(f func())               { m.deferred = append(m.deferred, f) }
func (m *MAsm) SetFarBranches(on bool)       { m.far = on }

func (m *MAsm) Align(n int) {
	if n > 64 {
		panic("masm/arm64: alignment above 64")
	}
	m.A.Align(n)
}

func (m *MAsm) Finish() ([]byte, error) {
	for i := 0; i < len(m.deferred); i++ {
		m.deferred[i]()
	}
	m.deferred = m.deferred[:0]
	for _, t := range m.tables {
		m.A.Bind(t.at)
		for _, l := range t.targets {
			m.A.Data32Diff(Label(l), t.at)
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

// near reports whether a short branch with a bits-wide word offset may
// target l: l is bound and in reach, or unbound and far mode is off (a
// bound label out of reach gets the long form even without far mode).
func (m *MAsm) near(l Label, bits uint) bool {
	if m.A.Bound(l) {
		return m.A.Reaches(l, bits)
	}
	return !m.far
}

// bcond branches to l on c.
func (m *MAsm) bcond(c Cond, l masm.Label) {
	L := Label(l)
	if c == AL {
		m.A.B(L)
		return
	}
	if m.near(L, 19) {
		m.A.Bcond(c, L)
		return
	}
	skip := m.A.NewLabel()
	m.A.Bcond(c.Invert(), skip)
	m.A.B(L)
	m.A.Bind(skip)
}

// cbz branches to l when r (at width s) is zero, or non-zero.
func (m *MAsm) cbz(s Size, r Reg, nonzero bool, l masm.Label) {
	L := Label(l)
	if m.near(L, 19) {
		if nonzero {
			m.A.Cbnz(s, r, L)
		} else {
			m.A.Cbz(s, r, L)
		}
		return
	}
	skip := m.A.NewLabel()
	if nonzero {
		m.A.Cbz(s, r, skip)
	} else {
		m.A.Cbnz(s, r, skip)
	}
	m.A.B(L)
	m.A.Bind(skip)
}

func (m *MAsm) Jump(l masm.Label) { m.A.B(Label(l)) }

// --- immediates ---

// addSubEnc returns how to encode n op imm as one ADD/SUB immediate
// instruction at width s: the operation to use (op or the opposite one
// with the negated immediate), the imm12 field and shift, or ok false.
// For imm other than 0 and the minimum value, n + imm and n - (-imm) set
// identical flags (N, Z, C and V), so the swap is invisible to every
// condition; those two are never swapped.
func addSubEnc(op AddSubOp, s Size, imm int64) (AddSubOp, uint32, bool, bool) {
	v := uint64(imm) & ones(s)
	if i, sh, ok := AddSubImmOK(v); ok {
		return op, i, sh, true
	}
	neg := -v & ones(s)
	if v != 0 && neg != v {
		if i, sh, ok := AddSubImmOK(neg); ok {
			return op ^ 2, i, sh, true
		}
	}
	return op, 0, false, false
}

// addSubImm emits d = n + imm (OpAdd) or n - imm (OpSub) at width s, no
// flags. Any aliasing; uses scratch only when imm needs more than two
// ADD/SUB immediates (d may be scratch).
func (m *MAsm) addSubImm(op AddSubOp, s Size, d, n Reg, imm int64) {
	v := uint64(imm) & ones(s)
	if v == 0 {
		m.mov(s, d, n)
		return
	}
	if o, i, sh, ok := addSubEnc(op, s, imm); ok {
		m.A.AddSubImm(o, s, d, n, i, sh)
		return
	}
	for _, x := range []struct {
		op AddSubOp
		v  uint64
	}{{op, v}, {op ^ 2, -v & ones(s)}} {
		if x.v < 1<<24 {
			m.A.AddSubImm(x.op, s, d, n, uint32(x.v>>12), true)
			m.A.AddSubImm(x.op, s, d, d, uint32(x.v&0xfff), false)
			return
		}
	}
	m.A.MovImm(scratch, v)
	m.A.AddSubReg(op, s, d, n, scratch, LSL, 0)
}

// addSubImmFlags emits d = n op imm setting the flags (op OpAdds or
// OpSubs; d may be ZR for CMP/CMN). Uses scratch when imm is not
// encodable.
func (m *MAsm) addSubImmFlags(op AddSubOp, s Size, d, n Reg, imm int64) {
	if o, i, sh, ok := addSubEnc(op, s, imm); ok {
		m.A.AddSubImm(o, s, d, n, i, sh)
		return
	}
	m.A.MovImm(scratch, uint64(imm)&ones(s))
	m.A.AddSubReg(op, s, d, n, scratch, LSL, 0)
}

func (m *MAsm) cmpImm(s Size, x Reg, imm int64) { m.addSubImmFlags(OpSubs, s, ZR, x, imm) }

// mov emits d = n at width s (nothing for a 64-bit move to itself).
func (m *MAsm) mov(s Size, d, n Reg) {
	if d != n || s == S32 {
		m.A.Mov(s, d, n)
	}
}

// logicImm emits d = n op imm for OpAnd, OpOrr, OpEor.
func (m *MAsm) logicImm(op LogicOp, s Size, d, n Reg, imm int64) {
	v := uint64(imm) & ones(s)
	switch {
	case v == 0:
		if op == OpAnd {
			m.A.Mov(s, d, ZR)
		} else {
			m.mov(s, d, n)
		}
	case v == ones(s):
		switch op {
		case OpAnd:
			m.mov(s, d, n)
		case OpOrr:
			m.A.Movn(s, d, 0, 0)
		default:
			m.A.Mvn(s, d, n)
		}
	default:
		if _, ok := EncodeLogical(s, v); ok {
			m.A.LogicImm(op, s, d, n, v)
			return
		}
		m.A.MovImm(scratch, v)
		m.A.LogicReg(op, s, d, n, scratch, LSL, 0)
	}
}

// --- addressing ---

const (
	amImm = iota // [base, #off]: a scaled or unscaled offset
	amReg        // [base, index, ext {#s}]
)

type amode struct {
	kind  uint8
	base  Reg
	off   int64
	index Reg
	ext   Extend
	shift bool
}

func (am amode) uses(r Reg) bool { return am.base == r || (am.kind == amReg && am.index == r) }

func scaledOK(off int64, s uint) bool {
	return off >= 0 && off&(1<<s-1) == 0 && off>>s < 4096
}

func small(disp int64) bool { return disp > -(1<<24) && disp < 1<<24 }

// amode returns an operand for an access of 1<<s bytes at a, computing
// into tmp when the hardware cannot encode it directly.
func (m *MAsm) amode(a masm.Addr, s uint, tmp Reg) amode {
	base := m.r(a.Base)
	disp := int64(a.Disp)
	if a.Index == masm.NoReg {
		return m.offMode(base, disp, s, tmp)
	}
	idx := m.r(a.Index)
	sh := scaleShift(a.Scale)
	if disp == 0 && (sh == 0 || uint(sh) == s) {
		return amode{kind: amReg, base: base, index: idx, ext: UXTX, shift: sh != 0}
	}
	if small(disp) {
		m.A.AddSubReg(OpAdd, S64, tmp, base, idx, LSL, sh)
		return m.offMode(tmp, disp, s, tmp)
	}
	m.A.MovImm(tmp, uint64(disp))
	m.A.AddSubReg(OpAdd, S64, tmp, tmp, base, LSL, 0)
	if sh == 0 || uint(sh) == s {
		return amode{kind: amReg, base: tmp, index: idx, ext: UXTX, shift: sh != 0}
	}
	m.A.AddSubReg(OpAdd, S64, tmp, tmp, idx, LSL, sh)
	return amode{kind: amImm, base: tmp}
}

// offMode returns [base + disp] for an access of 1<<s bytes. base may be
// tmp only when disp is small.
func (m *MAsm) offMode(base Reg, disp int64, s uint, tmp Reg) amode {
	if scaledOK(disp, s) || UnscaledOK(disp) {
		return amode{kind: amImm, base: base, off: disp}
	}
	if small(disp) {
		op, mag := OpAdd, disp
		if disp < 0 {
			op, mag = OpSub, -disp
		}
		hi, lo := mag&^0xfff, mag&0xfff
		if hi != 0 {
			m.A.AddSubImm(op, S64, tmp, base, uint32(hi>>12), true)
			base = tmp
		}
		rest := lo
		if op == OpSub {
			rest = -lo
		}
		if scaledOK(rest, s) || UnscaledOK(rest) {
			return amode{kind: amImm, base: base, off: rest}
		}
		m.A.AddSubImm(op, S64, tmp, base, uint32(lo), false)
		return amode{kind: amImm, base: tmp}
	}
	if base == tmp {
		panic("masm/arm64: offMode with a large offset from tmp")
	}
	m.A.MovImm(tmp, uint64(disp))
	return amode{kind: amReg, base: base, index: tmp, ext: UXTX}
}

// ldst emits the load or store k of register t at am.
func (m *MAsm) ldst(k MemOp, t uint8, am amode) {
	if am.kind == amReg {
		m.A.LdStReg(k, t, am.base, am.index, am.ext, am.shift)
		return
	}
	if k.ImmOK(am.off) {
		m.A.LdSt(k, t, am.base, am.off)
		return
	}
	m.A.LdStUnscaled(k, t, am.base, am.off)
}

// leaTo emits d = the address of a. Any aliasing of d with a's registers;
// uses scratch for a large displacement with an index when d is one of
// them.
func (m *MAsm) leaTo(d Reg, a masm.Addr) {
	base := m.r(a.Base)
	disp := int64(a.Disp)
	if a.Index == masm.NoReg {
		m.addSubImm(OpAdd, S64, d, base, disp)
		return
	}
	idx := m.r(a.Index)
	sh := scaleShift(a.Scale)
	if small(disp) {
		m.A.AddSubReg(OpAdd, S64, d, base, idx, LSL, sh)
		if disp != 0 {
			m.addSubImm(OpAdd, S64, d, d, disp)
		}
		return
	}
	t := d
	if d == base || d == idx {
		t = scratch
	}
	m.A.MovImm(t, uint64(disp))
	m.A.AddSubReg(OpAdd, S64, t, t, base, LSL, 0)
	m.A.AddSubReg(OpAdd, S64, d, t, idx, LSL, sh)
}

// pairMode returns base and offset for an LDP/STP of two 64-bit words at
// a, computing the address into tmp when needed.
func (m *MAsm) pairMode(a masm.Addr, tmp Reg) (Reg, int64) {
	if a.Index == masm.NoReg && PairOK(int64(a.Disp)) {
		return m.r(a.Base), int64(a.Disp)
	}
	m.leaTo(tmp, a)
	return tmp, 0
}

var loadKinds = [...]MemOp{0: LDRB, 1: LDRH, 2: LDRW, 3: LDRX}
var loadSignedKinds = [...]MemOp{0: LDRSBX, 1: LDRSHX, 2: LDRSW}
var storeKinds = [...]MemOp{0: STRB, 1: STRH, 2: STRW, 3: STRX}

// --- moves ---

func (m *MAsm) Move(sz masm.Size, dst, src masm.Reg) { m.mov(size(sz), m.r(dst), m.r(src)) }

func (m *MAsm) MoveImm(dst masm.Reg, imm int64) { m.A.MovImm(m.r(dst), uint64(imm)) }

func (m *MAsm) MovePtr(dst masm.Reg, p uintptr) { m.A.MovImm(m.r(dst), uint64(p)) }

func (m *MAsm) Extend(dst, src masm.Reg, from masm.Size, signed bool) {
	d, s := m.r(dst), m.r(src)
	switch {
	case from == masm.W64:
		panic("masm/arm64: Extend from W64")
	case signed:
		m.A.Sxt(Size(from), d, s)
	case from == masm.W32:
		m.A.Mov(S32, d, s)
	default:
		m.A.Uxt(Size(from), d, s)
	}
}

func (m *MAsm) Swap(a, b masm.Reg) {
	x, y := m.r(a), m.r(b)
	if x == y {
		return
	}
	m.A.Mov(S64, scratch, x)
	m.A.Mov(S64, x, y)
	m.A.Mov(S64, y, scratch)
}

// --- memory ---

func (m *MAsm) Load(sz masm.Size, dst masm.Reg, a masm.Addr) {
	s := log2Size(sz)
	m.ldst(loadKinds[s], uint8(m.r(dst)), m.amode(a, s, scratch))
}

func (m *MAsm) LoadSigned(sz masm.Size, dst masm.Reg, a masm.Addr) {
	s := log2Size(sz)
	if s > 2 {
		panic("masm/arm64: LoadSigned of W64")
	}
	m.ldst(loadSignedKinds[s], uint8(m.r(dst)), m.amode(a, s, scratch))
}

func (m *MAsm) Store(sz masm.Size, a masm.Addr, src masm.Reg) {
	s := log2Size(sz)
	m.ldst(storeKinds[s], uint8(m.r(src)), m.amode(a, s, scratch))
}

func (m *MAsm) StoreImm(sz masm.Size, a masm.Addr, imm int64) {
	s := log2Size(sz)
	src := ZR
	if v := trunc(sz, imm); v != 0 {
		m.A.MovImm(scratch2, v)
		src = scratch2
	}
	m.ldst(storeKinds[s], uint8(src), m.amode(a, s, scratch))
}

func (m *MAsm) LoadPair(d0, d1 masm.Reg, a masm.Addr) {
	r0, r1 := m.r(d0), m.r(d1)
	if r0 == r1 {
		panic("masm/arm64: LoadPair into one register")
	}
	base, off := m.pairMode(a, scratch)
	m.A.Ldp(r0, r1, base, off)
}

func (m *MAsm) StorePair(a masm.Addr, s0, s1 masm.Reg) {
	base, off := m.pairMode(a, scratch)
	m.A.Stp(m.r(s0), m.r(s1), base, off)
}

// Copy16 uses LDP/STP of X16, X17 when both addresses are pair offsets
// from a register, else a 128-bit load and store through V30 (two
// single-copy atomic 64-bit accesses when 8-byte aligned).
func (m *MAsm) Copy16(dst, src masm.Addr) {
	if dst.Index == masm.NoReg && src.Index == masm.NoReg && PairOK(int64(dst.Disp)) && PairOK(int64(src.Disp)) {
		m.A.Ldp(scratch, scratch2, m.r(src.Base), int64(src.Disp))
		m.A.Stp(scratch, scratch2, m.r(dst.Base), int64(dst.Disp))
		return
	}
	m.ldst(LDRQ, uint8(fscratch), m.amode(src, 4, scratch))
	m.ldst(STRQ, uint8(fscratch), m.amode(dst, 4, scratch))
}

func (m *MAsm) Lea(dst masm.Reg, a masm.Addr) { m.leaTo(m.r(dst), a) }

func (m *MAsm) LoadLabelAddr(dst masm.Reg, l masm.Label) {
	d, L := m.r(dst), Label(l)
	if off := m.A.Offset(L); (off >= 0 && fitsSigned(int64(off-m.A.Pos()), 21)) || (off < 0 && !m.far) {
		m.A.Adr(d, L)
		return
	}
	m.A.AdrFar(d, scratch, L)
}

// --- integer arithmetic ---

func (m *MAsm) Add(sz masm.Size, dst, a, b masm.Reg) {
	m.A.AddSubReg(OpAdd, size(sz), m.r(dst), m.r(a), m.r(b), LSL, 0)
}

func (m *MAsm) AddImm(sz masm.Size, dst, a masm.Reg, imm int64) {
	m.addSubImm(OpAdd, size(sz), m.r(dst), m.r(a), imm)
}

func (m *MAsm) Sub(sz masm.Size, dst, a, b masm.Reg) {
	m.A.AddSubReg(OpSub, size(sz), m.r(dst), m.r(a), m.r(b), LSL, 0)
}

func (m *MAsm) SubImm(sz masm.Size, dst, a masm.Reg, imm int64) {
	m.addSubImm(OpSub, size(sz), m.r(dst), m.r(a), imm)
}

func (m *MAsm) logic(op LogicOp, sz masm.Size, dst, a, b masm.Reg) {
	m.A.LogicReg(op, size(sz), m.r(dst), m.r(a), m.r(b), LSL, 0)
}

func (m *MAsm) And(sz masm.Size, dst, a, b masm.Reg) { m.logic(OpAnd, sz, dst, a, b) }
func (m *MAsm) Or(sz masm.Size, dst, a, b masm.Reg)  { m.logic(OpOrr, sz, dst, a, b) }
func (m *MAsm) Xor(sz masm.Size, dst, a, b masm.Reg) { m.logic(OpEor, sz, dst, a, b) }

func (m *MAsm) AndImm(sz masm.Size, dst, a masm.Reg, imm int64) {
	m.logicImm(OpAnd, size(sz), m.r(dst), m.r(a), imm)
}
func (m *MAsm) OrImm(sz masm.Size, dst, a masm.Reg, imm int64) {
	m.logicImm(OpOrr, size(sz), m.r(dst), m.r(a), imm)
}
func (m *MAsm) XorImm(sz masm.Size, dst, a masm.Reg, imm int64) {
	m.logicImm(OpEor, size(sz), m.r(dst), m.r(a), imm)
}

func (m *MAsm) Mul(sz masm.Size, dst, a, b masm.Reg) {
	m.A.Mul(size(sz), m.r(dst), m.r(a), m.r(b))
}

func (m *MAsm) Neg(sz masm.Size, dst, a masm.Reg) { m.A.Neg(size(sz), m.r(dst), m.r(a)) }

func (m *MAsm) Not(sz masm.Size, dst, a masm.Reg) { m.A.Mvn(size(sz), m.r(dst), m.r(a)) }

func (m *MAsm) Shl(sz masm.Size, dst, a, count masm.Reg) {
	m.A.Lslv(size(sz), m.r(dst), m.r(a), m.r(count))
}
func (m *MAsm) Shr(sz masm.Size, dst, a, count masm.Reg) {
	m.A.Lsrv(size(sz), m.r(dst), m.r(a), m.r(count))
}
func (m *MAsm) Sar(sz masm.Size, dst, a, count masm.Reg) {
	m.A.Asrv(size(sz), m.r(dst), m.r(a), m.r(count))
}

func (m *MAsm) shiftImm(sz masm.Size, sh Shift, dst, a masm.Reg, n uint8) {
	s := size(sz)
	if int(n) >= 8*int(sz) {
		panic(fmt.Sprintf("masm/arm64: shift count %d at %v", n, sz))
	}
	d, x := m.r(dst), m.r(a)
	if n == 0 {
		m.mov(s, d, x)
		return
	}
	switch sh {
	case LSL:
		m.A.LslImm(s, d, x, n)
	case LSR:
		m.A.LsrImm(s, d, x, n)
	default:
		m.A.AsrImm(s, d, x, n)
	}
}

func (m *MAsm) ShlImm(sz masm.Size, dst, a masm.Reg, n uint8) { m.shiftImm(sz, LSL, dst, a, n) }
func (m *MAsm) ShrImm(sz masm.Size, dst, a masm.Reg, n uint8) { m.shiftImm(sz, LSR, dst, a, n) }
func (m *MAsm) SarImm(sz masm.Size, dst, a masm.Reg, n uint8) { m.shiftImm(sz, ASR, dst, a, n) }

// BranchDivMod does not clobber R0 and R1 on arm64 (SDIV takes any
// registers); the interface allows it.
func (m *MAsm) BranchDivMod(sz masm.Size, quot, rem, a, b masm.Reg, fail masm.Label) {
	s := size(sz)
	if quot == rem && quot != masm.NoReg {
		panic("masm/arm64: BranchDivMod with quot == rem")
	}
	x, y := m.r(a), m.r(b)
	m.cbz(s, y, false, fail)
	// b == -1 && a == min: CMN b, #1 gives EQ for b == -1; then a - 1
	// overflows only for the minimum.
	m.A.AddSubImm(OpAdds, s, ZR, y, 1, false)
	m.A.CcmpImm(s, x, 1, 0, EQ)
	m.bcond(VS, fail)
	m.A.Sdiv(s, scratch, x, y)
	if rem != masm.NoReg {
		m.A.Msub(s, m.r(rem), scratch, y, x)
	}
	if quot != masm.NoReg {
		m.A.Mov(s, m.r(quot), scratch)
	}
}

// --- arithmetic with a branch ---

func (m *MAsm) BranchAdd(sz masm.Size, rc masm.ResultCond, dst, a, b masm.Reg, l masm.Label) {
	m.A.AddSubReg(OpAdds, size(sz), m.r(dst), m.r(a), m.r(b), LSL, 0)
	m.bcond(rcc(rc, true), l)
}

func (m *MAsm) BranchAddImm(sz masm.Size, rc masm.ResultCond, dst, a masm.Reg, imm int64, l masm.Label) {
	m.addSubImmFlags(OpAdds, size(sz), m.r(dst), m.r(a), imm)
	m.bcond(rcc(rc, true), l)
}

func (m *MAsm) BranchSub(sz masm.Size, rc masm.ResultCond, dst, a, b masm.Reg, l masm.Label) {
	m.A.AddSubReg(OpSubs, size(sz), m.r(dst), m.r(a), m.r(b), LSL, 0)
	m.bcond(rcc(rc, true), l)
}

func (m *MAsm) BranchSubImm(sz masm.Size, rc masm.ResultCond, dst, a masm.Reg, imm int64, l masm.Label) {
	m.addSubImmFlags(OpSubs, size(sz), m.r(dst), m.r(a), imm)
	m.bcond(rcc(rc, true), l)
}

func (m *MAsm) BranchNeg(sz masm.Size, rc masm.ResultCond, dst, a masm.Reg, l masm.Label) {
	m.A.Negs(size(sz), m.r(dst), m.r(a))
	m.bcond(rcc(rc, true), l)
}

// BranchMul compares the full product with its truncation: SMULL for W32,
// SMULH against the sign of the low half for W64.
func (m *MAsm) BranchMul(sz masm.Size, rc masm.ResultCond, dst, a, b masm.Reg, l masm.Label) {
	if rc != masm.Overflow && rc != masm.NoOverflow {
		panic("masm/arm64: BranchMul takes Overflow or NoOverflow")
	}
	d, x, y := m.r(dst), m.r(a), m.r(b)
	if sz == masm.W32 {
		m.A.Smull(scratch, x, y)
		m.A.Mov(S32, d, scratch)
		m.A.AddSubExt(OpSubs, S64, ZR, scratch, scratch, SXTW, 0)
	} else {
		size(sz)
		m.A.Mul(S64, scratch, x, y)
		m.A.Smulh(scratch2, x, y)
		m.A.Mov(S64, d, scratch)
		m.A.AddSubReg(OpSubs, S64, ZR, scratch2, scratch, ASR, 63)
	}
	if rc == masm.Overflow {
		m.bcond(NE, l)
	} else {
		m.bcond(EQ, l)
	}
}

func (m *MAsm) BranchAddMemImm(sz masm.Size, rc masm.ResultCond, a masm.Addr, imm int64, l masm.Label) {
	s := size(sz)
	ls := log2Size(sz)
	if _, _, _, ok := addSubEnc(OpAdds, s, imm); ok {
		am := m.amode(a, ls, scratch)
		m.ldst(loadKinds[ls], uint8(scratch2), am)
		m.addSubImmFlags(OpAdds, s, scratch2, scratch2, imm)
		m.ldst(storeKinds[ls], uint8(scratch2), am)
	} else {
		// Three values (address, counter, immediate) and two scratch
		// registers: the address waits in V30.
		m.leaTo(scratch, a)
		m.ldst(loadKinds[ls], uint8(scratch2), amode{kind: amImm, base: scratch})
		m.A.FmovFromGP(fscratch, scratch)
		m.A.MovImm(scratch, uint64(imm)&ones(s))
		m.A.AddSubReg(OpAdds, s, scratch2, scratch2, scratch, LSL, 0)
		m.A.FmovToGP(scratch, fscratch)
		m.ldst(storeKinds[ls], uint8(scratch2), amode{kind: amImm, base: scratch})
	}
	m.bcond(rcc(rc, true), l)
}

// --- compare and test ---

func (m *MAsm) BranchCmp(c masm.Cond, sz masm.Size, a, b masm.Reg, l masm.Label) {
	m.A.Cmp(size(sz), m.r(a), m.r(b))
	m.bcond(cc(c), l)
}

func (m *MAsm) BranchCmpImm(c masm.Cond, sz masm.Size, a masm.Reg, imm int64, l masm.Label) {
	s := size(sz)
	x := m.r(a)
	if uint64(imm)&ones(s) == 0 && (c == masm.Eq || c == masm.Ne) {
		m.cbz(s, x, c == masm.Ne, l)
		return
	}
	m.cmpImm(s, x, imm)
	m.bcond(cc(c), l)
}

func (m *MAsm) BranchCmpMem(c masm.Cond, sz masm.Size, a masm.Addr, b masm.Reg, l masm.Label) {
	s := size(sz)
	ls := log2Size(sz)
	m.ldst(loadKinds[ls], uint8(scratch2), m.amode(a, ls, scratch))
	m.A.Cmp(s, scratch2, m.r(b))
	m.bcond(cc(c), l)
}

func (m *MAsm) BranchCmpMemImm(c masm.Cond, sz masm.Size, a masm.Addr, imm int64, l masm.Label) {
	ls := log2Size(sz)
	s := S32
	switch sz {
	case masm.W8, masm.W16:
		switch c {
		case masm.Eq, masm.Ne, masm.Below, masm.AboveEq, masm.BelowEq, masm.Above:
		default:
			panic("masm/arm64: signed compare of a W8/W16 memory operand")
		}
		if imm < 0 || imm >= 1<<(8*uint(sz)) {
			panic("masm/arm64: W8/W16 immediate out of range")
		}
	default:
		s = size(sz)
	}
	m.ldst(loadKinds[ls], uint8(scratch2), m.amode(a, ls, scratch))
	m.cmpImm(s, scratch2, imm)
	m.bcond(cc(c), l)
}

func (m *MAsm) BranchTest(rc masm.ResultCond, sz masm.Size, a, b masm.Reg, l masm.Label) {
	m.A.Tst(size(sz), m.r(a), m.r(b))
	m.bcond(rcc(rc, false), l)
}

// testImm branches on (x & v) at width s, v already truncated.
func (m *MAsm) testImm(rc masm.ResultCond, s Size, x Reg, v uint64, l masm.Label) {
	c := rcc(rc, false)
	switch {
	case v == 0:
		if rc == masm.Zero || rc == masm.NotSigned {
			m.Jump(l)
		}
		return
	case v == ones(s):
		m.A.Tst(s, x, x)
	default:
		if _, ok := EncodeLogical(s, v); ok {
			m.A.TstImm(s, x, v)
		} else {
			m.A.MovImm(scratch, v)
			m.A.Tst(s, x, scratch)
		}
	}
	m.bcond(c, l)
}

func (m *MAsm) BranchTestImm(rc masm.ResultCond, sz masm.Size, a masm.Reg, imm int64, l masm.Label) {
	s := size(sz)
	m.testImm(rc, s, m.r(a), uint64(imm)&ones(s), l)
}

func (m *MAsm) BranchTestMemImm(rc masm.ResultCond, sz masm.Size, a masm.Addr, imm int64, l masm.Label) {
	ls := log2Size(sz)
	rcc(rc, false)
	m.ldst(loadKinds[ls], uint8(scratch2), m.amode(a, ls, scratch))
	switch sz {
	case masm.W8, masm.W16:
		v := trunc(sz, imm)
		if rc == masm.Signed || rc == masm.NotSigned {
			// The sign at the operand's width is bit 8*sz-1.
			top := uint64(1) << (8*uint(sz) - 1)
			if v&top == 0 {
				if rc == masm.NotSigned {
					m.Jump(l)
				}
				return
			}
			m.A.TstImm(S32, scratch2, top)
			if rc == masm.Signed {
				m.bcond(NE, l)
			} else {
				m.bcond(EQ, l)
			}
			return
		}
		m.testImm(rc, S32, scratch2, v, l)
	default:
		s := size(sz)
		m.testImm(rc, s, scratch2, uint64(imm)&ones(s), l)
	}
}

// BranchBit uses TBZ/TBNZ (+-32 KiB) for a label in reach and for a
// forward one outside far mode (Finish reports ErrRange when it ends up
// out of reach), else the inverted test over a B.
func (m *MAsm) BranchBit(a masm.Reg, n uint8, set bool, l masm.Label) {
	if n > 63 {
		panic("masm/arm64: bit index above 63")
	}
	x, L := m.r(a), Label(l)
	if m.near(L, 14) {
		if set {
			m.A.Tbnz(x, n, L)
		} else {
			m.A.Tbz(x, n, L)
		}
		return
	}
	skip := m.A.NewLabel()
	if set {
		m.A.Tbz(x, n, skip)
	} else {
		m.A.Tbnz(x, n, skip)
	}
	m.A.B(L)
	m.A.Bind(skip)
}

func (m *MAsm) Set(c masm.Cond, sz masm.Size, dst, a, b masm.Reg) {
	m.A.Cmp(size(sz), m.r(a), m.r(b))
	m.A.Cset(S64, m.r(dst), cc(c))
}

func (m *MAsm) SetImm(c masm.Cond, sz masm.Size, dst, a masm.Reg, imm int64) {
	m.cmpImm(size(sz), m.r(a), imm)
	m.A.Cset(S64, m.r(dst), cc(c))
}

func (m *MAsm) Select(c masm.Cond, sz masm.Size, dst, a, b, t, f masm.Reg) {
	m.A.Cmp(size(sz), m.r(a), m.r(b))
	m.A.Csel(S64, m.r(dst), m.r(t), m.r(f), cc(c))
}

// --- control ---

func (m *MAsm) JumpReg(r masm.Reg) { m.A.Br(m.r(r)) }

func (m *MAsm) JumpMem(a masm.Addr) {
	m.ldst(LDRX, uint8(scratch), m.amode(a, 3, scratch))
	m.A.Br(scratch)
}

func (m *MAsm) JumpTable(index masm.Reg, targets []masm.Label, dflt masm.Label) {
	x := m.r(index)
	m.cmpImm(S64, x, int64(len(targets)))
	m.bcond(HS, dflt)
	t := m.A.NewLabel()
	if m.far {
		m.A.AdrFar(scratch, scratch2, t)
	} else {
		m.A.Adr(scratch, t)
	}
	m.A.LdStReg(LDRSW, uint8(scratch2), scratch, x, UXTX, true)
	m.A.AddSubReg(OpAdd, S64, scratch, scratch, scratch2, LSL, 0)
	m.A.Br(scratch)
	m.tables = append(m.tables, jumpTable{at: t, targets: append([]masm.Label(nil), targets...)})
}

func (m *MAsm) Call(l masm.Label)  { m.A.Bl(Label(l)) }
func (m *MAsm) CallReg(r masm.Reg) { m.A.Blr(m.r(r)) }
func (m *MAsm) Ret()               { m.A.Ret(LR) }

// SaveReturnAddress stores X30 to m.
func (m *MAsm) SaveReturnAddress(a masm.Addr) {
	m.ldst(STRX, uint8(LR), m.amode(a, 3, scratch))
}

// RestoreReturnAddress loads X30 from m.
func (m *MAsm) RestoreReturnAddress(a masm.Addr) {
	m.ldst(LDRX, uint8(LR), m.amode(a, 3, scratch))
}

func (m *MAsm) Trap() { m.A.Brk(0) }
func (m *MAsm) Nop()  { m.A.Nop() }

// --- floating point ---

func (m *MAsm) MoveDouble(d, s masm.FReg) {
	if m.v(d) != m.v(s) {
		m.A.FmovReg(m.v(d), m.v(s))
	}
}

func (m *MAsm) MoveDoubleImm(dst masm.FReg, v float64) {
	d := m.v(dst)
	bits := math.Float64bits(v)
	if bits == 0 {
		m.A.Movi0(d)
		return
	}
	if _, ok := FmovImmOK(v); ok {
		m.A.FmovImm(d, v)
		return
	}
	m.A.MovImm(scratch, bits)
	m.A.FmovFromGP(d, scratch)
}

func (m *MAsm) MoveBitsToDouble(dst masm.FReg, src masm.Reg) { m.A.FmovFromGP(m.v(dst), m.r(src)) }
func (m *MAsm) MoveDoubleToBits(dst masm.Reg, src masm.FReg) { m.A.FmovToGP(m.r(dst), m.v(src)) }

func (m *MAsm) LoadDouble(dst masm.FReg, a masm.Addr) {
	m.ldst(LDRD, uint8(m.v(dst)), m.amode(a, 3, scratch))
}

func (m *MAsm) StoreDouble(a masm.Addr, src masm.FReg) {
	m.ldst(STRD, uint8(m.v(src)), m.amode(a, 3, scratch))
}

func (m *MAsm) AddDouble(dst, a, b masm.FReg) { m.A.Fadd(m.v(dst), m.v(a), m.v(b)) }
func (m *MAsm) SubDouble(dst, a, b masm.FReg) { m.A.Fsub(m.v(dst), m.v(a), m.v(b)) }
func (m *MAsm) MulDouble(dst, a, b masm.FReg) { m.A.Fmul(m.v(dst), m.v(a), m.v(b)) }
func (m *MAsm) DivDouble(dst, a, b masm.FReg) { m.A.Fdiv(m.v(dst), m.v(a), m.v(b)) }
func (m *MAsm) SqrtDouble(dst, a masm.FReg)   { m.A.Fsqrt(m.v(dst), m.v(a)) }
func (m *MAsm) NegDouble(dst, a masm.FReg)    { m.A.Fneg(m.v(dst), m.v(a)) }
func (m *MAsm) AbsDouble(dst, a masm.FReg)    { m.A.Fabs(m.v(dst), m.v(a)) }

// FCMP flags: equal Z=C=1, less N=1, greater C=1, unordered C=V=1.
// Each FCond is one condition, or the disjunction of two.
var fconds = [...][2]Cond{
	masm.FEq:            {EQ, NV},
	masm.FNeOrUnordered: {NE, NV},
	masm.FLt:            {MI, NV},
	masm.FGeOrUnordered: {PL, NV},
	masm.FLe:            {LS, NV},
	masm.FGtOrUnordered: {HI, NV},
	masm.FGt:            {GT, NV},
	masm.FLeOrUnordered: {LE, NV},
	masm.FGe:            {GE, NV},
	masm.FLtOrUnordered: {LT, NV},
	masm.FNe:            {MI, GT}, // less or greater
	masm.FEqOrUnordered: {EQ, VS},
	masm.FOrdered:       {VC, NV},
	masm.FUnordered:     {VS, NV},
}

func (m *MAsm) fcmp(c masm.FCond, a, b masm.FReg) [2]Cond {
	if int(c) >= len(fconds) {
		panic("masm/arm64: bad FCond")
	}
	m.A.Fcmp(m.v(a), m.v(b))
	return fconds[c]
}

func (m *MAsm) BranchDouble(c masm.FCond, a, b masm.FReg, l masm.Label) {
	p := m.fcmp(c, a, b)
	m.bcond(p[0], l)
	if p[1] != NV {
		m.bcond(p[1], l)
	}
}

func (m *MAsm) SetDouble(c masm.FCond, dst masm.Reg, a, b masm.FReg) {
	p := m.fcmp(c, a, b)
	d := m.r(dst)
	m.A.Cset(S64, d, p[0])
	if p[1] != NV {
		m.A.Csinc(S64, d, d, ZR, p[1].Invert()) // d = c2 ? 1 : d
	}
}

func (m *MAsm) ConvertInt32ToDouble(dst masm.FReg, src masm.Reg) {
	m.A.Scvtf(S32, m.v(dst), m.r(src))
}

func (m *MAsm) ConvertUint32ToDouble(dst masm.FReg, src masm.Reg) {
	m.A.Ucvtf(S32, m.v(dst), m.r(src))
}

func (m *MAsm) ConvertInt64ToDouble(dst masm.FReg, src masm.Reg) {
	m.A.Scvtf(S64, m.v(dst), m.r(src))
}

// BranchConvertDoubleToInt32 converts with FCVTZS (saturating, NaN gives
// 0) and checks that converting back gives the same double; -0 is the
// only remaining value whose bits are the minimum int64 (NEGS overflows).
func (m *MAsm) BranchConvertDoubleToInt32(dst masm.Reg, src masm.FReg, fail masm.Label, negZeroFails bool) {
	x := m.v(src)
	m.A.Fcvtzs(S32, scratch, x)
	m.A.Scvtf(S32, fscratch, scratch)
	m.A.Fcmp(x, fscratch)
	m.bcond(NE, fail) // unordered compares not equal
	if negZeroFails {
		m.A.FmovToGP(scratch2, x)
		m.A.Negs(S64, ZR, scratch2)
		m.bcond(VS, fail)
	}
	m.A.Mov(S32, m.r(dst), scratch)
}

// BranchTruncateDoubleToInt32 converts with a 64-bit FCVTZS, which
// saturates to the minimum or maximum int64 exactly when |src| >= 2^63
// (NaN gives 0, ToInt32(NaN)); x ^ (x >> 63) maps both to the maximum,
// the only value whose increment overflows.
func (m *MAsm) BranchTruncateDoubleToInt32(dst masm.Reg, src masm.FReg, fail masm.Label) {
	m.A.Fcvtzs(S64, scratch, m.v(src))
	m.A.LogicReg(OpEor, S64, scratch2, scratch, scratch, ASR, 63)
	m.A.AddSubImm(OpAdds, S64, ZR, scratch2, 1, false)
	m.bcond(VS, fail)
	m.A.Mov(S32, m.r(dst), scratch)
}
