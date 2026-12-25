//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"fmt"
	"io"
	"os"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/execmem"
)

// The JIT's process-wide switches and counters (convention 2): read once,
// from the environment, when the package initializes. SetJIT overrides the
// first until the first realm is created (NewRealmWith); the others have no
// Go API.
//
//	MOEJS_JIT=0               disable the JIT (default on; any other value
//	                          leaves it on)
//	MOEJS_JIT_THRESHOLD=<n>   calls before a function is compiled; 0 compiles
//	                          every eligible function at its first call (tests)
//	MOEJS_JIT_OPT=0           no D regions (internal/jit/opt)
//	MOEJS_JIT_STATS=1         print counters to stderr (jitPrintStats); 2 also
//	                          counts full exits by site
//	MOEJS_JIT_WBEXIT=1        heap pointer stores leave native code while the
//	                          collector marks (convention 6) instead of
//	                          logging their words (jit_wb.go)

type jitConfig struct {
	on        bool
	threshold uint32
	opt       bool
	stats     bool
	sites     bool // MOEJS_JIT_STATS=2: full exits counted by site too
	wbExit    bool // MOEJS_JIT_WBEXIT=1: convention 6's exits, no barrier log
}

// jitCfg is read once, in init: the hooks in the interpreter's paths
// (jitClosureKind) read it without synchronization. SetJIT writes on only
// before the first realm exists, under jitSet.mu, which NewRealmWith takes
// once (jitFreeze): every read on a realm's paths comes after the last
// write.
var jitCfg = jitReadConfig()

// jitDefaultThreshold is the number of calls after which a function is
// compiled when MOEJS_JIT_THRESHOLD is not set.
const jitDefaultThreshold = 1000

func jitReadConfig() jitConfig {
	c := jitConfig{threshold: jitDefaultThreshold, opt: true}
	c.on = os.Getenv("MOEJS_JIT") != "0"
	if s := os.Getenv("MOEJS_JIT_THRESHOLD"); s != "" {
		if n, err := strconv.ParseUint(s, 10, 32); err == nil {
			c.threshold = uint32(n)
		}
	}
	if os.Getenv("MOEJS_JIT_OPT") == "0" {
		c.opt = false
	}
	c.stats = os.Getenv("MOEJS_JIT_STATS") == "1" || os.Getenv("MOEJS_JIT_STATS") == "2"
	c.sites = os.Getenv("MOEJS_JIT_STATS") == "2"
	c.wbExit = os.Getenv("MOEJS_JIT_WBEXIT") == "1"
	return c
}

// jitSet guards SetJIT against the first realm: the first NewRealmWith
// sets frozen under mu (jitFreeze), and SetJIT changes jitCfg.on only
// before.
var jitSet struct {
	mu     sync.Mutex
	frozen atomic.Bool
}

// jitFreeze ends SetJIT's changes; NewRealmWith calls it before it creates
// a realm. After the first call it is one atomic load.
func jitFreeze() {
	if jitSet.frozen.Load() {
		return
	}
	jitSet.mu.Lock()
	defer jitSet.mu.Unlock()
	if jitSet.frozen.Load() {
		return
	}
	if jitCfg.on {
		if !execmem.Available() {
			jitCfg.on = false
			jitProtoKeepShape = false
		} else if jitDStubAddr == 0 {
			jitDStubAddr = jitBuildDStub()
		}
	}
	jitSet.frozen.Store(true)
}

// SetJIT turns the JIT on or off for the process and reports whether it is
// on. It takes effect only before the first realm is created; after that
// it changes nothing and returns the current state. It overrides
// MOEJS_JIT. Without executable memory the JIT stays off.
func SetJIT(on bool) bool {
	jitSet.mu.Lock()
	defer jitSet.mu.Unlock()
	if jitSet.frozen.Load() {
		return jitCfg.on
	}
	if !on {
		jitCfg.on = false
		jitProtoKeepShape = false
		return false
	}
	if !execmem.Available() {
		jitCfg.on = false
		jitProtoKeepShape = false
		return false
	}
	jitCfg.on = true
	jitProtoKeepShape = true
	return true
}

// JITEnabled reports whether the JIT is on.
func JITEnabled() bool {
	jitSet.mu.Lock()
	defer jitSet.mu.Unlock()
	if jitCfg.on && !jitSet.frozen.Load() && !execmem.Available() {
		jitCfg.on = false
		jitProtoKeepShape = false
	}
	return jitCfg.on
}

// jitNoLight, from MOEJS_JIT_NOLIGHT (a debugging aid: "all" or opcode
// names, comma-separated), makes the light helpers of those instructions
// decline, so that their full exits run.
var jitNoLight = jitReadNoLight(os.Getenv("MOEJS_JIT_NOLIGHT"))

