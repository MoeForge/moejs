package opt

// analyze runs the analyses over the built IR: the guards and loads
// earlier ones on every path compute (mergeRegion), common subexpressions
// in blocks, use counts, range analysis of int32 values (which drops provable
// overflow, -0 and bounds checks), the loads that may truncate, and the
// linear-scan register allocation.
func (b *builder) analyze(tr targetRegs) {
	if !b.opts.NoMerge {
		mergeRegion(b.f, &b.stats)
	}
	cse(b.f)
	countUses(b.f)
	rangeAnalysis(b)
	countUses(b.f) // the guards range analysis dropped took their write-backs
	truncateLoads(b.f)
	b.f.allocate(tr)
}

func countUses(f *Func) {
	for _, blk := range f.Blocks {
		for _, v := range blk.Vals {
			v.uses = 0
		}
	}
	for _, blk := range f.Blocks {
		for _, v := range blk.Vals {
			for _, a := range v.Args {
				if a != nil {
					a.uses++
				}
			}
			for _, w := range v.Writes {
				w.Val.uses++
			}
		}
	}
}
