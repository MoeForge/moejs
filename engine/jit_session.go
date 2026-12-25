//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"reflect"
	"slices"
	"sync"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
)

// The session: one activation of a compiled function, its frame in an
// array on the goroutine stack, run by native code until it returns, with
// every exit serviced here in Go.
//
// A session is entered where the interpreter would enter a frame
// (enterFrame): it takes a frame table entry and a register window in the
// interpreter's stack, as enterFrame does, so that everything in Go that
// reads the frame table (stack traces, the memory measurement, the
// instructions' slow paths) sees the native frame as an interpreter frame
// whose registers are in the session's array. They are copied into the
// window only when Go code must read them there: around an ExitOp, which
// runs the instruction with the interpreter's own code (jitStepRun), and,
// in a realm with a memory limit, before an exit whose Go code may
// measure (jitSync).

// jitFuel is the fuel a session starts with and takes back at each fuel
// exit: entries and back edges between two returns to Go, which bound how
// long an interrupt or a stop-the-world waits (convention 7).
const jitFuel = 1 << 16

// Until exhaustion, ticks used = fuel0 - ctx.fuel - ctx.d.fuelCut.
// setFuel adjusts fuel0 for Go budget changes. The D exit stub instead
// adds any fuel it discards to fuelCut, which survives later refills.
func (s *jitSess) setFuel(ctx *jitCtx, n int64) {
	if !s.exhausted {
		s.fuel0 += n - ctx.fuel
	}
	ctx.fuel = n
}

// jitSafepoint is the fuel exit's synchronous safe point. Native
// code is never an async safe point (no Go function's PC), jitEnter is
// NOSPLIT|NOFRAME, and the fuel exit's Go code (refill, poll the interrupt
// flag) calls nothing: without it, a native loop that only takes fuel
// exits would see a preemption request (sysmon's time slice, a
// stop-the-world, the collector's stack scan) only when a preemption
// signal happened to land in the few Go instructions between two
// entries. A Go function that is not NOSPLIT starts by comparing SP with
// g.stackguard0, which the runtime sets to stackPreempt to request a
// preemption (proc.go preemptone, preempt.go suspendG); the failed check
// enters morestack, whose newstack yields (gopreempt_m), parks for the
// collector's scan (preemptPark) or shrinks the stack (stack.go). With no
// request pending the check passes: a compare and a branch. The assembler
// makes a small-frame leaf NOSPLIT (cmd/internal/obj/x86/obj6.go,
// arm64/obj7.go: no stack check), so jitSafepoint calls a second
// function, and neither may be inlined. Native code takes fuel at each
// entry and back edge (convention 7) and Go refills it in three places
// only: a session's start (jitRun, whose own prologue checks), the fuel
// exit and an entry that refused for fuel (jitExitEntry with ctx.fuel <
// 0), both of which call jitSafepoint first (the second was a safe point
// already: Go then makes the call, jitCallGo, through functions that
// check; the explicit one does not depend on that). So no more than
// jitFuel entries and back edges run between two safe points.
//
//go:noinline
func jitSafepoint() { jitSafepointLeaf() }

// jitSafepointLeaf makes jitSafepoint a function that calls (see there).
//
//go:noinline
func jitSafepointLeaf() {}

// jitRecSlots is the record's size in Values.
const jitRecSlots = jitRecSize / 16

// The session's frame arrays: frames[0] receives the result (the first
// frame's Ret returns to jitReturnStub with masm.Frame at frames[0]) and
// frames[1] stands for the this register of a call, the registers start at
// frames[jitRegBase], as an overlap callee's start at its call's R[A+2],
// and the records grow down from the array's end, below a dummy record
// that the first frame's Ret pops to. Four sizes, so that a small function
// does not zero kilobytes of stack at each call.
const (
	jitRegBase = 2
	jitFramesS = 32
	jitFramesM = 96
	jitFramesL = jitRegBase + jitMaxRegs + 2*jitRecSlots
	// jitFramesC and jitFramesX are the arrays of code that calls
	// natively: its callees' frames and records go in it too (an entry
	// without room refuses its call, which then starts a session of its
	// own). Go zeroes a frame array at each session, 8 KiB for
	// jitFramesX: code takes the smallest that holds its frame until one
	// of its sessions ran out of room for a native call, then a larger
	// one (jitCode.frames).
	jitFramesC = 128
	jitFramesX = 512
)

// jitStepOut is where jitStepRun leaves the frame's state after an
// instruction that did not end the frame.
type jitStepOut struct {
	pc    int  // the next instruction; -1 when the frame returned or threw
	env   *Env // the frame's environment and its depth (PushEnv, a handler's unwinding)
	depth int
	steps int // instructions run (jitStepRun stops at the second)
}

// jitConstruct is interpConstruct for a closure of kind funcJIT: the
// object, then the body in a session (jitEnterFrame) with it as this. A
// base class constructor's new.target goes as constructNT hands it over:
// in Realm.newTarget, which the frame's CtorEntry takes (run's, or
// jcCtorEntry's through jitRun). (jitEligible keeps the other functions
// that read new.target interpreted.)
func (r *Realm) jitConstruct(fn *Object, fd *FunctionData, args []Value, newTarget *Object) (Value, error) {
	obj, err := r.constructThis(newTarget)
	if err != nil {
		return Undefined(), err
	}
	if fd.code.NewTarget {
		r.newTarget = newTarget
	}
	res, err := r.jitEnterFrame(fn, fd, ObjectValue(obj), args)
	r.newTarget = nil
	if err != nil {
		return Undefined(), err
	}
	if !res.IsObject() {
		res = ObjectValue(obj)
	}
	if fn == newTarget {
		noteCtorSlots(fd, res)
	}
	return res, nil
}

