//go:build !moejsregcheck

//go:generate go run ../internal/gen/regcheck

package engine

import (
	"math"

	"github.com/MoeForge/moejs/bytecode"
)

// callValue calls fn with this and args (which may alias the register
// stack). Bytecode callees enter a new frame directly; natives are invoked
// in place. The frame of an ordinary call (every parameter passed, no rest
// parameter, arguments object or captured binding, room in the register
// stack and frame table, its inline caches bound, a function of this
// realm, no interrupt pending) is set up here, one call fewer per
// JavaScript call; enterFrame takes the others.
//
// It is linked right before callAt and run, as this file declares the
// three first: they are a JavaScript call loop's hot code, and the
// decoded-uop cache holds them only at some distances between them modulo
// 1 KiB (on the gate machine a JS-to-JS call loop ran 4-6 % slower at 5 of
// the 16 distances a 64-byte function alignment allows). Next to each
// other, their own sizes set the distance, and code added elsewhere in the
// package cannot move one against the other.
func (r *Realm) callValue(fn Value, this Value, args []Value) (Value, error) {
	if !fn.IsObject() || fn.AsObject().class != ClassFunction {
		if IsCallable(fn) { // a callable proxy
			return r.CallObject(fn.AsObject(), this, args)
		}
		return Undefined(), r.calleeError(fn, "is not a function")
	}
	o := fn.AsObject()
	fd := o.funcData()
	if r.callDepth >= MaxCallDepth {
		return Undefined(), r.RangeError("Maximum call stack size exceeded")
	}
	r.callDepth++
	var (
		res Value
		err error
	)
	switch fd.kind {
	case FuncBytecode:
		code := fd.code
		st := &r.interp
		base := st.sp
		top := base + int(code.NumRegs)
		np := int(code.NumParams)
		fi := st.nframes
		// The flag is read before the test so that the test is a chain of
		// compares and branches: as its second operand, the atomic load made
		// the compiler build the condition as a bool and jump to the test.
		pending := r.interruptFlag.Load()
		if !fd.plain || pending != 0 || fd.icBase == icUnbound || fd.realm != r || top > len(st.stack) || len(args) < np || fi == len(st.frames) {
			res, err = r.enterFrame(o, fd, this, args)
			break
		}
		win := st.stack[base:top:top]
		dst, src := win[:np], args[:np]
		for i := range src {
			dst[i] = src[i]
		}
		if code.Kind == bytecode.KindArrow {
			this = fd.thisValue
		}
		st.frames[fi] = frameInfo{fn: o, base: uint32(base)}
		st.nframes = fi + 1
		st.sp = top
		res, err = r.run(fi, fd, base, fd.env, this, o)
		st.sp = base
		st.nframes = fi
	case FuncNative:
		res, err = fd.nat().native(r, this, args)
		if r.interruptFlag.Load() == flagMeasure && err == nil {
			err = r.measureAfterCall(res)
		}
	default:
		res, err = r.callOther(fd, this, args)
	}
	r.callDepth--
	return res, err
}

// callAt is callValue for run's Call w, whose arguments are the argc =
// B registers from the stack's hb. A call the compiler marked
// bytecode.CallOverlap starts the frame of a bytecode callee at hb, with
// its parameters the arguments where they are: the registers from hb up
// are dead in the caller after the call (bytecode.VerifyRegisters proves
// it), and nothing is copied. Its R[A] and R[A+1], below hb, stay as
// they are for the readers of the caller's call (callSite, holds). The
// stack pointer rises to the callee's registers only when they reach
// past it, and comes back to where it was.
//
// It is linked right before run, as this file declares it right before
// run (see callValue).
func (r *Realm) callAt(fn Value, this Value, hb int, w uint32) (Value, error) {
	argc := int(uint8(w >> 16))
	if !fn.IsObject() || fn.AsObject().class != ClassFunction {
		args := r.interp.stack[hb : hb+argc : hb+argc]
		if IsCallable(fn) { // a callable proxy
			return r.CallObject(fn.AsObject(), this, args)
		}
		return Undefined(), r.calleeError(fn, "is not a function")
	}
	o := fn.AsObject()
	fd := o.funcData()
	if r.callDepth >= MaxCallDepth {
		return Undefined(), r.RangeError("Maximum call stack size exceeded")
	}
	r.callDepth++
	var (
		res Value
		err error
	)
	st := &r.interp
	switch fd.kind {
	case FuncBytecode:
		code := fd.code
		sp := st.sp
		base := sp
		if w>>24&bytecode.CallOverlap != 0 {
			base = hb
		}
		top := base + int(code.NumRegs)
		np := int(code.NumParams)
		fi := st.nframes
		// As callValue's.
		pending := r.interruptFlag.Load()
		if !fd.plain || pending != 0 || fd.icBase == icUnbound || fd.realm != r || top > len(st.stack) || argc < np || fi == len(st.frames) {
			res, err = r.enterAt(o, fd, this, hb, argc, base)
			break
		}
		if base != hb {
			win := st.stack[base:top:top]
			dst, src := win[:np], st.stack[hb:hb+np:hb+np]
			for i := range src {
				dst[i] = src[i]
			}
		}
		if code.Kind == bytecode.KindArrow {
			this = fd.thisValue
		}
		st.frames[fi] = frameInfo{fn: o, base: uint32(base)}
		st.nframes = fi + 1
		st.sp = max(sp, top)
		res, err = r.run(fi, fd, base, fd.env, this, o)
		st.sp = sp
		st.nframes = fi
	case FuncNative:
		res, err = fd.nat().native(r, this, st.stack[hb:hb+argc:hb+argc])
		if r.interruptFlag.Load() == flagMeasure && err == nil {
			err = r.measureAfterCall(res)
		}
	default:
		res, err = r.callOther(fd, this, st.stack[hb:hb+argc:hb+argc])
	}
	r.callDepth--
	return res, err
}

// errThrown is the in-frame throw marker: the thrown value travels in the
// run loop's local instead of a heap-allocated *Exception, which is created
// only when the exception leaves the frame.
type thrownMarker struct{}

func (thrownMarker) Error() string { return "engine: thrown" }

var errThrown error = thrownMarker{}

