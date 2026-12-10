package amd64

import "fmt"

// Every method below emits exactly one instruction (Align and Nops emit
// padding). Width-taking methods accept S32 or S64 unless noted; 32-bit
// results zero-extend into the full 64-bit register, as the hardware does.
// Flag effects are the hardware's: the ALU, shift, imul, neg, test, cmp,
// inc/dec and ucomisd forms write flags; mov, movzx/movsx, lea, set, cmov,
// push/pop, jumps and SSE moves and arithmetic other than ucomisd leave
// them unchanged.

// --- moves ---

// MovRR: dst = src (89 /r, the form GNU as picks). S32 zero-extends.
func (a *Asm) MovRR(sz Size, dst, src Reg) {
	a.opRR(pNone, wide(sz), []byte{0x89}, byte(src), byte(dst), false)
}

// MovRRLoadForm: dst = src through the 8B /r encoding (same effect).
func (a *Asm) MovRRLoadForm(sz Size, dst, src Reg) {
	a.opRR(pNone, wide(sz), []byte{0x8B}, byte(dst), byte(src), false)
}

// MovImm32 sets the low 32 bits to v and zeroes the upper half (B8+r id).
func (a *Asm) MovImm32(dst Reg, v uint32) {
	a.rex(false, 0, byte(NoReg), byte(dst), false)
	a.emit1(0xB8 + byte(dst)&7)
	a.imm32(int32(v))
}

// MovImmS32 sets dst to sign-extended v (REX.W C7 /0 id).
func (a *Asm) MovImmS32(dst Reg, v int32) {
	a.opRR(pNone, true, []byte{0xC7}, 0, byte(dst), false)
	a.imm32(v)
}

// MovImm64 sets dst to v with the 10-byte movabs form (REX.W B8+r io).
func (a *Asm) MovImm64(dst Reg, v uint64) {
	a.rex(true, 0, byte(NoReg), byte(dst), false)
	a.emit1(0xB8 + byte(dst)&7)
	a.imm64(v)
}

// MovImm sets dst to v with the shortest flag-preserving form.
func (a *Asm) MovImm(dst Reg, v uint64) {
	switch {
	case v>>32 == 0:
		a.MovImm32(dst, uint32(v))
	case Fits32(int64(v)):
		a.MovImmS32(dst, int32(int64(v)))
	default:
		a.MovImm64(dst, v)
	}
}

// Load: dst = [m] for S32/S64 (8B /r).
func (a *Asm) Load(sz Size, dst Reg, m Mem) {
	a.opMem(pNone, wide(sz), []byte{0x8B}, byte(dst), m, false)
}

// Movzx loads a zero-extended byte or word into a 32-bit register (and so
// the whole 64-bit register): movzbl / movzwl.
func (a *Asm) Movzx(from Size, dst Reg, m Mem) {
	switch from {
	case S8:
		a.opMem(pNone, false, []byte{0x0F, 0xB6}, byte(dst), m, false)
	case S16:
		a.opMem(pNone, false, []byte{0x0F, 0xB7}, byte(dst), m, false)
	default:
		panic("amd64: movzx size")
	}
}

// Movsx loads a sign-extended byte, word or dword into a 64-bit register
// (movsbq, movswq, movslq).
func (a *Asm) Movsx(from Size, dst Reg, m Mem) {
	switch from {
	case S8:
		a.opMem(pNone, true, []byte{0x0F, 0xBE}, byte(dst), m, false)
	case S16:
		a.opMem(pNone, true, []byte{0x0F, 0xBF}, byte(dst), m, false)
	case S32:
		a.opMem(pNone, true, []byte{0x63}, byte(dst), m, false)
	default:
		panic("amd64: movsx size")
	}
}

// MovzxRR zero-extends the low byte or word of src into dst.
func (a *Asm) MovzxRR(from Size, dst, src Reg) {
	switch from {
	case S8:
		a.opRR(pNone, false, []byte{0x0F, 0xB6}, byte(dst), byte(src), byteRex(src))
	case S16:
		a.opRR(pNone, false, []byte{0x0F, 0xB7}, byte(dst), byte(src), false)
	default:
		panic("amd64: movzx size")
	}
}

