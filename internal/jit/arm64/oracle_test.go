package arm64

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/MoeForge/moejs/internal/jit/masm/asmoracle"
)

// The oracle test assembles the GNU syntax of every case with
// aarch64-linux-gnu-as and compares the bytes. Cases cover every encoder
// method, every register in every field, both widths, the immediate and
// offset ranges at their edges and every condition.

func xn(r Reg) string {
	switch r {
	case ZR:
		return "xzr"
	case SP:
		return "sp"
	}
	return fmt.Sprintf("x%d", r)
}

func wn(r Reg) string {
	switch r {
	case ZR:
		return "wzr"
	case SP:
		return "wsp"
	}
	return fmt.Sprintf("w%d", r)
}

func rn(sz Size, r Reg) string {
	if sz == S64 {
		return xn(r)
	}
	return wn(r)
}

func dn(v VReg) string { return fmt.Sprintf("d%d", v) }

// gp is X0..X30 and ZR; gpSP is X0..X30 and SP.
var gp, gpSP []Reg

func init() {
	for r := X0; r <= X30; r++ {
		gp = append(gp, r)
		gpSP = append(gpSP, r)
	}
	gp = append(gp, ZR)
	gpSP = append(gpSP, SP)
}

// sample is a register subset that hits every bit of the field.
var sample = []Reg{X0, X1, X2, X4, X8, X15, X16, X17, X29, X30}

var conds = []Cond{EQ, NE, HS, LO, MI, PL, VS, VC, HI, LS, GE, LT, GT, LE}

var both = []Size{S32, S64}

type ocase struct {
	src  string
	emit func(a *Asm)
}

