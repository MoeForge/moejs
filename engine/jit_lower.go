//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"fmt"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/masm"
)

// The B1 lowering: one template per instruction, emitted through the
// portable macro-assembler (internal/jit/masm). This file is the API the
// templates are written against: engine/jit_ops_*.go and
// engine/jit_core_ops.go.
//
// # Machine state while a template runs
//
//   - masm.Frame holds the base of the running frame: register i is the
//     Value at Frame + 16*i (L.Reg(i, 0) is its pointer word, L.Reg(i, 1)
//     its bits word). Frames live in an array on the goroutine stack:
//     stores into them need no write barrier.
//   - masm.Ctx holds the session's *jitCtx (jit_ctx.go): the running
//     frame's inline caches (L.ICEntry), the prototype epoch, the write
//     barrier flag, the realm, the allocation pool, fuel, and the running
//     frame's record (this, callee, environment: L.LoadThis, L.LoadCallee,
//     L.LoadEnv).
//   - Every other register is free at the start of an instruction and
//     dead at its end: a template keeps nothing in a machine register from
//     one instruction to the next. Templates use R0..R8 and F0..F13 (the
//     registers every architecture has). masm's hidden scratch registers
//     are clobbered by any operation.
//   - After any exit (ExitOp, ExitHelper, a back edge's fuel exit) only
//     masm.Frame and masm.Ctx are valid: reload everything else.
//
// # What a template must do
//
//   - Reproduce run's case bit for bit on its fast path, and leave through
//     an exit for everything else.
//   - Perform no visible effect before its last guard when it leaves
//     through ExitOp: the exit runs the whole instruction again, in Go.
//     After an effect, finish through ExitHelper, whose Go helper does the
//     rest of the instruction.
//   - Write R[A] only once it has its result (run's rule,
//     TestAssignIntoRegisterThrows).
//   - Test the write barrier flag before any pointer store into the heap
//     (L.BranchWB) and leave while it is set; a scalar stored over a
//     scalar needs no barrier.
//   - Read realm-dependent data only through masm.Ctx (code is shared by
//     every realm that runs the template), never as an immediate; see
//     L.LoadRealm, L.LoadGlobal, L.ICEntry. MovePtr is for process-wide
//     data only (L.LoadConst's constants, which every realm shares).
//   - End by falling through to the next instruction or by jumping to a
//     label of L.Target or an exit.
//
// # Exits
//
// An exit leaves native code at the instruction's pc with every frame
// register in its slot, for the session loop in Go (jit_session.go):
//
//   - L.ExitOp(): the session runs the instruction in Go with the
//     interpreter's own code for it (jitStep: run's case or coldOp, on a
//     copy of the frame in the interpreter's register stack) and continues
//     at the native code of the pc that returns: the next instruction, a
//     jump's target, a handler after a throw, JmpCaseK's case. Any pc of
//     the function works (the baseline pc map has every instruction start).
//   - L.ExitHelper(h, regs...): the session copies the named registers'
//     values (and the argument words of L.SetArg) into a jitExit and calls
//     the Go helper h, which computes the instruction's result and names
//     the registers it goes to (jitExit.SetOut); the session writes them
//     and native code continues right after the exit. An error from h
//     unwinds as a throw at the instruction's pc. A helper gets values,
//     never a pointer into the frame array: nothing outside the session's
//     own Go frame may point into it (convention 4).
//   - L.ExitLightAt(light, out, full...): a light helper (jitLight), for
//     the Go part of an instruction that runs no JavaScript, cannot throw
//     and does not measure memory: the session runs it right where native
//     code left, without publishing the native frames or rebuilding the
//     context, an order of magnitude cheaper than an ExitHelper. When it
//     declines (a case it does not take), the site's full exit runs as if
//     the light one were not there: an ExitHelper's helper, the ExitOp.
//     L.ExitWideAt is the same for a helper that needs more of the frame
//     than two registers' values (jitLightWideIn).
//
// A guard leaves through ExitOp by branching to the label L.ExitOp()
// returns; every guard of an instruction may share it (the stub is out
// of line). ExitHelper is emitted where it is called; L.ExitHelperAt
// emits it out of line and returns its label.
//
// # Labels
//
// L.Target(pc) is the label of the native code of instruction pc: a jump
// template branches to L.Target(bytecode.JumpTarget(pc, w)).
//
// # Back edges
//
// A jump template whose target is at or before its own pc (a back edge)
// calls L.BackEdge() on the taken path, before the jump (and a rotated
// loop's compare-and-branch on both ways out, as run checks): it takes a unit
// of fuel and leaves through a fuel exit when the fuel runs out, so that
// interrupts and stop-the-world pauses are never held up (convention 7).
// The session makes run's interrupt check at that exit.

