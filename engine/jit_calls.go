//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"errors"
	"reflect"
	"sort"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/masm"
)

// Native JS-to-JS calls.
//
// A Call marked bytecode.CallOverlap whose callee is a closure of a
// compiled template jumps to the callee's native call entry
// (jitCode.entry) with the callee's frame starting at the call's R[A+2],
// as the interpreter's overlap call starts it: the arguments are the
// callee's parameters where they are, and nothing is copied. The protocol
// is internal/jit/opt's CallConv, which D regions follow too:
//
//   - the caller stores its return address in ctx.retPC and the Call's
//     instruction word in ctx.callW, moves masm.Frame to R[A+2] and jumps
//     to the entry; the callee is R[A] = [Frame - 32], its this R[A+1] =
//     [Frame - 16] (unless the word has CallUndefThis);
//   - the entry refuses the call when it cannot run it natively (a memory
//     limit, a pending interrupt or measurement, no room in the session's
//     frame array, MaxCallDepth, another realm's closure, inline caches
//     not bound yet, no fuel): it moves Frame back to the caller's and
//     leaves through a jitExitEntry, before any effect, and the session
//     runs the Call in Go at the caller's pc (found from ctx.retPC);
//   - else it pushes the callee's frame record below the caller's (the
//     records grow down from the array's end, the registers up from its
//     start), counts the call depth, sets the context's per-frame words,
//     fills the parameters the call lacks with undefined, and runs the
//     body; a template with captured bindings first leaves through a
//     jitExitEnv, where Go makes the frame's environment;
//   - Ret returns the result in masm.R0:R1 (CallConv.ResultPtr and
//     ResultBits), pops the record, restores the caller's Frame and IC
//     base, marks the caller dirty, uncounts the depth and jumps to the
//     return address; the caller stores the result into R[A]. The session's
//     first frame returns through jitReturnStub, which stores the result in
//     frames[0].
//
// Native frames are visible to Go lazily: at an exit the session publishes the frames that ran since
// it last did (jitPublish), so native-to-native calls cost nothing for Go.
// A suspended frame's pc is not stored by the call: the session finds it
// from the callee's return address (jitCode.callPC).
//
// A realm with a memory limit makes no native calls (the entry refuses
// them): each of its calls is a session, whose one native frame the
// session syncs before every Go call that may measure (jitPublish's
// regs), so that the measurement sees every register of every frame. A
// limit set while a session runs is seen at the next exit: the session
// then publishes every frame's registers before any Go code runs.

func init() {
	jitRegister(bytecode.Call, jcCall)
	jitRegister(bytecode.New, jcNew)
	jitRegister(bytecode.CtorEntry, jcCtorEntry)
	jitRegister(bytecode.ApplyArguments, jitApplyArguments)
	jitRegister(bytecode.Ret, func(L *Lower) bool { jcRet(L, false); return true })
	jitRegister(bytecode.RetUndef, func(L *Lower) bool { jcRet(L, true); return true })
}

// The entry and Ret scale an IC base by shifting it by 4.
var _ [0]struct{} = [jitICSize - 16]struct{}{}

// jitCall is one native call of a function's code: the offset of its
// return address and the pc of its Call.
type jitCall struct{ ret, pc uint32 }

// callPC returns the pc of the Call whose return address is ret, an
// address in c's code.
func (c *jitCode) callPC(ret uint64) int {
	if uintptr(ret)-c.addr >= uintptr(c.block.Len()) {
		// A D region's direct call (jit_opt.go).
		if pc, ok := c.regionCallPC(uintptr(ret)); ok {
			return pc
		}
		panic("engine: JIT: a native return address that is no call's")
	}
	off := uint32(uintptr(ret) - c.addr)
	i := sort.Search(len(c.calls), func(i int) bool { return c.calls[i].ret >= off })
	if i == len(c.calls) || c.calls[i].ret != off {
		panic("engine: JIT: a native return address that is no call's")
	}
	return int(c.calls[i].pc)
}

// jcCall: Call A B C marked CallOverlap, to a closure of a compiled
// template; any other callee leaves through the ExitOp, where Go makes
// the call (callAt). A call without the mark calls such a closure with its
// frame above the caller's (jcCallAbove).
func jcCall(L *Lower) bool {
	w := L.W()
	if bytecode.DecodeC(w)&bytecode.CallOverlap == 0 {
		jcCallAbove(L)
		return true
	}
	a, A := L.A, L.A8()
	slow := L.ExitOp()
	L.LoadReg(masm.R0, masm.R1, A)
	a.BranchCmpImm(masm.Ne, masm.W64, masm.R1, int64(tagObject), slow)
	a.BranchCmpImm(masm.Eq, masm.W64, masm.R0, 0, slow)
	a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(masm.R0, jitObjClass), int64(ClassFunction), slow)
	// Any other function (a builtin, an interpreted closure, a bound
	// function, a closure whose template is not compiled) is called from
	// Go at a call exit, which continues after the Call (jitCallGo): no
	// step of the instruction.
	inGo, next := a.NewLabel(), a.NewLabel()
	jcCalleeEntry(a, inGo)
	site := L.addSite(jitSite{kind: jitExitCall, pc: uint32(L.pc), resume: next, w: w})
	a.Defer(func() {
		a.Bind(inGo)
		jcNativeCall(L, site, true)
	})
	ret := a.NewLabel()
	a.LoadLabelAddr(masm.R3, ret)
	a.Store(masm.W64, L.Ctx(jitCtxRetPC), masm.R3)
	a.StoreImm(masm.W64, L.Ctx(jitCtxCallW), int64(w))
	a.AddImm(masm.W64, masm.Frame, masm.Frame, int64(16*(A+2)))
	a.JumpReg(masm.R2)
	a.Bind(ret)
	L.StoreReg(A, masm.R0, masm.R1)
	L.calls = append(L.calls, jitCallLabel{ret: ret, pc: uint32(L.pc)})
	a.Bind(next)
	return true
}

// jcNativeCall is a Call's way to its call exit site, out of line (it
// reads the Call's word and pc from the site, not from L, which has moved
// on): a builtin callee (a FuncNative closure) goes through the code's
// native stub (jcNativeStub), which publishes what callAt's call of one
// reads and leaves through the native exit (jitNatives makes the
// call); any other callee, and a builtin the stub declines, leave through
// the call exit (jitCallBuiltin, jitCallGo). fn reports that R0 holds
// R[A], a function object (the overlap Call's guards passed).
func jcNativeCall(L *Lower, site uint32, fn bool) {
	a, w, pc := L.A, L.sites[site].w, L.sites[site].pc
	plain := a.NewLabel()
	if !fn {
		L.LoadReg(masm.R0, masm.R1, int(bytecode.DecodeA(w)))
		a.BranchCmpImm(masm.Ne, masm.W64, masm.R1, int64(tagObject), plain)
		a.BranchCmpImm(masm.Eq, masm.W64, masm.R0, 0, plain)
		a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(masm.R0, jitObjClass), int64(ClassFunction), plain)
	}
	a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(masm.R0, jitFDKind), int64(FuncNative), plain)
	a.MoveImm(masm.R1, int64(w))
	a.MoveImm(masm.R3, int64(pc))
	a.LoadLabelAddr(masm.R0, L.sites[site].resume)
	a.Store(masm.W64, L.Ctx(jitCtxArg+8*jitNatResume), masm.R0)
	a.MoveImm(masm.R0, int64(site)<<8|jitExitCall)
	a.Jump(jcNativeStub(L))
	a.Bind(plain)
	L.emitExit(site)
}

