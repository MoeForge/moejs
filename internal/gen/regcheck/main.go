// Command regcheck generates engine/interp_run_regcheck.go, the checked
// build of the interpreter loop: a copy of engine/interp_run.go whose run
// checks every access to a frame's registers. The fast run indexes them
// through an array with the register operands and no bounds checks
// (engine/interp.go, window), relying on bytecode.VerifyRegisters and
// bytecode.RegisterSpans; the copy compares each access with the
// layout RegisterSpans gives the instruction being run (or with the
// registers of the handler being entered), with NumRegs, and with the
// stack the window was taken from, and each pc it dispatches with the
// instruction starts of VerifyRegisters' walk, so a layout row that leaves
// out a register run touches, an opcode without a row, a window run kept
// across a move of the stack, or a jump into an instruction fails there
// (engine/regcheck.go). The generator refuses a run that uses its window
// other than by index, which the copy could not check.
//
// It is a copy rather than a variant of the same source because run's
// register allocation is fragile: the fast build stays the source as it is
// written. The copy builds with -tags moejsregcheck and the original
// without; TestGenerated keeps the copy current.
//
// The engine has generated copies of run of its own, which take a window
// as run does (copies: the JIT's step interpreter). The generator writes a
// checked copy of each of those too, next to it, made the same way
// (generateCopy); TestGeneratedCopies keeps them current.
//
// Usage (from engine/, see the go:generate line in interp_run.go):
//
//	go run ../internal/gen/regcheck [-in interp_run.go] [-out interp_run_regcheck.go]
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"go/scanner"
	"go/token"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	in := flag.String("in", "interp_run.go", "the interpreter loop's source")
	out := flag.String("out", "interp_run_regcheck.go", "the checked copy")
	flag.Parse()
	src, err := os.ReadFile(*in)
	if err != nil {
		log.Fatal(err)
	}
	gen, err := generate(src)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(*out, gen, 0o644); err != nil {
		log.Fatal(err)
	}
	dir := filepath.Dir(*in)
	for _, c := range copies {
		src, err := os.ReadFile(filepath.Join(dir, c.in))
		if errors.Is(err, fs.ErrNotExist) {
			continue // a tree without it
		}
		if err != nil {
			log.Fatal(err)
		}
		gen, err := generateCopy(c, src)
		if err != nil {
			log.Fatalf("%s: %v", c.in, err)
		}
		if err := os.WriteFile(filepath.Join(dir, c.out), gen, 0o644); err != nil {
			log.Fatal(err)
		}
	}
}

// runCopy is a generated copy of run in the engine: the file it is in, the
// file of its checked copy, its function.
type runCopy struct{ in, out, fn string }

// copies are the generated copies of run that take a window as run does,
// each a function of a file of its own: the JIT's step interpreter
// (jitStepRun, which TestJITStepGenerated makes from interp_run.go) and
// the D tier's profiling interpreter (jitProfRun, TestJITProfGenerated's).
// The checked build checks their register accesses as it does run's: the
// generator writes each one's checked copy (generateCopy), the copy's
// build constraint keeps the fast one out of the checked build, and
// TestWindowOnlyInRun lets a function other than run take a window only
// as one of these, while its checked copy is current.
var copies = []runCopy{
	{in: "jit_step.go", out: "jit_step_regcheck.go", fn: "jitStepRun"},
	{in: "jit_prof.go", out: "jit_prof_regcheck.go", fn: "jitProfRun"},
}

const (
	generatedLine = "// Code generated "
	copyOff       = " && !moejsregcheck\n" // the end of a copy's build constraint
	copyOn        = " && moejsregcheck\n"  // and of its checked copy's
)