// jitTemplate emits the native code of one instruction. It returns false
// when it emitted nothing, and the lowering emits an ExitOp for the
// instruction: correct for every instruction, and slow.
type jitTemplate func(L *Lower) bool

// jitTemplates maps each opcode to its template; nil means always ExitOp.
// Template files register theirs in an init function (jitRegister), so
// that the template files never touch one table.
var jitTemplates [256]jitTemplate

// jitRegister registers the template of op. Registering an op twice is a
// programming error.
func jitRegister(op bytecode.Op, t jitTemplate) {
	if jitTemplates[op] != nil {
		panic(fmt.Sprintf("engine: two JIT templates for %v", op))
	}
	jitTemplates[op] = t
}

// jitHelper is the Go side of an ExitHelper: the slow part of an
// instruction a template started natively. x holds the instruction, its
// frame's function and the values the template asked for. A helper may
// call back into JavaScript and may throw: its error is the instruction's,
// with run's meaning (a throw, an interrupt). It does not see the frame's
// other registers; it names the registers its results go to with
// x.SetOut.
type jitHelper func(r *Realm, x *jitExit) error

// jitExit is what an ExitHelper's helper sees. The session owns it (one
// per realm, reused): a helper must not keep it.
type jitExit struct {
	PC   int           // the instruction's pc
	W    uint32        // its first word (A, B, C as bytecode.Decode* reads them)
	FD   *FunctionData // the running frame's function
	In   [4]Value      // the values of the registers the template named, in its order
	Args [4]uint64     // the argument words the template stored (L.SetArg)
	Env  *Env          // the frame's current environment
	This Value         // the frame's this

	out    [2]Value
	outReg [2]int16 // -1: none
}

// jitLight is a light helper: the Go part of an instruction that runs no
// JavaScript, throws nothing, reads no frame register but the values it
// gets, and does not measure the realm's memory. Under a memory limit
// only helpers marked noCharge may run. The session runs them without
// publishing the native frames to Go's readers (the frame table, the
// registers in the interpreter's stack) and without rebuilding the
// context, so it may not change what the context caches either: r.ic, the
// prototype epoch, the realm's memory limit, the allocation pool. It
// returns the value of the site's out register (when the site has one) and
// true, or false, having changed nothing visible, when it does not take
// the case: the site's full exit then runs (jitSite.full), which may do
// anything an exit may. Allocating is not a visible change; a light helper
// that allocates and then declines leaves garbage.
//
// Its arguments past r and s are what a light helper gets, by value
// (convention 4: never a pointer into the frame array; a pointer to the
// session's stack would escape through the function value): the values a
// and b of the site's first two registers (regs[0], regs[1]), the exit's
// first argument word arg (L.SetArg(0, ...)) and the frame's inline cache
// base icBase (FunctionData.icBase: its entry i is r.ic[icBase+i]). Eight
// words, each its own argument, which Go passes in registers: a light
// exit is the common exit of hot code (Splay makes some 25,000 an
// iteration), and a struct of them (more than four words) was built on
// the stack and loaded from there. A site with fewer registers gets some
// register's value in the others: a helper reads only its site's. A
// helper that needs more takes jitLightWideIn.
type jitLight func(r *Realm, s *jitSite, a, b Value, arg uint64, icBase uint32) (Value, bool)

// jitLightWide is a light helper (jitLight's contract) that gets
// jitLightWideIn: the light exits of ExitWideAt and wideSite.
type jitLightWide func(r *Realm, s *jitSite, in jitLightWideIn) (Value, bool)

