package opt

import (
	"sort"

	"github.com/MoeForge/moejs/bytecode"
)

// RegionSpec names a region of a function to compile: the pcs it covers
// and the pc it is entered at. A loop region covers the loop's body
// (every pc on a path from the header back to the header) and is entered
// at the header; a function region covers the whole function and is
// entered at pc 0.
type RegionSpec struct {
	Entry int
	// PCs lists the instruction pcs of the region in increasing order.
	PCs []int
	// Loop reports a loop region; Latch is the pc of its back-edge
	// instruction.
	Loop  bool
	Latch int
	// Hotness orders candidate regions: back edges for a loop, the
	// entry's execution count for a function.
	Hotness uint32
}

// insn is one decoded instruction of a function.
type insn struct {
	pc   int
	op   bytecode.Op
	w    uint32
	x    [2]uint32 // extra words
	next int       // pc of the next instruction, len(code) past the last
}

// decode returns the instructions of fn in pc order, and the index of each
// pc's instruction (-1 for a pc inside an instruction).
func decode(fn *bytecode.Function) ([]insn, []int) {
	code := fn.Code
	var ins []insn
	index := make([]int, len(code)+1)
	for i := range index {
		index[i] = -1
	}
	for pc := 0; pc < len(code); {
		op := bytecode.DecodeOp(code[pc])
		n := op.ExtraWords()
		in := insn{pc: pc, op: op, w: code[pc]}
		for k := 0; k < n && pc+1+k < len(code); k++ {
			in.x[k] = code[pc+1+k]
		}
		in.next = pc + 1 + n
		index[pc] = len(ins)
		ins = append(ins, in)
		pc = in.next
	}
	index[len(code)] = len(ins)
	return ins, index
}

// successors returns the pcs an instruction may continue at: none for a
// return or throw, the jump target and (for a conditional) the fall
// through, else the next pc.
func (in *insn) successors() []int {
	a, b, n := in.succPCs()
	if n == 0 {
		return nil
	}
	pcs := []int{a, b}
	return pcs[:n:n]
}

// succPCs is successors without a slice: the first n of a and b.
func (in *insn) succPCs() (a, b, n int) {
	switch in.op {
	case bytecode.Ret, bytecode.RetUndef, bytecode.Throw, bytecode.ThrowError, bytecode.ThrowConstAssign:
		return 0, 0, 0
	case bytecode.Jmp:
		return bytecode.JumpTarget(in.pc, in.w), 0, 1
	}
	if in.op.Jumps() {
		return in.next, bytecode.JumpTarget(in.pc, in.w), 2
	}
	return in.next, 0, 1
}

// cfg is the control flow graph of a function over its instructions, and
// what each instruction reads and writes.
//
// It has two kinds of edges. succ and pred are the normal flow: jumps,
// branches, falling through. exc lists, for an instruction inside
// protected ranges, the handlers it may throw to: an exception, or an exit
// of a region inside the range that the baseline continues at and that
// throws there. An analysis of what registers hold or need walks both
// (liveness, constantsAt), with the registers each instruction writes from
// reads and writes (regRW: bytecode.RegisterWrites, the callee window of
// an overlapping call), never a list of its own. The shape of a region
// (dominators, loops, block starts) follows the normal flow only: an
// exception leaves the region, and the baseline runs its handler.
type cfg struct {
	fn    *bytecode.Function
	ins   []insn
	index []int
	succ  [][]int // normal flow, by instruction index
	pred  [][]int
	exc   [][]excEdge // by instruction index; nil without handlers

	reads, writes []regSet // regRW, by instruction index
}

// excEdge is an edge from an instruction inside a protected range to its
// handler: to is the handler's first instruction, sets the registers the
// unwinding writes before it runs (the thrown value, a finally's
// completion kind and value). The instruction may throw before it writes
// its own registers or after.
type excEdge struct {
	to   int
	sets regSet
}

