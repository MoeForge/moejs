//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/compiler"
	"github.com/MoeForge/moejs/internal/jit/masm"
	"github.com/MoeForge/moejs/internal/jit/masm/arch"
	"github.com/MoeForge/moejs/internal/jit/masm/masmtest"
	"github.com/MoeForge/moejs/syntax"
	"github.com/stretchr/testify/require"
)

// Single-instruction differential tests of the op templates:
// each case is one instruction in a function of its own, whose operand
// registers are its parameters and which returns them all. A script
// defines mk(i), the operands of step i. Every step runs the function in
// a realm with the interpreter, and runs the instruction's template on the
// CPU in two other realms over the same native code (convention 3), with
// the same operands; the registers after it (and what they reach, through
// show) must be the same. When the template leaves through its ExitOp,
// the test does what the session does: it runs the instruction in Go,
// here by calling the function with the frame's registers; an ExitHelper
// calls the helper and continues the native code where the session would.
// This runs the templates without a session, and keeps a test that forces both outcomes of every template: each case says
// whether its steps must take the fast path, an exit, or both.
//
// Every case runs three times: once as it is, once while another
// goroutine collects without pause, so that the native code runs while
// the collector marks, and once with the context's write barrier flag
// pointing at a byte that is always set, so that every step takes the
// marking paths: values must agree all the same, and no step that stores
// a pointer into the heap (jitUnitCase.stores) may complete natively.

// jitUnitCase is one instruction and its steps.
type jitUnitCase struct {
	name    string
	op      bytecode.Op
	a, b, c uint8
	x       uint32           // the X word, for ops with one (name const 0, ic 0 by default)
	key     string           // the property name constant 0, for ops that name one
	keys    []string         // the property name constants, for NewObjectLit (instead of key)
	consts  []bytecode.Const // the constants, for NewArrayK (instead of keys)
	regs    int              // the operand registers R[0..regs-1], the function's parameters
	pre     []uint32         // instructions before it (DefineField's ToObject)
	sloppy  bool
	src     string // defines mk(i), the operands of step i
	steps   int
	hit     bool // some step must complete natively
	exit    bool // some step must leave through an exit
	helper  bool // some step must leave through an ExitHelper
	noExits bool // no step may leave
	noHits  bool // no step may complete natively
	native  int  // at least this many steps must complete natively
	// stores is 1 + the register whose value the op stores into the heap
	// (0: none): while the collector marks, a step whose value there is
	// a pointer must leave (convention 6), which the forced-marking pass
	// checks.
	stores int
	// ref, when set, is the instruction in Go for the ops the verifier
	// takes only with operands of a proven kind (ArrayPush's array,
	// ArgsLen's count): those cases have no function, and ref runs where
	// the function would (run's case on the registers).
	ref func(r *Realm, regs []Value) error
	// The allocation ops: pool is the size of each part of the JIT realms'
	// allocation pool (0: none), which refill keeps; poolMix puts an
	// object with room for two at every odd index of its object4s; memLimit gives every realm a memory
	// limit (the pool is then off: no step may complete natively);
	// allocs says every step stores pointers into a new object, so that
	// none may complete natively while the collector marks.
	pool     int
	poolMix  bool
	memLimit bool
	allocs   bool
	// prep, when set, runs in every realm before each step, on its
	// operands: what the case sets up that no instruction of the function
	// would (an inline cache entry another site's would have filled).
	prep func(u *jitUnitRealm, step int, regs []Value)
}

// jitUnitProg is the native code of one case's instruction.
type jitUnitProg struct {
	prog   *masmtest.Prog
	L      *Lower
	outOff int
	pc     int    // the instruction's pc
	w      uint32 // and first word (L has moved on past it)
}

// jitUnitLower lowers the instruction at pc of fn with its template.
func jitUnitLower(t *testing.T, fn *bytecode.Function, meta *funcMeta, pc int) *jitUnitProg {
	t.Helper()
	a := masmtest.Assembler(t)
	w := fn.Code[pc]
	L := &Lower{A: a, Code: fn, meta: meta, labels: make([]masm.Label, len(fn.Code)+1), pc: pc, w: w}
	next := L.Next()
	L.labels[next] = a.NewLabel()
	tpl := jitTemplates[bytecode.Op(w)]
	require.NotNil(t, tpl, "no template for %v", bytecode.Op(w))
	require.True(t, tpl(L), "the template of %v emitted nothing", bytecode.Op(w))
	require.NoError(t, L.err)
	// Deferred code is emitted when the whole function is, once the
	// lowering has moved on: a template that reads its instruction there
	// would read the next one's (which has no X word here: L.X panics).
	L.pc, L.w = next, fn.Code[next]
	out := a.NewLabel()
	a.Bind(L.labels[next])
	a.Bind(out)
	a.Ret()
	p := masmtest.Load(t, a)
	return &jitUnitProg{prog: p, L: L, outOff: a.LabelOffset(out), pc: pc, w: w}
}

// jitUnitRealm is one realm running a case: the interpreter's, or one
// running the template.
type jitUnitRealm struct {
	r          *Realm
	fn         *Object
	fd         *FunctionData
	ref        func(r *Realm, regs []Value) error
	mk, showFn *Object
	ctx        *jitCtx
	forceMark  bool // the context's write barrier flag reads set (jitUnitAlwaysMarking)
	pool       []*Object
	poolIdx    uint64 // the objects native code took from pool (jitCtx.poolIdx)
	pool2      []*Object
	pool2Idx   uint64 // the objects native code took from pool2 (jitCtx.pool2Idx)
}

// jitUnitAlwaysMarking is the write barrier flag of the forced-marking
// pass: always set.
var jitUnitAlwaysMarking = [8]byte{1}

func newJITUnitRealm(t *testing.T, c *jitUnitCase, code *bytecode.Function, script *bytecode.Function) *jitUnitRealm {
	t.Helper()
	r := NewRealm()
	if c.memLimit {
		r.SetMemoryLimit(1 << 40)
	}
	_, err := r.RunScript(script)
	require.NoError(t, err)
	u := &jitUnitRealm{r: r, ctx: new(jitCtx), ref: c.ref}
	if c.ref == nil {
		u.fn, u.fd = testClosure(r, code)
	}
	get := func(name string) *Object {
		v, err := r.Global.GetProp(r, InternKey(name))
		require.NoError(t, err)
		require.True(t, v.IsObject(), name)
		return v.AsObject()
	}
	u.mk, u.showFn = get("mk"), get("show")
	return u
}

// operands returns mk(i)'s array's elements as they are (holes stay holes).
func (u *jitUnitRealm) operands(t *testing.T, i, n int) []Value {
	t.Helper()
	v, err := u.r.CallObject(u.mk, Undefined(), []Value{IntValue(i)})
	require.NoError(t, err, "mk(%d)", i)
	require.True(t, v.IsObject(), "mk(%d) returns no array", i)
	els := v.AsObject().elemsReadOnly()
	require.Len(t, els, n, "mk(%d)", i)
	return append([]Value(nil), els...)
}

// show renders registers, or the error a step threw.
func (u *jitUnitRealm) show(t *testing.T, regs []Value, err error) string {
	t.Helper()
	if err != nil {
		if v, ok := u.r.thrownValue(err); ok {
			return "!" + errorDisplayString(v)
		}
		return "ERROR " + err.Error()
	}
	arr := u.r.NewArrayFromSlice(append([]Value(nil), regs...))
	s, err := u.r.CallObject(u.showFn, Undefined(), []Value{ObjectValue(arr)})
	require.NoError(t, err)
	return s.String()
}

// interp runs the instruction with the interpreter: the function's call
// (or the case's ref).
func (u *jitUnitRealm) interp(args []Value) ([]Value, error) {
	if u.ref != nil {
		regs := append([]Value(nil), args...)
		if err := u.ref(u.r, regs); err != nil {
			return nil, err
		}
		return regs, nil
	}
	v, err := u.r.CallObject(u.fn, Undefined(), args)
	if err != nil {
		return nil, err
	}
	return append([]Value(nil), v.AsObject().elemsReadOnly()...), nil
}

// jitUnitWB is the runtime's write barrier flag (jitCtx.wbFlag): the
// engine's linkname of it (jit_asm.go), as one package may name the
// runtime's symbol only once.
var jitUnitWB = &jitWriteBarrier

// jitUnitMarking reports whether the collector marks.
func jitUnitMarking() bool { return jitUnitWB.enabled }

// jitUnitCanary marks the frame slots around the registers.
var jitUnitCanary = Value{bits: 0x7FFA_0000_DEAD_BEEF}