// run executes the frame fi of fd whose registers start at base. It returns
// the function's return value or the error that escaped it. No panic/recover
// is involved on the throw path: natives return errors and the loop unwinds
// through the handler table.
//
// It indexes its registers through an array of windowRegs (window) with
// the register operands and no bounds checks; interp_run_regcheck.go is a
// copy of this file, made by go generate, whose run checks every one of
// those accesses (build tag moejsregcheck, regcheck.go).
func (r *Realm) run(fi int, fd *FunctionData, base int, env *Env, this Value, callee *Object) (Value, error) {
	st := &r.interp
	code := fd.code
	insns := codeOf(code.Code)
	consts := fd.meta.consts
	icBase := int(fd.icBase)
	if icBase+int(code.ICCount) > len(r.ic) {
		// frameEnv.ic reads the frame's entries without bounds checks,
		// and r.ic only grows while the frame runs.
		panic(errICOutside)
	}
	regs := st.window(base)
	// A call starts at 0, a resumed generator at its saved pc with the
	// environment depth in the high byte (generator.go).
	pc := int(st.frames[fi].pc)
	// The environment and its depth stay in memory: as registers carried
	// around the loop they would be spilled at every dispatch. So do the
	// frame's other values that the loop reads. The register allocator
	// starts the loop with the registers the code above ends with, and
	// reloads every value they hold on every back edge, after each
	// instruction, even where the dispatch overwrites it before any use.
	// The loads above come first and no field leaves a gap, so the stores
	// below cover the record and its zeroing is dropped as dead.
	ev := &frameEnv{
		env:    env,
		depth:  pc >> genDepthShift,
		fi:     fi,
		fd:     fd,
		consts: consts,
		icBase: icBase,
		this:   this,
		callee: callee,
	}
	pc &= 1<<genDepthShift - 1
	// A case that finishes its instruction continues the loop; only one
	// that may have failed reaches the err check after the switch. err and
	// thrown live for one instruction: carried around the loop, every case
	// would reload them for that check and the back-edge store them again.
	// For the same reason the fast paths make no calls where they can
	// avoid one: a value live across any call is spilled at every dispatch.
	// A case keeps no part of its instruction across a call either: it
	// hands the callee what it needs of w, or it reads w again from the
	// code at the frame's pc, which it stored before the call.
	//
	// The frame's pc in the frame table is stored only before what can
	// read it: the unwinding below (handler lookup, frameOp), and calls
	// that can run JavaScript, throw, capture the stack or charge memory
	// (a measurement past the limit reads the innermost frame's
	// instruction, memlive.go holds). Each case stores it before such a
	// call, and Throw before its unwinding; what no reader can see
	// between two stores keeps the store off every other instruction.
	for {
		var (
			err    error
			thrown Value
			w      uint32
		)
		// The window again, as a value the compiler knows is not nil: the
		// one the loop carries comes from itself on most back edges, which
		// the compiler cannot prove non-nil, and every case's first access
		// of a register would check it (nonNilWindow).
		regs = nonNilWindow(regs)
		ipc := pc
		// pc starts an instruction (codeWords). The increment on the
		// line of the read lends the inlined read its position: alone,
		// the read leaves its inline mark, a NOP every dispatch runs.
		w, pc = insns.at(pc), pc+1
		a := int(uint8(w >> 8))
		switch bytecode.Op(w) {
		// --- loads and moves ---
		case bytecode.LoadConst:
			regs[a] = ev.consts[w>>16]
			continue
		case bytecode.LoadInt:
			regs[a] = IntValue(int(int16(w >> 16)))
			continue
		case bytecode.LoadUndef:
			regs[a].setScalar(Undefined())
			continue
		case bytecode.LoadNull:
			regs[a] = Null()
			continue
		case bytecode.LoadTrue:
			regs[a] = True()
			continue
		case bytecode.LoadFalse:
			regs[a] = False()
			continue
		case bytecode.LoadThis:
			regs[a] = ev.this
			continue
		case bytecode.LoadCallee:
			regs[a] = ObjectValue(ev.callee)
			continue
		case bytecode.CoerceThis:
			// A sloppy function's this that is an object already, as a
			// method call's is, stays as it is; frameOp substitutes the
			// global object for undefined and null and boxes a primitive.
			// R[A] takes it, as LoadThis's register.
			if ev.this.IsObject() {
				regs[a] = ev.this
				continue
			}
			st.storePC(ev.fi, ipc)
			err = errFrameOp
		case bytecode.Move:
			regs[a] = regs[uint8(w>>16)]
			continue
		case bytecode.UndefRange:
			// R[A .. A+B-1], below NumRegs (the verifier), so a+i is
			// below 256 and its uint8 indexes the register without a
			// check. A long run is a frame's vars at its start: copying
			// a block of undefined values over it costs a call and a
			// few instructions for every 32 registers instead of a loop
			// iteration for each (undefRegs).
			n := int(uint8(w >> 16))
			if n > undefLoopMax {
				undefRegs(st.stack[base+a : base+a+n])
				continue
			}
			u := Undefined()
			for i := range n {
				regs[uint8(a+i)].setScalar(u)
			}
			continue

		// --- closure environments ---
		case bytecode.GetEnv:
			// The compiler's of depth 3 and more; any depth is valid.
			regs[a] = *ev.env.getSlotAt(w)
			continue
		case bytecode.GetEnv0:
			// GetEnv of depth 0, 1 and 2 without the walk, whose exit
			// branch, taken after a number of steps that changes from one
			// read to the next, is one more for the predictor to learn,
			// and whose loop, inlined, and the read after it are laid out
			// at the end of run: a read through them jumps out of its case
			// and back.
			regs[a] = ev.env.slots()[uint8(w>>24)]
			continue
		case bytecode.GetEnv1:
			regs[a] = ev.env.parent.slots()[uint8(w>>24)]
			continue
		case bytecode.GetEnv2:
			regs[a] = ev.env.parent.parent.slots()[uint8(w>>24)]
			continue
		case bytecode.SetEnv:
			// Depth 0 writes and continues on its own: up's loop, inlined,
			// and the write after it are laid out at the end of run, and
			// a write of depth 0 that joined them there would jump out of
			// its case and back.
			if uint8(w>>16) != 0 {
				*ev.env.slotAt(w) = regs[a]
				continue
			}
			ev.env.slots()[uint8(w>>24)] = regs[a]
			continue
		case bytecode.PushEnv:
			ev.env = newEnvSized(ev.env, int(w>>16))
			ev.depth++
			continue
		case bytecode.PopEnv:
			ev.env = ev.env.parent
			ev.depth--
			continue
		case bytecode.CopyEnv:
			ne := newEnvBlock(ev.env.parent, ev.env.n)
			copy(ne.slots(), ev.env.slots())
			ev.env = ne
			continue

		// --- globals ---
		case bytecode.GetGlobal, bytecode.GetGlobalOrUndef:
			// The X word, inside the code (codeWords), read on the line of
			// the increment as the dispatch reads its word.
			var x uint32
			x, pc = insns.at(pc), pc+1
			g := r.Global
			e := ev.ic(r, int(x>>16)) // below ICCount, in r.ic (frameEnv.ic)
			if g.shape == e.Shape && r.protoEpoch == e.Epoch {
				if icCensus {
					censusHit(ev.fd.code, bytecode.Op(w), x, ipc, g.shape)
				}
				if e.Near() { // ICEntry.HolderNear
					regs[a] = e.HolderNear(g).slots[e.Slot()]
					continue
				}
				regs[a] = e.Holder(g).slots[e.Slot()]
				continue
			}
			if icCensus {
				censusMiss(ev.fd.code, bytecode.Op(w), x, ipc, e, g.shape)
			}
			var v Value
			st.storePC(ev.fi, ipc)
			v, err = r.getGlobalSlow(ev.fd.meta.keys[uint16(x)], e, bytecode.Op(w) == bytecode.GetGlobalOrUndef)
			regs = st.window(base)
			if err == nil {
				regs[a] = v
			}
		case bytecode.SetGlobal:
			var x uint32
			x, pc = insns.at(pc), pc+1 // the X word, inside the code (codeWords)
			g := r.Global
			e := ev.ic(r, int(x>>16)) // below ICCount, in r.ic (frameEnv.ic)
			if g.shape == e.Shape && r.protoEpoch == e.Epoch {
				if icCensus {
					censusHit(ev.fd.code, bytecode.Op(w), x, ipc, g.shape)
				}
				g.slots[e.Slot()] = regs[a]
				continue
			}
			if icCensus {
				censusMiss(ev.fd.code, bytecode.Op(w), x, ipc, e, g.shape)
			}
			st.storePC(ev.fi, ipc)
			err = r.setGlobalSlow(ev.fd.meta.keys[uint16(x)], regs[a], e)
			regs = st.window(base)

		// --- properties ---
		case bytecode.GetProp:
			var x uint32
			x, pc = insns.at(pc), pc+1 // the X word, inside the code (codeWords)
			v := regs[uint8(w>>16)]
			if v.IsObject() {
				o := v.AsObject()
				e := ev.ic(r, int(x>>16)) // below ICCount, in r.ic (frameEnv.ic)
				if o.shape == e.Shape && r.protoEpoch == e.Epoch {
					if icCensus {
						censusHit(ev.fd.code, bytecode.Op(w), x, ipc, o.shape)
					}
					if e.Near() { // ICEntry.HolderNear
						regs[a] = e.HolderNear(o).slots[e.Slot()]
						continue
					}
					regs[a] = e.Holder(o).slots[e.Slot()]
					continue
				}
				if icCensus {
					censusMiss(ev.fd.code, bytecode.Op(w), x, ipc, e, o.shape)
				}
				var res Value
				st.storePC(ev.fi, ipc)
				res, err = r.getPropSlow(o, v, ev.fd.meta.keys[uint16(x)], e)
				regs = st.window(base)
				if err == nil {
					regs[a] = res
				}
				break
			}
			if v.IsString() {
				// Methods of string primitives resolve on String.prototype;
				// the entry caches that lookup keyed by the prototype's shape.
				sp := r.StringPrototype
				e := ev.ic(r, int(x>>16)) // below ICCount, in r.ic (frameEnv.ic)
				if sp.shape == e.Shape && r.protoEpoch == e.Epoch {
					if icCensus {
						censusHit(ev.fd.code, bytecode.Op(w), x, ipc, sp.shape)
					}
					if e.Near() { // ICEntry.HolderNear
						regs[a] = e.HolderNear(sp).slots[e.Slot()]
						continue
					}
					regs[a] = e.Holder(sp).slots[e.Slot()]
					continue
				}
				if icCensus {
					censusMiss(ev.fd.code, bytecode.Op(w), x, ipc, e, sp.shape)
				}
			}
			goto coldX
		case bytecode.GetLen:
			var x uint32
			x, pc = insns.at(pc), pc+1 // the X word, inside the code (codeWords)
			v := regs[uint8(w>>16)]
			if v.IsObject() {
				o := v.AsObject()
				if o.class == ClassArray {
					regs[a] = Uint32Value(o.arrayLen())
					continue
				}
				e := ev.ic(r, int(x>>16)) // below ICCount, in r.ic (frameEnv.ic)
				if o.shape == e.Shape && r.protoEpoch == e.Epoch {
					if icCensus {
						censusHit(ev.fd.code, bytecode.Op(w), x, ipc, o.shape)
					}
					if e.Near() { // ICEntry.HolderNear
						regs[a] = e.HolderNear(o).slots[e.Slot()]
						continue
					}
					regs[a] = e.Holder(o).slots[e.Slot()]
					continue
				}
				if icCensus {
					censusMiss(ev.fd.code, bytecode.Op(w), x, ipc, e, o.shape)
				}
				var res Value
				st.storePC(ev.fi, ipc)
				res, err = r.getNamedSlow(o, v, lengthKey, e)
				regs = st.window(base)
				if err == nil {
					regs[a] = res
				}
				break
			}
			if v.IsString() {
				regs[a] = IntValue(v.AsString().Len())
				continue
			}
			goto coldX
		case bytecode.SetProp:
			// Sloppy code's writes (SetPropSloppyFlag) differ only past the
			// entry: the slow paths read the flag from the frame's
			// instruction (setPropSlow).
			var x uint32
			x, pc = insns.at(pc), pc+1 // the X word, inside the code (codeWords)
			t := regs[a]
			v := regs[uint8(w>>16)]
			if t.IsObject() {
				o := t.AsObject()
				e := ev.ic(r, int(x>>16)) // below ICCount, in r.ic (frameEnv.ic)
				if o.shape == e.Shape && r.protoEpoch == e.Epoch && o.flags&flagHostNode == 0 {
					if icCensus {
						censusHit(ev.fd.code, bytecode.Op(w), x, ipc, o.shape)
					}
					o.slots[e.Slot()] = v
					continue
				}
				if icCensus {
					censusMiss(ev.fd.code, bytecode.Op(w), x, ipc, e, o.shape)
				}
				// setPropSlow's store of the frame's pc comes before the
				// cached add's loads: past them, ipc would have lost its
				// register to one of them, and its spill would be at every
				// dispatch (a cached add stores it for nothing).
				st.storePC(ev.fi, ipc)
				// A cached add, as a constructor's this.x = x has it, into
				// room o has: setPropSlow's addIC without the two calls.
				// Like the store above, it trusts the entry to be for the
				// site's key: a site's entry is its own (the compiler gives
				// each instruction one, and ResolveGlobal's SetGlobalRef the
				// same name), so addIC's key check never fails on compiled
				// code.
				if s := e.Shape; s != nil && s.parent == o.shape && r.protoEpoch == e.Epoch && e.HolderDepth() == icAdd && len(o.slots) < cap(o.slots) && addsTo(o) {
					o.shape = s
					n := len(o.slots)
					o.slots = o.slots[:n+1]
					o.slots[n] = v
					continue
				}
				err = r.setPropSlow(o, ev.fd.meta.keys[uint16(x)], v, e)
				regs = st.window(base)
				break
			}
			goto coldX
		case bytecode.InstanceOf:
			// A plain function's prototype looked for on the chain
			// (instanceOfPlain): through coldOp, its call and its second
			// dispatch cost as much again.
			if res, ok := r.instanceOfPlain(regs[uint8(w>>16)], regs[uint8(w>>24)]); ok {
				regs[a] = Bool(res)
				continue
			}
			goto cold
		case bytecode.GetElem:
			// A key that is another scalar than a number reads as a NaN
			// (scalarFloat), which no integer equals. The unsigned bound
			// rejects both negative indices and those past the elements.
			o := regs[uint8(w>>16)]
			k := regs[uint8(w>>24)]
			if o.IsObject() && k.isScalar() {
				obj := o.AsObject()
				f := k.scalarFloat()
				if i := int(f); float64(i) == f && obj.bits&bitInlineElems != 0 && uint(i) < uint(obj.inlineElems().n) {
					if v := *obj.inlineElems().at(i); !v.IsHole() {
						regs[a] = v
						continue
					}
				}
				if obj.class == ClassTypedArray && k.IsNumber() {
					// What getElemSlow does first, without its call.
					ta := dataOf(obj, kindTypedArray)
					if x, ok := ta.float64At(f); ok {
						regs[a] = NumberValue(x)
						continue
					}
					regs[a] = typedArrayGetNumber(obj, f)
					continue
				}
			}
			var res Value
			st.storePC(ev.fi, ipc)
			res, err = r.getElemSlow(o, k)
			regs = st.window(base)
			if err == nil {
				regs[a] = res
			}
		case bytecode.GetElemInc:
			// Inc C C, then GetElem A B C, when the incremented number is
			// an integer. Add as a float, as Inc does, and keep that sum
			// for the write: no integer overflow check or conversion back
			// to a number after incrementing. Its own case: a fallthrough to
			// GetElem's would start that case with this one's registers,
			// and every GetElem would move its own to them first. coldOp
			// takes other keys.
			if k := regs[uint8(w>>24)]; k.isScalar() {
				f := k.scalarFloat() + 1
				if i := int(f); float64(i) == f {
					regs[uint8(w>>24)].setScalarBits(numberNotNaN(f))
					if o := regs[uint8(w>>16)]; o.IsObject() {
						if obj := o.AsObject(); obj.bits&bitInlineElems != 0 && uint(i) < uint(obj.inlineElems().n) {
							if v := *obj.inlineElems().at(i); !v.IsHole() {
								regs[a] = v
								continue
							}
						}
					}
					var res Value
					st.storePC(ev.fi, ipc)
					res, err = r.getElemSlow(regs[uint8(w>>16)], regs[uint8(w>>24)])
					regs = st.window(base)
					if err == nil {
						regs[a] = res
					}
					break
				}
			}
			goto cold
		case bytecode.SetElem:
			// Sloppy code's writes differ only past the fast paths:
			// setElemSlow reads the function's strictness. An array with
			// flagHasLazy, whose elements may be shared (bitSharedElems),
			// takes the slow path.
			o := regs[a]
			k := regs[uint8(w>>16)]
			v := regs[uint8(w>>24)]
			if o.IsObject() && k.isScalar() {
				obj := o.AsObject()
				f := k.scalarFloat()
				if i := int(f); float64(i) == f && obj.class == ClassArray && uint(i) < uint(obj.inlineElems().n) && obj.flags&(flagFrozen|flagShared|flagHasLazy|flagHostNode) == 0 {
					if p := obj.inlineElems().at(i); !p.IsHole() {
						*p = v
						continue
					}
				}
				if obj.class == ClassTypedArray && k.IsNumber() {
					// What setElemSlow does first, without its call.
					if v.IsNumber() && dataOf(obj, kindTypedArray).setFloat64(f, v.AsNumber()) {
						continue
					}
					st.storePC(ev.fi, ipc)
					err = r.typedArraySetNumber(obj, f, v)
					regs = st.window(base)
					break
				}
			}
			st.storePC(ev.fi, ipc)
			err = r.setElemSlow(o, k, v)
			regs = st.window(base)

		// --- literals ---
		case bytecode.NewObject:
			st.storePC(ev.fi, ipc)
			regs[a] = ObjectValue(r.NewObjectCap(int(w >> 16)))
			continue
		case bytecode.NewArray:
			st.storePC(ev.fi, ipc)
			regs[a] = ObjectValue(r.newArrayAt(int(w >> 16)))
			continue
		case bytecode.DefineField:
			var x uint32
			x, pc = insns.at(pc), pc+1 // the X word, inside the code (codeWords)
			// R[A] is the instance being initialized, an object: the
			// bytecode verifier proves it (bytecode.KindOperands), so run
			// reads it without a check, which would move run's register
			// allocation and the placement of its blocks and cost the
			// call path several percent.
			o := regs[a].AsObject()
			v := regs[uint8(w>>16)]
			e := ev.ic(r, int(x>>16)) // below ICCount, in r.ic (frameEnv.ic)
			if after := e.Shape; after != nil && after.parent == o.shape && o.flags&(flagIsPrototype|flagExtensible|flagDict) == flagExtensible {
				if icCensus {
					censusHit(ev.fd.code, bytecode.Op(w), x, ipc, o.shape)
				}
				o.shape = after
				o.slots = append(o.slots, v)
				continue
			}
			if icCensus {
				censusMiss(ev.fd.code, bytecode.Op(w), x, ipc, e, o.shape)
			}
			st.storePC(ev.fi, ipc)
			err = r.defineFieldSlow(o, ev.fd.meta.keys[uint16(x)], v, e)
			regs = st.window(base)
		case bytecode.ArrayPush:
			// R[A] is the array literal, which the verifier proves an
			// array as it does DefineField's instance.
			arr := regs[a].AsObject()
			st.storePC(ev.fi, ipc)
			arr.Push(r, regs[uint8(w>>16)])
			continue
		case bytecode.Closure:
			st.storePC(ev.fi, ipc)
			o, _ := r.newClosure(ev.fd.code.Children[w>>16], ev.fd.meta.children[w>>16], ev.env, ev.this)
			regs[a] = ObjectValue(o)
			continue

		// --- arithmetic ---
		// These cases, the comparisons and the property reads (and Neg,
		// Plus, BitNot, In, InstanceOf, GetPrivate and InPrivate off the
		// loop) write R[A] only once they have a result: the compiler
		// computes an assignment's value straight into the variable's
		// register when one of them is its last op (compiler/expr.go
		// lastOpWrites), and a handler that catches the op's throw must
		// find the variable's old value there (engine
		// TestAssignIntoRegisterThrows).
		//
		// The fast paths compute on any two scalars (scalarFloat) and keep
		// a result that is not a NaN, which both operands being numbers
		// gives: other scalars read as NaNs. A NaN result goes on past
		// them, where a number's NaN and the other values are told apart.
		case bytecode.Add:
			x, y := regs[uint8(w>>16)], regs[uint8(w>>24)]
			if x.isScalar() && y.isScalar() {
				if f := x.scalarFloat() + y.scalarFloat(); f == f {
					regs[a].setScalar(numberNotNaN(f))
					continue
				}
			}
			if x.IsString() && y.IsString() {
				st.storePC(ev.fi, ipc)
				err = r.concatTo(&regs[a], x.AsString(), y.AsString())
				break
			}
			var res Value
			st.storePC(ev.fi, ipc)
			res, err = r.Add(x, y)
			regs = st.window(base)
			if err == nil {
				regs[a] = res
			}
		case bytecode.Mul:
			// Apart from the other operators: no switch on the op before
			// the multiply.
			x, y := regs[uint8(w>>16)], regs[uint8(w>>24)]
			if x.isScalar() && y.isScalar() {
				if f := x.scalarFloat() * y.scalarFloat(); f == f {
					regs[a].setScalar(numberNotNaN(f))
					continue
				}
			}
			goto cold
		case bytecode.Sub, bytecode.Div, bytecode.Mod, bytecode.Exp:
			x, y := regs[uint8(w>>16)], regs[uint8(w>>24)]
			if x.isScalar() && y.isScalar() {
				if f, ok := numberOp(bytecode.Op(w), x.scalarFloat(), y.scalarFloat()); ok && f == f {
					regs[a].setScalar(numberNotNaN(f))
					continue
				}
				if x.IsNumber() && y.IsNumber() {
					regs[a].setScalar(NumberValue(numericOp(bytecode.Op(w), x.AsNumber(), y.AsNumber())))
					continue
				}
			}
			goto cold
		case bytecode.AddImm:
			x := regs[uint8(w>>16)]
			imm := float64(int8(w >> 24))
			if x.isScalar() {
				if f := x.scalarFloat() + imm; f == f {
					regs[a].setScalar(numberNotNaN(f))
					continue
				}
			}
			goto cold
		case bytecode.SubImm:
			x := regs[uint8(w>>16)]
			imm := float64(int8(w >> 24))
			if x.isScalar() {
				if f := x.scalarFloat() - imm; f == f {
					regs[a].setScalar(numberNotNaN(f))
					continue
				}
			}
			goto cold
		case bytecode.Inc:
			if x := regs[uint8(w>>16)]; x.isScalar() {
				if f := x.scalarFloat() + 1; f == f {
					regs[a].setScalar(numberNotNaN(f))
					continue
				}
			}
			goto cold
		case bytecode.Dec:
			if x := regs[uint8(w>>16)]; x.isScalar() {
				if f := x.scalarFloat() - 1; f == f {
					regs[a].setScalar(numberNotNaN(f))
					continue
				}
			}
			goto cold
		case bytecode.PostInc:
			if x := regs[uint8(w>>16)]; x.isScalar() {
				if f := x.scalarFloat() + 1; f == f {
					regs[a].setScalar(x)
					regs[uint8(w>>16)].setScalarBits(numberNotNaN(f))
					continue
				}
			}
			goto cold
		case bytecode.PostDec:
			if x := regs[uint8(w>>16)]; x.isScalar() {
				if f := x.scalarFloat() - 1; f == f {
					regs[a].setScalar(x)
					regs[uint8(w>>16)].setScalarBits(numberNotNaN(f))
					continue
				}
			}
			goto cold
		case bytecode.Not:
			if x := regs[uint8(w>>16)]; x.IsBool() {
				regs[a] = Bool(!x.AsBool())
			} else {
				regs[a] = Bool(!ToBoolean(x))
			}
			continue
		case bytecode.ToStr:
			x := regs[uint8(w>>16)]
			if x.IsString() {
				regs[a] = x
				continue
			}
			goto cold
		case bytecode.Concat:
			x, y := regs[uint8(w>>16)], regs[uint8(w>>24)]
			if x.IsString() && y.IsString() {
				st.storePC(ev.fi, ipc)
				err = r.concatTo(&regs[a], x.AsString(), y.AsString())
				break
			}
			goto cold
		case bytecode.TypeofIs:
			regs[a] = Bool(typeIs(regs[uint8(w>>16)], uint8(w>>24)))
			continue
		case bytecode.BitAnd, bytecode.BitOr, bytecode.BitXor, bytecode.Shl, bytecode.Shr, bytecode.UShr:
			x, y := regs[uint8(w>>16)], regs[uint8(w>>24)]
			if x.isScalar() && y.isScalar() {
				// Operands that are int32 already: ToInt32 is the identity.
				// Other scalars than numbers read as NaNs, no int32.
				fx, fy := x.scalarFloat(), y.scalarFloat()
				if ix, iy := int32(fx), int32(fy); float64(ix) == fx && float64(iy) == fy {
					regs[a].setScalar(Int64Value(bitwiseInt32(bytecode.Op(w), ix, iy)))
					continue
				}
				if x.IsNumber() && y.IsNumber() {
					regs[a].setScalar(bitwiseOp(bytecode.Op(w), fx, fy))
					continue
				}
			}
			goto cold

		// --- comparison ---
		case bytecode.StrictEq, bytecode.StrictNe:
			// Numbers by value, other values by identity; strings and
			// BigInts with different storage compare by content.
			x, y := regs[uint8(w>>16)], regs[uint8(w>>24)]
			var eq bool
			if x.IsNumber() && y.IsNumber() {
				eq = x.AsNumber() == y.AsNumber()
			} else if x.bits != y.bits || x.ptr == y.ptr {
				eq = x.bits == y.bits
			} else {
				regs[a] = Bool(sameIs(x, y, bytecode.Op(w) == bytecode.StrictEq))
				continue
			}
			regs[a] = Bool(eq == (bytecode.Op(w) == bytecode.StrictEq))
			continue
		case bytecode.Eq, bytecode.Ne:
			// Two numbers, a value and itself, and two strings, BigInts or
			// objects compare as StrictEq's operands do; coldOp converts
			// the rest (LooseEquals).
			x, y := regs[uint8(w>>16)], regs[uint8(w>>24)]
			var eq bool
			if x.IsNumber() && y.IsNumber() {
				eq = x.AsNumber() == y.AsNumber()
			} else if x.bits != y.bits || x.ptr == nil || y.ptr == nil {
				if x.bits != y.bits || x.ptr != y.ptr {
					goto cold
				}
				eq = true
			} else {
				regs[a] = Bool(sameIs(x, y, bytecode.Op(w) == bytecode.Eq))
				continue
			}
			regs[a] = Bool(eq == (bytecode.Op(w) == bytecode.Eq))
			continue
		case bytecode.Lt, bytecode.Le, bytecode.Gt, bytecode.Ge:
			// On scalars: a comparison that holds has two numbers, one
			// that does not may have a NaN, which coldOp tells from
			// another value.
			x, y := regs[uint8(w>>16)], regs[uint8(w>>24)]
			if x.isScalar() && y.isScalar() {
				fx, fy := x.scalarFloat(), y.scalarFloat()
				if res := compareNumbers(bytecode.Op(w), fx, fy); res || fx == fx && fy == fy {
					regs[a] = Bool(res)
					continue
				}
			}
			goto cold

		// --- control flow ---
		case bytecode.Jmp:
			off := int(int16(w >> 16))
			if off < 0 && r.interruptFlag.Load() < 0 {
				return Undefined(), r.interruptError()
			}
			pc += off
			continue
		case bytecode.JmpT, bytecode.JmpF:
			v := regs[a]
			t := v.IsTrue()
			if !t && !v.IsFalse() {
				switch {
				case v.isScalar():
					// A number but 0 and NaN is true; undefined and null,
					// whose payloads are NaNs, are false (ToBoolean).
					f := v.scalarFloat()
					t = f != 0 && f == f
				case v.IsObject():
					t = true
				default:
					pc = jumpIfBoolean(v, w, pc)
					continue
				}
			}
			if t == (bytecode.Op(w) == bytecode.JmpT) {
				pc += int(int16(w >> 16))
			}
			continue
		case bytecode.JmpNullish:
			if regs[a].IsNullish() {
				pc += int(int16(w >> 16))
			}
			continue
		case bytecode.JmpNotNullish:
			if !regs[a].IsNullish() {
				pc += int(int16(w >> 16))
			}
			continue
		case bytecode.JmpNotUndef:
			if !regs[a].IsUndefined() {
				pc += int(int16(w >> 16))
			}
			continue
		case bytecode.JmpLt, bytecode.JmpLe, bytecode.JmpGt, bytecode.JmpGe, bytecode.JmpNLt, bytecode.JmpNLe, bytecode.JmpNGt, bytecode.JmpNGe:
			// Lt .. Ge of R[A] and R[X] deciding the jump: the first four
			// jump when it holds, the N forms when it does not (NaN).
			k := bytecode.Op(w) - bytecode.JmpLt
			// As Lt's, on scalars. A loop's bound that closures share is
			// read here rather than by a GetEnv before (EnvOperand, whose
			// X word's low byte names A for the register read).
			xw := insns.at(pc) // X, inside the code (codeWords)
			x, y := regs[a], regs[uint8(xw)]
			if xw >= bytecode.EnvOperand {
				y = ev.env.slots()[uint8(xw>>8)]
			}
			if !x.isScalar() || !y.isScalar() {
				goto cold
			}
			fx, fy := x.scalarFloat(), y.scalarFloat()
			res := compareNumbers(bytecode.Lt+k&3, fx, fy)
			if !res && (fx != fx || fy != fy) {
				goto cold
			}
			if off := int(int16(w >> 16)); off < 0 && r.interruptFlag.Load() < 0 {
				// The back edge of a rotated loop, taken or not (its exit).
				return Undefined(), r.interruptError()
			} else if res == (k < 4) {
				pc += off // relative to the X word
			} else {
				pc++
			}
			continue
		case bytecode.JmpLtI, bytecode.JmpLeI, bytecode.JmpGtI, bytecode.JmpGeI, bytecode.JmpNLtI, bytecode.JmpNLeI, bytecode.JmpNGtI, bytecode.JmpNGeI:
			// JmpLt .. JmpNGe against the integer in the X word.
			k := bytecode.Op(w) - bytecode.JmpLtI
			x, y := regs[a], int(int32(insns.at(pc))) // X, inside the code (codeWords)
			if !x.isScalar() {
				goto cold
			}
			fx := x.scalarFloat()
			res := compareNumbers(bytecode.Lt+k&3, fx, float64(y))
			if !res && fx != fx {
				goto cold
			}
			if off := int(int16(w >> 16)); off < 0 && r.interruptFlag.Load() < 0 {
				// The back edge of a rotated loop, taken or not (its exit).
				return Undefined(), r.interruptError()
			} else if res == (k < 4) {
				pc += off // relative to the X word
			} else {
				pc++
			}
			continue
		case bytecode.JmpStrictEqI, bytecode.JmpStrictNeI:
			// A value that is not a number reads as a NaN payload or a
			// denormal (its pointer tag), never as an integer.
			eq := regs[a].AsNumber() == float64(int32(insns.at(pc))) // X, inside the code (codeWords)
			if eq == (bytecode.Op(w) == bytecode.JmpStrictEqI) {
				pc += int(int16(w >> 16))
			} else {
				pc++
			}
			continue
		case bytecode.JmpTypeofIs, bytecode.JmpTypeofNot:
			pc = jumpIfType(regs[a], w, pc, insns.at(pc)) // X, inside the code (codeWords)
			continue
		case bytecode.JmpStrictEqK, bytecode.JmpStrictNeK:
			// The constant is a string, null or undefined (the verifier's
			// strictOperand): no number is equal to it.
			x, y := regs[a], ev.consts[insns.at(pc)] // X, inside the code (codeWords)
			if x.bits != y.bits || x.ptr == y.ptr {
				if (x.bits == y.bits) == (bytecode.Op(w) == bytecode.JmpStrictEqK) {
					pc += int(int16(w >> 16))
				} else {
					pc++
				}
				continue
			}
			pc = jumpIfSame(x, y, w, pc)
			continue
		case bytecode.JmpStrictEq, bytecode.JmpStrictNe:
			x, y := regs[a], regs[uint8(insns.at(pc))] // X, inside the code (codeWords)
			var eq bool
			if x.IsNumber() && y.IsNumber() {
				eq = x.AsNumber() == y.AsNumber()
			} else if x.bits != y.bits || x.ptr == y.ptr {
				eq = x.bits == y.bits
			} else {
				pc = jumpIfSame(x, y, w, pc)
				continue
			}
			if eq == (bytecode.Op(w) == bytecode.JmpStrictEq) {
				pc += int(int16(w >> 16))
			} else {
				pc++
			}
			continue

		// --- calls ---
		case bytecode.Call:
			st.storePC(ev.fi, ipc)
			if w>>24&bytecode.CallUndefThis != 0 {
				// A plain call has a copy of its own: choosing this before
				// one shared call took 5 instructions more per iteration of
				// a loop that makes no call (Micro/propGetMono).
				var res Value
				res, err = r.callAt(regs[a], Undefined(), base+a+2, w)
				regs = st.window(base)
				if err == nil {
					regs[a] = res
				}
				break
			}
			var res Value
			res, err = r.callAt(regs[a], regs[a+1], base+a+2, w)
			regs = st.window(base)
			if err == nil {
				regs[a] = res
			}
		case bytecode.New:
			var res Value
			st.storePC(ev.fi, ipc)
			res, err = r.constructAt(regs[a], base+a+2, w)
			regs = st.window(base)
			if err == nil {
				regs[a] = res
			}
		case bytecode.Ret:
			return regs[a], nil
		case bytecode.RetUndef:
			return Undefined(), nil
		case bytecode.Throw:
			st.storePC(ev.fi, ipc)
			thrown = regs[a]
			err = errThrown

		// --- iteration ---
		// Only the index fast paths run inline; iterOp takes the rest.
		case bytecode.IterInit:
			st.storePC(ev.fi, ipc) // fastIterable may materialize a host array
			if v := regs[uint8(w>>16)]; r.fastIterable(v) {
				regs[a] = v
				regs[a+1] = IntValue(0)
				continue
			}
			pc, err = r.iterOp(ev.fd, base, insns.at(int(st.frames[ev.fi].pc)), pc) // w again after the call (the loop)
			regs = st.window(base)
		case bytecode.IterNext:
			if it, pos := regs[a], regs[a+1]; it.IsObject() && pos.IsNumber() { // array fast mode
				o := it.AsObject()
				if i := int(pos.AsNumber()); uint(i) < uint(o.arrayLen()) && uint(i) < uint(o.inlineElems().n) { // aux is zero without inline elements
					if v := *o.inlineElems().at(i); !v.IsHole() {
						regs[a+1].setScalarBits(IntValue(i + 1))
						regs[a+2] = v
						continue
					}
				}
			}
			st.storePC(ev.fi, ipc)
			pc, err = r.iterNext(ev.fd, base, w, pc)
			regs = st.window(base)
		case bytecode.IterValue, bytecode.IterRest, bytecode.IterClose:
			st.storePC(ev.fi, ipc)
			pc, err = r.iterOp(ev.fd, base, w, pc)
			regs = st.window(base)
		case bytecode.ForInNext:
			// The record's key list and index are an object and an
			// index, which the verifier proves as it does DefineField's
			// instance (forInNext).
			st.storePC(ev.fi, ipc)
			if forInNext(&regs[a+3], &regs[a], &regs[a+1], regs[a+2]) {
				continue
			}
			pc = forInDone(insns, int(st.frames[ev.fi].pc)) // w again after the call, from the frame's pc (the loop)
			continue
		case bytecode.ArgsLen, bytecode.ArgsGet:
			// R[B] holds the count of the arguments the frame keeps above
			// its registers until an op creates the arguments object
			// (bytecode.Function.ForwardArguments). coldOp reads the
			// object, and any key but an index below the count.
			if n := regs[uint8(w>>16)]; n.IsNumber() {
				if bytecode.Op(w) == bytecode.ArgsLen {
					regs[a] = n
					continue
				}
				if k := regs[uint8(w>>24)]; k.IsNumber() {
					f := k.AsNumber()
					if i := int(f); float64(i) == f && i >= 0 && f < n.AsNumber() {
						if j := base + int(ev.fd.code.NumRegs) + i; j < st.sp {
							regs[a] = st.stack[j]
							pc++
							continue
						}
					}
				}
			}
			goto cold
		case bytecode.GetElemRef:
			// GetElem whose key stays in R[C] for the SetElem of a compound
			// assignment or update. A dense element read needs no
			// conversion; coldOp reads any other. The read continues the
			// loop (err is nil): a break to the code after the switch
			// changes the register allocation of every case's back-edge.
			k := regs[uint8(insns.at(pc))] // X, inside the code (codeWords)
			if o := regs[uint8(w>>16)]; o.IsObject() && k.IsNumber() {
				obj := o.AsObject()
				f := k.AsNumber()
				if i := int(f); float64(i) == f && i >= 0 && obj.bits&bitInlineElems != 0 && i < int(obj.inlineElems().n) {
					if v := *obj.inlineElems().at(i); !v.IsHole() {
						regs[uint8(w>>24)] = k
						regs[a] = v
						pc++
						continue
					}
				}
			}
			fallthrough
		case 0xff:
			// 0xff is no opcode. Its case makes the switch's jump table
			// span every byte value, so the dispatch indexes it with no
			// range check, whose compare and branch every instruction
			// would execute.
			fallthrough
		default:
			goto cold
		}

		if err == nil {
			continue
		}
		goto unwind
	coldX:
		// A case that has read its X word: pc is past it, a value of the
		// case's own that a decrement on the way to coldOp leaves in the
		// case's first block. In each, a decrement before the goto would
		// leave pc as the dispatch's next pc, and the case's fast path
		// would compute pc from ipc after its calls, so that ipc is
		// spilled at every dispatch.
		pc-- // coldOp reads the X word again
	cold:
		// The ops of the default case, and what the cases of other ops
		// leave to coldOp (an Inc of a value that is not a number, a
		// comparison of strings, a miss of a global's cache): one call for
		// all of them, where each case's own would cost run IR nodes
		// (TestRunIsNotBig). coldOp stores the frame's pc: ipc kept for
		// this block, which many cases reach, is spilled at every dispatch.
		// The instruction is read again from the code, so that no case
		// keeps a copy of w for this block next to the one it shifts.
		w = insns.at(pc - 1) // the instruction's first word, inside the code (codeWords)
		pc, err = r.coldOp(ev.fd, base, ev.env, w, pc) // rare ops, then class ops (interp_cold.go)
		regs = st.window(base)
		if err == nil {
			continue
		}
	unwind:
		// --- unwinding ---
		if err != errThrown {
			var res Value
			var done bool
			if res, thrown, err, done = r.unwound(ev, base, pc, err); done {
				return res, err
			}
			if err == nil {
				continue // CoerceThis (frameOp)
			}
		}
		h := findHandler(ev.fd.code.Handlers, st.frames[ev.fi].pc)
		if h == nil {
			return Undefined(), uncaught(err, thrown)
		}
		for ev.depth > int(h.StackDepth) {
			ev.env = ev.env.parent
			ev.depth--
		}
		regs = st.window(base)
		if h.Kind == bytecode.HandlerCatch {
			regs[h.Reg] = thrown
		} else {
			regs[h.Reg] = IntValue(1)
			regs[h.Reg+1] = thrown
		}
		pc = int(h.Handler)
	}
}

