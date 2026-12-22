//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
)

// The session context and the native frame record: the data native code
// reads and writes besides the JS registers. Their offsets are fixed
// (jit_amd64.s, the templates, internal/jit/opt's Conv) and checked by
// TestJITCtxLayout.
//
// Native code writes only the integer fields of a jitCtx: it holds no
// pointer the collector must see, so its stores need no write barrier.
// Every heap pointer native code reads or writes lives in a frame slot or
// a frame record, which are on the goroutine stack (jitSession.run).

// jitCtx is one session's context, the second fixed register of native
// code (masm.Ctx). It is a local of the session's Go frame (jitRun), on
// the goroutine stack: a session allocates none, and nothing it holds
// outlives the session.
type jitCtx struct {
	exit    uint32               // 0: exit reason (jitExit*), from the exit site
	site    uint32               // 4: the exit site (jitCode.sites) native code left through
	retPC   uintptr              // 8: a native call's return address, for the callee's entry (opt CallConv.ReturnPC)
	base    uintptr              // 16: &frames[0] at the last (re)entry (jitEnter)
	frame   uintptr              // 24: masm.Frame - base at the exit: an offset, as the goroutine stack may move before the session reads it
	rec     uintptr              // 32: the running frame's record: absolute while native code runs, an offset from base at an exit
	fuel    int64                // 40: entries and back edges left before a fuel exit
	depthAt uintptr              // 48: &r.callDepth (an int32; opt InlineConv.Depth): native entries and returns count it
	callGo  uintptr              // 56: address of jitExitStub, the exit trampoline (jit_amd64.s): every exit jumps through it
	arg     [4]uint64            // 64: exit argument words: scalars only, never pointers (the collector does not scan the context)
	wbFlag  uintptr              // 96: &runtime.writeBarrier.enabled (a byte)
	ic      uintptr              // 104: &r.ic[0] at the last (re)entry: r.ic moves only in Go (growIC, resizeIC)
	icBase  uint64               // 112: the running frame's fd.icBase * sizeof(ICEntry), in bytes
	icFrame uintptr              // 120: ic + icBase: the running frame's first entry (L.ICEntry)
	epoch   uint32               // 128: r.protoEpoch at the last (re)entry: only Go code changes it
	_       uint32               // 132
	realm   uintptr              // 136: the realm (fields read through it: jitRealm*)
	pool    uintptr              // 144: &pool[0] of the allocation pool (jit_pool.go)
	poolIdx uint64               // 152: objects taken from the pool
	poolLen uint64               // 160: objects in the pool
	memLim  uint64               // 168: nonzero while the realm has a memory limit (the pool is then off)
	exitPC  uint64               // 176: the D tier's exit word (internal/jit/opt Conv.ExitPC)
	scratch [8]uint64            // 184: baseline scratch (jcNew saves the constructor entry in word 0)
	stats   [jitStatSlots]uint64 // 248: counters native code bumps (MOEJS_JIT_STATS)
	intr    uintptr              // 280: &r.interruptFlag (an int32: nonzero while an interrupt or a measurement is pending)
	callW   uint64               // 288: a native call's instruction word, for the callee's entry (opt CallConv.CallWord)
	poolOK  uint64               // 296: nonzero while the allocation pool may be used: no memory limit (opt Conv.PoolOK, a byte)
	plain   uintptr              // 304: r.plainRoot (opt Conv.PlainRoot)
	global  uintptr              // 312: r.Global (opt Conv.Global)
	// The interpreter's frame table and stack as of the last return to
	// native code from Go, for the native publication of a builtin's call
	// (jcNativeStub): Go code may grow them, and every return to native
	// code from Go refreshes these four (natRefresh; a light helper grows
	// neither). Addresses of heap memory r.interp keeps alive, which
	// native code writes only while the write barrier is off.
	natFr   uintptr // 320: &st.frames[0]
	natNFr  uint64  // 328: len(st.frames)
	natStk  uintptr // 336: &st.stack[0]
	natNStk uint64  // 344: len(st.stack)
	// The session's, fixed while it runs.
	natFi     uint64  // 352: 64*fi0 + 16*rec0: the frame whose record is at offset x has the frame table entry (natFi - x) / 64
	natRec0   uint64  // 360: 16*rec0, the session's first record's offset
	natBase   int64   // 368: base0 - jitRegBase: the frame whose registers are at offset 16*f has its window at st.stack[natBase+f]
	natInterp uintptr // 376: &r.interp
	natSp0    uint64  // 384: the stack pointer when the session started (jitSess.sp0)
	natTop    uint64  // 392: out: the highest top of the frames the stub published (jitSess.hi)
	// Set by a native call that found no room for its callee's frame in
	// the session's array (the entry's guard, jcWindow): the session's
	// code takes a larger array from then on (jitCode.frames).
	noRoom uint64 // 400
	// The session's barrier log (jit_wb.go): wbMax pointer words right
	// below frames[0] (base), filled down from it, wbN of them in use,
	// which the session flushes at every exit. wbMax is 0 where there is
	// no log (the unit tests' frames): every logging site then finds no
	// room.
	wbN   uint64 // 408
	wbMax uint64 // 416
	// X30, the way back to Go, while native code makes a machine call to
	// a shared routine of its code (callShared; arm64 only).
	lr uint64 // 424
	// The allocation pool's object2s (jit_pool.go), in pool, poolIdx and
	// poolLen's order: the templates that take an object of room 1 or 2
	// take it from here, the others from pool.
	pool2    uintptr // 432
	pool2Idx uint64  // 440
	pool2Len uint64  // 448
	// new.target of the session's first frame, a base class constructor
	// Go constructs (Realm.newTarget, which jitRun takes for the frame's
	// CtorEntry, jcCtorEntry); 0 for a [[Call]]. A scalar: Go's
	// [[Construct]] (jitConstruct) keeps the object alive.
	newTarget uintptr // 456
	// --- the baseline's fields end; the D tier's jitDCtx follows ---
	d jitDCtx // 464: the D tier's words (jit_opt_ctx.go)
}

