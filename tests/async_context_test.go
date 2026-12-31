package tests

import (
	"errors"
	"runtime"
	"testing"
	"weak"

	"github.com/MoeForge/moejs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type scopeTracker struct {
	current, trace string
	stack          []string
	captures       int
	enters, exits  int
}

func (s *scopeTracker) Capture() any {
	s.captures++
	return s.current
}

func (s *scopeTracker) Enter(token any) {
	s.enters++
	s.stack = append(s.stack, s.current)
	s.current = token.(string)
}

func (s *scopeTracker) Exit() {
	s.exits++
	i := len(s.stack) - 1
	s.current, s.stack = s.stack[i], s.stack[:i]
}

func (s *scopeTracker) check(t *testing.T, scope string) {
	t.Helper()
	assert.Empty(t, s.stack)
	assert.Equal(t, s.enters, s.exits)
	assert.Equal(t, scope, s.current)
}

func trackedRuntime(t *testing.T, opts moejs.Options) (*moejs.Runtime, *scopeTracker) {
	t.Helper()
	rt := moejs.NewRuntime(opts)
	s := &scopeTracker{}
	rt.SetAsyncContextTracker(s)
	require.NoError(t, rt.SetGlobal("record", moejs.NativeFunc(func(*moejs.Realm, moejs.Value, []moejs.Value) (moejs.Value, error) {
		s.trace += s.current
		return moejs.String(""), nil
	})))
	// Change scope within a script, before its jobs run.
	require.NoError(t, rt.SetGlobal("scope", moejs.NativeFunc(func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		s.current = args[0].String()
		return moejs.Undefined(), nil
	})))
	return rt, s
}

func TestRegistrationContext(t *testing.T) {
	rt, s := trackedRuntime(t, moejs.Options{})
	run := func(scope, src string) {
		t.Helper()
		s.current = scope
		p, err := moejs.CompileScript(scope+".js", src)
		require.NoError(t, err)
		_, err = rt.RunScript(p)
		require.NoError(t, err)
		s.check(t, scope)
	}
	run("A", `let resolve; const shared=new Promise(r=>resolve=r); shared.then(record)`)
	run("B", `(async()=>{await shared; record()})()`)
	run("C", `resolve("ok")`)
	assert.Equal(t, "AB", s.trace)
	assert.Equal(t, 2, s.captures)
	assert.Equal(t, 2, s.enters)
}

func TestAsyncContextNestedCalls(t *testing.T) {
	rt, s := trackedRuntime(t, moejs.Options{})
	for i, src := range []string{
		`let done; const p = new Promise(r => done = r);
		 async function inner() { await p; record() }
		 async function outer() { await inner(); record() }`,
		`outer()`,
		`done()`,
	} {
		s.current = []string{"A", "B", "C"}[i]
		_, err := rt.RunScript(mustScript(t, src))
		require.NoError(t, err)
	}
	assert.Equal(t, "BB", s.trace)
	s.check(t, "C")
}