// unwound takes apart err, an error other than errThrown that an
// instruction of the frame ev failed with (pc is the next one's). It
// returns the value a handler of the frame catches, with the error run
// returns when none does; or done, with what run returns: an interrupt, a
// generator's suspension, or the frame's rerun after a frame operation. A
// frame operation that completed returns no error, and the frame goes on.
//
// It is apart from run because only a failed instruction reaches it: the
// compiler counts a function of more than 5000 nodes as big and inlines
// into it no callee that costs more than 20 (NumberValue,
// compareNumbers, numberOp, findHandler), and run is near that size.
func (r *Realm) unwound(ev *frameEnv, base, pc int, err error) (res, thrown Value, _ error, done bool) {
	switch e := err.(type) {
	case *InterruptedError:
		return Undefined(), Value{}, err, true
	case *Exception:
		return Value{}, e.Value, err, false
	case *genFrame:
		return e.suspend(ev.env, ev.depth), Value{}, nil, true // a generator suspends
	case frameOpMarker: // CoerceThis, CallEval (sloppy.go)
		st := &r.interp
		top := base + int(ev.fd.code.NumRegs)
		// The frame record's pc starts the instruction (codeWords).
		coerced, err := r.frameOp(codeOf(ev.fd.code.Code).at(int(st.frames[ev.fi].pc)), ev.fd.code, st.stack[base:top:top], ev.env, ev.this)
		if err == errFrameOp {
			// The loop never assigns this (a loop-carried this slows
			// every instruction) and does not reload regs and fr after
			// a direct eval: the frame reruns from the next
			// instruction, as a generator resumes.
			st.frames[ev.fi].pc = uint32(pc | ev.depth<<genDepthShift)
			res, err = r.run(ev.fi, ev.fd, base, ev.env, coerced, ev.callee)
			return res, Value{}, err, true
		}
		if err == nil {
			return Value{}, Value{}, nil, false
		}
		// A direct eval's error.
		v, ok := r.thrownValue(err)
		if !ok {
			return Undefined(), Value{}, err, true // an interrupt
		}
		return Value{}, v, err, false
	}
	return Value{}, r.hostErrorValue(err), err, false
}