// native runs the instruction's template on regs as the session would:
// an ExitOp runs the instruction with the interpreter (the function's
// call); an ExitHelper calls the helper and continues the native code.
// It returns the registers after it and how it went.
//
// The frame is a heap array here (a session's is on the goroutine stack,
// which the test cannot keep from moving across the call), and native code
// stores into it without a write barrier. That is sound for the collector
// because nothing a template writes there is reachable only from it: the
// operands it overwrites stay alive in regs until the run ends, and what
// it stores comes from the operands, from objects they reach, or from
// static atoms.
func (u *jitUnitRealm) native(t *testing.T, p *jitUnitProg, regs []Value) (out []Value, err error, exited, helped, marking bool) {
	t.Helper()
	defer runtime.KeepAlive(regs)
	frame := make([]Value, len(regs)+2)
	frame[0], frame[len(frame)-1] = jitUnitCanary, jitUnitCanary
	copy(frame[1:], regs)
	r, fd, ctx := u.r, u.fd, u.ctx
	if fd != nil && fd.icBase == icUnbound {
		fd.icBase = r.icBaseFor(fd.meta, fd.code.ICCount)
	}
	off := 0
	for {
		*ctx = jitCtx{}
		base := uintptr(unsafe.Pointer(&frame[1]))
		ctx.base, ctx.rec = base, base
		ctx.callGo = p.prog.Addr(p.outOff)
		ctx.wbFlag = uintptr(unsafe.Pointer(&jitUnitWB.enabled))
		if u.forceMark {
			ctx.wbFlag = uintptr(unsafe.Pointer(&jitUnitAlwaysMarking[0]))
		}
		ctx.realm = uintptr(unsafe.Pointer(r))
		if fd != nil {
			ctx.ic = uintptr(unsafe.Pointer(unsafe.SliceData(r.ic)))
			ctx.icBase = uint64(fd.icBase) * uint64(jitICSize)
			ctx.icFrame = ctx.ic + uintptr(ctx.icBase)
		}
		ctx.epoch = r.protoEpoch
		ctx.poolIdx, ctx.poolLen = u.poolIdx, uint64(len(u.pool))
		if len(u.pool) > 0 {
			ctx.pool = uintptr(unsafe.Pointer(&u.pool[0]))
		}
		ctx.pool2Idx, ctx.pool2Len = u.pool2Idx, uint64(len(u.pool2))
		if len(u.pool2) > 0 {
			ctx.pool2 = uintptr(unsafe.Pointer(&u.pool2[0]))
		}
		if lz := r.lazy; lz != nil && lz.mem != nil {
			ctx.memLim = 1
		} else {
			ctx.poolOK = 1
		}
		ctx.exit = jitExitNone
		var st masmtest.State
		st.R[masm.Frame] = uint64(base)
		st.R[masm.Ctx] = uint64(uintptr(unsafe.Pointer(ctx)))
		marking = marking || jitUnitMarking() || u.forceMark
		p.prog.RunAt(off, &st)
		runtime.KeepAlive(frame)
		runtime.KeepAlive(r)
		runtime.KeepAlive(u.pool)
		runtime.KeepAlive(u.pool2)
		u.poolIdx, u.pool2Idx = ctx.poolIdx, ctx.pool2Idx
		require.Equal(t, jitUnitCanary, frame[0], "the template wrote below the frame")
		require.Equal(t, jitUnitCanary, frame[len(frame)-1], "the template wrote past the frame")
		exit := ctx.exit
		if exit == jitExitLight {
			// The session's light exit (jitLightRun): the light helper on
			// the values when allowed, its full exit when it declines.
			s := &p.L.sites[ctx.site]
			in := jitLightWideIn{Arg: ctx.arg[0], Fn: u.fn, This: Undefined()}
			if fd != nil {
				in.ICBase = fd.icBase
				in.Env = fd.env
			}
			for i := range int(s.nregs) {
				in.In[i] = frame[1+int(s.regs[i])]
			}
			light := s.lightW
			if s.light != nil {
				// jitLightRun's values: the site's first two registers'
				// (register 0's past its count).
				light = func(r *Realm, s *jitSite, in jitLightWideIn) (Value, bool) {
					return s.light(r, s, frame[1+int(s.regs[0])], frame[1+int(s.regs[1])], in.Arg, in.ICBase)
				}
			}
			if ctx.memLim == 0 || s.noCharge {
				if v, ok := light(r, s, in); ok {
					if s.out >= 0 {
						frame[1+int(s.out)] = v
					}
					exited, helped = true, true
					off = p.prog.A.LabelOffset(s.resume)
					continue
				}
			}
			exit = uint32(s.full)
		}
		switch exit {
		case jitExitNone:
			return frame[1 : len(frame)-1], nil, exited, helped, marking
		case jitExitOp:
			res, err := u.interp(append([]Value(nil), frame[1:len(frame)-1]...))
			return res, err, true, helped, marking
		case jitExitHelper:
			s := &p.L.sites[ctx.site]
			x := &jitExit{PC: p.pc, W: p.w, FD: fd, Args: ctx.arg, outReg: [2]int16{-1, -1}}
			for i := range int(s.nregs) {
				x.In[i] = frame[1+int(s.regs[i])]
			}
			// The session runs a helper with the frame bound and its pc
			// stored, as run's slow calls find theirs (addPolySite reads
			// the frame's function, sloppyStore its instruction).
			st := &r.interp
			if st.nframes == len(st.frames) {
				r.growFrames()
			}
			fi := st.nframes
			st.frames[fi] = frameInfo{fn: u.fn, pc: uint32(p.pc), base: uint32(st.sp)}
			st.nframes = fi + 1
			err := s.helper(r, x)
			st.frames[fi], st.nframes = frameInfo{}, fi
			if err != nil {
				return nil, err, true, true, marking
			}
			for i, reg := range x.outReg {
				if reg >= 0 {
					frame[1+int(reg)] = x.out[i]
				}
			}
			exited, helped = true, true
			off = p.prog.A.LabelOffset(s.resume)
		default:
			t.Fatalf("exit %d from a template", ctx.exit)
		}
	}
}

// jitUnitCode builds the case's function: [pre] op [X] NewArray, the
// pushes of every operand register, Ret.
func jitUnitCode(c *jitUnitCase) (*bytecode.Function, int) {
	n := uint8(c.regs)
	code := append([]uint32(nil), c.pre...)
	pc := len(code)
	switch c.op.Format() {
	case bytecode.FmtAsBx:
		code = append(code, bytecode.EncodeAsBx(c.op, c.a, 0))
	default:
		code = append(code, bytecode.EncodeABC(c.op, c.a, c.b, c.c))
	}
	if c.op.ExtraWords() > 0 {
		code = append(code, c.x)
	}
	code = append(code, bytecode.EncodeABx(bytecode.NewArray, n, uint16(n)))
	for i := range n {
		code = append(code, bytecode.EncodeABC(bytecode.ArrayPush, n, i, 0))
	}
	code = append(code, bytecode.EncodeABC(bytecode.Ret, n, 0, 0))
	keys := c.keys
	if keys == nil {
		keys = []string{c.key}
		if c.key == "" {
			keys[0] = "x"
		}
	}
	consts := make([]bytecode.Const, len(keys))
	for i, k := range keys {
		consts[i] = bytecode.Const{Kind: bytecode.ConstString, Str: k, IsASCII: true, Key: true}
	}
	if c.consts != nil {
		consts = c.consts
	}
	return &bytecode.Function{
		Name: "unit", NumRegs: uint16(n) + 1, NumParams: uint16(n), Strict: !c.sloppy, ICCount: 1, Code: code,
		Consts: consts,
	}, pc
}

// refill gives the realm's pool c.pool new objects in each part (pool's
// object4s, pool2's object2s), as the session's Go side does, once
// native code has taken all of either part, but not before every third
// step, which then runs with an empty pool (the templates' pool exit).
// With c.poolMix it also refills before every fourth step, so that a head
// with too little room, which native code never takes, does not keep the
// pool's other objects from it for good.
func (u *jitUnitRealm) refill(c *jitUnitCase, step int) {
	if c.pool == 0 || step%3 == 0 || u.poolIdx < uint64(len(u.pool)) && u.pool2Idx < uint64(len(u.pool2)) && !(c.poolMix && step%4 == 1) {
		return
	}
	if u.pool == nil {
		u.pool, u.pool2 = make([]*Object, c.pool), make([]*Object, c.pool)
	}
	for k := range u.pool2 {
		x := &object2{}
		x.slots = x.buf[:0]
		u.pool2[k] = initObject(&x.Object, ClassObject, nil)
	}
	u.pool2Idx = 0
	for k := range u.pool {
		var o *Object
		if c.poolMix && k%2 == 1 {
			x := &object2{}
			o, x.slots = &x.Object, x.buf[:0]
		} else {
			x := &object4{}
			o, x.slots = &x.Object, x.buf[:0]
		}
		u.pool[k] = initObject(o, ClassObject, nil)
	}
	u.poolIdx = 0
}

// jitUnitPrelude shows a long array by its length (GetLen's array of
// length 2^32-1 would take show's walk past the test's memory).
const jitUnitPrelude = `
var __show = show;
show = function (v) { return Array.isArray(v) && v.length > 1000 ? "[length " + v.length + "]" : __show(v); };
`