// generateCopy returns the checked copy of c's source src: c.fn rewritten
// as checkRun rewrites run, the build constraint's last term,
// !moejsregcheck, made moejsregcheck, and this generator's header for the
// source's. It fails when the source is not a generated file, has no such
// constraint, a go:generate line (the copy would have it twice), or a
// function other than c.fn that takes a window.
func generateCopy(c runCopy, src []byte) ([]byte, error) {
	s := string(src)
	if !strings.HasPrefix(s, generatedLine) {
		return nil, fmt.Errorf("%s does not start with %q: not a generated copy of run", c.in, generatedLine)
	}
	s = strings.TrimLeft(s[strings.Index(s, "\n")+1:], "\n")
	if strings.Contains(s, "//go:generate") {
		return nil, fmt.Errorf("%s has a go:generate line", c.in)
	}
	lines := strings.SplitAfter(s, "\n")
	build := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "//go:build ") {
			if build >= 0 {
				return nil, fmt.Errorf("%s has two build constraints", c.in)
			}
			build = i
		}
	}
	if build < 0 || !strings.HasSuffix(lines[build], copyOff) {
		return nil, fmt.Errorf("%s's build constraint does not end with %q", c.in, strings.TrimSpace(copyOff))
	}
	lines[build] = strings.TrimSuffix(lines[build], copyOff) + copyOn
	s = strings.Join(lines, "")

	start := "func (r *Realm) " + c.fn + "("
	if strings.Count(s, start) != 1 {
		return nil, fmt.Errorf("%s has %d functions %q", c.in, strings.Count(s, start), start)
	}
	i := strings.Index(s, start)
	j := strings.Index(s[i:], "\n}\n")
	if j < 0 {
		return nil, fmt.Errorf("%s does not end", c.fn)
	}
	j += i + len("\n}\n")
	body, err := checkRun(s[i:j])
	if err != nil {
		return nil, fmt.Errorf("%s: %v", c.fn, err)
	}
	if strings.Contains(s[:i]+s[j:], "st.window(") {
		return nil, fmt.Errorf("a function of %s other than %s takes a window", c.in, c.fn)
	}
	header := "// Code generated by go run ../internal/gen/regcheck from " + c.in + "; DO NOT EDIT.\n\n"
	out, err := format.Source([]byte(header + s[:i] + body + s[j:]))
	if err != nil {
		return nil, fmt.Errorf("the checked copy of %s does not format: %v", c.in, err)
	}
	return out, nil
}

const (
	fastTag    = "//go:build !moejsregcheck\n"
	checkedTag = "//go:build moejsregcheck\n"
	directive  = "//go:generate go run ../internal/gen/regcheck\n"
	header     = "// Code generated by go run ../internal/gen/regcheck from interp_run.go; DO NOT EDIT.\n\n"
	runStart   = "func (r *Realm) run("
)

// generate returns the checked copy of the interpreter loop's source. It
// fails when the source no longer has what the copy hooks into, so a
// change to run that would leave an access unchecked stops here.
func generate(src []byte) ([]byte, error) {
	s := string(src)
	if !strings.HasPrefix(s, fastTag) {
		return nil, fmt.Errorf("the source does not start with %q", fastTag)
	}
	s = checkedTag + strings.TrimPrefix(s, fastTag)
	if strings.Count(s, directive) != 1 {
		return nil, fmt.Errorf("the source has no %q", directive)
	}
	s = strings.Replace(s, directive, "", 1)

	i := strings.Index(s, runStart)
	if i < 0 {
		return nil, fmt.Errorf("no %q", runStart)
	}
	j := strings.Index(s[i:], "\n}\n")
	if j < 0 {
		return nil, fmt.Errorf("run does not end")
	}
	j += i + len("\n}\n")
	body, err := checkRun(s[i:j])
	if err != nil {
		return nil, err
	}
	if strings.Contains(s[:i]+s[j:], "st.window(") {
		return nil, fmt.Errorf("a function of interp_run.go other than run takes a window")
	}
	out, err := format.Source([]byte(header + s[:i] + body + s[j:]))
	if err != nil {
		return nil, fmt.Errorf("the copy does not format: %v", err)
	}
	return out, nil
}

// nonNil is the statement that takes the fast build's window anew at each
// instruction so that its accesses need no nil check (engine/interp.go,
// nonNilWindow). The copy's window is a *checkedRegs, which checks every
// access anyway: the copy drops the statement.
const nonNil = "regs = nonNilWindow(regs)"

// checkRun rewrites run's source: its registers are a *checkedRegs taken
// with newCheckedRegs and refresh instead of window, each regs[i] becomes
// (*regs.at(int(i))), and the loop tells regs the instruction it runs
// (dispatch) and the handler it enters (handler).
func checkRun(run string) (string, error) {
	if err := onlyIndexes(run); err != nil {
		return "", err
	}
	const first = "regs := st.window(base)"
	if strings.Count(run, first) != 1 {
		return "", fmt.Errorf("run takes its first window other than with %q", first)
	}
	run = strings.Replace(run, first, "regs := newCheckedRegs(st, base, code)", 1)
	run = dropLines(run, nonNil)
	run = strings.ReplaceAll(run, "st.window(base)", "regs.refresh()")
	if strings.Contains(run, "window(") {
		return "", fmt.Errorf("run takes a window other than with st.window(base)")
	}
	run, n, err := rewriteIndexes(run)
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", fmt.Errorf("run indexes no register")
	}
	run, err = insertLine(run, "ipc := pc", "regs.dispatch(insns, ipc)", true)
	if err != nil {
		return "", err
	}
	run, err = insertLine(run, "if h.Kind == bytecode.HandlerCatch {", "regs.handler(h)", false)
	if err != nil {
		return "", err
	}
	return run, nil
}

