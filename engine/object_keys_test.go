package engine

import (
	"fmt"
	"slices"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestObjectAppendOwnPropertyKeys(t *testing.T) {
	r := NewRealm()
	runScriptsIn(t, r, `
		const sym = Symbol("s");
		globalThis.obj = { b: 1, 2: "two", a: 2, 0: "zero", [sym]: 3 };
		globalThis.arr = [10, 20];
	`)
	obj := jsGlobal(t, r, "obj").AsObject()
	want := obj.OwnPropertyKeys()

	prefix := StringKey(r.InternGoString("keep"))
	buf := make([]PropertyKey, 1, 16)
	buf[0] = prefix
	got := obj.AppendOwnPropertyKeys(buf)
	if len(got) != 1+len(want) {
		t.Fatalf("len(got) = %d, want %d", len(got), 1+len(want))
	}
	if got[0] != prefix {
		t.Fatalf("prefix overwritten: got %v, want %v", got[0], prefix)
	}
	if !slices.Equal(got[1:], want) {
		t.Fatalf("keys = %v, want %v", got[1:], want)
	}
	if cap(got) != 16 {
		t.Fatalf("unexpected reallocation: cap = %d, want 16", cap(got))
	}

	arr := jsGlobal(t, r, "arr").AsObject()
	if gotArr, wantArr := arr.AppendOwnPropertyKeys(nil), arr.OwnPropertyKeys(); !slices.Equal(gotArr, wantArr) {
		t.Fatalf("array keys = %v, want %v", gotArr, wantArr)
	}
}

func TestObjectAppendOwnPropertyKeysDict(t *testing.T) {
	r := NewRealm()
	runScriptsIn(t, r, `
		const s1 = Symbol("s1");
		const s2 = Symbol("s2");
		const sDel = Symbol("sDel");
		const sHidden = Symbol("sHidden");
		const o = {};
		for (let i = 0; i < 80; i++) o["k" + i] = i;
		o[3] = 1;
		o[0] = 2;
		o[100000] = 3;
		o["419"] = 4;
		o[s1] = 10;
		o[s2] = 20;
		o[sDel] = 30;
		Object.defineProperty(o, "hidden", { value: 6, enumerable: false });
		Object.defineProperty(o, 7, { value: 7, enumerable: false });
		Object.defineProperty(o, sHidden, { value: 40, enumerable: false });
		delete o.k10;
		delete o.k20;
		delete o.k5;
		o.k5 = 8;
		delete o[sDel];
		delete o[s2];
		o[s2] = 21;
		globalThis.o = o;
	`)

	o := jsGlobal(t, r, "o").AsObject()
	require.NotZero(t, o.flags&flagDict, "expected dictionary-mode object")
	require.NotNil(t, o.dictTable().sparse, "expected sparse index storage")

	wantNames := []string{"0", "3", "7", "419", "100000"}
	for i := range 80 {
		if i == 5 || i == 10 || i == 20 {
			continue
		}
		wantNames = append(wantNames, fmt.Sprintf("k%d", i))
	}
	wantNames = append(wantNames, "hidden", "k5", "Symbol(s1)", "Symbol(sHidden)", "Symbol(s2)")

	want := o.OwnPropertyKeys()
	require.Equal(t, wantNames, keyNames(want))
	require.Equal(t, want, o.AppendOwnPropertyKeys(nil))
	require.Equal(t, want, o.AppendOwnPropertyKeys([]PropertyKey{}))

	prefix := StringKey(r.InternGoString("keep"))
	preSized := make([]PropertyKey, 1, 128)
	preSized[0] = prefix
	prePtr := unsafe.SliceData(preSized)
	gotPre := o.AppendOwnPropertyKeys(preSized)
	require.Equal(t, prefix, gotPre[0])
	require.Equal(t, want, gotPre[1:])
	assert.Same(t, prePtr, unsafe.SliceData(gotPre))

	gotGrow := o.AppendOwnPropertyKeys([]PropertyKey{prefix})
	require.Equal(t, prefix, gotGrow[0])
	require.Equal(t, want, gotGrow[1:])
}

func TestObjectAppendOwnPropertyKeysPrefixIsolation(t *testing.T) {
	r := NewRealm()
	runScriptsIn(t, r, `
		const sym = Symbol("s");
		globalThis.shapeObj = { b: 1, 2: "two", a: 2, 0: "zero", [sym]: 3 };
		const dictObj = {};
		for (let i = 0; i < 80; i++) dictObj["k" + i] = i;
		dictObj[100000] = 9;
		globalThis.dictObj = dictObj;
	`)

	prefix := StringKey(r.InternGoString("prefix"))
	s1 := StringKey(r.InternGoString("sentinel1"))
	s2 := StringKey(r.InternGoString("sentinel2"))
	s3 := StringKey(r.InternGoString("sentinel3"))

	for _, name := range []string{"shapeObj", "dictObj"} {
		t.Run(name, func(t *testing.T) {
			obj := jsGlobal(t, r, name).AsObject()
			want := obj.OwnPropertyKeys()

			for _, maxCap := range []int{1, 2} {
				backing := []PropertyKey{prefix, s1, s2, s3}
				got := obj.AppendOwnPropertyKeys(backing[:1:maxCap])
				require.Equal(t, 1+len(want), len(got))
				require.Equal(t, prefix, got[0])
				require.Equal(t, want, got[1:])
				assert.Equal(t, []PropertyKey{prefix, s1, s2, s3}, backing, "capped sub-slice (cap=%d) must not overwrite backing tail", maxCap)
				assert.NotSame(t, unsafe.SliceData(backing), unsafe.SliceData(got))
			}
		})
	}
}

func TestObjectAppendOwnPropertyKeysReuseNoAlloc(t *testing.T) {
	r := NewRealm()
	runScriptsIn(t, r, `
		const sym = Symbol("s");
		globalThis.shapeObj = {
			k0: 0, k1: 1, k2: 2, k3: 3, k4: 4,
			k5: 5, k6: 6, k7: 7, k8: 8, k9: 9,
			[sym]: 10,
		};
		const dictObj = {};
		for (let i = 0; i < 80; i++) dictObj["k" + i] = i;
		delete dictObj.k10;
		delete dictObj.k5;
		dictObj.k5 = 99;
		globalThis.dictObj = dictObj;
		globalThis.denseArr = [0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15];
		const indexedObj = { a: 1, b: 2 };
		indexedObj[0] = 10;
		indexedObj[3] = 30;
		indexedObj[12] = 120;
		globalThis.indexedObj = indexedObj;
	`)

	shapeObj := jsGlobal(t, r, "shapeObj").AsObject()
	require.Zero(t, shapeObj.flags&flagDict)
	require.Zero(t, shapeObj.elemLen())

	dictObj := jsGlobal(t, r, "dictObj").AsObject()
	require.NotZero(t, dictObj.flags&flagDict)
	require.Nil(t, dictObj.dictTable().sparse)

	denseArr := jsGlobal(t, r, "denseArr").AsObject()
	require.Equal(t, ClassArray, denseArr.Class())
	require.Equal(t, 16, denseArr.elemLen())

	indexedObj := jsGlobal(t, r, "indexedObj").AsObject()
	require.Equal(t, ClassObject, indexedObj.Class())
	require.Equal(t, 13, indexedObj.elemLen())
	if dt := indexedObj.dictTable(); dt != nil {
		require.Empty(t, dt.sparse)
	}

	cases := []struct {
		name string
		obj  *Object
	}{
		{"shape", shapeObj},
		{"dict", dictObj},
		{"denseArray", denseArr},
		{"indexed", indexedObj},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.obj.OwnPropertyKeys()
			buf := make([]PropertyKey, 0, tc.obj.keyCap())
			buf = tc.obj.AppendOwnPropertyKeys(buf[:0])
			require.Zero(t, tc.obj.flags&flagHasLazy)
			require.Equal(t, want, buf)

			basePtr := unsafe.SliceData(buf)
			baseCap := cap(buf)
			allocs := testing.AllocsPerRun(50, func() {
				buf = tc.obj.AppendOwnPropertyKeys(buf[:0])
			})
			assert.Zero(t, allocs, "reusing pre-sized slice must not allocate")
			assert.Equal(t, want, buf)
			assert.Same(t, basePtr, unsafe.SliceData(buf))
			assert.Equal(t, baseCap, cap(buf))
		})
	}
}