// MovsxRR sign-extends the low byte, word or dword of src into 64-bit dst.
func (a *Asm) MovsxRR(from Size, dst, src Reg) {
	switch from {
	case S8:
		a.opRR(pNone, true, []byte{0x0F, 0xBE}, byte(dst), byte(src), false)
	case S16:
		a.opRR(pNone, true, []byte{0x0F, 0xBF}, byte(dst), byte(src), false)
	case S32:
		a.opRR(pNone, true, []byte{0x63}, byte(dst), byte(src), false)
	default:
		panic("amd64: movsx size")
	}
}

// Store: [m] = low sz bytes of src (88 / 66 89 / 89 / REX.W 89).
func (a *Asm) Store(sz Size, m Mem, src Reg) {
	switch sz {
	case S8:
		a.opMem(pNone, false, []byte{0x88}, byte(src), m, true)
	case S16:
		a.opMem(p66, false, []byte{0x89}, byte(src), m, false)
	case S32:
		a.opMem(pNone, false, []byte{0x89}, byte(src), m, false)
	case S64:
		a.opMem(pNone, true, []byte{0x89}, byte(src), m, false)
	default:
		panic("amd64: store size")
	}
}

// StoreImm: [m] = imm (C6 /0 ib, 66 C7 /0 iw, C7 /0 id, REX.W C7 /0 id with
// sign extension of the 32-bit immediate for S64).
func (a *Asm) StoreImm(sz Size, m Mem, imm int32) {
	switch sz {
	case S8:
		a.opMem(pNone, false, []byte{0xC6}, 0, m, false)
		a.imm8(int8(imm))
	case S16:
		a.opMem(p66, false, []byte{0xC7}, 0, m, false)
		a.imm16(int16(imm))
	case S32:
		a.opMem(pNone, false, []byte{0xC7}, 0, m, false)
		a.imm32(imm)
	case S64:
		a.opMem(pNone, true, []byte{0xC7}, 0, m, false)
		a.imm32(imm)
	default:
		panic("amd64: store size")
	}
}

// Lea: dst = address of m (64-bit).
func (a *Asm) Lea(dst Reg, m Mem) { a.opMem(pNone, true, []byte{0x8D}, byte(dst), m, false) }

// Lea32: dst = low 32 bits of the address of m, zero-extended (8D /r
// without REX.W).
func (a *Asm) Lea32(dst Reg, m Mem) { a.opMem(pNone, false, []byte{0x8D}, byte(dst), m, false) }

// LeaLabel: dst = address of l (lea dst, [rip+rel32]).
func (a *Asm) LeaLabel(dst Reg, l Label) {
	a.checkLabel(l)
	a.opRip(pNone, true, []byte{0x8D}, byte(dst), l, 0)
}

// Xchg swaps two registers (REX.W 90+r when one is rAX, else REX.W 87 /r).
// No flags.
func (a *Asm) Xchg(x, y Reg) {
	switch {
	case x == AX && y != AX:
		a.rex(true, 0, byte(NoReg), byte(y), false)
		a.emit1(0x90 + byte(y)&7)
	case y == AX && x != AX:
		a.rex(true, 0, byte(NoReg), byte(x), false)
		a.emit1(0x90 + byte(x)&7)
	default:
		a.opRR(pNone, true, []byte{0x87}, byte(y), byte(x), false)
	}
}

// Cmov: if cc then dst = src (0F 40+cc /r). S32 always zero-extends dst.
func (a *Asm) Cmov(sz Size, cc Cond, dst, src Reg) {
	a.opRR(pNone, wide(sz), []byte{0x0F, 0x40 | byte(cc)}, byte(dst), byte(src), false)
}

// Setcc writes 0 or 1 to the low byte of dst (0F 90+cc /0); the rest of dst
// is unchanged.
func (a *Asm) Setcc(cc Cond, dst Reg) {
	a.opRR(pNone, false, []byte{0x0F, 0x90 | byte(cc)}, 0, byte(dst), byteRex(dst))
}

// byteRex reports whether a byte-register operand r needs an empty REX
// (SPL, BPL, SIL, DIL instead of AH, CH, DH, BH).
func byteRex(r Reg) bool { return r >= 4 && r < 8 }