// onlyIndexes fails unless run uses its window only to index it, which
// the copy checks: every regs that is not a field (x.regs) is followed by
// [, or is assigned st.window(base) (regs := ... or regs = ...), or is the
// statement nonNil, which the copy drops. Anything else (regs passed to a
// function, converted to a pointer or compared) would reach the window
// past the checks.
func onlyIndexes(run string) error {
	type tok struct {
		t   token.Token
		lit string
	}
	var toks []tok
	var sc scanner.Scanner
	fs := token.NewFileSet()
	src := []byte(run)
	var scanErr error
	sc.Init(fs.AddFile("run", -1, len(src)), src, func(_ token.Position, msg string) { scanErr = fmt.Errorf("run does not scan: %s", msg) }, 0)
	for {
		_, t, lit := sc.Scan()
		if t == token.EOF {
			break
		}
		if t == token.SEMICOLON && lit == "\n" {
			continue
		}
		toks = append(toks, tok{t, lit})
	}
	if scanErr != nil {
		return scanErr
	}
	window := []tok{{token.IDENT, "st"}, {token.PERIOD, ""}, {token.IDENT, "window"}, {token.LPAREN, ""}, {token.IDENT, "base"}, {token.RPAREN, ""}}
	at := func(i int, want ...tok) bool {
		if i+len(want) > len(toks) {
			return false
		}
		for j, w := range want {
			if toks[i+j].t != w.t || w.lit != "" && toks[i+j].lit != w.lit {
				return false
			}
		}
		return true
	}
	nonNilStmt := []tok{{token.IDENT, "regs"}, {token.ASSIGN, ""}, {token.IDENT, "nonNilWindow"}, {token.LPAREN, ""}, {token.IDENT, "regs"}, {token.RPAREN, ""}}
	for i := 0; i < len(toks); i++ {
		k := toks[i]
		if k.t != token.IDENT || k.lit != "regs" || i > 0 && toks[i-1].t == token.PERIOD {
			continue
		}
		switch {
		case at(i, nonNilStmt...):
			i += len(nonNilStmt) - 1
		case at(i+1, tok{t: token.LBRACK}):
		case at(i+1, append([]tok{{t: token.DEFINE}}, window...)...):
		case at(i+1, append([]tok{{t: token.ASSIGN}}, window...)...):
		default:
			var ctx []string
			for _, c := range toks[i:min(i+4, len(toks))] {
				if c.lit != "" {
					ctx = append(ctx, c.lit)
				} else {
					ctx = append(ctx, c.t.String())
				}
			}
			return fmt.Errorf("run uses its window other than to index it (%s); the checked copy cannot check that", strings.Join(ctx, " "))
		}
	}
	return nil
}

// rewriteIndexes turns every regs[i] of src into (*regs.at(int(i))) and
// returns how many it rewrote.
func rewriteIndexes(src string) (string, int, error) {
	var b strings.Builder
	n := 0
	for {
		k := strings.Index(src, "regs[")
		if k < 0 {
			b.WriteString(src)
			return b.String(), n, nil
		}
		if k > 0 && isIdent(src[k-1]) {
			b.WriteString(src[:k+len("regs[")])
			src = src[k+len("regs["):]
			continue
		}
		depth, end := 1, -1
		for p := k + len("regs["); p < len(src); p++ {
			switch src[p] {
			case '[':
				depth++
			case ']':
				depth--
			}
			if depth == 0 {
				end = p
				break
			}
		}
		if end < 0 {
			return "", 0, fmt.Errorf("an unclosed regs[ index")
		}
		index := src[k+len("regs[") : end]
		if strings.Contains(index, ":") {
			return "", 0, fmt.Errorf("run slices its registers (regs[%s]); the checked copy cannot", index)
		}
		b.WriteString(src[:k])
		b.WriteString("(*regs.at(int(" + index + ")))")
		src = src[end+1:]
		n++
	}
}

func isIdent(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '.'
}

// dropLines removes every line of src whose trimmed text is stmt.
func dropLines(src, stmt string) string {
	var b strings.Builder
	for _, l := range strings.SplitAfter(src, "\n") {
		if strings.TrimSpace(l) != stmt {
			b.WriteString(l)
		}
	}
	return b.String()
}

// insertLine inserts code on a line of its own after (or before) the only
// line of src whose trimmed text is anchor, at its indentation.
func insertLine(src, anchor, code string, after bool) (string, error) {
	lines := strings.SplitAfter(src, "\n")
	at := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == anchor {
			if at >= 0 {
				return "", fmt.Errorf("two lines %q in run", anchor)
			}
			at = i
		}
	}
	if at < 0 {
		return "", fmt.Errorf("no line %q in run", anchor)
	}
	l := lines[at]
	indent := l[:len(l)-len(strings.TrimLeft(l, "\t "))]
	ins := indent + code + "\n"
	var b bytes.Buffer
	for i, l := range lines {
		if i == at && !after {
			b.WriteString(ins)
		}
		b.WriteString(l)
		if i == at && after {
			b.WriteString(ins)
		}
	}
	return b.String(), nil
}
