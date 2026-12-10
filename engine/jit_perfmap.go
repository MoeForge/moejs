//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/masm"
)

// MOEJS_JIT_PERFMAP=1 writes /tmp/perf-<pid>.map, which perf report reads
// to name samples in native code: one symbol per instruction's inline code
// ("jit fn+pc Op"), one per instruction's out-of-line code ("jit fn+pc Op
// ool": what its template deferred), and the code's shared stubs ("jit fn
// leave", "jit fn native", "jit fn poly", "jit fn polyget", "jit fn
// typedget", "jit fn stubs" for the rest).
// MOEJS_JIT_DUMP=dir also writes each function's code to
// dir/<fn>-<address>.bin (objdump -D -b binary). Profiling aids; nothing
// reads them back.
var jitPerfMap = struct {
	sync.Mutex
	on   bool
	dump string
	f    *os.File
}{on: os.Getenv("MOEJS_JIT_PERFMAP") == "1" || os.Getenv("MOEJS_JIT_DUMP") != "", dump: os.Getenv("MOEJS_JIT_DUMP")}

// jitMarkAsm is the assembler a function is lowered through while the
// perf map is on: it records where the code each deferred function emits
// starts and which instruction deferred it (code a deferred function
// defers belongs to the same instruction).
type jitMarkAsm struct {
	masm.Assembler
	L     *Lower
	cur   int // the pc whose deferred code is being emitted, -1 outside
	marks []jitMark
}

type jitMark struct {
	off int
	pc  int
}

func (a *jitMarkAsm) Defer(f func()) {
	pc := a.cur
	if pc < 0 {
		pc = a.L.pc
	}
	a.Assembler.Defer(func() {
		a.marks = append(a.marks, jitMark{a.Pos(), pc})
		prev := a.cur
		a.cur = pc
		f()
		a.cur = prev
	})
}

func jitWritePerfMap(c *jitCode, code *bytecode.Function, L *Lower, bytes []byte) {
	if !jitPerfMap.on {
		return
	}
	jitPerfMap.Lock()
	defer jitPerfMap.Unlock()
	if jitPerfMap.f == nil {
		f, err := os.OpenFile(fmt.Sprintf("/tmp/perf-%d.map", os.Getpid()), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			jitPerfMap.on = false
			return
		}
		jitPerfMap.f = f
	}
	name := code.Name
	if name == "" {
		name = "anon"
	}
	if jitPerfMap.dump != "" {
		_ = os.WriteFile(filepath.Join(jitPerfMap.dump, fmt.Sprintf("%s-%x.bin", name, c.addr)), bytes, 0o644)
	}
	// Spans in offset order; the code between two starts belongs to the
	// first.
	type span struct {
		off  int
		name string
	}
	var spans []span
	for pc, off := range c.pcs {
		if off != jitNoPC {
			spans = append(spans, span{int(off), fmt.Sprintf("%s+%d %v", name, pc, bytecode.Op(code.Code[pc]))})
		}
	}
	end := L.A.LabelOffset(L.end)
	spans = append(spans, span{end, name + " stubs"})
	if L.marks != nil {
		for _, k := range L.marks.marks {
			if k.off >= end {
				spans = append(spans, span{k.off, fmt.Sprintf("%s+%d %v ool", name, k.pc, bytecode.Op(code.Code[k.pc]))})
			}
		}
	}
	if L.hasLv {
		spans = append(spans, span{L.A.LabelOffset(L.leave), name + " leave"})
	}
	if L.hasNat {
		spans = append(spans, span{L.A.LabelOffset(L.nat), name + " native"})
	}
	if L.hasPoly {
		spans = append(spans, span{L.A.LabelOffset(L.poly), name + " poly"})
	}
	if L.hasPolyGet {
		spans = append(spans, span{L.A.LabelOffset(L.polyGet), name + " polyget"})
	}
	if L.hasTypedGet {
		spans = append(spans, span{L.A.LabelOffset(L.typedGet), name + " typedget"})
	}
	// Named stubs win over the deferred function they start.
	sort.SliceStable(spans, func(i, j int) bool { return spans[i].off < spans[j].off })
	if c.entry != 0 && len(spans) > 0 {
		fmt.Fprintf(jitPerfMap.f, "%x %x jit %s entry\n", c.addr, spans[0].off, name)
	}
	for i, s := range spans {
		next := len(bytes)
		j := i + 1
		for j < len(spans) && spans[j].off == s.off {
			j++
		}
		if j > i+1 {
			continue // an empty span or one a later name at the same start takes
		}
		if j < len(spans) {
			next = spans[j].off
		}
		if next > s.off {
			fmt.Fprintf(jitPerfMap.f, "%x %x jit %s\n", c.addr+uintptr(s.off), next-s.off, s.name)
		}
	}
}