// jitUnitRun runs a case: the steps once quietly, once under collection.
func jitUnitRun(t *testing.T, c *jitUnitCase) {
	code, pc := jitUnitCode(c)
	if c.ref == nil {
		require.NoError(t, bytecode.VerifyRegisters(code), c.name)
	}
	s, err := syntax.ParseScript(c.name+".js", jitOpsPrelude+jitUnitPrelude+c.src, syntax.Options{})
	require.NoError(t, err)
	script, err := compiler.CompileScript(s)
	require.NoError(t, err)
	var p *jitUnitProg
	for pass := range 3 {
		gc, forced := pass == 1, pass == 2
		ri := newJITUnitRealm(t, c, code, script)
		rj := []*jitUnitRealm{newJITUnitRealm(t, c, code, script), newJITUnitRealm(t, c, code, script)}
		for _, u := range rj {
			u.forceMark = forced
		}
		if p == nil {
			var meta *funcMeta
			if c.ref == nil {
				meta = rj[0].fd.meta
			}
			p = jitUnitLower(t, code, meta, pc)
		}
		var stop atomic.Bool
		var wg sync.WaitGroup
		if gc {
			// Under gcstoptheworld each collection marks (and at 2
			// sweeps) with the world stopped: back to back they starved
			// the steps (SetElem alone timed out at 900 s at GOMAXPROCS
			// 8, GOGC=1, gcstoptheworld=2), so the loop then pauses a
			// millisecond a turn, as TestJITBarrierStress's do. It costs
			// no coverage: with the world stopped to mark, no step's
			// native code runs while the collector marks there anyway.
			stw := strings.Contains(os.Getenv("GODEBUG"), "gcstoptheworld")
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !stop.Load() {
					runtime.GC()
					if stw {
						time.Sleep(time.Millisecond)
					}
				}
			}()
		}
		halt := func() { stop.Store(true); wg.Wait() }
		t.Cleanup(halt)
		hits, exits, helps, marked := 0, 0, 0, 0
		for i := range c.steps {
			args := ri.operands(t, i, c.regs)
			if c.prep != nil {
				c.prep(ri, i, args)
			}
			wregs, werr := ri.interp(args)
			wroom := jitUnitRoom(wregs)
			want := ri.show(t, wregs, werr)
			for k, u := range rj {
				u.refill(c, i)
				ops := u.operands(t, i, c.regs)
				if c.prep != nil {
					c.prep(u, i, ops)
				}
				regs, err, exited, helped, marking := u.native(t, p, ops)
				for q, v := range regs {
					// A template that sets an object's slots' length past
					// their room (the pool's objects) writes past the
					// object, which no shown value reveals.
					if v.IsObject() && len(v.AsObject().slots) > cap(v.AsObject().slots) {
						halt()
						t.Fatalf("%s step %d (JIT realm %d): R[%d]'s slots have length %d, room %d", c.name, i, k, q, len(v.AsObject().slots), cap(v.AsObject().slots))
					}
				}
				// The room of an object's slots is run's too: it decides
				// when and how far an add grows them (Object.growSlots),
				// which the show's adds do not reveal.
				if room := jitUnitRoom(regs); werr == nil && err == nil && room != wroom {
					halt()
					t.Fatalf("%s step %d (JIT realm %d, exited %v): slots' room %v, run's %v", c.name, i, k, exited, room, wroom)
				}
				got := u.show(t, regs, err)
				if got != want {
					halt()
					t.Fatalf("%s step %d (JIT realm %d, pass %d, exited %v): operands %s\nwant %s\ngot  %s",
						c.name, i, k, pass, exited, ri.show(t, ri.operands(t, i, c.regs), nil), want, got)
				}
				if forced && !exited && c.stores != 0 && ops[c.stores-1].ptr != nil {
					halt()
					t.Fatalf("%s step %d (JIT realm %d): stored a pointer natively while the collector marks: operands %s",
						c.name, i, k, ri.show(t, ri.operands(t, i, c.regs), nil))
				}
				if forced && !exited && c.allocs {
					halt()
					t.Fatalf("%s step %d (JIT realm %d): allocated natively while the collector marks", c.name, i, k)
				}
				if marking {
					marked++
				}
				if k == 0 {
					if exited {
						exits++
					} else {
						hits++
					}
					if helped {
						helps++
					}
				}
			}
		}
		halt()
		if gc && testing.Verbose() {
			t.Logf("%s under collection: %d of %d native runs while the collector marked", c.name, marked, 2*c.steps)
		}
		if forced && testing.Verbose() {
			t.Logf("%s forced marking: %d native, %d exits", c.name, hits, exits)
		}
		if pass == 0 {
			if testing.Verbose() {
				t.Logf("%s: %d steps, %d native, %d exits (%d helper)", c.name, c.steps, hits, exits, helps)
			}
			if c.hit {
				require.NotZero(t, hits, "%s: no step completed natively", c.name)
			}
			if c.exit {
				require.NotZero(t, exits, "%s: no step left through an exit", c.name)
			}
			if c.helper {
				require.NotZero(t, helps, "%s: no step left through an ExitHelper", c.name)
			}
			if c.noExits {
				require.Zero(t, exits, "%s: a step left through an exit", c.name)
			}
			require.GreaterOrEqual(t, hits, c.native, "%s: too few steps completed natively", c.name)
			if c.memLimit || c.noHits {
				require.Zero(t, hits, "%s: a step completed natively", c.name)
			}
		}
	}
}

func jitUnitRunAll(t *testing.T, cases []jitUnitCase) {
	if !masmtest.Supported() {
		t.Skip("no native code here")
	}
	only := os.Getenv("MOEJS_JITUNIT_ONLY")
	for i := range cases {
		c := &cases[i]
		if only != "" && !strings.Contains(c.name, only) {
			continue
		}
		t.Run(c.name, func(t *testing.T) { jitUnitRun(t, c) })
	}
}

// --- props -----------------------------------------------------------------------

const jitUnitObjs = `
var P = {x: "p1"}, Q = Object.create(P), R3 = Object.create(Q), R4 = Object.create(R3);
var d = {x: "dict"};
for (var i = 0; i < 80; i++) d["k" + i] = i;
delete d.k3;
function C() { this.x = "ctor"; }
`

