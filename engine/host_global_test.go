package engine

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeleteGlobalColdIntl(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "mutable", true: "shared"}[shared], func(t *testing.T) {
			r := NewRealmWith(RealmOptions{SharedIntrinsics: shared})
			before := r.intl
			r.DeleteGlobal("Intl")
			require.Same(t, before, r.intl, "hiding a cold global must not install it")
			require.Zero(t, r.coldGlobals&(1<<lateIntl))
			require.False(t, r.HasGlobal("Intl"))
			require.Equal(t, "undefined,false,false", evalIn(t, r, `
return [typeof Intl, "Intl" in globalThis, Object.hasOwn(globalThis, "Intl")].join();`))
			require.Equal(t, "function,function,undefined", evalIn(t, r, `
new Proxy({}, {});
return [typeof Promise, typeof TextEncoder, typeof Intl].join();`))
			r.Global.OwnPropertyKeys()
			require.Equal(t, "undefined|1,234|undefined", evalIn(t, r, `
return [typeof Intl, (1234).toLocaleString("en"), typeof Intl].join("|");`))
			other := NewRealmWith(RealmOptions{SharedIntrinsics: shared})
			require.Equal(t, "1,234", evalIn(t, other, `return new Intl.NumberFormat("en").format(1234);`))
			r.DeleteGlobal("Intl")
			r.DeleteGlobal("missing")
		})
	}
}

func TestDeleteGlobalInitializedIntl(t *testing.T) {
	r := NewRealmWith(RealmOptions{SharedIntrinsics: true})
	key := StringKey(AtomIntl)
	native, err := r.Global.Get(r, key, ObjectValue(r.Global))
	require.NoError(t, err)
	require.True(t, native.AsObject().IsShared())
	require.False(t, r.Global.Delete(r, key), "JavaScript deletion stays restricted")
	r.DeleteGlobal("Intl")
	require.False(t, r.HasGlobal("Intl"))
	require.Equal(t, "undefined", evalIn(t, r, `return typeof Intl;`))

	local := r.NewObject()
	for _, k := range native.AsObject().OwnPropertyKeys() {
		descriptor, _ := native.AsObject().GetOwnProperty(k)
		if k == r.KeyFromGoString("DateTimeFormat") {
			descriptor.SetWritable(true)
			descriptor.SetConfigurable(true)
		}
		ok, err := local.DefineOwnProperty(r, k, descriptor)
		require.NoError(t, err)
		require.True(t, ok)
	}
	require.NoError(t, r.Global.SetProp(r, key, ObjectValue(local)))
	require.True(t, r.HasGlobal("Intl"))
	require.Equal(t, "true,true,1,234", evalIn(t, r, `
Intl.DateTimeFormat = function LocalFormatter() {};
return [Intl.DateTimeFormat.name === "LocalFormatter", Object.isFrozen(Intl.NumberFormat), new Intl.NumberFormat("en").format(1234)].join();`))
	other := NewRealmWith(RealmOptions{SharedIntrinsics: true})
	otherIntl, err := other.Global.Get(other, key, ObjectValue(other.Global))
	require.NoError(t, err)
	require.Same(t, native.AsObject(), otherIntl.AsObject())
	require.Equal(t, "true,DateTimeFormat", evalIn(t, other, `return [Object.isFrozen(Intl), Intl.DateTimeFormat.name].join();`))
}

func TestDeleteGlobalLateIntrinsicsStayUsable(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "mutable", true: "shared"}[shared], func(t *testing.T) {
			r := NewRealmWith(RealmOptions{SharedIntrinsics: shared})
			r.DeleteGlobal("BigInt")
			r.DeleteGlobal("Promise")
			r.DeleteGlobal("TextEncoder")

			// Language syntax and sibling bindings still work without re-exposing deleted globals.
			require.Equal(t, "undefined,12,undefined", evalIn(t, r, `
return [typeof BigInt, (12n).toString(), typeof BigInt].join();`))
			require.Equal(t, "undefined,function,ok,undefined", evalIn(t, r, `
const dec = new TextDecoder();
return [typeof TextEncoder, typeof TextDecoder, dec.decode(new Uint8Array([111, 107])), typeof TextEncoder].join();`))
			require.Equal(t, "undefined,object,undefined", evalIn(t, r, `
async function f() { return 42; }
return [typeof Promise, typeof f(), typeof Promise].join();`))
		})
	}
}