// jitLightWideIn is a light helper's arguments (jitLight) with up to four
// registers' values (zero past the site's) and the frame's function,
// environment and this.
type jitLightWideIn struct {
	In     [4]Value
	Fn     *Object // the frame's function
	Env    *Env    // the frame's environment
	This   Value
	Arg    uint64
	ICBase uint32
}

// SetOut makes the session store v into register reg of the frame when the
// helper returns without an error; i (0 or 1) is the output's index, for
// the instructions that write two registers (GetElemRef).
func (x *jitExit) SetOut(i int, reg int, v Value) {
	x.out[i], x.outReg[i] = v, int16(reg)
}

// X returns the instruction's i-th extra word.
func (x *jitExit) X(i int) uint32 { return x.FD.code.Code[x.PC+1+i] }

// Lower is the state of the lowering of one function. Templates emit
// through L.A and the methods below.
type Lower struct {
	A    masm.Assembler // the assembler; templates emit through it directly
	Code *bytecode.Function
	meta *funcMeta // the template's materialized constants, shared by every realm

	labels []masm.Label   // per pc: the native code of the instruction (0 where none starts)
	sites  []jitSite      // exit sites by index (jitCode.sites)
	pc     int            // the instruction being lowered
	w      uint32         // its first word
	opExit masm.Label     // the instruction's ExitOp stub (0: none yet)
	allocs bool           // a template takes from the allocation pool (jitCode.allocs)
	code   *jitCode       // the code being made (the native entry stores it in the frame record)
	entry  masm.Label     // the native call entry
	calls  []jitCallLabel // the native calls (jitCode.calls)
	dchk   []masm.Label   // per loop header: its D region check for jumps from outside its loop (jit_opt.go), nil without the D tier
	noBack bool           // the instruction took its back edge's fuel at its start (a rotated loop's header, jit_opt.go)
	end    masm.Label     // the end of the instructions' inline code; deferred stubs follow
	leave  masm.Label     // the code's one leave sequence (emitExit), once hasLv
	hasLv  bool
	nat    masm.Label // the code's native publication of a builtin's call (jcNativeStub), once hasNat
	hasNat bool
	marks  *jitMarkAsm // A, with the perf map on (jit_perfmap.go)
	err    error

	poly        masm.Label // the code's polyIC probe (polyLabel), once hasPoly
	hasPoly     bool
	polyGet     masm.Label // the code's polyIC read for GetProp (polyGetLabel), once hasPolyGet
	hasPolyGet  bool
	typedGet    masm.Label // the code's typed array read for GetElem (typedGetLabel), once hasTypedGet
	hasTypedGet bool
}

// jitSite is one exit site: what the session needs to service the exit
// and where native code continues after it.
type jitSite struct {
	kind   uint8 // jitExit*
	nregs  uint8
	pc     uint32
	regs   [4]uint8 // registers whose values a helper gets
	helper jitHelper
	resume masm.Label // where native code continues (all kinds but jitExitOp)
	off    uint32     // native offset of resume, once the code is finished
	to     int32      // a fuel exit's: the pc its edge goes on at (BackEdgeTo), -1 unknown
	// A light exit's (jitExitLight): the light helper, the register its
	// result goes to (-1: none), the exit that runs when it declines
	// (jitExitHelper with helper, jitExitOp, jitExitCtor), and what the
	// light helper reads of the instruction: its first word, its first
	// extra word (0 when it has none) and the template's meta (constants
	// and keys; code is per template, so the meta is the code's own). A
	// Call's call exit has the word too (jitCallBuiltin).
	light    jitLight
	lightW   jitLightWide // instead of light: a wide light exit
	out      int16
	full     uint8
	noCharge bool // the light helper cannot allocate JS memory or trigger a measurement, even on refusal
	w, x     uint32
	meta     *funcMeta
}

// PC returns the pc of the instruction being lowered.
func (L *Lower) PC() int { return L.pc }

// W returns the first word of the instruction being lowered.
func (L *Lower) W() uint32 { return L.w }

// Op returns the opcode of the instruction being lowered.
func (L *Lower) Op() bytecode.Op { return bytecode.Op(L.w) }

