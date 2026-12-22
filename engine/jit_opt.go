//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/execmem"
	"github.com/MoeForge/moejs/internal/jit/masm"
	"github.com/MoeForge/moejs/internal/jit/opt"
)

// The D tier in the engine (internal/jit/opt): optimized regions of hot loops, compiled from the
// feedback of a profiling window (jit_opt_fb.go), entered from the
// baseline code at the loop's header and left back into it.
//
// # Finding hot loops
//
// The baseline counts nothing per loop: its back edges take fuel
// (convention 7), and the fuel exit, every jitFuel back edges and calls of
// a session, lands on the back edge that spent the last unit. That is a
// sample: a loop whose back edge holds jitOptSamples samples is hot. The
// session then runs the frame from the loop's header through jitProfRun
// for jitOptWindow iterations (the profiling window), merges what it saw
// into the template's feedback and compiles the loop (jitOptCompile).
//
// # Entering a region
//
// The headers are opt's: a loop's natural header, which for the
// compiler's rotated loops is the condition at the bottom (a backward
// compare-and-branch). Each header has a slot (jitD.slot): the entry of
// its live region, 0 for none. The baseline checks it only on the edges
// into the loop from outside (a jump from outside goes through an
// out-of-line check, jitRegionCheckTarget; a fall-through from outside
// passes an inline one, jitRegionHeader): a loop the baseline runs costs
// nothing per iteration. A loop that is already running enters its region
// at a fuel exit of its back edge whose edge goes on at the header
// (jitOptFuel); a rotated loop's header takes its back edge's fuel before
// its compare for that (jitRegionHeaderFuel). Every region starts with a
// prologue that records the region in the frame record's pc word (unused
// otherwise: jitCode.callPC finds a suspended frame's pc) and the frame's
// environment in the context (opt Conv.Env), then runs the region.
//
// # Leaving a region
//
// A region leaves through the exit stub (jitBuildDStub), one for the
// process, which finds the region from the running frame's record (its pc
// word and code), counts the exit and jumps to the baseline's code for the
// exit's pc (an entry exit's too: the header's own code has no check). An
// exit in the loop's body (a guard, an instruction the region does not
// cover) also zeroes the fuel, so that the loop's next back edge takes a
// fuel exit, where the session enters the region again. Exits never reach
// Go themselves.
//
// # Calls
//
// A region calls compiled functions as the baseline does (CallConv): the
// return address is in the region's code, which jitCode.callPC maps to the
// Call through jitRegion.calls (stack walks, unwinding, the entry's
// refusal). The region kept nothing in a register across the call, and
// every register the baseline reads after the Call in its slot, so a call
// that Go finishes continues in the baseline after the Call.
//
// # Realms (convention 3)
//
// A region is per template, like its baseline code. It reads the realm's
// IC table, epoch, global object, plain root shape and call depth through
// the context; its callee guards compare templates (not closures), and the
// inlined callees' guards compare the closure's realm with the context's.
// Allocation sites read the literal's shape from the site's inline cache
// entry at run time; no shape is in the code.
//
// # MemoryLimit
//
// A realm with a memory limit enters no region: its native frames'
// registers must all be in their slots whenever Go may measure (the
// memlive walk reads the published frames), and the pool is off. The header
// check and jitOptFuel test ctx.memLim. A limit set while a region runs is
// seen at the session's next exit, which a region reaches only through the
// baseline: every region exit writes every live value back into its slot
// first, and a region's direct call wrote every register the code after it
// reads into its slot before the call, so what the publication copies is
// complete.

// The D tier's parameters.
const (
	jitOptSamples   = 2  // back-edge fuel samples that make a loop hot
	jitOptWindow    = 32 // iterations of a profiling window
	jitOptSteps     = 20000
	jitOptTries     = 3  // compiles of one loop (after exits made it stale)
	jitOptMaxInline = 40 // instructions of an inlined callee (opt Options.MaxInlineOps)
	jitMaxRegions   = 16 // regions of one function's code
	jitOptSmallFuel = 256
	jitOptExitsBad  = 64 // guard exits of a region before it is recompiled
)

// jitOptFast reports the test modes (a threshold below 100): loops become
// regions at their first sample, from short windows, and sessions run on
// a small fuel so that back edges take fuel exits often.
var jitOptFast = jitCfg.threshold < 100

// jitOptFuel0 is the fuel of a session with the D tier on.
func jitOptFuel0() int64 {
	if jitOptFast {
		return 64
	}
	return jitFuel
}

// jitOptConv is the context and frame convention regions run under.
func jitOptConv() opt.Conv {
	return opt.Conv{
		FrameReg: 12, CtxReg: 13,
		Fuel:         jitCtxFuel,
		Scratch:      jitCtxDScr,
		ScratchWords: jitDScratch,
		WBFlag:       jitCtxWBFlag,
		Pool:         jitCtxPool, PoolIdx: jitCtxPoolIdx, PoolLen: jitCtxPoolLen,
		PoolSlots: joPoolSlots,
		PoolOK:    jitCtxPoolOK,
		PlainRoot: jitCtxPlain,
		Epoch:     jitCtxEpoch, ICTable: jitCtxIC, ICBase: jitCtxICBase,
		Exit:   opt.ExitCtx,
		ExitPC: jitCtxExitPC, ExitStub: jitCtxDStub,
		Global: jitCtxGlobal,
		This:   opt.ThisConv{Supported: true, Rec: jitCtxRec, RecThis: jitRecThis},
		Realm:  jitCtxRealm,
		Env:    jitCtxDEnv,
		Call: opt.CallConv{
			Supported: true,
			Identity:  jitFDCode,
			Entry:     jitEntryPath,
			ReturnPC:  jitCtxRetPC, CallWord: jitCtxCallW,
			ResultPtr: uint8(masm.R0), ResultBits: uint8(masm.R1),
			Inline: opt.InlineConv{
				Supported: true,
				Realm:     jitFDRealm, ICBase: jitFDICBase, Env: jitFDEnv,
				ICUnbound: icUnbound,
				Depth:     jitCtxDepthAt, MaxDepth: MaxCallDepth,
			},
		},
		// The polymorphic sites' further entries (icpoly.go), as the
		// baseline's joPolyProbe reads them.
		Poly: opt.PolyConv{
			Supported: true,
			RealmLazy: joRealmLazy, LazyPoly: joLazyPoly,
			TableSlots: joPolySlots, TableWays: joPolyWays,
			SlotSize: int32(unsafe.Sizeof(polySlot{})), SlotSite: joSlotSite, SlotWay: joSlotWay,
			ICSize: int32(joPolyICSize), Ways: polyWays,
			W: joPolyW, Hits: joPolyHits, Mega: joPolyMega,
		},
	}
}

// jitProtoKeepShape moves a prototype past maxShapeProps that went to
// dictionary mode back to shape mode once the inline caches keep asking
// for its properties (Realm.protoDictMiss), when the JIT is on: in a
// dictionary its methods are not cached (fillGetIC takes no dictionary
// holder), so every call of one misses its inline cache (Crypto's
// BigInteger.prototype, 69 properties, took the slow lookup at every
// x.am(...)). The shape mode costs one shape per property past the limit
// (an owned chain, Shape.addOwned), made once, for the prototypes whose
// reads would hit; a prototype only built, or read by computed keys that
// no cache holds, costs what it does with the JIT off.
var jitProtoKeepShape = jitCfg.on