func TestAsyncContextJobs(t *testing.T) {
	for _, tc := range []struct {
		name, src, want string
	}{
		{"settled", `Promise.resolve().then(record);
			scope("B"); Promise.reject().catch(record);
			scope("C"); Promise.resolve().finally(record);
			scope("D"); Promise.reject().finally(record).catch(()=>{});`, "ABCD"},
		{"pending", `let reject; const p = new Promise((_, r) => reject = r);
			p.catch(record); scope("B"); p.finally(record).catch(()=>{}); scope("C"); reject();`, "AB"},
		{"await", `(async () => {
			await 1; record(); scope("B"); await Promise.resolve(); record();
			scope("C"); await {}; record(); scope("D"); try { await Promise.reject() } catch { record() }
		})();`, "ABCD"},
		{"microtask", `queueMicrotask(() => { record(); scope("B"); queueMicrotask(record) });`, "AB"},
		{"thenable", `const x = {then(f) { record(); f(1) }};
			Promise.resolve(x); scope("B"); (async () => { await x; record() })();`, "ABB"},
		{"adoption", `new Promise(r => r(Promise.resolve(1))).then(record);`, "A"},
		{"for await", `let done; const p = new Promise(r => done = r);
			(async () => { for await (const x of [p, 1]) record() })();
			scope("B"); done(1);`, "AA"},
		{"fromAsync", `let done; const p = new Promise(r => done = r);
			Array.fromAsync([p, 1], record); scope("B"); done(1);`, "AA"},
		{"generator await", `let done; const p = new Promise(r => done = r);
			(async function* () { await p; record() })().next();
			scope("B"); done();`, "A"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, s := trackedRuntime(t, moejs.Options{})
			s.current = "A"
			_, err := rt.RunScript(mustScript(t, tc.src+` scope("Z")`))
			require.NoError(t, err)
			assert.Equal(t, tc.want, s.trace)
			s.check(t, "Z")
			assert.Equal(t, s.captures, s.enters)
			if tc.name == "await" {
				assert.Equal(t, 4, s.enters)
			}
		})
	}
}

func TestAsyncContextCombinators(t *testing.T) {
	for _, name := range []string{"all", "allSettled", "any", "race"} {
		t.Run(name, func(t *testing.T) {
			rt, s := trackedRuntime(t, moejs.Options{})
			s.current = "A"
			_, err := rt.RunScript(mustScript(t, `let done; const p = new Promise(r => done = r);
				Promise.`+name+`([p]).then(record); scope("Z"); done(1)`))
			require.NoError(t, err)
			assert.Equal(t, "A", s.trace)
			assert.Equal(t, 2, s.captures) // input reaction and user's then
			assert.Equal(t, 2, s.enters)
			s.check(t, "Z")
		})
	}
}

func TestAsyncContextImport(t *testing.T) {
	h := newLinkHost(t, map[string]string{
		"m.js": `record(); await 1; record();`,
		"s.js": `record();`,
		"e.js": `throw 1;`,
	})
	rt, s := trackedRuntime(t, moejs.Options{Importer: &moejs.Importer{Resolve: h.resolve}})
	for _, name := range []string{"m", "s", "e"} {
		s.current = "A"
		_, err := rt.RunScript(mustScript(t, `import("./`+name+`.js").then(record, record); scope("Z")`))
		require.NoError(t, err)
		s.check(t, "Z")
	}
	assert.Equal(t, "AAAAAA", s.trace)
	assert.Equal(t, 11, s.enters) // link, completion and then for each, plus await and module completion
}

func TestAsyncContextReplace(t *testing.T) {
	rt := moejs.NewRuntime(moejs.Options{})
	a, b := &scopeTracker{current: "A"}, &scopeTracker{current: "B"}
	var seen []string
	require.NoError(t, rt.SetGlobal("record", moejs.NativeFunc(func(*moejs.Realm, moejs.Value, []moejs.Value) (moejs.Value, error) {
		seen = append(seen, a.current+b.current)
		return moejs.Undefined(), nil
	})))
	rt.SetAsyncContextTracker(a)
	_, err := rt.RunScript(mustScript(t, `let done; const shared = new Promise(r => done = r); shared.then(record)`))
	require.NoError(t, err)
	rt.SetAsyncContextTracker(b)
	_, err = rt.RunScript(mustScript(t, `shared.then(record)`))
	require.NoError(t, err)
	a.current, b.current = "X", "Y"
	_, err = rt.RunScript(mustScript(t, `done()`))
	require.NoError(t, err)
	assert.Equal(t, []string{"AY", "XB"}, seen)
	for _, s := range []*scopeTracker{a, b} {
		assert.Equal(t, 1, s.captures)
		assert.Equal(t, 1, s.enters)
	}
	a.check(t, "X")
	b.check(t, "Y")
}

type tokenTracker struct {
	token weak.Pointer[[64]byte]
}

func (s *tokenTracker) Capture() any {
	token := new([64]byte)
	s.token = weak.Make(token)
	return token
}

