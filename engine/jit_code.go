//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/execmem"
	"github.com/MoeForge/moejs/internal/jit/masm"
)

// jitCode is the native code of one function template (one funcMeta),
// shared by every realm and every closure of the template (convention 3:
// nothing realm-specific is in it). It lives as long as its template: a
// cleanup on the meta's tree frees its block (jitAttach).
type jitCode struct {
	block *execmem.Block
	addr  uintptr  // the block's start
	pcs   []uint32 // the baseline pc map: native offset of each instruction start, jitNoPC elsewhere
	sites []jitSite
	// allocs is set when a template takes from the allocation pool
	// (jitPoolOps): the session gives the code a pool.
	allocs bool
	// entry is the native call entry (jit_calls.go), calls the native
	// calls by return address (jitCode.callPC).
	entry uintptr
	calls []jitCall
	// frames is the least frame array the code's sessions take
	// (jitEnterFrame): 0, the smallest that holds its frame (jitFramesC
	// for code with a loop and calls), until a session had no room for a
	// native call in its array; then more than that array.
	frames atomic.Int32
	// inRun is set when Go's calls of the code run it in run rather than
	// in a session, which would cost more than the native code saves
	// (jitEnterFrame): from the start for tiny code (jitTiny), and for
	// code whose sessions repeatedly run idle or take too many full
	// interpreter steps (noteRun). Native callers still call it natively.
	inRun atomic.Bool
	// idle counts consecutive sessions that favor run (noteRun).
	// idleFuel is the least fuel an idle session leaves (jitIdleFuel).
	// short marks small code without a loop (jitShort).
	idle     atomic.Int32
	idleFuel int64
	short    bool
	// d is the D tier's state of the code (jit_opt.go): its loop
	// headers' entry checks and regions; nil without the D tier or a loop.
	d *jitD
	// nregs is the template's NumRegs (jitCallBuiltin's frame top).
	nregs uint32
	// dense is the watch of call-dense code (jit_dense.go), nil for other
	// code; its native code reads and writes it.
	dense *jitDense
	// No reference to the template: funcMetas keys trees by weak
	// pointers to their templates, and the tree's constants reach this
	// code (jitFuncOf), so one would keep every compiled template alive.
}

// jitNoPC marks the pcs that start no instruction in jitCode.pcs.
const jitNoPC = ^uint32(0)

// at returns the native address of instruction pc.
func (c *jitCode) at(pc int) uintptr { return c.addr + uintptr(c.pcs[pc]) }

// NativeOffset implements opt.Baseline: the offset of instruction pc's
// native code from the start of the function's code (convention 8: every
// instruction start has one).
func (c *jitCode) NativeOffset(pc int) (uint32, bool) {
	if pc < 0 || pc >= len(c.pcs) || c.pcs[pc] == jitNoPC {
		return 0, false
	}
	return c.pcs[pc], true
}

// NativeAddr is NativeOffset as an address (opt.BaselineAddrs): a function
// region's Ret jumps to the code of the Ret itself.
func (c *jitCode) NativeAddr(pc int) (uintptr, bool) {
	off, ok := c.NativeOffset(pc)
	return c.addr + uintptr(off), ok
}

// errJITNotCompilable is the error of a function the JIT does not take.
var errJITNotCompilable = errors.New("engine: JIT: function not compilable")

// jitEligible reports whether the JIT compiles code: a plain call target
// or a base class constructor, whose frame the session can hold. The rest
// stays in the interpreter (why names the reason MOEJS_JIT_STATS counts).
func jitEligible(code *bytecode.Function) (why string, ok bool) {
	switch {
	case code.Generator || code.Async:
		return "generator or async", false
	case code.Kind != bytecode.KindNormal && code.Kind != bytecode.KindArrow && code.Kind != bytecode.KindMethod &&
		code.Kind != bytecode.KindClassCtor:
		return "kind " + code.Kind.String(), false
	case code.NewTarget && code.Kind != bytecode.KindClassCtor:
		// A base class constructor's new.target comes with its frame
		// (jcCtorEntry); a function's LoadNewTarget would need it too.
		return "new.target", false
	case code.Extra != nil && len(code.Extra.Evals) > 0:
		return "direct eval", false
	case int(code.NumRegs) > jitMaxRegs:
		return "registers", false
	}
	for pc := 0; pc < len(code.Code); pc += 1 + bytecode.Op(code.Code[pc]).ExtraWords() {
		if int(bytecode.Op(code.Code[pc])) >= bytecode.OpCount {
			return "unknown opcode", false // run's TypeError, at the op
		}
	}
	return "", true
}

// jitTinyWords is the most code words of a tiny function (jitTiny).
const jitTinyWords = 48