// uncaught is the error run returns when no handler of the frame catches
// thrown, which the instruction threw (errThrown) or err carries.
func uncaught(err error, thrown Value) error {
	if _, ok := err.(*Exception); ok {
		return err
	}
	return &Exception{Value: thrown}
}

// getElemRef is GetElemRef off run's dense element read. GetValue
// converts an object key once, after ToObject of the base, so a nullish
// base keeps it and getElemSlow throws the TypeError. It returns the key
// for PutValue.
func (r *Realm) getElemRef(o, k Value) (Value, Value, error) {
	if k.IsObject() && !o.IsNullish() {
		key, err := r.ToPropertyKey(k)
		if err != nil {
			return k, Undefined(), err
		}
		k = key.Value()
	}
	res, err := r.getElemSlow(o, k)
	return k, res, err
}

// frameEnv is the environment of a running frame and the number of
// PushEnv scopes above the one it started with, and the values of the
// frame that run's loop reads from memory.
type frameEnv struct {
	env    *Env
	depth  int
	fi     int
	fd     *FunctionData
	consts []Value
	icBase int // fd.icBase, widened so that the record has no padding (run)
	this   Value
	callee *Object
}

// findHandler returns the innermost handler row covering pc, or nil.
func findHandler(handlers []bytecode.Handler, pc uint32) *bytecode.Handler {
	for i := range handlers {
		h := &handlers[i]
		if pc >= h.Start && pc < h.End {
			return h
		}
	}
	return nil
}