func jitReadNoLight(s string) *[256]bool {
	if s == "" {
		return nil
	}
	t := new([256]bool)
	for _, name := range strings.Split(s, ",") {
		for op := range bytecode.OpCount {
			if name == "all" || bytecode.Op(op).String() == name {
				t[op] = true
			}
		}
	}
	return t
}

// jitStats are the counters MOEJS_JIT_STATS prints. Atomic: realms run on
// many goroutines.
var jitStats struct {
	compiled, failed, codeBytes, sessions atomic.Int64
	exits                                 [jitExitCount]atomic.Int64
	opExits, helperExits, lightExits      [256]atomic.Int64 // by opcode
	mapOne                                atomic.Int64      // published singleton maps with a direct JavaScript callback
	lightEnv                              atomic.Int64      // env exits run light (jitEnvRun)
	wbFlushes, wbWords                    atomic.Int64      // barrier log flushes and the words they applied (jitWBFlush)
	denseDemoted                          atomic.Int64      // call-dense code demoted to run (jitDenseNote)
	idleShort, idleLoop                   atomic.Int64      // small code demoted for idle sessions (noteRun): short, with a loop
	stepDemoted                           atomic.Int64      // frequent interpreter steps (noteRun)
	reasons                               sync.Map          // string -> *atomic.Int64: why functions were not compiled
}

func jitStatReason(why string) {
	if !jitCfg.stats {
		return
	}
	v, _ := jitStats.reasons.LoadOrStore(why, new(atomic.Int64))
	v.(*atomic.Int64).Add(1)
}

var jitExitNames = [jitExitCount]string{"none", "return", "op", "helper", "call", "fuel", "entry", "pool", "region", "env", "ctor", "ctor-end", "light", "native"}

// Why a Call or a New left through its ExitOp (MOEJS_JIT_STATS), counted
// in a fixed table: the count is on the exit's path, which must stay cheap
// for the scores taken with the counters on (jit_score.sh).
const (
	jitWhyNoOverlap = iota
	jitWhyNotFunction
	jitWhyNative
	jitWhyBound
	jitWhyInterpreted
	jitWhyNotCompiled
	jitWhyOther
	jitWhyCount
)

var jitWhyNames = [jitWhyCount]string{"no overlap mark", "callee not a function", "native callee", "bound callee", "interpreted callee", "JIT callee not compiled yet", "other callee"}

// jitCallWhy counts the exits of Call (0) and New (1) by reason.
var jitCallWhy [2][jitWhyCount]atomic.Int64

// jitStatCallExit counts why a Call or New left through its ExitOp.
func jitStatCallExit(fn Value, w uint32) {
	op := bytecode.Op(w)
	k := 0
	switch op {
	case bytecode.Call:
	case bytecode.New:
		k = 1
	default:
		return
	}
	why := jitWhyNotFunction
	switch {
	case bytecode.DecodeC(w)&bytecode.CallOverlap == 0:
		why = jitWhyNoOverlap
	case fn.IsObject() && fn.AsObject().class == ClassFunction:
		switch fn.AsObject().funcData().kind {
		case FuncNative:
			why = jitWhyNative
		case FuncBound:
			why = jitWhyBound
		case FuncBytecode:
			why = jitWhyInterpreted
		case funcJIT:
			why = jitWhyNotCompiled
		default:
			why = jitWhyOther
		}
	}
	jitCallWhy[k][why].Add(1)
}

// jitSiteStats counts full exits by site with MOEJS_JIT_STATS=2: the
// function's name, the pc, the instruction and the exit's kind.
var jitSiteStats struct {
	sync.Mutex
	n map[jitSiteKey]int64
}

type jitSiteKey struct {
	fn   string
	pc   int
	op   bytecode.Op
	kind uint32
}

func jitStatSite(fd *FunctionData, pc int, kind uint32) {
	name := fd.code.Name
	if name == "" {
		name = "anon"
	}
	k := jitSiteKey{name, pc, bytecode.Op(fd.code.Code[pc]), kind}
	jitSiteStats.Lock()
	if jitSiteStats.n == nil {
		jitSiteStats.n = map[jitSiteKey]int64{}
	}
	jitSiteStats.n[k]++
	jitSiteStats.Unlock()
}

// jitLightStats counts the light exits by helper (MOEJS_JIT_STATS), and
// how many of them ran while the collector marked.
var jitLightStats sync.Map // the helper's code address -> *[2]atomic.Int64