// AluRR8: dst op= src on the low bytes (op*8+0 /r).
func (a *Asm) AluRR8(op Alu, dst, src Reg) {
	a.opRR(pNone, false, []byte{byte(op) << 3}, byte(src), byte(dst), byteRex(dst) || byteRex(src))
}

// --- integer ALU ---

// AluRR: dst op= src (opcode digit*8+1 /r).
func (a *Asm) AluRR(sz Size, op Alu, dst, src Reg) {
	a.opRR(pNone, wide(sz), []byte{byte(op)<<3 | 1}, byte(src), byte(dst), false)
}

// AluRM: dst op= [m] (digit*8+3 /r).
func (a *Asm) AluRM(sz Size, op Alu, dst Reg, m Mem) {
	a.opMem(pNone, wide(sz), []byte{byte(op)<<3 | 3}, byte(dst), m, false)
}

// AluMR: [m] op= src (digit*8+1 /r).
func (a *Asm) AluMR(sz Size, op Alu, m Mem, src Reg) {
	a.opMem(pNone, wide(sz), []byte{byte(op)<<3 | 1}, byte(src), m, false)
}

// AluRI: dst op= imm (83 /d ib, or the short rAX form digit*8+5 id, or
// 81 /d id). For S64 the immediate is sign-extended.
func (a *Asm) AluRI(sz Size, op Alu, dst Reg, imm int32) {
	w := wide(sz)
	if Fits8(int64(imm)) {
		a.opRR(pNone, w, []byte{0x83}, byte(op), byte(dst), false)
		a.imm8(int8(imm))
		return
	}
	if dst == AX {
		a.rex(w, 0, byte(NoReg), byte(NoReg), false)
		a.emit1(byte(op)<<3 | 5)
		a.imm32(imm)
		return
	}
	a.opRR(pNone, w, []byte{0x81}, byte(op), byte(dst), false)
	a.imm32(imm)
}

// AluMI: [m] op= imm (83 /d ib or 81 /d id; S8 uses 80 /d ib).
func (a *Asm) AluMI(sz Size, op Alu, m Mem, imm int32) {
	switch sz {
	case S8:
		a.opMem(pNone, false, []byte{0x80}, byte(op), m, false)
		a.imm8(int8(imm))
		return
	case S16:
		if Fits8(int64(int16(imm))) {
			a.opMem(p66, false, []byte{0x83}, byte(op), m, false)
			a.imm8(int8(imm))
			return
		}
		a.opMem(p66, false, []byte{0x81}, byte(op), m, false)
		a.imm16(int16(imm))
		return
	}
	w := wide(sz)
	if Fits8(int64(imm)) {
		a.opMem(pNone, w, []byte{0x83}, byte(op), m, false)
		a.imm8(int8(imm))
		return
	}
	a.opMem(pNone, w, []byte{0x81}, byte(op), m, false)
	a.imm32(imm)
}

// TestRR: flags of x & y (85 /r).
func (a *Asm) TestRR(sz Size, x, y Reg) {
	a.opRR(pNone, wide(sz), []byte{0x85}, byte(y), byte(x), false)
}

// TestRI: flags of r & imm (A9 id for rAX, else F7 /0 id; S8: A8 ib / F6 /0 ib).
func (a *Asm) TestRI(sz Size, r Reg, imm int32) {
	if sz == S8 {
		if r == AX {
			a.emit1(0xA8)
		} else {
			a.opRR(pNone, false, []byte{0xF6}, 0, byte(r), byteRex(r))
		}
		a.imm8(int8(imm))
		return
	}
	w := wide(sz)
	if r == AX {
		a.rex(w, 0, byte(NoReg), byte(NoReg), false)
		a.emit1(0xA9)
	} else {
		a.opRR(pNone, w, []byte{0xF7}, 0, byte(r), false)
	}
	a.imm32(imm)
}