// A8, B8 and C8 return the instruction's A, B and C operands.
func (L *Lower) A8() int { return int(bytecode.DecodeA(L.w)) }
func (L *Lower) B8() int { return int(bytecode.DecodeB(L.w)) }
func (L *Lower) C8() int { return int(bytecode.DecodeC(L.w)) }

// X returns the instruction's i-th extra word (X(0) is the word after the
// first). Panics if the op has fewer.
func (L *Lower) X(i int) uint32 {
	if i >= L.Op().ExtraWords() {
		panic(fmt.Sprintf("engine: %v has no extra word %d", L.Op(), i))
	}
	return L.Code.Code[L.pc+1+i]
}

// Next returns the pc of the next instruction.
func (L *Lower) Next() int { return L.pc + 1 + L.Op().ExtraWords() }

// Target returns the label of the native code of the instruction at pc,
// which must start an instruction of the function.
func (L *Lower) Target(pc int) masm.Label {
	if pc < 0 || pc >= len(L.labels) || L.labels[pc] == 0 {
		panic(fmt.Sprintf("engine: JIT jump to pc %d, which starts no instruction", pc))
	}
	if L.dchk != nil {
		if l := jitRegionCheckTarget(L, pc); l != 0 {
			return l // a jump into a loop from outside: its region check first
		}
	}
	return L.labels[pc]
}

// Reg returns the address of word w (0: pointer word, 1: bits word) of
// register i of the running frame.
func (L *Lower) Reg(i, w int) masm.Addr { return masm.Slot(i, w) }

// LoadReg loads register i into ptr:bits.
func (L *Lower) LoadReg(ptr, bits masm.Reg, i int) { L.A.LoadPair(ptr, bits, masm.Slot(i, 0)) }

// StoreReg stores ptr:bits into register i (frame memory: no barrier).
func (L *Lower) StoreReg(i int, ptr, bits masm.Reg) { L.A.StorePair(masm.Slot(i, 0), ptr, bits) }

// MoveReg copies register src to register dst.
func (L *Lower) MoveReg(dst, src int) {
	if dst != src {
		L.A.Copy16(masm.Slot(dst, 0), masm.Slot(src, 0))
	}
}

// StoreScalar stores the scalar of the given bits into register i: its
// pointer word becomes nil.
func (L *Lower) StoreScalar(i int, bits masm.Reg) {
	L.A.StoreImm(masm.W64, masm.Slot(i, 0), 0)
	L.A.Store(masm.W64, masm.Slot(i, 1), bits)
}

// StoreScalarImm stores the scalar of bits imm into register i.
func (L *Lower) StoreScalarImm(i int, imm uint64) {
	L.A.StoreImm(masm.W64, masm.Slot(i, 0), 0)
	L.A.StoreImm(masm.W64, masm.Slot(i, 1), int64(imm))
}

// Ctx returns the address of the context field at off (the jitCtx*
// constants).
func (L *Lower) Ctx(off int32) masm.Addr { return masm.Mem(masm.Ctx, off) }

// ICEntry loads into dst the address of the running frame's first inline
// cache entry and returns the address of its entry i (the high 16 bits of
// an X word). The entry's fields: Shape at +0 (a pointer), Epoch at +8
// (uint32), loc at +12 (the slot in the low 24 bits, the holder's depth
// in the high 8): use .Offset on the result. The address is valid until
// the next exit (the table may move while Go runs).
func (L *Lower) ICEntry(dst masm.Reg, i int) masm.Addr {
	L.A.Load(masm.W64, dst, L.Ctx(jitCtxICFrame))
	return masm.Mem(dst, int32(i)*jitICSize)
}

// BranchEpochNe branches to l when the uint32 at m (an entry's Epoch) is
// not the realm's prototype epoch. Clobbers tmp.
func (L *Lower) BranchEpochNe(m masm.Addr, tmp masm.Reg, l masm.Label) {
	L.A.Load(masm.W32, tmp, L.Ctx(jitCtxEpoch))
	L.A.BranchCmpMem(masm.Ne, masm.W32, m, tmp, l)
}