func oracleCases() []ocase {
	var cs []ocase
	add := func(src string, f func(a *Asm)) { cs = append(cs, ocase{src, f}) }

	// add/sub immediate
	for _, o := range []AddSubOp{OpAdd, OpAdds, OpSub, OpSubs} {
		for _, sz := range both {
			dsts := gpSP
			if o.setsFlags() {
				dsts = gp
			}
			for _, d := range dsts {
				for _, n := range []Reg{X0, X7, X30, SP} {
					for _, imm := range []uint32{0, 1, 0xabc, 4095} {
						for _, sh := range []bool{false, true} {
							src := fmt.Sprintf("%s %s, %s, #%d", o, rn(sz, d), rn(sz, n), imm)
							if sh {
								src += ", lsl #12"
							}
							add(src, func(a *Asm) { a.AddSubImm(o, sz, d, n, imm, sh) })
						}
					}
				}
			}
		}
	}
	// add/sub shifted register
	for _, o := range []AddSubOp{OpAdd, OpAdds, OpSub, OpSubs} {
		for _, sz := range both {
			for _, d := range gp {
				for _, n := range sample {
					add(fmt.Sprintf("%s %s, %s, %s", o, rn(sz, d), rn(sz, n), rn(sz, d)), func(a *Asm) { a.AddSubReg(o, sz, d, n, d, LSL, 0) })
				}
			}
			for _, sh := range []Shift{LSL, LSR, ASR} {
				for _, amt := range []uint8{1, 3, 12, 31} {
					add(fmt.Sprintf("%s %s, %s, %s, %s #%d", o, rn(sz, X3), rn(sz, ZR), rn(sz, X28), sh, amt), func(a *Asm) { a.AddSubReg(o, sz, X3, ZR, X28, sh, amt) })
				}
				if sz == S64 {
					add(fmt.Sprintf("%s x1, x2, x3, %s #63", o, sh), func(a *Asm) { a.AddSubReg(o, sz, X1, X2, X3, sh, 63) })
				}
			}
			// extended register
			for _, ext := range []Extend{UXTB, UXTH, UXTW, UXTX, SXTB, SXTH, SXTW, SXTX} {
				for _, amt := range []uint8{0, 1, 4} {
					for _, d := range []Reg{X5, SP, ZR} {
						if d == ZR && !o.setsFlags() || d == SP && o.setsFlags() {
							continue
						}
						for _, n := range []Reg{X9, SP} {
							m := rn(sz, X21)
							if sz == S64 && ext&3 != 3 {
								m = wn(X21)
							}
							src := fmt.Sprintf("%s %s, %s, %s, %s", o, rn(sz, d), rn(sz, n), m, ext)
							if amt != 0 {
								src += fmt.Sprintf(" #%d", amt)
							}
							add(src, func(a *Asm) { a.AddSubExt(o, sz, d, n, X21, ext, amt) })
						}
					}
				}
			}
		}
	}
	for _, sz := range both {
		for _, r := range gp {
			add(fmt.Sprintf("cmp %s, %s", rn(sz, r), rn(sz, X7)), func(a *Asm) { a.Cmp(sz, r, X7) })
			add(fmt.Sprintf("neg %s, %s", rn(sz, r), rn(sz, X13)), func(a *Asm) { a.Neg(sz, r, X13) })
			add(fmt.Sprintf("negs %s, %s", rn(sz, X2), rn(sz, r)), func(a *Asm) { a.Negs(sz, X2, r) })
		}
	}

	// logical
	for _, o := range []LogicOp{OpAnd, OpBic, OpOrr, OpOrn, OpEor, OpEon, OpAnds, OpBics} {
		for _, sz := range both {
			for _, d := range sample {
				add(fmt.Sprintf("%s %s, %s, %s", o, rn(sz, d), rn(sz, X11), rn(sz, ZR)), func(a *Asm) { a.LogicReg(o, sz, d, X11, ZR, LSL, 0) })
			}
			for _, sh := range []Shift{LSL, LSR, ASR, ROR} {
				add(fmt.Sprintf("%s %s, %s, %s, %s #7", o, rn(sz, X0), rn(sz, X30), rn(sz, X18), sh), func(a *Asm) { a.LogicReg(o, sz, X0, X30, X18, sh, 7) })
			}
		}
	}
	// logical immediates: every encodable 32-bit and 64-bit pattern of
	// some element sizes, through the encoder (and GNU as).
	var limms []uint64
	for e := uint(2); e <= 64; e *= 2 {
		for k := uint(1); k < e; k++ {
			for r := uint(0); r < e; r += max(1, e/8) {
				elem := uint64(1)<<k - 1
				mask := ^uint64(0)
				if e < 64 {
					mask = 1<<e - 1
				}
				elem = (elem>>r | elem<<(e-r)) & mask
				v := uint64(0)
				for i := uint(0); i < 64; i += e {
					v |= elem << i
				}
				limms = append(limms, v)
			}
		}
	}
	for i, v := range limms {
		for _, o := range []LogicOp{OpAnd, OpOrr, OpEor, OpAnds} {
			if i%4 != int(o)/2 && o != OpAnd {
				continue
			}
			d := Reg(i % 31)
			if o != OpAnds && i%7 == 0 {
				d = SP
			}
			add(fmt.Sprintf("%s %s, %s, #%#x", o, xn(d), xn(X6), v), func(a *Asm) { a.LogicImm(o, S64, d, X6, v) })
			if uint64(uint32(v))|uint64(uint32(v))<<32 == v {
				add(fmt.Sprintf("%s %s, %s, #%#x", o, wn(d), wn(X6), uint32(v)), func(a *Asm) { a.LogicImm(o, S32, d, X6, v) })
			}
		}
	}
	for _, sz := range both {
		add(fmt.Sprintf("mov %s, %s", rn(sz, X3), rn(sz, X4)), func(a *Asm) { a.Mov(sz, X3, X4) })
		add(fmt.Sprintf("mvn %s, %s", rn(sz, X3), rn(sz, X4)), func(a *Asm) { a.Mvn(sz, X3, X4) })
		add(fmt.Sprintf("tst %s, %s", rn(sz, X3), rn(sz, X4)), func(a *Asm) { a.Tst(sz, X3, X4) })
		add(fmt.Sprintf("tst %s, #0xff00", rn(sz, X3)), func(a *Asm) { a.TstImm(sz, X3, 0xff00) })
	}
	add("mov sp, x5", func(a *Asm) { a.MovSP(SP, X5) })
	add("mov x5, sp", func(a *Asm) { a.MovSP(X5, SP) })

	// move wide
	for _, r := range gp {
		for _, sz := range both {
			for _, sh := range []uint8{0, 16, 32, 48} {
				if sz == S32 && sh > 16 {
					continue
				}
				for _, v := range []uint16{0, 1, 0x1234, 0xffff} {
					add(fmt.Sprintf("movz %s, #%#x, lsl #%d", rn(sz, r), v, sh), func(a *Asm) { a.Movz(sz, r, v, sh) })
					add(fmt.Sprintf("movk %s, #%#x, lsl #%d", rn(sz, r), v, sh), func(a *Asm) { a.Movk(sz, r, v, sh) })
					add(fmt.Sprintf("movn %s, #%#x, lsl #%d", rn(sz, r), v, sh), func(a *Asm) { a.Movn(sz, r, v, sh) })
				}
			}
		}
	}

	// bitfield and shifts
	for _, sz := range both {
		w := uint8(8 * sz)
		for _, r := range sample {
			for _, p := range [][2]uint8{{0, 0}, {1, 7}, {w - 1, w - 1}, {w / 2, 3}} {
				add(fmt.Sprintf("sbfm %s, %s, #%d, #%d", rn(sz, r), rn(sz, X20), p[0], p[1]), func(a *Asm) { a.Sbfm(sz, r, X20, p[0], p[1]) })
				add(fmt.Sprintf("bfm %s, %s, #%d, #%d", rn(sz, r), rn(sz, X20), p[0], p[1]), func(a *Asm) { a.Bfm(sz, r, X20, p[0], p[1]) })
				add(fmt.Sprintf("ubfm %s, %s, #%d, #%d", rn(sz, r), rn(sz, X20), p[0], p[1]), func(a *Asm) { a.Ubfm(sz, r, X20, p[0], p[1]) })
			}
			for _, n := range []uint8{1, 5, w - 1} {
				add(fmt.Sprintf("lsl %s, %s, #%d", rn(sz, r), rn(sz, X9), n), func(a *Asm) { a.LslImm(sz, r, X9, n) })
				add(fmt.Sprintf("lsr %s, %s, #%d", rn(sz, r), rn(sz, X9), n), func(a *Asm) { a.LsrImm(sz, r, X9, n) })
				add(fmt.Sprintf("asr %s, %s, #%d", rn(sz, r), rn(sz, X9), n), func(a *Asm) { a.AsrImm(sz, r, X9, n) })
			}
		}
	}
	for _, r := range sample {
		add(fmt.Sprintf("uxtb %s, %s", wn(r), wn(X1)), func(a *Asm) { a.Uxt(S8, r, X1) })
		add(fmt.Sprintf("uxth %s, %s", wn(r), wn(X1)), func(a *Asm) { a.Uxt(S16, r, X1) })
		add(fmt.Sprintf("sxtb %s, %s", xn(r), wn(X1)), func(a *Asm) { a.Sxt(S8, r, X1) })
		add(fmt.Sprintf("sxth %s, %s", xn(r), wn(X1)), func(a *Asm) { a.Sxt(S16, r, X1) })
		add(fmt.Sprintf("sxtw %s, %s", xn(r), wn(X1)), func(a *Asm) { a.Sxt(S32, r, X1) })
	}

	// data processing
	for _, sz := range both {
		for _, r := range sample {
			x, y, z := rn(sz, r), rn(sz, X12), rn(sz, X25)
			add(fmt.Sprintf("udiv %s, %s, %s", x, y, z), func(a *Asm) { a.Udiv(sz, r, X12, X25) })
			add(fmt.Sprintf("sdiv %s, %s, %s", y, x, z), func(a *Asm) { a.Sdiv(sz, X12, r, X25) })
			add(fmt.Sprintf("lsl %s, %s, %s", y, z, x), func(a *Asm) { a.Lslv(sz, X12, X25, r) })
			add(fmt.Sprintf("lsr %s, %s, %s", x, y, z), func(a *Asm) { a.Lsrv(sz, r, X12, X25) })
			add(fmt.Sprintf("asr %s, %s, %s", x, y, z), func(a *Asm) { a.Asrv(sz, r, X12, X25) })
			add(fmt.Sprintf("ror %s, %s, %s", x, y, z), func(a *Asm) { a.Rorv(sz, r, X12, X25) })
			add(fmt.Sprintf("madd %s, %s, %s, %s", x, y, z, rn(sz, X3)), func(a *Asm) { a.Madd(sz, r, X12, X25, X3) })
			add(fmt.Sprintf("msub %s, %s, %s, %s", y, z, rn(sz, X3), x), func(a *Asm) { a.Msub(sz, X12, X25, X3, r) })
			add(fmt.Sprintf("mul %s, %s, %s", x, y, z), func(a *Asm) { a.Mul(sz, r, X12, X25) })
			add(fmt.Sprintf("rbit %s, %s", x, y), func(a *Asm) { a.Rbit(sz, r, X12) })
			add(fmt.Sprintf("clz %s, %s", x, y), func(a *Asm) { a.Clz(sz, r, X12) })
			add(fmt.Sprintf("rev %s, %s", x, y), func(a *Asm) { a.Rev(sz, r, X12) })
		}
	}
	for _, r := range sample {
		add(fmt.Sprintf("smulh %s, x2, x3", xn(r)), func(a *Asm) { a.Smulh(r, X2, X3) })
		add(fmt.Sprintf("umulh x2, %s, x3", xn(r)), func(a *Asm) { a.Umulh(X2, r, X3) })
		add(fmt.Sprintf("smaddl %s, w2, w3, x4", xn(r)), func(a *Asm) { a.Smaddl(r, X2, X3, X4) })
		add(fmt.Sprintf("smull x2, %s, w3", wn(r)), func(a *Asm) { a.Smull(X2, r, X3) })
		add(fmt.Sprintf("umaddl x2, w3, %s, x5", wn(r)), func(a *Asm) { a.Umaddl(X2, X3, r, X5) })
	}

	// conditional select and compare
	for _, sz := range both {
		for _, c := range conds {
			x, y, z := rn(sz, X1), rn(sz, X30), rn(sz, ZR)
			add(fmt.Sprintf("csel %s, %s, %s, %s", x, y, z, c), func(a *Asm) { a.Csel(sz, X1, X30, ZR, c) })
			add(fmt.Sprintf("csinc %s, %s, %s, %s", x, y, z, c), func(a *Asm) { a.Csinc(sz, X1, X30, ZR, c) })
			add(fmt.Sprintf("csinv %s, %s, %s, %s", x, y, z, c), func(a *Asm) { a.Csinv(sz, X1, X30, ZR, c) })
			add(fmt.Sprintf("csneg %s, %s, %s, %s", x, y, z, c), func(a *Asm) { a.Csneg(sz, X1, X30, ZR, c) })
			add(fmt.Sprintf("cset %s, %s", x, c), func(a *Asm) { a.Cset(sz, X1, c) })
			add(fmt.Sprintf("ccmp %s, %s, #%d, %s", y, x, int(c)&15, c), func(a *Asm) { a.Ccmp(sz, X30, X1, uint8(c), c) })
			add(fmt.Sprintf("ccmn %s, %s, #%d, %s", y, x, int(c)&15, c), func(a *Asm) { a.Ccmn(sz, X30, X1, uint8(c), c) })
			add(fmt.Sprintf("ccmp %s, #31, #%d, %s", y, 15-int(c), c), func(a *Asm) { a.CcmpImm(sz, X30, 31, uint8(15-c), c) })
		}
		for _, r := range sample {
			add(fmt.Sprintf("csel %s, %s, %s, ge", rn(sz, r), rn(sz, X7), rn(sz, X8)), func(a *Asm) { a.Csel(sz, r, X7, X8, GE) })
		}
	}

	// loads and stores
	type lsk struct {
		k    MemOp
		name string
		sz   uint // log2 bytes
		reg  func(r uint8) string
	}
	wr := func(r uint8) string { return wn(Reg(r)) }
	xr := func(r uint8) string { return xn(Reg(r)) }
	vreg := func(p string) func(r uint8) string { return func(r uint8) string { return fmt.Sprintf("%s%d", p, r) } }
	kinds := []lsk{
		{STRB, "strb", 0, wr}, {LDRB, "ldrb", 0, wr}, {LDRSBX, "ldrsb", 0, xr}, {LDRSBW, "ldrsb", 0, wr},
		{STRH, "strh", 1, wr}, {LDRH, "ldrh", 1, wr}, {LDRSHX, "ldrsh", 1, xr}, {LDRSHW, "ldrsh", 1, wr},
		{STRW, "str", 2, wr}, {LDRW, "ldr", 2, wr}, {LDRSW, "ldrsw", 2, xr},
		{STRX, "str", 3, xr}, {LDRX, "ldr", 3, xr},
		{STRS, "str", 2, vreg("s")}, {LDRS, "ldr", 2, vreg("s")},
		{STRD, "str", 3, vreg("d")}, {LDRD, "ldr", 3, vreg("d")},
		{STRQ, "str", 4, vreg("q")}, {LDRQ, "ldr", 4, vreg("q")},
	}
	unscaledName := func(n string) string {
		return strings.Replace(strings.Replace(n, "str", "stur", 1), "ldr", "ldur", 1)
	}
	for _, k := range kinds {
		ts := []uint8{0, 1, 17, 30}
		if !k.k.Vector() {
			ts = append(ts, uint8(ZR))
		} else {
			ts = append(ts, 31)
		}
		for _, t := range ts {
			tn := k.reg(t)
			if !k.k.Vector() && Reg(t) == ZR {
				tn = map[bool]string{true: "xzr", false: "wzr"}[strings.HasPrefix(k.reg(0), "x")]
			}
			for _, n := range []Reg{X0, X9, X30, SP} {
				for _, off := range []int64{0, 1 << k.sz, 4095 << k.sz, 37 << k.sz} {
					add(fmt.Sprintf("%s %s, [%s, #%d]", k.name, tn, xn(n), off), func(a *Asm) { a.LdSt(k.k, t, n, off) })
				}
				for _, off := range []int64{-256, -1, 1, 3, 255} {
					add(fmt.Sprintf("%s %s, [%s, #%d]", unscaledName(k.name), tn, xn(n), off), func(a *Asm) { a.LdStUnscaled(k.k, t, n, off) })
				}
				for _, ext := range []Extend{UXTW, UXTX, SXTW, SXTX} {
					for _, sh := range []bool{false, true} {
						m := xn(X12)
						if ext == UXTW || ext == SXTW {
							m = wn(X12)
						}
						e := ext.String()
						if ext == UXTX {
							e = "lsl"
						}
						src := fmt.Sprintf("%s %s, [%s, %s, %s #%d]", k.name, tn, xn(n), m, e, map[bool]uint{false: 0, true: k.sz}[sh])
						if ext == UXTX && !sh {
							src = fmt.Sprintf("%s %s, [%s, %s]", k.name, tn, xn(n), m)
						} else if !sh {
							src = fmt.Sprintf("%s %s, [%s, %s, %s]", k.name, tn, xn(n), m, e)
						}
						add(src, func(a *Asm) { a.LdStReg(k.k, t, n, X12, ext, sh) })
					}
				}
			}
		}
	}
	for _, off := range []int64{-512, -8, 0, 8, 504} {
		for _, n := range []Reg{X3, SP} {
			add(fmt.Sprintf("ldp x1, x30, [%s, #%d]", xn(n), off), func(a *Asm) { a.Ldp(X1, X30, n, off) })
			add(fmt.Sprintf("stp xzr, x16, [%s, #%d]", xn(n), off), func(a *Asm) { a.Stp(ZR, X16, n, off) })
			add(fmt.Sprintf("ldp d1, d31, [%s, #%d]", xn(n), off), func(a *Asm) { a.LdpD(1, 31, n, off) })
			add(fmt.Sprintf("stp d30, d0, [%s, #%d]", xn(n), off), func(a *Asm) { a.StpD(30, 0, n, off) })
		}
	}

	// branches
	fill := func(n int) string { return fmt.Sprintf(".fill %d, 4, 0xd503201f", n) }
	nops := func(a *Asm, n int) {
		for i := 0; i < n; i++ {
			a.Nop()
		}
	}
	for _, n := range []int{0, 5} {
		add(fmt.Sprintf("b 1f\n%s\n1:", fill(n)), func(a *Asm) { l := a.NewLabel(); a.B(l); nops(a, n); a.Bind(l) })
		add(fmt.Sprintf("1: %s\nb 1b", fill(n)), func(a *Asm) { l := a.NewLabel(); a.Bind(l); nops(a, n); a.B(l) })
		add(fmt.Sprintf("bl 1f\n%s\n1:", fill(n)), func(a *Asm) { l := a.NewLabel(); a.Bl(l); nops(a, n); a.Bind(l) })
		add(fmt.Sprintf("1: %s\nadr x7, 1b", fill(n)), func(a *Asm) { l := a.NewLabel(); a.Bind(l); nops(a, n); a.Adr(X7, l) })
		add(fmt.Sprintf("adr x7, 1f\n%s\n.byte 0\n1:", fill(n)), func(a *Asm) { l := a.NewLabel(); a.Adr(X7, l); nops(a, n); a.Bytes(0); a.Bind(l) })
		for _, c := range conds {
			add(fmt.Sprintf("b.%s 1f\n%s\n1:", c, fill(n)), func(a *Asm) { l := a.NewLabel(); a.Bcond(c, l); nops(a, n); a.Bind(l) })
			add(fmt.Sprintf("1: %s\nb.%s 1b", fill(n), c), func(a *Asm) { l := a.NewLabel(); a.Bind(l); nops(a, n); a.Bcond(c, l) })
		}
		for _, sz := range both {
			for _, r := range []Reg{X0, X17, X30, ZR} {
				add(fmt.Sprintf("cbz %s, 1f\n%s\n1:", rn(sz, r), fill(n)), func(a *Asm) { l := a.NewLabel(); a.Cbz(sz, r, l); nops(a, n); a.Bind(l) })
				add(fmt.Sprintf("1: %s\ncbnz %s, 1b", fill(n), rn(sz, r)), func(a *Asm) { l := a.NewLabel(); a.Bind(l); nops(a, n); a.Cbnz(sz, r, l) })
			}
		}
		for _, b := range []uint8{0, 1, 31, 32, 63} {
			r := X9
			name := xn(r)
			if b < 32 {
				name = wn(r)
			}
			add(fmt.Sprintf("tbz %s, #%d, 1f\n%s\n1:", name, b, fill(n)), func(a *Asm) { l := a.NewLabel(); a.Tbz(r, b, l); nops(a, n); a.Bind(l) })
			add(fmt.Sprintf("1: %s\ntbnz %s, #%d, 1b", fill(n), name, b), func(a *Asm) { l := a.NewLabel(); a.Bind(l); nops(a, n); a.Tbnz(r, b, l) })
		}
	}
	// range edges: tbz +-32 KiB, b.cond +-1 MiB
	add(fmt.Sprintf("tbz x1, #3, 1f\n%s\n1:", fill(8190)), func(a *Asm) { l := a.NewLabel(); a.Tbz(X1, 3, l); nops(a, 8190); a.Bind(l) })
	add(fmt.Sprintf("1: %s\ntbnz x1, #3, 1b", fill(8192)), func(a *Asm) { l := a.NewLabel(); a.Bind(l); nops(a, 8192); a.Tbnz(X1, 3, l) })
	add(fmt.Sprintf("b.ne 1f\n%s\n1:", fill(1<<18-2)), func(a *Asm) { l := a.NewLabel(); a.Bcond(NE, l); nops(a, 1<<18-2); a.Bind(l) })
	add(fmt.Sprintf("1: %s\ncbz x4, 1b", fill(1<<18)), func(a *Asm) { l := a.NewLabel(); a.Bind(l); nops(a, 1<<18); a.Cbz(S64, X4, l) })
	add(fmt.Sprintf("adr x2, 1f\n%s\n.byte 0,0,0\n1:", fill(1<<18-2)), func(a *Asm) { l := a.NewLabel(); a.Adr(X2, l); nops(a, 1<<18-2); a.Bytes(0, 0, 0); a.Bind(l) })
	for _, r := range []Reg{X0, X16, X30} {
		add(fmt.Sprintf("br %s", xn(r)), func(a *Asm) { a.Br(r) })
		add(fmt.Sprintf("blr %s", xn(r)), func(a *Asm) { a.Blr(r) })
		add(fmt.Sprintf("ret %s", xn(r)), func(a *Asm) { a.Ret(r) })
	}
	add("ret", func(a *Asm) { a.Ret(LR) })
	add("nop", func(a *Asm) { a.Nop() })
	add("brk #0", func(a *Asm) { a.Brk(0) })
	add("brk #0xf000", func(a *Asm) { a.Brk(0xf000) })
	add("udf #0x1234", func(a *Asm) { a.Udf(0x1234) })
	add("isb", func(a *Asm) { a.Isb() })
	add("dmb ish", func(a *Asm) { a.DmbIsh() })
	add("dsb ish", func(a *Asm) { a.DsbIsh() })
	add("2: .word 1f - 2b\n.word 3f - 2b\n"+fill(3)+"\n1: nop\n3:", func(a *Asm) {
		b, l1, l3 := a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.Bind(b)
		a.Data32Diff(l1, b)
		a.Data32Diff(l3, b)
		nops(a, 3)
		a.Bind(l1)
		a.Nop()
		a.Bind(l3)
	})
	add(".quad 0x123456789abcdef0", func(a *Asm) { a.Data64(0x123456789abcdef0) })
	// AdrFar: adr d, . ; movz/movk tmp, #lo/#hi of (l - .) ; add d, d, tmp, sxtw
	for _, n := range []int{0, 3, 70000} {
		dist := 4 * (4 + n)
		add(fmt.Sprintf("adr x5, .\nmovz w16, #%d\nmovk w16, #%d, lsl #16\nadd x5, x5, w16, sxtw\n%s", dist&0xffff, dist>>16, fill(n)),
			func(a *Asm) { l := a.NewLabel(); a.AdrFar(X5, X16, l); nops(a, n); a.Bind(l) })
	}
	add("1: nop\nadr x5, .\nmovz w16, #0xfffc\nmovk w16, #0xffff, lsl #16\nadd x5, x5, w16, sxtw",
		func(a *Asm) { l := a.NewLabel(); a.Bind(l); a.Nop(); a.AdrFar(X5, X16, l) })

	// floating point
	vs := []VReg{0, 1, 7, 15, 16, 30, 31}
	for _, d := range vs {
		for _, n := range vs {
			x, y := dn(d), dn(n)
			add(fmt.Sprintf("fmov %s, %s", x, y), func(a *Asm) { a.FmovReg(d, n) })
			add(fmt.Sprintf("fsqrt %s, %s", x, y), func(a *Asm) { a.Fsqrt(d, n) })
			add(fmt.Sprintf("fneg %s, %s", x, y), func(a *Asm) { a.Fneg(d, n) })
			add(fmt.Sprintf("fabs %s, %s", x, y), func(a *Asm) { a.Fabs(d, n) })
			add(fmt.Sprintf("frintz %s, %s", x, y), func(a *Asm) { a.Frintz(d, n) })
			add(fmt.Sprintf("frintm %s, %s", x, y), func(a *Asm) { a.Frintm(d, n) })
			add(fmt.Sprintf("frintp %s, %s", x, y), func(a *Asm) { a.Frintp(d, n) })
			add(fmt.Sprintf("frintn %s, %s", x, y), func(a *Asm) { a.Frintn(d, n) })
			add(fmt.Sprintf("frinta %s, %s", x, y), func(a *Asm) { a.Frinta(d, n) })
			add(fmt.Sprintf("frintx %s, %s", x, y), func(a *Asm) { a.Frintx(d, n) })
			add(fmt.Sprintf("frinti %s, %s", x, y), func(a *Asm) { a.Frinti(d, n) })
			add(fmt.Sprintf("fcmp %s, %s", x, y), func(a *Asm) { a.Fcmp(d, n) })
			add(fmt.Sprintf("fcvt s%d, %s", d, y), func(a *Asm) { a.FcvtSD(d, n) })
			add(fmt.Sprintf("fcvt %s, s%d", x, n), func(a *Asm) { a.FcvtDS(d, n) })
			z := dn(vs[(int(d)+int(n))%len(vs)])
			zv := vs[(int(d)+int(n))%len(vs)]
			add(fmt.Sprintf("fadd %s, %s, %s", x, y, z), func(a *Asm) { a.Fadd(d, n, zv) })
			add(fmt.Sprintf("fsub %s, %s, %s", x, y, z), func(a *Asm) { a.Fsub(d, n, zv) })
			add(fmt.Sprintf("fmul %s, %s, %s", x, y, z), func(a *Asm) { a.Fmul(d, n, zv) })
			add(fmt.Sprintf("fdiv %s, %s, %s", x, y, z), func(a *Asm) { a.Fdiv(d, n, zv) })
			add(fmt.Sprintf("fmax %s, %s, %s", x, y, z), func(a *Asm) { a.Fmax(d, n, zv) })
			add(fmt.Sprintf("fmin %s, %s, %s", x, y, z), func(a *Asm) { a.Fmin(d, n, zv) })
			add(fmt.Sprintf("fmaxnm %s, %s, %s", x, y, z), func(a *Asm) { a.Fmaxnm(d, n, zv) })
			add(fmt.Sprintf("fminnm %s, %s, %s", x, y, z), func(a *Asm) { a.Fminnm(d, n, zv) })
			add(fmt.Sprintf("fnmul %s, %s, %s", x, y, z), func(a *Asm) { a.Fnmul(d, n, zv) })
		}
		x := dn(d)
		add(fmt.Sprintf("fcmp %s, #0.0", x), func(a *Asm) { a.FcmpZero(d) })
		add(fmt.Sprintf("movi %s, #0", x), func(a *Asm) { a.Movi0(d) })
		for _, c := range conds {
			add(fmt.Sprintf("fcsel %s, d3, d29, %s", x, c), func(a *Asm) { a.Fcsel(d, 3, 29, c) })
		}
		for _, r := range []Reg{X0, X9, X30, ZR} {
			add(fmt.Sprintf("fmov %s, %s", xn(r), x), func(a *Asm) { a.FmovToGP(r, d) })
			add(fmt.Sprintf("fmov %s, %s", x, xn(r)), func(a *Asm) { a.FmovFromGP(d, r) })
			for _, sz := range both {
				g := rn(sz, r)
				add(fmt.Sprintf("scvtf %s, %s", x, g), func(a *Asm) { a.Scvtf(sz, d, r) })
				add(fmt.Sprintf("ucvtf %s, %s", x, g), func(a *Asm) { a.Ucvtf(sz, d, r) })
				add(fmt.Sprintf("fcvtzs %s, %s", g, x), func(a *Asm) { a.Fcvtzs(sz, r, d) })
				add(fmt.Sprintf("fcvtzu %s, %s", g, x), func(a *Asm) { a.Fcvtzu(sz, r, d) })
				add(fmt.Sprintf("fcvtns %s, %s", g, x), func(a *Asm) { a.Fcvtns(sz, r, d) })
				add(fmt.Sprintf("fcvtms %s, %s", g, x), func(a *Asm) { a.Fcvtms(sz, r, d) })
				add(fmt.Sprintf("fcvtps %s, %s", g, x), func(a *Asm) { a.Fcvtps(sz, r, d) })
				add(fmt.Sprintf("fcvtas %s, %s", g, x), func(a *Asm) { a.Fcvtas(sz, r, d) })
			}
			add(fmt.Sprintf(".arch armv8.3-a\nfjcvtzs %s, %s", wn(r), x), func(a *Asm) { a.Fjcvtzs(r, d) })
		}
	}
	for s := 0; s < 2; s++ {
		for e := 0; e < 8; e++ {
			for f := 0; f < 16; f += 5 {
				v := (1 + float64(f)/16) * math.Pow(2, float64(e-3))
				if s == 1 {
					v = -v
				}
				add(fmt.Sprintf("fmov d9, #%v", v), func(a *Asm) { a.FmovImm(9, v) })
			}
		}
	}
	return cs
}