// jitCallOther is callOther's arm for funcJIT: the closure's call.
func (r *Realm) jitCallOther(fd *FunctionData, this Value, args []Value) (Value, error) {
	return r.jitEnterFrame(fd.object(), fd, this, args)
}

// jitEnterFrame is enterFrame for a closure of kind funcJIT: a session
// when the template is compiled (or becomes so with this call), with
// enterFrameSlow's work done here (the interrupt check, a measurement, the
// first call's IC binding), so that every call of a compiled closure is a
// session, the first included; enterFrame for the rest (a closure of
// another realm or of dynamic code).
func (r *Realm) jitEnterFrame(fn *Object, fd *FunctionData, this Value, args []Value) (Value, error) {
	c := r.jitCodeFor(fd)
	if c == nil {
		if f := jitFuncOf(fd.meta); f == nil || f.state.Load() == jitFuncFailed {
			fd.kind = FuncBytecode // never compiled: its calls take the interpreter's paths from now on
		}
		return r.enterFrame(fn, fd, this, args)
	}
	var region bool
	if c.inRun.Load() && jitCfg.threshold != 0 {
		var keep bool
		keep, region = jitOptKeepSession(c, fd)
		if !keep {
			// Tiny code, or code whose sessions run idle or keep stepping
			// through the interpreter, entered from Go runs in run,
			// which costs less than a session (jitCode.inRun); the test mode
			// (threshold 0) runs every compiled function natively. The
			// closure takes the plain kind, so that Go's calls of it take the
			// interpreter's own paths (callValue's and callAt's frame set up
			// in line) rather than this one; native calls still call it
			// natively (jcCalleeEntry).
			// With the D tier some closures keep their sessions
			// (jitOptKeepSession), and the stats count the closures of code
			// with loop headers that move ("loop code in run").
			if jitCfg.stats && c.d != nil && len(c.d.hdrs) > 0 {
				jitOptLoopInRun(fd, len(c.d.hdrs))
			}
			fd.kind = FuncBytecode
			return r.enterFrame(fn, fd, this, args)
		}
	}
	if fd.realm != r || fd.icBase == icUnbound && fd.meta.dyn&dynFlag != 0 {
		return r.enterFrame(fn, fd, this, args)
	}
	if r.interruptFlag.Load() != 0 {
		if err := r.pendingInterrupt(); err != nil {
			return Undefined(), err
		}
	}
	if fd.icBase == icUnbound {
		fd.icBase = r.icBaseFor(fd.meta, fd.code.ICCount)
	}
	n := jitRegBase + int(fd.code.NumRegs) + 2*jitRecSlots
	if fd.code.ForwardArguments {
		// The frame keeps its arguments above its registers.
		if len(args) > jitMaxKept {
			return r.enterFrame(fn, fd, this, args)
		}
		n += len(args)
	}
	// The smallest array that holds the frame, or that the code's
	// sessions need for their native calls (jitCode.frames): Go zeroes it
	// at each session. Code with a loop and calls starts at jitFramesC: a
	// session cannot grow its array, and one that loops may run long, its
	// calls refused (each then a session of its own) while it lives.
	if len(c.calls) > 0 && !c.short {
		n = max(n, jitFramesC)
	}
	n = max(n, int(c.frames.Load()))
	// Count the original region decision only if a session will start.
	if region && jitCfg.stats && n <= jitFramesX {
		jitDStats.KeptForRegion.Add(1)
	}
	switch {
	case n <= jitFramesS:
		return r.jitSessionS(c, fn, fd, this, args)
	case n <= jitFramesM:
		return r.jitSessionM(c, fn, fd, this, args)
	case n <= jitFramesC:
		return r.jitSessionC(c, fn, fd, this, args)
	case n <= jitFramesL:
		return r.jitSessionL(c, fn, fd, this, args)
	case n <= jitFramesX:
		return r.jitSessionX(c, fn, fd, this, args)
	}
	return r.enterFrame(fn, fd, this, args) // more registers and kept arguments than the largest array holds
}

// jitCodeFor returns the code of fd's template, compiling it once the
// template has had the threshold's calls; nil while it runs interpreted.
func (r *Realm) jitCodeFor(fd *FunctionData) *jitCode {
	f := jitFuncOf(fd.meta)
	if f == nil {
		return nil
	}
	if c := f.code.Load(); c != nil {
		return c
	}
	lim := f.limit.Load()
	if lim == 0 {
		lim = jitLimit(fd.code)
		if lim < ^uint32(0) { // zero marks an uncached limit
			lim++
		}
		f.limit.Store(lim)
	}
	if f.state.Load() == jitFuncFailed || f.hot.Add(1) < lim {
		return nil
	}
	return jitCodeOf(f, fd.meta, fd.code)
}

func (r *Realm) jitSessionS(c *jitCode, fn *Object, fd *FunctionData, this Value, args []Value) (Value, error) {
	var frames jitArrS // the barrier log below the array (jit_wb.go)
	return r.jitSession(frames.f[:], c, fn, fd, this, args)
}

func (r *Realm) jitSessionM(c *jitCode, fn *Object, fd *FunctionData, this Value, args []Value) (Value, error) {
	var frames jitArrM // the barrier log below the array (jit_wb.go)
	return r.jitSession(frames.f[:], c, fn, fd, this, args)
}

func (r *Realm) jitSessionC(c *jitCode, fn *Object, fd *FunctionData, this Value, args []Value) (Value, error) {
	var frames jitArrC // the barrier log below the array (jit_wb.go)
	return r.jitSession(frames.f[:], c, fn, fd, this, args)
}