// jitTiny reports whether code is tiny: no backward jump, no call, at most
// jitTinyWords words. Entered from Go, run runs it for less than a
// session costs (jitCode.inRun).
func jitTiny(code *bytecode.Function) bool {
	if len(code.Code) > jitTinyWords {
		return false
	}
	for pc := 0; pc < len(code.Code); pc += 1 + bytecode.Op(code.Code[pc]).ExtraWords() {
		switch op := bytecode.Op(code.Code[pc]); {
		case op == bytecode.Call || op == bytecode.New || op == bytecode.CallSpread || op == bytecode.NewSpread || op == bytecode.ApplyArguments:
			return false
		case jitBackward(code.Code, pc):
			return false
		}
	}
	return true
}

// jitShortWords is the most code words of small code (jitIdleFuel),
// short code (jitShort) included.
const jitShortWords = 128

// jitShort reports whether code is short: no backward jump, at most
// jitShortWords words. A session of it runs each instruction once at most,
// which saves less than the session costs, unless it calls natively
// (jitCode.noteRun).
func jitShort(code *bytecode.Function) bool {
	if len(code.Code) > jitShortWords {
		return false
	}
	for pc := 0; pc < len(code.Code); pc += 1 + bytecode.Op(code.Code[pc]).ExtraWords() {
		if jitBackward(code.Code, pc) {
			return false
		}
	}
	return true
}

// jitIdleRuns is how many sessions in a row must favor run (noteRun)
// before Go's calls of the code run it there.
const jitIdleRuns = 32

// jitIdleFuel is the least fuel an idle session of code leaves, which
// then costs more than its native code saves; 0 when no session of code
// counts as idle. A session of short code (jitShort) is idle when it made
// no native call: the entry's tick only. One of other code of at most
// jitShortWords words that calls nothing (jitCallsNothing) is idle when it
// ran its loops' bodies jitIdleIters times at most: a rotated loop's back
// edge ticks whichever way it goes, so the entry and n iterations are
// n + 2 ticks. Code with a loop that calls is never idle: in run its
// calls of functions that run there too stay in run, a whole recursion
// below it (EarleyBoyer's rewrite_nboyer, whose sessions from Go often
// return at once, ran 50 % slower so).
func jitIdleFuel(code *bytecode.Function) int64 {
	switch {
	case len(code.Code) > jitShortWords:
		return 0
	case jitShort(code):
		return jitFuel - 1
	case jitCallsNothing(code):
		return jitFuel - 2 - jitIdleIters(code)
	}
	return 0
}

// A session from Go costs ~210 cycles more than run's call of the code
// (jitSessionCost), and native code saves ~8 cycles an instruction of a
// loop's body an iteration (jitSavedPerOp). Measured from an interpreted
// caller on a Broadwell Xeon: a light body (s += i, 3 instructions) saves
// ~24 cycles an iteration and breaks even at nine, one of property reads
// and stores (9 instructions) ~73 and breaks even at three. In
// instructions a session costs ~400 and breaks even sooner (four and two
// iterations): its instructions run slower than run's.
const (
	jitSessionCost = 210
	jitSavedPerOp  = 8
)

// jitIdleIters is how many iterations of its loops a session of code
// that calls nothing may run and still cost more than run's call of it:
// below jitSessionCost / (jitSavedPerOp * the largest loop body)
// iterations; at least one. The light body above gets eight, the heavier
// one two.
func jitIdleIters(code *bytecode.Function) int64 {
	body := 0
	for j := 0; j < len(code.Code); j += 1 + bytecode.Op(code.Code[j]).ExtraWords() {
		if !jitBackward(code.Code, j) {
			continue
		}
		ops := 0
		for pc := bytecode.JumpTarget(j, code.Code[j]); pc <= j; pc += 1 + bytecode.Op(code.Code[pc]).ExtraWords() {
			ops++
		}
		body = max(body, ops)
	}
	if body == 0 {
		return 1
	}
	n := (jitSessionCost+jitSavedPerOp*body-1)/(jitSavedPerOp*body) - 1
	return int64(max(1, n))
}

// jitCallsNothing reports whether code has no instruction that calls a
// function it names (a call, a construct, an apply).
func jitCallsNothing(code *bytecode.Function) bool {
	for pc := 0; pc < len(code.Code); pc += 1 + bytecode.Op(code.Code[pc]).ExtraWords() {
		switch bytecode.Op(code.Code[pc]) {
		case bytecode.Call, bytecode.New, bytecode.CallSpread, bytecode.NewSpread, bytecode.SuperCall,
			bytecode.SuperCallSpread, bytecode.CallEval, bytecode.ApplyArguments:
			return false
		}
	}
	return true
}