// jitOptOptions are the options of a region's compile.
func jitOptOptions() opt.Options {
	o := opt.DefaultOptions(jitOptTarget)
	o.Conv = jitOptConv()
	o.MinBackEdges = 1 // the sampling found the loop hot
	o.MaxFunctionOps = 0
	o.MaxInlineOps = jitOptMaxInline
	o.Verify = jitOptStrict      // the tests check every region's IR
	o.CheckConsts = jitOptStrict // and trap on a wrong entry constant
	o.NoMerge = jitOptNoMerge
	return o
}

// jitOptKeepSession reports whether a closure of c that Go calls keeps
// its sessions although c runs in run for Go's calls (jitCode.inRun):
// the D tier asked for its template's feedback (jitProfWanted; the
// session records it, jitProfFrame), or a region of its code is live
// (only a session enters it: a loop that was hot enough for one is not
// idle code, whatever its last sessions did). Small code whose sessions
// run idle gets to run as without the D tier otherwise (jitCode.noteRun);
// inRun is never cleared, so a later hot phase of a loop of it runs in
// run for Go's calls, where the D tier does not sample it (native callers
// keep B1's code and D's regions).
func jitOptKeepSession(c *jitCode, fd *FunctionData) (keep, region bool) {
	if !jitCfg.opt {
		return false, false
	}
	return jitOptSession(c, jitFuncOf(fd.meta))
}

// jitOptSession also serves closure creation, which must not count as a
// call. Report a region only when feedback alone didn't require a session.
func jitOptSession(c *jitCode, f *jitFunc) (keep, region bool) {
	if jitProfWanted(f) {
		return true, false
	}
	if d := c.d; d != nil {
		for i := range d.slot {
			if atomic.LoadUintptr(&d.slot[i]) != 0 {
				return true, true
			}
		}
	}
	return false, false
}

// jitOptLoopInRun counts a closure of code with n loop headers whose
// calls from Go moved to run, named under MOEJS_JIT_DUMP.
func jitOptLoopInRun(fd *FunctionData, n int) {
	jitDStats.LoopsInRun.Add(1)
	if jitOptDump {
		fmt.Fprintf(os.Stderr, "moejs-jit: D loop code in run: %s (%d loops)\n", fd.code.Name, n)
	}
}

// jitOptNoMerge turns off opt's merge of guards and loads across the
// region (MOEJS_JIT_NOMERGE=1): a measuring aid, the same binary with
// and without it.
var jitOptNoMerge = os.Getenv("MOEJS_JIT_NOMERGE") == "1"

// jitD is the D tier's state of one function's code (jitCode.d): its loop
// headers, their entry slots, the regions made. Native code reads slot
// (the header checks) and regs (the exit stub).
type jitD struct {
	hdrs []int32    // the loop headers' pcs (opt's natural loops), ascending
	body [][]uint64 // per header: its loop's instructions, a bit set by pc
	pre  []bool     // per header: it takes its loop's fuel (jitRegionHeaderFuel)
	nob  []uint64   // by pc: a backward jump whose fuel its loop's header takes
	slot []uintptr  // per header: the prologue of its live region, 0 for none
	smp  []atomic.Uint32
	mu   sync.Mutex
	try  []uint8 // per header: compiles made (jitOptTries ends them)
	nreg int
	regs [jitMaxRegions]atomic.Pointer[jitRegion]
	pool atomic.Bool // a region takes from the allocation pool
	// fi is the index in slot, smp and try of the region of the whole
	// function (a function region, entered at the code's start), -1 when
	// the code has none: loop-free code only (jitFuncRegionCandidate).
	fi int
}

// jitAllHot is the feedback that makes every loop a region candidate:
// jitNewD finds the loops as opt does.
type jitAllHot struct{}

func (jitAllHot) Site(int) opt.Site    { return opt.Site{Count: 1} }
func (jitAllHot) BackEdges(int) uint32 { return 1 }

// jitNewD returns the D state of code, nil when the D tier is off or code
// has no loop. The headers are opt's (SelectRegions), so that a region is
// entered where opt's region starts: a rotated loop's (the compiler's
// for and while) is its condition at the bottom, a backward
// compare-and-branch, not the body its back edge jumps to.
func jitNewD(code *bytecode.Function) *jitD {
	if !jitCfg.opt || !jitOptArch {
		return nil
	}
	var loops []opt.RegionSpec
	for _, rs := range opt.SelectRegions(code, jitAllHot{}, jitOptOptions()) {
		if rs.Loop {
			loops = append(loops, rs)
		}
	}
	fi := -1
	if len(loops) == 0 {
		if !jitFuncRegionCandidate(code) {
			return nil
		}
		fi = 0
	}
	sort.Slice(loops, func(i, j int) bool { return loops[i].Entry < loops[j].Entry })
	n := len(loops)
	words := (len(code.Code) + 63) / 64
	m := max(n, fi+1)
	d := &jitD{hdrs: make([]int32, n), body: make([][]uint64, n), pre: make([]bool, n), nob: make([]uint64, words),
		slot: make([]uintptr, m), smp: make([]atomic.Uint32, m), try: make([]uint8, m), fi: fi}
	for i, rs := range loops {
		d.hdrs[i] = int32(rs.Entry)
		d.body[i] = make([]uint64, words)
		for _, pc := range rs.PCs {
			d.body[i][pc>>6] |= 1 << (pc & 63)
		}
	}
	// A backward jump to an instruction that is no header (a rotated
	// loop's, to its body after the condition) closes a cycle through the
	// header of the innermost loop holding both: that header takes the
	// fuel (once per iteration, as the jump did), so that the fuel exit's
	// edge goes on at the header, where the region starts.
	for pc := 0; pc < len(code.Code); pc += 1 + bytecode.Op(code.Code[pc]).ExtraWords() {
		if !jitBackward(code.Code, pc) {
			continue
		}
		t := bytecode.JumpTarget(pc, code.Code[pc])
		if d.header(t) >= 0 {
			continue
		}
		best, size := -1, 0
		for i, rs := range loops {
			if d.inBody(i, pc) && d.inBody(i, t) && (best < 0 || len(rs.PCs) < size) {
				best, size = i, len(rs.PCs)
			}
		}
		if best >= 0 {
			d.pre[best] = true
			d.nob[pc>>6] |= 1 << (pc & 63)
		}
	}
	return d
}

// jitOptFuncRegions turns function regions on (MOEJS_JIT_DFUNC=1). They
// stay off by default: some rows of the V8 suite are slower with them.
var jitOptFuncRegions = os.Getenv("MOEJS_JIT_DFUNC") == "1"

// The sizes of a function region's code, in instructions: below
// jitOptMinFunc, the prologue and the exit at its Ret cost more than the
// region saves (such a function is inlined into its callers' regions).
const (
	jitOptMinFunc = 6
	jitOptMaxFunc = 200
)