func (r *Realm) jitSessionX(c *jitCode, fn *Object, fd *FunctionData, this Value, args []Value) (Value, error) {
	var frames jitArrX // the barrier log below the array (jit_wb.go)
	return r.jitSession(frames.f[:], c, fn, fd, this, args)
}

func (r *Realm) jitSessionL(c *jitCode, fn *Object, fd *FunctionData, this Value, args []Value) (Value, error) {
	var frames jitArrL // the barrier log below the array (jit_wb.go)
	return r.jitSession(frames.f[:], c, fn, fd, this, args)
}

// jitSession binds the frame as enterFrame does (parameters, the captured
// bindings' environment, an arrow function's this), takes the frame table
// entry and register window, and runs the frame. frames is the caller's
// array on the goroutine stack: it must not escape (TestJITFramesOnStack).
func (r *Realm) jitSession(frames []Value, c *jitCode, fn *Object, fd *FunctionData, this Value, args []Value) (Value, error) {
	code := fd.code
	nr, np := int(code.NumRegs), int(code.NumParams)
	regs := frames[jitRegBase : jitRegBase+nr : jitRegBase+nr]
	n := min(np, len(args))
	for i := range n {
		regs[i] = args[i]
	}
	for i := n; i < np; i++ {
		regs[i] = Undefined()
	}
	// A ForwardArguments frame keeps its arguments right above its
	// registers (jitEnterFrame made room for them).
	var kept []Value
	if code.ForwardArguments {
		kept = frames[jitRegBase+nr : jitRegBase+nr+len(args) : jitRegBase+nr+len(args)]
		copy(kept, args)
	}
	st := &r.interp
	// The frame table and the stack grow first, while the stack pointer
	// is the caller's (enterFrame).
	fi := st.nframes
	if fi == len(st.frames) {
		r.growFrames()
	}
	base := st.sp
	top := base + nr + len(kept)
	if top > len(st.stack) {
		r.growStack(top)
	}
	st.sp = top
	st.frames[fi] = frameInfo{fn: fn, base: uint32(base)}
	st.nframes = fi + 1
	env := fd.env
	if !fd.plain {
		// The rest array, the arguments object, the captured bindings'
		// environment (enterFrameExtra).
		if r.lazy != nil && r.lazy.mem != nil {
			copy(st.stack[base:top], frames[jitRegBase:jitRegBase+nr+len(kept)]) // a charge's measurement reads the registers there
		}
		env = r.jitFrameExtra(code, env, regs, args, kept)
	}
	if code.Kind == bytecode.KindArrow {
		this = fd.thisValue
	}
	if jitCfg.stats {
		jitStats.sessions.Add(1)
	}
	res, err := r.jitRun(frames, c, fi, base, fn, fd, env, this, len(kept))
	st.sp = base
	st.nframes = fi
	return res, err
}

// jitMoreFrames makes the sessions of c take an array of at least n
// Values (jitCode.frames).
func jitMoreFrames(c *jitCode, n int) {
	for {
		k := c.frames.Load()
		if int(k) >= n || c.frames.CompareAndSwap(k, int32(n)) {
			return
		}
	}
}

// jitRefresh is the session loop's rebuild of what a builtin may change
// when it returns without a memory limit or an empty pool (it may have run
// JavaScript): the inline caches, which may have moved, the epoch, the
// interpreter's frame table and stack, which may have grown.
func (r *Realm) jitRefresh(ctx *jitCtx) {
	ctx.ic = uintptr(unsafe.Pointer(unsafe.SliceData(r.ic)))
	ctx.icFrame = ctx.ic + uintptr(ctx.icBase)
	ctx.epoch = r.protoEpoch
	ctx.natRefresh(&r.interp)
}