func TestObjectAppendOwnPropertyKeysProxyAndNamespace(t *testing.T) {
	t.Run("Proxy", func(t *testing.T) {
		r := NewRealm()
		runScriptsIn(t, r, `
			globalThis.trapCalls = 0;
			globalThis.proxy = new Proxy({ a: 1, 0: "zero" }, {
				ownKeys() {
					globalThis.trapCalls++;
					throw new Error("ownKeys trap should not run");
				},
			});
		`)
		proxy := jsGlobal(t, r, "proxy").AsObject()
		require.Equal(t, ClassProxy, proxy.Class())
		assert.Empty(t, proxy.OwnPropertyKeys())
		assert.Empty(t, proxy.AppendOwnPropertyKeys(nil))

		prefix := StringKey(r.InternGoString("keep"))
		got := proxy.AppendOwnPropertyKeys([]PropertyKey{prefix})
		assert.Equal(t, []PropertyKey{prefix}, got)
		assert.Equal(t, 0.0, jsNumber(t, jsGlobal(t, r, "trapCalls")))

		_, err := r.OwnKeys(proxy)
		require.Error(t, err)
		assert.Equal(t, 1.0, jsNumber(t, jsGlobal(t, r, "trapCalls")))
	})

	t.Run("ModuleNamespace", func(t *testing.T) {
		r, _, err := evalGraph(t, map[string]string{
			"main": `import * as ns from "m"; globalThis.ns = ns;`,
			"m":    `export const b = 1; export let a = 2; export default 3;`,
		}, "main")
		require.NoError(t, err)

		ns := jsGlobal(t, r, "ns").AsObject()
		require.Equal(t, ClassProxy, ns.Class())
		require.True(t, ns.IsModuleNamespace())
		assert.Empty(t, ns.OwnPropertyKeys())
		assert.Empty(t, ns.AppendOwnPropertyKeys(nil))

		prefix := StringKey(r.InternGoString("keep"))
		got := ns.AppendOwnPropertyKeys([]PropertyKey{prefix})
		assert.Equal(t, []PropertyKey{prefix}, got)

		ownKeys, err := r.OwnKeys(ns)
		require.NoError(t, err)
		assert.Equal(t, []string{"a", "b", "default", "Symbol(Symbol.toStringTag)"}, keyNames(ownKeys))
	})
}

