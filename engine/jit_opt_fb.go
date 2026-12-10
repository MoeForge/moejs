//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/opt"
)

// The D tier's feedback (internal/jit/opt Feedback): per template, what
// its instructions saw while a profiling window ran them.
//
// The baseline code records nothing: a hot loop is found by sampling the
// back edges' fuel exits (jit_opt.go), and then run for a few iterations
// through jitProfRun, the interpreter's run with a hook before each
// instruction (jit_prof.go, generated), which records the kinds of the
// instruction's operands and, at the next instruction, of its result, the
// element kind of a typed array operand, the callee template of a Call or
// New, and the back edges taken. The windows' records are merged into the
// template's table (jitFeedback); a region is compiled from a snapshot of
// it (jitFBSnap). A Call's callee whose template is small enough to inline
// is asked to record its own feedback (jitFunc.profWant): its next
// session, which the window's call makes (the window runs in Go), runs it
// through jitProfRun from its first instruction to its end
// (jitProfFrame).
//
// Shapes are not recorded (Site.Shape stays nil): they are realm-specific,
// and the table is the template's, shared by every realm; the D tier
// reads an allocation site's shape from its inline cache at run time.

// jitFeedback is the feedback of one template. The profiling windows of
// every realm merge into it under mu.
type jitFeedback struct {
	mu      sync.Mutex
	sites   []opt.Site // by pc
	back    []uint32   // back edges taken, by the jump's pc
	callees map[*bytecode.Function]*jitFunc
	// csets are the templates of the polymorphic Calls, by pc.
	csets   map[int]*jitCallSet
	windows uint32 // windows merged (loops)
	runs    uint32 // whole frames merged (callees)
}

// jitFeedbackOf returns the feedback table of the template of f, whose
// code has n words, making it on first use.
func (f *jitFunc) feedbackOf(n int) *jitFeedback {
	if fb := f.fb.Load(); fb != nil {
		return fb
	}
	fb := &jitFeedback{sites: make([]opt.Site, n), back: make([]uint32, n)}
	if f.fb.CompareAndSwap(nil, fb) {
		return fb
	}
	return f.fb.Load()
}

// merge adds a window's records.
func (fb *jitFeedback) merge(p *jitProf, whole bool) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	for pc := range p.sites {
		s, d := &p.sites[pc], &fb.sites[pc]
		if s.Count == 0 {
			continue
		}
		d.Count = satAdd(d.Count, s.Count)
		for i := range d.Kinds {
			d.Kinds[i] |= s.Kinds[i]
		}
		d.Elem = jitJoinElem(d.Elem, s.Elem, d.Kinds[1]&opt.KTypedArray != 0 && d.Count != s.Count)
		old := d.Callee
		d.Callee = jitJoinCallee(old, s.Callee)
		if d.Callee == opt.CalleePoly && bytecode.Op(p.code[pc]) == bytecode.Call {
			if fb.csets == nil {
				fb.csets = map[int]*jitCallSet{}
			}
			cs := fb.csets[pc]
			if cs == nil {
				cs = &jitCallSet{}
				cs.add(old) // CalleePoly (no set): a callee that is not a closure
				fb.csets[pc] = cs
			}
			if s.Callee != opt.CalleePoly {
				cs.add(s.Callee)
			} else if ws := p.csets[pc]; ws == nil || ws.n < 0 {
				cs.n = -1
			} else {
				for _, c := range ws.fns[:ws.n] {
					cs.add(c)
				}
			}
		}
		if b := p.back[pc]; b != 0 {
			fb.back[pc] = satAdd(fb.back[pc], b)
		}
	}
	for k, f := range p.callees {
		if fb.callees == nil {
			fb.callees = map[*bytecode.Function]*jitFunc{}
		}
		fb.callees[k] = f
	}
	if whole {
		fb.runs++
	} else {
		fb.windows++
	}
}

// addExits adds the side exits a region took at each pc (Site.Exits).
func (fb *jitFeedback) addExits(pc int, n uint32) {
	fb.mu.Lock()
	if pc >= 0 && pc < len(fb.sites) {
		fb.sites[pc].Exits = satAdd(fb.sites[pc].Exits, n)
	}
	fb.mu.Unlock()
}