// jitFuncRegionCandidate reports whether loop-free code may have a
// function region: a frame the native entry makes whole (no rest, no
// arguments object, no captured bindings, no forwarded arguments), no
// handler, not a generator's or an async function's.
func jitFuncRegionCandidate(code *bytecode.Function) bool {
	if !jitOptFuncRegions || code.Generator || code.Async || code.HasRest || code.HasArguments || code.ForwardArguments ||
		code.NewTarget || len(code.CaptureLayout) > 0 || code.Extra != nil || len(code.Handlers) > 0 {
		return false
	}
	switch code.Kind {
	case bytecode.KindNormal, bytecode.KindMethod, bytecode.KindArrow:
	default:
		return false
	}
	n := 0
	for pc := 0; pc < len(code.Code); pc += 1 + bytecode.Op(code.Code[pc]).ExtraWords() {
		if jitBackward(code.Code, pc) {
			return false
		}
		n++
	}
	return n >= jitOptMinFunc && n <= jitOptMaxFunc
}

// whole reports whether the region is its function's (d.fi).
func (reg *jitRegion) whole() bool { return reg.hi == reg.d.fi }

// header returns the index of the header at pc, -1 when pc is none.
func (d *jitD) header(pc int) int {
	i := sort.Search(len(d.hdrs), func(i int) bool { return int(d.hdrs[i]) >= pc })
	if i < len(d.hdrs) && int(d.hdrs[i]) == pc {
		return i
	}
	return -1
}

// inBody reports whether the instruction at pc is in the loop of header hi.
func (d *jitD) inBody(hi, pc int) bool {
	return pc >= 0 && d.body[hi][pc>>6]&(1<<(pc&63)) != 0
}

// jitRegionHeader is called before the label of the instruction at L.pc is
// bound: at a loop header whose previous instruction (prev, which may fall
// through to it) is outside the loop, the fall-through checks for a region
// first. The loop's own edges into the header do not.
func jitRegionHeader(L *Lower, prev int) {
	d := L.code.d
	hi := d.header(L.pc)
	if hi < 0 || prev < 0 || d.inBody(hi, prev) {
		return
	}
	switch bytecode.Op(L.Code.Code[prev]) {
	case bytecode.Jmp, bytecode.Ret, bytecode.RetUndef, bytecode.Throw:
		return // it does not fall through
	}
	jitEmitRegionCheck(L, hi, L.labels[L.pc], false)
}

// jitRegionHeaderFuel is called after the label of the instruction at L.pc
// is bound: the header of a loop whose backward jump goes to its body (a
// rotated loop's) takes the loop's fuel at its start, with the fuel exit's
// edge going on at itself: there the session can enter the region, which
// starts with the header's instruction. The backward jump's template then
// takes none (L.noBack: its BackEdge calls are no-ops).
func jitRegionHeaderFuel(L *Lower) {
	d := L.code.d
	if hi := d.header(L.pc); hi >= 0 && d.pre[hi] {
		L.BackEdgeTo(L.pc)
	}
	if d.nob[L.pc>>6]&(1<<(L.pc&63)) != 0 {
		L.noBack = true
	}
}

// jitRegionCheckTarget returns the label a jump from L.pc to pc branches
// to when pc is a loop header and L.pc is outside its loop (an entry edge):
// an out-of-line check for a region, which goes on at the header; 0 for
// any other jump.
func jitRegionCheckTarget(L *Lower, pc int) masm.Label {
	d := L.code.d
	hi := d.header(pc)
	if hi < 0 || d.inBody(hi, L.pc) {
		return 0
	}
	if l := L.dchk[pc]; l != 0 {
		return l
	}
	a := L.A
	l, in := a.NewLabel(), L.labels[pc]
	L.dchk[pc] = l
	a.Defer(func() {
		a.Bind(l)
		jitEmitRegionCheck(L, hi, in, true)
	})
	return l
}

// jitEmitRegionCheck emits the check of header hi's slot: a live region is
// entered (its prologue) unless the realm has a memory limit; else the
// code goes on at in (by a jump when jump is set, else by falling
// through).
func jitEmitRegionCheck(L *Lower, hi int, in masm.Label, jump bool) {
	a := L.A
	d := L.code.d
	enter := a.NewLabel()
	// Another realm can clear the slot at any time. Jump to the entry
	// we tested. d.regs keeps even an invalidated region alive.
	a.MovePtr(masm.R0, uintptr(unsafe.Pointer(&d.slot[hi])))
	a.Load(masm.W64, masm.R0, masm.Mem(masm.R0, 0))
	a.BranchCmpImm(masm.Ne, masm.W64, masm.R0, 0, enter)
	if jump {
		a.Jump(in)
	}
	emit := func() {
		a.Bind(enter)
		a.BranchCmpMemImm(masm.Ne, masm.W64, L.Ctx(jitCtxMemLim), 0, in)
		a.JumpReg(masm.R0)
	}
	if jump {
		emit()
	} else {
		a.Defer(emit)
	}
}

// jitRegion is one compiled region. The exit stub reads tab and cnt (the
// first two fields) through regs of its code's jitD.
type jitRegion struct {
	tab   []uintptr // by exit index: the address the exit resumes at; bit 63: zero the fuel
	cnt   []uint32  // by exit index: exits taken (native code counts, racily)
	d     *jitD
	idx   int                // in d.regs
	hdr   int                // the header's pc
	hi    int                // the header's index in d
	fn    *bytecode.Function // the template (MOEJS_JIT_STATS)
	reg   *opt.Region
	block *execmem.Block
	code  uintptr   // the region's code (opt's Code), after the prologue
	entry uintptr   // the prologue
	calls []jitCall // the direct calls, by return offset from code
	body  []bool    // by pc: in the loop's body
	refs  []unsafe.Pointer
	// seen is the sum of cnt's guard exits when the session last looked
	// (jitOptStale).
	seen uint64
	dead atomic.Bool
	// budget is the guard exits the exit stub lets the region take before
	// it clears the header's slot (*slotp) itself and sets cut: a region
	// whose guard fails on most iterations (a polymorphic property read)
	// is re-entered by the baseline's header checks, natively, and would
	// never reach jitOptFuel's stale check. jitOptFuel does the rest of
	// the kill when it finds the slot cleared. A dead region's budget is
	// jitOptNoBudget, so that its frames still running cannot clear the
	// slot of the loop's next region.
	budget int64
	slotp  uintptr
	cut    uint32
}

// The offsets the exit stub reads.
const (
	jitCodeD        = int32(unsafe.Offsetof(jitCode{}.d))
	jitDRegs        = int32(unsafe.Offsetof(jitD{}.regs))
	jitRegionTab    = int32(unsafe.Offsetof(jitRegion{}.tab))
	jitRegionCnt    = int32(unsafe.Offsetof(jitRegion{}.cnt))
	jitRegionBudget = int32(unsafe.Offsetof(jitRegion{}.budget))
	jitRegionSlotP  = int32(unsafe.Offsetof(jitRegion{}.slotp))
	jitRegionCut    = int32(unsafe.Offsetof(jitRegion{}.cut))
	jitOptNoBudget  = 1<<31 - 1
	jitRegionFuel0  = 63 // tab's flag bit: the exit zeroes the fuel
	jitRegionGuard  = 62 // tab's flag bit: the exit is charged to the budget
)

var _ [0]struct{} = [unsafe.Sizeof(atomic.Pointer[jitRegion]{}) - 8]struct{}{}

// jitDStubAddr is the exit stub's address, the context's dstub of every
// session (built lazily in jitFreeze when the D tier is on).
var jitDStubAddr uintptr