// natRefresh stores the interpreter's frame table and stack into the
// context (its nat fields), as they are before Go returns to native code.
func (ctx *jitCtx) natRefresh(st *interpState) {
	ctx.natFr, ctx.natNFr = uintptr(unsafe.Pointer(unsafe.SliceData(st.frames))), uint64(len(st.frames))
	ctx.natStk, ctx.natNStk = uintptr(unsafe.Pointer(unsafe.SliceData(st.stack))), uint64(len(st.stack))
}

const jitStatSlots = 4

// Offsets of jitCtx fields, as native code addresses them.
const (
	jitCtxExit    = int32(unsafe.Offsetof(jitCtx{}.exit))
	jitCtxSite    = int32(unsafe.Offsetof(jitCtx{}.site))
	jitCtxRetPC   = int32(unsafe.Offsetof(jitCtx{}.retPC))
	jitCtxBase    = int32(unsafe.Offsetof(jitCtx{}.base))
	jitCtxFrame   = int32(unsafe.Offsetof(jitCtx{}.frame))
	jitCtxRec     = int32(unsafe.Offsetof(jitCtx{}.rec))
	jitCtxFuel    = int32(unsafe.Offsetof(jitCtx{}.fuel))
	jitCtxDepthAt = int32(unsafe.Offsetof(jitCtx{}.depthAt))
	jitCtxCallGo  = int32(unsafe.Offsetof(jitCtx{}.callGo))
	jitCtxArg     = int32(unsafe.Offsetof(jitCtx{}.arg))
	jitCtxWBFlag  = int32(unsafe.Offsetof(jitCtx{}.wbFlag))
	jitCtxIC      = int32(unsafe.Offsetof(jitCtx{}.ic))
	jitCtxICBase  = int32(unsafe.Offsetof(jitCtx{}.icBase))
	jitCtxICFrame = int32(unsafe.Offsetof(jitCtx{}.icFrame))
	jitCtxMemLim  = int32(unsafe.Offsetof(jitCtx{}.memLim))
	jitCtxEpoch   = int32(unsafe.Offsetof(jitCtx{}.epoch))
	jitCtxRealm   = int32(unsafe.Offsetof(jitCtx{}.realm))
	jitCtxPool    = int32(unsafe.Offsetof(jitCtx{}.pool))
	jitCtxPoolIdx = int32(unsafe.Offsetof(jitCtx{}.poolIdx))
	jitCtxPoolLen = int32(unsafe.Offsetof(jitCtx{}.poolLen))
	jitCtxPool2   = int32(unsafe.Offsetof(jitCtx{}.pool2))
	jitCtxNewTgt  = int32(unsafe.Offsetof(jitCtx{}.newTarget))
	jitCtxExitPC  = int32(unsafe.Offsetof(jitCtx{}.exitPC))
	jitCtxScratch = int32(unsafe.Offsetof(jitCtx{}.scratch))
	jitCtxStats   = int32(unsafe.Offsetof(jitCtx{}.stats))
	jitCtxIntr    = int32(unsafe.Offsetof(jitCtx{}.intr))
	jitCtxCallW   = int32(unsafe.Offsetof(jitCtx{}.callW))
	jitCtxPoolOK  = int32(unsafe.Offsetof(jitCtx{}.poolOK))
	jitCtxPlain   = int32(unsafe.Offsetof(jitCtx{}.plain))
	jitCtxGlobal  = int32(unsafe.Offsetof(jitCtx{}.global))

	jitCtxNatFr     = int32(unsafe.Offsetof(jitCtx{}.natFr))
	jitCtxNatNFr    = int32(unsafe.Offsetof(jitCtx{}.natNFr))
	jitCtxNatStk    = int32(unsafe.Offsetof(jitCtx{}.natStk))
	jitCtxNatNStk   = int32(unsafe.Offsetof(jitCtx{}.natNStk))
	jitCtxNatFi     = int32(unsafe.Offsetof(jitCtx{}.natFi))
	jitCtxNatRec0   = int32(unsafe.Offsetof(jitCtx{}.natRec0))
	jitCtxNatBase   = int32(unsafe.Offsetof(jitCtx{}.natBase))
	jitCtxNatInterp = int32(unsafe.Offsetof(jitCtx{}.natInterp))
	jitCtxNatSp0    = int32(unsafe.Offsetof(jitCtx{}.natSp0))
	jitCtxNatTop    = int32(unsafe.Offsetof(jitCtx{}.natTop))
	jitCtxNoRoom    = int32(unsafe.Offsetof(jitCtx{}.noRoom))
	jitCtxWBN       = int32(unsafe.Offsetof(jitCtx{}.wbN))
	jitCtxWBMax     = int32(unsafe.Offsetof(jitCtx{}.wbMax))
	jitCtxLR        = int32(unsafe.Offsetof(jitCtx{}.lr))

	// The interpreter's state as the native stub writes it.
	jitInterpSp      = int32(unsafe.Offsetof(interpState{}.sp))
	jitInterpNFrames = int32(unsafe.Offsetof(interpState{}.nframes))
	jitFrameInfoFn   = int32(unsafe.Offsetof(frameInfo{}.fn))
	jitFrameInfoPC   = int32(unsafe.Offsetof(frameInfo{}.pc))
	jitFrameInfoBase = int32(unsafe.Offsetof(frameInfo{}.base))
)