func TestDeleteGlobalEnsureLateConsistency(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "mutable", true: "shared"}[shared], func(t *testing.T) {
			r := NewRealmWith(RealmOptions{SharedIntrinsics: shared})
			r.DeleteGlobal("Promise")
			r.DeleteGlobal("Intl")
			require.False(t, r.HasGlobal("Promise"))
			require.False(t, r.HasGlobal("Intl"))

			r.ensureLate(StringKey(AtomPromise))
			require.NotNil(t, r.promise)
			require.False(t, r.HasGlobal("Promise"))

			r.ensureLate(StringKey(AtomIntl))
			require.NotNil(t, r.intl)
			require.False(t, r.HasGlobal("Intl"))
		})
	}
}

func TestDeleteGlobalHostLazyProperty(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "mutable", true: "shared"}[shared], func(t *testing.T) {
			r := NewRealmWith(RealmOptions{SharedIntrinsics: shared})
			deletedCalls := 0
			keptCalls := 0
			r.Global.DefineLazyProperty(r, r.KeyFromGoString("hostDeleted"), func(*Realm) Value {
				deletedCalls++
				return IntValue(1)
			})
			r.Global.DefineLazyProperty(r, r.KeyFromGoString("hostKept"), func(*Realm) Value {
				keptCalls++
				return IntValue(2)
			})

			// Deleting a pending host lazy property must not invoke its initializer.
			r.DeleteGlobal("hostDeleted")
			require.Zero(t, deletedCalls)
			require.False(t, r.HasGlobal("hostDeleted"))
			require.NotContains(t, r.GlobalNames(), "hostDeleted")
			require.Equal(t, "undefined", evalIn(t, r, `return typeof hostDeleted;`))
			require.Zero(t, deletedCalls)

			// Deleting all remaining cold globals must keep pending host lazy properties intact.
			for _, key := range coldGlobalKeys {
				r.DeleteGlobal(key.String().GoString())
			}
			require.Zero(t, r.coldGlobals)
			require.True(t, r.HasGlobal("hostKept"))
			require.Contains(t, r.GlobalNames(), "hostKept")
			require.Zero(t, keptCalls)
			require.Equal(t, "2", evalIn(t, r, `return String(hostKept);`))
			require.Equal(t, 1, keptCalls)
		})
	}
}

func TestDeleteGlobalInvalidatesGlobalIC(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "mutable", true: "shared"}[shared], func(t *testing.T) {
			r := NewRealmWith(RealmOptions{SharedIntrinsics: shared})
			require.NoError(t, r.Global.SetProp(r, r.KeyFromGoString("icTarget"), IntValue(7)))
			// Warm a hot global lookup loop so both interpreter IC and JIT IC populate.
			require.Equal(t, "1400", evalIn(t, r, `
function readTarget() {
	let s = 0;
	for (let i = 0; i < 200; i++) s += icTarget;
	return s;
}
return String(readTarget());`))
			r.DeleteGlobal("icTarget")
			require.False(t, r.HasGlobal("icTarget"))
			require.Equal(t, "ReferenceError", evalIn(t, r, `
try {
	readTarget();
	return "ok";
} catch (e) {
	return e.name;
}`))
		})
	}
}

