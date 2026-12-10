package amd64

import (
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moejs/internal/jit/masm/asmoracle"
)

// The oracle test assembles the Intel-syntax text of every case with GNU as
// and compares the bytes. Cases cover every encoder method, every register
// in every operand position, and memory operands across base, index,
// scale and displacement sizes.

var r64 = [16]string{"rax", "rcx", "rdx", "rbx", "rsp", "rbp", "rsi", "rdi", "r8", "r9", "r10", "r11", "r12", "r13", "r14", "r15"}
var r32 = [16]string{"eax", "ecx", "edx", "ebx", "esp", "ebp", "esi", "edi", "r8d", "r9d", "r10d", "r11d", "r12d", "r13d", "r14d", "r15d"}
var r16 = [16]string{"ax", "cx", "dx", "bx", "sp", "bp", "si", "di", "r8w", "r9w", "r10w", "r11w", "r12w", "r13w", "r14w", "r15w"}
var r8n = [16]string{"al", "cl", "dl", "bl", "spl", "bpl", "sil", "dil", "r8b", "r9b", "r10b", "r11b", "r12b", "r13b", "r14b", "r15b"}

func rn(sz Size, r Reg) string {
	switch sz {
	case S8:
		return r8n[r]
	case S16:
		return r16[r]
	case S32:
		return r32[r]
	}
	return r64[r]
}

func ptr(sz Size) string {
	switch sz {
	case S8:
		return "byte ptr "
	case S16:
		return "word ptr "
	case S32:
		return "dword ptr "
	case S64:
		return "qword ptr "
	}
	return ""
}

func memStr(sz Size, m Mem) string {
	var b strings.Builder
	b.WriteString(ptr(sz))
	b.WriteString("[")
	b.WriteString(r64[m.Base])
	if m.Index != NoReg {
		fmt.Fprintf(&b, " + %s*%d", r64[m.Index], m.Scale)
	}
	if m.Disp > 0 {
		fmt.Fprintf(&b, " + %d", m.Disp)
	} else if m.Disp < 0 {
		fmt.Fprintf(&b, " - %d", -int64(m.Disp))
	}
	b.WriteString("]")
	return b.String()
}

var allRegs = []Reg{AX, CX, DX, BX, SP, BP, SI, DI, R8, R9, R10, R11, R12, R13, R14, R15}

var disps = []int32{0, 1, -1, 8, 127, -128, 128, -129, 0x1000, -0x1000, 0x7fffffff, -0x80000000}

// memSmall is a sample of memory operands that covers every special case
// of ModRM/SIB (rsp/r12 base, rbp/r13 base with zero disp, high index).
func memSmall() []Mem {
	var ms []Mem
	for _, b := range allRegs {
		for _, d := range []int32{0, -8, 300} {
			ms = append(ms, M(b, d))
		}
	}
	for _, x := range []Reg{AX, BP, R12, R13, R15} {
		for _, b := range []Reg{SP, BP, R12, R13, CX, R9} {
			ms = append(ms, MX(b, x, 8, 16), MX(b, x, 1, 0))
		}
	}
	return ms
}

// memAll is every base, index, scale and a range of displacements.
func memAll() []Mem {
	var ms []Mem
	for _, b := range allRegs {
		for _, d := range disps {
			ms = append(ms, M(b, d))
		}
		for _, x := range allRegs {
			if x == SP {
				continue
			}
			for _, s := range []uint8{1, 2, 4, 8} {
				for _, d := range []int32{0, 64, -200} {
					ms = append(ms, MX(b, x, s, d))
				}
			}
		}
	}
	return ms
}

var imms = []int32{0, 1, -1, 127, -128, 128, -129, 0x7fff, 0x12345678, -0x80000000, 0x7fffffff}

var conds = []Cond{CcO, CcNO, CcB, CcAE, CcE, CcNE, CcBE, CcA, CcS, CcNS, CcP, CcNP, CcL, CcGE, CcLE, CcG}

var aluOps = []Alu{AluAdd, AluOr, AluAdc, AluSbb, AluAnd, AluSub, AluXor, AluCmp}

type ocase struct {
	src  string
	emit func(a *Asm)
}