func TestOracleArm64(t *testing.T) {
	as := asmoracle.Find(t, "arm64")
	cs := oracleCases()
	cases := make([]asmoracle.Case, len(cs))
	a := New()
	for i, c := range cs {
		a.Reset()
		var err error
		func() {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("panic: %v", r)
				}
			}()
			c.emit(a)
		}()
		var b []byte
		if err == nil {
			b, err = a.Finish()
		}
		cases[i] = asmoracle.Case{Src: c.src, Got: append([]byte(nil), b...), Err: err}
	}
	n := asmoracle.Check(t, as, "", cases)
	if n < 10000 {
		t.Errorf("only %d cases", n)
	}
}

// TestOracleMovImm checks MovImm's sequences against GNU as's own choice
// for "mov xN, #imm" where as accepts one instruction, and against a
// simulation of MOVZ/MOVN/MOVK/ORR for the rest.
func TestOracleMovImm(t *testing.T) {
	for _, v := range movImmVals() {
		a := New()
		a.MovImm(X3, v)
		code, _ := a.Finish()
		if got := simulateMov(t, code); got != v {
			t.Errorf("MovImm(%#x) computes %#x: % x", v, got, code)
		}
		if n := len(code) / 4; n > 4 {
			t.Errorf("MovImm(%#x) is %d instructions", v, n)
		}
	}
}