// openCallees makes the Call at pc, which a region left by its callee
// guard or its dispatch, polymorphic with the templates it saw so far
// (Site.Callee one template, or a set with room), for the next windows to
// add the ones they see to: the next compile dispatches on all of them
// (jitFBSnap.Callees), or calls when no other came. It reports whether
// it did; else (no room, or a callee that is not a closure) the exits
// count at the site (Site.Exits).
func (fb *jitFeedback) openCallees(pc int) bool {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if pc < 0 || pc >= len(fb.sites) {
		return false
	}
	d := &fb.sites[pc]
	switch d.Callee {
	case nil:
		return false
	case opt.CalleePoly:
		// Room for the next windows' templates, or a template the
		// region's exits added (noteCallee).
		cs := fb.csets[pc]
		if cs == nil || cs.n <= 0 {
			return false
		}
		grew := cs.grew
		cs.grew = false
		return int(cs.n) < opt.MaxPolyCallees || grew
	}
	if fb.csets == nil {
		fb.csets = map[int]*jitCallSet{}
	}
	cs := &jitCallSet{}
	cs.add(d.Callee)
	fb.csets[pc] = cs
	d.Callee = opt.CalleePoly
	return true
}

// noteCallee adds c, the template a region's Call at pc called right
// after the region left there (jitOptExitCall: its dispatch had no such
// template, or its one template's guard failed), to the site's templates:
// the windows, which start at the loop's back edges, never see what a
// loop calls only at its first iteration. f is the template's jitFunc
// (nil: none), which rearmCallee finds among fb's callees.
func (fb *jitFeedback) noteCallee(pc int, c unsafe.Pointer, f *jitFunc) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if pc < 0 || pc >= len(fb.sites) || c == nil {
		return
	}
	if f != nil && c != opt.CalleePoly {
		if fb.callees == nil {
			fb.callees = map[*bytecode.Function]*jitFunc{}
		}
		fb.callees[(*bytecode.Function)(c)] = f
	}
	d := &fb.sites[pc]
	switch {
	case d.Callee == nil || d.Callee == c && c != opt.CalleePoly:
		return
	case d.Callee != opt.CalleePoly:
		if fb.csets == nil {
			fb.csets = map[int]*jitCallSet{}
		}
		cs := &jitCallSet{}
		cs.add(d.Callee)
		fb.csets[pc] = cs
		d.Callee = opt.CalleePoly
	}
	if cs := fb.csets[pc]; cs != nil {
		n := cs.n
		cs.add(c)
		cs.grew = cs.grew || cs.n > n
	}
}

// rearmCallee has the next windows record more frames of callee
// (jitProfFrame records jitProfCalleeRuns of a template, once): a region
// inlining it left at a path those frames never took (opt.ExitCold). The
// template is one fb's windows called, or one their callees called (a
// nested inline), at most jitRearmDepth calls down. It reports whether it
// found the template.
func (fb *jitFeedback) rearmCallee(callee *bytecode.Function) bool {
	if callee == nil {
		return false
	}
	level := []*jitFeedback{fb}
	seen := map[*jitFeedback]bool{fb: true}
	for depth := 0; depth < jitRearmDepth && len(level) > 0; depth++ {
		var next []*jitFeedback
		for _, f := range level {
			f.mu.Lock()
			jf := f.callees[callee]
			if jf == nil {
				for _, c := range f.callees {
					if cfb := c.fb.Load(); cfb != nil && !seen[cfb] {
						seen[cfb] = true
						next = append(next, cfb)
					}
				}
			}
			f.mu.Unlock()
			if jf != nil {
				jf.profRuns.Store(0)
				return true
			}
		}
		level = next
	}
	return false
}

// jitRearmDepth bounds rearmCallee's search: opt inlines at most three
// calls deep.
const jitRearmDepth = 3

// widen makes the kinds of the site at pc less specific, one step per
// call: a region killed for its exits there is compiled again with them.
// First int32 kinds become numbers (int32 or double); then, for a kind
// exit (kind), a result that was only objects becomes object, null or
// undefined: a list's end (while (this.cur != null)), which the window,
// stopped before the loop's last iteration, did not see. It reports
// whether a kind changed.
func (fb *jitFeedback) widen(pc int, kind bool) bool {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if pc < 0 || pc >= len(fb.sites) {
		return false
	}
	s, changed := &fb.sites[pc], false
	for i, k := range s.Kinds {
		if k&opt.KInt32 != 0 && k&opt.KDouble == 0 {
			s.Kinds[i] |= opt.KDouble
			changed = true
		}
	}
	if !changed && kind {
		if k := s.Kinds[0]; k != 0 && k.Only(opt.KObject|opt.KArray|opt.KTypedArray|opt.KFunction) {
			s.Kinds[0] |= opt.KNull | opt.KUndefined
			changed = true
		}
	}
	return changed
}

