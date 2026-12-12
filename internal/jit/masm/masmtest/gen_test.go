package masmtest

import (
	"encoding/binary"
	"flag"
	"fmt"
	"math"
	"math/rand"
	"os"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/MoeForge/moejs/internal/jit/masm"
)

// The execution tests: every masm.Assembler operation runs on the host CPU
// against a Go reference model, with random registers (aliasing included),
// operands, immediates and memory layouts. Each case also checks that
// nothing but its results changed: every register the implementation has,
// every float register and the case's memory are compared, so a stray
// write (or a hidden scratch mapped onto a real register) fails.
//
// Cases are batched: one program per batch, each case entered at its own
// offset and ending in Ret. Branch targets alternate between forward,
// backward and deferred code. TestExecFar runs the same cases with
// SetFarBranches(true).

var (
	seedFlag  = flag.Int64("masmtest.seed", 1, "random seed of the execution tests")
	nFlag     = flag.Int("masmtest.n", 150, "random cases per operation")
	traceFlag = flag.Bool("masmtest.trace", false, "print every case to stderr before it runs (to find one that crashes)")
)

// markerVal is what a taken branch writes to the case's marker register.
const markerVal = 0x6d61736d00c0ffee

const memSize = 512

type tcase struct {
	name     string
	in       State
	mem      []byte // the case's memory (Go heap); nil for none
	memIn    []byte
	uses     []masm.Reg
	fuses    []masm.FReg
	fixed    map[masm.Reg]bool // registers whose input value an address depends on
	marker   masm.Reg
	mode     int // branch target: 0 forward, 1 backward, 2 deferred
	emit     func(a masm.Assembler, e *ectx)
	want     func(w *result)
	alt      func(w *result) // a second acceptable result
	looseNaN bool            // a float result that should be NaN may be any NaN
	clobber  []masm.Reg      // registers whose final value is not checked
	skip     [2]int          // mem[skip[0]:skip[1]] is not compared
	start    masm.Label
	end      masm.Label
}

// ectx is what a case's emit function gets.
type ectx struct {
	c     *tcase
	taken masm.Label
}

// target returns the label a branch of the case goes to; the code there
// writes markerVal to the marker register and returns.
func (e *ectx) target(a masm.Assembler) masm.Label {
	marker := e.c.marker
	switch e.c.mode {
	case 1:
		skip, back := a.NewLabel(), a.NewLabel()
		a.Jump(skip)
		a.Bind(back)
		a.MoveImm(marker, markerVal)
		a.Ret()
		a.Bind(skip)
		return back
	case 2:
		l := a.NewLabel()
		a.Defer(func() {
			a.Bind(l)
			a.MoveImm(marker, markerVal)
			a.Ret()
		})
		return l
	}
	return e.taken
}

// result is what a reference model edits: a copy of the inputs.
type result struct {
	State
	mem  []byte
	c    *tcase
	code uintptr
	a    masm.Assembler
}

func (w *result) taken()                      { w.R[w.c.marker] = markerVal }
func (w *result) addr(l masm.Label) uint64    { return uint64(w.code) + uint64(w.a.LabelOffset(l)) }
func (w *result) load(off, n int) uint64      { return le(w.mem[off:], n) }
func (w *result) store(off, n int, v uint64)  { putLE(w.mem[off:], n, v) }
func (w *result) f(r masm.FReg) float64       { return math.Float64frombits(w.F[r]) }
func (w *result) setF(r masm.FReg, v float64) { w.F[r] = math.Float64bits(v) }
func (w *result) branch(cond bool) {
	if cond {
		w.taken()
	}
}
func (w *result) setR(r masm.Reg, v uint64)     { w.R[r] = v }
func (w *result) setB(r masm.Reg, cond bool)    { w.R[r] = b2u(cond) }
func (w *result) i64(r masm.Reg) int64          { return int64(w.R[r]) }
func (w *result) u32(r masm.Reg) uint32         { return uint32(w.R[r]) }
func (w *result) i32(r masm.Reg) int32          { return int32(w.R[r]) }
func (w *result) bits(r masm.FReg) uint64       { return w.F[r] }
func (w *result) setBits(r masm.FReg, v uint64) { w.F[r] = v }