var jitUnitPropsCases = []jitUnitCase{
	{name: "GetProp", op: bytecode.GetProp, a: 0, b: 1, regs: 2, steps: 200, hit: true, exit: true, src: jitUnitObjs + `
var objs = [{x: 1}, {x: 2}, {y: 0, x: 3}, Object.create(P), Object.create(Q), Object.create(R3), Object.create(R4),
  new C(), {}, [], function () {}, d, Object.create(null), {get x() { return "getter"; }},
  Object.create({get x() { return "pget"; }}), new Proxy({x: "px"}, {}), "abc", 5, true, Symbol.iterator, 7n, null, undefined,
  5e-324, 1e-323];
function mk(i) {
  if (i == 90) P.x = "p2";
  if (i == 120) Object.defineProperty(P, "x", {get: function () { return "pg"; }, configurable: true});
  if (i == 150) { delete P.x; P.x = "p3"; }
  if (i == 170) Object.setPrototypeOf(Q, {x: "newproto"});
  return [0, objs[Math.floor(i / 3) % objs.length]];
}`},
	{name: "GetProp-string", op: bytecode.GetProp, key: "charAt", a: 1, b: 1, regs: 2, steps: 120, hit: true, exit: true, src: `
var vals = ["abc", "", "été", "x".repeat(100) + "y", new String("s"), 5, {charAt: 1}, Object.create(null), null];
function mk(i) {
  if (i == 60) String.prototype.charAt = function () { return "patched"; };
  if (i == 90) delete String.prototype.charAt;
  return [0, vals[Math.floor(i / 2) % vals.length]];
}`},
	// Receivers of four shapes in turn (and strings, whose entries are
	// String.prototype's): past polyAfter misses of the case's tree the
	// site gets a polyIC, and from then on a receiver of another shape
	// than the site entry's hits the polyIC natively, so that most steps
	// complete natively (the site's entry alone would serve one in four or
	// five, about 200 of GetProp-poly's 900 steps).
	// A prototype change bumps the epoch, which empties every way's
	// validity; eight shapes in turn later make the site megamorphic.
	{name: "GetProp-poly", op: bytecode.GetProp, a: 0, b: 1, regs: 2, steps: 900, hit: true, exit: true, native: 350, src: jitUnitPolySrc + `
function mk(i) {
  if (i == 400) Pp.z = 1;
  if (i < 600) return [0, i % 5 == 4 ? "str" : polyObjs[i % 4]];
  return [0, polyObjs[i % 8]];
}`},
	{name: "GetProp-poly-proto", op: bytecode.GetProp, a: 0, b: 1, regs: 2, steps: 600, hit: true, exit: true, native: 300, src: jitUnitPolySrc + `
function mk(i) { if (i == 300) Pp.x = "changed"; return [0, protoObjs[i % 4]]; }`},
	{name: "SetProp-poly", op: bytecode.SetProp, a: 0, b: 1, stores: 2, regs: 2, steps: 900, hit: true, exit: true, native: 450, src: jitUnitPolySrc + `
function mk(i) {
  if (i == 400) Pp.z = 1;
  var v = [i, "s" + (i % 3), {o: i}, null][i % 4];
  if (i < 600) return [polyObjs[i % 4], v];
  return [polyObjs[i % 8], v];
}`},
	// Polymorphic receivers whose property is on their prototypes (depth
	// 2) or an accessor (an odd epoch, never valid): a prototype change
	// leaves the polyIC's ways of the old epoch, which native code must
	// not read (the property is shadowed after it).
	{name: "GetProp-poly-stale", op: bytecode.GetProp, a: 0, b: 1, regs: 2, steps: 900, hit: true, exit: true, src: `
var A = {x: "a"}, B = Object.create(A), G = {get x() { return "getter"; }};
var objs = [Object.create(B), (function () { var o = Object.create(B); o.p = 1; return o; })(),
  Object.create(G), (function () { var o = Object.create(G); o.q = 1; return o; })(), {x: "own"}];
function mk(i) {
  if (i == 400) B.x = "shadow";
  if (i == 600) Object.defineProperty(B, "x", {get: function () { return "bget"; }, configurable: true});
  if (i == 750) delete B.x;
  return [0, objs[i % 5]];
}`},
	// Holders four to seven prototypes up (run's Holder loop past
	// HolderNear), one receiver for 50 steps at a time; a receiver with a
	// dictionary-mode holder (no entry) every 25th step, and the chain
	// changed under the site (a shadowing property, then its deletion).
	{name: "GetProp-deep", op: bytecode.GetProp, a: 0, b: 1, regs: 2, steps: 400, hit: true, exit: true, native: 250, src: `
var base = {x: "base"}, chain = [], c = base;
for (var k = 0; k < 8; k++) { chain.push(c); c = Object.create(c); }
var dictBase = {x: "dict"}; for (var k = 0; k < 80; k++) dictBase["k" + k] = k;
var overDict = Object.create(Object.create(dictBase));
function mk(i) {
  if (i == 200) chain[3].x = "shadow";
  if (i == 300) delete chain[3].x;
  if (i % 25 == 24) return [0, overDict];
  return [0, chain[4 + Math.floor(i / 50) % 4]];
}`},
	// F.prototype of plain functions at a site whose entry stays empty
	// (run fills none for a lazy prototype, an own one past it, or a
	// dictionary): the lazy slot before its first read (the hole: the
	// helper creates the object) and after, a prototype assigned over it
	// (still writable|lazy), a function with an own property past
	// prototype, one made a dictionary. From step 200 on receivers whose
	// reads fill the entry join them (an arrow's absent prototype, a
	// class's, an own data property): the entry is no longer empty.
	{name: "GetProp-funcproto", op: bytecode.GetProp, key: "prototype", a: 0, b: 1, regs: 2, steps: 300, hit: true, exit: true, native: 80, src: `
function F() {}
function G() {} G.prototype = {g: 1};
function H() {} H.extra = 1;
var D = function () {}; for (var k = 0; k < 80; k++) D["k" + k] = k;
var cur, late = [() => 1, class K {}, Math.max, {prototype: "own"}];
function mk(i) {
  if (i % 50 == 0) cur = function fresh() {};
  var fns = [F, G, H, D, cur];
  if (i >= 200 && i % 3 == 0) return [0, late[i % late.length]];
  return [0, fns[i % fns.length]];
}`},
	// Receivers of two shapes, neither of whose properties any entry keeps
	// for long, with a getter and an absent name among them: every miss
	// goes through the helper (getPropSlow).
	{name: "GetProp-slow", op: bytecode.GetProp, a: 0, b: 1, regs: 2, steps: 300, hit: true, helper: true, exit: true, src: `
var objs = [{x: 1}, {y: 2, x: 3}, {get x() { return "getter"; }}, {z: 1}, Object.create({x: "proto"})];
var dict = {x: "dict"}; for (var k = 0; k < 80; k++) dict["k" + k] = k;
objs.push(dict);
function mk(i) {
  if (i == 150) Object.prototype.x = "op";
  if (i == 220) delete Object.prototype.x;
  return [0, objs[(i * 7) % objs.length]];
}`},
	{name: "GetLen", op: bytecode.GetLen, a: 0, b: 1, regs: 2, steps: 120, hit: true, exit: true, src: `
var big = []; big.length = 4294967295;
var sparse = []; sparse[99] = 1;
var vals = [[], [1, 2, 3], big, sparse, "", "abc", "été", "a".repeat(1000) + "b", {length: 5}, {length: "s"},
  function (a, b) {}, new Uint8Array(4), new String("abc"), (function () { return arguments; })(1, 2), 5, null, undefined, Symbol.iterator];
function mk(i) { return [0, vals[Math.floor(i / 2) % vals.length]]; }`},
	{name: "SetProp", op: bytecode.SetProp, a: 0, b: 1, stores: 2, regs: 2, steps: 260, hit: true, exit: true, src: jitUnitSetSrc},
	{name: "SetProp-sloppy", op: bytecode.SetProp, a: 0, b: 1, stores: 2, c: bytecode.SetPropSloppyFlag, sloppy: true, regs: 2, steps: 260, hit: true, exit: true, src: jitUnitSetSrc},
	{name: "SetPropSloppy", op: bytecode.SetPropSloppy, a: 0, b: 1, stores: 2, sloppy: true, regs: 2, steps: 260, hit: true, exit: true, src: jitUnitSetSrc},
	{name: "GetGlobal", op: bytecode.GetGlobal, key: "gx", a: 0, regs: 1, steps: 100, hit: true, exit: true, src: jitUnitGlobalSrc},
	{name: "GetGlobal-absent", op: bytecode.GetGlobal, key: "gy", a: 0, regs: 1, steps: 100, hit: true, exit: true, helper: true, src: jitUnitGlobalSrc},
	{name: "GetGlobalOrUndef", op: bytecode.GetGlobalOrUndef, key: "gy", a: 0, regs: 1, steps: 100, hit: true, exit: true, helper: true, src: jitUnitGlobalSrc},
	{name: "GetGlobal-lexical", op: bytecode.GetGlobal, key: "gz", a: 0, regs: 1, steps: 20, exit: true, helper: true, src: jitUnitGlobalSrc},
	{name: "SetGlobal", op: bytecode.SetGlobal, stores: 1, key: "gx", a: 0, regs: 1, steps: 100, hit: true, exit: true, src: jitUnitGlobalSrc},
	{name: "SetGlobal-absent", op: bytecode.SetGlobal, stores: 1, key: "gw", a: 0, regs: 1, steps: 40, exit: true, helper: true, src: jitUnitGlobalSrc},
	{name: "SetGlobal-absent-sloppy", op: bytecode.SetGlobal, stores: 1, key: "gw", a: 0, sloppy: true, regs: 1, steps: 40, hit: true, exit: true, helper: true, src: jitUnitGlobalSrc},
	{name: "SetGlobal-lexical", op: bytecode.SetGlobal, stores: 1, key: "gz", a: 0, regs: 1, steps: 40, exit: true, helper: true, src: jitUnitGlobalSrc},
	{name: "SetGlobalSloppy", op: bytecode.SetGlobalSloppy, stores: 1, key: "gv", a: 0, sloppy: true, regs: 1, steps: 100, hit: true, exit: true, src: jitUnitGlobalSrc},
	{name: "DefineField", op: bytecode.DefineField, a: 0, b: 1, stores: 2, regs: 2, pre: []uint32{bytecode.EncodeABC(bytecode.ToObject, 0, 0, 0)},
		steps: 200, hit: true, exit: true, src: `
var protoObj = {}; Object.create(protoObj);
var vals = [1, "s", {o: 1}, null, -0, NaN];
function mk(i) {
  var v = vals[i % vals.length], o;
  switch (Math.floor(i / 4) % 9) {
  case 0: case 1: case 2: o = {}; break;
  case 3: o = {x: 1}; break;
  case 4: o = Object.freeze({}); break;
  case 5: o = {a: 1, b: 2, c: 3, d: 4}; break;
  case 6: o = protoObj; break;
  case 7: o = [1, 2]; break;
  case 8: o = Object.preventExtensions({}); break;
  }
  return [o, v];
}`},
}

const jitUnitPolySrc = `
var Pp = {x: "proto"};
var polyObjs = [{x: 1}, {a: 0, x: 2}, {a: 0, b: 0, x: 3}, {b: 0, x: 4}, {c: 0, x: 5}, {d: 0, x: 6}, {e: 0, x: 7}, {f: 0, x: 8}];
var protoObjs = [Object.create(Pp), (function () { var o = Object.create(Pp); o.a = 1; return o; })(),
  (function () { var o = Object.create(Object.create(Pp)); return o; })(), {x: "own"}];
`

const jitUnitSetSrc = `
var protoObj = {x: 0}; Object.create(protoObj);
var frozen = Object.freeze({x: 1}), ro = Object.defineProperty({}, "x", {value: 1, writable: false});
var setter = {set x(v) { this.got = v; }}, ne = Object.preventExtensions({}), full = {a: 1, b: 2, c: 3, d: 4};
var vals = [1, "s", {o: 1}, null, undefined, 2.5, -0, NaN];
function mk(i) {
  var v = vals[i % vals.length], o;
  switch (Math.floor(i / 4) % 13) {
  case 0: case 1: o = {x: 0}; break;
  case 2: case 3: o = {}; break;
  case 4: o = {a: 1}; break;
  case 5: o = frozen; break;
  case 6: o = ro; break;
  case 7: o = setter; break;
  case 8: o = ne; break;
  case 9: o = full; break;
  case 10: o = protoObj; break;
  case 11: o = [1, 2]; break;
  case 12: o = [new Proxy({}, {}), 5, "str", null, 1e-323, 5e-324][i % 6]; break;
  }
  return [o, v];
}`

const jitUnitGlobalSrc = `
var gx = 1;
let gz = 3;
function mk(i) {
  if (i == 20) globalThis.gx = "two";
  if (i == 25) globalThis.gy = 5;
  if (i == 50) Object.defineProperty(globalThis, "gy", {get: function () { return "acc"; }, configurable: true});
  if (i == 70) { delete globalThis.gy; globalThis.gy = "back"; }
  if (i == 85) delete globalThis.gy;
  if (i == 30) Object.defineProperty(globalThis, "gv", {value: 0, writable: false, configurable: true});
  if (i == 60) delete globalThis.gv;
  return [[1, "s", {o: i}, null, -0][i % 5]];
}`

func TestJITUnitProps(t *testing.T) { jitUnitRunAll(t, jitUnitPropsCases) }

// --- arith -----------------------------------------------------------------------