// LoadRealm sets dst to the session's realm (*Realm).
func (L *Lower) LoadRealm(dst masm.Reg) { L.A.Load(masm.W64, dst, L.Ctx(jitCtxRealm)) }

// LoadGlobal sets dst to the realm's global object (*Object).
func (L *Lower) LoadGlobal(dst masm.Reg) {
	L.LoadRealm(dst)
	L.A.Load(masm.W64, dst, masm.Mem(dst, jitRealmGlobal))
}

// LoadStringPrototype sets dst to the realm's String.prototype.
func (L *Lower) LoadStringPrototype(dst masm.Reg) {
	L.LoadRealm(dst)
	L.A.Load(masm.W64, dst, masm.Mem(dst, jitRealmIntr)) // *Intrinsics
	L.A.Load(masm.W64, dst, masm.Mem(dst, jitIntrStrProt))
}

// loadRec sets dst to the running frame's record (jitRec*).
func (L *Lower) loadRec(dst masm.Reg) { L.A.Load(masm.W64, dst, L.Ctx(jitCtxRec)) }

// LoadThis sets ptr:bits to the frame's this (run's ev.this: an arrow
// function's is its captured one). Clobbers ptr first, so ptr may not be
// needed for anything else.
func (L *Lower) LoadThis(ptr, bits masm.Reg) {
	L.loadRec(ptr)
	L.A.LoadPair(ptr, bits, masm.Mem(ptr, jitRecThis))
}

// LoadCallee sets dst to the running function's object (*Object).
func (L *Lower) LoadCallee(dst masm.Reg) {
	L.loadRec(dst)
	L.A.Load(masm.W64, dst, masm.Mem(dst, jitRecFn))
}

// LoadEnv sets dst to the frame's current closure environment (*Env: its
// parent at +0, its slot i at +16+16*i).
func (L *Lower) LoadEnv(dst masm.Reg) {
	L.loadRec(dst)
	L.A.Load(masm.W64, dst, masm.Mem(dst, jitRecEnv))
}

// LoadConst sets ptr:bits to constant k of the function: the template's
// materialized constant, the same for every realm (funcMeta is shared;
// its pointers are process-wide strings and BigInts, which the compiled
// code keeps alive through the meta).
func (L *Lower) LoadConst(ptr, bits masm.Reg, k int) {
	c := L.meta.consts[k]
	L.A.MovePtr(ptr, uintptr(c.ptr))
	L.A.MoveImm(bits, int64(c.bits))
}

// ExitOp returns the label of the instruction's ExitOp stub, which leaves
// native code before any effect of the instruction, runs it in Go and
// continues where it leads. Every guard of one instruction may branch to
// the same label.
func (L *Lower) ExitOp() masm.Label {
	if L.opExit == 0 {
		L.opExit = L.A.NewLabel()
		l, site := L.opExit, L.addSite(jitSite{kind: jitExitOp, pc: uint32(L.pc)})
		L.A.Defer(func() {
			L.A.Bind(l)
			L.emitExit(site)
		})
	}
	return L.opExit
}

// ExitHelper leaves native code here, calls h with the values of regs (at
// most four frame registers, in x.In) and continues right after it. Store
// argument words with SetArg first.
func (L *Lower) ExitHelper(h jitHelper, regs ...int) {
	resume := L.A.NewLabel()
	site := L.addSite(L.helperSite(h, regs, resume))
	L.emitExit(site)
	L.A.Bind(resume)
}

// ExitHelperAt emits an ExitHelper out of line and returns its label: a
// branch there runs args (when not nil: SetArg stores), leaves for h and
// continues at cont.
func (L *Lower) ExitHelperAt(h jitHelper, regs []int, args func(), cont masm.Label) masm.Label {
	l := L.A.NewLabel()
	site := L.addSite(L.helperSite(h, regs, cont))
	L.A.Defer(func() {
		L.A.Bind(l)
		if args != nil {
			args()
		}
		L.emitExit(site)
	})
	return l
}

func (L *Lower) helperSite(h jitHelper, regs []int, resume masm.Label) jitSite {
	if len(regs) > 4 {
		panic("engine: an ExitHelper takes at most four registers")
	}
	s := jitSite{kind: jitExitHelper, pc: uint32(L.pc), helper: h, resume: resume, nregs: uint8(len(regs))}
	for i, r := range regs {
		s.regs[i] = uint8(r)
	}
	return s
}