// typeIs reports whether v's typeof category is t, a bytecode.TypeNames
// index. TypeofIs hands it t rather than compare with the category it
// returns: run's loop keeps no part of an instruction across a call.
//
//go:noinline
func typeIs(v Value, t uint8) bool {
	k := uint8(bytecode.TypeUndefined)
	switch v.Type() {
	case TypeNull:
		k = bytecode.TypeObject
	case TypeBoolean:
		k = bytecode.TypeBoolean
	case TypeNumber:
		k = bytecode.TypeNumber
	case TypeString:
		k = bytecode.TypeString
	case TypeSymbol:
		k = bytecode.TypeSymbol
	case TypeBigInt:
		k = bytecode.TypeBigInt
	case TypeObject:
		k = bytecode.TypeObject
		if v.AsObject().IsCallable() {
			k = bytecode.TypeFunction
		}
	}
	return k == t
}

// sameIs is StrictEq of two strings or BigInts with different storage
// (sameNonNumber): whether their sameness is want. jumpIfSame is
// JmpStrictEq or JmpStrictEqK of them (or the Ne forms), jumpIfBoolean JmpT
// or JmpF of a value that is no boolean, and jumpIfType JmpTypeofIs or
// JmpTypeofNot of v against the type t: they return the next pc, pc being
// the instruction's own plus one. run's loop hands them what they need of
// the instruction rather than keep it across the call.
//
//go:noinline
func sameIs(x, y Value, want bool) bool { return sameNonNumber(x, y) == want }