const jitUnitNums = `
var V = [0, -0, 1, -1, 1.5, -2.5, 3, 7, 2147483647, -2147483648, 2147483648, 4294967295, 4294967296,
  9007199254740992, 1e20, -1e20, Infinity, -Infinity, NaN, 0.1, 5e-324, 31, 32, 33,
  "7", "", "abc", true, false, undefined, null, 10n, {valueOf: function () { return 4; }}, Symbol.iterator,
  1e-323, 1.5e-323];
function mk2(i) { return [V[i % V.length], V[Math.floor(i / V.length) % V.length]]; }
`

func jitUnitArithCases() []jitUnitCase {
	var cs []jitUnitCase
	bin := func(op bytecode.Op, a, b, c uint8) {
		// The ops whose misses are run's Go calls through an ExitHelper.
		helper := op == bytecode.Add || op == bytecode.Sub || op == bytecode.Mul || op == bytecode.Div ||
			op == bytecode.Mod || op == bytecode.Eq || op == bytecode.Ne
		cs = append(cs, jitUnitCase{name: fmt.Sprintf("%v-%d%d%d", op, a, b, c), op: op, a: a, b: b, c: c, regs: 3,
			steps: 36 * 36, hit: true, exit: true, helper: helper, src: jitUnitNums + `
function mk(i) { var p = mk2(i); return [0, p[0], p[1]]; }`})
	}
	for _, op := range []bytecode.Op{bytecode.Add, bytecode.Sub, bytecode.Mul, bytecode.Div, bytecode.Mod,
		bytecode.BitAnd, bytecode.BitOr, bytecode.BitXor, bytecode.Shl, bytecode.Shr, bytecode.UShr,
		bytecode.Lt, bytecode.Le, bytecode.Gt, bytecode.Ge, bytecode.StrictEq, bytecode.StrictNe, bytecode.Eq, bytecode.Ne} {
		bin(op, 0, 1, 2)
	}
	for _, op := range []bytecode.Op{bytecode.Add, bytecode.Sub, bytecode.Mod, bytecode.Shl, bytecode.StrictEq, bytecode.Lt} {
		bin(op, 1, 1, 2)
		bin(op, 2, 1, 2)
		bin(op, 0, 1, 1)
	}
	// Add's helper: strings, string and number, objects with valueOf and
	// toString, a throwing valueOf, a long concatenation (a rope), and
	// alias forms.
	for _, abc := range [][3]uint8{{0, 1, 2}, {1, 1, 2}, {0, 1, 1}} {
		cs = append(cs, jitUnitCase{name: fmt.Sprintf("Add-strings-%d%d%d", abc[0], abc[1], abc[2]), op: bytecode.Add, a: abc[0], b: abc[1], c: abc[2], regs: 3,
			steps: 400, hit: true, helper: true, exit: false, src: `
var S = ["", "a", "abc", "été", "x".repeat(300), 1, -0, 2.5, NaN, null, undefined, true, 10n,
  {valueOf: function () { return 7; }}, {toString: function () { return "ts"; }},
  {valueOf: function () { throw new Error("vo"); }}, [1, 2], Symbol.iterator];
function mk(i) { return [0, S[i % S.length], S[Math.floor(i / S.length) % S.length]]; }`})
	}
	for i := range cs {
		// A value is strictly equal to itself without a look at its
		// contents: StrictEq R[1] R[1] never leaves.
		if c := &cs[i]; c.op == bytecode.StrictEq && c.b == c.c {
			c.exit, c.noExits = false, true
		}
	}
	un := func(op bytecode.Op, a, b, c uint8) {
		cs = append(cs, jitUnitCase{name: fmt.Sprintf("%v-%d%d%d", op, a, b, c), op: op, a: a, b: b, c: c, regs: 2,
			steps: 2 * 36, hit: true, exit: true, src: jitUnitNums + `
function mk(i) { return [0, V[i % V.length]]; }`})
	}
	for _, op := range []bytecode.Op{bytecode.Inc, bytecode.Dec, bytecode.PostInc, bytecode.PostDec,
		bytecode.Neg, bytecode.Plus, bytecode.ToNumeric, bytecode.BitNot, bytecode.Not} {
		un(op, 0, 1, 0)
		un(op, 1, 1, 0)
	}
	for _, imm := range []int8{0, 1, -1, 5, 127, -128} {
		un(bytecode.AddImm, 0, 1, uint8(imm))
		un(bytecode.SubImm, 0, 1, uint8(imm))
	}
	typeVals := `
var T = [0, NaN, "", "s", true, false, undefined, null, {}, [], function () {}, class {}, new Proxy(function () {}, {}),
  new Proxy({}, {}), Symbol.iterator, 1n, Object.create(null), Math.max];
function mk(i) { return [0, T[i % T.length]]; }`
	equal := `
var s1 = "ab", s2 = ["a", "b"].join(""), o = {}, sym = Symbol("s"), b1 = 1n, b2 = BigInt(1);
// The denormals whose bits are the pointer tags (5e-324 is 1, a string's
// tag; 1e-323 is 2, an object's; 1.5e-323 a symbol's; 2e-323 a BigInt's):
// a number and a pointer value with equal bits words.
var d1 = 5e-324, d2 = 1e-323, d3 = 1.5e-323, d4 = 2e-323;
var od2 = {valueOf: function () { return d2; }}, sd1 = String(d1);
var E = [0, -0, 1, NaN, "1", s1, s2, "", o, {}, sym, Symbol("s"), b1, b2, 2n, null, undefined, true, false, function () {},
  d1, d2, d3, d4, od2, sd1];
function mk(i) { return [0, E[i % E.length], E[Math.floor(i / E.length) % E.length]]; }`
	// Eq and Ne's undefined and null against everything (answered
	// natively), and conversions that call into the program or throw (the
	// helper's LooseEquals).
	nullish := `
var log = [];
var N = [undefined, null, 0, -0, NaN, "", "0", false, true, {}, [], function () {}, Symbol.iterator, 0n, 1n,
  {valueOf: function () { log.push("v"); return 0; }}, {toString: function () { return "null"; }},
  {valueOf: function () { throw new Error("eq"); }}, Object.create(null), 5e-324, 1e-323];
function mk(i) { return [0, N[i % N.length], N[Math.floor(i / N.length) % N.length]]; }`
	for _, op := range []bytecode.Op{bytecode.Eq, bytecode.Ne} {
		for _, abc := range [][3]uint8{{0, 1, 2}, {1, 1, 2}, {2, 1, 2}} {
			cs = append(cs, jitUnitCase{name: fmt.Sprintf("%v-nullish-%d%d%d", op, abc[0], abc[1], abc[2]), op: op,
				a: abc[0], b: abc[1], c: abc[2], regs: 3, steps: 21 * 21, hit: true, exit: true, helper: true, src: nullish})
		}
	}
	for _, op := range []bytecode.Op{bytecode.StrictEq, bytecode.StrictNe, bytecode.Eq, bytecode.Ne} {
		cs = append(cs, jitUnitCase{name: fmt.Sprintf("%v-identity", op), op: op, a: 0, b: 1, c: 2, regs: 3,
			steps: 26 * 26, hit: true, exit: true, helper: op == bytecode.Eq || op == bytecode.Ne, src: equal})
	}
	cs = append(cs, jitUnitCase{name: "Typeof", op: bytecode.Typeof, a: 0, b: 1, regs: 2, steps: 18, hit: true, noExits: true, src: typeVals})
	cs = append(cs, jitUnitCase{name: "Not-kinds", op: bytecode.Not, a: 0, b: 1, regs: 2, steps: 2 * 16, hit: true, exit: true, src: `
var N = [true, false, 0, -0, NaN, 1, -1, "", "0", "a", {}, [], function () {}, Symbol.iterator, 0n, 1n, null, undefined];
function mk(i) { return [0, N[i % N.length]]; }`})
	for c := range uint8(8) {
		cs = append(cs, jitUnitCase{name: fmt.Sprintf("TypeofIs-%d", c), op: bytecode.TypeofIs, a: 0, b: 1, c: c, regs: 2,
			steps: 18, hit: true, noExits: true, src: typeVals})
	}
	for _, op := range []bytecode.Op{bytecode.Add, bytecode.Sub, bytecode.Mul, bytecode.Div, bytecode.Mod,
		bytecode.BitAnd, bytecode.BitOr, bytecode.BitXor, bytecode.Shl, bytecode.Shr, bytecode.UShr,
		bytecode.Lt, bytecode.Ge, bytecode.StrictEq, bytecode.Eq} {
		cs = append(cs, jitUnitCase{name: fmt.Sprintf("%v-random", op), op: op, a: 0, b: 1, c: 2, regs: 3,
			steps: 3000, hit: true, src: jitUnitRandomNums + `
function mk(i) { return [0, rnd(), rnd()]; }`})
	}
	for _, op := range []bytecode.Op{bytecode.Inc, bytecode.Dec, bytecode.PostInc, bytecode.Neg, bytecode.BitNot, bytecode.Not} {
		cs = append(cs, jitUnitCase{name: fmt.Sprintf("%v-random", op), op: op, a: 0, b: 1, regs: 2,
			steps: 3000, hit: true, src: jitUnitRandomNums + `
function mk(i) { return [0, rnd()]; }`})
	}
	for _, abc := range [][3]uint8{{0, 1, 2}, {1, 1, 2}, {2, 1, 2}, {1, 1, 1}} {
		cs = append(cs, jitUnitCase{name: fmt.Sprintf("InstanceOf-%d%d%d", abc[0], abc[1], abc[2]), op: bytecode.InstanceOf,
			a: abc[0], b: abc[1], c: abc[2], regs: 3, steps: 16 * 15, hit: true, exit: true, helper: true, src: jitUnitInstanceOfSrc})
	}
	return cs
}

