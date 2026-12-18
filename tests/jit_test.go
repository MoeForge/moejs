package tests

import (
	"os"
	"os/exec"
	"sync"
	"testing"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/internal/jit/execmem"
)

const setJITChild = "MOEJS_SETJIT_CHILD"

// TestSetJIT checks SetJIT and JITEnabled in a child process, where no
// Runtime exists yet: they change the state before the first Runtime,
// concurrently with its creation (run it with -race), and nothing after.
func TestSetJIT(t *testing.T) {
	if os.Getenv(setJITChild) != "1" {
		for _, env := range []string{"", "0", "1"} {
			cmd := exec.Command(os.Args[0], "-test.run=^TestSetJIT$", "-test.count=1", "-test.v")
			cmd.Env = append(os.Environ(), setJITChild+"=1", "MOEJS_JIT="+env)
			if env == "" {
				cmd.Env = append(cmd.Env, "MOEJS_JIT=")
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("MOEJS_JIT=%q: %v\n%s", env, err, out)
			}
		}
		return
	}
	start := moejs.JITEnabled()
	if !jitTagged && start {
		t.Fatal("JITEnabled is true without the moejs_jit tag")
	}
	if jitTagged && os.Getenv("MOEJS_JIT") == "0" && start {
		t.Fatal("MOEJS_JIT=0: the JIT is on")
	}
	if got := moejs.SetJIT(false); got || moejs.JITEnabled() {
		t.Fatalf("SetJIT(false) = %v, JITEnabled = %v", got, moejs.JITEnabled())
	}
	on := moejs.SetJIT(true)
	if on != moejs.JITEnabled() || !jitTagged && on {
		t.Fatalf("SetJIT(true) = %v, JITEnabled = %v, tagged %v", on, moejs.JITEnabled(), jitTagged)
	}
	t.Logf("tagged %v, MOEJS_JIT=%q: start %v, SetJIT(true) %v", jitTagged, os.Getenv("MOEJS_JIT"), start, on)

	// Switches racing the first runtimes: each runtime runs a hot loop
	// whatever state the race leaves.
	mod, err := moejs.Compile("sum.js", `export function sum() { let s = 0; for (let i = 0; i < 20000; i++) s += i; return s; }`)
	if err != nil {
		t.Fatal(err)
	}
	hook, err := mod.Hook("sum")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			moejs.SetJIT(i%2 == 0)
			moejs.JITEnabled()
		}()
		go func() {
			defer wg.Done()
			rt := moejs.NewRuntime(moejs.Options{})
			if err := rt.Load(mod); err != nil {
				t.Error(err)
				return
			}
			for range 50 {
				v, err := rt.Call(hook)
				if err != nil || v.String() != "199990000" {
					t.Errorf("sum() = %v, %v", v, err)
					return
				}
			}
		}()
	}
	wg.Wait()

	// After the first runtime the state is fixed.
	now := moejs.JITEnabled()
	if got := moejs.SetJIT(!now); got != now || moejs.JITEnabled() != now {
		t.Fatalf("SetJIT(%v) after a runtime = %v, JITEnabled = %v, want %v", !now, got, moejs.JITEnabled(), now)
	}
}

// TestSetJITFalseSkipsExecmem checks that disabling the JIT before creating
// the first Runtime avoids allocating executable memory during package init
// or runtime execution.
func TestSetJITFalseSkipsExecmem(t *testing.T) {
	const childEnv = "MOEJS_SETJIT_FALSE_CHILD"
	if os.Getenv(childEnv) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestSetJITFalseSkipsExecmem$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), childEnv+"=1", "MOEJS_JIT=")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("child failed: %v\n%s", err, out)
		}
		return
	}
	if st := execmem.ReadStats(); st.Allocs != 0 || st.InUse != 0 {
		t.Fatalf("execmem allocated during package init: %+v", st)
	}
	if moejs.SetJIT(false) || moejs.JITEnabled() {
		t.Fatal("SetJIT(false) did not disable JIT")
	}
	rt := moejs.NewRuntime(moejs.Options{})
	mod, err := moejs.Compile("loop.js", `export function f() { let s = 0; for (let i = 0; i < 2000; i++) s += i; return s; }`)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Load(mod); err != nil {
		t.Fatal(err)
	}
	hook, err := mod.Hook("f")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Call(hook); err != nil {
		t.Fatal(err)
	}
	if st := execmem.ReadStats(); st.Allocs != 0 || st.InUse != 0 {
		t.Fatalf("execmem allocated despite SetJIT(false): %+v", st)
	}
}