// jcNativeStub returns the label of the code's native publication of a
// builtin's call, emitted once per code, out of line: jitCallBuiltin's
// work before the call, in native code. It is entered with R0 = the call
// exit (site<<8 | jitExitCall), R1 = the Call's word, R3 = its pc and the
// address native code goes on at after the call in ctx.arg[jitNatResume],
// and
// leaves through that exit, having changed nothing, when Go must publish:
// under a memory limit (every publication is then Go's, which copies every
// register: the MemoryLimit invariant), at MaxCallDepth, and when the frame
// table or the stack has no room. Otherwise it writes the frame's table
// entry (function, pc, window base), copies R[A] .. R[A+2+argc) into the
// frame's window (the callee and its receiver, which callSite reads, and
// the arguments, which the builtin may keep), sets the interpreter's frame
// count and stack pointer as jitCallBuiltin does, raises ctx.natTop to the
// frame's top, stores the Call's word into ctx.arg[jitNatWord] and leaves
// through the native exit of the same site (jitNatives reads no site).
// What needs Go, it leaves to jitNatives, which does it before the call
// (jitNatPublish): while the collector marks, the window's copy and the
// entry's function when it changes (pointer stores into the heap, which
// need the barrier; the stub sets ctx.arg[0]), and the callers that ran
// since they were published (jitPublishCallers; the stub sets
// ctx.arg[jitNatCallers]: a native frame that a native caller calls in a
// loop finds its caller dirty at every call, as Ret marks it). The
// collector's flag cannot change while native code runs: the collector
// changes phase with the world stopped, which native code, never
// preempted, does not join before it leaves.
func jcNativeStub(L *Lower) masm.Label {
	a := L.A
	if L.hasNat {
		return L.nat
	}
	L.nat, L.hasNat = a.NewLabel(), true
	lv, nregs := L.leaveLabel(), int64(L.Code.NumRegs)
	a.Defer(func() {
		a.Bind(L.nat)
		jcNatArray(L) // Array.prototype.push and pop, made here (jit_natives_array.go)
		jcDenseStub(L, lv)
		a.BranchCmpMemImm(masm.Ne, masm.W64, L.Ctx(jitCtxMemLim), 0, lv)
		a.Store(masm.W64, L.Ctx(jitCtxArg+8*jitNatWord), masm.R1)
		a.Load(masm.W64, masm.R2, L.Ctx(jitCtxDepthAt))
		a.BranchCmpMemImm(masm.Ge, masm.W32, masm.Mem(masm.R2, 0), MaxCallDepth, lv)
		// R2 = the record, R4 = its offset, R5 = the frame's entry index.
		a.Load(masm.W64, masm.R2, L.Ctx(jitCtxRec))
		a.Load(masm.W64, masm.R4, L.Ctx(jitCtxBase))
		a.Sub(masm.W64, masm.R4, masm.R2, masm.R4)
		a.Load(masm.W64, masm.R5, L.Ctx(jitCtxNatFi))
		a.Sub(masm.W64, masm.R5, masm.R5, masm.R4)
		a.ShrImm(masm.W64, masm.R5, masm.R5, 6)
		a.BranchCmpMem(masm.BelowEq, masm.W64, L.Ctx(jitCtxNatNFr), masm.R5, lv)
		// Callers that ran since they were published are Go's to publish
		// (jitPublishCallers, before the call).
		first := a.NewLabel()
		a.BranchCmpMem(masm.Eq, masm.W64, L.Ctx(jitCtxNatRec0), masm.R4, first)
		a.BranchTestMemImm(masm.Zero, masm.W8, masm.Mem(masm.R2, jitRecSize+jitRecDirty), jitDirtyEntry, first)
		a.StoreImm(masm.W64, L.Ctx(jitCtxArg+8*jitNatCallers), 1)
		a.Bind(first)
		// R6 = the frame's window base in the stack, R7 = its top.
		a.Load(masm.W64, masm.R4, L.Ctx(jitCtxBase))
		a.Sub(masm.W64, masm.R6, masm.Frame, masm.R4)
		a.ShrImm(masm.W64, masm.R6, masm.R6, 4)
		a.Load(masm.W64, masm.R4, L.Ctx(jitCtxNatBase))
		a.Add(masm.W64, masm.R6, masm.R6, masm.R4)
		a.Load(masm.W8, masm.R7, masm.Mem(masm.R2, jitRecKept))
		a.Add(masm.W64, masm.R7, masm.R7, masm.R6)
		a.AddImm(masm.W64, masm.R7, masm.R7, nregs)
		a.BranchCmpMem(masm.Below, masm.W64, L.Ctx(jitCtxNatNStk), masm.R7, lv)
		// The entry: fn (a pointer stored without the barrier, so only
		// while it is off: native code runs without preemption), pc and
		// base.
		a.ShlImm(masm.W64, masm.R8, masm.R5, 4)
		a.Load(masm.W64, masm.R4, L.Ctx(jitCtxNatFr))
		a.Add(masm.W64, masm.R8, masm.R8, masm.R4)
		a.Load(masm.W64, masm.R4, masm.Mem(masm.R2, jitRecFn))
		same := a.NewLabel()
		a.BranchCmpMem(masm.Eq, masm.W64, masm.Mem(masm.R8, jitFrameInfoFn), masm.R4, same)
		a.Load(masm.W64, masm.R2, L.Ctx(jitCtxWBFlag))
		a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(masm.R2, 0), 0, same) // Go's, with the window (below)
		a.Store(masm.W64, masm.Mem(masm.R8, jitFrameInfoFn), masm.R4)
		a.Bind(same)
		a.Store(masm.W32, masm.Mem(masm.R8, jitFrameInfoPC), masm.R3)
		a.Store(masm.W32, masm.Mem(masm.R8, jitFrameInfoBase), masm.R6)
		// R[A] .. R[A+2+argc) into st.stack[base+A ...]: R2 the source,
		// R8 the destination, R4 the count. Go's while the collector
		// marks.
		marking, copied := a.NewLabel(), a.NewLabel()
		a.Load(masm.W64, masm.R2, L.Ctx(jitCtxWBFlag))
		a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(masm.R2, 0), 0, marking)
		a.ShrImm(masm.W32, masm.R2, masm.R1, 8)
		a.AndImm(masm.W32, masm.R2, masm.R2, 0xFF)
		a.ShrImm(masm.W32, masm.R4, masm.R1, 16)
		a.AndImm(masm.W32, masm.R4, masm.R4, 0xFF)
		a.AddImm(masm.W64, masm.R4, masm.R4, 2)
		a.Add(masm.W64, masm.R8, masm.R6, masm.R2)
		a.ShlImm(masm.W64, masm.R8, masm.R8, 4)
		a.Load(masm.W64, masm.R1, L.Ctx(jitCtxNatStk))
		a.Add(masm.W64, masm.R8, masm.R8, masm.R1)
		a.ShlImm(masm.W64, masm.R2, masm.R2, 4)
		a.Add(masm.W64, masm.R2, masm.R2, masm.Frame)
		loop := a.NewLabel()
		a.Bind(loop)
		a.Copy16(masm.Mem(masm.R8, 0), masm.Mem(masm.R2, 0))
		a.AddImm(masm.W64, masm.R8, masm.R8, 16)
		a.AddImm(masm.W64, masm.R2, masm.R2, 16)
		a.BranchSubImm(masm.W64, masm.NonZero, masm.R4, masm.R4, 1, loop)
		a.Bind(copied)
		// st.nframes = fi + 1, st.sp = max(the session's sp0, top).
		a.Load(masm.W64, masm.R2, L.Ctx(jitCtxNatInterp))
		a.AddImm(masm.W64, masm.R5, masm.R5, 1)
		a.Store(masm.W64, masm.Mem(masm.R2, jitInterpNFrames), masm.R5)
		a.Load(masm.W64, masm.R4, L.Ctx(jitCtxNatSp0))
		a.Select(masm.Gt, masm.W64, masm.R4, masm.R7, masm.R4, masm.R7, masm.R4)
		a.Store(masm.W64, masm.Mem(masm.R2, jitInterpSp), masm.R4)
		a.Load(masm.W64, masm.R4, L.Ctx(jitCtxNatTop))
		a.Select(masm.Gt, masm.W64, masm.R4, masm.R7, masm.R4, masm.R7, masm.R4)
		a.Store(masm.W64, L.Ctx(jitCtxNatTop), masm.R4)
		a.AddImm(masm.W32, masm.R0, masm.R0, jitExitNative-jitExitCall)
		a.Jump(lv)
		a.Bind(marking)
		a.StoreImm(masm.W64, L.Ctx(jitCtxArg), 1)
		a.Jump(copied)
	})
	return L.nat
}

// jcCallAbove: Call A B C without the overlap mark. The registers from
// R[A+2+B] up may be live after it, so a native callee's frame cannot
// start at R[A+2]: one of a compiled template starts above the caller's
// frame (jcWindow), where the callee, this and the arguments are copied.
// Any other callee, and a call the window has no room for, leave through
// a call exit, where Go makes the whole instruction (jitCallGo) and native
// code continues after it.
func jcCallAbove(L *Lower) {
	a, w, A := L.A, L.W(), L.A8()
	argc := int(bytecode.DecodeB(w))
	inGo, next := a.NewLabel(), a.NewLabel()
	site := L.addSite(jitSite{kind: jitExitCall, pc: uint32(L.pc), resume: next, w: w})
	a.Defer(func() {
		a.Bind(inGo)
		jcNativeCall(L, site, false)
	})
	if !jcWindowOK(L) {
		a.Jump(inGo)
		a.Bind(next)
		return
	}
	jcGuardCallee(L, A, false, inGo)
	jcWindow(L, masm.NoReg, argc, inGo)
	for i := -2; i < argc; i++ {
		a.Copy16(masm.Mem(masm.R5, int32(16*(i+2))), L.Reg(A+2+i, 0))
	}
	jcCallWindow(L, w, A, masm.NoReg)
	a.Bind(next)
}

// jcGuardCallee branches to inGo unless R[A] is a closure whose template
// is compiled (jcCalleeEntry) (and, for a New, is an ordinary function:
// KindNormal), and leaves it in R0:R1 and its native entry in R2.
// Clobbers R3.
func jcGuardCallee(L *Lower, A int, ctor bool, inGo masm.Label) {
	a := L.A
	L.LoadReg(masm.R0, masm.R1, A)
	a.BranchCmpImm(masm.Ne, masm.W64, masm.R1, int64(tagObject), inGo)
	a.BranchCmpImm(masm.Eq, masm.W64, masm.R0, 0, inGo)
	a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(masm.R0, jitObjClass), int64(ClassFunction), inGo)
	jcCalleeEntry(a, inGo)
	if ctor {
		// A bytecode closure (its entry is not 0): its code is there. A
		// plain function or a base class constructor, whose CtorEntry
		// takes the closure as new.target (jcCtorEntry).
		ok := a.NewLabel()
		a.Load(masm.W64, masm.R3, masm.Mem(masm.R0, jitFDCode))
		a.BranchCmpMemImm(masm.Eq, masm.W8, masm.Mem(masm.R3, jitBCKind), int64(bytecode.KindNormal), ok)
		a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(masm.R3, jitBCKind), int64(bytecode.KindClassCtor), inGo)
		a.Bind(ok)
	}
}

// jcCtorEntry: CtorEntry A, a base class constructor's R[A] = new.target
// and its [[Call]]'s TypeError (classOp). How the frame was entered tells
// which: the session's first frame (ctx.callW still 0) has the new.target
// of Go's [[Construct]] in ctx.newTarget (jitRun takes Realm.newTarget,
// which jitConstruct set; 0 for a [[Call]]); a frame a native call entered
// has the call's word in ctx.callW, which only native calls write: a New's
// frame has its constructor, the frame's closure (a New's new.target is
// its callee), any other call's is a [[Call]]. A [[Call]] leaves through
// the ExitOp, where run's CtorEntry throws (Realm.newTarget is nil). The
// instruction is the first that may run JavaScript (the compiler's
// prologue); only register clearing may come before it, which makes no
// call, or the code is not compiled.
func jcCtorEntry(L *Lower) bool {
	a := L.A
	for pc := 0; pc < L.PC(); pc += 1 + bytecode.Op(L.Code.Code[pc]).ExtraWords() {
		if op := bytecode.Op(L.Code.Code[pc]); op != bytecode.UndefRange && op != bytecode.LoadUndef && op != bytecode.LoadHole {
			L.Fail(errors.New("CtorEntry after " + op.String()))
			return true
		}
	}
	slow := L.ExitOp()
	first, done := a.NewLabel(), a.NewLabel()
	a.Load(masm.W64, masm.R0, L.Ctx(jitCtxCallW))
	a.BranchCmpImm(masm.Eq, masm.W64, masm.R0, 0, first)
	a.AndImm(masm.W32, masm.R0, masm.R0, 0xff)
	a.BranchCmpImm(masm.Ne, masm.W32, masm.R0, int64(bytecode.New), slow)
	L.LoadCallee(masm.R0)
	a.Bind(done)
	a.MoveImm(masm.R1, int64(tagObject))
	L.StoreReg(L.A8(), masm.R0, masm.R1)
	a.Defer(func() {
		a.Bind(first)
		a.Load(masm.W64, masm.R0, L.Ctx(jitCtxNewTgt))
		a.BranchCmpImm(masm.Eq, masm.W64, masm.R0, 0, slow)
		a.Jump(done)
	})
	return true
}

// jcCalleeEntry loads into R2 the native call entry of R0, a function
// object, or branches to inGo when it has none: a closure of a template
// that is not compiled, and every kind but funcJIT and FuncBytecode, whose
// closures have an entry when their template is compiled (Go's calls of a
// FuncBytecode one run it in run: jitClosureKind, jitCode.inRun). Every
// bytecode closure's meta has the JIT's slot (newMetaSlab). The two kinds
// differ in jitKindBit only (the assertions below).
func jcCalleeEntry(a masm.Assembler, inGo masm.Label) {
	a.Load(masm.W8, masm.R2, masm.Mem(masm.R0, jitFDKind))
	a.AndImm(masm.W32, masm.R2, masm.R2, 0xff&^jitKindBit)
	a.BranchCmpImm(masm.Ne, masm.W32, masm.R2, int64(FuncBytecode), inGo)
	jcLoadEntry(a, masm.R2, masm.R0)
	a.BranchCmpImm(masm.Eq, masm.W64, masm.R2, 0, inGo)
}

// jitKindBit is the bit of the kind byte by which funcJIT differs from
// FuncBytecode; no other kind is FuncBytecode without it.
const jitKindBit = 4

