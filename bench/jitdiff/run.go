package jitdiff

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"runtime"
	"runtime/metrics"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moejs"
)

// Transcript is everything a program makes observable: what it printed
// through out(...), the script's completion value, and how it ended.
type Transcript struct {
	Out     []string `json:"out,omitempty"`
	Dropped int      `json:"dropped,omitempty"` // out calls past Options.MaxOut
	Kind    string   `json:"kind"`              // ok, throw, interrupted, internal, compile, crash, hang
	Result  string   `json:"result,omitempty"`  // the completion value, display form
	Error   string   `json:"error,omitempty"`   // the thrown value's display form, or the error
	Stack   string   `json:"stack,omitempty"`   // the thrown Error's stack text
	Detail  string   `json:"detail,omitempty"`  // not compared: a panic's Go stack, a crash's stderr
	Nanos   int64    `json:"ns,omitempty"`      // not compared: the run's wall time
	Stats   string   `json:"stats,omitempty"`   // not compared: the JIT's counters after the run, when JITStats is set
}

// Equal reports whether t and u show the same behaviour.
func (t Transcript) Equal(u Transcript) bool {
	if t.Kind != u.Kind || t.Dropped != u.Dropped || t.Result != u.Result || t.Error != u.Error || t.Stack != u.Stack || len(t.Out) != len(u.Out) {
		return false
	}
	for i := range t.Out {
		if t.Out[i] != u.Out[i] {
			return false
		}
	}
	return true
}

// Diff describes the first difference between t (the reference) and u.
func (t Transcript) Diff(u Transcript) string {
	var b strings.Builder
	if t.Kind != u.Kind {
		fmt.Fprintf(&b, "kind: %s vs %s\n", t.Kind, u.Kind)
	}
	if t.Dropped != u.Dropped {
		fmt.Fprintf(&b, "out calls past the kept lines: %d vs %d\n", t.Dropped, u.Dropped)
	}
	for i := 0; i < max(len(t.Out), len(u.Out)); i++ {
		var x, y string
		if i < len(t.Out) {
			x = t.Out[i]
		} else {
			x = "<none>"
		}
		if i < len(u.Out) {
			y = u.Out[i]
		} else {
			y = "<none>"
		}
		if x != y {
			fmt.Fprintf(&b, "out[%d] (of %d vs %d):\n  - %s\n  + %s\n", i, len(t.Out), len(u.Out), clip(x), clip(y))
			break
		}
	}
	for _, f := range []struct{ name, x, y string }{{"result", t.Result, u.Result}, {"error", t.Error, u.Error}, {"stack", t.Stack, u.Stack}} {
		if f.x != f.y {
			fmt.Fprintf(&b, "%s:\n  - %s\n  + %s\n", f.name, clip(f.x), clip(f.y))
		}
	}
	if u.Detail != "" && (u.Kind == "crash" || u.Kind == "internal" || u.Kind == "hang") {
		fmt.Fprintf(&b, "detail:\n%s\n", clip(u.Detail))
	}
	return b.String()
}

func clip(s string) string {
	const most = 1500
	if len(s) > most {
		return s[:most] + fmt.Sprintf("...(%d bytes)", len(s))
	}
	return s
}

// Options of one run.
//
// MemoryLimit is the realm's moejs.Options.MemoryLimit, 0 (the default)
// for none. It changes what the JIT runs: in a realm with a memory limit
// the native call entries refuse every call (each is a session of its
// own) and the allocation pool is off (engine/jit_session.go), so a
// program run under a limit never reaches a native JS-to-JS call or a
// pooled allocation (the self-test's missing-arg-null mutant shows it).
// Runs without a limit are bounded by HeapGuard instead.
type Options struct {
	Limit       time.Duration // interrupt after this long (default 10 s)
	MemoryLimit int64         // the realm's memory limit (default none)
	HeapGuard   int64         // interrupt when the process's live heap passes this (default 512 MiB; -1 none)
	MaxOut      int           // out lines kept (default 2000); more are counted
}

