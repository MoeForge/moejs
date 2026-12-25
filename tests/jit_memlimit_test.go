//go:build moejs_jit && (amd64 || arm64)

package tests

import (
	"testing"

	"github.com/MoeForge/moejs"
	"github.com/stretchr/testify/require"
)

// Warm one template under a generous limit, then reuse its code in a
// second runtime. The linked list keeps every allocation reachable.
func TestJITMemoryLimitHotLoop(t *testing.T) {
	mod, err := moejs.Compile("hot.js", `
		function build(n) {
			let p = {x: 0, prev: null};
			for (let i = 0; i < n; i++) p = {x: p.x + 1, prev: p};
			return p.x;
		}
		export function run(n) {
			try { return build(n); }
			catch (e) { mark("catch"); }
			finally { mark("finally"); }
		}`)
	require.NoError(t, err)
	run := mustHook(t, mod, "run")
	marks := new(memMarks)
	load := func(limit int64) *moejs.Runtime {
		rt := moejs.NewRuntime(moejs.Options{MemoryLimit: limit})
		require.NoError(t, rt.SetGlobal("mark", moejs.NativeFunc(marks.fn)))
		require.NoError(t, rt.Load(mod))
		return rt
	}
	warm := load(64 << 20)
	for range 16 {
		_, err = warm.Call(run, moejs.Int(1))
		require.NoError(t, err)
	}
	v, err := warm.Call(run, moejs.Int(150000))
	require.NoError(t, err)
	require.Equal(t, "150000", v.String())
	require.Len(t, marks.seen, 17)
	marks.seen = nil

	const limit = 1 << 20
	rt := load(limit)
	before := rt.Stats().Objects
	_, err = rt.Call(run, moejs.Int(150000))
	hit := requireMemoryHit(t, err, limit)
	require.Contains(t, hit.Stack, "build")
	require.Contains(t, hit.Stack, "run")
	require.Empty(t, marks.seen)
	require.Equal(t, int64(1), rt.Stats().MemoryLimitHits)
	require.Less(t, rt.Stats().Objects-before, int64(limit/48+2))
}