var (
	_ = [1]struct{}{}[FuncBytecode&jitKindBit]         // FuncBytecode lacks the bit
	_ = [1]struct{}{}[funcJIT^jitKindBit^FuncBytecode] // funcJIT is FuncBytecode with it
)

const (
	_ = 1 / (uint8(funcNone&^jitKindBit) ^ uint8(FuncBytecode)) // the other kinds are not
	_ = 1 / (uint8(FuncNative&^jitKindBit) ^ uint8(FuncBytecode))
	_ = 1 / (uint8(FuncBound&^jitKindBit) ^ uint8(FuncBytecode))
	_ = 1 / (uint8(FuncNativeData&^jitKindBit) ^ uint8(FuncBytecode))
	_ = 1 / (uint8(FuncProxy&^jitKindBit) ^ uint8(FuncBytecode))
)

// jcWindowOK reports whether the function being lowered can call with a
// callee's frame above its own: the frame's top must fit a call word's A
// (jcWindow checks the arguments it keeps when it runs).
func jcWindowOK(L *Lower) bool { return int(L.Code.NumRegs) <= 0xff }

// jcWindow places the frame of a call above the running frame: past its
// registers and the arguments it keeps (its top), the callee's frame's two
// Values below its registers (the callee and this, where its result goes)
// and then its registers, where argc arguments go (the register argcReg,
// or the constant argc when argcReg is masm.NoReg). It sets R4 to the top
// and R5 to the address of the callee slot (Frame + 16*top), and branches
// to full when the top does not fit a call word's A or the arguments and
// a record would not fit below the running frame's record (the callee's
// entry checks its own registers; ctx.noRoom set). Clobbers R4..R6.
func jcWindow(L *Lower, argcReg masm.Reg, argc int, full masm.Label) {
	a := L.A
	nr := int(L.Code.NumRegs)
	if L.Code.ForwardArguments {
		L.loadRec(masm.R4)
		a.Load(masm.W8, masm.R4, masm.Mem(masm.R4, jitRecKept))
		a.AddImm(masm.W32, masm.R4, masm.R4, int64(nr))
		a.BranchCmpImm(masm.Above, masm.W32, masm.R4, 0xff, full)
	} else {
		a.MoveImm(masm.R4, int64(nr))
	}
	a.ShlImm(masm.W64, masm.R5, masm.R4, 4)
	a.Add(masm.W64, masm.R5, masm.R5, masm.Frame)
	if argcReg == masm.NoReg {
		a.Lea(masm.R6, masm.Mem(masm.R5, int32(16*(2+argc)+jitRecSize)))
	} else {
		a.ShlImm(masm.W64, masm.R6, argcReg, 4)
		a.Add(masm.W64, masm.R6, masm.R6, masm.R5)
		a.AddImm(masm.W64, masm.R6, masm.R6, 16*2+jitRecSize)
	}
	room := a.NewLabel()
	a.BranchCmpMem(masm.Below, masm.W64, L.Ctx(jitCtxRec), masm.R6, room) // the record below the end
	a.Defer(func() {
		a.Bind(room)
		a.StoreImm(masm.W64, L.Ctx(jitCtxNoRoom), 1)
		a.Jump(full)
	})
}

// jcCallWindow makes the native call of the closure in R0 at its entry R2
// whose frame jcWindow placed (R4, R5) and filled: the call word in the
// context is w with A the frame's top (the callee's distance from the
// caller, as an overlap call's 16*(A+2)) and, with argcReg, B that
// register's count, and native code continues with the result in R[A]; a
// New's with it in R0:R1 (jcNew picks the result).
func jcCallWindow(L *Lower, w uint32, A int, argcReg masm.Reg) {
	a := L.A
	a.ShlImm(masm.W64, masm.R4, masm.R4, 8)
	if argcReg != masm.NoReg {
		// The count is the register's (w's B is 0).
		a.ShlImm(masm.W64, argcReg, argcReg, 16)
		a.Or(masm.W64, masm.R4, masm.R4, argcReg)
	}
	a.OrImm(masm.W64, masm.R4, masm.R4, int64(w&^(0xff<<8)))
	a.Store(masm.W64, L.Ctx(jitCtxCallW), masm.R4)
	ret := a.NewLabel()
	a.LoadLabelAddr(masm.R3, ret)
	a.Store(masm.W64, L.Ctx(jitCtxRetPC), masm.R3)
	a.AddImm(masm.W64, masm.Frame, masm.R5, 32)
	a.JumpReg(masm.R2)
	a.Bind(ret)
	L.calls = append(L.calls, jitCallLabel{ret: ret, pc: uint32(L.pc)})
	if bytecode.Op(w) != bytecode.New {
		L.StoreReg(A, masm.R0, masm.R1)
	}
}

// jitApplyArguments: ApplyArguments A B C, f.apply(x, arguments) in a
// ForwardArguments function, natively when R[A] is the realm's
// Function.prototype.apply, R[B] still the count of the arguments the frame
// keeps and f = R[A+1] a closure of a compiled template: apply's call of
// f, with x = R[A+2] and the kept arguments, in a frame above the caller's
// (jcWindow), at the depth applyArguments and callValue count, two (the
// entry counts f's; this template apply's, before the call and after its
// return, and Go when f's frame ends otherwise: jitCallDepth). Everything
// else (an arguments object, another callee, a full window, the depth
// limit's RangeError) is the ExitOp's: applyArguments on the published
// frame.
func jitApplyArguments(L *Lower) bool {
	if !L.Code.ForwardArguments || !jcWindowOK(L) {
		return false
	}
	a := L.A
	A, B := L.A8(), L.B8()
	nr := int(L.Code.NumRegs)
	slow := L.ExitOp()
	// R[A] is apply.
	L.LoadReg(masm.R0, masm.R1, A)
	a.BranchCmpImm(masm.Ne, masm.W64, masm.R1, int64(tagObject), slow)
	L.LoadRealm(masm.R2)
	a.Load(masm.W64, masm.R2, masm.Mem(masm.R2, jitRealmIntr))
	a.Load(masm.W64, masm.R2, masm.Mem(masm.R2, jitIntrExt))
	a.BranchCmpImm(masm.Eq, masm.W64, masm.R2, 0, slow)
	a.BranchCmpMem(masm.Ne, masm.W64, masm.Mem(masm.R2, jitExtApply), masm.R0, slow)
	// R[B] counts the arguments the frame keeps (at most that many).
	a.BranchCmpMemImm(masm.Ne, masm.W64, L.Reg(B, 0), 0, slow)
	a.Load(masm.W64, masm.R3, L.Reg(B, 1))
	a.MoveBitsToDouble(masm.F0, masm.R3)
	a.BranchConvertDoubleToInt32(masm.R3, masm.F0, slow, true)
	L.loadRec(masm.R4)
	a.Load(masm.W8, masm.R4, masm.Mem(masm.R4, jitRecKept))
	a.BranchCmp(masm.Above, masm.W32, masm.R3, masm.R4, slow) // unsigned: a negative count too
	a.Extend(masm.R3, masm.R3, masm.W32, false)
	// f, apply's this.
	jcGuardCallee(L, A+1, false, slow)
	// Apply's depth, then f's at its entry: both below the limit.
	a.Load(masm.W64, masm.R6, L.Ctx(jitCtxDepthAt))
	a.BranchCmpMemImm(masm.Ge, masm.W32, masm.Mem(masm.R6, 0), MaxCallDepth-1, slow)
	jcWindow(L, masm.R3, 0, slow)
	// The frame: f, x, the kept arguments (Frame + 16*(nr+i)).
	a.Copy16(masm.Mem(masm.R5, 0), L.Reg(A+1, 0))
	a.Copy16(masm.Mem(masm.R5, 16), L.Reg(A+2, 0))
	loop, done := a.NewLabel(), a.NewLabel()
	a.Move(masm.W64, masm.R6, masm.R3)
	a.Bind(loop)
	a.BranchCmpImm(masm.Eq, masm.W64, masm.R6, 0, done)
	a.SubImm(masm.W64, masm.R6, masm.R6, 1)
	a.ShlImm(masm.W64, masm.R7, masm.R6, 4)
	a.Add(masm.W64, masm.R8, masm.R7, masm.R5)
	a.Add(masm.W64, masm.R7, masm.R7, masm.Frame)
	a.Copy16(masm.Mem(masm.R8, 32), masm.Mem(masm.R7, int32(16*nr)))
	a.Jump(loop)
	a.Bind(done)
	// Apply's depth.
	a.Load(masm.W64, masm.R6, L.Ctx(jitCtxDepthAt))
	a.Load(masm.W32, masm.R7, masm.Mem(masm.R6, 0))
	a.AddImm(masm.W32, masm.R7, masm.R7, 1)
	a.Store(masm.W32, masm.Mem(masm.R6, 0), masm.R7)
	// The call word: a Call of f with this given and the count.
	jcCallWindow(L, uint32(bytecode.Call), A, masm.R3)
	// Apply's depth back (f's Ret uncounted its own).
	a.Load(masm.W64, masm.R6, L.Ctx(jitCtxDepthAt))
	a.Load(masm.W32, masm.R7, masm.Mem(masm.R6, 0))
	a.SubImm(masm.W32, masm.R7, masm.R7, 1)
	a.Store(masm.W32, masm.Mem(masm.R6, 0), masm.R7)
	return true
}

// jitCallGo makes t's Call or New at pc in Go, as run does (callAt,
// constructAt), on t's registers published into the interpreter's stack
// (the callee reads its arguments there: a builtin may keep the slice,
// which one of the session's array on the goroutine stack would not
// allow, and an interpreted callee's overlap frame starts there; the
// stack walk and a measurement read the caller's frame there too), and
// stores the result into R[A]. Nothing of the instruction ran natively
// before its exit, so Go makes all of it.
func (r *Realm) jitCallGo(frames []Value, s *jitSess, t *jitTop, pc int) error {
	w := t.fd.code.Code[pc]
	A := int(bytecode.DecodeA(w))
	hb := s.base0 + t.f - jitRegBase + A + 2
	var (
		res Value
		err error
	)
	switch bytecode.Op(w) {
	case bytecode.New:
		res, err = r.constructAt(frames[t.f+A], hb, w)
	default:
		this := frames[t.f+A+1]
		if bytecode.DecodeC(w)&bytecode.CallUndefThis != 0 {
			this = Undefined()
		}
		res, err = r.callAt(frames[t.f+A], this, hb, w)
	}
	if err == nil {
		frames[t.f+A] = res
	}
	return err
}