// jitBuildDStub emits the exit stub, which every region exit jumps to with
// the exit word in ctx.exitPC (opt Conv.ExitStub):
//
//	rec := ctx.rec; d := rec.code.d; reg := d.regs[rec.pc-1]
//	i := word >> 48; reg.cnt[i]++; t := reg.tab[i]
//	if t has bit 62 { reg.budget--; if reg.budget < 0 { *reg.slotp = 0; reg.cut = 1; reg.budget = max } }
//	if t has bit 63 and ctx.fuel > 0 { ctx.d.fuelCut += ctx.fuel; ctx.fuel = 0 }
//	jump t without bits 62, 63
func jitBuildDStub() uintptr {
	if !jitCfg.on || !jitCfg.opt || !jitOptArch {
		return 0
	}
	a := jitNewMasm()
	a.Load(masm.W64, masm.R1, masm.Mem(masm.Ctx, jitCtxRec))
	a.Load(masm.W32, masm.R2, masm.Mem(masm.R1, jitRecPC))
	a.Load(masm.W64, masm.R3, masm.Mem(masm.R1, jitRecCode))
	a.Load(masm.W64, masm.R3, masm.Mem(masm.R3, jitCodeD))
	a.ShlImm(masm.W64, masm.R2, masm.R2, 3)
	a.Add(masm.W64, masm.R3, masm.R3, masm.R2)
	a.Load(masm.W64, masm.R3, masm.Mem(masm.R3, jitDRegs-8)) // regs[pc-1]
	a.Load(masm.W64, masm.R0, masm.Mem(masm.Ctx, jitCtxExitPC))
	a.ShrImm(masm.W64, masm.R4, masm.R0, opt.ExitIndexShift)
	a.Load(masm.W64, masm.R5, masm.Mem(masm.R3, jitRegionCnt))
	a.ShlImm(masm.W64, masm.R6, masm.R4, 2)
	a.Add(masm.W64, masm.R5, masm.R5, masm.R6)
	a.Load(masm.W32, masm.R7, masm.Mem(masm.R5, 0))
	a.AddImm(masm.W32, masm.R7, masm.R7, 1)
	a.Store(masm.W32, masm.Mem(masm.R5, 0), masm.R7)
	a.Load(masm.W64, masm.R5, masm.Mem(masm.R3, jitRegionTab))
	a.ShlImm(masm.W64, masm.R6, masm.R4, 3)
	a.Add(masm.W64, masm.R5, masm.R5, masm.R6)
	a.Load(masm.W64, masm.R6, masm.Mem(masm.R5, 0))
	charged, kill, jump := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.BranchBit(masm.R6, jitRegionGuard, false, charged)
	a.BranchAddMemImm(masm.W64, masm.Signed, masm.Mem(masm.R3, jitRegionBudget), -1, kill)
	a.Bind(charged)
	a.BranchBit(masm.R6, jitRegionFuel0, false, jump)
	// An inner back edge or an earlier region may have exhausted the
	// budget. Keep that evidence until jitRun observes it.
	a.Load(masm.W64, masm.R7, masm.Mem(masm.Ctx, jitCtxFuel))
	a.BranchCmpImm(masm.Le, masm.W64, masm.R7, 0, jump)
	a.Load(masm.W64, masm.R5, masm.Mem(masm.Ctx, jitCtxDFuelCut))
	a.Add(masm.W64, masm.R5, masm.R5, masm.R7)
	a.Store(masm.W64, masm.Mem(masm.Ctx, jitCtxDFuelCut), masm.R5)
	a.StoreImm(masm.W64, masm.Mem(masm.Ctx, jitCtxFuel), 0)
	a.Bind(jump)
	a.ShlImm(masm.W64, masm.R6, masm.R6, 2)
	a.ShrImm(masm.W64, masm.R6, masm.R6, 2)
	a.JumpReg(masm.R6)
	// The budget ran out: the header's slot is cleared (jitOptFuel does
	// the rest, jitOptKill).
	a.Bind(kill)
	a.Load(masm.W64, masm.R7, masm.Mem(masm.R3, jitRegionSlotP))
	a.StoreImm(masm.W64, masm.Mem(masm.R7, 0), 0)
	a.StoreImm(masm.W32, masm.Mem(masm.R3, jitRegionCut), 1)
	a.StoreImm(masm.W64, masm.Mem(masm.R3, jitRegionBudget), jitOptNoBudget)
	a.Jump(charged)
	b, err := a.Finish()
	if err != nil {
		panic("engine: JIT: the D exit stub: " + err.Error())
	}
	blk, err := execmem.Alloc(b)
	if err != nil {
		return 0 // no region is made without it (jitOptCompile)
	}
	return blk.Addr()
}

// Errors of the D tier's compiles that are the engine's (opt's are its).
var (
	errOptNoLoop  = errors.New("jit: no region at the header")
	errOptHotExit = errors.New("jit: the loop's body leaves the region on a hot path")
	errOptPanic   = errors.New("jit: the region compiler panicked")
	errOptRegions = errors.New("jit: too many regions in one function")
	errOptNoStub  = errors.New("jit: no exit stub")
	errOptDemoted = errors.New("jit: the code was demoted to run (call-dense)")
)