func satAdd(a, b uint32) uint32 {
	if s := a + b; s >= a {
		return s
	}
	return ^uint32(0)
}

// jitJoinElem joins two element kinds of typed arrays; had tells whether
// a holds one already.
func jitJoinElem(a, b uint8, had bool) uint8 {
	switch {
	case !had:
		return b
	case a == b:
		return a
	}
	return opt.ElemPoly
}

// jitCallSet is the templates a Call site called once it called several
// (opt.PolyCalleeFeedback): the n first in fns; n < 0 once it called more
// than opt.MaxPolyCallees or a function that is not a bytecode closure.
type jitCallSet struct {
	fns  [opt.MaxPolyCallees]unsafe.Pointer
	n    int8
	grew bool // noteCallee added a template since openCallees last looked
}

// add adds the Site.Callee c (nil: nothing).
func (cs *jitCallSet) add(c unsafe.Pointer) {
	switch {
	case cs.n < 0 || c == nil:
		return
	case c == opt.CalleePoly:
		cs.n = -1
		return
	}
	for _, x := range cs.fns[:cs.n] {
		if x == c {
			return
		}
	}
	if int(cs.n) == len(cs.fns) {
		cs.n = -1
		return
	}
	cs.fns[cs.n] = c
	cs.n++
}

func jitJoinCallee(a, b unsafe.Pointer) unsafe.Pointer {
	switch {
	case b == nil || a == b:
		return a
	case a == nil:
		return b
	}
	return opt.CalleePoly
}

// snapshot returns a copy of the table for a compile.
func (fb *jitFeedback) snapshot() *jitFBSnap {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	s := &jitFBSnap{sites: append([]opt.Site(nil), fb.sites...), back: append([]uint32(nil), fb.back...)}
	if len(fb.csets) > 0 {
		s.csets = make(map[int]jitCallSet, len(fb.csets))
		for pc, cs := range fb.csets {
			s.csets[pc] = *cs
		}
	}
	if len(fb.callees) > 0 {
		s.callees = make(map[*bytecode.Function]*jitFunc, len(fb.callees))
		for k, f := range fb.callees {
			s.callees[k] = f
		}
	}
	return s
}

// jitFBSnap is a snapshot of a template's feedback: what a compile reads
// (opt.Feedback, opt.CalleeFeedback).
type jitFBSnap struct {
	sites   []opt.Site
	back    []uint32
	callees map[*bytecode.Function]*jitFunc
	csets   map[int]jitCallSet
	csnaps  map[*bytecode.Function]*jitFBSnap
}

func (s *jitFBSnap) Site(pc int) opt.Site {
	if pc < 0 || pc >= len(s.sites) {
		return opt.Site{}
	}
	return s.sites[pc]
}

func (s *jitFBSnap) BackEdges(pc int) uint32 {
	if pc < 0 || pc >= len(s.back) {
		return 0
	}
	return s.back[pc]
}

// Callees returns the templates the polymorphic Call at pc called, when
// they were at most opt.MaxPolyCallees closures (opt.PolyCalleeFeedback).
func (s *jitFBSnap) Callees(pc int) []*bytecode.Function {
	cs, ok := s.csets[pc]
	if !ok || cs.n < 2 {
		return nil
	}
	fns := make([]*bytecode.Function, cs.n)
	for i := range fns {
		fns[i] = (*bytecode.Function)(cs.fns[i])
	}
	return fns
}

// CalleeFeedback returns the feedback of a callee the snapshot's windows
// called (and asked to record its own), when it has some.
func (s *jitFBSnap) CalleeFeedback(callee *bytecode.Function) opt.Feedback {
	if c, ok := s.csnaps[callee]; ok {
		if c == nil {
			return nil
		}
		return c
	}
	var c *jitFBSnap
	if f := s.callees[callee]; f != nil {
		if fb := f.fb.Load(); fb != nil && len(fb.sites) == len(callee.Code) {
			fb.mu.Lock()
			runs := fb.runs
			fb.mu.Unlock()
			if runs > 0 {
				c = fb.snapshot()
			}
		}
	}
	if s.csnaps == nil {
		s.csnaps = map[*bytecode.Function]*jitFBSnap{}
	}
	s.csnaps[callee] = c
	if c == nil {
		return nil
	}
	return c
}