// jitRun runs the session's first frame in native code, with the frames
// it calls natively (jit_calls.go), and services their exits.
func (r *Realm) jitRun(frames []Value, c *jitCode, fi, base int, fn *Object, fd *FunctionData, env *Env, this Value, kept int) (Value, error) {
	st := &r.interp
	nf := len(frames)
	s := jitSess{fi0: fi, base0: base, sp0: st.sp, rec0: nf - 2*jitRecSlots}
	rec := frames[s.rec0 : s.rec0+jitRecSlots : s.rec0+jitRecSlots]
	rec[0] = Value{ptr: unsafe.Pointer(fn), bits: uint64(jitRetAddr)}
	rec[1] = this
	rec[2] = Value{ptr: unsafe.Pointer(env), bits: 16*jitRegBase | uint64(fd.icBase)*uint64(jitICSize)<<32}
	rec[3] = Value{ptr: unsafe.Pointer(c), bits: jitDirty<<48 | uint64(kept)<<56}
	// The array's last record is the dummy the first frame's Ret pops
	// to (zero: the array is new).
	var ctx jitCtx
	// The allocation pool, once code that takes from it ran (jitCode.allocs)
	// without a memory limit: it goes back for the next session when this
	// one ends, without the objects this one took (the pool must not keep
	// them alive: a WeakRef's target, a FinalizationRegistry's). The
	// context's pointer to it is a uintptr: pool keeps it alive.
	var pool *jitPool
	needPool := c.allocs
	// The record of the session's helper exits, from the first one: a
	// helper's record would escape (it is passed to a function value), so
	// it comes from a free list rather than from the session's frame.
	var x *jitExit
	// With the D tier, the fuel a session leaves goes to the template's
	// next session (jitFunc.fuel): the back edges of a loop that runs in
	// many short sessions still take fuel exits, where the D tier samples
	// them (jit_opt.go).
	var fs *jitFunc
	defer func() {
		// Exhaustion breaks the streak in completion order, including
		// sessions ended by a profiling window, throw or interrupt.
		// Other non-native returns leave the streak unchanged.
		if (s.exhausted || ctx.fuel < 0) && jitCfg.threshold != 0 {
			c.updateStreak(false)
		}
		if pool != nil {
			pool.release(ctx.poolIdx, ctx.pool2Idx)
		}
		if x != nil {
			jitExitPut(x)
		}
		if fs != nil {
			fs.fuel.Store(ctx.fuel)
		}
	}()
	ctx.callGo, ctx.wbFlag = jitExitAddr, jitWBAddr
	ctx.wbMax = uint64(jitWBLogFor(len(frames))) // frames is a jitArr's (jitSessionS ..)
	ctx.frame = 16 * jitRegBase
	ctx.rec = uintptr(16 * s.rec0)
	ctx.fuel = jitFuel
	ctx.d.dstub = jitDStubAddr
	if jitCfg.opt {
		ctx.fuel = jitOptFuel0()
		fs = jitFuncOf(fd.meta)
		if fs != nil {
			if n := fs.fuel.Load(); n > 0 {
				ctx.fuel = n
			}
		}
		if f := fs; jitProfWanted(f) {
			// A profiling window asked for this template's feedback: the
			// whole frame runs in Go, recorded (jit_opt_fb.go).
			t := jitTopAt(frames, s.rec0, jitRegBase, s.rec0)
			if _, res, done, err := r.jitProfFrame(frames, &ctx, &s, &t, f); done {
				return res, err
			}
			panic("engine: JIT: a profiled frame did not end")
		}
	}
	s.fuel0 = ctx.fuel
	ctx.realm = uintptr(unsafe.Pointer(r))
	ctx.depthAt = uintptr(unsafe.Pointer(&r.callDepth))
	ctx.intr = uintptr(unsafe.Pointer(&r.interruptFlag))
	ctx.icBase = uint64(fd.icBase) * uint64(jitICSize)
	ctx.natFi, ctx.natRec0 = uint64(64*fi+16*s.rec0), uint64(16*s.rec0)
	ctx.natBase, ctx.natInterp, ctx.natSp0 = int64(base-jitRegBase), uintptr(unsafe.Pointer(st)), uint64(s.sp0)
	if fd.code.Kind == bytecode.KindClassCtor {
		// The new.target of Go's [[Construct]] (jitConstruct), nil for a
		// [[Call]], for the frame's CtorEntry (jcCtorEntry), which reads
		// it in the context: Realm.newTarget is set only until the
		// callee's CtorEntry, as constructNT sets it.
		ctx.newTarget = uintptr(unsafe.Pointer(r.newTarget))
		r.newTarget = nil
	}
	addr := c.addr
session:
	for {
		// r.ic moves, the epoch changes and a memory limit is set or
		// lifted only while Go runs.
		ctx.ic = uintptr(unsafe.Pointer(unsafe.SliceData(r.ic)))
		ctx.icFrame = ctx.ic + uintptr(ctx.icBase)
		ctx.epoch = r.protoEpoch
		ctx.memLim, ctx.poolOK = 0, 1
		if r.lazy != nil && r.lazy.mem != nil {
			// Under a memory limit every Go call that may measure sees
			// every register of every native frame (the session publishes
			// them first, jitPublish's regs), the native entries refuse
			// their calls (each is a session of its own) and the pool is
			// off (Go charges each object it makes).
			ctx.memLim, ctx.poolOK = 1, 0
		} else if needPool && ctx.poolEmpty() {
			// The pool is empty, or not taken yet: a template that found
			// it so left through its ExitOp, Go allocated there.
			if pool == nil {
				pool = jitPoolGet()
			} else {
				pool.taken, pool.taken2 = ctx.poolIdx, ctx.pool2Idx
			}
			pool.refill(&ctx)
		}
		ctx.plain = uintptr(unsafe.Pointer(r.plainRoot))
		ctx.global = uintptr(unsafe.Pointer(r.Global))
		ctx.natRefresh(st)
		for {
			ret := jitEnter(addr, &frames[0], &ctx)
			if ctx.wbN != 0 {
				// Stores native code made while the collector marks
				// (jit_wb.go): Go's barrier sees their pointers here.
				jitWBFlush(&frames[0], ctx.wbN)
				ctx.wbN = 0
			}
		serve:
			if ret == 0 {
				// The first frame returned (jitReturnStub stored its
				// result). Its Ret uncounted the call depth, which its Go
				// caller counted and uncounts.
				r.callDepth++
				r.jitEnd(&s)
				if jitCfg.threshold != 0 && !s.exhausted && ctx.fuel >= 0 && !c.inRun.Load() &&
					(c.idleFuel != 0 || s.steps != 0 || c.idle.Load() != 0) {
					c.noteRun(&s, ctx.fuel+ctx.d.fuelCut)
				}
				return frames[0], nil
			}
			if ctx.noRoom != 0 {
				// A native call found no room for its callee's frame.
				ctx.noRoom = 0
				if len(frames) < jitFramesX {
					jitMoreFrames(c, len(frames)+1)
				}
			}
			// A builtin's call makes the call here, published by the
			// code's native stub (jitNatives, which goes on with native
			// code as long as it leaves through native exits) or in Go
			// (jitCallBuiltin), without the full exit's work, then goes
			// on as a full exit does (the context rebuilt: the builtin
			// may have run JavaScript, set a memory limit).
			if ctx.exit == jitExitNative {
				var site *jitSite
				var err error
				if ret, addr, site, err = r.jitNatives(frames, &ctx, &s, &needPool); err != nil {
					t := jitTopAt(frames, int(ctx.rec/16), int(ctx.frame/16), s.rec0)
					if addr, err = r.jitThrow(frames, &ctx, &s, t, int(site.pc), err); err != nil {
						r.jitEnd(&s)
						return Undefined(), err
					}
					continue session
				}
				if ret == jitNativesRebuild {
					continue session
				}
				goto serve
			}
			if ctx.exit == jitExitCall && ctx.memLim == 0 {
				c := (*jitCode)(frames[ctx.rec/16+3].ptr)
				site := &c.sites[ctx.site]
				if ok, err := r.jitCallBuiltin(frames, &ctx, &s, c, site); ok {
					needPool = needPool || c.allocs
					if err == nil {
						addr = c.addr + uintptr(site.off)
						if r.lazy != nil && r.lazy.mem != nil || needPool && ctx.poolEmpty() {
							continue session
						}
						r.jitRefresh(&ctx)
						continue
					}
					t := jitTopAt(frames, int(ctx.rec/16), int(ctx.frame/16), s.rec0)
					if addr, err = r.jitThrow(frames, &ctx, &s, t, int(site.pc), err); err != nil {
						r.jitEnd(&s)
						return Undefined(), err
					}
					continue session
				}
			}
			// A light exit runs here, with nothing published and the
			// context as it is (jitLight's contract): native code goes on
			// after it at once. One that declines runs as its full exit.
			if ctx.exit != jitExitLight {
				break
			}
			c := (*jitCode)(frames[ctx.rec/16+3].ptr)
			site := &c.sites[ctx.site]
			if ctx.memLim != 0 && !site.noCharge || !r.jitLightRun(frames, &ctx, site) {
				ctx.exit = uint32(site.full)
				break
			}
			addr = c.addr + uintptr(site.off)
			if c.allocs && ctx.poolEmpty() {
				// An allocation template found the pool empty and made
				// its object in Go: refill before going on.
				needPool = true
				continue session
			}
		}
		if ctx.exit >= jitExitCount {
			panic("engine: JIT: bad exit")
		}
		t := jitTopAt(frames, int(ctx.rec/16), int(ctx.frame/16), s.rec0)
		needPool = needPool || t.c.allocs || t.c.d != nil && t.c.d.pool.Load()
		if jitCfg.stats {
			jitStats.exits[ctx.exit].Add(1)
			if jitCfg.sites {
				spc := 0
				if ctx.exit == jitExitEntry {
					spc = t.c.callPC(uint64(ctx.retPC))
				} else if int(ctx.site) < len(t.c.sites) {
					spc = int(t.c.sites[ctx.site].pc)
				}
				jitStatSite(t.fd, spc, ctx.exit)
			}
		}
		var (
			pc   int
			err  error
			done bool
			res  Value
		)
		if ctx.exit == jitExitEntry {
			// A callee's entry refused t's native call: Go makes it, once
			// the fuel is back and a pending interrupt is seen.
			pc = t.c.callPC(uint64(ctx.retPC))
			if ctx.fuel < 0 {
				// The fuel ran out at the entry (its last guard, which
				// leaves it at -1; the others refuse before it): a fuel
				// exit's safe point (jitSafepoint), before the refill.
				jitSafepoint()
				s.exhausted = true
				s.setFuel(&ctx, jitFuel)
			} else {
				s.refused = true
				// A limit refuses every native call before its tick.
				// Refilling here would keep a loop that calls on each
				// iteration from ever sampling its back edge.
				if ctx.memLim == 0 || t.c.d == nil || len(t.c.d.hdrs) == 0 {
					s.setFuel(&ctx, jitFuel)
				}
			}
			apply := bytecode.Op(t.fd.code.Code[pc]) == bytecode.ApplyArguments
			if apply {
				// jitApplyArguments counted apply's depth before the call,
				// which applyArguments counts itself.
				r.callDepth--
			}
			if r.interruptFlag.Load() != 0 {
				r.jitPublish(frames, &s, &t, pc, true) // the measurement reads the registers there
				err = r.pendingInterrupt()
			}
			if err == nil && apply {
				// The whole instruction in Go (applyArguments), on the
				// published frame and the arguments it keeps.
				if addr, res, done, err = r.jitStepOp(frames, &ctx, &s, &t, pc); done {
					r.jitEnd(&s)
					return res, err
				}
				continue
			}
			if err == nil {
				// Go makes the call (jitCallGo), or a New's rest once its
				// ctor exit made the object (jitNewRest), and native code
				// goes on after the instruction.
				r.jitPublishCall(frames, &ctx, &s, &t, pc)
				w := t.fd.code.Code[pc]
				if bytecode.Op(w) == bytecode.New {
					err = r.jitNewRest(frames, &s, &t, pc)
				} else {
					if t.c.d != nil && ctx.exitPC != 0 {
						// Right after a region's exit at the Call:
						// what its windows missed (jit_opt.go).
						r.jitOptExitCall(&ctx, &t, pc, frames[t.f+int(bytecode.DecodeA(w))])
					}
					if jitOptFuncRegions {
						// A sample of the callee (its function region;
						// MOEJS_JIT_DFUNC: the code has none otherwise).
						jitOptCallee(frames[t.f+int(bytecode.DecodeA(w))])
					}
					err = r.jitCallGo(frames, &s, &t, pc)
				}
				if err == nil {
					addr = t.c.at(pc + 1 + bytecode.Op(w).ExtraWords())
					if t.c.d != nil {
						jitOptCallDone(&ctx, &s, &t, pc) // a region's call goes on in the baseline
					}
					continue
				}
			}
		} else {
			if int(ctx.site) >= len(t.c.sites) {
				panic("engine: JIT: bad exit site")
			}
			site := &t.c.sites[ctx.site]
			pc = int(site.pc)
			switch ctx.exit {
			case jitExitOp:
				w := t.fd.code.Code[pc]
				if jitCfg.stats {
					jitStats.opExits[byte(w)].Add(1)
					jitStatCallExit(frames[t.f+int(bytecode.DecodeA(w))], w)
				}
				if bytecode.Op(w) == bytecode.CoerceThis {
					// frameOp's coercion, kept in the record so that the
					// frame stays native (run reruns the frame from the
					// next instruction instead: unwound).
					r.jitPublish(frames, &s, &t, pc, ctx.memLim != 0) // ToObject allocates: a measurement, a stack trace
					var th Value
					if th, err = r.jitCoerceThis(frames[t.rec+1]); err == nil {
						frames[t.rec+1] = th
						frames[t.f+int(bytecode.DecodeA(w))] = th
						addr = t.c.at(pc + 1)
						continue
					}
					break
				}
				if addr, res, done, err = r.jitStepOp(frames, &ctx, &s, &t, pc); done {
					r.jitEnd(&s)
					return res, err
				}
				continue
			case jitExitHelper:
				if jitCfg.stats {
					jitStats.helperExits[byte(t.fd.code.Code[pc])].Add(1)
				}
				r.jitPublish(frames, &s, &t, pc, ctx.memLim != 0)
				if x == nil {
					x = jitExitGet()
				}
				x.PC, x.W, x.FD = pc, t.fd.code.Code[pc], t.fd
				x.Env, x.This = (*Env)(frames[t.rec+2].ptr), frames[t.rec+1]
				x.outReg = [2]int16{-1, -1}
				for i := range int(site.nregs) {
					x.In[i] = frames[t.f+int(site.regs[i])]
				}
				x.Args = ctx.arg
				err = site.helper(r, x)
				if err == nil {
					for i, reg := range x.outReg {
						if reg >= 0 {
							frames[t.f+int(reg)] = x.out[i]
						}
					}
				}
				*x = jitExit{}
				if err == nil {
					addr = t.c.addr + uintptr(site.off)
					continue
				}
			case jitExitFuel:
				// BackEdgeTo checks for interrupts before consuming fuel.
				// A poll alone cannot break the streak or undo an earlier
				// exhaustion. Account for the top-up if execution resumes.
				if ctx.fuel < 0 {
					s.exhausted = true
				}
				s.setFuel(&ctx, jitFuel)
				jitSafepoint() // after the barrier flush (above), as every exit's Go code
				if r.interruptFlag.Load() != 0 {
					r.jitPublish(frames, &s, &t, pc, true) // the measurement reads the registers there
					err = r.pendingInterrupt()
				}
				if err == nil {
					addr = t.c.addr + uintptr(site.off)
					if t.c.d != nil {
						// The D tier: a loop's region (jit_opt.go).
						if addr, res, done, err = r.jitOptFuel(frames, &ctx, &s, &t, site, addr); done {
							return res, err
						}
					}
					continue
				}
			case jitExitCall:
				// A Call or New that native code does not make, made in Go
				// on the published frame.
				if jitCfg.stats {
					w := t.fd.code.Code[pc]
					jitStatCallExit(frames[t.f+int(bytecode.DecodeA(w))], w)
				}
				r.jitPublishCall(frames, &ctx, &s, &t, pc)
				if jitCfg.opt && jitCalleeJS(frames[t.f+int(bytecode.DecodeA(t.fd.code.Code[pc]))]) {
					s.calledJS = true // Go runs JavaScript for it (jitCode.noteRun)
					if t.c.d != nil && ctx.exitPC != 0 {
						// Right after a region's exit at the Call? (A
						// callee of demoted code, jit_opt.go.)
						jitOptExitDemoted(&ctx, &t, pc, frames[t.f+int(bytecode.DecodeA(t.fd.code.Code[pc]))])
					}
				}
				if err = r.jitCallGo(frames, &s, &t, pc); err == nil {
					addr = t.c.addr + uintptr(site.off)
					continue
				}
			case jitExitCtor:
				// A native New: the constructor's object (constructThis),
				// into R[A+1], which New leaves unused.
				A := int(bytecode.DecodeA(t.fd.code.Code[pc]))
				r.jitPublishCall(frames, &ctx, &s, &t, pc) // the error's stack trace, a measurement
				if r.callDepth >= MaxCallDepth {
					// constructAt's order: the depth's RangeError comes
					// before the object (and the constructor's room probe).
					err = r.RangeError("Maximum call stack size exceeded")
					break
				}
				var o *Object
				if o, err = r.constructThis(frames[t.f+A].AsObject()); err == nil {
					frames[t.f+A+1] = ObjectValue(o)
					addr = t.c.addr + uintptr(site.off)
					continue
				}
			case jitExitCtorEnd:
				// A native New's constructor returned R[A+1]: its room
				// (interpConstruct's noteCtorSlots), then R[A] is it.
				A := int(bytecode.DecodeA(t.fd.code.Code[pc]))
				res := frames[t.f+A+1]
				noteCtorSlots(frames[t.f+A].AsObject().funcData(), res)
				frames[t.f+A] = res
				addr = t.c.addr + uintptr(site.off)
				continue
			case jitExitEnv:
				// t was entered natively and has a rest parameter, an
				// arguments object or captured bindings: enterFrameExtra's
				// work, on its registers, from the arguments its call left
				// at their start (ctx.callW: their count).
				// The arguments are the call's R[A+2 ..], the callee's
				// registers from 0, past its parameters too (the entry's
				// undefined fill wrote only parameters past argc), up to
				// argc, which may pass the callee's registers: the
				// caller's frame holds them there (jitFrameExtra).
				code := t.fd.code
				argc := int(bytecode.DecodeB(uint32(ctx.callW)))
				var kept []Value
				if k := jitKeep(frames, t.f, t.rec, code, argc); k >= 0 {
					kept = frames[k : k+argc : k+argc]
				}
				r.jitPublish(frames, &s, &t, 0, ctx.memLim != 0) // a charge's measurement reads the registers (and kept arguments) there
				env := r.jitFrameExtra(code, (*Env)(frames[t.rec+2].ptr), frames[t.f:t.f+int(code.NumRegs)], frames[t.f:t.f+argc:t.f+argc], kept)
				frames[t.rec+2].ptr = unsafe.Pointer(env)
				addr = t.c.addr + uintptr(site.off)
				continue
			default:
				panic("engine: JIT: unexpected exit " + jitExitNames[ctx.exit])
			}
		}
		// err is an error of t's instruction at pc: a handler of t's, or
		// of a caller's at its call, as run's unwinding finds it.
		if addr, err = r.jitThrow(frames, &ctx, &s, t, pc, err); err != nil {
			r.jitEnd(&s)
			return Undefined(), err
		}
	}
}