// jitStatLight counts a light exit of site through the helper at pc.
func jitStatLight(pc uintptr, site *jitSite) {
	v, ok := jitLightStats.Load(pc)
	if !ok {
		v, _ = jitLightStats.LoadOrStore(pc, new([2]atomic.Int64))
	}
	n := v.(*[2]atomic.Int64)
	n[0].Add(1)
	if jitWriteBarrier.enabled {
		n[1].Add(1)
	}
}

// jitNoteCompiled counts a compiled function and, with MOEJS_JIT_STATS,
// prints a progress line at each power of two: a process that never
// calls jitPrintStats (one without the engine's TestMain) still shows
// that the JIT ran.
func jitNoteCompiled(bytes int) {
	n := jitStats.compiled.Add(1)
	jitStats.codeBytes.Add(int64(bytes))
	if jitCfg.stats && n&(n-1) == 0 {
		fmt.Fprintf(os.Stderr, "moejs-jit: compiled %d functions, %d code bytes\n", n, jitStats.codeBytes.Load())
	}
}

// jitPrintStats writes the counters to stderr, one "moejs-jit:" line each.
func jitPrintStats() {
	if !jitCfg.on || !jitCfg.stats {
		return
	}
	jitWriteStats(os.Stderr)
}

// jitWriteStats writes the counters to w, one "moejs-jit:" line each.
func jitWriteStats(w io.Writer) {
	fmt.Fprintf(w, "moejs-jit: compiled %d failed %d code-bytes %d sessions %d\n",
		jitStats.compiled.Load(), jitStats.failed.Load(), jitStats.codeBytes.Load(), jitStats.sessions.Load())
	for i := 1; i < jitExitCount; i++ {
		if n := jitStats.exits[i].Load(); n != 0 {
			fmt.Fprintf(w, "moejs-jit: exit %s %d\n", jitExitNames[i], n)
		}
	}
	if n := jitStats.lightEnv.Load(); n != 0 {
		fmt.Fprintf(w, "moejs-jit: exit light env %d\n", n)
	}
	if n := jitStats.wbFlushes.Load(); n != 0 {
		fmt.Fprintf(w, "moejs-jit: wb flushes %d words %d\n", n, jitStats.wbWords.Load())
	}
	if n := jitStats.denseDemoted.Load(); n != 0 {
		fmt.Fprintf(w, "moejs-jit: call-dense code demoted %d\n", n)
	}
	jitWriteBuiltinStats(w)
	if n := jitStats.mapOne.Load(); n != 0 {
		fmt.Fprintf(w, "moejs-jit: singleton map callbacks %d\n", n)
	}
	if n, m := jitStats.idleShort.Load(), jitStats.idleLoop.Load(); n+m != 0 {
		fmt.Fprintf(w, "moejs-jit: idle code demoted: short %d, with a loop %d\n", n, m)
	}
	if n := jitStats.stepDemoted.Load(); n != 0 {
		fmt.Fprintf(w, "moejs-jit: frequent interpreter steps demoted %d\n", n)
	}
	for _, e := range []struct {
		what string
		n    *[256]atomic.Int64
	}{{"op", &jitStats.opExits}, {"helper", &jitStats.helperExits}, {"light", &jitStats.lightExits}} {
		type row struct {
			op bytecode.Op
			n  int64
		}
		var rows []row
		for op := range e.n {
			if n := e.n[op].Load(); n != 0 {
				rows = append(rows, row{bytecode.Op(op), n})
			}
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i].n > rows[j].n })
		for i, x := range rows {
			if i == 12 {
				break
			}
			fmt.Fprintf(w, "moejs-jit: exit %s %v %d\n", e.what, x.op, x.n)
		}
	}
	type light struct {
		name    string
		n, mark int64
	}
	var lights []light
	jitLightStats.Range(func(k, v any) bool {
		n := v.(*[2]atomic.Int64)
		name := "?"
		if f := runtime.FuncForPC(k.(uintptr)); f != nil {
			name = strings.TrimPrefix(f.Name(), "github.com/MoeForge/moejs/engine.")
		}
		lights = append(lights, light{name, n[0].Load(), n[1].Load()})
		return true
	})
	sort.Slice(lights, func(i, j int) bool { return lights[i].n > lights[j].n })
	for _, x := range lights {
		fmt.Fprintf(w, "moejs-jit: light %s %d (marking %d)\n", x.name, x.n, x.mark)
	}
	for k, op := range []string{"Call", "New"} {
		for why, name := range jitWhyNames {
			if n := jitCallWhy[k][why].Load(); n != 0 {
				fmt.Fprintf(w, "moejs-jit: %s exit: %s %d\n", op, name, n)
			}
		}
	}
	jitSiteStats.Lock()
	type site struct {
		k jitSiteKey
		n int64
	}
	var sites []site
	for k, n := range jitSiteStats.n {
		sites = append(sites, site{k, n})
	}
	jitSiteStats.Unlock()
	sort.Slice(sites, func(i, j int) bool { return sites[i].n > sites[j].n })
	for i, x := range sites {
		if i == 20 {
			break
		}
		fmt.Fprintf(w, "moejs-jit: site %s+%d %v %s %d\n", x.k.fn, x.k.pc, x.k.op, jitExitNames[x.k.kind], x.n)
	}
	jitStats.reasons.Range(func(k, v any) bool {
		fmt.Fprintf(w, "moejs-jit: not compiled: %s %d\n", k, v.(*atomic.Int64).Load())
		return true
	})
	jitPrintOptStats(w)
}