// ExitLightAt, like ExitHelperAt and ExitOp, must be called while the
// instruction is lowered, not from code a template defers (masm's Defer
// runs it after the last instruction, whose pc the site would take).
//
// ExitLightAt emits out of line a light exit and returns its label: a
// branch there runs args (when not nil: SetArg stores; a light helper sees
// word 0) and leaves for light with the values of regs; its result goes
// to register out (-1: none) and native code continues at cont. When light
// declines, the full helper h runs with the same registers and argument
// words and continues at cont, or, with h nil, the instruction's ExitOp
// runs (which must then be correct after anything the code before the
// branch did: no effect may precede it).
func (L *Lower) ExitLightAt(light jitLight, out int, h jitHelper, regs []int, args func(), cont masm.Label) masm.Label {
	full := uint8(jitExitHelper)
	if h == nil {
		full = jitExitOp // the session's ExitOp reads only the site's pc
	}
	return L.lightExitAt(L.lightSite(light, out, full, h, regs, cont), args)
}

// ExitWideAt is ExitLightAt for a light helper that gets jitLightWideIn.
func (L *Lower) ExitWideAt(light jitLightWide, out int, h jitHelper, regs []int, args func(), cont masm.Label) masm.Label {
	full := uint8(jitExitHelper)
	if h == nil {
		full = jitExitOp
	}
	return L.lightExitAt(L.wideSite(light, out, full, h, regs, cont), args)
}

func (L *Lower) lightExitAt(s jitSite, args func()) masm.Label {
	l := L.A.NewLabel()
	site := L.addSite(s)
	L.A.Defer(func() {
		L.A.Bind(l)
		if args != nil {
			args()
		}
		L.emitExit(site)
	})
	return l
}

// lightSite is the site of a light exit whose full exit is full (with
// helper h for jitExitHelper) and which continues at resume.
func (L *Lower) lightSite(light jitLight, out int, full uint8, h jitHelper, regs []int, resume masm.Label) jitSite {
	s := L.helperSite(h, regs, resume)
	s.kind, s.full, s.light, s.out = jitExitLight, full, light, int16(out)
	s.w, s.meta = L.w, L.meta
	if L.Op().ExtraWords() > 0 {
		s.x = L.X(0)
	}
	return s
}

// wideSite is lightSite for a light helper that gets jitLightWideIn.
func (L *Lower) wideSite(light jitLightWide, out int, full uint8, h jitHelper, regs []int, resume masm.Label) jitSite {
	s := L.lightSite(nil, out, full, h, regs, resume)
	s.lightW = light
	return s
}

// SetArg stores src into exit argument word i (0..3) for an ExitHelper.
// Scalars only: the context is not scanned by the collector, so a pointer
// stored there keeps nothing alive. Pass pointers in frame registers.
func (L *Lower) SetArg(i int, src masm.Reg) {
	L.A.Store(masm.W64, L.Ctx(jitCtxArg+int32(8*i)), src)
}

// SetArgImm stores imm into exit argument word i.
func (L *Lower) SetArgImm(i int, imm int64) {
	L.A.StoreImm(masm.W64, L.Ctx(jitCtxArg+int32(8*i)), imm)
}

// BranchWB branches to l while the runtime's write barrier is on (the
// collector marks): a template must then not store a pointer into the
// heap itself (convention 6). Clobbers tmp.
func (L *Lower) BranchWB(tmp masm.Reg, l masm.Label) {
	L.A.Load(masm.W64, tmp, L.Ctx(jitCtxWBFlag))
	L.A.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(tmp, 0), 0, l)
}

// BackEdge makes run's check of a back edge: it leaves through a fuel
// exit (out of line) when an interrupt is pending (the realm's flag is
// negative: run's interruptFlag.Load() < 0, which the session turns into
// the InterruptedError) or when the fuel runs out; native code continues
// right after it. Call it where run checks: on a backward jump, and on
// both ways out of a compare-and-branch whose offset is negative (a
// rotated loop's back edge, taken or not). Clobbers R0.
func (L *Lower) BackEdge() { L.BackEdgeTo(-1) }