// The native stub indexes the frame table by shifting: 16-byte entries.
var (
	_ [0]struct{} = [unsafe.Sizeof(frameInfo{}) - 16]struct{}{}
	_ [0]struct{} = [16 - unsafe.Sizeof(frameInfo{})]struct{}{}
)

// The object2 pool's fields lie as the object4 pool's do: a template
// that picks the pool at run time (jcNewThis) addresses either from a
// base of Ctx or Ctx + jitCtxPool2 - jitCtxPool.
var (
	_ [0]struct{} = [unsafe.Offsetof(jitCtx{}.pool2Idx) - unsafe.Offsetof(jitCtx{}.pool2) - (unsafe.Offsetof(jitCtx{}.poolIdx) - unsafe.Offsetof(jitCtx{}.pool))]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(jitCtx{}.pool2Len) - unsafe.Offsetof(jitCtx{}.pool2) - (unsafe.Offsetof(jitCtx{}.poolLen) - unsafe.Offsetof(jitCtx{}.pool))]struct{}{}
)

// poolEmpty reports whether either of the allocation pool's two parts
// has no object left (or the session has not taken a pool yet).
func (ctx *jitCtx) poolEmpty() bool {
	return ctx.poolIdx >= ctx.poolLen || ctx.pool2Idx >= ctx.pool2Len
}