// jitFunc is the JIT's state of one function template (one funcMeta):
// hotness and the compiled code, or why there is none. Code is per
// template, shared by every realm and every closure of it (convention 3).
type jitFunc struct {
	hot         atomic.Uint32 // calls counted while interpreted
	limit       atomic.Uint32 // jitLimit plus one, saturated (0: not computed yet)
	state       atomic.Uint32 // jitFunc* states
	code        atomic.Pointer[jitCode]
	jitFuncProf // the D tier's feedback (jit_opt_fb.go)
}

// jitLimit normally gives loops a head start: a function with a backward
// jump can run long in just a few calls, and run doesn't count trips.
//
// Compiling a large function for a short loop can cost more than all its
// calls. At one interpreter-only instruction per tiny function's worth
// of code or more, look for a loop that can stay native even if the
// rest of the function often steps. Count IterNext as a possible step
// here: its array fast path has a template, but IterInit can sit just
// outside the loop. Track the last such site to check each backward
// jump in constant time, even for nested loops.
func jitLimit(code *bytecode.Function) uint32 {
	t := jitCfg.threshold
	loop, clean := false, false
	steps, last := 0, -1
	for pc := 0; pc < len(code.Code); pc += 1 + bytecode.Op(code.Code[pc]).ExtraWords() {
		op := bytecode.Op(code.Code[pc])
		if int(op) >= bytecode.OpCount {
			return t // an unknown op: run throws there, and jitEligible refuses the code
		}
		if jitTemplates[op] == nil {
			steps++
			last = pc
		} else if op == bytecode.IterNext {
			last = pc
		}
		if jitBackward(code.Code, pc) {
			loop = true
			if bytecode.JumpTarget(pc, code.Code[pc]) > last {
				clean = true
			}
		}
	}
	if loop && (clean || len(code.Code) <= jitShortWords || steps*jitTinyWords < len(code.Code)) {
		return t >> 6
	}
	return t
}

// jitBackward reports whether the instruction at pc is a jump whose
// target is at or before it.
func jitBackward(code []uint32, pc int) bool {
	w := code[pc]
	return bytecode.Op(w).Jumps() && bytecode.JumpTarget(pc, w) <= pc
}

const (
	jitFuncCold     = iota // counting
	jitFuncCompiled        // code is set
	jitFuncFailed          // not compilable (reason counted), stays interpreted
	jitFuncEligible        // counting, and jitEligible took the template (jitClosureKindOn)
)

// jitSlotOf returns the hidden Value of the template of m, nil when m has
// none: the pointer word holds its *jitFunc, the bits word the address of
// its native call entry once it is compiled (0 before), which a native
// Call reads from the callee's function object (jitEntryPath). The slot is
// right before m's constants (metaSlab.values gives every meta one more
// Value, first, in a build with the JIT), so it is found with two loads
// and lives exactly as long as the template's tree: no map, no field added
// to funcMeta, whose size the default build keeps (jit_offcheck.sh). Only
// fillMeta sets a meta's constants, from a slab, so a meta with constants
// has the slot.
func jitSlotOf(m *funcMeta) *Value {
	p := unsafe.SliceData(m.consts)
	if p == nil {
		return nil
	}
	return (*Value)(unsafe.Add(unsafe.Pointer(p), -int(unsafe.Sizeof(Value{}))))
}

// jitFuncOf returns the jitFunc of the template of m, nil when m has no
// slot for one. Trees are shared by realms on many goroutines: the slot is
// read and set atomically.
func jitFuncOf(m *funcMeta) *jitFunc {
	v := jitSlotOf(m)
	if v == nil {
		return nil
	}
	p := &v.ptr
	if f := (*jitFunc)(atomic.LoadPointer(p)); f != nil {
		return f
	}
	f := new(jitFunc)
	if atomic.CompareAndSwapPointer(p, nil, unsafe.Pointer(f)) {
		return f
	}
	return (*jitFunc)(atomic.LoadPointer(p))
}