// jitCallBuiltin makes the Call of a call exit whose callee is a builtin
// (FuncNative: the methods of Array, String and RegExp, Math's functions),
// the most frequent call exit, as callAt does for one, with the
// publication the builtin needs (jitPublishCall's: the frame table
// entries, the callee, the receiver and the arguments) and without the
// rest of the session's work at an exit. The session calls it only
// without a memory limit (a full exit then publishes every register). It
// returns false, having done nothing, for any other callee or call, at
// MaxCallDepth (the full exit makes the RangeError) and when the frame
// table or the stack must grow first. Once it returns true the call ran,
// and err is its throw, which the session unwinds from the Call: it is
// never made again (the re-execution rule).
func (r *Realm) jitCallBuiltin(frames []Value, ctx *jitCtx, s *jitSess, c *jitCode, site *jitSite) (bool, error) {
	w := site.w
	if bytecode.Op(w) != bytecode.Call {
		return false, nil
	}
	f, rec := int(ctx.frame/16), int(ctx.rec/16)
	fa, argc := f+int(bytecode.DecodeA(w)), int(bytecode.DecodeB(w))
	callee := frames[fa]
	if !callee.IsObject() {
		return false, nil
	}
	o := callee.AsObject()
	if o == nil || o.class != ClassFunction {
		return false, nil
	}
	fd := o.funcData()
	if fd.kind != FuncNative {
		return false, nil
	}
	if r.callDepth >= MaxCallDepth {
		return false, nil
	}
	native := jitFuncval(fd.nat().native)
	if native == jitFuncval(objectKeys) && argc == 1 && frames[fa+2].IsObject() && (jitNoLight == nil || !jitNoLight[bytecode.Call]) {
		// Only the shape branch: no host materialization, traps, getters
		// or interrupt polls. The caller already excluded memory limits.
		arg := frames[fa+2].AsObject()
		if arg.flags&flagHasLazy == 0 && hasOnlyShapeProps(arg) {
			v, err := objectKeys(r, Undefined(), frames[fa+2:fa+3:fa+3])
			frames[fa] = v
			if jitCfg.stats {
				jitStats.exits[jitExitLight].Add(1)
				jitStats.lightExits[bytecode.Call].Add(1)
				jitStatLight(reflect.ValueOf(objectKeys).Pointer(), site)
			}
			return true, err
		}
	}
	if c.dense != nil {
		r.jitDenseNote(c, (*Object)(frames[rec].ptr), site.pc, native)
	}
	st := &r.interp
	fi := s.fi0 + (s.rec0-rec)/jitRecSlots
	top := s.base0 + f + int(c.nregs) + jitRecKeptOf(frames, rec) - jitRegBase
	hb := s.base0 + fa + 2 - jitRegBase
	if fi >= len(st.frames) || top > len(st.stack) || hb+argc > top {
		return false, nil
	}
	// The frame's entry (its pc moved), and those of its callers that ran
	// since they were published (jitPublishN's walk without the callers'
	// registers but their callee and receiver).
	e, fn := &st.frames[fi], (*Object)(frames[rec].ptr)
	if e.fn != fn {
		e.fn = fn
	}
	e.pc, e.base = site.pc, uint32(s.base0+f-jitRegBase)
	if fi != s.fi0 && frames[rec+jitRecSlots+3].bits>>48&jitDirtyEntry != 0 {
		jitPublishCallers(frames, st, s, fi, rec, f)
	}
	st.nframes = fi + 1
	st.sp = max(s.sp0, top)
	s.hi = max(s.hi, top)
	if jitCfg.stats {
		jitStatCallBuiltin(frames, ctx, site, callee)
	}
	this := frames[fa+1]
	if bytecode.DecodeC(w)&bytecode.CallUndefThis != 0 {
		this = Undefined()
	}
	// The callee, its receiver (callSite reads them) and the arguments,
	// where the builtin may keep them.
	d := st.stack[hb-2 : hb+argc : hb+argc]
	if src := frames[fa : fa+len(d)]; !jitCopyNoWB(&d[0], &src[0], len(d), jitWBAddr) {
		jitCopyWindow(d, src)
	}
	// callAt's call of a native.
	r.callDepth++
	res, err := fd.nat().native(r, this, d[2:])
	if r.interruptFlag.Load() == flagMeasure && err == nil {
		err = r.measureAfterCall(res)
	}
	r.callDepth--
	if err == nil {
		frames[fa] = res
	}
	return true, err
}

// jitCopyWindow copies src into d (as long) while the collector marks
// (jitCopyNoWB's other case): stores with the write barrier.
//
//go:noinline
func jitCopyWindow(d, src []Value) {
	src = src[:len(d)]
	for i := range d {
		d[i] = src[i]
	}
}

// jitPublishCallers is jitCallBuiltin's walk from the caller of the frame
// at fi (registers at f, record at rec) while the callers ran since they
// were published: their entries, with their callee and receiver.
//
//go:noinline
func jitPublishCallers(frames []Value, st *interpState, s *jitSess, fi, rec, f int) {
	for j, cf := fi-1, f; ; j-- {
		ret := frames[rec].bits
		up := cf - int(uint32(frames[rec+2].bits))/16
		rec += jitRecSlots
		if frames[rec+3].bits>>48&jitDirtyEntry == 0 {
			return
		}
		p := (*jitCode)(frames[rec+3].ptr).callPC(ret)
		jitPublishCallee(frames, st, s.base0, rec, up, p)
		frames[rec+3].bits &^= jitDirtyEntry << 48
		e, fn := &st.frames[j], (*Object)(frames[rec].ptr)
		if e.fn != fn {
			e.fn = fn
		}
		e.pc, e.base = uint32(p), uint32(s.base0+up-jitRegBase)
		if j == s.fi0 {
			return
		}
		cf = up
	}
}

// jitStatCallBuiltin counts a builtin's call exit (MOEJS_JIT_STATS).
func jitStatCallBuiltin(frames []Value, ctx *jitCtx, site *jitSite, callee Value) {
	jitStatBuiltin(callee)
	jitStats.exits[jitExitCall].Add(1)
	jitStatCallExit(callee, site.w)
	if jitCfg.sites {
		jitStatSite((*Object)(frames[int(ctx.rec/16)].ptr).funcData(), int(site.pc), jitExitCall)
	}
}

// jitNatives services a native exit (jitExitNative): the Call of a
// builtin, whose call the code's native stub (jcNativeStub) published as
// jitCallBuiltin does in Go (this is the rest of jitCallBuiltin), then
// native code again after it, in a loop of its own while native code
// leaves through native exits, with the session loop's work cut to what a
// builtin's call may change (jitRefresh): a builtin's call is the common
// exit of code that calls them in a row (RegExp's makes some 100,000 an
// iteration), and the session loop's frame costs more than the call's
// own work. It returns jitEnter's result for the session loop (another
// exit, the first frame's return), or jitNativesRebuild with the address
// to go on at when the session loop must rebuild the context first (a
// memory limit set, the pool empty), or the builtin's throw with its
// site, which the session unwinds from the Call: the call is never made
// again. needPool is the session loop's: whether code that takes from the
// pool ran (code that takes from it and finds it empty leaves through its
// own exits, which refill it: a native exit need not tell).
func (r *Realm) jitNatives(frames []Value, ctx *jitCtx, s *jitSess, needPool *bool) (ret uint64, addr uintptr, site *jitSite, err error) {
	defer func() { s.hi = max(s.hi, int(ctx.natTop)) }()
	for {
		w := uint32(ctx.arg[jitNatWord])
		fa, argc := int(ctx.frame/16)+int(bytecode.DecodeA(w)), int(bytecode.DecodeB(w))
		callee := frames[fa]
		if jitCfg.stats {
			jitStatCallNative(frames, ctx, jitNatSite(frames, ctx), callee)
		}
		this := frames[fa+1]
		if bytecode.DecodeC(w)&bytecode.CallUndefThis != 0 {
			this = Undefined()
		}
		hb := s.base0 + fa + 2 - jitRegBase
		if ctx.arg[0]|ctx.arg[jitNatCallers] != 0 {
			r.jitNatPublish(frames, ctx, s, fa, hb+argc)
		}
		r.callDepth++
		native := callee.AsObject().funcData().nat().native
		args := r.interp.stack[hb : hb+argc : hb+argc]
		var res Value
		if argc == 1 && jitFuncval(native) == jitFuncval(arrayProtoMap) {
			res, err = r.jitMapOne(this, args)
		} else {
			res, err = native(r, this, args)
		}
		if r.interruptFlag.Load() == flagMeasure && err == nil {
			err = r.measureAfterCall(res)
		}
		r.callDepth--
		if err != nil {
			return 1, 0, jitNatSite(frames, ctx), err
		}
		frames[fa] = res
		addr = uintptr(ctx.arg[jitNatResume])
		if r.lazy != nil && r.lazy.mem != nil || *needPool && ctx.poolEmpty() {
			return jitNativesRebuild, addr, nil, nil
		}
		r.jitRefresh(ctx)
		ret = jitEnter(addr, &frames[0], ctx)
		if ctx.wbN != 0 {
			jitWBFlush(&frames[0], ctx.wbN) // the barrier log (jit_wb.go)
			ctx.wbN = 0
		}
		if ret == 0 || ctx.exit != jitExitNative || ctx.noRoom != 0 {
			return ret, addr, nil, nil
		}
	}
}

// The argument words of a native exit (jcNativeStub): the address native
// code goes on at, the Call's word and the stub's flag that the callers
// are Go's to publish. (Word 0 is the stub's flag that the window's copy
// and the entry's function are Go's.)
const (
	jitNatResume  = 1
	jitNatWord    = 2
	jitNatCallers = 3
)

// jitNatPublish is the part of a native exit's publication the stub left
// to Go (jcNativeStub), before the call: with ctx.arg[0], the collector
// marked: the frame's entry function and the window R[fa] .. (callee,
// receiver, arguments, up to the stack's index end) are stored with the
// barrier; with ctx.arg[jitNatCallers], the frame's callers ran since they
// were published (jitPublishCallers). (A helper exit's argument words left
// there cost a second copy of the same values, or a walk that finds the
// caller clean.)
//
//go:noinline
func (r *Realm) jitNatPublish(frames []Value, ctx *jitCtx, s *jitSess, fa, end int) {
	st := &r.interp
	f, rec := int(ctx.frame/16), int(ctx.rec/16)
	fi := s.fi0 + (s.rec0-rec)/jitRecSlots
	if ctx.arg[0] != 0 {
		ctx.arg[0] = 0
		if e, fn := &st.frames[fi], (*Object)(frames[rec].ptr); e.fn != fn {
			e.fn = fn
		}
		d := st.stack[s.base0+fa-jitRegBase : end : end]
		if src := frames[fa : fa+len(d)]; !jitCopyNoWB(&d[0], &src[0], len(d), jitWBAddr) {
			jitCopyWindow(d, src)
		}
	}
	if ctx.arg[jitNatCallers] != 0 {
		ctx.arg[jitNatCallers] = 0
		if fi != s.fi0 {
			jitPublishCallers(frames, st, s, fi, rec, f)
		}
	}
}

// jitNatSite returns the site of the native exit native code just left
// through.
func jitNatSite(frames []Value, ctx *jitCtx) *jitSite {
	return &(*jitCode)(frames[ctx.rec/16+3].ptr).sites[ctx.site]
}

// jitNativesRebuild is jitNatives' result when the session loop must
// rebuild the context before native code goes on (jitEnter's are 0 and 1).
const jitNativesRebuild = 2