func buildCFG(fn *bytecode.Function) *cfg {
	g := flowCFG(fn)
	ins, index := g.ins, g.index
	g.reads = make([]regSet, len(ins))
	g.writes = make([]regSet, len(ins))
	for i := range ins {
		g.reads[i], g.writes[i] = regRW(&ins[i], int(fn.NumRegs))
	}
	for _, h := range fn.Handlers {
		if int(h.Handler) >= len(fn.Code) || index[h.Handler] < 0 {
			continue
		}
		e := excEdge{to: index[h.Handler]}
		n := 1 // HandlerCatch: the thrown value in R[Reg]
		if h.Kind == bytecode.HandlerFinally {
			n = 2 // the completion kind in R[Reg], the value in R[Reg+1]
		}
		for r := int(h.Reg); r < int(h.Reg)+n && r < 256; r++ {
			e.sets.add(r)
		}
		for i := range ins {
			if pc := ins[i].pc; pc >= int(h.Start) && pc < int(h.End) {
				if g.exc == nil {
					g.exc = make([][]excEdge, len(ins))
				}
				g.exc[i] = append(g.exc[i], e)
			}
		}
	}
	return g
}

// flowCFG is the normal flow of fn alone (succ and pred), what the shape
// of a region follows (SelectRegions): buildCFG adds the handler edges
// and the registers each instruction reads and writes. An instruction has
// two successors at most: the successors of all are in one array, and
// the predecessors, counted first, in another.
func flowCFG(fn *bytecode.Function) *cfg {
	ins, index := decode(fn)
	g := &cfg{fn: fn, ins: ins, index: index}
	n := len(ins)
	g.succ = make([][]int, n)
	g.pred = make([][]int, n)
	succ := make([]int, 0, 2*n)
	npred := make([]int, n)
	for i := range ins {
		a, b, k := ins[i].succPCs()
		pcs := [2]int{a, b}
		start := len(succ)
		for _, pc := range pcs[:k] {
			if pc < 0 || pc > len(fn.Code) {
				continue
			}
			j := index[pc]
			if j < 0 || j >= n {
				continue
			}
			succ = append(succ, j)
			npred[j]++
		}
		if len(succ) > start {
			g.succ[i] = succ[start:len(succ):len(succ)]
		}
	}
	pred := make([]int, len(succ))
	off := 0
	for j, c := range npred {
		if c > 0 {
			g.pred[j] = pred[off : off : off+c]
			off += c
		}
	}
	for i := range ins {
		for _, j := range g.succ[i] {
			g.pred[j] = append(g.pred[j], i)
		}
	}
	return g
}

// excOf returns the handlers instruction i may throw to.
func (g *cfg) excOf(i int) []excEdge {
	if g.exc == nil {
		return nil
	}
	return g.exc[i]
}

// loop is a natural loop: the header, the latch (the instruction with the
// back edge) and the body (instruction indices, header included).
type loop struct {
	header, latch int
	body          []int
	set           []uint64 // the body, a bit per instruction index (has)
}

// has reports whether instruction i is in l's body.
func (l *loop) has(i int) bool {
	w := i >> 6
	return i >= 0 && w < len(l.set) && l.set[w]&(1<<(uint(i)&63)) != 0
}

// dominators computes the immediate dominator of every reachable
// instruction (Cooper, Harvey and Kennedy's iterative algorithm), and
// each one's place in reverse postorder (-1 for an unreachable one).
func (g *cfg) dominators() (idom, rpo []int) {
	n := len(g.ins)
	idom = make([]int, n)
	for i := range idom {
		idom[i] = -1
	}
	if n == 0 {
		return idom, nil
	}
	// Reverse postorder.
	order := make([]int, 0, n)
	seen := make([]bool, n)
	// A depth-first walk with a stack of its own (a function of many
	// instructions costs no goroutine stack): node, next successor.
	type frame struct{ i, next int }
	seen[0] = true
	stack := []frame{{0, 0}}
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		if top.next < len(g.succ[top.i]) {
			s := g.succ[top.i][top.next]
			top.next++
			if !seen[s] {
				seen[s] = true
				stack = append(stack, frame{s, 0})
			}
			continue
		}
		order = append(order, top.i)
		stack = stack[:len(stack)-1]
	}
	rpo = make([]int, n)
	for i := range rpo {
		rpo[i] = -1
	}
	for k := range order {
		rpo[order[len(order)-1-k]] = k
	}
	idom[0] = 0
	intersect := func(a, b int) int {
		for a != b {
			for rpo[a] > rpo[b] {
				a = idom[a]
			}
			for rpo[b] > rpo[a] {
				b = idom[b]
			}
		}
		return a
	}
	changed := true
	for changed {
		changed = false
		for k := len(order) - 2; k >= 0; k-- {
			i := order[k]
			var nd = -1
			for _, p := range g.pred[i] {
				if !seen[p] || idom[p] < 0 {
					continue
				}
				if nd < 0 {
					nd = p
				} else {
					nd = intersect(nd, p)
				}
			}
			if nd >= 0 && idom[i] != nd {
				idom[i] = nd
				changed = true
			}
		}
	}
	return idom, rpo
}