// TestMI: flags of [m] & imm (F6 /0 ib for S8, F7 /0 id otherwise).
func (a *Asm) TestMI(sz Size, m Mem, imm int32) {
	switch sz {
	case S8:
		a.opMem(pNone, false, []byte{0xF6}, 0, m, false)
		a.imm8(int8(imm))
	case S16:
		a.opMem(p66, false, []byte{0xF7}, 0, m, false)
		a.imm16(int16(imm))
	default:
		a.opMem(pNone, wide(sz), []byte{0xF7}, 0, m, false)
		a.imm32(imm)
	}
}

// TestMR: flags of [m] & r (85 /r).
func (a *Asm) TestMR(sz Size, m Mem, r Reg) {
	a.opMem(pNone, wide(sz), []byte{0x85}, byte(r), m, false)
}

// Imul: dst = dst * src, low bits (0F AF /r). OF/CF on signed overflow.
func (a *Asm) Imul(sz Size, dst, src Reg) {
	a.opRR(pNone, wide(sz), []byte{0x0F, 0xAF}, byte(dst), byte(src), false)
}

// ImulM: dst = dst * [m].
func (a *Asm) ImulM(sz Size, dst Reg, m Mem) {
	a.opMem(pNone, wide(sz), []byte{0x0F, 0xAF}, byte(dst), m, false)
}

// ImulRRI: dst = src * imm (6B /r ib or 69 /r id).
func (a *Asm) ImulRRI(sz Size, dst, src Reg, imm int32) {
	if Fits8(int64(imm)) {
		a.opRR(pNone, wide(sz), []byte{0x6B}, byte(dst), byte(src), false)
		a.imm8(int8(imm))
		return
	}
	a.opRR(pNone, wide(sz), []byte{0x69}, byte(dst), byte(src), false)
	a.imm32(imm)
}

func (a *Asm) unary(sz Size, digit byte, r Reg) {
	a.opRR(pNone, wide(sz), []byte{0xF7}, digit, byte(r), false)
}

// Not: r = ^r (F7 /2). No flags.
func (a *Asm) Not(sz Size, r Reg) { a.unary(sz, 2, r) }

// Neg: r = -r (F7 /3). OF set for the minimum value.
func (a *Asm) Neg(sz Size, r Reg) { a.unary(sz, 3, r) }

// Idiv: signed rDX:rAX / r, quotient in rAX, remainder in rDX (F7 /7).
// Faults (#DE) on a zero divisor or an overflowing quotient.
func (a *Asm) Idiv(sz Size, r Reg) { a.unary(sz, 7, r) }

// Div: unsigned rDX:rAX / r (F7 /6). Faults on a zero divisor.
func (a *Asm) Div(sz Size, r Reg) { a.unary(sz, 6, r) }

// Cdq sign-extends eAX into eDX (99); with S64 it is cqo (REX.W 99).
func (a *Asm) Cdq(sz Size) {
	if wide(sz) {
		a.emit1(0x48)
	}
	a.emit1(0x99)
}

// Inc / Dec: r += 1 / r -= 1 (FF /0, FF /1). CF unchanged.
func (a *Asm) Inc(sz Size, r Reg) { a.opRR(pNone, wide(sz), []byte{0xFF}, 0, byte(r), false) }
func (a *Asm) Dec(sz Size, r Reg) { a.opRR(pNone, wide(sz), []byte{0xFF}, 1, byte(r), false) }

// IncM / DecM operate on memory.
func (a *Asm) IncM(sz Size, m Mem) { a.opMem(pNone, wide(sz), []byte{0xFF}, 0, m, false) }
func (a *Asm) DecM(sz Size, m Mem) { a.opMem(pNone, wide(sz), []byte{0xFF}, 1, m, false) }

// ShiftRI: r = r shift n (D1 /d for n == 1, else C1 /d ib). The hardware
// masks n to 5 bits (S32) or 6 bits (S64).
func (a *Asm) ShiftRI(sz Size, op Shift, r Reg, n uint8) {
	if n == 1 {
		a.opRR(pNone, wide(sz), []byte{0xD1}, byte(op), byte(r), false)
		return
	}
	a.opRR(pNone, wide(sz), []byte{0xC1}, byte(op), byte(r), false)
	a.emit1(n)
}

// ShiftRCL: r = r shift CL (D3 /d), count masked as for ShiftRI.
func (a *Asm) ShiftRCL(sz Size, op Shift, r Reg) {
	a.opRR(pNone, wide(sz), []byte{0xD3}, byte(op), byte(r), false)
}