// jitStatCallNative counts a native exit (MOEJS_JIT_STATS).
func jitStatCallNative(frames []Value, ctx *jitCtx, site *jitSite, callee Value) {
	jitStatBuiltin(callee)
	jitStats.exits[jitExitNative].Add(1)
	jitStatCallExit(callee, site.w)
	if jitCfg.sites {
		jitStatSite((*Object)(frames[int(ctx.rec/16)].ptr).funcData(), int(site.pc), jitExitNative)
	}
}

// jitNewRest finishes t's native New at pc in Go when the constructor's
// entry refused the native call after the ctor exit made the object into
// R[A+1]: the body runs with it as this (interpConstruct's call), so that
// the object is made once (the re-execution rule: a refused call redone
// in Go must not have been applied in part, and the object, its charge
// and the constructor's room probe are such a part). A base class
// constructor gets its new.target, the constructor, as constructNT hands
// it over (Realm.newTarget, which its CtorEntry takes).
func (r *Realm) jitNewRest(frames []Value, s *jitSess, t *jitTop, pc int) error {
	w := t.fd.code.Code[pc]
	A, argc := int(bytecode.DecodeA(w)), int(bytecode.DecodeB(w))
	fn := frames[t.f+A].AsObject()
	fd := fn.funcData()
	obj := frames[t.f+A+1]
	if r.callDepth >= MaxCallDepth {
		return r.RangeError("Maximum call stack size exceeded")
	}
	r.callDepth++
	hb := s.base0 + t.f - jitRegBase + A + 2
	if fd.code.NewTarget {
		r.newTarget = fn
	}
	res, err := r.jitEnterFrame(fn, fd, obj, r.interp.stack[hb:hb+argc:hb+argc])
	r.newTarget = nil
	r.callDepth--
	if err != nil {
		return err
	}
	if !res.IsObject() {
		res = obj
	}
	noteCtorSlots(fd, res)
	frames[t.f+A] = res
	return nil
}

// jcNew: New A B C marked CallOverlap, of a closure of a compiled
// template that is an ordinary function or a base class constructor
// (KindNormal or KindClassCtor: a method, an arrow are not constructors,
// a derived constructor constructs otherwise; an ordinary function that
// reads new.target is not compiled, jitEligible, and a base class
// constructor's CtorEntry finds it, jcCtorEntry): a ctor exit, where Go makes the
// object (constructThis: the prototype, the constructor's room) into
// R[A+1], which New leaves unused, then the native call with it as this,
// as interpConstruct calls the body; an object result is the New's, else
// the object. A constructor whose room is still being probed (the high
// bits of ctorSlots below ctorProbe) or that may record a larger room
// leaves through a ctor-end exit for noteCtorSlots. Every other New leaves
// through the ExitOp before any effect.
func jcNew(L *Lower) bool {
	w := L.W()
	// Without the overlap mark, the constructor's frame starts above the
	// caller's (jcCallAbove's window).
	above := bytecode.DecodeC(w)&bytecode.CallOverlap == 0
	a, A := L.A, L.A8()
	argc := int(bytecode.DecodeB(w))
	inGo := a.NewLabel()
	goSite := L.addSite(jitSite{kind: jitExitCall, pc: uint32(L.pc), resume: a.NewLabel(), w: w})
	if above && !jcWindowOK(L) {
		end := L.sites[goSite].resume
		a.Jump(inGo)
		a.Bind(end)
		a.Defer(func() {
			a.Bind(inGo)
			L.emitExit(goSite)
		})
		return true
	}
	slow := L.ExitOp()
	L.LoadReg(masm.R0, masm.R1, A)
	a.BranchCmpImm(masm.Ne, masm.W64, masm.R1, int64(tagObject), slow)
	a.BranchCmpImm(masm.Eq, masm.W64, masm.R0, 0, slow)
	a.BranchCmpMemImm(masm.Ne, masm.W8, masm.Mem(masm.R0, jitObjClass), int64(ClassFunction), slow)
	// Any other function is constructed in Go at a call exit, which
	// continues after the New (jitCallGo's constructAt).
	jcGuardCallee(L, A, true, inGo)
	if above {
		// Room for the frame before the object is made (the re-execution
		// rule): the window is the same after the ctor exit.
		jcWindow(L, masm.NoReg, argc, inGo)
	}
	// The object: from the allocation pool where constructThis would
	// make it without running JavaScript (jcNewThis), else in Go at the
	// ctor exit. Either is the last guard (a throw from a prototype
	// getter is the New's, with nothing done).
	ctor, inGoThis := a.NewLabel(), a.NewLabel()
	ctorSite := L.addSite(L.lightSite(jitCtorLight, A+1, jitExitCtor, nil, []int{A}, ctor))
	// Save the checked entry across jcNewThis and its possible exit to
	// Go. Another realm can withdraw it (jitDenseNote) in the meantime.
	a.Store(masm.W64, L.Ctx(jitCtxScratch), masm.R2)
	jcNewThis(L, A, inGoThis)
	a.Bind(ctor)
	a.Defer(func() {
		a.Bind(inGoThis)
		L.emitExit(ctorSite)
	})
	L.LoadReg(masm.R0, masm.R1, A)
	a.Load(masm.W64, masm.R2, L.Ctx(jitCtxScratch))
	// The call word: the New's, with this given (no CallUndefThis).
	cw := w &^ (bytecode.CallUndefThis << 24)
	if above {
		jcWindow(L, masm.NoReg, argc, inGo) // as before the ctor exit: never full here
		for i := -2; i < argc; i++ {
			a.Copy16(masm.Mem(masm.R5, int32(16*(i+2))), L.Reg(A+2+i, 0))
		}
		jcCallWindow(L, cw, A, masm.NoReg)
	} else {
		ret := a.NewLabel()
		a.LoadLabelAddr(masm.R3, ret)
		a.Store(masm.W64, L.Ctx(jitCtxRetPC), masm.R3)
		a.StoreImm(masm.W64, L.Ctx(jitCtxCallW), int64(cw))
		a.AddImm(masm.W64, masm.Frame, masm.Frame, int64(16*(A+2)))
		a.JumpReg(masm.R2)
		a.Bind(ret)
		L.calls = append(L.calls, jitCallLabel{ret: ret, pc: uint32(L.pc)})
	}
	// The result: R0:R1 when an object, else this (R[A+1]).
	obj, done := a.NewLabel(), a.NewLabel()
	a.BranchCmpImm(masm.Ne, masm.W64, masm.R1, int64(tagObject), obj)
	a.BranchCmpImm(masm.Ne, masm.W64, masm.R0, 0, done)
	a.Bind(obj)
	L.LoadReg(masm.R0, masm.R1, A+1)
	a.Bind(done)
	// noteCtorSlots: when the result's slots outgrow the room the
	// constructor records (or it still probes), Go records it. R[A] is
	// still the constructor.
	note := a.NewLabel()
	newArray := jcNewArraySite(L, A, argc, L.sites[goSite].resume)
	a.Load(masm.W64, masm.R2, L.Reg(A, 0))
	a.Load(masm.W8, masm.R3, masm.Mem(masm.R2, jitFDCtorSlots))
	a.BranchCmpImm(masm.Below, masm.W32, masm.R3, ctorProbe<<4, note)
	a.AndImm(masm.W32, masm.R3, masm.R3, ctorSlotsMask)
	a.BranchCmpMem(masm.Above, masm.W64, masm.Mem(masm.R0, jitObjSlotsLen), masm.R3, note)
	after := a.NewLabel()
	a.Bind(after)
	L.StoreReg(A, masm.R0, masm.R1)
	end := L.sites[goSite].resume
	a.Bind(end)
	site := L.addSite(L.lightSite(jitCtorEndLight, A, jitExitCtorEnd, nil, []int{A, A + 1}, end))
	a.Defer(func() {
		a.Bind(note)
		L.StoreReg(A+1, masm.R0, masm.R1) // the result, for the exit (R[A+1] is the New's to use)
		L.emitExit(site)
		a.Bind(inGo)
		if newArray != nil {
			newArray()
		}
		L.emitExit(goSite)
	})
	return true
}

// jitIntrArrayCtor is the offset of the realm's Array constructor in its
// Intrinsics (jcNewArray).
const jitIntrArrayCtor = int32(unsafe.Offsetof(Intrinsics{}.ArrayCtor))

// jcNewArraySite: a New of the realm's Array constructor with no argument
// or one, which a light exit makes (jitNewArrayLight) rather than the call
// exit (constructAt's call of arrayConstruct). DeltaBlue's
// OrderedCollection makes ~790 `new Array()` an iteration. It makes the
// light site now (a site takes the instruction being lowered: L.w, L.pc)
// and returns the code to emit at the New's call exit, out of line, which
// goes on to the call exit for any other callee; nil for a New of more
// arguments. The light exit's full exit is that call exit, and it resumes
// where the call exit does, after the New.
func jcNewArraySite(L *Lower, A, argc int, end masm.Label) func() {
	if argc > 1 {
		return nil
	}
	a := L.A
	regs := []int{A}
	if argc == 1 {
		regs = []int{A, A + 2}
	}
	light := L.lightExitAt(L.lightSite(jitNewArrayLight, A, jitExitCall, nil, regs, end), nil)
	return func() {
		other := a.NewLabel()
		a.BranchCmpMemImm(masm.Ne, masm.W64, L.Reg(A, 1), int64(tagObject), other)
		L.LoadRealm(masm.R2)
		a.Load(masm.W64, masm.R2, masm.Mem(masm.R2, jitRealmIntr))
		a.Load(masm.W64, masm.R2, masm.Mem(masm.R2, jitIntrArrayCtor))
		a.BranchCmpMem(masm.Eq, masm.W64, L.Reg(A, 0), masm.R2, light)
		a.Bind(other)
	}
}

// jitNewArrayLight makes `new Array()` and `new Array(n)` (b, n an exact
// array length up to denseGrowLimit: dense holes) as arrayConstruct does,
// a New's new.target being its callee (a is the constructor, which the
// template found to be the realm's Array). It declines at MaxCallDepth
// (constructAt's RangeError, before anything is made), for any other
// argument and for a site with one register (argc 0: b is a, its own
// constructor, never a Number).
func jitNewArrayLight(r *Realm, s *jitSite, a, b Value, _ uint64, _ uint32) (Value, bool) {
	if r.callDepth >= MaxCallDepth {
		return Value{}, false
	}
	if bytecode.DecodeB(s.w) == 0 {
		return ObjectValue(r.NewArrayLen(0)), true
	}
	if !b.IsNumber() {
		return Value{}, false
	}
	n := b.AsNumber()
	if u := ToUint32Float(n); float64(u) == n && u <= denseGrowLimit {
		return ObjectValue(r.NewArrayLen(u)), true
	}
	return Value{}, false
}

// Offsets jcNewThis reads.
const (
	jcRealmIntrinsics = int32(unsafe.Offsetof(Realm{}.Intrinsics))
	jcIntrObjectProto = int32(unsafe.Offsetof(Intrinsics{}.ObjectPrototype))
	jcObjExt          = int32(unsafe.Offsetof(Object{}.ext))
	jcExtRoot         = int32(unsafe.Offsetof(objectExt{}.root))
)

