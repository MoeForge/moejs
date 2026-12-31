package tests

import (
	"context"
	"errors"
	"testing"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/eventloop"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func interactive(t *testing.T, name, src string, async bool) *moejs.Script {
	t.Helper()
	s, err := moejs.CompileInteractive(name, src, moejs.CompileOptions{})
	require.NoError(t, err)
	require.Equal(t, name, s.Name())
	require.Equal(t, async, s.HasTopLevelAwait())
	return s
}

func submissionResult(t *testing.T, p moejs.Value, want moejs.PromiseState) moejs.Value {
	t.Helper()
	state, result, ok := moejs.PromiseResult(p)
	require.True(t, ok)
	require.Equal(t, want, state, result.String())
	return result
}

func TestInteractiveSession(t *testing.T) {
	rt := moejs.NewRuntime(moejs.Options{})
	run := func(name, src string, async bool) moejs.Value {
		t.Helper()
		v, err := rt.RunScript(interactive(t, name, src, async))
		require.NoError(t, err)
		rt.ReleaseCallData()
		return v
	}
	p := run("one.js", `const values = await Promise.resolve([1, 2, 3])
let offset = 0
const sum = () => values.reduce((a, b) => a + b, offset)
values.length`, true)
	assert.Equal(t, moejs.Int(3), submissionResult(t, p, moejs.PromiseFulfilled))

	p = run("two.js", `offset = await Promise.resolve(10)
sum()`, true)
	assert.Equal(t, moejs.Int(16), submissionResult(t, p, moejs.PromiseFulfilled))

	p = run("three.js", `await Promise.reject(new Error("example"))`, true)
	reason := submissionResult(t, p, moejs.PromiseRejected)
	stack, err := rt.Get(reason, "stack")
	require.NoError(t, err)
	assert.Contains(t, stack.String(), "Error: example\n    at three.js:1:22")
	assert.Equal(t, moejs.Int(16), run("four.js", "sum()", false))

	// A promise can also be the ordinary completion of a synchronous script.
	p = run("five.js", "Promise.resolve(1)", false)
	assert.Equal(t, moejs.Int(1), submissionResult(t, p, moejs.PromiseFulfilled))
}

func TestInteractiveCompletion(t *testing.T) {
	for _, tc := range []struct{ name, src, want string }{
		{"declarations", `let x = await 3; const y = x; class C {}`, "undefined"},
		{"block", `{ await 2; let x }`, "2"},
		{"loop", `for (let i = 0; i < 3; i++) { await i }`, "2"},
		{"for await", `for await (const n of [1, Promise.resolve(3)]) n * 2`, "6"},
		{"branch", `if (await true) 3; else 4`, "3"},
		{"empty", `1; if (await false) 3`, "undefined"},
		{"unreached", `if (false) await 1; 2`, "2"},
		{"finally", `try { await 3 } finally { await 4 }`, "3"},
		{"catch", `try { await Promise.reject(3) } catch (e) { await e + 1 }`, "4"},
		{"promise", `await 0; Promise.resolve(5)`, "5"},
		{"thenable", `await 0; ({then(resolve) { resolve(6) }})`, "6"},
		{"strict this", `"use strict"; await 0; this === globalThis && (() => this)() === this`, "true"},
		{"sloppy this", `implicit = await 7; this.implicit`, "7"},
		{"arguments", `await 0; typeof arguments`, "undefined"},
		{"global arguments", `globalThis.arguments = 7; await 0; arguments`, "7"},
		{"annex B", `{ function f() { return 7 } } await 0; globalThis.f()`, "7"},
		{"with", `let obj = {x: 2}; with (obj) { x += await 3 } obj.x`, "5"},
		{"eval", `let x = await 2; eval("var y = x + 1"); await 0; globalThis.y`, "3"},
		{"nested", `function f(await) { return await } await f(9)`, "9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := moejs.NewRuntime(moejs.Options{})
			p, err := rt.RunScript(interactive(t, "in.js", tc.src, true))
			require.NoError(t, err)
			assert.Equal(t, tc.want, submissionResult(t, p, moejs.PromiseFulfilled).String())
		})
	}
}