// Bt: CF = bit n of r (0F BA /4 ib).
func (a *Asm) Bt(sz Size, r Reg, n uint8) {
	a.opRR(pNone, wide(sz), []byte{0x0F, 0xBA}, 4, byte(r), false)
	a.emit1(n)
}

// Btc: complement bit n of r (0F BA /7 ib), CF = old bit.
func (a *Asm) Btc(sz Size, r Reg, n uint8) {
	a.opRR(pNone, wide(sz), []byte{0x0F, 0xBA}, 7, byte(r), false)
	a.emit1(n)
}

// Btr: clear bit n of r (0F BA /6 ib), CF = old bit.
func (a *Asm) Btr(sz Size, r Reg, n uint8) {
	a.opRR(pNone, wide(sz), []byte{0x0F, 0xBA}, 6, byte(r), false)
	a.emit1(n)
}

// Push / Pop a 64-bit register.
func (a *Asm) Push(r Reg) {
	a.rex(false, 0, byte(NoReg), byte(r), false)
	a.emit1(0x50 + byte(r)&7)
}
func (a *Asm) Pop(r Reg) {
	a.rex(false, 0, byte(NoReg), byte(r), false)
	a.emit1(0x58 + byte(r)&7)
}

// --- control ---

// Jcc branches to l on cc (0F 80+cc rel32).
func (a *Asm) Jcc(cc Cond, l Label) {
	a.emit(0x0F, 0x80|byte(cc))
	a.rel32(l)
}

// Jcc8 branches to l on cc with a rel8 (70+cc rel8). Finish fails with
// ErrRange if l is out of reach.
func (a *Asm) Jcc8(cc Cond, l Label) {
	a.emit1(0x70 | byte(cc))
	a.rel8(l)
}

// Jmp jumps to l (E9 rel32).
func (a *Asm) Jmp(l Label) { a.emit1(0xE9); a.rel32(l) }

// Jmp8 jumps to l with a rel8 (EB rel8).
func (a *Asm) Jmp8(l Label) { a.emit1(0xEB); a.rel8(l) }

// Call calls l (E8 rel32): pushes the return address.
func (a *Asm) Call(l Label) { a.emit1(0xE8); a.rel32(l) }

// JmpR jumps to the address in r (FF /4).
func (a *Asm) JmpR(r Reg) { a.opRR(pNone, false, []byte{0xFF}, 4, byte(r), false) }

// JmpM jumps to the address stored at m (FF /4).
func (a *Asm) JmpM(m Mem) { a.opMem(pNone, false, []byte{0xFF}, 4, m, false) }

// CallR calls the address in r (FF /2).
func (a *Asm) CallR(r Reg) { a.opRR(pNone, false, []byte{0xFF}, 2, byte(r), false) }

// CallM calls the address stored at m (FF /2).
func (a *Asm) CallM(m Mem) { a.opMem(pNone, false, []byte{0xFF}, 2, m, false) }

// Ret returns (C3).
func (a *Asm) Ret() { a.emit1(0xC3) }

// Ud2 raises #UD (0F 0B).
func (a *Asm) Ud2() { a.emit(0x0F, 0x0B) }

// Int3 is a breakpoint (CC).
func (a *Asm) Int3() { a.emit1(0xCC) }

// Nop emits a one-byte nop (90).
func (a *Asm) Nop() { a.emit1(0x90) }

// nops are the recommended multi-byte nops (Intel SDM, NOP), lengths 1..9.
var nops = [10][]byte{
	nil,
	{0x90},
	{0x66, 0x90},
	{0x0F, 0x1F, 0x00},
	{0x0F, 0x1F, 0x40, 0x00},
	{0x0F, 0x1F, 0x44, 0x00, 0x00},
	{0x66, 0x0F, 0x1F, 0x44, 0x00, 0x00},
	{0x0F, 0x1F, 0x80, 0x00, 0x00, 0x00, 0x00},
	{0x0F, 0x1F, 0x84, 0x00, 0x00, 0x00, 0x00, 0x00},
	{0x66, 0x0F, 0x1F, 0x84, 0x00, 0x00, 0x00, 0x00, 0x00},
}