// jitLightRun runs the light helper of site, a light exit's, on the
// values of its registers in the innermost frame, and stores its result.
// It reports whether the helper took the case.
func (r *Realm) jitLightRun(frames []Value, ctx *jitCtx, site *jitSite) bool {
	if jitNoLight != nil && jitNoLight[byte(site.w)] {
		return false
	}
	if site.light == nil {
		return r.jitLightWideRun(frames, ctx, site)
	}
	// Both registers' values whatever the site's count (its unused
	// registers are 0): no branch, and a value in a register keeps nothing
	// alive that the frame does not.
	// (Read without bounds checks: the site's registers are in its frame.)
	f := int(ctx.frame / 16)
	fr := unsafe.Add(unsafe.Pointer(unsafe.SliceData(frames)), ctx.frame)
	a := *(*Value)(unsafe.Add(fr, 16*uintptr(site.regs[0])))
	b := *(*Value)(unsafe.Add(fr, 16*uintptr(site.regs[1])))
	v, ok := site.light(r, site, a, b, ctx.arg[0], uint32(ctx.icBase/uint64(jitICSize)))
	if !ok {
		return false
	}
	if site.out >= 0 {
		frames[f+int(site.out)] = v
	}
	if jitCfg.stats {
		jitStats.exits[jitExitLight].Add(1)
		jitStats.lightExits[byte(site.w)].Add(1)
		jitStatLight(reflect.ValueOf(site.light).Pointer(), site)
	}
	return true
}