func (o Options) withDefaults() Options {
	if o.Limit <= 0 {
		o.Limit = 10 * time.Second
	}
	if o.MemoryLimit < 0 {
		o.MemoryLimit = 0
	}
	if o.HeapGuard == 0 {
		o.HeapGuard = 512 << 20
	}
	if o.MaxOut <= 0 {
		o.MaxOut = 2000
	}
	return o
}

// guardInterrupt and limitInterrupt are the values Run interrupts a
// program with; a transcript's error holds them.
const (
	limitInterrupt = "jitdiff time limit"
	guardInterrupt = "jitdiff heap guard"
	hardInterrupt  = "jitdiff hard limit" // Serve's: the program did not stop at its interrupt
)

// liveHeap returns the live heap the last collection marked.
func liveHeap() int64 {
	s := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(s)
	if s[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return int64(s[0].Value.Uint64())
}

// heapGuard interrupts rt when the live heap passes max bytes, checked
// every 20 ms until stop is closed: a bound on a runaway program in a
// realm with no memory limit, where the hit point is not deterministic (a
// run that hits it is limited, not a difference: Transcript.TimedOut).
// Live bytes, not the heap's objects: a program that makes much garbage
// fast had 1.6 GiB of objects and 6 MiB live. The live figure is the last
// collection's, so a program that kept 1.5 GiB live (seed 486, in every
// mode) leaves it standing until the next collection: Run collects first
// when it reads high.
func heapGuard(rt *moejs.Runtime, max int64, stop <-chan struct{}) {
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if overGuard(max, liveHeap, runtime.GC) {
				rt.Interrupt(guardInterrupt)
				return
			}
		}
	}
}

// overGuard reports whether the live heap is past max: a reading past it
// is confirmed by a collection and a fresh reading. A collection's live
// figure counts what the program allocated while it marked, so a mark
// phase that the machine's load stretches (twelve workers per mode beside
// other jobs) can read past the guard with little live: short programs
// did so under load and never alone. Memory a run
// really keeps (TestHeapGuardRetention plants it) reads past it again.
// After a refuted reading the figure is fresh, so the next collection of
// its own decides, not every tick.
func overGuard(max int64, live func() int64, collect func()) bool {
	if live() <= max {
		return false
	}
	collect()
	return live() > max
}

// retain, when set (tests only), gets each program's Runtime after its run:
// a planted retention, which the heap guard must still catch.
var retain func(*moejs.Runtime)

// longText is the length past which a transcript keeps a text as its head,
// its length and its SHA-256 (compactText).
const longText = 4096

// compactText keeps a text of at most longText bytes as it is, and a longer
// one as its first KiB (cut at a rune start), its length and the SHA-256
// of all of it: two texts compare equal exactly when they did (up to a hash
// collision), and a transcript stays small. A generated program can double
// a string with each += (ropes make that cheap) and print it: a FuzzJITDiff
// input printed a 185 MB line, and each mode's transcript took
// seconds to encode, pass and compare, so the input took past the fuzzer's
// 10 s and was reported as a hung process.
func compactText(s string) string {
	if len(s) <= longText {
		return s
	}
	h := 1024
	for h > 0 && !utf8.RuneStart(s[h]) {
		h--
	}
	return fmt.Sprintf("%s...[%d bytes, sha256 %x]", s[:h], len(s), sha256.Sum256([]byte(s)))
}