// jitUnitRandomNums defines rnd(), numbers from a seeded generator (the
// same sequence in every realm): integers around the int32 and 2^53
// boundaries, doubles of random bits (every exponent, subnormals,
// infinities; NaNs read back canonical), small integers and the odd ones.
const jitUnitRandomNums = `
var __s = 0x9e3779b9 | 0;
function u32() { __s ^= __s << 13; __s ^= __s >>> 17; __s ^= __s << 5; return __s >>> 0; }
var __rf = new Float64Array(1), __ru = new Uint32Array(__rf.buffer);
var __edge = [0, -0, 1, -1, 2147483647, -2147483648, 2147483648, -2147483649, 4294967295, 4294967296,
  9007199254740991, 9007199254740992, -9007199254740992, 1e308, 5e-324, Infinity, -Infinity, NaN, 0.5, -0.5];
function rnd() {
  switch (u32() % 6) {
  case 0: return u32() | 0;
  case 1: return (u32() % 64) - 32;
  case 2: __ru[0] = u32(); __ru[1] = u32(); return __rf[0];
  case 3: return __edge[u32() % __edge.length] + ((u32() % 5) - 2);
  case 4: return __edge[u32() % __edge.length];
  case 5: return (u32() | 0) / ((u32() % 1000) + 1);
  }
}
`

const jitUnitInstanceOfSrc = `
function F() {} function G() {} G.prototype = Object.create(F.prototype);
function H() {} H.prototype = 5;
function D() {} Object.defineProperty(D, "prototype", {value: {}, writable: false});
function W() {} W.prototype = {};
var deep = new F(); for (var i = 0; i < 70; i++) deep = Object.create(deep);
var mid = new F(); for (var i = 0; i < 60; i++) mid = Object.create(mid);
var B = F.bind(null), arrow = () => 1;
var Sym = function () {}; Object.defineProperty(Sym, Symbol.hasInstance, {value: function () { return true; }});
class K extends F {}
var Cs = [F, G, H, D, W, B, arrow, Sym, K, Object, Array, Function, {}, 5, new Proxy(F, {}), null];
var Vs = [new F(), new G(), new K(), {}, [], 5, "s", null, deep, mid, Object.create(null), new Proxy(new F(), {}),
  Object.create(new Proxy({}, {})), F, function () {}];
function mk(i) { return [0, Vs[i % Vs.length], Cs[Math.floor(i / Vs.length) % Cs.length]]; }`

func TestJITUnitArith(t *testing.T) { jitUnitRunAll(t, jitUnitArithCases()) }

// --- elems -----------------------------------------------------------------------

const jitUnitElemObjs = `
var holey = [1, , 3], frozen = Object.freeze([1, 2, 3]), shared = [1, 2, 3, 4, 5, 6, 7, 8, 9, 10];
var args = (function () { return arguments; })(1, 2, 3);
function typed() {
  var i8 = new Int8Array([-1, 127, -128]), u8 = new Uint8Array([255, 0, 7]), c8 = new Uint8ClampedArray([1, 2, 3]);
  var i16 = new Int16Array([-1, 32767, -32768]), u16 = new Uint16Array([65535, 1, 2]);
  var i32 = new Int32Array([-1, 2147483647, -2147483648]), u32 = new Uint32Array([4294967295, 1, 2]);
  var f16 = new Float16Array([1.5, 2, 3]), f32 = new Float32Array([1.5, -0, NaN]), f64 = new Float64Array([NaN, -0, 1.5]);
  var b64 = new BigInt64Array([1n, -1n, 2n]);
  var detached = new Uint8Array(new ArrayBuffer(4)); detached.buffer.transfer();
  var tracking = new Uint8Array(new ArrayBuffer(4, {maxByteLength: 16}));
  var rb = new ArrayBuffer(8, {maxByteLength: 16}), oob = new Uint8Array(rb, 0, 8); rb.resize(4);
  var view = new Int16Array(new ArrayBuffer(12), 2, 4); view[0] = 9; view[3] = -9;
  return [i8, u8, c8, i16, u16, i32, u32, f16, f32, f64, b64, detached, tracking, oob, view];
}
`

var jitUnitElemsCases = []jitUnitCase{
	{name: "GetElem", op: bytecode.GetElem, a: 0, b: 1, c: 2, regs: 3, steps: 27 * 15, hit: true, exit: true, src: jitUnitElemObjs + `
var O = [[10, 20, 30], holey, frozen, shared, args, "abc", {0: "a", 1: "b"}, null, 1e-323, 5e-324].concat(typed());
var K = [0, 1, 2, 3, -1, -0, 1.5, NaN, "1", true, undefined, 2147483648, 4294967295, 1e10, {valueOf: function () { return 1; }}];
function mk(i) { return [0, O[Math.floor(i / K.length) % O.length], K[i % K.length]]; }`},
	{name: "GetElem-alias", op: bytecode.GetElem, a: 1, b: 1, c: 2, regs: 3, steps: 60, hit: true, exit: true, src: jitUnitElemObjs + `
function mk(i) { return [0, [[5, 6, 7], holey, typed()[i % 15]][i % 3], i % 4]; }`},
	{name: "GetElemInc", op: bytecode.GetElemInc, a: 0, b: 1, c: 2, regs: 3, steps: 13 * 10, hit: true, exit: true, helper: true, src: jitUnitElemObjs + `
var K = [-1, 0, 1, 2, 2.5, -0.5, NaN, "1", undefined, true, 2147483646, 2147483647, -2];
function mk(i) {
  var t = typed();
  var O = [[10, 20, 30], holey, shared, t[0], t[9], t[11], {1: "one"}, null, "abc", args];
  return [0, O[Math.floor(i / K.length) % O.length], K[i % K.length]];
}`},
	{name: "GetElemInc-alias", op: bytecode.GetElemInc, a: 2, b: 1, c: 2, regs: 3, steps: 40, hit: true, exit: true, src: `
function mk(i) { return [0, [10, 20, 30, , 50], [-1, 0, 1, 2, 3, 4, 5, "x"][i % 8]]; }`},
	{name: "GetElemRef", op: bytecode.GetElemRef, a: 0, b: 1, c: 2, x: 3, regs: 4, steps: 10 * 8, hit: true, exit: true, src: jitUnitElemObjs + `
var K = [0, 1, 5, -1, 1.5, "1", {toString: function () { return "1"; }}, null, NaN, -0];
function mk(i) {
  var O = [[10, 20, 30], holey, typed()[5], {1: "a"}, null, "str", shared, args];
  return [0, O[Math.floor(i / K.length) % O.length], "old", K[i % K.length]];
}`},
	{name: "GetElemRef-alias", op: bytecode.GetElemRef, a: 2, b: 1, c: 2, x: 3, regs: 4, steps: 20, hit: true, exit: true, src: `
function mk(i) { return [0, [10, 20], "old", [0, 1, 2, "0"][i % 4]]; }`},
	{name: "SetElem-atom", op: bytecode.SetElem, a: 0, b: 1, c: 2, stores: 3, regs: 3, steps: 96, hit: true, exit: true, helper: true, src: `
var k = Object.keys({name: 1})[0];
function mk(i) {
  var o = [{name: 0}, {name: {}, b: 2}, {}, Object.freeze({name: 1}), Object.seal({name: 2}), {name: 1,b:2,c:3,d:4,e:5,f:6,g:7,h:8}];
  return [o[i % o.length], k, i % 4 < 2 ? {i:i} : i];
}`},
	{name: "SetElem", op: bytecode.SetElem, a: 0, b: 1, c: 2, stores: 3, regs: 3, steps: 23 * 7 * 12, hit: true, exit: true, src: jitUnitElemObjs + `
var K = [0, 2, 3, -1, 1.5, "1", -0];
var W = [7, -1, 256, 3.7, -3.7, NaN, -0, 1e10, 4294967301, "9", undefined, {o: 1}];
function mk(i) {
  var nw = W.length, nk = K.length;
  var t = typed();
  var O = [[1, 2, 3], [1, , 3], Object.freeze([1, 2, 3]), Object.seal([1, 2, 3]), Object.preventExtensions([1, 2, 3]),
    [1, 2, 3, 4, 5, 6, 7, 8, 9, 10], {0: 0}, null].concat(t);
  return [O[Math.floor(i / (nw * nk)) % O.length], K[Math.floor(i / nw) % nk], W[i % nw]];
}`},
}