// jit_amd64.s and jit_arm64.s hard-code these.
var (
	_ [0]struct{} = [jitCtxBase - 16]struct{}{}
	_ [0]struct{} = [jitCtxFrame - 24]struct{}{}
	_ [0]struct{} = [jitCtxRec - 32]struct{}{}
)

// Exit reasons (jitCtx.exit).
const (
	jitExitNone    = iota
	jitExitReturn  // the session's first frame returned: the result is in frames[0]
	jitExitOp      // run the site's instruction in Go (jitStep), continue at the native code of the pc it returns
	jitExitHelper  // call the site's helper (jitHelper), continue at the site's resume label
	jitExitCall    // make the site's call (Call, New) in Go, continue at the next instruction
	jitExitFuel    // the fuel ran out at an entry or a back edge, or an interrupt is pending: refill, poll, continue at the site's resume
	jitExitEntry   // a callee's entry refused a native call (no room, the depth limit, another realm, unbound caches): the caller's Call runs in Go
	jitExitPool    // the allocation pool is empty: refill, continue at the site's resume (the template retries)
	jitExitRegion  // a D region's side exit: the exit word is in ctx.exitPC
	jitExitEnv     // a natively entered frame has captured bindings: Go makes its environment, native code continues at the body
	jitExitCtor    // a native New: Go makes the constructor's this into R[A+1] (constructThis), native code continues at the call
	jitExitCtorEnd // a native New's constructor returned: Go records the object's room (noteCtorSlots), native code continues after the New
	jitExitLight   // a light helper (jitLight), run without publishing the frames; when it declines, the site's full exit (jitSite.full)
	jitExitNative  // a Call of a builtin whose call the code's native stub published (jcNativeStub): Go makes it (jitNatives), continue at the next instruction
	jitExitCount
)

// The frame record (jitRec*): 64 bytes per native frame, four Values in
// the session's frame array, in a stack that grows down from the array's
// end while the registers grow up from its start (a callee's window
// starts at its call's hb, bytecode.CallOverlap, or past the caller's
// registers). jitCtx.rec is the running frame's record. Pointer words
// hold real pointers or nil, as in any Value, so the collector scans them
// with the array; native code stores into them without a barrier (stack
// memory):
//
//	+0  fn: the function object (*Object)    +8  ret: native return address into the caller
//	+16 this, pointer word                   +24 this, bits word
//	+32 env: the frame's environment (*Env)  +40 dist: bytes from the caller's base (uint32) | icBase*16 (uint32)
//	+48 code: the frame's *jitCode           +56 pc (uint32) | env depth (uint16) | dirty (byte) | kept (byte)
//
// pc is the instruction a suspended frame's call left at (the Call
// template stores it). dirty is set when the frame is entered and when a
// callee returns to it: its registers changed since the session last
// copied them for Go's readers (jitPublish). kept is the count of the
// arguments a frame of a ForwardArguments function keeps right above its
// registers in the array (as enterFrameExtra keeps them above the
// interpreter's registers; at most 255, more run interpreted), 0 for
// every other frame: the frame's Values end there. The array's last record is a
// dummy that the first frame's return writes. A frame's result slot is
// dist bytes below its registers' start minus 32: frames[0] for the first
// frame (dist 32), its call's R[A] for a native callee (dist 16*(A+2),
// bytecode.CallOverlap).
const (
	jitRecSize   = 64
	jitRecFn     = 0
	jitRecRet    = 8
	jitRecThis   = 16
	jitRecEnv    = 32
	jitRecDist   = 40
	jitRecICBase = 44
	jitRecCode   = 48
	jitRecPC     = 56
	jitRecDepth  = 60
	jitRecDirty  = 62
	jitRecKept   = 63
)