func TestInteractiveErrors(t *testing.T) {
	rt := moejs.NewRuntime(moejs.Options{})
	run := func(src string, async bool) moejs.Value {
		t.Helper()
		v, err := rt.RunScript(interactive(t, "in.js", src, async))
		require.NoError(t, err)
		return v
	}
	throws := func(src string, async bool, name string) {
		t.Helper()
		v, err := rt.RunScript(interactive(t, "in.js", src, async))
		var exc *moejs.Exception
		require.ErrorAs(t, err, &exc)
		assert.Equal(t, name, exc.Name())
		assert.True(t, v.IsUndefined())
	}
	run("let x = 1", false)
	throws("globalThis.ran = true; var fresh; let x = await 2", true, "SyntaxError")
	assert.Equal(t, "1,false,false", run(`[x, "ran" in this, "fresh" in this].join()`, false).String())

	for _, src := range []string{`throw 7; await 0`, `await 0; throw 7`, `await 0; Promise.reject(7)`} {
		assert.Equal(t, moejs.Int(7), submissionResult(t, run(src, true), moejs.PromiseRejected))
	}
	v := run(`"use strict"; await 0; undeclared = 1`, true)
	name, err := rt.Get(submissionResult(t, v, moejs.PromiseRejected), "name")
	require.NoError(t, err)
	assert.Equal(t, "ReferenceError", name.String())

	// Only the interactive grammar accepts both with and top-level await.
	v = run(`with ({}) { await 0; Math.missing() }`, true)
	msg, err := rt.Get(submissionResult(t, v, moejs.PromiseRejected), "message")
	require.NoError(t, err)
	assert.Equal(t, "Math.missing is not a function", msg.String())

	p := run(`x++; let stuck = await Promise.reject("bad"); x++`, true)
	assert.Equal(t, "bad", submissionResult(t, p, moejs.PromiseRejected).String())
	rt.ReleaseCallData()
	assert.Equal(t, moejs.Int(2), run("x", false))
	throws("typeof stuck", false, "ReferenceError")
	throws("let stuck = await 3", true, "SyntaxError")

	// Annex B publishes read before the block finishes initializing x.
	p = run(`{ function read() { return x } let x = await Promise.reject("failed") }`, true)
	assert.Equal(t, "failed", submissionResult(t, p, moejs.PromiseRejected).String())
	throws("read()", false, "ReferenceError")

	gate, resolve, _ := rt.NewPromise()
	require.NoError(t, rt.SetGlobal("gate", gate))
	p = run(`{ function read() { return x } let x = await gate }`, true)
	submissionResult(t, p, moejs.PromisePending)
	throws("read()", false, "ReferenceError")
	require.NoError(t, resolve(moejs.Int(42)))
	submissionResult(t, p, moejs.PromiseFulfilled)
	assert.Equal(t, moejs.Int(42), run("read()", false))
}

func TestInteractiveJobError(t *testing.T) {
	rt := moejs.NewRuntime(moejs.Options{})
	gate, resolve, _ := rt.NewPromise()
	require.NoError(t, rt.SetGlobal("gate", gate))
	const src = `queueMicrotask(() => { throw 7 }); await gate; globalThis.ran = true`
	v, err := rt.RunScript(interactive(t, "job.js", src, true))
	var exc *moejs.Exception
	require.ErrorAs(t, err, &exc)
	assert.Equal(t, moejs.Int(7), exc.Value)
	assert.True(t, v.IsUndefined())

	// The job error hides the promise, but the submission can still resume.
	ran := mustScript(t, "globalThis.ran")
	v, err = rt.RunScript(ran)
	require.NoError(t, err)
	assert.True(t, v.IsUndefined())
	require.NoError(t, resolve(moejs.Undefined()))
	v, err = rt.RunScript(ran)
	require.NoError(t, err)
	assert.Equal(t, moejs.Bool(true), v)
}

