//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"math"
	"slices"
	"sync/atomic"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/masm"
)

// Call-dense code. A builtin's call from native code leaves through the
// native exit (jcNativeStub publishes the frame, jitNatives calls the
// builtin and enters native code again): ~230 instructions, where run's
// call of one costs ~60 and native code saves ~15 an instruction
// elsewhere. A loop whose body is little more than its builtin calls so
// costs more natively than in run. RegExp's runBlock0 .. 11 are such code:
// their loops make a Call every 6 to 8 instructions, ~117,000 an iteration,
// every one a builtin's (exec, replace, test, split...). Most of the loss
// is in the front end: B1 ran 0.7 % more instructions but 4 % more cycles
// than the interpreter there, with twice its icache stalls.
//
// Such code runs in run once its loops are seen to call builtins:
//
//   - jitDenseCalls takes code whose every loop is call-dense: at most
//     jitDenseOps instructions a Call in each loop's body, and no other
//     kind of call there (New, spreads, super calls, apply, eval);
//   - its native code counts its activations at both entries
//     (jcDenseAct) and, at the native stub, the builtin calls that leave
//     (jcDenseStub): every jitDenseTick of them, and the first time a Call
//     in a loop leaves so, the stub takes the call exit instead, where Go
//     (jitDenseNote) marks the Call and decides;
//   - once every Call in its loops left as a builtin's call (one native
//     code makes without leaving, push, pop, Math's, stops the watch for
//     good; a compiled callee's never leaves) and the code made at least
//     jitDensePerAct of them an activation over the last jitDenseTick,
//     it is demoted: Go's calls run it in run (jitCode.inRun) and its
//     native call entry is withdrawn (the entry slot is 0), so that native
//     callers call it through Go, in run too. Activations that run go on
//     natively. The activation bound keeps short loops of builtin calls
//     native when they are called natively: through Go, each call would
//     cost a call exit.
//
// The test mode (threshold 0) watches the code but never demotes it.

// jitDenseOps is the most instructions a loop's body may run a Call for
// its code to be call-dense (jitDenseCalls).
const jitDenseOps = 8

// jitDenseTick is how many builtin calls watched code makes between two
// of Go's looks (jitDenseNote); jitDensePerAct the fewest an activation
// must make on average over them for the code to be demoted.
const (
	jitDenseTick   = 4096
	jitDensePerAct = 64
)

// jitDenseInline lists the words of the builtins the native stub's head
// makes without leaving (jcNatArray), set by init: their initializers
// reach jitDenseNote through the engine's calls, a cycle for a variable's
// initializer.
var jitDenseInline [7]uintptr

func init() {
	jitDenseInline = [...]uintptr{jitNatPushFn, jitNatPopFn, jitNatSqrtFn, jitNatMaxFn, jitNatMinFn, jitNatIsArrayFn, jitNatIndexOfFn}
}

// jitDense is the watch of call-dense code (jitCode.dense).
type jitDense struct {
	// acts and tick are native code's, which increments and decrements
	// them with plain stores (approximate when goroutines share the
	// code); Go reads and resets them atomically.
	acts int64 // activations since Go last reset tick
	tick int64 // builtin calls that leave before Go's next look; < 0: due
	// seen holds a byte per instruction: 0 for a Call in a loop that has
	// not left as a builtin's call yet, 1 for every other instruction.
	// Go sets bytes atomically (the word's Or); the stub reads its Call's.
	seen   []uint32
	unseen atomic.Int32 // the Calls whose byte is still 0
	done   atomic.Bool  // demoted, or never to be (stop)
	// demoted is set when the code is demoted, before inRun (which the
	// idle rule also sets, for code whose native entry stays).
	demoted atomic.Bool
}

// demoted reports whether the dense watch demoted c (jitDenseNote): its
// native entry is withdrawn and Go's calls run it in run.
func (c *jitCode) demoted() bool {
	return c.dense != nil && c.dense.demoted.Load()
}

// jitDenseCalls returns the pcs of the Calls in code's loops when every
// loop of code is call-dense (jitDense), nil otherwise.
func jitDenseCalls(code *bytecode.Function) []int {
	if code.Kind == bytecode.KindClassCtor {
		return nil
	}
	var pcs []int
	loops := 0
	for j := 0; j < len(code.Code); j += 1 + bytecode.Op(code.Code[j]).ExtraWords() {
		if !jitBackward(code.Code, j) {
			continue
		}
		loops++
		ops, calls := 0, 0
		for pc := bytecode.JumpTarget(j, code.Code[j]); pc <= j; pc += 1 + bytecode.Op(code.Code[pc]).ExtraWords() {
			ops++
			switch bytecode.Op(code.Code[pc]) {
			case bytecode.Call:
				calls++
				pcs = append(pcs, pc)
			case bytecode.New, bytecode.CallSpread, bytecode.NewSpread, bytecode.SuperCall,
				bytecode.SuperCallSpread, bytecode.CallEval, bytecode.ApplyArguments:
				return nil
			}
		}
		if calls == 0 || ops > jitDenseOps*calls {
			return nil
		}
	}
	if loops == 0 {
		return nil
	}
	slices.Sort(pcs) // nested loops list their inner loops' Calls twice
	return slices.Compact(pcs)
}