// jitLightWideRun is jitLightRun for a wide light exit (jitSite.lightW).
func (r *Realm) jitLightWideRun(frames []Value, ctx *jitCtx, site *jitSite) bool {
	if site.full == jitExitEnv {
		return r.jitEnvRun(frames, ctx)
	}
	f, rec := int(ctx.frame/16), int(ctx.rec/16)
	in := jitLightWideIn{
		Fn: (*Object)(frames[rec].ptr), Env: (*Env)(frames[rec+2].ptr), This: frames[rec+1],
		Arg: ctx.arg[0], ICBase: uint32(ctx.icBase / uint64(jitICSize)),
	}
	for i := range int(site.nregs) {
		in.In[i] = frames[f+int(site.regs[i])]
	}
	v, ok := site.lightW(r, site, in)
	if !ok {
		return false
	}
	if site.out >= 0 {
		frames[f+int(site.out)] = v
	}
	if jitCfg.stats {
		jitStats.exits[jitExitLight].Add(1)
		jitStats.lightExits[byte(site.w)].Add(1)
		jitStatLight(reflect.ValueOf(site.lightW).Pointer(), site)
	}
	return true
}

// jitEnvRun is the env exit of the innermost frame, natively entered with
// a rest parameter, an arguments object or captured bindings, as a light
// exit: enterFrameExtra allocates only (no JavaScript, no error), and a
// light exit runs without a memory limit, so nothing measures. It reads
// and writes the frame's registers, which a light helper never gets
// (convention 4), so the session runs it itself (jitEnvLight is the
// site's marker).
func (r *Realm) jitEnvRun(frames []Value, ctx *jitCtx) bool {
	f, rec := int(ctx.frame/16), int(ctx.rec/16)
	code := (*Object)(frames[rec].ptr).funcData().code
	argc := int(bytecode.DecodeB(uint32(ctx.callW)))
	// As the full exit's: the arguments are the callee's registers from 0.
	var kept []Value
	if k := jitKeep(frames, f, rec, code, argc); k >= 0 {
		kept = frames[k : k+argc : k+argc]
	}
	env := r.jitFrameExtra(code, (*Env)(frames[rec+2].ptr), frames[f:f+int(code.NumRegs)], frames[f:f+argc:f+argc], kept)
	frames[rec+2].ptr = unsafe.Pointer(env)
	if jitCfg.stats {
		jitStats.exits[jitExitLight].Add(1)
		jitStats.lightEnv.Add(1)
	}
	return true
}

