package jitbugs

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moejs"
)

// Executable code is allocated in page-sized blocks. Check the mapped
// bytes per function so small functions cannot silently multiply the
// memory cost of a script.
func TestBug5CodePagePerFunction(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles 140,000 functions")
	}
	const n = 140000
	if os.Getenv("JITBUGS_CHILD") == "code-pages" {
		src := fmt.Sprintf(`var k = [];
for (var i = 0; i < %d; i++) k.push(new Function("return " + i));
var s = 0;
for (var j = 0; j < k.length; j++) s += k[j]();
s`, n)
		s, err := moejs.CompileScript("code-pages.js", src)
		if err != nil {
			t.Fatal(err)
		}
		rt := moejs.NewRuntime(moejs.Options{})
		v, err := rt.RunScript(s)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("result %s\n", rt.Realm().DisplayString(v))
		return
	}
	cmd, cancel := childCommand("-test.run", "^TestBug5CodePagePerFunction$", "-test.count=1")
	defer cancel()
	cmd.Env = append(os.Environ(), "JITBUGS_CHILD=code-pages", "MOEJS_JIT=1", "MOEJS_JIT_THRESHOLD=0", "MOEJS_JIT_STATS=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	if want := fmt.Sprintf("result %d", n*(n-1)/2); !strings.Contains(string(out), want) {
		t.Fatalf("child printed no %q:\n%s", want, out)
	}
	most := 0
	for _, m := range regexp.MustCompile(`moejs-jit: compiled (\d+) functions`).FindAllStringSubmatch(string(out), -1) {
		k, _ := strconv.Atoi(m[1])
		most = max(most, k)
	}
	if most == 0 {
		t.Skip("the JIT printed no counters in the child: build with -tags moejs_jit on a tree whose JIT runs")
	}
	if most < 131072 {
		t.Fatalf("of %d small live functions, the JIT compiled %d and then stopped: each function's code takes whole pages of its own, and execmem's cap is full", n, most)
	}
}

// Nested Array.prototype.join calls must observe interrupts even when
// each individual array is shorter than the periodic interrupt stride.
func TestBug9JoinIgnoresInterrupt(t *testing.T) {
	s, err := moejs.CompileScript("nested-join.js", `var a = [1, 2];
for (var i = 0; i < 40; i++) a = [a, a];
String(a).length`)
	if err != nil {
		t.Fatal(err)
	}
	rt := moejs.NewRuntime(moejs.Options{})
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := rt.RunScript(s)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	rt.Interrupt("nested-join")
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("the script ended without the interrupt in %v", time.Since(start))
		}
		t.Logf("stopped after %v: %v", time.Since(start), err)
	case <-time.After(time.Second):
		t.Fatalf("join did not stop within 1 s of the interrupt (the goroutine keeps running)")
	}
}