// Run runs src as a script in a fresh runtime of this process. The JIT's
// switches are this process's environment.
func Run(src string, opts Options) (t Transcript) {
	opts = opts.withDefaults()
	start := time.Now()
	defer func() {
		t.Result, t.Error, t.Stack = compactText(t.Result), compactText(t.Error), compactText(t.Stack)
		t.Nanos = time.Since(start).Nanoseconds()
	}()
	s, err := moejs.CompileScript("prog.js", src)
	if err != nil {
		return Transcript{Kind: "compile", Error: err.Error()}
	}
	rt := moejs.NewRuntime(moejs.Options{MemoryLimit: opts.MemoryLimit})
	out := rt.Function("out", 0, func(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		if len(t.Out) >= opts.MaxOut {
			// Past the budget out only counts its calls (their number is
			// still compared), so a print in a hot loop does not end the
			// program.
			t.Dropped++
			return moejs.Undefined(), nil
		}
		parts := make([]string, len(args))
		for i, a := range args {
			if a.IsString() {
				parts[i] = a.AsString().GoString()
			} else {
				parts[i] = r.DisplayString(a)
			}
		}
		t.Out = append(t.Out, compactText(strings.Join(parts, " ")))
		return moejs.Undefined(), nil
	})
	if err := rt.SetGlobal("out", out); err != nil {
		return Transcript{Kind: "internal", Error: "SetGlobal: " + err.Error()}
	}
	timer := time.AfterFunc(opts.Limit, func() { rt.Interrupt(limitInterrupt) })
	stop := make(chan struct{})
	if opts.HeapGuard > 0 {
		if liveHeap() > opts.HeapGuard/4 {
			runtime.GC() // a figure left by an earlier program: refresh it
		}
		go heapGuard(rt, opts.HeapGuard, stop)
	}
	v, err := rt.RunScript(s)
	timer.Stop()
	close(stop)
	if retain != nil {
		retain(rt)
	}
	t.Kind = "ok"
	defer func() { t.Stats = jitStatsLine() }()
	if err == nil {
		t.Result = rt.Realm().DisplayString(v)
		return t
	}
	var exc *moejs.Exception
	var intr *moejs.InterruptedError
	var internal *moejs.InternalError
	switch {
	case errors.As(err, &internal):
		t.Kind = "internal"
		t.Error = fmt.Sprint(internal.Value)
		t.Detail = string(internal.Stack)
	case errors.As(err, &intr):
		t.Kind = "interrupted"
		t.Error = intr.Error()
	case errors.As(err, &exc):
		t.Kind = "throw"
		t.Error = rt.Realm().DisplayString(exc.Value)
		t.Stack = rt.StackTrace(exc)
	default:
		t.Kind = "error"
		t.Error = err.Error()
	}
	return t
}

// Skippable reports whether a reference transcript says nothing about the
// JIT: the program did not compile, or it ran into the time or memory
// limit, whose hit points are not deterministic.
func (t Transcript) Skippable() bool {
	return t.Kind == "compile" || t.Kind == "interrupted" || t.Kind == "hang"
}

// TimedOut reports whether a run under test ended at the time limit
// (interrupted by Options.Limit) or at the heap guard (Options.HeapGuard).
// Against a reference that finished, it is not a difference the JIT made
// unless the JIT is many times slower than the interpreter, or keeps far
// more memory alive, which the limits cannot tell: the comparison counts
// it apart (Slow) instead. A hang, a worker that did not answer at all,
// stays a failure.
func (t Transcript) TimedOut() bool {
	return t.Kind == "interrupted" && (strings.Contains(t.Error, limitInterrupt) || strings.Contains(t.Error, guardInterrupt) ||
		strings.Contains(t.Error, hardInterrupt))
}

// OverHeap reports whether the run ended at the heap guard.
func (t Transcript) OverHeap() bool {
	return t.Kind == "interrupted" && strings.Contains(t.Error, guardInterrupt)
}

// JITStats, when set (by stats_jit.go in a build with the JIT, or by a
// test), returns the JIT's counters so far; the transcripts carry it so a
// run says whether the JIT compiled anything.
var JITStats func() string

func jitStatsLine() string {
	if JITStats == nil {
		return ""
	}
	return JITStats()
}
