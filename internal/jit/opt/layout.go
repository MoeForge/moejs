package opt

import "sort"

// irLoop is a loop of the IR: its header block and its member blocks,
// laid out contiguously from the header (layout).
type irLoop struct {
	header *Block
	blocks map[*Block]bool
	size   int // of the bytecode body, for innermost-ness
	// start and end are the positions of the loop after numbering.
	start, end int
}

// markLoops computes the loops of the IR from the bytecode's natural
// loops: a block belongs to the loop whose bytecode body holds its pc.
// Each block gets its innermost loop and its depth.
func (b *builder) markLoops() {
	f := b.f
	var loops []*irLoop
	for _, l := range b.loopCache {
		hpc := b.g.ins[l.header].pc
		h := b.blockAt[hpc]
		if h == nil || !h.Header {
			continue
		}
		il := &irLoop{header: h, blocks: map[*Block]bool{}, size: len(l.body)}
		for _, blk := range f.Blocks {
			if blk.PC < 0 || blk == b.entry {
				continue
			}
			pc := blk.PC
			if blk.inlCall != 0 {
				pc = blk.inlCall - 1 // a block of a callee inlined at the Call
			}
			idx := -1
			if pc < len(b.g.index) {
				idx = b.g.index[pc]
			}
			if l.has(idx) && !isExitBlock(blk) {
				il.blocks[blk] = true
			}
		}
		il.blocks[h] = true
		loops = append(loops, il)
	}
	for _, blk := range f.Blocks {
		blk.loop = nil
		blk.Depth = 0
		for _, l := range loops {
			if l.blocks[blk] {
				blk.Depth++
				if blk.loop == nil || l.size < blk.loop.size {
					blk.loop = l
				}
			}
		}
	}
	f.loops = loops
}

// isExitBlock reports whether blk only leaves the region.
func isExitBlock(blk *Block) bool {
	return len(blk.Vals) == 1 && blk.Vals[0].Op == OpExit
}

// layout orders the blocks: a reverse postorder from the entry in which,
// at every block, the successors that leave the block's innermost loop
// are visited first (so they come after the loop in the order). Every
// loop is then contiguous from its header, and every forward edge goes
// to a later block.
func (b *builder) layout() {
	f := b.f
	seen := map[*Block]bool{}
	var post []*Block
	// A depth-first walk with a stack of its own (a deep chain of blocks
	// costs no goroutine stack): each frame's successors, those leaving
	// its loop first, and the next to visit.
	type frame struct {
		blk   *Block
		succs []*Block
		next  int
	}
	push := func(stack []frame, blk *Block) []frame {
		seen[blk] = true
		succs := append([]*Block(nil), blk.Succs...)
		if l := blk.loop; l != nil {
			sort.SliceStable(succs, func(i, j int) bool {
				return !l.blocks[succs[i]] && l.blocks[succs[j]]
			})
		}
		return append(stack, frame{blk: blk, succs: succs})
	}
	stack := push(nil, f.Entry)
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		if top.next < len(top.succs) {
			s := top.succs[top.next]
			top.next++
			if !seen[s] {
				stack = push(stack, s)
			}
			continue
		}
		post = append(post, top.blk)
		stack = stack[:len(stack)-1]
	}
	var order []*Block
	for i := len(post) - 1; i >= 0; i-- {
		order = append(order, post[i])
	}
	// Unreachable blocks (none expected) go last.
	for _, blk := range f.Blocks {
		if !seen[blk] {
			order = append(order, blk)
		}
	}
	for i, blk := range order {
		blk.ID = i
	}
	f.Blocks = order
}
