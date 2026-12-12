package jitdiff

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Mutant is a deliberate miscompile for the differential test's self-test
// (bench/scripts/jit_diff_selftest.sh): one line of the engine's JIT
// source, inside one function, replaced so that one opcode gives a wrong
// result for one shape of input when it runs as native code. The
// interpreter of the same binary is untouched, so a differential run of
// the mutated build must report a difference and minimize it to a small
// program, and the clean build must report none. "The test did not fail"
// is evidence only when the test is shown able to fail; the mutants show
// it, for the paths the JIT has: an arithmetic template, a
// compare-and-branch, a property template, the native call entry, and an
// exit helper's Go side.
//
// The mutation is applied with go build -overlay, so no checkout changes.
// A mutant whose line is no longer in the tree (the code changed) is
// stale: Apply fails, and the self-test with it, so that a
// mutant is updated rather than silently dropped.
//
// A mutant with Edits instead of Old and New changes several lines, of one
// or more files (the barrier mutants, which a type block or a branch and
// the store after it make). A mutant with Tests is not one the
// differential test can see (a broken write barrier shows only as a
// collection that frees or misses a live object): the engine tests it
// names must fail with it, under the GC matrix's checkmark cells
// (jit_gcmatrix.sh MUTANTS), and pass without it. jit_diff_selftest.sh
// skips those.
type Mutant struct {
	Name string
	What string // the opcode and the input shape it breaks
	File string // relative to the tree's root
	Func string // the top-level function holding Old ("" for the whole file)
	Old  string // the line, without its indentation; exactly one in Func
	New  string // its replacement (Go statements on one line), indented as Old was
	// Edits are more line changes, each like File, Func, Old and New;
	// New "" deletes the line.
	Edits []Edit
	// Add are whole files added to the build (path relative to the
	// tree's root: content).
	Add map[string]string
	// Tests is a go test -run pattern of engine tests that must fail with
	// this mutant (and pass without it); empty for the differential
	// test's own mutants.
	Tests string
}

// Edit is one change of a Mutant: the lines Old (one or more, separated by
// "\n", each without its indentation, consecutive in the source), exactly
// once inside top-level function Func of File ("" for the whole file),
// become the lines New, indented as Old's first line was; New "" deletes
// them. Several lines name a place where one line alone is not unique.
type Edit struct {
	File, Func, Old, New string
}

// edits are all of m's line changes, the first from File, Func, Old and New.
func (m Mutant) edits() []Edit {
	var es []Edit
	if m.Old != "" {
		es = append(es, Edit{m.File, m.Func, m.Old, m.New})
	}
	return append(es, m.Edits...)
}

// Differential reports whether the differential test (jitdiff and
// FuzzJITDiff) is to catch m, rather than engine tests (Tests).
func (m Mutant) Differential() bool { return m.Tests == "" }