// jitKeep makes the copy that a natively entered frame at f of a
// ForwardArguments function, with its record at rec, keeps of its argc
// arguments (its own registers from 0) right above its registers (the
// entry's room guard counted them), counts them in the record and returns
// the copy's index; -1 for any other function. (Indices, not slices: a
// slice of the array returned would make it leave the stack.)
func jitKeep(frames []Value, f, rec int, code *bytecode.Function, argc int) int {
	if !code.ForwardArguments {
		return -1
	}
	k := f + int(code.NumRegs)
	copy(frames[k:k+argc], frames[f:f+argc])
	frames[rec+3].bits = frames[rec+3].bits&^(0xFF<<56) | uint64(argc)<<56
	return k
}

// jitFrameExtra is enterFrameExtra for a native frame. A natively entered
// frame's arguments are its own registers from 0. enterFrameExtra makes the
// rest array first, into the register past the parameters, which is also
// the first argument the rest takes: with an arguments object as well,
// which it makes next from the arguments, they are copied aside first,
// else arguments[NumParams] would be the rest array. A ForwardArguments
// frame keeps its arguments in the session's array, right above its
// registers (kept, a copy its caller made), rather than in the
// interpreter's stack (keepArguments): this is enterFrameExtra's work for
// it on that copy.
func (r *Realm) jitFrameExtra(code *bytecode.Function, env *Env, regs, args, kept []Value) *Env {
	if !code.ForwardArguments {
		if code.HasRest && code.HasArguments && len(args) > int(code.NumParams) {
			args = slices.Clone(args)
		}
		return r.enterFrameExtra(code, env, regs, args)
	}
	np := int(code.NumParams)
	i := np
	if code.HasRest {
		regs[np] = ObjectValue(r.newArrayCopy(kept[min(np, len(kept)):]))
		i++
	}
	regs[i] = IntValue(len(kept))
	if layout := code.CaptureLayout; len(layout) > 0 {
		env = newEnvSized(env, len(layout))
		r.charge((len(layout) + 1) * valueSize)
		s := env.slots()
		for j, reg := range layout {
			if reg != bytecode.NoRegister {
				s[j] = regs[reg]
			}
		}
	}
	return env
}