var (
	_ opt.Feedback       = (*jitFBSnap)(nil)
	_ opt.CalleeFeedback = (*jitFBSnap)(nil)
)

// jitKindOf returns the feedback kind of v and, for a typed array, its
// element kind.
func jitKindOf(v Value) (opt.Kinds, uint8) {
	if v.ptr == nil {
		switch v.bits {
		case bitsTrue, bitsFalse:
			return opt.KBool, 0
		case bitsUndefined:
			return opt.KUndefined, 0
		case bitsNull:
			return opt.KNull, 0
		}
		if v.bits>>48 == reservedPrefix>>48 {
			return opt.KOther, 0 // a hole or another special
		}
		if _, ok := v.IsInt32(); ok {
			return opt.KInt32, 0
		}
		return opt.KDouble, 0
	}
	switch v.bits {
	case tagString:
		return opt.KString, 0
	case tagObject:
		o := (*Object)(v.ptr)
		switch o.class {
		case ClassObject:
			if o.flags&flagDict == 0 {
				return opt.KObject, 0
			}
		case ClassArray:
			if o.bits&bitInlineElems != 0 {
				return opt.KArray, 0
			}
		case ClassTypedArray:
			return opt.KTypedArray, uint8((*typedArrayObject)(unsafe.Pointer(o)).ta.kind)
		case ClassFunction:
			return opt.KFunction, 0
		}
	}
	return opt.KOther, 0
}

// jitProfOps are an instruction's feedback registers (opt.SiteOperands):
// the result, the first and the second operand, -1 for none; env is the
// slot of the environment recorded in the second position instead
// (opt.SiteEnvOperand), -1 for none.
type jitProfOps struct{ res, p1, p2, env int16 }

// jitProf is a profiling window: jitProfRun's hook and what it recorded.
type jitProf struct {
	// Where the frame stopped (jitProfRun's results).
	pc    int
	env   *Env
	depth int

	code    []uint32
	ops     []jitProfOps
	sites   []opt.Site
	back    []uint32
	callees map[*bytecode.Function]*jitFunc
	csets   map[int]*jitCallSet // the templates of the Calls that called several, by pc
	last    int                 // the instruction the hook saw last, -1 before the first

	stop     int // the pc the window stops at (a loop's header), -1 for none
	iters    int // arrivals at stop
	maxIters int
	steps    int
	maxSteps int // 0: no bound (a whole callee frame)

	// The frame's registers as the hook reads them (at, frame): nregs of
	// st's stack from base, sliced while the stack's array was stack.
	regs  []Value
	nregs int
	stack *Value
	st    *interpState
	base  int
}

// newJITProf returns a window over the code of fn.
func newJITProf(fn *bytecode.Function, stop, maxIters, maxSteps int) *jitProf {
	n := len(fn.Code)
	return &jitProf{code: fn.Code, nregs: int(fn.NumRegs), ops: jitProfOpsOf(fn), sites: make([]opt.Site, n), back: make([]uint32, n),
		last: -1, stop: stop, maxIters: maxIters, maxSteps: maxSteps}
}

// jitProfOpsOf returns the feedback registers of every instruction of fn
// (a window's few thousand steps cost more).
func jitProfOpsOf(fn *bytecode.Function) []jitProfOps {
	ops := make([]jitProfOps, len(fn.Code))
	for pc := 0; pc < len(fn.Code); pc += 1 + bytecode.Op(fn.Code[pc]).ExtraWords() {
		res, p1, p2 := opt.SiteOperands(fn, pc)
		ops[pc] = jitProfOps{int16(res), int16(p1), int16(p2), int16(opt.SiteEnvOperand(fn, pc))}
	}
	return ops
}

// frame points the hook at the frame jitProfRun runs: its registers from
// base in st's stack (jitProfOp, before the call).
func (p *jitProf) frame(st *interpState, base int) {
	p.st, p.base = st, base
	p.regs, p.stack = st.stack[base:base+p.nregs], unsafe.SliceData(st.stack)
}