func b2u(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

func le(b []byte, n int) uint64 {
	var buf [8]byte
	copy(buf[:], b[:n])
	return binary.LittleEndian.Uint64(buf[:])
}

func putLE(b []byte, n int, v uint64) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], v)
	copy(b[:n], buf[:n])
}

//go:noinline
func heapBytes(n int) []byte { return make([]byte, n) }

// gen builds random cases.
type gen struct {
	rng   *rand.Rand
	regs  []masm.Reg // allocatable registers plus Frame and Ctx
	fregs []masm.FReg
	c     *tcase
}

func newGen(a masm.Assembler, seed int64) *gen {
	g := &gen{rng: rand.New(rand.NewSource(seed))}
	g.regs = append(a.Regs(), masm.Frame, masm.Ctx)
	g.fregs = a.FRegs()
	return g
}

func (g *gen) newCase() *tcase {
	c := &tcase{fixed: map[masm.Reg]bool{}, mode: g.rng.Intn(3)}
	for i := range c.in.R {
		c.in.R[i] = g.val()
	}
	for i := range c.in.F {
		c.in.F[i] = g.fval()
	}
	g.c = c
	return c
}

// finish picks the marker register (one the case does not use) and
// freezes the input memory.
func (g *gen) finish(extraExcluded ...masm.Reg) {
	c := g.c
	ex := append(append([]masm.Reg(nil), c.uses...), extraExcluded...)
	var cand []masm.Reg
	for _, r := range g.regs {
		if !contains(ex, r) {
			cand = append(cand, r)
		}
	}
	if len(cand) == 0 {
		panic("masmtest: no register left for the marker")
	}
	c.marker = cand[g.rng.Intn(len(cand))]
	if c.mem != nil {
		c.memIn = append([]byte(nil), c.mem...)
	}
}

func contains[T comparable](s []T, x T) bool {
	for _, y := range s {
		if y == x {
			return true
		}
	}
	return false
}

// reg picks a register, preferring one the case already uses 30% of the
// time (aliasing between operands).
func (g *gen) reg() masm.Reg {
	var r masm.Reg
	if len(g.c.uses) > 0 && g.rng.Intn(10) < 3 {
		r = g.c.uses[g.rng.Intn(len(g.c.uses))]
	} else {
		r = g.regs[g.rng.Intn(len(g.regs))]
	}
	g.c.uses = append(g.c.uses, r)
	return r
}

// regNot picks a register outside ex.
func (g *gen) regNot(ex ...masm.Reg) masm.Reg {
	for {
		var r masm.Reg
		if len(g.c.uses) > 0 && g.rng.Intn(10) < 3 {
			r = g.c.uses[g.rng.Intn(len(g.c.uses))]
		} else {
			r = g.regs[g.rng.Intn(len(g.regs))]
		}
		if !contains(ex, r) {
			g.c.uses = append(g.c.uses, r)
			return r
		}
	}
}

func (g *gen) freg() masm.FReg {
	var f masm.FReg
	if len(g.c.fuses) > 0 && g.rng.Intn(10) < 3 {
		f = g.c.fuses[g.rng.Intn(len(g.c.fuses))]
	} else {
		f = g.fregs[g.rng.Intn(len(g.fregs))]
	}
	g.c.fuses = append(g.c.fuses, f)
	return f
}

func (g *gen) size() masm.Size {
	if g.rng.Intn(2) == 0 {
		return masm.W32
	}
	return masm.W64
}

func (g *gen) anySize() masm.Size {
	return []masm.Size{masm.W8, masm.W16, masm.W32, masm.W64}[g.rng.Intn(4)]
}