// jitOptFuel is the D tier at a fuel exit of the back edge site of t
// (site.to: the header the edge jumps to), with addr where the baseline
// continues: the header's live region is entered; a hot loop without one
// is profiled and compiled. It returns where native code continues, or
// done with the session's result (a profiling window ran the frame to its
// end).
func (r *Realm) jitOptFuel(frames []Value, ctx *jitCtx, s *jitSess, t *jitTop, site *jitSite, addr uintptr) (_ uintptr, res Value, done bool, err error) {
	d := t.c.d
	h := int(site.to)
	if d == nil || ctx.memLim != 0 || t.c.demoted() {
		// Demoted code's last native activations: no window, no
		// region (jitOptCompile refuses it).
		return addr, Value{}, false, nil
	}
	if d.fi >= 0 {
		// Loop-free code: its only fuel site is the session's entry,
		// whose exit samples the function (jitOptFunc).
		if jitOptFast {
			s.setFuel(ctx, jitOptFuel0())
		}
		jitOptFunc(t.fd, jitFuncOf(t.fd.meta), t.c)
		return addr, Value{}, false, nil
	}
	if h < 0 || h > int(site.pc) {
		return addr, Value{}, false, nil
	}
	if jitOptFast {
		s.setFuel(ctx, jitOptFuel0())
	}
	hi := d.header(h)
	if hi < 0 {
		return addr, Value{}, false, nil
	}
	killed := false
	if e := atomic.LoadUintptr(&d.slot[hi]); e != 0 {
		reg := d.regionAt(hi)
		if reg != nil && reg.stale() {
			killed = jitOptKill(jitFuncOf(t.fd.meta), t.fd.code, reg)
		} else {
			jitDStats.Enters.Add(1)
			return e, Value{}, false, nil
		}
	} else if reg := d.lastRegion(hi); reg != nil && atomic.LoadUint32(&reg.cut) != 0 && !reg.dead.Load() {
		killed = jitOptKill(jitFuncOf(t.fd.meta), t.fd.code, reg) // the exit stub cleared its slot: its budget ran out
	}
	// In the body of a live region of the code (an exit left it, or the
	// region's own fuel ran out at an inner loop's back edge): come back
	// soon, to enter it at its header's back edge.
	for i := range d.nregs() {
		if reg := d.regs[i].Load(); reg != nil && !reg.dead.Load() && !reg.whole() && reg.body[site.pc] && reg.hdr != h {
			s.setFuel(ctx, min(ctx.fuel, jitOptSmallFuel))
			break
		}
	}
	need := uint32(jitOptSamples)
	if jitOptFast {
		need = 1
	}
	// A region killed just now: its window is taken at once, while the
	// loop does what left the region (the templates its Call dispatch
	// missed, the arm an inlined callee never took), not samples later,
	// in what may be another phase of the program that saw only the old.
	if !killed && d.smp[hi].Add(1) < need {
		return addr, Value{}, false, nil
	}
	if !d.mu.TryLock() {
		return addr, Value{}, false, nil // another goroutine compiles one of the code's loops
	}
	if d.try[hi] >= jitOptTries || atomic.LoadUintptr(&d.slot[hi]) != 0 {
		d.mu.Unlock()
		return addr, Value{}, false, nil
	}
	d.try[hi]++
	d.mu.Unlock()
	// The profiling window, from the header.
	f := jitFuncOf(t.fd.meta)
	if f == nil {
		return addr, Value{}, false, nil
	}
	code := t.fd.code
	iters, steps := jitOptWindow, jitOptSteps
	if jitOptFast {
		iters, steps = 4, 2000
	}
	p := newJITProf(code, h, iters, steps)
	jitDStats.Windows.Add(1)
	if jitOptDump {
		fmt.Fprintf(os.Stderr, "moejs-jit: D window %s pc %d\n", code.Name, h)
	}
	addr, res, done, err = r.jitProfOp(frames, ctx, s, t, h, p)
	fb := f.feedbackOf(len(code.Code))
	fb.merge(p, false)
	if done || p.pc < 0 {
		// The frame ended in Go (or went on in a caller): the loop is
		// compiled at its next sample. A loop of a few iterations a
		// call (RayTrace's over its 3 shapes) ends every window so; a
		// region of it gains nothing (its entry and exit cost what its
		// iterations save).
		if jitOptDump {
			fmt.Fprintf(os.Stderr, "moejs-jit: D window %s pc %d ended with its frame after %d steps\n", code.Name, h, p.steps)
		}
		d.mu.Lock()
		d.try[hi]--
		d.mu.Unlock()
		return addr, res, done, err
	}
	reg, cerr := jitOptCompile(t.c, d, code, hi, fb.snapshot())
	if cerr != nil {
		jitStatOpt(cerr)
		return addr, Value{}, false, nil
	}
	if p.pc == h && ctx.memLim == 0 {
		jitDStats.Enters.Add(1)
		return reg.entry, Value{}, false, nil
	}
	return addr, Value{}, false, nil
}

// jitOptCallDone is called when Go made a Call at pc of t's native code
// that the callee's entry refused (ctx.retPC its return address): a
// region's call goes on in the baseline after the Call, mid-loop, so the
// fuel is made small for the session to enter the region again soon. A
// Call of the baseline in the body of a live region was most likely
// refused for the fuel a region exit zeroed (jitRegionFuel0: an exit at
// the Call, or before it in the iteration), and the refusal gave the
// session jitFuel: the fuel goes back to zero, so that the loop's next
// back edge enters the region again, not jitFuel back edges later.
func jitOptCallDone(ctx *jitCtx, s *jitSess, t *jitTop, pc int) {
	if t.c.d.fi >= 0 {
		// Loop-free code, whose region is entered only at the
		// function's start: nothing to come back to.
		return
	}
	if uintptr(ctx.retPC)-t.c.addr >= uintptr(t.c.block.Len()) {
		s.setFuel(ctx, min(ctx.fuel, jitOptSmallFuel))
		return
	}
	d := t.c.d
	for i := range d.nregs() {
		if reg := d.regs[i].Load(); reg != nil && !reg.dead.Load() && reg.body[pc] {
			s.setFuel(ctx, 0)
			return
		}
	}
}

// jitOptExitCall is called before Go makes the Call at pc of t's native
// code that the callee's entry refused, fn the Call's callee. Right after
// an exit of a live region at that Call (ctx.exitPC, read once) the call
// shows what the region's windows missed: for the exit of its dispatch or
// callee guard (opt.ExitCallee), fn's template joins the site's (the
// windows start at back edges: a template the loop calls only at its
// first iteration is never theirs); for an inlined callee's cold arm
// (opt.ExitCold), the template with the arm records its frames again. The
// call records fn's frame, and in it the frames of the templates it calls
// that are asked to (jitProfFrame), so that the next compile has their
// feedback.
func (r *Realm) jitOptExitCall(ctx *jitCtx, t *jitTop, pc int, fn Value) {
	w := ctx.exitPC
	ctx.exitPC = 0
	if int(uint32(w)) != pc || bytecode.Op(t.fd.code.Code[pc]) != bytecode.Call {
		return
	}
	reason := opt.Reason(w >> opt.ExitReasonShift)
	if reason != opt.ExitCallee && reason != opt.ExitCold {
		return
	}
	i := int(w >> opt.ExitIndexShift)
	var x *opt.Exit
	if reg := t.c.d.exitRegion(pc, reason, i); reg != nil {
		x = &reg.reg.Exits[i]
	}
	tf := jitFuncOf(t.fd.meta)
	c, f := jitCalleeOf(fn)
	if x == nil || tf == nil || f == nil {
		return
	}
	fb := tf.feedbackOf(len(t.fd.code.Code))
	if reason == opt.ExitCallee {
		fb.noteCallee(pc, c, f)
	} else {
		fb.rearmCallee(x.Callee)
	}
	jitProfAsk(fn, f)
}

// exitRegion returns the live region whose exit i, at pc, is for reason,
// nil for none.
func (d *jitD) exitRegion(pc int, reason opt.Reason, i int) *jitRegion {
	for k := range d.nregs() {
		reg := d.regs[k].Load()
		if reg != nil && !reg.dead.Load() && reg.body[pc] && i < len(reg.reg.Exits) {
			if e := &reg.reg.Exits[i]; e.PC == pc && e.Reason == reason {
				return reg
			}
		}
	}
	return nil
}

// jitOptExitDemoted is called before Go makes the Call at pc of t's
// native code at a call exit (its callee fn has no native entry), when a
// region may have left at that Call (ctx.exitPC, read once). A callee of
// demoted code (jit_dense.go), whose entry is 0, makes every direct call
// of it leave the region (opt.ExitCallee) whatever the feedback. The exit
// stub charged the exit to the region's guard exits: it is given back, so
// that such calls neither make the region stale nor run out its budget,
// whose kill would blacklist the Call (jitOptKill) and recompile the loop
// for nothing.
func jitOptExitDemoted(ctx *jitCtx, t *jitTop, pc int, fn Value) {
	w := ctx.exitPC
	ctx.exitPC = 0
	if int(uint32(w)) != pc || opt.Reason(w>>opt.ExitReasonShift) != opt.ExitCallee || bytecode.Op(t.fd.code.Code[pc]) != bytecode.Call {
		return
	}
	_, f := jitCalleeOf(fn)
	if f == nil {
		return
	}
	if fc := f.code.Load(); fc == nil || !fc.demoted() {
		return
	}
	i := int(w >> opt.ExitIndexShift)
	if reg := t.c.d.exitRegion(pc, opt.ExitCallee, i); reg != nil {
		jitOptRefund(reg, i)
	}
}