// at is the hook: it records the result of the instruction it saw last
// and the operands of the one at pc (env the frame's environment), and
// reports whether the frame stops before pc.
//
// It reads the frame's registers through a slice of the stack (p.regs,
// frame), with Go's bounds checks, not through run's window, in either
// build: the checked build checks a window's accesses against the layout
// of the instruction being run, which these reads fall outside of.
// jitProfRun calls it after the dispatch of the instruction at pc (the
// checked copy's), and reads the result of the one before it, which pc's
// layout need not name. Every register it reads is an operand of an
// instruction bytecode.VerifyRegisters walked (opt.SiteOperands; a Call's
// this is A+1 of its call block, in the verified run), so below NumRegs,
// and the frame's registers are in the stack while it runs: the bounds
// checks never fail, and catch a read that would. The slice is taken
// again when the stack moved (a call the frame made grew it), so a read
// never sees a register's old copy; a step costs that check, two loads
// and a compare, where slicing the stack at every step cost ~19
// instructions (6 % of a recorded frame).
//
//go:noinline
func (p *jitProf) at(pc int, env *Env) bool {
	if unsafe.SliceData(p.st.stack) != p.stack {
		p.frame(p.st, p.base)
	}
	regs := p.regs
	if l := p.last; l >= 0 {
		if res := p.ops[l].res; res >= 0 {
			k, _ := jitKindOf(regs[res])
			p.sites[l].Kinds[0] |= k
		}
		w := p.code[l]
		if op := bytecode.Op(w); op.Jumps() {
			if t := bytecode.JumpTarget(l, w); t <= l && t == pc {
				p.back[l]++
			}
		}
	}
	if pc == p.stop {
		p.iters++ // the window starts there: its first arrival is not an iteration
	}
	if p.maxSteps > 0 && (p.steps >= p.maxSteps || pc == p.stop && p.iters > p.maxIters) {
		return true
	}
	p.steps++
	s := &p.sites[pc]
	s.Count = satAdd(s.Count, 1)
	o := p.ops[pc]
	if o.p1 >= 0 {
		k, e := jitKindOf(regs[o.p1])
		if k == opt.KTypedArray {
			s.Elem = jitJoinElem(s.Elem, e, s.Kinds[1]&opt.KTypedArray != 0)
		}
		s.Kinds[1] |= k
	}
	if o.p2 >= 0 {
		k, _ := jitKindOf(regs[o.p2])
		s.Kinds[2] |= k
	} else if o.env >= 0 && env != nil && int(o.env) < len(env.slots()) {
		k, _ := jitKindOf(env.slots()[o.env])
		s.Kinds[2] |= k
	}
	w := p.code[pc]
	if op := bytecode.Op(w); op == bytecode.Call || op == bytecode.New {
		c := p.callee(regs[bytecode.DecodeA(w)])
		if old := s.Callee; op == bytecode.Call && old != nil && (old != c || c == opt.CalleePoly) {
			// A second callee (or another that is not a closure): the
			// site's templates from here on.
			cs := p.csets[pc]
			if cs == nil {
				if p.csets == nil {
					p.csets = map[int]*jitCallSet{}
				}
				cs = &jitCallSet{}
				cs.add(old)
				p.csets[pc] = cs
			}
			cs.add(c)
		}
		s.Callee = jitJoinCallee(s.Callee, c)
	}
	p.last = pc
	return false
}

// callee returns the Site.Callee of a call of fn: its template when it is
// a bytecode closure, else CalleePoly. A closure whose template could be
// inlined is asked to record its feedback (jitFunc.profWant).
func (p *jitProf) callee(fn Value) unsafe.Pointer {
	c, f := jitCalleeOf(fn)
	if f != nil {
		if p.callees == nil {
			p.callees = map[*bytecode.Function]*jitFunc{}
		}
		p.callees[(*bytecode.Function)(c)] = f
		if f.profRuns.Load() < jitProfCalleeRuns {
			jitProfAsk(fn, f)
		}
	}
	return c
}

// jitCalleeOf returns the Site.Callee of a call of fn, its template when
// it is a bytecode closure (else CalleePoly), and the template's jitFunc.
func jitCalleeOf(fn Value) (unsafe.Pointer, *jitFunc) {
	if !fn.IsObject() || fn.AsObject().class != ClassFunction {
		return opt.CalleePoly, nil
	}
	fd := fn.AsObject().funcData()
	if !fd.isBytecode() || fd.meta == nil {
		return opt.CalleePoly, nil
	}
	return unsafe.Pointer(fd.code), jitFuncOf(fd.meta)
}

// jitProfAsk has the next call of fn (a closure of f's template) made in
// Go record the frame's feedback when its template could be inlined.
func jitProfAsk(fn Value, f *jitFunc) {
	fd := fn.AsObject().funcData()
	if !jitInlineCandidate(fd.code) {
		return
	}
	f.profWant.Store(true)
	if fd.kind == FuncBytecode {
		// jitEnterFrame gave the closure the plain kind (code it runs
		// in run): back to funcJIT, so that the call, made in Go, takes
		// a session that records its feedback (jitProfFrame); after its
		// runs it is plain again.
		fd.kind = funcJIT
	}
}

