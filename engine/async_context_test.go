package engine

import (
	"runtime"
	"testing"
	"unsafe"
	"weak"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAsyncContextSizes(t *testing.T) {
	if !is64 {
		t.Skip("64-bit layout")
	}
	for _, c := range []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"promiseData", unsafe.Sizeof(promiseData{}), 32},
		{"promiseObject", unsafe.Sizeof(promiseObject{}), 80},
		{"promiseReaction", unsafe.Sizeof(promiseReaction{}), 64},
		{"thenPromise", unsafe.Sizeof(thenPromise{}), 144},
		{"asyncFrame", unsafe.Sizeof(asyncFrame{}), 160},
		{"job", unsafe.Sizeof(job{}), 48},
		{"Realm", unsafe.Sizeof(Realm{}), 288},
		{"realmLazy", unsafe.Sizeof(realmLazy{}), 160},
		{"jobState", unsafe.Sizeof(jobState{}), 112},
		{"asyncGenerator", unsafe.Sizeof(asyncGenerator{}), 224},
		{"asyncGenRequest", unsafe.Sizeof(asyncGenRequest{}), 40},
	} {
		t.Logf("%s %d B", c.name, c.got)
		assert.Equal(t, c.want, c.got, c.name)
	}
	for _, n := range []int{4, 6, 8, 10, 12, 14, 16, 18, 20, 22, 26, 30, 34, 38, 46, 54, 62} {
		_, size := allocAsyncFrame(n)
		assert.Equal(t, uintptr(160+n*16), size, "registers %d", n)
	}
}

type testAsyncTracker struct{ depth int }

func (t *testAsyncTracker) Capture() any { return nil }
func (t *testAsyncTracker) Enter(any)    { t.depth++ }
func (t *testAsyncTracker) Exit()        { t.depth-- }

func TestAsyncContextCollect(t *testing.T) {
	r := NewRealm()
	r.SetAsyncContextTracker(&testAsyncTracker{})
	p, re := func() (weak.Pointer[Object], weak.Pointer[promiseReaction]) {
		p := r.newPromise()
		r.promiseReact(p, &reactionLog{})
		return weak.Make(p), weak.Make(dataOf(p, kindPromise).last)
	}()
	assert.True(t, gcUntil(func() bool { return p.Value() == nil && re.Value() == nil }))
	runtime.KeepAlive(r)
}

func TestAsyncContextMemory(t *testing.T) {
	r := NewRealmWith(RealmOptions{SharedIntrinsics: true, MemoryLimit: 16 << 20})
	r.SetAsyncContextTracker(&testAsyncTracker{})
	p := r.newPromise()
	before := r.Stats().AllocatedBytes
	r.promiseReact(p, &reactionLog{})
	assert.Equal(t, int64(unsafe.Sizeof(trackedJob{})), r.Stats().AllocatedBytes-before)
	empty := r.MeasureLive(nil)
	_, err := runScriptValue(t, r, `let resolve, p = new Promise(r => resolve = r);
		p.then((buf => () => buf.byteLength)(new ArrayBuffer(1 << 20)));
		(async () => { const buf = new ArrayBuffer(1 << 20); await p; return buf.byteLength })();`)
	require.NoError(t, err)
	check := func(n int64) {
		t.Helper()
		assert.InDelta(t, n, r.MeasureLive(nil)-empty, 64<<10)
	}
	check(2 << 20)
	r.HoldJobs()
	_, err = runScriptValue(t, r, `resolve();
		queueMicrotask((buf => () => buf.byteLength)(new ArrayBuffer(1 << 20)));
		Promise.resolve({buf: new ArrayBuffer(1 << 20), then(f) { f() }});`)
	require.NoError(t, err)
	check(4 << 20)
	require.NoError(t, r.ReleaseJobs(nil))
	check(0)
}

func TestAsyncContextInterruptedModule(t *testing.T) {
	for _, src := range []string{
		`await 0; stop(); for (;;) {}`,   // running frame
		`queueMicrotask(stop); await 0;`, // dropped frame
		`await 0; queueMicrotask(stop);`, // dropped completion
	} {
		r := NewRealm()
		tracker := &testAsyncTracker{}
		r.SetAsyncContextTracker(tracker)
		stop := r.NewNativeFunction(AtomEmpty, 0, func(r *Realm, _ Value, _ []Value) (Value, error) {
			assert.Equal(t, 1, tracker.depth)
			r.Interrupt("stop")
			return Undefined(), nil
		})
		require.NoError(t, r.Global.SetProp(r, r.KeyFromGoString("stop"), ObjectValue(stop)))
		g, err := newModuleHost(t, map[string]string{"m": src}).link("m")
		require.NoError(t, err)
		_, _, err = r.EvaluateGraph(g)
		var ie *InterruptedError
		require.ErrorAs(t, err, &ie)
		assert.Zero(t, tracker.depth)
		r.ClearInterrupt()
		_, p, err := r.EvaluateGraph(g)
		require.ErrorAs(t, err, &ie, src)
		assert.Nil(t, p)
	}
}