// jitOptRefund gives back exit i of reg, which the exit stub counted and,
// for a guard's exit, charged to the region's budget (jitBuildDStub). The
// stub's own updates are plain: with goroutines sharing the region the
// counts are approximate, as they are without the refund.
func jitOptRefund(reg *jitRegion, i int) {
	for {
		n := atomic.LoadUint32(&reg.cnt[i])
		if n == 0 || atomic.CompareAndSwapUint32(&reg.cnt[i], n, n-1) {
			break
		}
	}
	if reg.tab[i]&(1<<jitRegionGuard) == 0 {
		return
	}
	for {
		// A budget at or past jitOptExitsBad was not charged (a dead or
		// cut region's is jitOptNoBudget).
		b := atomic.LoadInt64(&reg.budget)
		if b >= jitOptExitsBad || atomic.CompareAndSwapInt64(&reg.budget, b, b+1) {
			return
		}
	}
}

// jitOptFunc is the D tier at a sample of fd's template (f its jitFunc, c
// its code) when the code may have a function region (d.fi): a native
// call of it that its entry refused for the fuel (Go makes the call), or
// its session's entry out of fuel. A stale region is killed; a function
// sampled jitOptSamples times has its next frames recorded
// (jitProfFrame, in the sessions of the calls Go makes), and the last
// recording compiles the region (jitOptFuncRecorded).
func jitOptFunc(fd *FunctionData, f *jitFunc, c *jitCode) {
	d := c.d
	fi := d.fi
	if f == nil || fi < 0 {
		return
	}
	killed := false
	if atomic.LoadUintptr(&d.slot[fi]) != 0 {
		reg := d.regionAt(fi)
		if reg == nil || !reg.stale() {
			return
		}
		killed = jitOptKill(f, fd.code, reg)
	} else if reg := d.lastRegion(fi); reg != nil && atomic.LoadUint32(&reg.cut) != 0 && !reg.dead.Load() {
		killed = jitOptKill(f, fd.code, reg) // the exit stub cleared its slot: its budget ran out
	}
	need := uint32(jitOptSamples)
	if jitOptFast {
		need = 1
	}
	if !killed && d.smp[fi].Add(1) < need || f.regWant.Load() {
		return
	}
	d.mu.Lock()
	if d.try[fi] >= jitOptTries || atomic.LoadUintptr(&d.slot[fi]) != 0 {
		d.mu.Unlock()
		return
	}
	d.try[fi]++
	d.mu.Unlock()
	jitDStats.Windows.Add(1)
	if jitOptDump {
		fmt.Fprintf(os.Stderr, "moejs-jit: D frames %s\n", fd.code.Name)
	}
	f.regWant.Store(true)
	f.profRuns.Store(0)
	f.profWant.Store(true)
	if fd.kind == FuncBytecode {
		fd.kind = funcJIT // a session for the next call Go makes (jitProfAsk)
	}
}

// jitOptCallee samples fn, the callee of a native call its entry refused
// (jitOptFunc), when its template's code may have a function region.
func jitOptCallee(fn Value) {
	if !fn.IsObject() || fn.AsObject().class != ClassFunction {
		return
	}
	fd := fn.AsObject().funcData()
	if !fd.isBytecode() || fd.meta == nil {
		return
	}
	f := jitFuncOf(fd.meta)
	if f == nil {
		return
	}
	if c := f.code.Load(); c != nil && c.d != nil && c.d.fi >= 0 {
		jitOptFunc(fd, f, c)
	}
}

// jitOptFuncRecorded is called after jitProfFrame recorded a frame of c's
// template (f its jitFunc): after the last recording a function region
// asked for (jitOptFunc) is compiled.
func jitOptFuncRecorded(f *jitFunc, c *jitCode, code *bytecode.Function) {
	if f.profWant.Load() || !f.regWant.Swap(false) {
		return
	}
	d := c.d
	if d == nil || d.fi < 0 {
		return
	}
	if _, err := jitOptCompile(c, d, code, d.fi, f.feedbackOf(len(code.Code)).snapshot()); err != nil {
		jitStatOpt(err)
	}
}

// nregs returns the number of regions made.
func (d *jitD) nregs() int {
	n := 0
	for n < jitMaxRegions && d.regs[n].Load() != nil {
		n++
	}
	return n
}

// lastRegion returns the region of header hi made last, nil for none.
func (d *jitD) lastRegion(hi int) *jitRegion {
	var last *jitRegion
	for i := range jitMaxRegions {
		x := d.regs[i].Load()
		if x == nil {
			break
		}
		if x.hi == hi {
			last = x
		}
	}
	return last
}

// regionAt returns the live region of header hi.
func (d *jitD) regionAt(hi int) *jitRegion {
	e := atomic.LoadUintptr(&d.slot[hi])
	if e == 0 {
		return nil
	}
	for i := range jitMaxRegions {
		reg := d.regs[i].Load()
		if reg == nil {
			break
		}
		if reg.entry == e {
			return reg
		}
	}
	return nil
}

// stale reports whether the region's guards (not its fuel, pool or end
// exits) left it often since it was made: its feedback no longer holds.
func (reg *jitRegion) stale() bool {
	var n uint64
	for i, x := range reg.reg.Exits {
		switch x.Reason {
		case opt.ExitFuel, opt.ExitPool, opt.ExitEnd, opt.ExitBarrier:
			continue
		}
		n += uint64(atomic.LoadUint32(&reg.cnt[i]))
	}
	return n >= jitOptExitsBad
}

// jitOptKill takes a stale region out of its header's slot and adds its
// exits to the template's feedback (Site.Exits), so that the next compile
// of the loop sees where it left: the loop is profiled and compiled again
// at once (jitOptFuel; at most jitOptTries times; a function region's
// frames are recorded again, jitOptFunc). f is the jitFunc of code, the
// region's template. It reports whether it killed the region (not another
// goroutine).
func jitOptKill(f *jitFunc, code *bytecode.Function, reg *jitRegion) bool {
	d := reg.d
	atomic.CompareAndSwapUintptr(&d.slot[reg.hi], reg.entry, 0) // or the exit stub cleared it
	atomic.StoreInt64(&reg.budget, jitOptNoBudget)
	if reg.dead.Swap(true) {
		return false
	}
	d.smp[reg.hi].Store(0)
	jitDStats.Killed.Add(1)
	if f != nil {
		fb := f.feedbackOf(len(code.Code))
		for i, x := range reg.reg.Exits {
			n := atomic.LoadUint32(&reg.cnt[i])
			if n == 0 {
				continue
			}
			switch x.Reason {
			case opt.ExitFuel, opt.ExitPool, opt.ExitEnd, opt.ExitBarrier:
				// Not the feedback's fault (stale): a loop that ran
				// long takes many fuel exits at its header, which as
				// Site.Exits would blacklist the next compile.
				continue
			case opt.ExitGuardKind, opt.ExitOverflow, opt.ExitBounds:
				// The windows saw only integers where doubles came
				// later (a sum of zeros, an index past a short run):
				// the next compile speculates numbers there instead.
				if fb.widen(x.PC, x.Reason == opt.ExitGuardKind) {
					continue
				}
			case opt.ExitCallee:
				// An inlined Call met a callee of a template its windows
				// had not seen: the next window, before the next compile,
				// adds the others (openCallees).
				if fb.openCallees(x.PC) {
					continue
				}
			case opt.ExitCold:
				// An inlined callee took a path its recorded frames
				// never ran (the other arm of a branch): its next
				// frames are recorded again, so that the next compile
				// inlines it with that path.
				if fb.rearmCallee(x.Callee) {
					continue
				}
			}
			fb.addExits(x.PC, n)
		}
	}
	return true
}