var specialVals = []uint64{
	0, 1, 2, 3, 0x7f, 0x80, 0xff, 0x100, 0xfff, 0x1000, 0x7fff, 0x8000, 0xffff, 0x10000,
	0x7fffffff, 0x80000000, 0x80000001, 0xffffffff, 0x100000000, 0x1ffffffff,
	0x7fffffffffffffff, 0x8000000000000000, 0x8000000000000001,
	0xffffffffffffffff, 0xfffffffffffffffe, 0xffffffff80000000, 0xffffffff7fffffff,
	0xffffffffffff8000, 0xffffffffffffff80, 0x00000000ffffff80, 0x0000ffff0000ffff,
}

func (g *gen) val() uint64 {
	switch g.rng.Intn(7) {
	case 0, 1:
		return specialVals[g.rng.Intn(len(specialVals))]
	case 2:
		return uint64(int64(g.rng.Intn(2001) - 1000))
	case 3:
		return uint64(g.rng.Uint32())
	case 4:
		return uint64(int64(int32(g.rng.Uint32())))
	}
	return g.rng.Uint64()
}

// bitmask returns a random arm64 logical immediate (a rotated run of ones
// replicated across the register).
func (g *gen) bitmask() uint64 {
	e := uint(2) << g.rng.Intn(6) // 2..64
	ones := 1 + g.rng.Intn(int(e)-1)
	rot := uint(g.rng.Intn(int(e)))
	elem := uint64(1)<<uint(ones) - 1
	mask := uint64(1)<<e - 1
	if e == 64 {
		mask = ^uint64(0)
	}
	elem = (elem>>rot | elem<<(e-rot)) & mask
	v := uint64(0)
	for i := uint(0); i < 64; i += e {
		v |= elem << i
	}
	return v
}

var specialImms = []int64{
	0, 1, -1, 2, 7, 8, 63, 64, 127, 128, -128, -129, 255, 256, 4095, 4096, -4095, -4096, 4097,
	0xfff000, 0xfff001, 0x1000000, -0xfff000, 0xffff, 0x10000, 0xffff0000, 0x7fffffff,
	-0x80000000, 0x80000000, 0xffffffff, 0x100000000, math.MaxInt64, math.MinInt64,
	math.MinInt64 + 1, 0x123456789abcdef0, -0x123456789abcdef0,
}

func (g *gen) imm() int64 {
	switch g.rng.Intn(8) {
	case 0, 1:
		return specialImms[g.rng.Intn(len(specialImms))]
	case 2:
		return int64(g.rng.Intn(601) - 300)
	case 3:
		return int64(g.bitmask())
	case 4:
		k := uint(g.rng.Intn(64))
		if g.rng.Intn(2) == 0 {
			return int64(uint64(1) << k)
		}
		return int64(^(uint64(1) << k))
	case 5:
		return int64(int32(g.rng.Uint32()))
	case 6:
		return int64(g.rng.Uint32())
	}
	return int64(g.rng.Uint64())
}

var specialFloats = []float64{
	0, 1, -1, 0.5, -0.5, 1.5, -1.5, 2.5, -2.5, 3, 100, 0.1, -0.7,
	2147483647, 2147483648, -2147483648, -2147483649, 2147483647.5, -2147483648.5, -2147483648.9,
	4294967295, 4294967296, 4294967295.5, 1 << 52, 1 << 53, 1<<53 + 2,
	1 << 62, 1 << 63, -(1 << 63), 9223372036854774784, -9223372036854774784, 1 << 64,
	1e300, -1e300, math.MaxFloat64, -math.MaxFloat64,
	math.SmallestNonzeroFloat64, -math.SmallestNonzeroFloat64, 2.2250738585072014e-308,
	math.Inf(1), math.Inf(-1),
}

var specialFloatBits = []uint64{
	0x8000000000000000, // -0
	0x7ff8000000000000, // quiet NaN
	0xfff8000000000000, // negative quiet NaN (the x86 default NaN)
	0x7ff8000000000123, // quiet NaN with a payload
	0x7ff0000000000001, // signaling NaN
	0xfff4000000000000, // negative signaling NaN
	0x7fffffffffffffff,
}