func (*tokenTracker) Enter(any) {}
func (*tokenTracker) Exit()     {}

func TestAsyncContextTokenReleased(t *testing.T) {
	rt := moejs.NewRuntime(moejs.Options{})
	s := &tokenTracker{}
	rt.SetAsyncContextTracker(s)
	derived, err := rt.RunScript(mustScript(t, `let done; const shared = new Promise(r => done = r); shared.then(x => x)`))
	require.NoError(t, err)
	token := s.token
	runtime.GC()
	require.NotNil(t, token.Value(), "pending reaction lost its token")
	_, err = rt.RunScript(mustScript(t, `done(1)`))
	require.NoError(t, err)
	runtime.GC()
	runtime.GC()
	assert.Nil(t, token.Value(), "derived promise retained the completed reaction's token")
	state, _, ok := moejs.PromiseResult(derived)
	require.True(t, ok)
	assert.Equal(t, moejs.PromiseFulfilled, state)
	runtime.KeepAlive(derived)
	runtime.KeepAlive(rt)
}

func TestAsyncContextDisable(t *testing.T) {
	rt, s := trackedRuntime(t, moejs.Options{})
	s.current = "A"
	_, err := rt.RunScript(mustScript(t, `let done; const p = new Promise(r => done = r);
		p.then(record); (async () => { await p; record() })()`))
	require.NoError(t, err)
	rt.SetAsyncContextTracker(nil)
	s.current = "B"
	_, err = rt.RunScript(mustScript(t, `p.then(record); scope("C"); done(1)`))
	require.NoError(t, err)
	assert.Equal(t, "AAC", s.trace)
	assert.Equal(t, 2, s.captures)
	assert.Equal(t, 2, s.enters)
	s.check(t, "C")
}

func TestAsyncContextDisableBetweenAwaits(t *testing.T) {
	rt, s := trackedRuntime(t, moejs.Options{})
	s.current = "A"
	_, err := rt.RunScript(mustScript(t, `let done; const p = new Promise(r => done = r);
		(async () => { await p; record(); await 1; record() })()`))
	require.NoError(t, err)
	rt.SetAsyncContextTracker(nil)
	s.current = "C"
	_, err = rt.RunScript(mustScript(t, `done()`))
	require.NoError(t, err)
	assert.Equal(t, "AC", s.trace)
	assert.Equal(t, 1, s.captures)
	assert.Equal(t, 1, s.enters)
	s.check(t, "C")
}

func TestAsyncContextExit(t *testing.T) {
	for _, kind := range []string{"throw", "error", "panic", "interrupt", "memory"} {
		t.Run(kind, func(t *testing.T) {
			rt, s := trackedRuntime(t, moejs.Options{MemoryLimit: 1 << 20})
			require.NoError(t, rt.SetGlobal("fail", moejs.NativeFunc(func(r *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
				assert.Equal(t, "A", s.current)
				switch kind {
				case "error":
					return moejs.Undefined(), errors.New("host error")
				case "panic":
					panic("host panic")
				case "interrupt":
					rt.Interrupt("stop")
					return moejs.Undefined(), r.CheckInterrupt()
				case "memory":
					return moejs.Undefined(), r.ChargeMemory(4 << 20)
				}
				return moejs.Undefined(), nil
			})))
			s.current = "A"
			_, err := rt.RunScript(mustScript(t, `queueMicrotask(() => { fail(); throw 1 }); scope("C")`))
			switch kind {
			case "panic":
				var internal *moejs.InternalError
				require.ErrorAs(t, err, &internal)
				assert.Equal(t, "host panic", internal.Value)
			case "interrupt":
				var interrupt *moejs.InterruptedError
				require.ErrorAs(t, err, &interrupt)
			case "memory":
				require.ErrorIs(t, err, moejs.ErrMemoryLimit)
			default:
				require.Error(t, err)
			}
			s.check(t, "C")
			assert.Equal(t, 1, s.enters)
		})
	}
}