func TestObjectAppendOwnPropertyKeysLazyAndExotic(t *testing.T) {
	r := NewRealm()

	lazyObj := r.NewObject()
	require.NoError(t, lazyObj.SetProp(r, r.KeyFromGoString("a"), IntValue(1)))
	lazyObj.DefineLazyProperty(r, r.KeyFromGoString("lz"), func(*Realm) Value { return IntValue(2) })
	require.NotZero(t, lazyObj.flags&flagHasLazy)
	gotLazy := lazyObj.AppendOwnPropertyKeys(nil)
	assert.Zero(t, lazyObj.flags&flagHasLazy)
	assert.Equal(t, []string{"a", "lz"}, keyNames(gotLazy))
	assert.Equal(t, lazyObj.OwnPropertyKeys(), gotLazy)

	runScriptsIn(t, r, `
		function mkArr() { return [1, 2, 3]; }
		globalThis.sharedArr = mkArr();
		globalThis.strObj = new String("ab");
		globalThis.ta = new Uint8Array(3);
	`)
	prefix := StringKey(r.InternGoString("keep"))

	sharedArr := jsGlobal(t, r, "sharedArr").AsObject()
	gotShared := sharedArr.AppendOwnPropertyKeys(nil)
	assert.Zero(t, sharedArr.flags&flagHasLazy)
	assert.Equal(t, []string{"0", "1", "2", "length"}, keyNames(gotShared))
	assert.Equal(t, sharedArr.OwnPropertyKeys(), gotShared)

	for _, name := range []string{"strObj", "ta"} {
		obj := jsGlobal(t, r, name).AsObject()
		want := obj.OwnPropertyKeys()
		assert.Equal(t, want, obj.AppendOwnPropertyKeys(nil), name)
		gotPre := obj.AppendOwnPropertyKeys([]PropertyKey{prefix})
		assert.Equal(t, prefix, gotPre[0], name)
		assert.Equal(t, want, gotPre[1:], name)
	}
}

var objectKeysSink []PropertyKey

func BenchmarkObjectAppendOwnPropertyKeys(b *testing.B) {
	r := NewRealm()
	shapeObj := r.NewObject()
	for _, n := range []string{"model", "prompt", "size", "duration", "seed", "quality", "style", "n", "user", "format"} {
		shapeObj.DefineOwnDataFast(r, key(r, n), IntValue(1), attrDefault)
	}

	dictObj := r.NewObject()
	for i := range 80 {
		dictObj.DefineOwnDataFast(r, key(r, fmt.Sprintf("k%d", i)), IntValue(i), attrDefault)
	}
	if dictObj.flags&flagDict == 0 {
		b.Fatal("expected dictionary mode")
	}

	items := make([]Value, 16)
	for i := range items {
		items[i] = IntValue(i)
	}
	denseArr := r.NewArrayFromSlice(items)

	indexedObj := r.NewObject()
	indexedObj.DefineOwnDataFast(r, key(r, "a"), IntValue(1), attrDefault)
	indexedObj.DefineOwnDataFast(r, key(r, "b"), IntValue(2), attrDefault)
	for _, idx := range []uint32{0, 3, 7, 12} {
		_ = indexedObj.SetProp(r, IndexKey(idx), IntValue(int(idx)))
	}

	cases := []struct {
		name string
		obj  *Object
	}{
		{"Shape10", shapeObj},
		{"Dict80", dictObj},
		{"DenseArray16", denseArr},
		{"Indexed", indexedObj},
	}

	for _, tc := range cases {
		b.Run("OwnPropertyKeys/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				objectKeysSink = tc.obj.OwnPropertyKeys()
			}
		})
		b.Run("AppendReuse/"+tc.name, func(b *testing.B) {
			buf := make([]PropertyKey, 0, tc.obj.keyCap())
			b.ReportAllocs()
			for b.Loop() {
				buf = tc.obj.AppendOwnPropertyKeys(buf[:0])
				objectKeysSink = buf
			}
		})
	}
}