// BackEdgeTo is BackEdge on the way to the instruction at pc, which the
// fuel exit records (jitSite.to): the D tier enters a loop's region at a
// fuel exit of an edge to its header.
func (L *Lower) BackEdgeTo(pc int) {
	if L.noBack {
		return // taken at the instruction's start (jitLower)
	}
	a := L.A
	l, resume := a.NewLabel(), a.NewLabel()
	site := L.addSite(jitSite{kind: jitExitFuel, pc: uint32(L.pc), resume: resume, to: int32(pc)})
	a.Load(masm.W64, masm.R0, L.Ctx(jitCtxIntr))
	a.BranchCmpMemImm(masm.Lt, masm.W32, masm.Mem(masm.R0, 0), 0, l)
	a.BranchAddMemImm(masm.W64, masm.Signed, L.Ctx(jitCtxFuel), -1, l)
	a.Bind(resume)
	a.Defer(func() {
		a.Bind(l)
		L.emitExit(site)
	})
}

// Fail makes the lowering fail: the function is not compiled and stays in
// the interpreter. For what a template cannot handle and is not worth an
// exit (an operand layout it does not know).
func (L *Lower) Fail(err error) {
	if L.err == nil {
		L.err = err
	}
}

// addSite appends an exit site and returns its index.
func (L *Lower) addSite(s jitSite) uint32 {
	L.sites = append(L.sites, s)
	return uint32(len(L.sites) - 1)
}

// emitExit emits the exit of site: the site's index and reason in R0
// (index<<8 | reason) and a jump to the code's one leave sequence, out of
// line, which stores them into the context and leaves (jitLeave): ten
// bytes per exit site instead of fifty (a large function has thousands of
// sites, whose code shares the caches with the code that runs). The
// session continues at the site's resume label, or for ExitOp at the
// native code of the pc jitStep returns. Clobbers R0 and R1.
func (L *Lower) emitExit(site uint32) {
	if site >= 1<<24 {
		panic("engine: JIT: more than 2^24 exit sites")
	}
	a := L.A
	a.MoveImm(masm.R0, int64(site)<<8|int64(L.sites[site].kind))
	a.Jump(L.leaveLabel())
}

// leaveLabel returns the label of the code's one leave sequence, out of
// line: it leaves through the exit whose site and reason R0 holds (site<<8
// | reason). Clobbers R0 and R1.
func (L *Lower) leaveLabel() masm.Label {
	a := L.A
	if !L.hasLv {
		L.leave, L.hasLv = a.NewLabel(), true
		a.Defer(func() {
			a.Bind(L.leave)
			a.Move(masm.W32, masm.R1, masm.R0)
			a.AndImm(masm.W32, masm.R1, masm.R1, 0xFF)
			a.Store(masm.W32, L.Ctx(jitCtxExit), masm.R1)
			a.ShrImm(masm.W32, masm.R0, masm.R0, 8)
			a.Store(masm.W32, L.Ctx(jitCtxSite), masm.R0)
			jitLeave(a)
		})
	}
	return L.leave
}

// jitLeave emits the jump out of native code: the frame base and the
// record become offsets from ctx.base (the goroutine stack may move while
// Go runs: jitEnter adds the new base), then a jump to jitExitStub, which
// returns to the session. Clobbers R0 and R1.
func jitLeave(a masm.Assembler) {
	a.Load(masm.W64, masm.R0, masm.Mem(masm.Ctx, jitCtxBase))
	a.Sub(masm.W64, masm.R1, masm.Frame, masm.R0)
	a.Store(masm.W64, masm.Mem(masm.Ctx, jitCtxFrame), masm.R1)
	a.Load(masm.W64, masm.R1, masm.Mem(masm.Ctx, jitCtxRec))
	a.Sub(masm.W64, masm.R1, masm.R1, masm.R0)
	a.Store(masm.W64, masm.Mem(masm.Ctx, jitCtxRec), masm.R1)
	a.JumpMem(masm.Mem(masm.Ctx, jitCtxCallGo))
}