func TestJITUnitElems(t *testing.T) {
	// SetElem in sloppy code: a rejected write (frozen, read-only, a
	// primitive's) is ignored, where strict code throws; setElemSlow
	// reads the frame's strictness through the helper's frame.
	sloppy := jitUnitElemsCases[len(jitUnitElemsCases)-1]
	sloppy.name, sloppy.sloppy, sloppy.steps = "SetElem-sloppy", true, 23*7*4
	cases := append(jitUnitElemsCases, sloppy, jitUnitCase{name: "SetElem-clamped", op: bytecode.SetElem, a: 0, b: 1, c: 2, regs: 3,
		// Key 4 is past the array (a fifth of the steps exit there).
		steps: 3000, hit: true, exit: true, native: 2300, src: jitUnitRandomNums + `
var c8 = new Uint8ClampedArray(4), halves = [0.5, 1.5, 2.5, 3.5, 253.5, 254.5, 255.5, 0.49999999999999994, 1.5000000000000002,
  254.99999999999997, 255, 254, -0.5, -0, 5e-324, 128.5, 127.5];
function mk(i) {
  var v = i % 3 == 0 ? halves[(i / 3 | 0) % halves.length] : i % 3 == 1 ? rnd() : rnd() / 1e7;
  return [i % 50 == 49 ? new Uint8ClampedArray(new ArrayBuffer(4)) : c8, i % 5, i % 97 == 0 ? "x" : v];
}`})
	// NewArrayK's constants (numbers, strings, null, undefined) into
	// R[A], an operand register: below sharedConstsMin a copy, from it an
	// array that shares them. The show writes into each array, so a
	// shared one that took the writes would show at the next step.
	for _, n := range []int{1, 4, 8, 9, 12} {
		var ks []bytecode.Const
		for i := range n {
			switch i % 5 {
			case 0:
				ks = append(ks, bytecode.Const{Kind: bytecode.ConstNumber, Num: float64(i) + 0.5})
			case 1:
				ks = append(ks, bytecode.Const{Kind: bytecode.ConstString, Str: fmt.Sprintf("k%d", i), IsASCII: true})
			case 2:
				ks = append(ks, bytecode.Const{Kind: bytecode.ConstNull})
			case 3:
				ks = append(ks, bytecode.Const{Kind: bytecode.ConstUndefined})
			default:
				ks = append(ks, bytecode.Const{Kind: bytecode.ConstNumber, Num: -0.0})
			}
		}
		cases = append(cases, jitUnitCase{name: fmt.Sprintf("NewArrayK-%d", n), op: bytecode.NewArrayK, a: 1, regs: 2,
			x: uint32(n) << 16, consts: ks, steps: 30, helper: true, exit: true, src: `
var __showK = show, __inK = false;
show = function (regs) {
  if (__inK) return __showK(regs); // show's own calls on the elements
  __inK = true;
  try {
    var s = __showK(regs), a = regs[1];
    if (Array.isArray(a)) { a[0] = "w"; a.push(9); s += " " + __showK(a) + Object.isFrozen(a); }
  } finally { __inK = false; }
  return s;
};
function mk(i) { return [i, [i]]; }`})
	}
	jitUnitRunAll(t, cases)
}

// --- iter ------------------------------------------------------------------------

var jitUnitIterCases = []jitUnitCase{
	{name: "IterNext", op: bytecode.IterNext, a: 0, regs: 3, steps: 120, hit: true, exit: true, src: `
var arr = [1, , 3, 4], ta = new Uint8Array([1, 2]);
var custom = {i: 0, next: function () { return {done: this.i > 2, value: this.i++}; }};
function mk(i) {
  // Positions are integers >= 0 (the interpreter's iterStep indexes
  // with them): a fraction and one past every length are the odd ones.
  var P = [0, 1, 2, 3, 4, 5, 1.5, 2147483648, 4294967296];
  switch (Math.floor(i / P.length) % 6) {
  case 0: case 1: return [arr, P[i % P.length], "old"];
  case 2: return ["abc", P[i % P.length], "old"];
  case 3: return [ta, P[i % P.length], "old"];
  case 4: var it = [7, 8].values(); return [it, it.next, "old"];
  case 5: return [custom, custom.next, "old"];
  }
}`},
	{name: "ToStr", op: bytecode.ToStr, a: 0, b: 1, regs: 2, steps: 16, hit: true, exit: true, src: `
var S = ["", "abc", "x".repeat(100) + "y", 5, -0, null, undefined, true, {toString: function () { return "obj"; }}, Symbol.iterator, 1n];
function mk(i) { return [0, S[i % S.length]]; }`},
	{name: "RequireObjectCoercible", op: bytecode.RequireObjectCoercible, a: 0, regs: 1, steps: 16, hit: true, exit: true, src: `
var S = [0, "", undefined, null, {}, true, NaN, Symbol.iterator];
function mk(i) { return [S[i % S.length]]; }`},
	{name: "CheckSuper", op: bytecode.CheckSuper, a: 0, regs: 1, steps: 8, hit: true, exit: true, src: `
var S = [0, undefined, {}, null];
function mk(i) { return i % 2 ? [,] : [S[i % 4]]; }`},
	{name: "ArgsLen", op: bytecode.ArgsLen, a: 0, b: 1, regs: 2, steps: 12, hit: true, exit: true, ref: jitUnitArgsLen, src: `
var S = [0, 3, 255, (function () { return arguments; })(1, 2), "s", undefined];
function mk(i) { return ["old", S[i % S.length]]; }`},
	{name: "ArrayPush", op: bytecode.ArrayPush, a: 0, b: 1, stores: 2, regs: 2, steps: 15 * 6, hit: true, exit: true, ref: jitUnitArrayPush, src: `
var vals = [1, "s", {o: 1}, null, -0, [,][0]];
function mk(i) {
  var v = vals[i % vals.length], a;
  switch (Math.floor(i / vals.length) % 15) {
  case 0: case 1: a = []; break;
  case 2: a = [1, 2]; break;
  case 3: a = [1, 2, 3, 4]; a.push(5); break;
  case 4: a = [1, , 3]; break;
  case 5: a = Object.freeze([]); break;
  case 6: a = Object.preventExtensions([1]); break;
  case 7: a = Object.defineProperty([1], "length", {writable: false}); break;
  case 8: a = [1]; a[100] = 2; break;
  case 9: a = [1]; Object.create(a); break;
  case 10: a = [1, 2, 3, 4, 5, 6, 7, 8, 9, 10]; break;
  case 11: a = [1, 2]; a.length = 5; break;
  case 12: a = new Array(3); break;
  case 13: a = []; a.x = 1; break;
  case 14: a = [1, 2, 3]; a.pop(); break;
  }
  return [a, v];
}`},
}

func TestJITUnitIter(t *testing.T) { jitUnitRunAll(t, jitUnitIterCases) }

// jitUnitRoom gives the room of the slots of each register that holds an
// object (-1 for the rest), as a string to compare.
func jitUnitRoom(regs []Value) string {
	room := make([]int, len(regs))
	for i, v := range regs {
		room[i] = -1
		if v.IsObject() && v.AsObject() != nil {
			room[i] = cap(v.AsObject().slots)
		}
	}
	return fmt.Sprint(room)
}

// --- alloc -----------------------------------------------------------------------

// jitUnitAllocShow shows a register that holds an object also by what
// only an object run made behaves like: its prototype, its
// extensibility, and properties added past its room (which the test
// compares as well: a pooled object4 serves run's object2 with the
// capacity of two).
const jitUnitAllocShow = `
var __showAlloc = show, __inShow = false, __depth = 0;
show = function (regs) {
  if (__inShow) { // show's own calls on the elements; a cycle shows as "cyc"
    if (__depth > 8) return "cyc";
    __depth++;
    try { return __showAlloc(regs); } finally { __depth--; }
  }
  __inShow = true;
  try { var s = __showAlloc(regs); } finally { __inShow = false; }
  for (var i = 0; i < regs.length; i++) {
    var o = regs[i];
    if (typeof o !== "object" || o === null || Array.isArray(o)) continue;
    s += " " + i + ":" + (Object.getPrototypeOf(o) === Object.prototype) + Object.isExtensible(o);
    for (var k = 0; k < 6; k++) o["p" + k] = k;
    o.x = "x2";
    delete o.p1;
    __inShow = true;
    try { s += __showAlloc(o) + Object.keys(o).length; } finally { __inShow = false; }
  }
  return s;
};
`

// jitUnitLit gives NewObjectLit's n operand registers: R[0] = 0, then
// new values of every kind (objects made per step, so that the show's
// additions to them never reach another step).
func jitUnitLit(n int) string {
	return jitUnitAllocShow + fmt.Sprintf(`
function mk(i) {
  var vals = [i, "s" + i, {o: i}, null, undefined, -0, NaN, 2.5, 7n, Symbol.iterator, true, [i]];
  var r = [0];
  for (var k = 1; k < %d; k++) r.push(vals[(i + 3 * k) %% vals.length]);
  return r;
}`, n)
}

const jitUnitNewObjSrc = jitUnitAllocShow + `function mk(i) { return [i]; }`