func TestInteractiveTypeScript(t *testing.T) {
	rt := moejs.NewRuntime(moejs.Options{})
	opts := moejs.CompileOptions{TypeScript: true, Context: t.Context()}
	s, err := moejs.CompileInteractive("input.ts", `type N = number;
const n: N = await Promise.resolve(6);
n as N`, opts)
	require.NoError(t, err)
	require.True(t, s.HasTopLevelAwait())
	p, err := rt.RunScript(s)
	require.NoError(t, err)
	assert.Equal(t, moejs.Int(6), submissionResult(t, p, moejs.PromiseFulfilled))
	s, err = moejs.CompileInteractive("fail.ts", `const x: number = await n;
  throw new Error("oops");`, opts)
	require.NoError(t, err)
	p, err = rt.RunScript(s)
	require.NoError(t, err)
	stack, err := rt.Get(submissionResult(t, p, moejs.PromiseRejected), "stack")
	require.NoError(t, err)
	assert.Contains(t, stack.String(), "fail.ts:2:9")
	_, err = moejs.CompileInteractive("strict.ts", "await 0;\nwith ({}) {}", opts)
	var se *moejs.SyntaxError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, "strict.ts", se.File)
	assert.Equal(t, 2, se.Line)
	assert.Equal(t, 1, se.Column)

	_, err = moejs.CompileScriptWith("classic.ts", "const n: number = await 1", opts)
	require.ErrorAs(t, err, &se)
}

func TestInteractiveEventLoop(t *testing.T) {
	rt := moejs.NewRuntime(moejs.Options{})
	loop, err := eventloop.New(rt, eventloop.Options{})
	require.NoError(t, err)
	defer loop.Terminate()
	s := interactive(t, "timer.js", `const value = await new Promise(resolve => setTimeout(resolve, 0, 21)); value * 2`, true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var p moejs.Value
	run := func(rt *moejs.Runtime) error {
		var err error
		p, err = rt.RunScript(s)
		return err
	}
	require.NoError(t, rt.RunContext(ctx, run))
	submissionResult(t, p, moejs.PromisePending)
	cancel() // RunContext's cancellation scope has ended.
	rt.ReleaseCallData()
	require.NoError(t, loop.Run(nil))
	assert.Equal(t, moejs.Int(42), submissionResult(t, p, moejs.PromiseFulfilled))
	assert.ErrorIs(t, rt.RunContext(ctx, run), context.Canceled)
}

func TestInteractiveLimits(t *testing.T) {
	for _, memory := range []bool{false, true} {
		src := `await gate; globalThis.ran = true`
		if memory {
			// Grow the live set in the resumed frame.
			src = `await gate; {
				const keep = [];
				for (let i = 0; i < 100000; i++) keep.push({i});
			} globalThis.ran = true`
		}
		rt := moejs.NewRuntime(moejs.Options{MemoryLimit: 2 << 20})
		gate, resolve, _ := rt.NewPromise()
		require.NoError(t, rt.SetGlobal("gate", gate))
		p, err := rt.RunScript(interactive(t, "limit.js", src, true))
		require.NoError(t, err)
		submissionResult(t, p, moejs.PromisePending)
		want := errors.New("stop")
		if memory {
			want = moejs.ErrMemoryLimit
		} else {
			rt.Interrupt(want)
		}
		err = resolve(moejs.Undefined())
		require.ErrorAs(t, err, new(*moejs.InterruptedError), "memory limit: %v", memory)
		assert.ErrorIs(t, err, want)
		assert.Zero(t, rt.Stats().PendingJobs)
		rt.ClearInterrupt()
		rt.ReleaseCallData()
		v, err := rt.RunScript(mustScript(t, `typeof ran`))
		require.NoError(t, err)
		assert.Equal(t, "undefined", v.String())
	}
}

func TestInteractiveReuse(t *testing.T) {
	rt := moejs.NewRuntime(moejs.Options{})
	s := interactive(t, "start.js", `let n = await 0; class Counter { next() { return ++n } }`, true)
	p, err := rt.RunScript(s)
	require.NoError(t, err)
	submissionResult(t, p, moejs.PromiseFulfilled)
	m, err := moejs.Compile("read.js", `export function read() { return n }`)
	require.NoError(t, err)
	require.NoError(t, rt.Load(m))
	step := interactive(t, "step.js", `await new Counter().next()`, true)
	for i := 1; i <= 100; i++ {
		p, err := rt.RunScript(step)
		require.NoError(t, err)
		rt.ReleaseCallData()
		require.Equal(t, moejs.Int(int64(i)), submissionResult(t, p, moejs.PromiseFulfilled))
	}
	got, err := rt.Call(mustHook(t, m, "read"))
	require.NoError(t, err)
	assert.Equal(t, moejs.Int(100), got)
}