// updateStreak reports the transition to run. The terminal count is
// stable even when sessions in different realms finish concurrently.
func (c *jitCode) updateStreak(advance bool) bool {
	for {
		n := c.idle.Load()
		if n >= jitIdleRuns || c.inRun.Load() {
			return false
		}
		var next int32
		if advance {
			next = n + 1
		} else if n == 0 {
			return false
		}
		if c.idle.CompareAndSwap(n, next) {
			return next == jitIdleRuns && c.inRun.CompareAndSwap(false, true)
		}
	}
}

// noteRun measures the work of a returning session in fuel ticks (entries
// and back edges). With the D tier it starts on the last session's fuel.
// Making a JavaScript call through Go then keeps a short session busy:
// moving its callers to run can take a whole call tree out of native code.
//
// A full interpreter step publishes the frame, runs one instruction and
// copies the registers back. Even a large function can spend most of its
// time doing that, e.g. a loop over short iterables or one copying its
// lexical environment each turn. Count only steps in the first frame against
// ticks across all frames. A step per three ticks is frequent:
// the loop may call a native callee as well as taking its back edge. Light
// exits, helper misses and builtin calls alone don't qualify. A long
// session that exhausted its fuel always gets another chance.
func (c *jitCode) noteRun(s *jitSess, left int64) {
	used := s.fuel0 - left
	idle := c.idleFuel != 0 && !s.refused && !s.calledJS && used <= jitFuel-c.idleFuel
	frequent := s.steps != 0 && !s.calledJS && used <= 3*s.steps
	if c.updateStreak(idle || frequent) {
		if !idle {
			jitStats.stepDemoted.Add(1)
		} else if c.short {
			jitStats.idleShort.Add(1)
		} else {
			jitStats.idleLoop.Add(1)
		}
	}
}

// jitCalleeJS reports whether v, the callee of a call Go makes for a
// session, runs JavaScript: a function of any kind but the builtins'.
func jitCalleeJS(v Value) bool {
	if !v.IsObject() || v.AsObject().class != ClassFunction {
		return false
	}
	k := v.AsObject().funcData().kind
	return k != FuncNative && k != FuncNativeData
}

// jitMaxRegs is the most registers a compiled frame has: the session's
// largest frame array holds the frame (jitFramesL).
const jitMaxRegs = 256

// jitCodes guards the compilation of each template: one compiles it, the
// others wait for its result (jitFunc.state).
var jitCodes sync.Mutex

// jitCodeOf returns the native code of code, the template of m whose JIT
// state is f, compiling it on first use, or nil when it cannot be
// compiled.
func jitCodeOf(f *jitFunc, m *funcMeta, code *bytecode.Function) *jitCode {
	switch f.state.Load() {
	case jitFuncCompiled:
		return f.code.Load()
	case jitFuncFailed:
		return nil
	}
	jitCodes.Lock()
	defer jitCodes.Unlock()
	switch f.state.Load() {
	case jitFuncCompiled:
		return f.code.Load()
	case jitFuncFailed:
		return nil
	}
	c, err := jitCompile(m, code)
	if err != nil {
		f.state.Store(jitFuncFailed)
		jitStats.failed.Add(1)
		jitStatReason(err.Error())
		return nil
	}
	f.code.Store(c)
	f.state.Store(jitFuncCompiled)
	jitPublishEntry(m, c)
	jitNoteCompiled(c.block.Len())
	return c
}