// The native counts are low bounds that only show the templates are
// reached: a step while the collector marks exits (an allocation then is
// Go's), and under GODEBUG=gccheckmark=1 it marks for much of pass 0.
var jitUnitAllocCases = []jitUnitCase{
	{name: "NewObject", op: bytecode.NewObject, a: 0, b: 0, regs: 1, pool: 2, allocs: true, steps: 200, hit: true, exit: true, native: 60, src: jitUnitNewObjSrc},
	{name: "NewObject-hint2", op: bytecode.NewObject, a: 0, b: 2, regs: 1, pool: 2, allocs: true, steps: 200, hit: true, exit: true, native: 60, src: jitUnitNewObjSrc},
	{name: "NewObject-hint4", op: bytecode.NewObject, a: 0, b: 4, regs: 1, pool: 2, allocs: true, steps: 200, hit: true, exit: true, native: 60, src: jitUnitNewObjSrc},
	{name: "NewObject-hint5", op: bytecode.NewObject, a: 0, b: 5, regs: 1, pool: 2, allocs: true, steps: 30, exit: true, noHits: true, src: jitUnitNewObjSrc},
	{name: "NewObject-nopool", op: bytecode.NewObject, a: 0, b: 0, regs: 1, allocs: true, steps: 30, exit: true, noHits: true, src: jitUnitNewObjSrc},
	{name: "NewObject-memlimit", op: bytecode.NewObject, a: 0, b: 2, regs: 1, pool: 2, memLimit: true, allocs: true, steps: 60, exit: true, src: jitUnitNewObjSrc},
	{name: "NewObjectLit-1", op: bytecode.NewObjectLit, a: 0, b: 1, c: 1, keys: []string{"x"}, regs: 2, pool: 2, allocs: true,
		steps: 200, hit: true, exit: true, native: 60, src: jitUnitLit(2)},
	{name: "NewObjectLit-2", op: bytecode.NewObjectLit, a: 0, b: 1, c: 2, keys: []string{"x", "y"}, regs: 3, pool: 2, allocs: true,
		steps: 200, hit: true, exit: true, native: 60, src: jitUnitLit(3)},
	{name: "NewObjectLit-4", op: bytecode.NewObjectLit, a: 0, b: 1, c: 4, keys: []string{"a", "b", "c", "d"}, regs: 5, pool: 2, allocs: true,
		steps: 200, hit: true, exit: true, native: 60, src: jitUnitLit(5)},
	// R[A] among the values (no compiled literal has that: objectLitK
	// puts them in new registers above dst): objectLit's fast path, which
	// the template is, reads them before it writes R[A], so b is R[2]'s
	// old value; objectLitSlow, the site's first execution, stores R[A]
	// first, so its object's b is the object itself (a cycle the show
	// cuts).
	{name: "NewObjectLit-alias", op: bytecode.NewObjectLit, a: 2, b: 1, c: 3, keys: []string{"a", "b", "c"}, regs: 4, pool: 2, allocs: true,
		steps: 200, hit: true, exit: true, native: 60, src: jitUnitLit(4)},
	{name: "NewObjectLit-5", op: bytecode.NewObjectLit, a: 0, b: 1, c: 5, keys: []string{"a", "b", "c", "d", "e"}, regs: 6, pool: 2, allocs: true,
		steps: 40, exit: true, noHits: true, src: jitUnitLit(6)},
	// A key twice (no compiled literal has one): the entry never gets a
	// shape of the literal's count.
	{name: "NewObjectLit-dup", op: bytecode.NewObjectLit, a: 0, b: 1, c: 2, keys: []string{"x", "x"}, regs: 3, pool: 2, allocs: true,
		steps: 40, exit: true, noHits: true, src: jitUnitLit(3)},
	// Every other pooled object has room for two only: a literal of
	// three never takes one, and waits for a refill.
	{name: "NewObjectLit-mixpool", op: bytecode.NewObjectLit, a: 0, b: 1, c: 3, keys: []string{"a", "b", "c"}, regs: 4, pool: 4, poolMix: true, allocs: true,
		steps: 200, hit: true, exit: true, native: 20, src: jitUnitLit(4)},
	// The entry holds the shape of R[0]'s object at every odd step, as if
	// another instruction had filled it: of one property ({x}: run's
	// slow path, then the template's exit) or of two with other keys
	// ({x, q}: run's fast path makes the literal of that shape, as the
	// template does).
	{name: "NewObjectLit-foreign-entry", op: bytecode.NewObjectLit, a: 0, b: 1, c: 2, keys: []string{"x", "y"}, regs: 3, pool: 2, allocs: true,
		steps: 120, hit: true, exit: true, native: 20, prep: jitUnitForeignEntry, src: jitUnitAllocShow + `
var recv = [{x: 1}, {x: 1, q: 2}, {p: 1}];
function mk(i) { return [recv[Math.floor(i / 2) % 3], "v" + i, {o: i}]; }`},
	{name: "NewObjectLit-memlimit", op: bytecode.NewObjectLit, a: 0, b: 1, c: 2, keys: []string{"x", "y"}, regs: 3, pool: 2, memLimit: true, allocs: true,
		steps: 60, exit: true, src: jitUnitLit(3)},
}

func TestJITUnitAlloc(t *testing.T) { jitUnitRunAll(t, jitUnitAllocCases) }

// jitUnitForeignEntry stores R[0]'s shape into the case's entry at every
// odd step.
func jitUnitForeignEntry(u *jitUnitRealm, step int, regs []Value) {
	if step%2 == 0 {
		return
	}
	fd := u.fd
	if fd.icBase == icUnbound {
		fd.icBase = u.r.icBaseFor(fd.meta, fd.code.ICCount)
	}
	u.r.ic[fd.icBase].Shape = regs[0].AsObject().shape
}

// errJITUnitCold stands for coldOp's part of an instruction a ref case
// cannot run: a step that gets there must reach it in both realms.
var errJITUnitCold = fmt.Errorf("the instruction's cold path")

// jitUnitArgsLen is run's ArgsLen case on R[A] and R[B].
func jitUnitArgsLen(r *Realm, regs []Value) error {
	if n := regs[1]; n.IsNumber() {
		regs[0] = n
		return nil
	}
	return errJITUnitCold
}

// jitUnitArrayPush is run's ArrayPush case on R[A] and R[B].
func jitUnitArrayPush(r *Realm, regs []Value) error {
	regs[0].AsObject().Push(r, regs[1])
	return nil
}

// jitUnitOps are the ops engine/jit_ops_*.go register templates for.
var jitUnitOps = []bytecode.Op{
	bytecode.GetProp, bytecode.GetLen, bytecode.SetProp, bytecode.SetPropSloppy, bytecode.GetGlobal,
	bytecode.GetGlobalOrUndef, bytecode.SetGlobal, bytecode.SetGlobalSloppy, bytecode.DefineField,
	bytecode.GetElem, bytecode.GetElemInc, bytecode.GetElemRef, bytecode.SetElem, bytecode.ArrayPush,
	bytecode.Add, bytecode.Sub, bytecode.Mul, bytecode.Div, bytecode.Mod, bytecode.AddImm, bytecode.SubImm,
	bytecode.Inc, bytecode.Dec, bytecode.PostInc, bytecode.PostDec, bytecode.Neg, bytecode.Plus,
	bytecode.ToNumeric, bytecode.BitNot, bytecode.BitAnd, bytecode.BitOr, bytecode.BitXor, bytecode.Shl,
	bytecode.Shr, bytecode.UShr, bytecode.Lt, bytecode.Le, bytecode.Gt, bytecode.Ge, bytecode.StrictEq,
	bytecode.StrictNe, bytecode.Eq, bytecode.Ne, bytecode.Not, bytecode.TypeofIs, bytecode.Typeof,
	bytecode.InstanceOf, bytecode.IterNext, bytecode.ArgsLen, bytecode.ToStr, bytecode.RequireObjectCoercible,
	bytecode.CheckSuper, bytecode.NewObject, bytecode.NewObjectLit, bytecode.NewArrayK,
}

// TestJITOpsLowerArch lowers every template of jit_ops_*.go for amd64
// and arm64 (code generation only: arm64 code is not run here), with
// operands at both ends of the register window (the largest frame
// displacements) and aliased, and with the largest IC index: no backend
// may reject a form a template uses. The native tests above run this
// architecture's (arm64's under QEMU on an amd64 machine).
func TestJITOpsLowerArch(t *testing.T) {
	for _, goarch := range []string{"amd64", "arm64"} {
		for _, op := range jitUnitOps {
			tpl := jitTemplates[op]
			require.NotNil(t, tpl, "%v has no template", op)
			for _, abc := range [][3]uint8{{0, 1, 2}, {253, 254, 255}, {7, 7, 7}, {255, 0, 128}, {250, 251, 4}} {
				t.Run(fmt.Sprintf("%s/%v/%d-%d-%d", goarch, op, abc[0], abc[1], abc[2]), func(t *testing.T) {
					a, err := arch.New(goarch)
					require.NoError(t, err)
					w := bytecode.EncodeABC(op, abc[0], abc[1], abc[2])
					switch op.Format() {
					case bytecode.FmtAsBx:
						w = bytecode.EncodeAsBx(op, min(abc[0], 253), 3)
					case bytecode.FmtABx: // NewObject: a hint the pool serves
						w = bytecode.EncodeABx(op, abc[0], uint16(abc[2]%(joPoolSlots+1)))
					}
					code := []uint32{w}
					switch {
					case op == bytecode.GetElemRef:
						code = append(code, uint32(abc[2]^1))
					case op.ExtraWords() > 0:
						code = append(code, uint32(0xFFFF)<<16)
					}
					code = append(code, bytecode.EncodeABC(bytecode.RetUndef, 0, 0, 0))
					fn := &bytecode.Function{Name: "lower", NumRegs: 256, Code: code, ICCount: 0x10000,
						Consts: []bytecode.Const{{Kind: bytecode.ConstString, Str: "x", IsASCII: true, Key: true}}}
					L := &Lower{A: a, Code: fn, labels: make([]masm.Label, len(code)+1), w: w}
					for _, pc := range []int{0, L.Next()} {
						L.labels[pc] = a.NewLabel()
					}
					a.Bind(L.labels[0])
					require.True(t, tpl(L))
					require.NoError(t, L.err)
					next := L.Next()
					L.pc, L.w = next, code[next] // RetUndef, as jitUnitLower moves on
					a.Bind(L.labels[next])
					a.Ret()
					b, err := a.Finish()
					require.NoError(t, err)
					require.NotEmpty(t, b)
				})
			}
		}
	}
}