//go:noinline
func jumpIfSame(x, y Value, w uint32, pc int) int {
	if op := bytecode.Op(w); sameNonNumber(x, y) == (op == bytecode.JmpStrictEq || op == bytecode.JmpStrictEqK) {
		return pc + int(int16(w>>16)) // relative to the X word
	}
	return pc + 1
}

//go:noinline
func jumpIfType(v Value, w uint32, pc int, t uint32) int {
	if typeIs(v, uint8(t)) == (bytecode.Op(w) == bytecode.JmpTypeofIs) {
		return pc + int(int16(w>>16)) // relative to the X word
	}
	return pc + 1
}

//go:noinline
func jumpIfBoolean(v Value, w uint32, pc int) int {
	if ToBoolean(v) == (bytecode.Op(w) == bytecode.JmpT) {
		return pc + int(int16(w>>16))
	}
	return pc
}

// compareNumbers applies a relational operator (Lt .. Ge) to two numbers.
func compareNumbers(op bytecode.Op, x, y float64) bool {
	switch op {
	case bytecode.Lt:
		return x < y
	case bytecode.Le:
		return x <= y
	case bytecode.Gt:
		return x > y
	}
	return x >= y
}

// numberOp applies -, * and / to two numbers, and % when both are positive
// integers up to 2^53 (the remainder is exact in int64 and has the
// dividend's sign). It reports false for the rest, which numericOp
// computes with a call.
func numberOp(op bytecode.Op, x, y float64) (float64, bool) {
	switch op {
	case bytecode.Sub:
		return x - y, true
	case bytecode.Mul:
		return x * y, true
	case bytecode.Div:
		return x / y, true
	case bytecode.Mod:
		if x >= 1 && x <= 1<<53 && y >= 1 && y <= 1<<53 {
			if xi, yi := int64(x), int64(y); float64(xi) == x && float64(yi) == y {
				return float64(xi % yi), true
			}
		}
	}
	return 0, false
}