// Mutants are the self-test's miscompiles.
var Mutants = []Mutant{
	{
		Name: "shr-neg",
		What: "Shr (x >> n) of a negative int32 x with n&31 != 0 shifts zeros in, as >>> does",
		File: "engine/jit_ops_arith.go", Func: "jitBitwise",
		Old: "m.Sar(w32, r0, r0, r2)",
		New: "m.Shr(w32, r0, r0, r2)",
	},
	{
		Name: "jle-equal",
		What: "JmpLe, JmpNLe and their immediate forms (a <= b as a branch) take two equal numbers as not <=",
		File: "engine/jit_core_ops.go", Func: "jcJmpCompare",
		Old: "conds := [4]masm.FCond{masm.FLt, masm.FLe, masm.FGt, masm.FGe}",
		New: "conds := [4]masm.FCond{masm.FLt, masm.FLt, masm.FGt, masm.FGe}",
	},
	{
		Name: "streq-nan",
		What: "StrictEq (a === b as a value) of two numbers is true when either is NaN",
		File: "engine/jit_ops_arith.go", Func: "jitStrictEq",
		Old: "m.SetDouble(masm.FEq, r5, f0, f1)",
		New: "m.SetDouble(masm.FEqOrUnordered, r5, f0, f1)",
	},
	{
		Name: "len-ge8",
		What: "GetLen (a.length) of an array of 8 or more elements reads one more",
		File: "engine/jit_ops_props.go", Func: "jitGetLen",
		Old: "m.Load(w32, r2, joMem(r0, joObjAux))",
		New: "m.Load(w32, r2, joMem(r0, joObjAux)); { l := m.NewLabel(); m.BranchCmpImm(masm.Below, w32, r2, 8, l); m.AddImm(w32, r2, r2, 1); m.Bind(l) }",
	},
	{
		Name: "missing-arg-null",
		What: "a natively called function reads a parameter its call does not pass as null, not undefined",
		File: "engine/jit_calls.go", Func: "jitEmitEntry",
		Old: "L.StoreScalarImm(i, bitsUndefined)",
		New: "L.StoreScalarImm(i, bitsNull)",
	},
	{
		Name: "concat-swap",
		// In jitAddLight, the light helper that finishes two strings. In
		// a helper no Add of two strings reaches, the swap would still
		// apply and jitdiff would find nothing: a mutant that applies is
		// not one that runs.
		What: "Add of two strings, which the template finishes in its light helper, concatenates them in reverse order",
		File: "engine/jit_ops_arith.go", Func: "jitAddLight",
		Old: "if r.concatTo(&res, a.AsString(), b.AsString()) != nil {",
		New: "if r.concatTo(&res, b.AsString(), a.AsString()) != nil {",
	},
	{
		// Not a miscompile: a control that each mode's environment
		// reaches its own workers (the bug is in a Go builtin, present in
		// every mode's code, and switched on by the jit0 mode's
		// MOEJS_JIT_OPT=0 only). The self-test's first version had only
		// this one.
		Name: "imul-env",
		What: "Math.imul returns its product plus one for odd products, in processes with MOEJS_JIT_OPT=0 only (a control of the workers' environment, not of the JIT)",
		File: "engine/builtin_math.go", Func: "mathImul",
		Old: "return IntValue(int(a * b)), nil",
		New: "if zzSelftestMut && (a*b)&1 != 0 { return IntValue(int(a*b) + 1), nil }; return IntValue(int(a * b)), nil",
		Add: map[string]string{
			"engine/zz_selftest_mut.go": "package engine\n\nimport \"os\"\n\nvar zzSelftestMut = os.Getenv(\"MOEJS_JIT_OPT\") == \"0\"\n",
		},
	},
	// The write barrier's mutants: the differential test cannot see
	// them, the GC matrix's checkmark cells must (jit_gcmatrix.sh
	// MUTANTS). M3 and M1 break the buffered barrier itself and fail
	// TestJITBarrierStress; MU and N2 pass the stress test and fail the
	// targeted tests they name.
	{
		Name: "wb-M3",
		What: "joStoreValue's buffered path stores over a pointer natively without recording the old word (the deletion barrier's guard dropped), and its scalar store writes both words",
		Edits: []Edit{
			// The buffered path's guard: the unbuffered path has the same
			// line, so it is named with the line before it.
			{File: "engine/jit_ops_common.go", Func: "joStoreValue",
				Old: "scalar := a.NewLabel()\na.BranchCmpMemImm(masm.Ne, w64, joMem(at, 0), 0, miss)",
				New: "scalar := a.NewLabel()"},
			{File: "engine/jit_ops_common.go", Func: "joStoreValue",
				Old: "a.Bind(scalar)\na.Store(w64, joMem(at, 8), bits)",
				New: "a.Bind(scalar)\na.StorePair(joMem(at, 0), ptr, bits)"},
		},
		Tests: "^TestJITBarrierStress$",
	},
	{
		Name: "wb-M1",
		What: "jitWBFlush does not apply the barrier log (the insertion barrier skipped)",
		File: "engine/jit_wb.go", Func: "jitWBFlush",
		Old:   "*(*unsafe.Pointer)(unsafe.Add(unsafe.Pointer(f), -8*int(i))) = nil",
		New:   "_ = i",
		Tests: "^TestJITBarrierStress$",
	},
	{
		Name: "wb-MU",
		What: "the barrier log is uintptr words, which the collector's stack scan does not read",
		Edits: []Edit{
			{File: "engine/jit_wb.go", Old: "jitArrS = jitArr[[jitWBLogS]unsafe.Pointer, [jitFramesS]Value]", New: "jitArrS = jitArr[[jitWBLogS]uintptr, [jitFramesS]Value]"},
			{File: "engine/jit_wb.go", Old: "jitArrM = jitArr[[jitWBLogM]unsafe.Pointer, [jitFramesM]Value]", New: "jitArrM = jitArr[[jitWBLogM]uintptr, [jitFramesM]Value]"},
			{File: "engine/jit_wb.go", Old: "jitArrC = jitArr[[jitWBLog]unsafe.Pointer, [jitFramesC]Value]", New: "jitArrC = jitArr[[jitWBLog]uintptr, [jitFramesC]Value]"},
			{File: "engine/jit_wb.go", Old: "jitArrL = jitArr[[jitWBLog]unsafe.Pointer, [jitFramesL]Value]", New: "jitArrL = jitArr[[jitWBLog]uintptr, [jitFramesL]Value]"},
			{File: "engine/jit_wb.go", Old: "jitArrX = jitArr[[jitWBLog]unsafe.Pointer, [jitFramesX]Value]", New: "jitArrX = jitArr[[jitWBLog]uintptr, [jitFramesX]Value]"},
		},
		Tests: "^TestJITBarrierLogScanned$",
	},
	{
		Name: "wb-N2",
		What: "jitNatives drops its native run's barrier log unflushed",
		Edits: []Edit{
			{File: "engine/jit_calls.go", Func: "jitNatives",
				Old: "jitWBFlush(&frames[0], ctx.wbN) // the barrier log (jit_wb.go)\nctx.wbN = 0",
				New: "ctx.wbN = 0 // MUTANT wb-N2: jitNatives drops the log unflushed"},
		},
		Tests: "^TestJITBarrierNativesFlush$",
	},
}