var _ [0]struct{} = [unsafe.Sizeof(FunctionData{}.ctorSlots) - 1]struct{}{}

// jcNewThis makes the object of a native New of R[A] (a closure whose
// guards passed) into R[A+1] as constructThis does, from the allocation
// pool, in its common case: the constructor's own prototype property as
// the closure was made (the realm's function shape plus a lazy, writable
// prototype slot) holding an object already marked as a prototype and not
// shared, whose root shape constructThis finds without making one
// (rootShapeFor: Object.prototype's is the realm's plain root, any other's
// lives in its ext), and a room past the probe of one to four slots
// (NewObjectCap's object2 or object4: room (n+1)&^1, from the pool's
// object2s or object4s). Everything else branches to slow before any effect: a memory
// limit (the pool's rule: Go charges), the collector marking with the
// barrier log full (the shape is a pointer store), MaxCallDepth (the ctor exit throws the RangeError
// before it makes the object), a prototype that is no object (Go runs
// GetPrototypeFromConstructor), one not yet marked or shared, a root not
// made yet, a constructor still probing its room or with none recorded
// (newObject's slotless object), an empty pool. Taking the object commits.
func jcNewThis(L *Lower, A int, slow masm.Label) {
	a := L.A
	L.allocs = true
	joPoolGuards(L, r1, slow)
	a.Load(w64, r1, L.Ctx(jitCtxDepthAt))
	a.BranchCmpMemImm(masm.Ge, w32, joMem(r1, 0), MaxCallDepth, slow)
	// r0 = F, r2 = its shape, r3 = the realm, r5 = the prototype.
	a.Load(w64, r0, L.Reg(A, 0))
	a.Load(w64, r2, joMem(r0, joObjShape))
	L.LoadRealm(r3)
	a.Load(w64, r4, joMem(r3, joRealmFuncShape))
	a.BranchCmpMem(masm.Ne, w64, joMem(r2, joShapeParent), r4, slow)
	a.MovePtr(r4, uintptr(unsafe.Pointer(AtomPrototype))) // a static atom: the same in every realm
	a.BranchCmpMem(masm.Ne, w64, joMem(r2, joShapeKey), r4, slow)
	a.BranchCmpMemImm(masm.Ne, w64, joMem(r2, joShapeKey+8), int64(tagString), slow)
	a.BranchCmpMemImm(masm.Ne, w8, joMem(r2, joShapeAttrs), int64(attrWritable|attrLazy), slow)
	a.Load(w32, r4, joMem(r2, joShapeSlot))
	a.ShlImm(w64, r4, r4, 4)
	a.Load(w64, r5, joMem(r0, joObjSlots))
	a.LoadPair(r5, r6, masm.MemIdx(r5, r4, 1, 0))
	a.BranchCmpImm(masm.Ne, w64, r6, int64(tagObject), slow)
	a.BranchCmpImm(masm.Eq, w64, r5, 0, slow)
	// markPrototype has nothing to do: marked, not shared (a shared
	// prototype's root is sharedRootFor's).
	a.Load(w8, r6, joMem(r5, joObjFlags))
	a.AndImm(w32, r6, r6, int64(flagIsPrototype|flagShared))
	a.BranchCmpImm(masm.Ne, w32, r6, int64(flagIsPrototype), slow)
	// r6 = the root shape.
	plain, root := a.NewLabel(), a.NewLabel()
	a.Load(w64, r6, joMem(r3, jcRealmIntrinsics))
	a.BranchCmpMem(masm.Eq, w64, joMem(r6, jcIntrObjectProto), r5, plain)
	a.BranchTestMemImm(masm.Zero, w8, joMem(r5, joObjBits), int64(bitHasExt), slow)
	a.Load(w64, r6, joMem(r5, jcObjExt))
	a.Load(w64, r6, joMem(r6, jcExtRoot))
	a.BranchCmpImm(masm.Eq, w64, r6, 0, slow)
	a.Bind(root)
	// r4 = the room: n = ctorSlots & mask in 1..4, probed.
	a.Load(w8, r4, joMem(r0, jitFDCtorSlots))
	a.BranchCmpImm(masm.Below, w32, r4, ctorProbe<<4, slow)
	a.AndImm(w32, r4, r4, ctorSlotsMask)
	a.SubImm(w32, r7, r4, 1)
	a.BranchCmpImm(masm.Above, w32, r7, joPoolSlots-1, slow)
	a.AddImm(w32, r4, r4, 1)
	a.AndImm(w32, r4, r4, ^int64(1))
	// The next object of the pool's part for the room in r4 into r8
	// (joPoolTake): r2 = Ctx, or Ctx plus the object2s' offset
	// (joPoolPart) for room 2.
	a.Move(w64, r2, masm.Ctx)
	four := a.NewLabel()
	a.BranchCmpImm(masm.Ne, w32, r4, 2, four)
	a.AddImm(w64, r2, r2, int64(joPoolPart(2)))
	a.Bind(four)
	a.Load(w64, r7, joMem(r2, jitCtxPoolIdx))
	a.BranchCmpMem(masm.BelowEq, w64, joMem(r2, jitCtxPoolLen), r7, slow)
	a.Load(w64, r8, joMem(r2, jitCtxPool))
	a.Load(w64, r8, masm.MemIdx(r8, r7, 8, 0))
	a.BranchCmpMem(masm.Below, w64, joMem(r8, joObjSlotsCap), r4, slow)
	joPoolBarrier(L, r5, r1, masm.NoReg, r6, nil, slow) // the shape store, while marking
	a.AddImm(w64, r7, r7, 1)
	a.Store(w64, joMem(r2, jitCtxPoolIdx), r7)
	a.Store(w64, joMem(r8, joObjSlotsCap), r4) // no pointer: no barrier
	a.Store(w64, joMem(r8, joObjShape), r6)    // logged while marking (joPoolBarrier)
	a.MoveImm(r1, int64(tagObject))
	L.StoreReg(A+1, r8, r1)
	a.Defer(func() {
		a.Bind(plain)
		a.Load(w64, r6, joMem(r3, joRealmPlainRoot))
		a.Jump(root)
	})
}

// jitCtorLight is the ctor exit's work as a light helper: the
// constructor's object (constructThis) into R[A+1]. The constructors a
// native New calls (funcJIT closures of KindNormal templates) have an own
// prototype property that is data and not configurable, so constructThis
// reads it without running JavaScript. The depth limit's RangeError and an
// error decline: the ctor exit throws them.
func jitCtorLight(r *Realm, _ *jitSite, a, _ Value, _ uint64, _ uint32) (Value, bool) {
	if r.callDepth >= MaxCallDepth {
		return Value{}, false
	}
	o, err := r.constructThis(a.AsObject())
	if err != nil {
		return Value{}, false
	}
	return ObjectValue(o), true
}

// jitCtorEndLight is the ctor-end exit's work as a light helper: the
// constructor in.A records the room of its result in.B
// (noteCtorSlots), which becomes R[A].
func jitCtorEndLight(_ *Realm, _ *jitSite, a, b Value, _ uint64, _ uint32) (Value, bool) {
	noteCtorSlots(a.AsObject().funcData(), b)
	return b, true
}

// jitCallLabel is a jitCall while its code is being lowered.
type jitCallLabel struct {
	ret masm.Label
	pc  uint32
}

// jcLoadEntry loads into dst the native call entry of the closure fn, a
// funcJIT function object (0 while its template is not compiled), along
// jitEntryPath (jcCalleeEntry's in-line case).
func jcLoadEntry(a masm.Assembler, dst, fn masm.Reg) {
	a.Load(masm.W64, dst, masm.Mem(fn, jitEntryPath[0]))
	a.Load(masm.W64, dst, masm.Mem(dst, jitEntryPath[1]))
	a.Load(masm.W64, dst, masm.Mem(dst, jitEntryPath[2]))
}

// jcRet: Ret and RetUndef. The result goes back in R0:R1 (CallConv); the
// record is popped and the caller's state restored (jit_calls.go).
func jcRet(L *Lower, undef bool) {
	a := L.A
	if undef {
		a.MoveImm(masm.R0, 0)
		a.MoveImm(masm.R1, int64(bitsUndefined))
	} else {
		L.LoadReg(masm.R0, masm.R1, L.A8())
	}
	a.Load(masm.W64, masm.R2, L.Ctx(jitCtxRec))
	a.Load(masm.W64, masm.R3, masm.Mem(masm.R2, jitRecRet))
	a.Load(masm.W32, masm.R4, masm.Mem(masm.R2, jitRecDist))
	a.Sub(masm.W64, masm.Frame, masm.Frame, masm.R4)
	a.AddImm(masm.W64, masm.R2, masm.R2, jitRecSize)
	a.Store(masm.W64, L.Ctx(jitCtxRec), masm.R2)
	a.Load(masm.W32, masm.R4, masm.Mem(masm.R2, jitRecICBase))
	a.Store(masm.W64, L.Ctx(jitCtxICBase), masm.R4)
	a.Load(masm.W64, masm.R5, L.Ctx(jitCtxIC))
	a.Add(masm.W64, masm.R5, masm.R5, masm.R4)
	a.Store(masm.W64, L.Ctx(jitCtxICFrame), masm.R5)
	if jitCfg.opt {
		// The caller's environment, which a D region of the caller reads
		// through the context (opt Conv.Env; a region of the callee may
		// have set it).
		a.Load(masm.W64, masm.R5, masm.Mem(masm.R2, jitRecEnv))
		a.Store(masm.W64, L.Ctx(jitCtxDEnv), masm.R5)
	}
	a.StoreImm(masm.W8, masm.Mem(masm.R2, jitRecDirty), jitDirty)
	a.Load(masm.W64, masm.R4, L.Ctx(jitCtxDepthAt))
	a.Load(masm.W32, masm.R5, masm.Mem(masm.R4, 0))
	a.SubImm(masm.W32, masm.R5, masm.R5, 1)
	a.Store(masm.W32, masm.Mem(masm.R4, 0), masm.R5)
	a.JumpReg(masm.R3)
}

// jcCallDist sets dst to the distance in bytes from the caller's frame to
// the callee's, 16*(A+2), from the call word in the context. Clobbers dst
// only.
func jcCallDist(L *Lower, dst masm.Reg) {
	a := L.A
	a.Load(masm.W64, dst, L.Ctx(jitCtxCallW))
	a.ShrImm(masm.W32, dst, dst, 8)
	a.AndImm(masm.W32, dst, dst, 0xff)
	a.AddImm(masm.W32, dst, dst, 2)
	a.ShlImm(masm.W32, dst, dst, 4)
}