func (g *gen) fval() uint64 {
	switch g.rng.Intn(8) {
	case 0, 1, 2:
		return math.Float64bits(specialFloats[g.rng.Intn(len(specialFloats))])
	case 3:
		return specialFloatBits[g.rng.Intn(len(specialFloatBits))]
	case 4:
		return math.Float64bits(float64(int32(g.rng.Uint32())))
	case 5:
		return math.Float64bits((g.rng.Float64()*2 - 1) * math.Pow(10, float64(g.rng.Intn(24)-4)))
	case 6:
		return math.Float64bits(float64(int64(g.rng.Uint64()) >> uint(g.rng.Intn(64))))
	}
	return g.rng.Uint64()
}

// fnum returns a float that is not NaN, so ordered operations have one
// exact result.
func (g *gen) fnum() uint64 {
	for {
		v := g.fval()
		if f := math.Float64frombits(v); f == f {
			return v
		}
	}
}

var dispVals = []int32{
	0, 1, -1, 7, 8, -8, 12, 16, 24, 255, 256, -256, -257, 504, 505, 512, -512, -520,
	4095, 4096, 4104, 8190, 16380, 32760, 32768, 32776, 65520, 0x10000, 0xfff000, 1 << 20,
	-1 << 20, 0x7ffffff8, -0x80000000,
}

func (g *gen) disp() int32 {
	switch g.rng.Intn(4) {
	case 0:
		return int32(g.rng.Uint32())
	case 1:
		return int32(8 * (g.rng.Intn(200) - 100))
	}
	return dispVals[g.rng.Intn(len(dispVals))]
}

// addr returns a memory operand whose effective address is byte eff of the
// case's memory, for an access of size bytes, and fixes the input values
// of its registers. Registers already fixed by an earlier address keep
// their value.
func (g *gen) addr(size int) (masm.Addr, int) {
	c := g.c
	if c.mem == nil {
		c.mem = heapBytes(memSize)
		g.rng.Read(c.mem)
	}
	buf := uint64(uintptr(unsafe.Pointer(&c.mem[0])))
	for {
		eff := 16 + g.rng.Intn(memSize-32-size)
		if g.rng.Intn(2) == 0 {
			eff &^= size - 1
		}
		target := buf + uint64(eff)
		base := g.reg()
		index := masm.NoReg
		scale := uint8(1)
		if g.rng.Intn(5) < 2 {
			index = g.reg()
			scale = []uint8{1, 2, 4, 8}[g.rng.Intn(4)]
		}
		disp := g.disp()
		switch {
		case index == masm.NoReg:
			if c.fixed[base] {
				d := int64(target - c.in.R[base])
				if d != int64(int32(d)) {
					continue
				}
				disp = int32(d)
			} else {
				c.in.R[base] = target - uint64(int64(disp))
			}
		case base == index:
			k := uint64(scale) + 1
			if c.fixed[base] {
				d := int64(target - c.in.R[base]*k)
				if d != int64(int32(d)) {
					continue
				}
				disp = int32(d)
			} else {
				// v*k + disp = target, with v rounded down and disp
				// absorbing the remainder.
				t := int64(target) - int64(disp)
				v := t / int64(k)
				d := int64(disp) + t - v*int64(k)
				if d != int64(int32(d)) {
					continue
				}
				disp = int32(d)
				c.in.R[base] = uint64(v)
			}
		default:
			if !c.fixed[index] {
				if g.rng.Intn(3) == 0 {
					c.in.R[index] = g.rng.Uint64()
				} else {
					c.in.R[index] = uint64(int64(g.rng.Intn(129) - 64))
				}
			}
			iv := c.in.R[index] * uint64(scale)
			if c.fixed[base] {
				d := int64(target - c.in.R[base] - iv)
				if d != int64(int32(d)) {
					continue
				}
				disp = int32(d)
			} else {
				c.in.R[base] = target - iv - uint64(int64(disp))
			}
		}
		c.fixed[base] = true
		if index != masm.NoReg {
			c.fixed[index] = true
		}
		return masm.Addr{Base: base, Index: index, Scale: scale, Disp: disp}, eff
	}
}