// dominates reports whether a dominates b.
func dominates(idom []int, a, b int) bool {
	for b >= 0 {
		if a == b {
			return true
		}
		if idom[b] == b {
			return false
		}
		b = idom[b]
	}
	return false
}

// loops finds the natural loops of g: one per back edge (an edge whose
// target dominates its source), merged when they share a header.
//
// Only an edge back in reverse postorder (rpo[s] <= rpo[i]) can be one: a
// depth-first walk from the entry reaches i through every dominator of i,
// so each comes before i in reverse postorder. The test saves the walk up
// the dominator tree for every other edge, the most by far: in a long
// loop body each instruction's chain of dominators is as long as the
// code before it.
func (g *cfg) loops() []*loop {
	idom, rpo := g.dominators()
	var byHeader map[int]*loop
	var out []*loop
	var stack []int
	words := (len(g.ins) + 63) / 64
	for i := range g.ins {
		for _, s := range g.succ[i] {
			if idom[s] < 0 || rpo[s] > rpo[i] || !dominates(idom, s, i) {
				continue
			}
			l := byHeader[s]
			if l == nil {
				l = &loop{header: s, latch: i, body: []int{s}, set: make([]uint64, words)}
				l.set[s>>6] |= 1 << (uint(s) & 63)
				if byHeader == nil {
					byHeader = map[int]*loop{}
				}
				byHeader[s] = l
				out = append(out, l)
			} else if g.ins[i].pc > g.ins[l.latch].pc {
				l.latch = i
			}
			// Everything that reaches the latch without passing the header.
			stack = append(stack[:0], i)
			for len(stack) > 0 {
				x := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if l.has(x) {
					continue
				}
				l.set[x>>6] |= 1 << (uint(x) & 63)
				l.body = append(l.body, x)
				stack = append(stack, g.pred[x]...)
			}
		}
	}
	for _, l := range out {
		sort.Ints(l.body)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].header < out[j].header })
	return out
}

// SelectRegions returns the candidate regions of fn, hottest first: every
// loop with at least Options.MinBackEdges back edges (outermost first
// among nested loops of equal hotness), then the whole function when it
// is within Options.MaxFunctionOps instructions.
func SelectRegions(fn *bytecode.Function, fb Feedback, opts Options) []RegionSpec {
	g := flowCFG(fn)
	var out []RegionSpec
	for _, l := range g.loops() {
		hpc := g.ins[l.header].pc
		// The loop's hotness: the back edges of the bytecode's own
		// negative jumps inside it (the rotated condition's, or a Jmp's).
		var n uint32
		for _, i := range l.body {
			in := &g.ins[i]
			if (in.op.Jumps() || in.op == bytecode.Jmp) && bytecode.DecodeSBx(in.w) < 0 {
				n += fb.BackEdges(in.pc)
			}
		}
		if n < opts.MinBackEdges {
			continue
		}
		pcs := make([]int, 0, len(l.body))
		for _, i := range l.body {
			pcs = append(pcs, g.ins[i].pc)
		}
		out = append(out, RegionSpec{Entry: hpc, PCs: pcs, Loop: true, Latch: g.ins[l.latch].pc, Hotness: n})
	}
	if opts.MaxFunctionOps > 0 && len(g.ins) <= opts.MaxFunctionOps {
		pcs := make([]int, len(g.ins))
		for i := range g.ins {
			pcs[i] = g.ins[i].pc
		}
		out = append(out, RegionSpec{Entry: 0, PCs: pcs, Hotness: fb.Site(0).Count})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Hotness != out[j].Hotness {
			return out[i].Hotness > out[j].Hotness
		}
		return len(out[i].PCs) > len(out[j].PCs)
	})
	return out
}