// jitPublishEntry makes c the native call target of the template of m:
// native Calls of its closures jump to c.entry from now on.
func jitPublishEntry(m *funcMeta, c *jitCode) {
	if v := jitSlotOf(m); v != nil {
		atomic.StoreUint64(&v.bits, uint64(c.entry))
	}
}

// jitEntryPath is the chain of loads from a function object to its native
// call entry (internal/jit/opt CallConv.Entry): FunctionData.meta, the
// meta's constants, the bits word of the Value before them (jitSlotOf).
var jitEntryPath = []int32{jitFDMeta, jitMetaConsts, -8}

// jitClosureKind is the kind newClosure gives a closure of code, the
// template of meta: funcJIT when the JIT is on and may compile the
// template, so that its calls reach jitCallOther; FuncBytecode otherwise,
// and once Go's calls of the compiled template run it in run
// (jitCode.inRun) unless the D tier still needs sessions.
// Inlined: with the JIT off at run time a closure costs one load more.
func jitClosureKind(code *bytecode.Function, meta *funcMeta) FuncKind {
	if !jitCfg.on {
		return FuncBytecode
	}
	return jitClosureKindOn(code, meta)
}

func jitClosureKindOn(code *bytecode.Function, meta *funcMeta) FuncKind {
	f := jitFuncOf(meta)
	if f == nil {
		return FuncBytecode
	}
	switch f.state.Load() {
	case jitFuncFailed:
		return FuncBytecode
	case jitFuncCold:
		// jitEligible walks the code: once per template, not at every
		// closure (EarleyBoyer makes its closures by the million: 12 % of
		// its cycles went to this walk).
		if why, ok := jitEligible(code); !ok {
			if f.state.CompareAndSwap(jitFuncCold, jitFuncFailed) {
				jitStats.failed.Add(1)
				jitStatReason(why)
			}
			return FuncBytecode
		}
		f.state.CompareAndSwap(jitFuncCold, jitFuncEligible)
	}
	if c := f.code.Load(); c != nil && c.inRun.Load() && jitCfg.threshold != 0 {
		if jitCfg.opt {
			if keep, _ := jitOptSession(c, f); keep {
				return funcJIT
			}
		}
		return FuncBytecode
	}
	return funcJIT
}

// object returns the function object fd is the payload of: a bytecode
// closure's FunctionData follows its Object header in one allocation
// (funcObject, closureObject; Object.funcData).
func (fd *FunctionData) object() *Object {
	return (*Object)(unsafe.Add(unsafe.Pointer(fd), -int(unsafe.Sizeof(Object{}))))
}

// jitBuiltinStats counts the builtin calls that left native code (call
// and native exits) by the builtin's Go function (MOEJS_JIT_STATS): the
// census that picks the builtins worth a leaf form.
var jitBuiltinStats struct {
	sync.Mutex
	n map[uintptr]int64
}

// jitStatBuiltin counts a builtin call exit of callee.
func jitStatBuiltin(callee Value) {
	if !callee.IsObject() || callee.AsObject().class != ClassFunction {
		return
	}
	f := callee.AsObject().funcData()
	var pc uintptr
	switch f.kind {
	case FuncNative:
		pc = reflect.ValueOf(f.nat().native).Pointer()
	case FuncNativeData:
		pc = reflect.ValueOf(f.nat().dataFn).Pointer()
	default:
		return
	}
	jitBuiltinStats.Lock()
	if jitBuiltinStats.n == nil {
		jitBuiltinStats.n = map[uintptr]int64{}
	}
	jitBuiltinStats.n[pc]++
	jitBuiltinStats.Unlock()
}

// jitWriteBuiltinStats writes the builtin census, most calls first.
func jitWriteBuiltinStats(w io.Writer) {
	jitBuiltinStats.Lock()
	defer jitBuiltinStats.Unlock()
	type row struct {
		name string
		n    int64
	}
	var rows []row
	var total int64
	for pc, n := range jitBuiltinStats.n {
		name := "?"
		if fn := runtime.FuncForPC(pc); fn != nil {
			name = fn.Name()
		}
		rows = append(rows, row{name, n})
		total += n
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].n > rows[j].n })
	for _, r := range rows {
		fmt.Fprintf(w, "moejs-jit: builtin exit %s %d %.1f%%\n", r.name, r.n, 100*float64(r.n)/float64(total))
	}
}
