//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/MoeForge/moejs/internal/jit/execmem"
	"github.com/MoeForge/moejs/internal/jit/masm"
)

// TestJITFarBranches runs functions whose native code is longer than
// arm64's short branches reach (tbz/tbnz +-32 KiB, b.cond/cbz/cbnz and
// ADR +-1 MiB): every slow path is deferred to the code's end, so a long
// body's branches to them do not reach. jitCompile then lowers the
// function again in far mode (jitLower's far); the results must be the
// interpreter's. On arm64 the test also checks that it tests that: the
// near lowering of each function fails with masm.ErrRange. amd64's branches
// all reach (rel32); it runs the programs too.
func TestJITFarBranches(t *testing.T) {
	if !execmem.Available() {
		t.Skip("no executable memory")
	}
	// loop: a loop whose body is past tbz's reach (back edges and the
	// branches to its slow paths); line: straight-line code past b.cond's.
	body := func(n int, loop bool) string {
		var b strings.Builder
		for k := range n {
			fmt.Fprintf(&b, "s=(s+i*%d)|0;if(s&%d)t=(t^s)+o.a|0;else t=t-a[%d]|0;o.b=s;sw=[%d,sw][%d&1];\n",
				k%89+1, 1<<(k%5), k%3, k%7, k)
		}
		pre := "function big(n){var s=0,t=1,sw=0,o={a:1,b:2},a=[1,2,3];"
		if loop {
			return pre + "for(var i=0;i<n;i++){\n" + b.String() + "}return s+\",\"+t+\",\"+o.b+\",\"+sw}\n"
		}
		return pre + "var i=n;\n" + b.String() + "return s+\",\"+t+\",\"+o.b+\",\"+sw}\n"
	}
	cases := []struct {
		name    string
		src     string
		minCode int // the least native code on arm64 (the reach it must pass)
	}{
		{"loop32k", body(20, true), 40 << 10},
		{"line1m", body(400, false), 1100 << 10},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := c.src + "var r=[];for(var j=0;j<3;j++)r.push(big(j+2));[r.join(\"|\"),big]"
			run := func(on bool) (string, *Object) {
				saved := jitCfg
				defer func() { jitCfg = saved }()
				jitCfg.on, jitCfg.threshold = on, 0
				v, err := jitRunSource(t, NewRealm(), src)
				if err != nil {
					t.Fatalf("jit %v: %v", on, err)
				}
				els := v.AsObject().elemsReadOnly()
				return els[0].String(), els[1].AsObject()
			}
			want, _ := run(false)
			got, fn := run(true)
			if got != want {
				t.Fatalf("results differ with the JIT:\ninterpreter: %s\njit:         %s", want, got)
			}
			fd := fn.funcData()
			f := jitFuncOf(fd.meta)
			if f == nil || f.state.Load() != jitFuncCompiled {
				t.Fatalf("big was not compiled")
			}
			n := f.code.Load().block.Len()
			t.Logf("%s: %d code bytes, result %s", runtime.GOARCH, n, got)
			if runtime.GOARCH != "arm64" {
				return
			}
			if n < c.minCode {
				t.Fatalf("big has %d code bytes, want at least %d: the test no longer passes the reach it is for", n, c.minCode)
			}
			L := jitLower(fd.meta, fd.code, &jitCode{pcs: make([]uint32, len(fd.code.Code))}, false)
			if L.err != nil {
				t.Fatal(L.err)
			}
			if _, err := L.A.Finish(); err != masm.ErrRange {
				t.Fatalf("the near lowering gave %v, want masm.ErrRange: the far lowering is not tested", err)
			}
		})
	}
}