// Offsets into engine objects that templates read. internal/jit/opt's
// Layout covers the object model; these are the rest.
const (
	jitFuncData    = int32(unsafe.Sizeof(Object{}))
	jitFDCode      = jitFuncData + int32(unsafe.Offsetof(FunctionData{}.code))
	jitFDEnv       = jitFuncData + int32(unsafe.Offsetof(FunctionData{}.env))
	jitFDThis      = jitFuncData + int32(unsafe.Offsetof(FunctionData{}.thisValue))
	jitFDRealm     = jitFuncData + int32(unsafe.Offsetof(FunctionData{}.realm))
	jitFDMeta      = jitFuncData + int32(unsafe.Offsetof(FunctionData{}.meta))
	jitFDICBase    = jitFuncData + int32(unsafe.Offsetof(FunctionData{}.icBase))
	jitFDKind      = jitFuncData + int32(unsafe.Offsetof(FunctionData{}.kind))
	jitRealmGlobal = int32(unsafe.Offsetof(Realm{}.Global))
	jitRealmIntr   = int32(unsafe.Offsetof(Realm{}.Intrinsics))
	jitIntrExt     = int32(unsafe.Offsetof(Intrinsics{}.extIntrinsics))
	jitExtApply    = int32(unsafe.Offsetof(extIntrinsics{}.funcProtoApply))
	jitIntrStrProt = int32(unsafe.Offsetof(Intrinsics{}.StringPrototype))
	jitRealmLazy   = int32(unsafe.Offsetof(Realm{}.lazy))
	jitEnvParent   = int32(unsafe.Offsetof(Env{}.parent))
	jitEnvSlots    = int32(unsafe.Sizeof(Value{})) // the slots follow the header (Env.slots)
	jitICSize      = int32(unsafe.Sizeof(ICEntry{}))
	jitMetaConsts  = int32(unsafe.Offsetof(funcMeta{}.consts)) // the slice's data pointer
	jitObjClass    = int32(unsafe.Offsetof(Object{}.class))
	jitObjSlotsLen = int32(unsafe.Offsetof(Object{}.slots)) + int32(unsafe.Sizeof(uintptr(0)))
	jitFDCtorSlots = jitFuncData + int32(unsafe.Offsetof(FunctionData{}.ctorSlots))
	jitBCKind      = int32(unsafe.Offsetof(bytecode.Function{}.Kind))
	jitStrLen      = int32(unsafe.Offsetof(String{}.n))
	jitStrHash     = int32(unsafe.Offsetof(String{}.hash))
	jitStrAtom     = int32(unsafe.Offsetof(String{}.atom))
)

var (
	_ [0]struct{} = [unsafe.Sizeof(FunctionData{}.ctorSlots) - 1]struct{}{}
	_ [0]struct{} = [unsafe.Sizeof(bytecode.Function{}.Kind) - 1]struct{}{}
	_ [0]struct{} = [unsafe.Sizeof(String{}.n) + unsafe.Sizeof(String{}.hash) + unsafe.Sizeof(String{}.atom) - 12]struct{}{}
)