// --- running ---

func runCases(t *testing.T, cases []*tcase, far bool) {
	const batch = 256
	for i := 0; i < len(cases); i += batch {
		j := min(i+batch, len(cases))
		if !runBatch(t, cases[i:j], far) {
			return
		}
	}
}

func runBatch(t *testing.T, cs []*tcase, far bool) bool {
	t.Helper()
	a := Assembler(t)
	a.SetFarBranches(far)
	for _, c := range cs {
		c.start = a.NewLabel()
		a.Bind(c.start)
		e := &ectx{c: c, taken: a.NewLabel()}
		c.emit(a, e)
		a.Ret()
		c.end = a.NewLabel()
		a.Bind(c.end)
		a.Bind(e.taken)
		a.MoveImm(c.marker, markerVal)
		a.Ret()
	}
	p := Load(t, a)
	bad := 0
	for _, c := range cs {
		if *traceFlag {
			fmt.Fprintf(os.Stderr, "masmtest: %s at %#x\n", c.name, p.Addr(a.LabelOffset(c.start)))
		}
		st := c.in
		if c.mem != nil {
			copy(c.mem, c.memIn)
		}
		p.RunAt(a.LabelOffset(c.start), &st)
		if msg := check(p, c, &st); msg != "" {
			bad++
			code := p.Code[a.LabelOffset(c.start):a.LabelOffset(c.end)]
			t.Errorf("%s (far %v, mode %d, marker %v):\n%s  code: % x", c.name, far, c.mode, c.marker, msg, code)
			if bad >= 10 {
				t.Fatalf("too many failures")
			}
		}
		runtime.KeepAlive(c.mem)
	}
	return bad == 0
}

func (c *tcase) expect(p *Prog, f func(w *result)) *result {
	w := &result{State: c.in, c: c, code: p.Block.Addr(), a: p.A}
	if c.mem != nil {
		w.mem = append([]byte(nil), c.memIn...)
	}
	f(w)
	return w
}

func check(p *Prog, c *tcase, got *State) string {
	w := c.expect(p, c.want)
	msg := diff(p.A, c, w, got)
	if msg == "" || c.alt == nil {
		return msg
	}
	if diff(p.A, c, c.expect(p, c.alt), got) == "" {
		return ""
	}
	return msg
}

func diff(a masm.Assembler, c *tcase, w *result, got *State) string {
	var b strings.Builder
	if got.Reserved != [2]uint64{Canary0, Canary1} {
		fmt.Fprintf(&b, "  reserved registers changed: %#x\n", got.Reserved)
	}
	for r := masm.Reg(0); r < masm.NumRegs; r++ {
		if !a.HasReg(r) || contains(c.clobber, r) {
			continue
		}
		if got.R[r] != w.R[r] {
			fmt.Fprintf(&b, "  %v = %#x, want %#x (in %#x)\n", r, got.R[r], w.R[r], c.in.R[r])
		}
	}
	for f := masm.FReg(0); f < masm.NumFRegs; f++ {
		if !a.HasFReg(f) || got.F[f] == w.F[f] {
			continue
		}
		g, x := math.Float64frombits(got.F[f]), math.Float64frombits(w.F[f])
		if c.looseNaN && g != g && x != x {
			continue
		}
		fmt.Fprintf(&b, "  %v = %#x (%v), want %#x (%v) (in %#x)\n", f, got.F[f], g, w.F[f], x, c.in.F[f])
	}
	if c.mem != nil {
		for i := range c.mem {
			if i >= c.skip[0] && i < c.skip[1] {
				continue
			}
			if c.mem[i] != w.mem[i] {
				fmt.Fprintf(&b, "  mem[%d] = %#x, want %#x (in %#x)\n", i, c.mem[i], w.mem[i], c.memIn[i])
			}
		}
	}
	return b.String()
}