// jitCompile lowers code, the template of m, to native code: each
// instruction's template (jitTemplates) or, where it has none or declines,
// an ExitOp, which runs the instruction in Go.
func jitCompile(m *funcMeta, code *bytecode.Function) (c *jitCode, err error) {
	if why, ok := jitEligible(code); !ok {
		return nil, errors.New(why)
	}
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("lowering panicked: %v", p)
		}
	}()
	var bytes []byte
	var L *Lower
	c = &jitCode{pcs: make([]uint32, len(code.Code)), nregs: uint32(code.NumRegs), d: jitNewD(code)}
	if pcs := jitDenseCalls(code); pcs != nil {
		c.dense = newJITDense(code, pcs)
	}
	for far := false; ; far = true {
		L = jitLower(m, code, c, far)
		if L.err != nil {
			return nil, L.err
		}
		bytes, err = L.A.Finish()
		if err == masm.ErrRange && !far {
			continue
		}
		if err != nil {
			return nil, err
		}
		break
	}
	for pc := range c.pcs {
		c.pcs[pc] = jitNoPC
		if l := L.labels[pc]; l != 0 {
			c.pcs[pc] = uint32(L.A.LabelOffset(l))
		}
	}
	c.sites = L.sites
	c.allocs = L.allocs
	c.inRun.Store(jitTiny(code))
	c.short = jitShort(code)
	c.idleFuel = jitIdleFuel(code)
	if len(L.calls) > 0 {
		// In pc order, which is the order of their return addresses:
		// each call's return is bound inline (jitCode.callPC searches).
		c.calls = make([]jitCall, len(L.calls))
		for i, k := range L.calls {
			c.calls[i] = jitCall{ret: uint32(L.A.LabelOffset(k.ret)), pc: k.pc}
			if i > 0 && c.calls[i].ret <= c.calls[i-1].ret {
				return nil, errors.New("native calls out of order")
			}
		}
	}
	for i := range c.sites {
		if s := &c.sites[i]; s.resume != 0 {
			s.off = uint32(L.A.LabelOffset(s.resume))
		}
	}
	b, err := execmem.Alloc(bytes)
	if err != nil {
		return nil, err
	}
	c.block, c.addr = b, b.Addr()
	c.entry = c.addr + uintptr(L.A.LabelOffset(L.entry))
	runtime.AddCleanup(m.root, func(b *execmem.Block) { b.Free() }, b)
	jitWritePerfMap(c, code, L, bytes)
	return c, nil
}

// jitPoolOps are the instructions whose templates take from the
// allocation pool (jit_ops_alloc.go, jit_pool.go).
var jitPoolOps = [256]bool{bytecode.NewObject: true, bytecode.NewObjectLit: true}

// jitLower runs the templates of every instruction of code, into c's
// code.
func jitLower(m *funcMeta, code *bytecode.Function, c *jitCode, far bool) *Lower {
	var a masm.Assembler = jitNewMasm()
	var marks *jitMarkAsm
	if jitPerfMap.on {
		marks = &jitMarkAsm{Assembler: a, cur: -1}
		a = marks
	}
	a.SetFarBranches(far)
	L := &Lower{A: a, Code: code, meta: m, code: c, labels: make([]masm.Label, len(code.Code)), marks: marks}
	if marks != nil {
		marks.L = L
	}
	for pc := 0; pc < len(code.Code); pc += 1 + bytecode.Op(code.Code[pc]).ExtraWords() {
		L.labels[pc] = a.NewLabel()
	}
	d := c.d
	if d != nil {
		L.dchk = make([]masm.Label, len(code.Code)) // jitRegionCheckTarget
	}
	// body is where both entries go on: the first instruction, or the
	// check for the code's function region (jit_opt.go), which goes on
	// there. A jump to the first instruction (a loop's back edge) does
	// not check.
	body := L.labels[0]
	if d != nil && d.fi >= 0 {
		body = a.NewLabel()
	}
	// The session's entry, at the code's start: fuel (convention 7), as
	// a call loop without a back edge returns to Go as often as a loop
	// does.
	fuel := a.NewLabel()
	site := L.addSite(jitSite{kind: jitExitFuel, resume: body, to: -1})
	a.BranchAddMemImm(masm.W64, masm.Signed, L.Ctx(jitCtxFuel), -1, fuel)
	jcDenseAct(L)
	a.Jump(body)
	a.Defer(func() {
		a.Bind(fuel)
		L.emitExit(site)
	})
	// The native call entry, which falls through to the body.
	L.entry = a.NewLabel()
	a.Bind(L.entry)
	// jcDenseAct clobbers R0 and R1. Dense code has a loop, so no
	// function region: body is labels[0] for it.
	jcDenseAct(L)
	jitEmitEntry(L, body)
	if body != L.labels[0] {
		a.Bind(body)
		jitEmitRegionCheck(L, d.fi, L.labels[0], false)
	}
	prev := -1
	for pc := 0; pc < len(code.Code) && L.err == nil; {
		w := code.Code[pc]
		L.pc, L.w, L.opExit, L.noBack = pc, w, 0, false
		if d != nil {
			// A D tier loop header (jit_opt.go): the region check on the
			// fall-through from outside the loop, the fuel of a rotated
			// loop's back edge before its compare.
			jitRegionHeader(L, prev)
		}
		a.Bind(L.labels[pc])
		if d != nil {
			jitRegionHeaderFuel(L)
		}
		prev = pc
		if t := jitTemplates[bytecode.Op(w)]; t == nil || !t(L) {
			a.Jump(L.ExitOp())
		} else if jitPoolOps[bytecode.Op(w)] {
			L.allocs = true
		}
		pc = L.Next()
	}
	// Falling off the end is impossible (the verifier: the last
	// instruction returns or jumps); a trap marks it.
	L.end = a.NewLabel()
	a.Bind(L.end)
	a.Trap()
	return L
}