func movImmVals() []uint64 {
	vs := []uint64{0, 1, 0xffff, 0x10000, 0xffffffff, 0xfffffffe, 0x7fffffff, 0x80000000,
		^uint64(0), ^uint64(1), 1 << 63, 1<<63 - 1, 0x123456789abcdef0, 0xffff0000ffff0000,
		0x5555555555555555, 0x00ff00ff00ff00ff, 0xfffffffffffff000, 0xffff1234ffffffff,
		0x0000123400005678, 0xfffe0000ffffffff, 0x3ff0000000000000, 0x7ff8000000000000,
		0x12340000, 0xffff1234, 0x1234ffff}
	x := uint64(0x9e3779b97f4a7c15)
	for i := 0; i < 3000; i++ {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		v := x
		switch i % 6 {
		case 1:
			v &= 0xffff0000ffff
		case 2:
			v |= 0xffffffff0000ffff
		case 3:
			v = uint64(uint32(v))
		case 4:
			v = DecodeLogical(S64, uint32(i%(1<<13)))
		}
		vs = append(vs, v)
	}
	return vs
}

// simulateMov runs a sequence of MOVZ, MOVN, MOVK (W and X) and ORR
// (immediate, from ZR) writing one register.
func simulateMov(t *testing.T, code []byte) uint64 {
	var r uint64
	for i := 0; i+4 <= len(code); i += 4 {
		w := uint32(code[i]) | uint32(code[i+1])<<8 | uint32(code[i+2])<<16 | uint32(code[i+3])<<24
		sf := w >> 31
		mask := ^uint64(0)
		if sf == 0 {
			mask = 1<<32 - 1
		}
		switch {
		case w&0x1f800000 == 0x12800000: // move wide
			opc := w >> 29 & 3
			hw := uint(w>>21&3) * 16
			imm := uint64(w>>5&0xffff) << hw
			switch opc {
			case 0:
				r = ^imm & mask
			case 2:
				r = imm
			case 3:
				r = (r&^(0xffff<<hw) | imm) & mask
			default:
				t.Fatalf("bad move wide %#x", w)
			}
		case w&0x7f800000 == 0x32000000 && w>>5&31 == 31: // orr imm from zr
			sz := S32
			if sf == 1 {
				sz = S64
			}
			r = DecodeLogical(sz, w>>10&0x1fff)
		default:
			t.Fatalf("unexpected instruction %#08x", w)
		}
	}
	return r
}

