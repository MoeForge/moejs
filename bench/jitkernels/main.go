// Command jitkernels times four small JIT kernels on moejs: K1 method
// calls with property ICs (Richards and DeltaBlue's shape), K1i the same
// loop without the call, K2 building a binary tree (allocation and pointer
// stores, GC on) and K3 Crypto's am3. It prints ns per inner step, the
// best of 5 timed rounds after two warm-up rounds. The JIT's switches
// come from the environment.
//
//	go run -tags moejs_jit ./jitkernels -json
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/MoeForge/moejs"
)

// src holds the kernels and the drivers of each.
const src = `
function Task(id, next) { this.id = id; this.count = 0; this.next = next; }
Task.prototype.step = function () { this.count = this.count + 1; return this.next; };
function makeList(n) { var head = null; for (var i = n - 1; i >= 0; i--) head = new Task(i, head); return head; }
function drive(head, n) { var t = head, k = 0; while (k < n) { t = t.step(); if (t === null) t = head; k = k + 1; } return k; }
function driveI(head, n) { var t = head, k = 0; while (k < n) { t.count = t.count + 1; t = t.next; if (t === null) t = head; k = k + 1; } return k; }
function Node(l, r, k) { this.left = l; this.right = r; this.key = k; }
function build(d, k) { if (d == 0) return null; return new Node(build(d - 1, k * 2), build(d - 1, k * 2 + 1), k); }
function am3(x, w, i, xv, j, c, n) {
  var xl = xv & 0x3fff, xh = xv >> 14;
  while (--n >= 0) {
    var l = x[i] & 0x3fff;
    var h = x[i++] >> 14;
    var m = xh * l + h * xl;
    l = xl * l + ((m & 0x3fff) << 14) + w[j] + c;
    c = (l >> 28) + (m >> 14) + xh * h;
    w[j++] = l & 0xfffffff;
  }
  return c;
}
var head = makeList(64);
var xa = [], wa = [];
for (var i = 0; i < 4096; i++) xa.push((i * 7919 + 13) & 0xfffffff);
for (var i = 0; i < 8192; i++) wa.push(i & 0xfff);
var keep = null;
function driveK1(rounds) { var s = 0; for (var r = 0; r < rounds; r++) s += drive(head, 65536); return s; }
function driveK1I(rounds) { var s = 0; for (var r = 0; r < rounds; r++) s += driveI(head, 65536); return s; }
function driveK2(rounds) { for (var r = 0; r < rounds; r++) keep = build(12, 1); return keep.key; }
function driveK3(rounds) { var s = 0; for (var r = 0; r < rounds; r++) s += am3(xa, wa, 0, 0x1234567, 0, 5, 4096); return s; }
`

type kernel struct {
	Name   string
	Driver string
	Steps  int // inner steps per round
	Rounds int // rounds per timed call
}

var kernels = []kernel{
	{"K1 drive (call + IC)", "driveK1", 65536, 20},
	{"K1i drive (IC, no call)", "driveK1I", 65536, 20},
	{"K2 build (alloc, GC on)", "driveK2", 4095, 200},
	{"K3 am3", "driveK3", 4096, 2000},
}

type result struct {
	Kernel  string    `json:"kernel"`
	NsStep  float64   `json:"ns_per_step"`
	Rounds  []float64 `json:"rounds_ns_per_step"`
	Checked string    `json:"result"`
}

func main() {
	only := flag.String("only", "", "comma-separated drivers (driveK1,driveK3)")
	scale := flag.Float64("scale", 1, "multiply every kernel's rounds (0.1 for a quick run)")
	asJSON := flag.Bool("json", false, "print JSON lines")
	flag.Parse()
	rt := moejs.NewRuntime(moejs.Options{})
	s, err := moejs.CompileScript("kernels.js", src)
	check(err)
	_, err = rt.RunScript(s)
	check(err)
	for _, k := range kernels {
		if *only != "" && !strings.Contains(","+*only+",", ","+k.Driver+",") {
			continue
		}
		rounds := max(1, int(float64(k.Rounds)**scale))
		call, err := moejs.CompileScript("call.js", fmt.Sprintf("%s(%d)", k.Driver, rounds))
		check(err)
		var last moejs.Value
		run := func() time.Duration {
			t := time.Now()
			v, err := rt.RunScript(call)
			check(err)
			last = v
			return time.Since(t)
		}
		run()
		run()
		res := result{Kernel: k.Name, NsStep: math.Inf(1)}
		for range 5 {
			ns := float64(run().Nanoseconds()) / float64(rounds*k.Steps)
			res.Rounds = append(res.Rounds, ns)
			res.NsStep = min(res.NsStep, ns)
		}
		res.Checked = last.String()
		if *asJSON {
			b, _ := json.Marshal(res)
			fmt.Println(string(b))
		} else {
			fmt.Printf("%-26s %8.2f ns/step  (result %s)\n", k.Name, res.NsStep, res.Checked)
		}
	}
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "jitkernels:", err)
		os.Exit(1)
	}
}