// jitEnvLight marks an env exit's light site: jitLightWideRun runs jitEnvRun
// instead, and declines when it is called.
func jitEnvLight(*Realm, *jitSite, jitLightWideIn) (Value, bool) { return Value{}, false }

// jitStepOp runs t's instruction at pc in Go, with the interpreter's code
// for it (jitStepRun), on t's registers published into the interpreter's
// stack, and returns where native code continues: the native code of the
// pc the step ended at, or, when t ended in Go, its caller's after the
// call (a return) or at a handler (a throw). done reports that the session
// ends, with res and err.
func (r *Realm) jitStepOp(frames []Value, ctx *jitCtx, s *jitSess, t *jitTop, pc int) (addr uintptr, res Value, done bool, err error) {
	if t.k == 0 {
		s.steps++
	}
	st := &r.interp
	r.jitPublishOp(frames, ctx, s, t, pc)
	fi, base := s.fi0+t.k, s.base0+t.f-jitRegBase
	nr := int(t.fd.code.NumRegs)
	st.frames[fi].pc = uint32(pc | jitRecDepthOf(frames, t.rec)<<genDepthShift)
	xs := jitStepOut{pc: -1}
	res, err = r.jitStepRun(fi, t.fd, base, (*Env)(frames[t.rec+2].ptr), frames[t.rec+1], t.fn, &xs)
	if xs.pc >= 0 {
		copy(frames[t.f:t.f+nr], st.stack[base:base+nr])
		frames[t.rec+2].ptr = unsafe.Pointer(xs.env)
		jitRecSetDepth(frames, t.rec, xs.depth)
		return t.c.at(xs.pc), Value{}, false, nil
	}
	// The frame ended in Go: it returned res, or threw err past its
	// handlers (run's result).
	if t.k == 0 {
		return 0, res, true, err
	}
	u, cpc := r.jitPop(frames, ctx, s, t)
	if err != nil {
		addr, err = r.jitThrow(frames, ctx, s, u, cpc, err)
		return addr, Undefined(), err != nil, err
	}
	frames[u.f+int(bytecode.DecodeA(u.fd.code.Code[cpc]))] = res
	return u.c.at(cpc + 1), Value{}, false, nil
}

// jitCoerceThis is frameOp's OrdinaryCallBindThis of a sloppy function:
// the global object for undefined and null, a wrapper for a primitive.
func (r *Realm) jitCoerceThis(this Value) (Value, error) {
	switch {
	case this.IsObject():
		return this, nil
	case this.IsNullish():
		return ObjectValue(r.Global), nil
	}
	o, err := r.ToObject(this)
	if err != nil {
		return Undefined(), err
	}
	return ObjectValue(o), nil
}

// jitExitRecs holds the helper exits' records no session holds: a free
// list rather than a sync.Pool, whose Puts the race detector drops at
// random (allocation-counting tests would see a new record per exit).
var jitExitRecs struct {
	mu   sync.Mutex
	free []*jitExit
}

// jitExitRecsMax is the most records the free list keeps.
const jitExitRecsMax = 64

func jitExitGet() *jitExit {
	jitExitRecs.mu.Lock()
	if n := len(jitExitRecs.free); n > 0 {
		x := jitExitRecs.free[n-1]
		jitExitRecs.free[n-1] = nil
		jitExitRecs.free = jitExitRecs.free[:n-1]
		jitExitRecs.mu.Unlock()
		return x
	}
	jitExitRecs.mu.Unlock()
	return new(jitExit)
}

func jitExitPut(x *jitExit) {
	jitExitRecs.mu.Lock()
	if len(jitExitRecs.free) < jitExitRecsMax {
		jitExitRecs.free = append(jitExitRecs.free, x)
	}
	jitExitRecs.mu.Unlock()
}