// jitEmitEntry emits the native call entry of the function being lowered
// (jitCode.entry), which falls through to body, its first instruction.
func jitEmitEntry(L *Lower, body masm.Label) {
	a, code := L.A, L.Code
	nr, np := int(code.NumRegs), int(code.NumParams)
	refuse, noRoom := a.NewLabel(), a.NewLabel()
	// The guards: nothing they do is visible (the fuel's decrement, last,
	// is repaired by the session's refill at the refusal; ctx.noRoom only
	// sizes the next sessions' arrays).
	a.BranchCmpMemImm(masm.Ne, masm.W64, L.Ctx(jitCtxMemLim), 0, refuse)
	a.Load(masm.W64, masm.R0, L.Ctx(jitCtxIntr))
	a.BranchCmpMemImm(masm.Ne, masm.W32, masm.Mem(masm.R0, 0), 0, refuse)
	a.Lea(masm.R0, masm.Mem(masm.Frame, int32(16*nr+jitRecSize)))
	if code.ForwardArguments {
		// Its frame keeps its arguments above its registers.
		jcLoadArgc(L, masm.R5)
		a.ShlImm(masm.W32, masm.R5, masm.R5, 4)
		a.Add(masm.W64, masm.R0, masm.R0, masm.R5)
	}
	a.Load(masm.W64, masm.R1, L.Ctx(jitCtxRec))
	a.BranchCmp(masm.Above, masm.W64, masm.R0, masm.R1, noRoom)
	a.Load(masm.W64, masm.R2, L.Ctx(jitCtxDepthAt))
	a.BranchCmpMemImm(masm.Ge, masm.W32, masm.Mem(masm.R2, 0), MaxCallDepth, refuse)
	a.Load(masm.W64, masm.R3, masm.Mem(masm.Frame, -32)) // the callee, the call's R[A]
	a.Load(masm.W64, masm.R4, L.Ctx(jitCtxRealm))
	a.BranchCmpMem(masm.Ne, masm.W64, masm.Mem(masm.R3, jitFDRealm), masm.R4, refuse)
	a.Load(masm.W32, masm.R4, masm.Mem(masm.R3, jitFDICBase))
	a.BranchCmpImm(masm.Eq, masm.W32, masm.R4, int64(icUnbound), refuse)
	a.BranchAddMemImm(masm.W64, masm.Signed, L.Ctx(jitCtxFuel), -1, refuse)

	// The call depth.
	a.Load(masm.W32, masm.R5, masm.Mem(masm.R2, 0))
	a.AddImm(masm.W32, masm.R5, masm.R5, 1)
	a.Store(masm.W32, masm.Mem(masm.R2, 0), masm.R5)
	// The record (stack memory: no barrier).
	a.SubImm(masm.W64, masm.R1, masm.R1, jitRecSize)
	a.Store(masm.W64, L.Ctx(jitCtxRec), masm.R1)
	a.Store(masm.W64, masm.Mem(masm.R1, jitRecFn), masm.R3)
	a.Load(masm.W64, masm.R5, L.Ctx(jitCtxRetPC))
	a.Store(masm.W64, masm.Mem(masm.R1, jitRecRet), masm.R5)
	if code.Kind == bytecode.KindArrow {
		a.Copy16(masm.Mem(masm.R1, jitRecThis), masm.Mem(masm.R3, jitFDThis))
	} else {
		undef, done := a.NewLabel(), a.NewLabel()
		a.Load(masm.W64, masm.R5, L.Ctx(jitCtxCallW))
		a.BranchBit(masm.R5, 24, true, undef) // CallUndefThis in C
		a.Copy16(masm.Mem(masm.R1, jitRecThis), masm.Mem(masm.Frame, -16))
		a.Bind(done)
		a.Defer(func() {
			a.Bind(undef)
			a.StoreImm(masm.W64, masm.Mem(masm.R1, jitRecThis), 0)
			a.StoreImm(masm.W64, masm.Mem(masm.R1, jitRecThis+8), int64(bitsUndefined))
			a.Jump(done)
		})
	}
	a.Load(masm.W64, masm.R5, masm.Mem(masm.R3, jitFDEnv))
	a.Store(masm.W64, masm.Mem(masm.R1, jitRecEnv), masm.R5)
	jcCallDist(L, masm.R5)
	a.Store(masm.W32, masm.Mem(masm.R1, jitRecDist), masm.R5)
	a.ShlImm(masm.W32, masm.R4, masm.R4, 4) // icBase * sizeof(ICEntry)
	a.Store(masm.W32, masm.Mem(masm.R1, jitRecICBase), masm.R4)
	a.Store(masm.W64, L.Ctx(jitCtxICBase), masm.R4)
	a.Load(masm.W64, masm.R5, L.Ctx(jitCtxIC))
	a.Add(masm.W64, masm.R5, masm.R5, masm.R4)
	a.Store(masm.W64, L.Ctx(jitCtxICFrame), masm.R5)
	a.MovePtr(masm.R5, uintptr(unsafe.Pointer(L.code)))
	a.Store(masm.W64, masm.Mem(masm.R1, jitRecCode), masm.R5)
	a.MoveImm(masm.R5, jitDirty<<48) // pc 0, environment depth 0, dirty
	a.Store(masm.W64, masm.Mem(masm.R1, jitRecPC), masm.R5)

	// The parameters the call lacks are undefined (enterAt).
	if np > 0 {
		short, params := a.NewLabel(), a.NewLabel()
		jcLoadArgc(L, masm.R5)
		a.BranchCmpImm(masm.Below, masm.W32, masm.R5, int64(np), short)
		a.Bind(params)
		a.Defer(func() {
			a.Bind(short)
			for i := range np {
				next := a.NewLabel()
				a.BranchCmpImm(masm.Above, masm.W32, masm.R5, int64(i), next)
				L.StoreScalarImm(i, bitsUndefined)
				a.Bind(next)
			}
			a.Jump(params)
		})
	}
	switch {
	case code.ForwardArguments && !code.HasRest && len(code.CaptureLayout) == 0:
		jcKeepArguments(L)
	case len(code.CaptureLayout) > 0 || code.HasRest || code.HasArguments:
		// The rest array, the arguments object and the captured bindings'
		// environment are Go's to make (enterFrameExtra), from the
		// arguments, which the callee's window holds: R[0 .. argc-1] past
		// the parameters it may have filled with undefined. The call word
		// stays in the context until then (no instruction ran). A light
		// exit (jitEnvRun) without a memory limit.
		L.emitExit(L.addSite(jitSite{kind: jitExitLight, full: jitExitEnv, lightW: jitEnvLight, out: -1, resume: body}))
	}
	a.Defer(func() {
		a.Bind(noRoom)
		a.StoreImm(masm.W64, L.Ctx(jitCtxNoRoom), 1)
		a.Bind(refuse)
		jcCallDist(L, masm.R0)
		a.Sub(masm.W64, masm.Frame, masm.Frame, masm.R0)
		a.StoreImm(masm.W32, L.Ctx(jitCtxExit), jitExitEntry)
		jitLeave(a)
	})
}

// jcLoadArgc sets dst to the argument count of the call word in the
// context.
func jcLoadArgc(L *Lower, dst masm.Reg) {
	a := L.A
	a.Load(masm.W64, dst, L.Ctx(jitCtxCallW))
	a.ShrImm(masm.W32, dst, dst, 16)
	a.AndImm(masm.W32, dst, dst, 0xff)
}

// jcKeepArguments is enterFrameExtra's work for a ForwardArguments
// function without a rest parameter or captured bindings, natively: the
// argc arguments, R[0 ..] of the callee's window, are copied right above
// its registers, the record's kept byte counts them and the arguments
// register (the one past the parameters) holds the count, as
// keepArguments leaves them in the interpreter's stack. The copy runs
// from the last argument down: past the registers the arguments and the
// copy overlap. The entry's room guard counted them.
func jcKeepArguments(L *Lower) {
	a, code := L.A, L.Code
	nr := int(code.NumRegs)
	jcLoadArgc(L, masm.R5)
	loop, done := a.NewLabel(), a.NewLabel()
	a.Move(masm.W64, masm.R6, masm.R5)
	a.Bind(loop)
	a.BranchCmpImm(masm.Eq, masm.W64, masm.R6, 0, done)
	a.SubImm(masm.W64, masm.R6, masm.R6, 1)
	a.ShlImm(masm.W64, masm.R7, masm.R6, 4)
	a.Add(masm.W64, masm.R7, masm.R7, masm.Frame)
	a.Copy16(masm.Mem(masm.R7, int32(16*nr)), masm.Mem(masm.R7, 0))
	a.Jump(loop)
	a.Bind(done)
	a.Load(masm.W64, masm.R1, L.Ctx(jitCtxRec))
	a.Store(masm.W8, masm.Mem(masm.R1, jitRecKept), masm.R5)
	a.ConvertInt64ToDouble(masm.F0, masm.R5) // IntValue(argc): argc >= 0, +0 for none
	i := int(code.NumParams)
	a.StoreImm(masm.W64, L.Reg(i, 0), 0)
	a.StoreDouble(L.Reg(i, 1), masm.F0)
}

// jitTop is the innermost native frame of a session at an exit.
type jitTop struct {
	k   int // native frames below it in the session (0: the session's first)
	f   int // index in the frame array of its register 0
	rec int // index in the frame array of its record
	fn  *Object
	fd  *FunctionData
	c   *jitCode
}

// jitTopAt returns the frame whose record is at index rec of frames and
// whose registers start at index f.
func jitTopAt(frames []Value, rec, f, rec0 int) jitTop {
	fn := (*Object)(frames[rec].ptr)
	return jitTop{k: (rec0 - rec) / jitRecSlots, f: f, rec: rec, fn: fn, fd: fn.funcData(), c: (*jitCode)(frames[rec+3].ptr)}
}

// caller returns the frame t was called from (t.k > 0).
func (t *jitTop) caller(frames []Value, rec0 int) jitTop {
	dist := int(uint32(frames[t.rec+2].bits)) / 16
	return jitTopAt(frames, t.rec+jitRecSlots, t.f-dist, rec0)
}

// The frame record's last word: pc (unused: jitCode.callPC), the
// environment depth (16 bits at 32) and the dirty byte (at 48).
func jitRecDepthOf(frames []Value, rec int) int { return int(frames[rec+3].bits >> 32 & 0xFFFF) }

func jitRecSetDepth(frames []Value, rec, depth int) {
	frames[rec+3].bits = frames[rec+3].bits&(0xFF<<56) | uint64(depth&0xFFFF)<<32 | jitDirty<<48 // the frame runs: dirty
}

// jitRecKeptOf returns the count of the arguments the frame keeps above
// its registers (ForwardArguments; the record's kept byte).
func jitRecKeptOf(frames []Value, rec int) int { return int(frames[rec+3].bits >> 56) }

// jitMaxKept is the most arguments a native frame keeps (the record's
// kept byte).
const jitMaxKept = 255

// size returns how many Values of the array t's frame takes from t.f: its
// registers and the arguments it keeps.
func (t *jitTop) size(frames []Value) int {
	return int(t.fd.code.NumRegs) + jitRecKeptOf(frames, t.rec)
}

// The record's dirty byte: native code sets both bits when a frame runs
// (its entry, a callee's return to it). A publication that writes the
// frame's frame table entry clears jitDirtyEntry; one that also copies the
// registers it keeps across its call clears jitDirtyRegs. Both sets are
// suffixes of the session's frames (from the innermost outwards), which
// is where a publication's walk stops.
const (
	jitDirtyEntry = 1
	jitDirtyRegs  = 2
	jitDirty      = jitDirtyEntry | jitDirtyRegs
)

