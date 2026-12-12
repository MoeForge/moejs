package jitdiff

import (
	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/compiler"
	"github.com/MoeForge/moejs/syntax"
)

// OpCensus counts what the compiler makes of a set of programs: how often
// each opcode occurs, and how many functions hold an op that keeps the
// JIT away from the whole function (a with statement, a direct eval) or
// suspend it (generators and async functions). It checks that the
// generator reaches the ops the JIT has templates for.
type OpCensus struct {
	Programs  int
	Functions int
	Ops       [bytecode.OpCount]int // occurrences of each opcode
	FuncsWith [bytecode.OpCount]int // functions that hold each opcode
	Errors    int                   // programs that did not compile
}

// Add compiles src and counts it.
func (c *OpCensus) Add(src string) {
	c.Programs++
	s, err := syntax.ParseScript("prog.js", src, syntax.Options{})
	if err != nil {
		c.Errors++
		return
	}
	fn, err := compiler.CompileScript(s)
	if err != nil {
		c.Errors++
		return
	}
	var walk func(*bytecode.Function)
	walk = func(f *bytecode.Function) {
		c.Functions++
		var seen [bytecode.OpCount]bool
		for pc := 0; pc < len(f.Code); {
			op := bytecode.Op(f.Code[pc])
			if int(op) < bytecode.OpCount {
				c.Ops[op]++
				seen[op] = true
			}
			pc += 1 + op.ExtraWords()
		}
		for op, ok := range seen {
			if ok {
				c.FuncsWith[op]++
			}
		}
		for _, ch := range f.Children {
			walk(ch)
		}
	}
	walk(fn)
}
