package engine

import (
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
			require.NotContains(t, r.GlobalBindings(), "hostDeleted")
			require.Equal(t, "undefined", evalIn(t, r, `return typeof hostDeleted;`))
			require.Zero(t, deletedCalls)

			// Deleting all remaining cold globals must keep pending host lazy properties intact.
			for _, key := range coldGlobalKeys {
				r.DeleteGlobal(key.String().GoString())
			}
			require.Zero(t, r.coldGlobals)
			require.True(t, r.GlobalBindings()["hostKept"])
			require.Zero(t, keptCalls)
			require.Equal(t, "2", evalIn(t, r, `return String(hostKept);`))
			require.Equal(t, 1, keptCalls)
		})
	}
}

func TestGlobalBindingsPreserveLazyInitialization(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "mutable", true: "shared"}[shared], func(t *testing.T) {
			r := NewRealmWith(RealmOptions{SharedIntrinsics: shared})
			calls := 0
			r.Global.DefineLazyProperty(r, r.KeyFromGoString("hostLazy"), func(*Realm) Value { calls++; return IntValue(1) })
			getter := r.NewNativeFunction(FromGoString("get hostAccessor"), 0, func(*Realm, Value, []Value) (Value, error) { panic("snapshot invoked a getter") })
			r.Global.DefineOwnAccessorFast(r, r.KeyFromGoString("hostAccessor"), getter, nil, attrHidden)
			before := r.coldGlobals
			intl := r.intl
			bindings := r.GlobalBindings()
			require.True(t, bindings["hostLazy"])
			require.True(t, bindings["hostAccessor"])
			require.True(t, bindings["WeakRef"])
			require.True(t, bindings["Intl"])
			require.False(t, bindings["undefined"])
			require.Zero(t, calls)
			require.Equal(t, before, r.coldGlobals)
			require.Same(t, intl, r.intl)
			r.DeleteGlobal("Intl")
			require.NotContains(t, r.GlobalBindings(), "Intl")
			require.NoError(t, r.Global.SetProp(r, r.KeyFromGoString("hostNull"), Null()))
			require.False(t, r.GlobalBindings()["hostNull"])
			_, err := r.Global.Get(r, r.KeyFromGoString("hostLazy"), ObjectValue(r.Global))
			require.NoError(t, err)
			require.Equal(t, 1, calls)
			require.True(t, bindings["Intl"], "snapshot must not follow later mutations")
		})
	}
}