func jitRecDirtyOf(frames []Value, rec int) uint64 { return frames[rec+3].bits >> 48 & 0xFF }

// jitSess is what a session's Go code knows of its place in the
// interpreter's state: its first frame's frame table entry, its register
// window's start in the stack, and the stack pointer it set.
type jitSess struct {
	fi0, base0, sp0 int
	rec0            int // index in the frame array of the first frame's record
	hi              int // the interpreter's stack up to which the publications reached (jitEnd)
	// The session's work, for jitCode.noteRun. fuel0 is the fuel the
	// session started on plus net budget changes before exhaustion. Once the
	// fuel ran out the session no longer counts towards moving to run.
	refused   bool // an entry refused before its fuel check
	calledJS  bool // a JavaScript call through jitExitCall with D on
	exhausted bool // fuel went negative at a back edge or entry
	fuel0     int64
	steps     int64 // full interpreter steps in the first frame (jitStepOp)
}

// jitEnd clears, once the session ends, the part of the interpreter's
// stack its publications reached: the native frames' windows there hold
// what the publications copied (the registers of the last exit of each
// frame, a slim publication's few) and what earlier frames left (no
// native entry initializes its window there, as the interpreter's does),
// dead values the collector would see until a later frame overwrote them.
// Run's frames leave theirs to the next frame that takes their windows;
// a session clears its own.
func (r *Realm) jitEnd(s *jitSess) {
	if s.hi > s.base0 {
		clear(r.interp.stack[s.base0:s.hi])
	}
}

// publish makes the native frames from t outwards that ran since they
// were last published visible to Go's readers of the frame table (stack
// traces, the instructions' slow paths, the memory measurement): their
// frame table entries, and with regs the registers Go reads there: t's
// own (an ExitOp runs its instruction on them; a measurement reads them)
// and those its callers keep across their calls (below the callee's
// frame: the rest are the callee's, or dead after the call,
// bytecode.CallOverlap), which only the memory measurement reads. Every
// publication copies each caller's R[A] and R[A+1] at its call, the two
// registers below its callee's frame, which a stack trace reads
// (callSite: the callee, the receiver). pc is t's instruction. The
// innermost frame stays dirty: it runs on.
//
// MemoryLimit: native frames must be measured. Every Go call that may
// measure, in a realm with a limit, comes after a publication with regs
// (ctx.memLim): the measurement then sees every register of every native
// frame. Without a limit no register but those an instruction's Go code
// reads is copied (jitPublishOp, jitPublishCall), and the callers' stay
// marked (jitDirtyRegs) for the first publication with regs once a limit
// is set. (A limit a host function sets while native frames run counts
// their registers from the session's next exit on, as for any Go call an
// exit makes.)
func (r *Realm) jitPublish(frames []Value, s *jitSess, t *jitTop, pc int, regs bool) {
	n := 0
	if regs {
		n = t.size(frames)
	}
	r.jitPublishN(frames, s, t, pc, 0, n, regs)
}

// jitPublishOp is the publication of an ExitOp, whose instruction runs on
// t's registers in the interpreter's stack: all of t's and the arguments
// it keeps (ApplyArguments, ArgsGet read them there), and the callers'
// under a memory limit.
func (r *Realm) jitPublishOp(frames []Value, ctx *jitCtx, s *jitSess, t *jitTop, pc int) {
	r.jitPublishN(frames, s, t, pc, 0, t.size(frames), ctx.memLim != 0)
}

// jitPublishCall is the publication of a Call or New at pc that Go makes
// (callAt, constructAt, jitNewRest) or that makes the constructor's object
// in Go (the ctor exit): the registers Go reads, the callee and receiver
// (R[A], R[A+1]: a stack trace's callSite) and the arguments (R[A+2] on,
// where the callee's frame starts in the interpreter's stack). Under a
// memory limit, every register.
func (r *Realm) jitPublishCall(frames []Value, ctx *jitCtx, s *jitSess, t *jitTop, pc int) {
	if ctx.memLim != 0 {
		r.jitPublish(frames, s, t, pc, true)
		return
	}
	w := t.fd.code.Code[pc]
	lo := int(bytecode.DecodeA(w))
	r.jitPublishN(frames, s, t, pc, lo, lo+2+int(bytecode.DecodeB(w)), false)
}

// jitPublishN is jitPublish with t's registers lo to hi and, when callers
// is set, the callers' registers. The stack pointer goes past t's frame,
// the arguments it keeps included, where Go's frames start.
func (r *Realm) jitPublishN(frames []Value, s *jitSess, t *jitTop, pc int, lo, hi int, callers bool) {
	st := &r.interp
	fi := s.fi0 + t.k
	for fi >= len(st.frames) {
		r.growFrames()
	}
	top := s.base0 + t.f + max(t.size(frames), hi) - jitRegBase
	if top > len(st.stack) {
		r.growStack(top)
	}
	// The walk: past the frames whose entry (or, with callers, whose
	// registers) Go has seen since they last ran.
	stop := uint64(jitDirtyEntry)
	if callers {
		stop = jitDirty
	}
	low := t.f
	j, rec, f, p := t.k, t.rec, t.f, pc
	for {
		// The function word only when it changes: it is a pointer,
		// stored with the write barrier.
		fr, fn := &st.frames[s.fi0+j], (*Object)(frames[rec].ptr)
		if fr.fn != fn {
			fr.fn = fn
		}
		fr.pc, fr.base = uint32(p), uint32(s.base0+f-jitRegBase)
		if j == 0 {
			break
		}
		ret := frames[rec].bits
		cf := f - int(uint32(frames[rec+2].bits))/16
		rec += jitRecSlots
		d := jitRecDirtyOf(frames, rec)
		if d&stop == 0 {
			break // published while suspended at its call: entry (and registers) current
		}
		p = (*jitCode)(frames[rec+3].ptr).callPC(ret)
		if callers {
			if d&jitDirtyRegs != 0 {
				low = cf
			}
			frames[rec+3].bits &^= 0xFF << 48
		} else {
			jitPublishCallee(frames, st, s.base0, rec, cf, p)
			frames[rec+3].bits &^= jitDirtyEntry << 48
		}
		f = cf
		j--
	}
	// The registers Go reads, a copy into the heap stack with the write
	// barrier that skips the Values already there: the callers' below
	// their callees' windows (from the outermost dirty one up to t), and
	// t's lo to hi.
	if low < t.f {
		jitCopyRegs(st.stack[s.base0+low-jitRegBase:s.base0+t.f-jitRegBase], frames[low:t.f])
	}
	if lo < hi {
		jitCopyRegs(st.stack[s.base0+t.f+lo-jitRegBase:s.base0+t.f+hi-jitRegBase], frames[t.f+lo:t.f+hi])
	}
	st.nframes = fi + 1
	st.sp = max(s.sp0, top)
	s.hi = max(s.hi, top)
}

// jitPublishCallee copies the caller's R[A] and R[A+1] at its native call
// at pc into the interpreter's stack, and R[A+2] at an ApplyArguments:
// callSite reads them for a stack trace (the callee and its receiver; for
// ApplyArguments apply, its target and the target's this). The frame's
// record is at rec, its registers at cf. An overlap callee's frame starts
// at R[A+2], any other one's above the caller's frame.
func jitPublishCallee(frames []Value, st *interpState, base0, rec, cf, pc int) {
	w := (*Object)(frames[rec].ptr).funcData().code.Code[pc]
	a, n := cf+int(bytecode.DecodeA(w)), 2
	if bytecode.Op(w) == bytecode.ApplyArguments {
		n = 3
	}
	jitCopyRegs(st.stack[base0+a-jitRegBase:base0+a+n-jitRegBase], frames[a:a+n])
}

// jitCopyRegs copies native registers into the interpreter's stack,
// skipping the Values already there (a store with the write barrier).
func jitCopyRegs(dst, src []Value) {
	dst = dst[:len(src)]
	for i := range src {
		if dst[i] != src[i] {
			dst[i] = src[i]
		}
	}
}

// jitPop pops t's frame in Go, as its native return would (an uncaught
// throw, a return made in Go): the caller becomes the innermost frame, at
// its call. It returns the caller and the pc of its call.
func (r *Realm) jitPop(frames []Value, ctx *jitCtx, s *jitSess, t *jitTop) (jitTop, int) {
	ret := frames[t.rec].bits
	u := t.caller(frames, s.rec0)
	cpc := u.c.callPC(ret)
	r.callDepth -= jitCallDepth(&u, cpc)
	frames[u.rec+3].bits |= jitDirty << 48 // it runs on
	jitSetTop(ctx, &u)
	return u, cpc
}

// jitCallDepth is the call depth that u's native call at pc counts: one,
// the callee's entry's, and for ApplyArguments one more, apply's own
// (applyArguments counts it before callValue counts the target's), which
// jitApplyArguments counts before its call and uncounts after it.
func jitCallDepth(u *jitTop, pc int) int32 {
	if bytecode.Op(u.fd.code.Code[pc]) == bytecode.ApplyArguments {
		return 2
	}
	return 1
}

// jitSetTop makes t the frame native code continues in.
func jitSetTop(ctx *jitCtx, t *jitTop) {
	ctx.frame = uintptr(16 * t.f)
	ctx.rec = uintptr(16 * t.rec)
	ctx.icBase = uint64(t.fd.icBase) * uint64(jitICSize)
}

// jitThrow unwinds err, an error of t's instruction at pc, through the
// session's native frames as run's unwinding does through interpreter
// frames: to a handler of t, or of a caller at its call, where native code
// continues (addr), or out of the session (err). An interrupt is caught
// by none.
func (r *Realm) jitThrow(frames []Value, ctx *jitCtx, s *jitSess, t jitTop, pc int, err error) (addr uintptr, _ error) {
	var thrown Value
	switch e := err.(type) {
	case *InterruptedError:
		// The native calls' counts of the frames it leaves.
		for u := t; u.k > 0; {
			ret := frames[u.rec].bits
			u = u.caller(frames, s.rec0)
			r.callDepth -= jitCallDepth(&u, u.c.callPC(ret))
		}
		return 0, err
	case *Exception:
		thrown = e.Value
	default:
		thrown = r.hostErrorValue(err)
	}
	for {
		if h := findHandler(t.fd.code.Handlers, uint32(pc)); h != nil {
			env, depth := (*Env)(frames[t.rec+2].ptr), jitRecDepthOf(frames, t.rec)
			for depth > int(h.StackDepth) {
				env = env.parent
				depth--
			}
			frames[t.rec+2].ptr = unsafe.Pointer(env)
			jitRecSetDepth(frames, t.rec, depth)
			if h.Kind == bytecode.HandlerCatch {
				frames[t.f+int(h.Reg)] = thrown
			} else {
				frames[t.f+int(h.Reg)] = IntValue(1)
				frames[t.f+1+int(h.Reg)] = thrown
			}
			jitSetTop(ctx, &t)
			return t.c.at(int(h.Handler)), nil
		}
		err = uncaught(err, thrown)
		if t.k == 0 {
			return 0, err
		}
		t, pc = r.jitPop(frames, ctx, s, &t)
	}
}