// jitOptCompile compiles the loop of header hi of code (c's template), or
// its whole function when hi is d.fi, from the feedback snap and
// publishes it in the header's slot.
func jitOptCompile(c *jitCode, d *jitD, code *bytecode.Function, hi int, snap *jitFBSnap) (*jitRegion, error) {
	if jitDStubAddr == 0 {
		return nil, errOptNoStub
	}
	whole := hi == d.fi
	h := 0
	o := jitOptOptions()
	if whole {
		o.MaxFunctionOps = jitOptMaxFunc
	} else {
		h = int(d.hdrs[hi])
	}
	o.Dump = jitOptDump2
	var spec *opt.RegionSpec
	for _, rs := range opt.SelectRegions(code, snap, o) {
		if rs.Loop != whole && rs.Entry == h {
			spec = &rs
			break
		}
	}
	if spec == nil {
		return nil, errOptNoLoop
	}
	reg, err := jitOptCompileRegion(code, spec, snap, c, o)
	if err != nil {
		if jitOptDump2 {
			jitOptDumpRefusal(code, spec, snap, err)
		}
		return nil, err
	}
	body := make([]bool, len(code.Code))
	for _, pc := range spec.PCs {
		body[pc] = true
	}
	// An instruction of the body the region does not cover, run on most
	// iterations, would make every iteration leave and enter again (a
	// function region: most calls end in the baseline, after paying for
	// the region's entry and exit). A function region's Rets are its
	// ends.
	var back uint32
	if whole {
		back = snap.Site(0).Count
	}
	for pc := range snap.back {
		if body[pc] {
			back += snap.back[pc]
		}
	}
	for _, x := range reg.Exits {
		if x.Reason != opt.ExitEnd || !body[x.PC] {
			continue
		}
		if op := bytecode.Op(code.Code[x.PC]); whole && (op == bytecode.Ret || op == bytecode.RetUndef) {
			continue
		}
		if snap.Site(x.PC).Count*8 >= back {
			return nil, fmt.Errorf("%w (%v at pc %d)", errOptHotExit, bytecode.Op(code.Code[x.PC]), x.PC)
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if c.demoted() {
		// The dense watch moved the code to run while the window ran
		// (jitDenseNote, under the same lock): its region would bring
		// its sessions back (jitOptKeepSession) with no native callers.
		return nil, errOptDemoted
	}
	if d.nreg >= jitMaxRegions {
		return nil, errOptRegions
	}
	idx := d.nreg
	// The prologue: the region's index+1 in the frame record's pc word
	// (the exit stub's), the frame's environment in the context (opt
	// Conv.Env), then the region, 64 bytes on (its own alignment).
	a := jitNewMasm()
	a.Load(masm.W64, masm.R0, masm.Mem(masm.Ctx, jitCtxRec))
	a.StoreImm(masm.W32, masm.Mem(masm.R0, jitRecPC), int64(idx+1))
	a.Load(masm.W64, masm.R1, masm.Mem(masm.R0, jitRecEnv))
	a.Store(masm.W64, masm.Mem(masm.Ctx, jitCtxDEnv), masm.R1)
	a.Align(64)
	pro, err := a.Finish()
	if err != nil {
		return nil, err
	}
	bytes := append(pro, reg.Code...)
	blk, err := execmem.Alloc(bytes)
	if err != nil {
		return nil, err
	}
	x := &jitRegion{d: d, idx: idx, hdr: h, hi: hi, fn: code, reg: reg, block: blk, entry: blk.Addr(), body: body,
		budget: jitOptExitsBad, slotp: uintptr(unsafe.Pointer(&d.slot[hi])),
		refs: append([]unsafe.Pointer(nil), reg.Refs...)}
	x.code = x.entry + uintptr(len(pro))
	x.tab = make([]uintptr, len(reg.Exits))
	x.cnt = make([]uint32, len(reg.Exits))
	for i, e := range reg.Exits {
		off, ok := c.NativeOffset(e.PC)
		if !ok {
			blk.Free()
			return nil, fmt.Errorf("jit: an exit to pc %d, which has no baseline code", e.PC)
		}
		t := c.addr + uintptr(off)
		// Exits in the body come back at the loop's next back edge; the
		// region's own entry exits at its header go on in the baseline
		// (their guard failed at the entry: the iteration runs there). A
		// function region's frame ends in the baseline.
		if !whole && body[e.PC] && !(e.Entry && e.PC == h) {
			t |= 1 << jitRegionFuel0
		}
		switch e.Reason {
		case opt.ExitFuel, opt.ExitPool, opt.ExitEnd, opt.ExitBarrier:
			// Not the feedback's fault: the fuel, the pool, the
			// region's end, the collector marking.
		default:
			t |= 1 << jitRegionGuard
		}
		x.tab[i] = t
	}
	for _, k := range reg.Calls {
		x.calls = append(x.calls, jitCall{ret: k.Return, pc: uint32(k.PC)})
	}
	sort.Slice(x.calls, func(i, j int) bool { return x.calls[i].ret < x.calls[j].ret })
	if reg.Stats.AllocSites > 0 {
		d.pool.Store(true)
	}
	d.regs[idx].Store(x)
	d.nreg++
	atomic.StoreUintptr(&d.slot[hi], x.entry)
	jitDStats.Compiled.Add(1)
	jitDStats.CodeBytes.Add(int64(len(bytes)))
	jitWritePerfMapRegion(x, len(bytes))
	if jitCfg.stats {
		jitOptRegions.mu.Lock()
		jitOptRegions.all = append(jitOptRegions.all, x)
		jitOptRegions.mu.Unlock()
		if jitOptDump {
			line, _ := code.Position(uint32(h))
			fmt.Fprintf(os.Stderr, "moejs-jit: region %s pc %d (line %d): ops %d guards %d direct calls %d inlined %d (polymorphic calls %d) alloc sites %d merged %d, %d bytes\n",
				code.Name, h, line, reg.Stats.Ops, reg.Stats.Guards, reg.Stats.DirectCalls, reg.Stats.Inlined, reg.Stats.PolyCalls, reg.Stats.AllocSites, reg.Stats.Merged, len(reg.Code))
		}
		if jitOptDump2 {
			fmt.Fprintf(os.Stderr, "%s\n%s\n", bytecode.Disassemble(code), reg.IR)
		}
	}
	return x, nil
}

// jitWritePerfMapRegion names a region's code in the perf map
// (MOEJS_JIT_PERFMAP=1, jit_perfmap.go): "jitd fn@header #index".
func jitWritePerfMapRegion(x *jitRegion, size int) {
	if !jitPerfMap.on {
		return
	}
	jitPerfMap.Lock()
	defer jitPerfMap.Unlock()
	if jitPerfMap.f == nil {
		return // no baseline code was named: the file is not open
	}
	name := x.fn.Name
	if name == "" {
		name = "anon"
	}
	line, _ := x.fn.Position(uint32(x.hdr))
	fmt.Fprintf(jitPerfMap.f, "%x %x jitd %s@%d:L%d #%d\n", x.entry, size, name, x.hdr, line, x.idx)
}

// jitOptCompileRegion is opt.CompileRegion, with a panic of the compiler
// returned as an error (errOptPanic, counted with its message among the
// regions not made): a compiler bug costs the loop its region, never the
// script its result. With MOEJS_JIT_STRICT=1 (the switch of the tests and
// of jitdiff's workers) a panic is not recovered, so that the tests see it
// with its stack.
func jitOptCompileRegion(code *bytecode.Function, spec *opt.RegionSpec, snap *jitFBSnap, c *jitCode, o opt.Options) (reg *opt.Region, err error) {
	if jitOptStrict {
		return opt.CompileRegion(code, *spec, snap, c, o)
	}
	defer func() {
		if p := recover(); p != nil {
			jitDStats.Panics.Add(1)
			reg, err = nil, fmt.Errorf("%w: %v", errOptPanic, p)
		}
	}()
	return opt.CompileRegion(code, *spec, snap, c, o)
}

// jitOptStrict makes a panic of the D tier's compiler fatal
// (MOEJS_JIT_STRICT=1, jitOptCompileRegion).
var jitOptStrict = os.Getenv("MOEJS_JIT_STRICT") == "1"

// jitOptDumpRefusal prints a refused region's function and the feedback
// of its instructions (MOEJS_JIT_DUMP=2).
func jitOptDumpRefusal(code *bytecode.Function, spec *opt.RegionSpec, snap *jitFBSnap, err error) {
	line, _ := code.Position(uint32(spec.Entry))
	var b strings.Builder
	fmt.Fprintf(&b, "moejs-jit: D refused %s pc %d (line %d): %v\n%s", code.Name, spec.Entry, line, err, bytecode.Disassemble(code))
	for _, pc := range spec.PCs {
		st := snap.Site(pc)
		fmt.Fprintf(&b, "  pc %d %v: count %d kinds %v %v %v elem %d exits %d callee %v back %d\n", pc, bytecode.Op(code.Code[pc]),
			st.Count, st.Kinds[0], st.Kinds[1], st.Kinds[2], st.Elem, st.Exits, st.Callee != nil, snap.BackEdges(pc))
	}
	os.Stderr.WriteString(b.String())
}

// regionCallPC returns the pc of the Call whose return address ret is in
// one of c's regions.
func (c *jitCode) regionCallPC(ret uintptr) (int, bool) {
	d := c.d
	if d == nil {
		return 0, false
	}
	for i := range jitMaxRegions {
		x := d.regs[i].Load()
		if x == nil {
			break
		}
		if !x.block.Contains(ret) || ret < x.code {
			continue
		}
		off := uint32(ret - x.code)
		k := sort.Search(len(x.calls), func(k int) bool { return x.calls[k].ret >= off })
		if k < len(x.calls) && x.calls[k].ret == off {
			return int(x.calls[k].pc), true
		}
	}
	return 0, false
}

// jitDStats are the D tier's counters (MOEJS_JIT_STATS).
var jitDStats struct {
	Compiled, CodeBytes, Failed, Windows, Enters, Killed, Panics atomic.Int64
	// LoopsInRun counts the closures of code with loop headers whose
	// calls from Go moved to run (jitEnterFrame: idle small code), and
	// KeptForRegion the calls from Go that kept a session because a
	// region of the code is live (jitOptKeepSession).
	LoopsInRun, KeptForRegion atomic.Int64
}

// jitOptRegions lists every region made, for MOEJS_JIT_STATS.
var jitOptRegions struct {
	mu  sync.Mutex
	all []*jitRegion
}

// jitOptDump prints each region made or refused (MOEJS_JIT_DUMP=1, with
// MOEJS_JIT_STATS=1).
var jitOptDump = jitCfg.stats && os.Getenv("MOEJS_JIT_DUMP") != ""

// jitOptDump2 also prints each region's function and IR
// (MOEJS_JIT_DUMP=2).
var jitOptDump2 = jitOptDump && os.Getenv("MOEJS_JIT_DUMP") == "2"

// jitStatOpt counts why a region was not made.
func jitStatOpt(err error) {
	jitDStats.Failed.Add(1)
	if jitOptDump {
		fmt.Fprintf(os.Stderr, "moejs-jit: D not made: %v\n", err)
	}
	if !jitCfg.stats {
		return
	}
	why := err.Error()
	switch {
	case errors.Is(err, errOptHotExit):
		why = errOptHotExit.Error() + ": " + why[len(errOptHotExit.Error()):]
	}
	v, _ := jitOptWhy.LoadOrStore(why, new(atomic.Int64))
	v.(*atomic.Int64).Add(1)
}

var jitOptWhy sync.Map // string -> *atomic.Int64

// jitPrintOptStats writes the D tier's counters to w.
func jitPrintOptStats(w io.Writer) {
	if !jitCfg.opt {
		return
	}
	fmt.Fprintf(w, "moejs-jit: D regions %d (%d code bytes), not made %d (compiler panics %d), windows %d, entries from Go %d, stale %d, loop code in run %d (calls kept for a live region %d)\n",
		jitDStats.Compiled.Load(), jitDStats.CodeBytes.Load(), jitDStats.Failed.Load(), jitDStats.Panics.Load(), jitDStats.Windows.Load(), jitDStats.Enters.Load(), jitDStats.Killed.Load(), jitDStats.LoopsInRun.Load(), jitDStats.KeptForRegion.Load())
	jitOptWhy.Range(func(k, v any) bool {
		fmt.Fprintf(w, "moejs-jit: D not made: %s %d\n", k, v.(*atomic.Int64).Load())
		return true
	})
	var by [16]uint64
	jitOptRegions.mu.Lock()
	for _, x := range jitOptRegions.all {
		for i, e := range x.reg.Exits {
			if int(e.Reason) < len(by) {
				by[e.Reason] += uint64(atomic.LoadUint32(&x.cnt[i]))
			}
		}
	}
	jitOptRegions.mu.Unlock()
	for k, n := range by {
		if n != 0 {
			fmt.Fprintf(w, "moejs-jit: D exit %v %d\n", opt.Reason(k), n)
		}
	}
	// The regions that left most often other than at their end, with
	// their busiest exits.
	type hot struct {
		x *jitRegion
		n uint64
	}
	var hs []hot
	jitOptRegions.mu.Lock()
	for _, x := range jitOptRegions.all {
		var n uint64
		for i, e := range x.reg.Exits {
			if e.Reason != opt.ExitEnd && e.Reason != opt.ExitFuel {
				n += uint64(atomic.LoadUint32(&x.cnt[i]))
			}
		}
		if n > 0 {
			hs = append(hs, hot{x, n})
		}
	}
	jitOptRegions.mu.Unlock()
	sort.Slice(hs, func(i, j int) bool { return hs[i].n > hs[j].n })
	for _, h := range hs[:min(len(hs), 5)] {
		line, _ := h.x.fn.Position(uint32(h.x.hdr))
		fmt.Fprintf(w, "moejs-jit: D region %s pc %d (line %d, dead %v): %d side exits:", h.x.fn.Name, h.x.hdr, line, h.x.dead.Load(), h.n)
		for i, e := range h.x.reg.Exits {
			if n := atomic.LoadUint32(&h.x.cnt[i]); n*20 >= uint32(h.n) && e.Reason != opt.ExitEnd && e.Reason != opt.ExitFuel {
				fmt.Fprintf(w, " %v@%d %d", e.Reason, e.PC, n)
			}
		}
		fmt.Fprintln(w)
	}
}