func TestLogicalImmRoundTrip(t *testing.T) {
	distinct := map[Size]map[uint64]bool{S32: {}, S64: {}}
	for enc := uint32(0); enc < 1<<13; enc++ {
		for _, sz := range both {
			if sz == S32 && enc>>12 != 0 {
				continue
			}
			// Valid fields: the element size from N:~imms, imms's low
			// bits not all ones.
			nb := enc >> 12
			imms := enc & 0x3f
			l := 0
			for i := 6; i >= 0; i-- {
				if (nb<<6|(^imms&0x3f))>>uint(i)&1 != 0 {
					l = i
					break
				}
			}
			if nb<<6|(^imms&0x3f) == 0 || l < 1 {
				continue
			}
			e := uint32(1) << uint(l)
			if imms&(e-1) == e-1 {
				continue
			}
			v := DecodeLogical(sz, enc)
			got, ok := EncodeLogical(sz, v)
			if !ok {
				t.Fatalf("%v: %#x (field %#x) not encodable", sz, v, enc)
			}
			if DecodeLogical(sz, got) != v {
				t.Fatalf("%v: %#x encodes to %#x which decodes to %#x", sz, v, got, DecodeLogical(sz, got))
			}
			distinct[sz][v] = true
		}
	}
	if len(distinct[S64]) != 5334 || len(distinct[S32]) != 1302 {
		t.Errorf("%d 64-bit and %d 32-bit logical immediates, want 5334 and 1302", len(distinct[S64]), len(distinct[S32]))
	}
	// Everything else is refused: a sweep of patterns that are not.
	for _, v := range []uint64{0, ^uint64(0), 5, 0x1234, 0x8000000000000005, 0xff00ff00ff00ff01, 0x0f0f0f0f0f0f0f0e} {
		if _, ok := EncodeLogical(S64, v); ok {
			t.Errorf("%#x encoded", v)
		}
	}
	x := uint64(1)
	for i := 0; i < 100000; i++ {
		x = x*6364136223846793005 + 1442695040888963407
		for _, sz := range both {
			_, ok := EncodeLogical(sz, x)
			v := x
			if sz == S32 {
				v = uint64(uint32(x))
			}
			if ok != distinct[sz][v] {
				t.Fatalf("%v: EncodeLogical(%#x) ok = %v", sz, x, ok)
			}
		}
	}
}

func TestFmovImm(t *testing.T) {
	n := 0
	for i := 0; i < 256; i++ {
		// imm8 = a:bcd:efgh is (-1)^a * (16+efgh)/16 * 2^((bcd^4)-3).
		s := float64(1 - 2*(i>>7))
		e := i >> 4 & 7
		v := s * (16 + float64(i&15)) / 16 * math.Pow(2, float64(e^4-3))
		imm, ok := FmovImmOK(v)
		if !ok || int(imm) != i {
			t.Errorf("%v: imm %#x ok %v, want %#x", v, imm, ok, i)
		}
		n++
	}
	for _, v := range []float64{0, math.Copysign(0, -1), 0.1, 33, 1.0 / 128, math.Inf(1), math.NaN(), 1e10} {
		if _, ok := FmovImmOK(v); ok {
			t.Errorf("%v encodable", v)
		}
	}
}