// jitProfCalleeRuns is the number of a callee's frames recorded for its
// feedback.
const jitProfCalleeRuns = 4

// jitInlineCandidate reports whether code may be inlined by the D tier
// (internal/jit/opt's inlinable, without the arguments' count): small, no
// loop. A callee that calls is inlined only with its calls inlined into it
// (opt's nested inlining), so it records its feedback too: the window's
// profiled frames of it ask the same of their callees.
func jitInlineCandidate(code *bytecode.Function) bool {
	if code.Generator || code.Async || code.HasRest || code.HasArguments || code.NewTarget ||
		len(code.CaptureLayout) > 0 || code.Extra != nil || len(code.Handlers) > 0 {
		return false
	}
	switch code.Kind {
	case bytecode.KindNormal, bytecode.KindMethod, bytecode.KindArrow:
	default:
		return false
	}
	n := 0
	for pc := 0; pc < len(code.Code); pc += 1 + bytecode.Op(code.Code[pc]).ExtraWords() {
		if n++; n > jitOptMaxInline {
			return false
		}
		switch op := bytecode.Op(code.Code[pc]); op {
		case bytecode.New, bytecode.CallSpread, bytecode.CallEval, bytecode.Closure, bytecode.Throw:
			return false
		default:
			if jitBackward(code.Code, pc) {
				return false
			}
		}
	}
	return true
}

// jitProfOp runs t's frame from pc through jitProfRun with the window p,
// as jitStepOp runs one instruction: on t's registers published into the
// interpreter's stack, back into the frame array when the window stops.
// It returns where native code continues (the baseline's code of the pc
// the window stopped at, or, when t ended in Go, its caller's after the
// call or a handler), or done with the session's result.
func (r *Realm) jitProfOp(frames []Value, ctx *jitCtx, s *jitSess, t *jitTop, pc int, p *jitProf) (addr uintptr, res Value, done bool, err error) {
	st := &r.interp
	r.jitPublishOp(frames, ctx, s, t, pc)
	fi, base := s.fi0+t.k, s.base0+t.f-jitRegBase
	nr := int(t.fd.code.NumRegs)
	st.frames[fi].pc = uint32(pc | jitRecDepthOf(frames, t.rec)<<genDepthShift)
	p.pc = -1
	p.frame(st, base)
	res, err = r.jitProfRun(fi, t.fd, base, (*Env)(frames[t.rec+2].ptr), frames[t.rec+1], t.fn, p)
	if p.pc >= 0 {
		copy(frames[t.f:t.f+nr], st.stack[base:base+nr])
		frames[t.rec+2].ptr = unsafe.Pointer(p.env)
		jitRecSetDepth(frames, t.rec, p.depth)
		return t.c.at(p.pc), Value{}, false, nil
	}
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

// jitProfWanted reports whether the session about to run c's first frame
// records the frame's feedback (a callee a profiling window asked).
func jitProfWanted(f *jitFunc) bool {
	return f != nil && f.profWant.Load()
}

// jitProfFrame records the feedback of the template of t, the session's
// first frame, by running the whole frame through jitProfRun.
func (r *Realm) jitProfFrame(frames []Value, ctx *jitCtx, s *jitSess, t *jitTop, f *jitFunc) (addr uintptr, res Value, done bool, err error) {
	code := t.fd.code
	p := newJITProf(code, -1, 0, 0)
	addr, res, done, err = r.jitProfOp(frames, ctx, s, t, 0, p)
	f.feedbackOf(len(code.Code)).merge(p, true)
	if f.profRuns.Add(1) >= jitProfCalleeRuns {
		f.profWant.Store(false)
		jitOptFuncRecorded(f, t.c, code)
	}
	return
}

// jitFuncProf is the D tier's part of jitFunc.
type jitFuncProf struct {
	fb       atomic.Pointer[jitFeedback]
	profWant atomic.Bool   // a profiling window asked for this template's feedback (jitProfFrame)
	profRuns atomic.Uint32 // frames recorded by jitProfFrame
	regWant  atomic.Bool   // the recorded frames are for the function region (jitOptFunc)
	fuel     atomic.Int64  // the fuel the template's last session left (jitRun)
}