// Nops emits n bytes of multi-byte nops.
func (a *Asm) Nops(n int) {
	for n > 0 {
		k := n
		if k > 9 {
			k = 9
		}
		a.emit(nops[k]...)
		n -= k
	}
}

// Align pads with nops to a multiple of n (a power of two).
func (a *Asm) Align(n int) {
	if n <= 0 || n&(n-1) != 0 {
		panic(fmt.Sprintf("amd64: bad alignment %d", n))
	}
	a.Nops((n - len(a.B)%n) % n)
}

// AlignData pads with zero bytes to a multiple of n (for data, not code).
func (a *Asm) AlignData(n int) {
	for len(a.B)%n != 0 {
		a.emit1(0)
	}
}

// Data32Diff emits a 32-bit little-endian l - base, resolved by Finish
// (jump-table entries).
func (a *Asm) Data32Diff(l, base Label) {
	a.checkLabel(l)
	a.checkLabel(base)
	at := int32(len(a.B))
	a.fixups = append(a.fixups, fixup{kind: fixDiff32, at: at, label: l, base: base})
	a.imm32(0)
}

// Data64 emits a little-endian 64-bit word.
func (a *Asm) Data64(v uint64) { a.imm64(v) }

// Bytes emits raw bytes.
func (a *Asm) Bytes(b ...byte) { a.emit(b...) }

// --- SSE2 scalar double ---

func (a *Asm) sseRR(pfx byte, w bool, op byte, x, y byte) {
	a.opRR(pfx, w, []byte{0x0F, op}, x, y, false)
}

// MovsdLoad: x = [m] (F2 0F 10 /r), upper lane zeroed.
func (a *Asm) MovsdLoad(x Xmm, m Mem) { a.opMem(pF2, false, []byte{0x0F, 0x10}, byte(x), m, false) }

// MovsdStore: [m] = low double of x (F2 0F 11 /r).
func (a *Asm) MovsdStore(m Mem, x Xmm) {
	a.opMem(pF2, false, []byte{0x0F, 0x11}, byte(x), m, false)
}

// MovsdLoadLabel: x = [rip+l].
func (a *Asm) MovsdLoadLabel(x Xmm, l Label) {
	a.checkLabel(l)
	a.opRip(pF2, false, []byte{0x0F, 0x10}, byte(x), l, 0)
}

// Movapd: x = y, full register copy (66 0F 28 /r).
func (a *Asm) Movapd(x, y Xmm) { a.sseRR(p66, false, 0x28, byte(x), byte(y)) }

// SSE scalar double arithmetic: x = x op y.
func (a *Asm) Addsd(x, y Xmm)  { a.sseRR(pF2, false, 0x58, byte(x), byte(y)) }
func (a *Asm) Mulsd(x, y Xmm)  { a.sseRR(pF2, false, 0x59, byte(x), byte(y)) }
func (a *Asm) Subsd(x, y Xmm)  { a.sseRR(pF2, false, 0x5C, byte(x), byte(y)) }
func (a *Asm) Divsd(x, y Xmm)  { a.sseRR(pF2, false, 0x5E, byte(x), byte(y)) }
func (a *Asm) Sqrtsd(x, y Xmm) { a.sseRR(pF2, false, 0x51, byte(x), byte(y)) }
func (a *Asm) Minsd(x, y Xmm)  { a.sseRR(pF2, false, 0x5D, byte(x), byte(y)) }
func (a *Asm) Maxsd(x, y Xmm)  { a.sseRR(pF2, false, 0x5F, byte(x), byte(y)) }

// SSE scalar double arithmetic with a memory operand: x = x op [m].
func (a *Asm) sdM(op byte, x Xmm, m Mem) { a.opMem(pF2, false, []byte{0x0F, op}, byte(x), m, false) }
func (a *Asm) AddsdM(x Xmm, m Mem)       { a.sdM(0x58, x, m) }
func (a *Asm) MulsdM(x Xmm, m Mem)       { a.sdM(0x59, x, m) }
func (a *Asm) SubsdM(x Xmm, m Mem)       { a.sdM(0x5C, x, m) }
func (a *Asm) DivsdM(x Xmm, m Mem)       { a.sdM(0x5E, x, m) }