func oracleCases() []ocase {
	var cs []ocase
	add := func(src string, f func(a *Asm)) { cs = append(cs, ocase{src, f}) }
	both := []Size{S32, S64}
	xs := func(i int) string { return fmt.Sprintf("xmm%d", i) }

	// moves
	for _, sz := range both {
		for _, d := range allRegs {
			for _, s := range allRegs {
				add(fmt.Sprintf("mov %s, %s", rn(sz, d), rn(sz, s)), func(a *Asm) { a.MovRR(sz, d, s) })
				add(fmt.Sprintf("{load} mov %s, %s", rn(sz, d), rn(sz, s)), func(a *Asm) { a.MovRRLoadForm(sz, d, s) })
			}
		}
	}
	for _, r := range allRegs {
		for _, v := range []uint32{0, 1, 0x7fffffff, 0x80000000, 0xffffffff} {
			add(fmt.Sprintf("mov %s, %d", r32[r], v), func(a *Asm) { a.MovImm32(r, v) })
		}
		for _, v := range []int32{-1, -0x80000000, 5} {
			add(fmt.Sprintf("mov %s, %d", r64[r], v), func(a *Asm) { a.MovImmS32(r, v) })
		}
		for _, v := range []uint64{0, 0x123456789abcdef0, 0xffffffffffffffff, 0x8000000000000000} {
			add(fmt.Sprintf("movabs %s, %d", r64[r], int64(v)), func(a *Asm) { a.MovImm64(r, v) })
		}
	}
	for _, m := range memAll() {
		add(fmt.Sprintf("mov rax, %s", memStr(S64, m)), func(a *Asm) { a.Load(S64, AX, m) })
	}
	for _, m := range memSmall() {
		for _, r := range allRegs {
			for _, sz := range both {
				add(fmt.Sprintf("mov %s, %s", rn(sz, r), memStr(sz, m)), func(a *Asm) { a.Load(sz, r, m) })
			}
			for _, sz := range []Size{S8, S16, S32, S64} {
				add(fmt.Sprintf("mov %s, %s", memStr(sz, m), rn(sz, r)), func(a *Asm) { a.Store(sz, m, r) })
			}
			add(fmt.Sprintf("lea %s, %s", r64[r], memStr(0, m)), func(a *Asm) { a.Lea(r, m) })
			add(fmt.Sprintf("lea %s, %s", r32[r], memStr(0, m)), func(a *Asm) { a.Lea32(r, m) })
		}
		for _, r := range []Reg{AX, DI, R9, R15} {
			add(fmt.Sprintf("movzx %s, %s", r32[r], memStr(S8, m)), func(a *Asm) { a.Movzx(S8, r, m) })
			add(fmt.Sprintf("movzx %s, %s", r32[r], memStr(S16, m)), func(a *Asm) { a.Movzx(S16, r, m) })
			add(fmt.Sprintf("movsx %s, %s", r64[r], memStr(S8, m)), func(a *Asm) { a.Movsx(S8, r, m) })
			add(fmt.Sprintf("movsx %s, %s", r64[r], memStr(S16, m)), func(a *Asm) { a.Movsx(S16, r, m) })
			add(fmt.Sprintf("movsxd %s, %s", r64[r], memStr(S32, m)), func(a *Asm) { a.Movsx(S32, r, m) })
		}
		for _, v := range imms {
			add(fmt.Sprintf("mov %s, %d", memStr(S8, m), int8(v)), func(a *Asm) { a.StoreImm(S8, m, v) })
			add(fmt.Sprintf("mov %s, %d", memStr(S16, m), int16(v)), func(a *Asm) { a.StoreImm(S16, m, v) })
			add(fmt.Sprintf("mov %s, %d", memStr(S32, m), v), func(a *Asm) { a.StoreImm(S32, m, v) })
			add(fmt.Sprintf("mov %s, %d", memStr(S64, m), v), func(a *Asm) { a.StoreImm(S64, m, v) })
		}
	}
	for _, d := range allRegs {
		for _, s := range allRegs {
			add(fmt.Sprintf("movzx %s, %s", r32[d], r8n[s]), func(a *Asm) { a.MovzxRR(S8, d, s) })
			add(fmt.Sprintf("movzx %s, %s", r32[d], r16[s]), func(a *Asm) { a.MovzxRR(S16, d, s) })
			add(fmt.Sprintf("movsx %s, %s", r64[d], r8n[s]), func(a *Asm) { a.MovsxRR(S8, d, s) })
			add(fmt.Sprintf("movsx %s, %s", r64[d], r16[s]), func(a *Asm) { a.MovsxRR(S16, d, s) })
			add(fmt.Sprintf("movsxd %s, %s", r64[d], r32[s]), func(a *Asm) { a.MovsxRR(S32, d, s) })
			if !(d == AX && s == AX) {
				add(fmt.Sprintf("xchg %s, %s", r64[d], r64[s]), func(a *Asm) { a.Xchg(d, s) })
			}
			for _, c := range conds {
				for _, sz := range both {
					add(fmt.Sprintf("cmov%s %s, %s", c, rn(sz, d), rn(sz, s)), func(a *Asm) { a.Cmov(sz, c, d, s) })
				}
			}
			add(fmt.Sprintf("or %s, %s", r8n[d], r8n[s]), func(a *Asm) { a.AluRR8(AluOr, d, s) })
			add(fmt.Sprintf("and %s, %s", r8n[d], r8n[s]), func(a *Asm) { a.AluRR8(AluAnd, d, s) })
		}
		for _, c := range conds {
			add(fmt.Sprintf("set%s %s", c, r8n[d]), func(a *Asm) { a.Setcc(c, d) })
		}
	}
	for _, r := range allRegs {
		l := r
		add(fmt.Sprintf("lea %s, [rip + 1f]\n1:", r64[r]), func(a *Asm) { x := a.NewLabel(); a.LeaLabel(l, x); a.Bind(x) })
		add(fmt.Sprintf("1: lea %s, [rip + 1b]", r64[r]), func(a *Asm) { x := a.NewLabel(); a.Bind(x); a.LeaLabel(l, x) })
	}

	// ALU
	for _, op := range aluOps {
		for _, sz := range both {
			for _, d := range allRegs {
				for _, s := range allRegs {
					add(fmt.Sprintf("%s %s, %s", op, rn(sz, d), rn(sz, s)), func(a *Asm) { a.AluRR(sz, op, d, s) })
				}
				for _, v := range imms {
					add(fmt.Sprintf("%s %s, %d", op, rn(sz, d), v), func(a *Asm) { a.AluRI(sz, op, d, v) })
				}
			}
			for _, m := range memSmall() {
				for _, r := range []Reg{AX, SP, R8, R15} {
					add(fmt.Sprintf("%s %s, %s", op, rn(sz, r), memStr(sz, m)), func(a *Asm) { a.AluRM(sz, op, r, m) })
					add(fmt.Sprintf("%s %s, %s", op, memStr(sz, m), rn(sz, r)), func(a *Asm) { a.AluMR(sz, op, m, r) })
				}
				for _, v := range []int32{0, -1, 127, 128, 0x12345678} {
					add(fmt.Sprintf("%s %s, %d", op, memStr(sz, m), v), func(a *Asm) { a.AluMI(sz, op, m, v) })
				}
			}
		}
		for _, m := range memSmall() {
			for _, v := range []int32{0, 1, -1, 127, -128} {
				add(fmt.Sprintf("%s %s, %d", op, memStr(S8, m), int8(v)), func(a *Asm) { a.AluMI(S8, op, m, v) })
			}
			for _, v := range []int32{0, 1, -1, 127, -128, 128, 0x1234, -0x8000} {
				add(fmt.Sprintf("%s %s, %d", op, memStr(S16, m), int16(v)), func(a *Asm) { a.AluMI(S16, op, m, v) })
			}
		}
	}
	for _, sz := range both {
		for _, d := range allRegs {
			for _, s := range allRegs {
				add(fmt.Sprintf("test %s, %s", rn(sz, d), rn(sz, s)), func(a *Asm) { a.TestRR(sz, d, s) })
				add(fmt.Sprintf("imul %s, %s", rn(sz, d), rn(sz, s)), func(a *Asm) { a.Imul(sz, d, s) })
				for _, v := range []int32{3, -100, 1000, 0x12345678} {
					add(fmt.Sprintf("imul %s, %s, %d", rn(sz, d), rn(sz, s), v), func(a *Asm) { a.ImulRRI(sz, d, s, v) })
				}
			}
			for _, v := range imms {
				add(fmt.Sprintf("test %s, %d", rn(sz, d), v), func(a *Asm) { a.TestRI(sz, d, v) })
			}
			add(fmt.Sprintf("not %s", rn(sz, d)), func(a *Asm) { a.Not(sz, d) })
			add(fmt.Sprintf("neg %s", rn(sz, d)), func(a *Asm) { a.Neg(sz, d) })
			add(fmt.Sprintf("idiv %s", rn(sz, d)), func(a *Asm) { a.Idiv(sz, d) })
			add(fmt.Sprintf("div %s", rn(sz, d)), func(a *Asm) { a.Div(sz, d) })
			add(fmt.Sprintf("inc %s", rn(sz, d)), func(a *Asm) { a.Inc(sz, d) })
			add(fmt.Sprintf("dec %s", rn(sz, d)), func(a *Asm) { a.Dec(sz, d) })
			for _, sh := range []Shift{Rol, Ror, Shl, Shr, Sar} {
				for _, n := range []uint8{1, 2, 31, 63} {
					add(fmt.Sprintf("%s %s, %d", sh, rn(sz, d), n), func(a *Asm) { a.ShiftRI(sz, sh, d, n) })
				}
				add(fmt.Sprintf("%s %s, cl", sh, rn(sz, d)), func(a *Asm) { a.ShiftRCL(sz, sh, d) })
			}
			for _, n := range []uint8{0, 5, 31} {
				add(fmt.Sprintf("bt %s, %d", rn(sz, d), n), func(a *Asm) { a.Bt(sz, d, n) })
				add(fmt.Sprintf("btc %s, %d", rn(sz, d), n), func(a *Asm) { a.Btc(sz, d, n) })
				add(fmt.Sprintf("btr %s, %d", rn(sz, d), n), func(a *Asm) { a.Btr(sz, d, n) })
			}
		}
		for _, m := range memSmall() {
			add(fmt.Sprintf("imul %s, %s", rn(sz, R9), memStr(sz, m)), func(a *Asm) { a.ImulM(sz, R9, m) })
			add(fmt.Sprintf("inc %s", memStr(sz, m)), func(a *Asm) { a.IncM(sz, m) })
			add(fmt.Sprintf("dec %s", memStr(sz, m)), func(a *Asm) { a.DecM(sz, m) })
			add(fmt.Sprintf("test %s, %s", memStr(sz, m), rn(sz, R11)), func(a *Asm) { a.TestMR(sz, m, R11) })
		}
		add(map[Size]string{S32: "cdq", S64: "cqo"}[sz], func(a *Asm) { a.Cdq(sz) })
	}
	for _, d := range allRegs {
		for _, v := range []int32{0, 1, -1, 127, -128} {
			add(fmt.Sprintf("test %s, %d", r8n[d], int8(v)), func(a *Asm) { a.TestRI(S8, d, v) })
		}
		for _, n := range []uint8{32, 63} {
			add(fmt.Sprintf("bt %s, %d", r64[d], n), func(a *Asm) { a.Bt(S64, d, n) })
		}
		add(fmt.Sprintf("push %s", r64[d]), func(a *Asm) { a.Push(d) })
		add(fmt.Sprintf("pop %s", r64[d]), func(a *Asm) { a.Pop(d) })
		add(fmt.Sprintf("jmp %s", r64[d]), func(a *Asm) { a.JmpR(d) })
		add(fmt.Sprintf("call %s", r64[d]), func(a *Asm) { a.CallR(d) })
	}
	for _, m := range memSmall() {
		for _, sz := range []Size{S8, S16, S32, S64} {
			for _, v := range []int32{1, 0x7f, -1} {
				vv := v
				switch sz {
				case S8:
					vv = int32(int8(v))
				case S16:
					vv = int32(int16(v))
				}
				add(fmt.Sprintf("test %s, %d", memStr(sz, m), vv), func(a *Asm) { a.TestMI(sz, m, v) })
			}
		}
		add(fmt.Sprintf("jmp %s", memStr(S64, m)), func(a *Asm) { a.JmpM(m) })
		add(fmt.Sprintf("call %s", memStr(S64, m)), func(a *Asm) { a.CallM(m) })
	}

	// control flow with labels
	for _, c := range conds {
		add(fmt.Sprintf("{disp32} j%s 1f\n1:", c), func(a *Asm) { l := a.NewLabel(); a.Jcc(c, l); a.Bind(l) })
		add(fmt.Sprintf("1: nop\n{disp32} j%s 1b", c), func(a *Asm) { l := a.NewLabel(); a.Bind(l); a.Nop(); a.Jcc(c, l) })
		add(fmt.Sprintf("j%s 1f\n.fill 100, 1, 0x90\n1:", c), func(a *Asm) { l := a.NewLabel(); a.Jcc8(c, l); a.Bytes(fill(100)...); a.Bind(l) })
		add(fmt.Sprintf("1: .fill 120, 1, 0x90\nj%s 1b", c), func(a *Asm) { l := a.NewLabel(); a.Bind(l); a.Bytes(fill(120)...); a.Jcc8(c, l) })
		add(fmt.Sprintf("{disp32} j%s 1f\n.fill 5000, 1, 0x90\n1:", c), func(a *Asm) { l := a.NewLabel(); a.Jcc(c, l); a.Bytes(fill(5000)...); a.Bind(l) })
	}
	add("{disp32} jmp 1f\n1:", func(a *Asm) { l := a.NewLabel(); a.Jmp(l); a.Bind(l) })
	add("1: {disp32} jmp 1b", func(a *Asm) { l := a.NewLabel(); a.Bind(l); a.Jmp(l) })
	add("jmp 1f\n.fill 127, 1, 0x90\n1:", func(a *Asm) { l := a.NewLabel(); a.Jmp8(l); a.Bytes(fill(127)...); a.Bind(l) })
	add("1: .fill 126, 1, 0x90\njmp 1b", func(a *Asm) { l := a.NewLabel(); a.Bind(l); a.Bytes(fill(126)...); a.Jmp8(l) })
	add("call 1f\n1:", func(a *Asm) { l := a.NewLabel(); a.Call(l); a.Bind(l) })
	add("1: call 1b", func(a *Asm) { l := a.NewLabel(); a.Bind(l); a.Call(l) })
	add("ret", func(a *Asm) { a.Ret() })
	add("ud2", func(a *Asm) { a.Ud2() })
	add("int3", func(a *Asm) { a.Int3() })
	add("nop", func(a *Asm) { a.Nop() })
	add("2: .long 1f - 2b\n.long 3f - 2b\n.fill 10, 1, 0x90\n1: nop\n3:", func(a *Asm) {
		b, l1, l3 := a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.Bind(b)
		a.Data32Diff(l1, b)
		a.Data32Diff(l3, b)
		a.Bytes(fill(10)...)
		a.Bind(l1)
		a.Nop()
		a.Bind(l3)
	})
	add("2: .long 2b - 1f\n1:", func(a *Asm) {
		target, base := a.NewLabel(), a.NewLabel()
		a.Bind(target)
		a.Data32Diff(target, base)
		a.Bind(base)
	})
	add(".quad 0x123456789abcdef0", func(a *Asm) { a.Data64(0x123456789abcdef0) })

	// SSE
	for i := 0; i < 16; i++ {
		for j := 0; j < 16; j++ {
			x, y := Xmm(i), Xmm(j)
			ops := []struct {
				name string
				f    func(a *Asm)
			}{
				{"addsd", func(a *Asm) { a.Addsd(x, y) }},
				{"subsd", func(a *Asm) { a.Subsd(x, y) }},
				{"mulsd", func(a *Asm) { a.Mulsd(x, y) }},
				{"divsd", func(a *Asm) { a.Divsd(x, y) }},
				{"sqrtsd", func(a *Asm) { a.Sqrtsd(x, y) }},
				{"minsd", func(a *Asm) { a.Minsd(x, y) }},
				{"maxsd", func(a *Asm) { a.Maxsd(x, y) }},
				{"ucomisd", func(a *Asm) { a.Ucomisd(x, y) }},
				{"xorpd", func(a *Asm) { a.Xorpd(x, y) }},
				{"andpd", func(a *Asm) { a.Andpd(x, y) }},
				{"andnpd", func(a *Asm) { a.Andnpd(x, y) }},
				{"orpd", func(a *Asm) { a.Orpd(x, y) }},
				{"movapd", func(a *Asm) { a.Movapd(x, y) }},
				{"cvtsd2ss", func(a *Asm) { a.Cvtsd2ss(x, y) }},
				{"cvtss2sd", func(a *Asm) { a.Cvtss2sd(x, y) }},
			}
			for _, o := range ops {
				add(fmt.Sprintf("%s %s, %s", o.name, xs(i), xs(j)), o.f)
			}
		}
		x := Xmm(i)
		for _, r := range allRegs {
			add(fmt.Sprintf("movq %s, %s", xs(i), r64[r]), func(a *Asm) { a.MovqXR(x, r) })
			add(fmt.Sprintf("movq %s, %s", r64[r], xs(i)), func(a *Asm) { a.MovqRX(r, x) })
			add(fmt.Sprintf("movmskpd %s, %s", r32[r], xs(i)), func(a *Asm) { a.Movmskpd(r, x) })
			for _, sz := range both {
				add(fmt.Sprintf("cvttsd2si %s, %s", rn(sz, r), xs(i)), func(a *Asm) { a.Cvttsd2si(sz, r, x) })
				add(fmt.Sprintf("cvtsd2si %s, %s", rn(sz, r), xs(i)), func(a *Asm) { a.Cvtsd2si(sz, r, x) })
				add(fmt.Sprintf("cvtsi2sd %s, %s", xs(i), rn(sz, r)), func(a *Asm) { a.Cvtsi2sd(sz, x, r) })
			}
		}
		for _, m := range memSmall() {
			add(fmt.Sprintf("movsd %s, %s", xs(i), memStr(S64, m)), func(a *Asm) { a.MovsdLoad(x, m) })
			add(fmt.Sprintf("movsd %s, %s", memStr(S64, m), xs(i)), func(a *Asm) { a.MovsdStore(m, x) })
		}
		m := MX(R13, R9, 8, -24)
		add(fmt.Sprintf("addsd %s, %s", xs(i), memStr(S64, m)), func(a *Asm) { a.AddsdM(x, m) })
		add(fmt.Sprintf("subsd %s, %s", xs(i), memStr(S64, m)), func(a *Asm) { a.SubsdM(x, m) })
		add(fmt.Sprintf("mulsd %s, %s", xs(i), memStr(S64, m)), func(a *Asm) { a.MulsdM(x, m) })
		add(fmt.Sprintf("divsd %s, %s", xs(i), memStr(S64, m)), func(a *Asm) { a.DivsdM(x, m) })
		add(fmt.Sprintf("ucomisd %s, %s", xs(i), memStr(S64, m)), func(a *Asm) { a.UcomisdM(x, m) })
		add(fmt.Sprintf("movss %s, %s", xs(i), memStr(S32, m)), func(a *Asm) { a.MovssLoad(x, m) })
		add(fmt.Sprintf("movss %s, %s", memStr(S32, m), xs(i)), func(a *Asm) { a.MovssStore(m, x) })
		for _, sz := range both {
			add(fmt.Sprintf("cvttsd2si %s, %s", rn(sz, R12), memStr(S64, m)), func(a *Asm) { a.Cvttsd2siM(sz, R12, m) })
			add(fmt.Sprintf("cvtsi2sd %s, %s", xs(i), memStr(sz, m)), func(a *Asm) { a.Cvtsi2sdM(sz, x, m) })
		}
		add(fmt.Sprintf("movsd %s, [rip + 1f]\n1:", xs(i)), func(a *Asm) { l := a.NewLabel(); a.MovsdLoadLabel(x, l); a.Bind(l) })
	}
	return cs
}

func fill(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = 0x90
	}
	return b
}

func TestOracleAmd64(t *testing.T) {
	as := asmoracle.Find(t, "amd64")
	cs := oracleCases()
	cases := make([]asmoracle.Case, len(cs))
	a := New()
	for i, c := range cs {
		a.Reset()
		c.emit(a)
		b, err := a.Finish()
		cases[i] = asmoracle.Case{Src: c.src, Got: append([]byte(nil), b...), Err: err}
	}
	n := asmoracle.Check(t, as, ".intel_syntax noprefix", cases)
	if n < 10000 {
		t.Errorf("only %d cases", n)
	}
}