// numericOp applies a binary arithmetic operator to two numbers.
func numericOp(op bytecode.Op, x, y float64) float64 {
	switch op {
	case bytecode.Sub:
		return x - y
	case bytecode.Mul:
		return x * y
	case bytecode.Div:
		return x / y
	case bytecode.Mod:
		return jsMod(x, y)
	case bytecode.Exp:
		return jsPow(x, y)
	}
	return x + y
}

// jsMod implements Number::remainder. Integral operands of magnitude up to
// 2^53 take an exact int64 remainder instead of math.Mod's frexp/ldexp loop;
// a zero remainder has the dividend's sign (-7 % 7 and -0 % 3 are -0).
func jsMod(x, y float64) float64 {
	const lim = 1 << 53
	if x >= -lim && x <= lim && y >= -lim && y <= lim {
		if xi, yi := int64(x), int64(y); float64(xi) == x && float64(yi) == y && yi != 0 {
			if r := xi % yi; r != 0 {
				return float64(r)
			}
			return math.Copysign(0, x)
		}
	}
	return math.Mod(x, y)
}

// jsPow implements Number::exponentiate, which differs from math.Pow for
// |base| == 1 with an infinite exponent (NaN in JavaScript).
func jsPow(x, y float64) float64 {
	if y != y {
		return math.NaN()
	}
	if y == 0 {
		return 1
	}
	if math.IsInf(y, 0) && (x == 1 || x == -1) {
		return math.NaN()
	}
	return math.Pow(x, y)
}

// bitwiseOp applies a bitwise or shift operator to two numbers.
func bitwiseOp(op bytecode.Op, x, y float64) Value {
	return Int64Value(bitwiseInt32(op, ToInt32Float(x), ToInt32Float(y)))
}

// bitwiseInt32 applies a bitwise or shift operator to two int32 operands.
// Every result is exact as a number (>>> gives a uint32).
func bitwiseInt32(op bytecode.Op, a, b int32) int64 {
	switch op {
	case bytecode.BitAnd:
		return int64(a & b)
	case bytecode.BitOr:
		return int64(a | b)
	case bytecode.BitXor:
		return int64(a ^ b)
	case bytecode.Shl:
		return int64(a << (b & 31))
	case bytecode.Shr:
		return int64(a >> (b & 31))
	}
	return int64(uint32(a) >> (b & 31))
}
