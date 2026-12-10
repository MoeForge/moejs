package jitbugs

import (
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/MoeForge/moejs/bench/jitdiff"
)

// Fuel exits must yield to Go so native loops do not delay interrupts or
// stop-the-world GC. The child runs a loop with a one-second interrupt
// while another goroutine collects; the test bounds the longest pause
// and the time beyond the interrupt. It skips when no JIT code runs.
func TestBug18FuelExitNotAPreemptionPoint(t *testing.T) {
	if os.Getenv("JITBUGS_CHILD") == "fuel-preemption" {
		fuelPreemptionChild()
		return
	}
	if testing.Short() {
		t.Skip("child processes, 1 s each")
	}
	line := regexp.MustCompile(`fuel-preemption: kind (\S+), run (\d+) ms, (\d+) collections, longest (\d+) ms`)
	compiled := regexp.MustCompile(`moejs-jit: compiled [1-9]`)
	for _, m := range []struct{ name, opt string }{{"B1", "0"}, {"D", "1"}} {
		t.Run(m.name, func(t *testing.T) {
			cmd, cancel := childCommand("-test.run", "^TestBug18FuelExitNotAPreemptionPoint$", "-test.count=1")
			defer cancel()
			cmd.Env = append(os.Environ(), "JITBUGS_CHILD=fuel-preemption", "GOMAXPROCS=2",
				"MOEJS_JIT=1", "MOEJS_JIT_THRESHOLD=0", "MOEJS_JIT_OPT="+m.opt, "MOEJS_JIT_STATS=1")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("child: %v\n%s", err, out)
			}
			r := line.FindStringSubmatch(string(out))
			if r == nil {
				t.Fatalf("child printed no result line:\n%s", out)
			}
			if !compiled.Match(out) {
				t.Skip("the JIT compiled nothing in the child: build with -tags moejs_jit")
			}
			run, _ := strconv.Atoi(r[2])
			n, _ := strconv.Atoi(r[3])
			longest, _ := strconv.Atoi(r[4])
			t.Logf("%s: %s after %d ms, %d collections, the longest %d ms", m.name, r[1], run, n, longest)
			if r[1] != "interrupted" {
				t.Fatalf("the loop ended %s, want interrupted", r[1])
			}
			if longest > 250 || run > 2000 {
				t.Errorf("%s: a collection waited %d ms (%d in a %d ms run, interrupted at 1000 ms): native code is not preempted at its fuel exits", m.name, longest, n, run)
			}
		})
	}
}

// fuelPreemptionChild runs the loop for 1 s (jitdiff's limit interrupts it) beside a
// goroutine that collects every 10 ms, and prints how long the collections
// took and the JIT's counters.
func fuelPreemptionChild() {
	stop := make(chan struct{})
	res := make(chan string)
	go func() {
		n, longest := 0, time.Duration(0)
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				res <- fmt.Sprintf("%d collections, longest %d ms", n, longest.Milliseconds())
				return
			case <-tick.C:
			}
			t0 := time.Now()
			runtime.GC()
			n++
			longest = max(longest, time.Since(t0))
		}
	}()
	start := time.Now()
	tr := jitdiff.Run(`function f() { var s = 0; for (;;) s = (s + 1) | 0; return s }
f();`, jitdiff.Options{Limit: time.Second})
	took := time.Since(start)
	close(stop)
	fmt.Printf("fuel-preemption: kind %s, run %d ms, %s\n", tr.Kind, took.Milliseconds(), <-res)
	fmt.Println(tr.Stats)
}