// newJITDense returns the watch of code, whose loops' Calls are at pcs
// (jitDenseCalls).
func newJITDense(code *bytecode.Function, pcs []int) *jitDense {
	d := &jitDense{tick: jitDenseTick, seen: make([]uint32, (len(code.Code)+3)/4)}
	for i := range d.seen {
		d.seen[i] = 0x01010101
	}
	for _, pc := range pcs {
		d.seen[pc/4] &^= 0xff << (8 * (pc % 4)) // the byte at pc: amd64 and arm64 are little-endian
	}
	d.unseen.Store(int32(len(pcs)))
	return d
}

// stop ends the watch without a demotion: the stub's checks never branch
// again.
func (d *jitDense) stop() {
	if d.done.CompareAndSwap(false, true) {
		atomic.StoreInt64(&d.tick, math.MaxInt64)
		for i := range d.seen {
			atomic.StoreUint32(&d.seen[i], 0x01010101)
		}
	}
}

// jcDenseAct counts an activation of watched code (jitDense.acts), at
// each of its entries. Clobbers R0 and R1.
func jcDenseAct(L *Lower) {
	d := L.code.dense
	if d == nil {
		return
	}
	a := L.A
	a.MovePtr(masm.R0, uintptr(unsafe.Pointer(&d.acts)))
	a.Load(masm.W64, masm.R1, masm.Mem(masm.R0, 0))
	a.AddImm(masm.W64, masm.R1, masm.R1, 1)
	a.Store(masm.W64, masm.Mem(masm.R0, 0), masm.R1)
}

// jcDenseStub is watched code's part of the native stub, after its head
// (R3 = the Call's pc, R0 its call exit): it counts the builtin call and
// branches to exit, the call exit, when Go's look is due (jitDense.tick)
// and when the Call's byte in jitDense.seen is 0. Clobbers R2.
func jcDenseStub(L *Lower, exit masm.Label) {
	d := L.code.dense
	if d == nil {
		return
	}
	a := L.A
	a.MovePtr(masm.R2, uintptr(unsafe.Pointer(&d.tick)))
	a.BranchAddMemImm(masm.W64, masm.Signed, masm.Mem(masm.R2, 0), -1, exit)
	a.MovePtr(masm.R2, uintptr(unsafe.Pointer(unsafe.SliceData(d.seen))))
	a.Add(masm.W64, masm.R2, masm.R2, masm.R3)
	a.BranchCmpMemImm(masm.Eq, masm.W8, masm.Mem(masm.R2, 0), 0, exit)
}

// jitDenseNote is Go's look at watched code c (jitDense) at the call exit
// of the builtin call at pc, whose Go function's word is native; fn is the
// frame's function. It marks the Call and, when the stub's count is due,
// demotes the code if every Call in its loops left as a builtin's call and
// the code made at least jitDensePerAct of them an activation.
//
//go:noinline
func (r *Realm) jitDenseNote(c *jitCode, fn *Object, pc uint32, native uintptr) {
	d := c.dense
	if d.done.Load() {
		return
	}
	for _, fn := range jitDenseInline {
		if native == fn {
			// A builtin the stub's head makes natively (it left because
			// the head declined this time): its loop pays natively.
			d.stop()
			return
		}
	}
	w, bit := &d.seen[pc/4], uint32(1)<<(8*(pc%4))
	if atomic.LoadUint32(w)&bit == 0 && atomic.OrUint32(w, bit)&bit == 0 {
		d.unseen.Add(-1)
	}
	if atomic.LoadInt64(&d.tick) >= 0 {
		return
	}
	acts := atomic.SwapInt64(&d.acts, 0)
	atomic.StoreInt64(&d.tick, jitDenseTick)
	if d.unseen.Load() != 0 || acts > jitDenseTick/jitDensePerAct || jitCfg.threshold == 0 {
		return
	}
	if jitCfg.opt && c.d != nil {
		// Code the D tier keeps a session for (a live region of it, its
		// feedback asked for) stays native: run would take its calls
		// from Go out of the region (jitEnterFrame). The install of a
		// region takes the lock and refuses demoted code (jitOptCompile),
		// so the two cannot cross.
		c.d.mu.Lock()
		defer c.d.mu.Unlock()
		if keep, _ := jitOptSession(c, jitFuncOf(fn.funcData().meta)); keep {
			return
		}
	}
	if d.done.CompareAndSwap(false, true) {
		atomic.StoreInt64(&d.tick, math.MaxInt64)
		d.demoted.Store(true)
		c.inRun.Store(true)
		if v := jitSlotOf(fn.funcData().meta); v != nil {
			atomic.StoreUint64(&v.bits, 0)
		}
		jitStats.denseDemoted.Add(1)
	}
}