// FindMutant returns the mutant of that name.
func FindMutant(name string) (Mutant, bool) {
	for _, m := range Mutants {
		if m.Name == name {
			return m, true
		}
	}
	return Mutant{}, false
}

// Apply returns the files of the mutated tree that differ from tree: the
// mutated files and the added ones, by path relative to tree.
func (m Mutant) Apply(tree string) (map[string][]byte, error) {
	out := map[string][]byte{}
	for _, e := range m.edits() {
		src, ok := out[e.File]
		if !ok {
			b, err := os.ReadFile(filepath.Join(tree, e.File))
			if err != nil {
				return nil, fmt.Errorf("mutant %s: %w (no JIT code in this tree?)", m.Name, err)
			}
			src = b
		}
		s, err := e.apply(m.Name, string(src))
		if err != nil {
			return nil, err
		}
		out[e.File] = []byte(s)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("mutant %s: no edit", m.Name)
	}
	for p, c := range m.Add {
		if _, err := os.Stat(filepath.Join(tree, p)); err == nil {
			return nil, fmt.Errorf("mutant %s: %s already exists in the tree", m.Name, p)
		}
		out[p] = []byte(c)
	}
	return out, nil
}

// mutate applies m's one-line change (File, Func, Old, New) to src.
func (m Mutant) mutate(src string) (string, error) {
	return Edit{m.File, m.Func, m.Old, m.New}.apply(m.Name, src)
}

// apply replaces the lines of src that are e.Old (ignoring indentation)
// inside top-level function e.Func (from its "func" line to the first line
// that is "}" alone) with e.New, or deletes them when e.New is "". Old must
// occur once there. The mutant's name is for the errors.
func (e Edit) apply(name, src string) (string, error) {
	if strings.TrimSpace(e.Old) == strings.TrimSpace(e.New) {
		return "", fmt.Errorf("mutant %s: New is Old", name)
	}
	old := strings.Split(e.Old, "\n")
	lines := strings.Split(src, "\n")
	lo, hi := 0, len(lines)
	if e.Func != "" {
		lo = -1
		for i, l := range lines {
			if isFuncLine(l, e.Func) {
				lo = i
				break
			}
		}
		if lo < 0 {
			return "", fmt.Errorf("mutant %s: stale: no func %s in %s", name, e.Func, e.File)
		}
		hi = lo + 1
		for hi < len(lines) && lines[hi] != "}" {
			hi++
		}
	}
	at := -1
	for i := lo; i+len(old) <= hi; i++ {
		match := true
		for k, o := range old {
			if strings.TrimSpace(lines[i+k]) != strings.TrimSpace(o) {
				match = false
				break
			}
		}
		if match {
			if at >= 0 {
				return "", fmt.Errorf("mutant %s: %q occurs more than once in %s %s", name, e.Old, e.File, e.Func)
			}
			at = i
		}
	}
	if at < 0 {
		return "", fmt.Errorf("mutant %s: stale: no line %q in %s %s", name, e.Old, e.File, e.Func)
	}
	var repl []string
	if e.New != "" {
		l := lines[at]
		indent := l[:len(l)-len(strings.TrimLeft(l, " \t"))]
		for _, n := range strings.Split(e.New, "\n") {
			repl = append(repl, indent+n)
		}
	}
	out := append(append(append([]string{}, lines[:at]...), repl...), lines[at+len(old):]...)
	return strings.Join(out, "\n"), nil
}

// isFuncLine reports whether l declares the top-level function or method
// name.
func isFuncLine(l, name string) bool {
	if !strings.HasPrefix(l, "func ") {
		return false
	}
	rest := l[len("func "):]
	if strings.HasPrefix(rest, "(") {
		_, after, ok := strings.Cut(rest, ") ")
		if !ok {
			return false
		}
		rest = after
	}
	return strings.HasPrefix(rest, name+"(") || strings.HasPrefix(rest, name+"[")
}