func TestHasGlobalAndGlobalNamesLazySafe(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "mutable", true: "shared"}[shared], func(t *testing.T) {
			r := NewRealmWith(RealmOptions{SharedIntrinsics: shared})
			calls := 0
			idxCalls := 0
			r.Global.DefineLazyProperty(r, r.KeyFromGoString("hostLazy"), func(*Realm) Value { calls++; return IntValue(1) })
			r.Global.DefineLazyProperty(r, IndexKey(7), func(*Realm) Value { idxCalls++; return IntValue(7) })
			// Host lazy property overriding a pending cold built-in must not duplicate in GlobalNames.
			r.Global.DefineLazyProperty(r, StringKey(AtomMapName), func(*Realm) Value { calls++; return IntValue(2) })
			getter := r.NewNativeFunction(FromGoString("get hostAccessor"), 0, func(*Realm, Value, []Value) (Value, error) { panic("invoked a getter") })
			r.Global.DefineOwnAccessorFast(r, r.KeyFromGoString("hostAccessor"), getter, nil, attrHidden)
			require.NoError(t, r.Global.SetProp(r, r.KeyFromGoString("hostNull"), Null()))
			require.NoError(t, r.Global.SetProp(r, IndexKey(0), IntValue(10)))
			require.NoError(t, r.Global.SetProp(r, r.KeyFromGoString("日本語"), IntValue(99)))
			require.NoError(t, r.Global.SetProp(r, SymbolKey(SymIterator), IntValue(1)))

			before := r.coldGlobals
			intl := r.intl

			require.True(t, r.HasGlobal("hostLazy"))
			require.True(t, r.HasGlobal("hostAccessor"))
			require.True(t, r.HasGlobal("WeakRef"))
			require.True(t, r.HasGlobal("Intl"))
			require.True(t, r.HasGlobal("undefined"))
			require.True(t, r.HasGlobal("hostNull"))
			require.True(t, r.HasGlobal("0"))
			require.True(t, r.HasGlobal("7"))
			require.True(t, r.HasGlobal("日本語"))
			require.False(t, r.HasGlobal("neverDefinedGlobalName"))
			require.False(t, r.HasGlobal("1"))
			require.False(t, r.HasGlobal("未定義"))

			names := r.GlobalNames()
			require.Contains(t, names, "hostLazy")
			require.Contains(t, names, "hostAccessor")
			require.Contains(t, names, "WeakRef")
			require.Contains(t, names, "Intl")
			require.Contains(t, names, "undefined")
			require.Contains(t, names, "hostNull")
			require.Contains(t, names, "0")
			require.Contains(t, names, "7")
			require.Contains(t, names, "日本語")
			require.NotContains(t, names, "Symbol(Symbol.iterator)")

			// Verify no duplicates (e.g. Map overridden by host lazy property).
			sorted := slices.Clone(names)
			slices.Sort(sorted)
			require.Equal(t, slices.Compact(slices.Clone(sorted)), sorted, "GlobalNames must not contain duplicates")

			require.Zero(t, calls)
			require.Zero(t, idxCalls)
			require.Equal(t, before, r.coldGlobals)
			require.Same(t, intl, r.intl)

			r.DeleteGlobal("Intl")
			r.DeleteGlobal("0")
			r.DeleteGlobal("7")
			require.False(t, r.HasGlobal("Intl"))
			require.False(t, r.HasGlobal("0"))
			require.False(t, r.HasGlobal("7"))
			require.NotContains(t, r.GlobalNames(), "Intl")
			require.NotContains(t, r.GlobalNames(), "0")
			require.NotContains(t, r.GlobalNames(), "7")
			require.Zero(t, idxCalls)

			_, err := r.Global.Get(r, r.KeyFromGoString("hostLazy"), ObjectValue(r.Global))
			require.NoError(t, err)
			require.Equal(t, 1, calls)
		})
	}
}

func TestHasGlobalZeroAllocs(t *testing.T) {
	r := NewRealmWith(RealmOptions{SharedIntrinsics: true})
	require.NoError(t, r.Global.SetProp(r, r.KeyFromGoString("customASCII"), IntValue(1)))
	require.NoError(t, r.Global.SetProp(r, IndexKey(3), IntValue(3)))
	require.NoError(t, r.Global.SetProp(r, r.KeyFromGoString("日本語"), IntValue(9)))
	for _, name := range []string{"Object", "Intl", "customASCII", "3", "日本語", "nonExistentGlobal", "99", "未定義"} {
		allocs := testing.AllocsPerRun(50, func() {
			_ = r.HasGlobal(name)
		})
		require.Zero(t, allocs, "HasGlobal(%q) must not allocate", name)
	}
}

func BenchmarkHasGlobal(b *testing.B) {
	r := NewRealmWith(RealmOptions{SharedIntrinsics: true})
	require.NoError(b, r.Global.SetProp(r, r.KeyFromGoString("customGlobal"), IntValue(1)))
	b.Run("Eager", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if !r.HasGlobal("Object") {
				b.Fatal("expected true")
			}
		}
	})
	b.Run("Cold", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if !r.HasGlobal("Intl") {
				b.Fatal("expected true")
			}
		}
	})
	b.Run("Missing", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if r.HasGlobal("missingGlobalName") {
				b.Fatal("expected false")
			}
		}
	})
}

func BenchmarkGlobalNames(b *testing.B) {
	r := NewRealmWith(RealmOptions{SharedIntrinsics: true})
	b.ReportAllocs()
	for b.Loop() {
		if len(r.GlobalNames()) == 0 {
			b.Fatal("expected non-empty")
		}
	}
}