// Ucomisd compares x with y (66 0F 2E /r): unordered ZF=PF=CF=1, x<y CF=1,
// x==y ZF=1, x>y all three 0; OF, SF, AF cleared.
func (a *Asm) Ucomisd(x, y Xmm) { a.sseRR(p66, false, 0x2E, byte(x), byte(y)) }

// UcomisdM compares x with [m].
func (a *Asm) UcomisdM(x Xmm, m Mem) { a.opMem(p66, false, []byte{0x0F, 0x2E}, byte(x), m, false) }

// Bitwise packed-double ops: x = x op y on the full register.
func (a *Asm) Xorpd(x, y Xmm)  { a.sseRR(p66, false, 0x57, byte(x), byte(y)) }
func (a *Asm) Andpd(x, y Xmm)  { a.sseRR(p66, false, 0x54, byte(x), byte(y)) }
func (a *Asm) Andnpd(x, y Xmm) { a.sseRR(p66, false, 0x55, byte(x), byte(y)) }
func (a *Asm) Orpd(x, y Xmm)   { a.sseRR(p66, false, 0x56, byte(x), byte(y)) }

// MovqXR: x = r as 64 bits, upper lane zeroed (66 REX.W 0F 6E /r).
func (a *Asm) MovqXR(x Xmm, r Reg) { a.sseRR(p66, true, 0x6E, byte(x), byte(r)) }

// MovqRX: r = low 64 bits of x (66 REX.W 0F 7E /r).
func (a *Asm) MovqRX(r Reg, x Xmm) { a.sseRR(p66, true, 0x7E, byte(x), byte(r)) }

// Cvttsd2si: r = truncate(x) (F2 0F 2C /r). Out of range or NaN gives the
// "integer indefinite" 0x80000000 (S32) or 0x8000000000000000 (S64).
func (a *Asm) Cvttsd2si(sz Size, r Reg, x Xmm) { a.sseRR(pF2, wide(sz), 0x2C, byte(r), byte(x)) }

// Cvttsd2siM: r = truncate([m]).
func (a *Asm) Cvttsd2siM(sz Size, r Reg, m Mem) {
	a.opMem(pF2, wide(sz), []byte{0x0F, 0x2C}, byte(r), m, false)
}

// Cvtsd2si: r = round(x) by MXCSR (round to nearest even by default).
func (a *Asm) Cvtsd2si(sz Size, r Reg, x Xmm) { a.sseRR(pF2, wide(sz), 0x2D, byte(r), byte(x)) }

// Cvtsi2sd: x = double(r), the low lane only (F2 0F 2A /r); S32 reads a
// signed 32-bit integer.
func (a *Asm) Cvtsi2sd(sz Size, x Xmm, r Reg) { a.sseRR(pF2, wide(sz), 0x2A, byte(x), byte(r)) }

// Cvtsi2sdM: x = double([m]).
func (a *Asm) Cvtsi2sdM(sz Size, x Xmm, m Mem) {
	a.opMem(pF2, wide(sz), []byte{0x0F, 0x2A}, byte(x), m, false)
}

// Movmskpd: r = sign bits of the two lanes (66 0F 50 /r).
func (a *Asm) Movmskpd(r Reg, x Xmm) { a.sseRR(p66, false, 0x50, byte(r), byte(x)) }

// Cvtsd2ss / Cvtss2sd convert between float32 and float64 lanes.
func (a *Asm) Cvtsd2ss(x, y Xmm) { a.sseRR(pF2, false, 0x5A, byte(x), byte(y)) }
func (a *Asm) Cvtss2sd(x, y Xmm) { a.sseRR(pF3, false, 0x5A, byte(x), byte(y)) }

// MovssLoad / MovssStore move a float32.
func (a *Asm) MovssLoad(x Xmm, m Mem) { a.opMem(pF3, false, []byte{0x0F, 0x10}, byte(x), m, false) }
func (a *Asm) MovssStore(m Mem, x Xmm) {
	a.opMem(pF3, false, []byte{0x0F, 0x11}, byte(x), m, false)
}
