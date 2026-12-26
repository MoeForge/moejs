package tests

import (
	"context"
	"errors"
	"math/big"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/stretchr/testify/require"
)

func TestHostBudgetsAndCancelIsolation(t *testing.T) {
	t.Run("CancellationStressIsolation", func(t *testing.T) {
		mod, err := moejs.Compile("budget.js", `
export function spinForever() {
  while (true) {}
}
export function selectModel(model) {
  return model === "chat" ? "chat-v2" : model;
}
`)
		require.NoError(t, err)
		spinHook, err := mod.Hook("spinForever")
		require.NoError(t, err)
		selHook, err := mod.Hook("selectModel")
		require.NoError(t, err)

		rt := moejs.NewRuntime(moejs.Options{MemoryLimit: 4 << 20})
		require.NoError(t, rt.Load(mod))

		for i := range 25 {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Millisecond)
			err := rt.RunContext(ctx, func(rt *moejs.Runtime) error {
				_, err := rt.Call(spinHook)
				return err
			})
			cancel()
			var ie *moejs.InterruptedError
			require.True(t, errors.As(err, &ie), "iteration %d: expected InterruptedError, got %v", i, err)

			// Calling again before ResetAfterCancel must remain interrupted (fail-closed).
			_, err = rt.Call(selHook, moejs.String("chat"))
			require.True(t, errors.As(err, &ie), "iteration %d: pending interrupt must remain until cleared", i)

			rt.ResetAfterCancel()

			// Next clean request must succeed without poisoning.
			out, err := rt.Call(selHook, moejs.String("chat"))
			require.NoError(t, err, "iteration %d", i)
			got, err := rt.ToGo(out)
			require.NoError(t, err)
			require.Equal(t, "chat-v2", got)
			rt.ReleaseCallData()
		}
	})

	t.Run("OutputAndNodeBudgets", func(t *testing.T) {
		mod, err := moejs.Compile("outputs.js", `
export function bigString(n) { return "x".repeat(n); }
export function bigArray(n) {
  const a = [];
  for (let i = 0; i < n; i++) a.push(i);
  return a;
}
export function smallObj() { return { model: "chat-v2", ok: true }; }
`)
		require.NoError(t, err)
		rt := moejs.NewRuntime(moejs.Options{
			MaxOutputBytes: 512,
			MaxToGoNodes:   32,
		})
		require.NoError(t, rt.Load(mod))

		strHook, _ := mod.Hook("bigString")
		arrHook, _ := mod.Hook("bigArray")
		okHook, _ := mod.Hook("smallObj")

		v, err := rt.Call(strHook, moejs.Int(2048))
		require.NoError(t, err)
		_, err = rt.ToGo(v)
		require.ErrorIs(t, err, moejs.ErrOutputLimit)
		_, err = rt.AppendJSON(nil, v)
		require.ErrorIs(t, err, moejs.ErrOutputLimit)

		a, err := rt.Call(arrHook, moejs.Int(64))
		require.NoError(t, err)
		_, err = rt.ToGo(a)
		require.ErrorIs(t, err, moejs.ErrOutputLimit)

		small, err := rt.Call(okHook)
		require.NoError(t, err)
		g, err := rt.ToGo(small)
		require.NoError(t, err)
		require.Equal(t, map[string]any{"model": "chat-v2", "ok": true}, g)
		b, err := rt.AppendJSON(nil, small)
		require.NoError(t, err)
		require.Equal(t, `{"model":"chat-v2","ok":true}`, string(b))
		rt.ReleaseCallData()
	})

	t.Run("ObjectAndProxyKeysRespectMaxOutputBytesWithoutDoubleNodeCount", func(t *testing.T) {
		mod, err := moejs.Compile("keys.js", `
export function bigShapeKey() { return { ["k".repeat(100000)]: 1 }; }
export function bigDictKey() {
  const o = { ["k".repeat(100000)]: 1, x: 1 };
  delete o.x;
  return o;
}
export function bigProxyKey() {
  const k = "p".repeat(50000);
  return new Proxy({}, {
    ownKeys() { return [k]; },
    getOwnPropertyDescriptor(t, prop) {
      if (prop === k) return { enumerable: true, configurable: true, value: 1 };
    },
    get() { return 1; },
  });
}
export function twoProps() { return { a: 1, b: 2 }; }
`)
		require.NoError(t, err)
		rt := moejs.NewRuntime(moejs.Options{
			MaxOutputBytes: 512,
			MaxToGoNodes:   3,
		})
		require.NoError(t, rt.Load(mod))

		for _, name := range []string{"bigShapeKey", "bigDictKey", "bigProxyKey"} {
			hook, err := mod.Hook(name)
			require.NoError(t, err)
			v, err := rt.Call(hook)
			require.NoError(t, err, name)
			_, err = rt.ToGo(v)
			require.ErrorIs(t, err, moejs.ErrOutputLimit, name)
			rt.ReleaseCallData()
		}

		// Two-property object needs 3 nodes (root + 2 values); keys must not increment nodes.
		twoHook, err := mod.Hook("twoProps")
		require.NoError(t, err)
		v, err := rt.Call(twoHook)
		require.NoError(t, err)
		got, err := rt.ToGo(v)
		require.NoError(t, err)
		require.Equal(t, map[string]any{"a": int64(1), "b": int64(2)}, got)
		rt.ReleaseCallData()
	})

	t.Run("AppendJSONRejectsOversizedStringBeforeAlloc", func(t *testing.T) {
		mod, err := moejs.Compile("bigjson.js", `
export function bigStr() { return "x".repeat(20_000_000); }
export function bigObjVal() { return { a: "x".repeat(20_000_000) }; }
export function bigObjKey() { return { ["k".repeat(20_000_000)]: 1 }; }
export function bigRope() { return "a".repeat(10_000_000) + "b".repeat(10_000_000); }
export function pass(x) { return x; }
`)
		require.NoError(t, err)
		rt := moejs.NewRuntime(moejs.Options{MaxOutputBytes: 512})
		require.NoError(t, rt.Load(mod))

		prefix := []byte("pre:")
		for _, name := range []string{"bigStr", "bigObjVal", "bigObjKey", "bigRope"} {
			hook, err := mod.Hook(name)
			require.NoError(t, err)
			v, err := rt.Call(hook)
			require.NoError(t, err, name)

			// Warm up once, then verify AppendJSON/AppendJSONWith fail fast with < 1 MiB allocated.
			out, err := rt.AppendJSON(prefix, v)
			require.ErrorIs(t, err, moejs.ErrOutputLimit, name)
			require.Equal(t, prefix, out, name)

			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			out, err = rt.AppendJSON(prefix, v)
			runtime.ReadMemStats(&after)
			require.ErrorIs(t, err, moejs.ErrOutputLimit, name)
			require.Equal(t, prefix, out, name)
			require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(1<<20), "%s AppendJSON allocated %d bytes", name, after.TotalAlloc-before.TotalAlloc)

			runtime.ReadMemStats(&before)
			out, err = rt.AppendJSONWith(prefix, v, moejs.JSONOptions{Strict: true})
			runtime.ReadMemStats(&after)
			require.ErrorIs(t, err, moejs.ErrOutputLimit, name)
			require.Equal(t, prefix, out, name)
			require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(1<<20), "%s AppendJSONWith allocated %d bytes", name, after.TotalAlloc-before.TotalAlloc)
			rt.ReleaseCallData()
		}

		// Oversized lazy Go string must also fail before decoding/copying.
		passHook, err := mod.Hook("pass")
		require.NoError(t, err)
		arg, err := rt.FromGo(strings.Repeat("z", 20_000_000))
		require.NoError(t, err)
		v, err := rt.Call(passHook, arg)
		require.NoError(t, err)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		out, err := rt.AppendJSON(prefix, v)
		runtime.ReadMemStats(&after)
		require.ErrorIs(t, err, moejs.ErrOutputLimit)
		require.Equal(t, prefix, out)
		require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(1<<20), "lazy AppendJSON allocated %d bytes", after.TotalAlloc-before.TotalAlloc)
		rt.ReleaseCallData()
	})

	t.Run("HostPassThroughRespectsOutputAndNodeBudgets", func(t *testing.T) {
		mod, err := moejs.Compile("pass.js", `export function pass(x) { return x; }`)
		require.NoError(t, err)
		passHook, err := mod.Hook("pass")
		require.NoError(t, err)
		rt := moejs.NewRuntime(moejs.Options{
			MaxOutputBytes: 64,
			MaxToGoNodes:   4,
		})
		require.NoError(t, rt.Load(mod))

		bigMap := map[string]any{"payload": string(make([]byte, 4096))}
		arg, err := rt.FromGo(bigMap)
		require.NoError(t, err)
		res, err := rt.Call(passHook, arg)
		require.NoError(t, err)
		_, err = rt.ToGo(res)
		require.ErrorIs(t, err, moejs.ErrOutputLimit)
		_, err = rt.AppendJSON(nil, res)
		require.ErrorIs(t, err, moejs.ErrOutputLimit)
		rt.ReleaseCallData()

		bigArr := make([]any, 32)
		for i := range bigArr {
			bigArr[i] = i
		}
		arg2, err := rt.FromGo(bigArr)
		require.NoError(t, err)
		res2, err := rt.Call(passHook, arg2)
		require.NoError(t, err)
		_, err = rt.ToGo(res2)
		require.ErrorIs(t, err, moejs.ErrOutputLimit)
		rt.ReleaseCallData()

		// Nested non-switch types (struct, []int, named map, *big.Int) must not bypass budgets.
		type namedMap map[string]string
		type bigStruct struct{ Data string }
		ints := make([]int, 32)
		hugeBig := new(big.Int).Lsh(big.NewInt(1), 1024)
		for _, tc := range []struct {
			name string
			in   any
		}{
			{"struct", map[string]any{"s": bigStruct{Data: string(make([]byte, 4096))}}},
			{"ints", map[string]any{"n": ints}},
			{"namedMap", map[string]any{"m": namedMap{"k": string(make([]byte, 256))}}},
			{"bigint", map[string]any{"b": hugeBig}},
		} {
			arg, err := rt.FromGo(tc.in)
			require.NoError(t, err, tc.name)
			res, err := rt.Call(passHook, arg)
			require.NoError(t, err, tc.name)
			_, err = rt.ToGo(res)
			require.ErrorIs(t, err, moejs.ErrOutputLimit, tc.name)
			rt.ReleaseCallData()
		}

		// Repeated pointers to the same value must still charge every slot.
		one := 1
		ptrs := make([]*int, 32)
		for i := range ptrs {
			ptrs[i] = &one
		}
		argPtrs, err := rt.FromGo(map[string]any{"p": ptrs})
		require.NoError(t, err)
		resPtrs, err := rt.Call(passHook, argPtrs)
		require.NoError(t, err)
		_, err = rt.ToGo(resPtrs)
		require.ErrorIs(t, err, moejs.ErrOutputLimit)
		rt.ReleaseCallData()

		// Cyclic unmodified host map/slice under budgets must not hit MaxToGoDepth.
		cycRT := moejs.NewRuntime(moejs.Options{MaxOutputBytes: 256, MaxToGoNodes: 16})
		require.NoError(t, cycRT.Load(mod))
		cycMap := map[string]any{"ok": true}
		cycMap["self"] = cycMap
		argCyc, err := cycRT.FromGo(cycMap)
		require.NoError(t, err)
		resCyc, err := cycRT.Call(passHook, argCyc)
		require.NoError(t, err)
		gotCyc, err := cycRT.ToGo(resCyc)
		require.NoError(t, err)
		require.Equal(t, reflect.ValueOf(cycMap).Pointer(), reflect.ValueOf(gotCyc).Pointer())
		cycRT.ReleaseCallData()

		cycSlice := make([]any, 1)
		cycSlice[0] = cycSlice
		argSlice, err := cycRT.FromGo(cycSlice)
		require.NoError(t, err)
		resSlice, err := cycRT.Call(passHook, argSlice)
		require.NoError(t, err)
		gotSlice, err := cycRT.ToGo(resSlice)
		require.NoError(t, err)
		require.Equal(t, reflect.ValueOf(cycSlice).Pointer(), reflect.ValueOf(gotSlice).Pointer())
		cycRT.ReleaseCallData()
	})

	t.Run("MemoryLimitRecovery", func(t *testing.T) {
		mod, err := moejs.Compile("mem.js", `
export function allocBomb() {
  const arr = [];
  while (true) arr.push("x".repeat(65536));
}
export function ping() { return "ok"; }
`)
		require.NoError(t, err)
		rt := moejs.NewRuntime(moejs.Options{MemoryLimit: 2 << 20})
		require.NoError(t, rt.Load(mod))

		bomb, _ := mod.Hook("allocBomb")
		ping, _ := mod.Hook("ping")

		_, err = rt.Call(bomb)
		require.ErrorIs(t, err, moejs.ErrMemoryLimit)

		rt.ResetAfterCancel()
		out, err := rt.Call(ping)
		require.NoError(t, err)
		g, err := rt.ToGo(out)
		require.NoError(t, err)
		require.Equal(t, "ok", g)
		rt.ReleaseCallData()
	})

	t.Run("ModuleStatePersistsAcrossReset", func(t *testing.T) {
		// Documented contract: ResetAfterCancel does NOT reset module globals;
		// strict multi-tenant isolation requires a fresh Runtime per task.
		mod, err := moejs.Compile("state.js", `
let count = 0;
export function bump() { return ++count; }
`)
		require.NoError(t, err)
		rt1 := moejs.NewRuntime(moejs.Options{})
		require.NoError(t, rt1.Load(mod))
		bump, _ := mod.Hook("bump")
		v1, err := rt1.Call(bump)
		require.NoError(t, err)
		require.Equal(t, int64(1), func() any { g, _ := rt1.ToGo(v1); return g }())
		rt1.ResetAfterCancel()
		v2, err := rt1.Call(bump)
		require.NoError(t, err)
		require.Equal(t, int64(2), func() any { g, _ := rt1.ToGo(v2); return g }())

		rt2 := moejs.NewRuntime(moejs.Options{})
		require.NoError(t, rt2.Load(mod))
		v3, err := rt2.Call(bump)
		require.NoError(t, err)
		require.Equal(t, int64(1), func() any { g, _ := rt2.ToGo(v3); return g }())
	})

	t.Run("AppendJSONFallbackNullBytesContract", func(t *testing.T) {
		mod, err := moejs.Compile("append_budget.js", `
export function makeFn() { return function() {}; }
export function makeSym() { return Symbol("s"); }
export function makeToJSONUndef() { return { toJSON() { return undefined; } }; }
export function makeToJSONUndefQueued() {
  return {
    toJSON() {
      queueMicrotask(() => { globalThis.__budgetRan = true; });
      return undefined;
    }
  };
}
export function didRun() { return !!globalThis.__budgetRan; }
export function resetRun() { globalThis.__budgetRan = false; }
export function makeZh() { return "中"; }
export function makeQuote() { return "\""; }
`)
		require.NoError(t, err)

		call := func(rt *moejs.Runtime, name string) moejs.Value {
			h, err := mod.Hook(name)
			require.NoError(t, err)
			v, err := rt.Call(h)
			require.NoError(t, err)
			return v
		}

		for _, maxB := range []int64{0, 3, 4, 5} {
			rt := moejs.NewRuntime(moejs.Options{MaxOutputBytes: maxB})
			require.NoError(t, rt.Load(mod))

			for _, tc := range []struct {
				name string
				val  moejs.Value
			}{
				{"null", moejs.Null()},
				{"undefined", moejs.Undefined()},
				{"fn", call(rt, "makeFn")},
				{"symbol", call(rt, "makeSym")},
				{"toJSON_undefined", call(rt, "makeToJSONUndef")},
			} {
				prefix := []byte("p:")
				out, err := rt.AppendJSON(prefix, tc.val)
				if maxB == 3 {
					require.ErrorIs(t, err, moejs.ErrOutputLimit, "%s max=%d", tc.name, maxB)
					require.Equal(t, prefix, out, "%s max=%d", tc.name, maxB)
				} else {
					require.NoError(t, err, "%s max=%d", tc.name, maxB)
					require.Equal(t, "p:null", string(out), "%s max=%d", tc.name, maxB)
				}
			}

			// Spare capacity must not bypass the fallback byte check or corrupt prefix.
			spare := make([]byte, 2, 66)
			copy(spare, "p:")
			out, err := rt.AppendJSON(spare, moejs.Undefined())
			if maxB == 3 {
				require.ErrorIs(t, err, moejs.ErrOutputLimit)
				require.Equal(t, "p:", string(out))
			} else {
				require.NoError(t, err)
				require.Equal(t, "p:null", string(out))
			}

			// Strict mode must preserve LossyJSONError even when maxBytes=3.
			out, err = rt.AppendJSONWith([]byte("p:"), moejs.Undefined(), moejs.JSONOptions{Strict: true})
			var lossErr *moejs.LossyJSONError
			require.True(t, errors.As(err, &lossErr), "max=%d err=%v", maxB, err)
			require.False(t, errors.Is(err, moejs.ErrOutputLimit))
			require.Equal(t, "p:", string(out))

			// Queued microtask during toJSON()->undefined must stay isolated cleanly.
			call(rt, "resetRun")
			qv := call(rt, "makeToJSONUndefQueued")
			out, err = rt.AppendJSON([]byte("p:"), qv)
			if maxB == 3 {
				require.ErrorIs(t, err, moejs.ErrOutputLimit)
				require.Equal(t, "p:", string(out))
			} else {
				require.NoError(t, err)
				require.Equal(t, "p:null", string(out))
				ran, err := rt.AppendJSON(nil, call(rt, "didRun"))
				require.NoError(t, err)
				require.Equal(t, "true", string(ran))
			}

			// 123 fits in 3 bytes; UTF-8 "中" takes 5 bytes; escaped quote "\"" takes 4 bytes.
			out, err = rt.AppendJSON([]byte("p:"), moejs.Int(123))
			require.NoError(t, err)
			require.Equal(t, "p:123", string(out))
			// Next call after limit error must not stay poisoned.
			zh := call(rt, "makeZh")
			out, err = rt.AppendJSON([]byte("p:"), zh)
			if maxB == 3 || maxB == 4 {
				require.ErrorIs(t, err, moejs.ErrOutputLimit)
				require.Equal(t, "p:", string(out))
			} else {
				require.NoError(t, err)
				require.Equal(t, "p:\"中\"", string(out))
			}
			qt := call(rt, "makeQuote")
			out, err = rt.AppendJSON([]byte("p:"), qt)
			if maxB == 3 {
				require.ErrorIs(t, err, moejs.ErrOutputLimit)
				require.Equal(t, "p:", string(out))
			} else {
				require.NoError(t, err)
				require.Equal(t, "p:\"\\\"\"", string(out))
			}
			rt.ReleaseCallData()
		}
	})

	t.Run("UniformToGoNodeCountingAndMonotonicity", func(t *testing.T) {
		type namedMap map[string]string
		type twoField struct {
			A string
			B int
		}
		type hiddenPayload struct {
			Body string
		}
		type embeddedEnvelope struct {
			hiddenPayload
		}
		mod, err := moejs.Compile("nodes_budget.js", `
export function pair(x) { return [x, x]; }
export function makeDictKV() {
  const o = { a: "b", drop: 1 };
  delete o.drop;
  return o;
}
export function makeSharedArr() {
  const s = [1, 2];
  return [s, s];
}
export function makeCyclicMap() {
  const m = { ok: true };
  m.self = m;
  return m;
}
`)
		require.NoError(t, err)

		cases := []struct {
			name  string
			exact int
			build func(rt *moejs.Runtime) moejs.Value
		}{
			{"go_empty_arr", 1, func(rt *moejs.Runtime) moejs.Value { v, err := rt.FromGo([]any{}); require.NoError(t, err); return v }},
			{"go_empty_obj", 1, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.FromGo(map[string]any{})
				require.NoError(t, err)
				return v
			}},
			{"js_empty_arr", 1, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.ParseJSONString(`[]`)
				require.NoError(t, err)
				return v
			}},
			{"js_empty_obj", 1, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.ParseJSONString(`{}`)
				require.NoError(t, err)
				return v
			}},
			{"go_two_empty_arrays", 3, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.FromGo([]any{[]any{}, []any{}})
				require.NoError(t, err)
				return v
			}},
			{"js_two_empty_arrays", 3, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.ParseJSONString(`[[],[]]`)
				require.NoError(t, err)
				return v
			}},
			{"go_two_empty_strings", 3, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.FromGo([]any{"", ""})
				require.NoError(t, err)
				return v
			}},
			{"js_obj_kv", 2, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.ParseJSONString(`{"a":"b"}`)
				require.NoError(t, err)
				return v
			}},
			{"js_dict_kv", 2, func(rt *moejs.Runtime) moejs.Value {
				h, err := mod.Hook("makeDictKV")
				require.NoError(t, err)
				v, err := rt.Call(h)
				require.NoError(t, err)
				return v
			}},
			{"go_dyn_map_kv", 2, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.FromGo(map[string]any{"a": "b"})
				require.NoError(t, err)
				return v
			}},
			{"go_str_map_kv", 2, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.FromGo(map[string]string{"a": "b"})
				require.NoError(t, err)
				return v
			}},
			{"go_named_map_kv", 2, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.FromGo(namedMap{"a": "b"})
				require.NoError(t, err)
				return v
			}},
			{"go_struct_two_fields", 3, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.FromGo(twoField{A: "x", B: 1})
				require.NoError(t, err)
				return v
			}},
			{"go_nested_struct_two_fields", 4, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.FromGo(map[string]any{"s": twoField{A: "x", B: 1}})
				require.NoError(t, err)
				return v
			}},
			{"go_nested_named_map_kv", 3, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.FromGo(map[string]any{"m": namedMap{"a": "b"}})
				require.NoError(t, err)
				return v
			}},
			{"go_nested_ptr_struct", 4, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.FromGo(map[string]any{"p": &twoField{A: "x", B: 1}})
				require.NoError(t, err)
				return v
			}},
			{"go_nested_int_slice", 4, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.FromGo(map[string]any{"n": []int{10, 20}})
				require.NoError(t, err)
				return v
			}},
			{"go_nested_str_array", 4, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.FromGo(map[string]any{"a": [2]string{"x", "y"}})
				require.NoError(t, err)
				return v
			}},
			{"go_nested_embedded_struct", 3, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.FromGo(map[string]any{"e": embeddedEnvelope{hiddenPayload{Body: "ok"}}})
				require.NoError(t, err)
				return v
			}},
			{"js_shared_host_map", 4, func(rt *moejs.Runtime) moejs.Value {
				h, err := mod.Hook("pair")
				require.NoError(t, err)
				x, err := rt.FromGo(map[string]any{"a": "b"})
				require.NoError(t, err)
				v, err := rt.Call(h, x)
				require.NoError(t, err)
				return v
			}},
			{"go_typed_list_two", 4, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.FromGo(map[string][]string{"a": {"x", "y"}})
				require.NoError(t, err)
				return v
			}},
			{"go_typed_list_nil", 2, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.FromGo(map[string][]string{"a": nil})
				require.NoError(t, err)
				return v
			}},
			{"go_shared_arr", 5, func(rt *moejs.Runtime) moejs.Value {
				s := []any{1, 2}
				v, err := rt.FromGo([]any{s, s})
				require.NoError(t, err)
				return v
			}},
			{"js_shared_arr", 5, func(rt *moejs.Runtime) moejs.Value {
				h, err := mod.Hook("makeSharedArr")
				require.NoError(t, err)
				v, err := rt.Call(h)
				require.NoError(t, err)
				return v
			}},
			{"go_cyclic_map", 3, func(rt *moejs.Runtime) moejs.Value {
				m := map[string]any{"ok": true}
				m["self"] = m
				v, err := rt.FromGo(m)
				require.NoError(t, err)
				return v
			}},
			{"js_cyclic_map", 3, func(rt *moejs.Runtime) moejs.Value {
				h, err := mod.Hook("makeCyclicMap")
				require.NoError(t, err)
				v, err := rt.Call(h)
				require.NoError(t, err)
				return v
			}},
			{"go_cyclic_slice", 2, func(rt *moejs.Runtime) moejs.Value {
				s := make([]any, 1)
				s[0] = s
				v, err := rt.FromGo(s)
				require.NoError(t, err)
				return v
			}},
			{"go_slice_of_maps", 4, func(rt *moejs.Runtime) moejs.Value {
				v, err := rt.FromGo([]map[string]any{{"a": 1}, {}})
				require.NoError(t, err)
				return v
			}},
			{"go_shared_typed_list", 4, func(rt *moejs.Runtime) moejs.Value {
				s := []string{"x"}
				v, err := rt.FromGo(map[string][]string{"a": s, "b": s})
				require.NoError(t, err)
				return v
			}},
		}

		for _, tc := range cases {
			limits := []int{0, tc.exact, tc.exact + 1}
			if tc.exact > 1 {
				limits = append([]int{tc.exact - 1}, limits...)
			}
			for _, lim := range limits {
				rt := moejs.NewRuntime(moejs.Options{MaxToGoNodes: lim})
				require.NoError(t, rt.Load(mod))
				v := tc.build(rt)
				_, err := rt.ToGo(v)
				if lim > 0 && lim < tc.exact {
					require.ErrorIs(t, err, moejs.ErrOutputLimit, "%s maxNodes=%d exact=%d", tc.name, lim, tc.exact)
				} else {
					require.NoError(t, err, "%s maxNodes=%d exact=%d", tc.name, lim, tc.exact)
				}
				rt.ReleaseCallData()
			}
		}

		// Oversized exported field promoted from an unexported embedded struct must respect MaxOutputBytes.
		brt := moejs.NewRuntime(moejs.Options{MaxOutputBytes: 64})
		require.NoError(t, brt.Load(mod))
		envVal, err := brt.FromGo(map[string]any{"e": embeddedEnvelope{hiddenPayload{Body: strings.Repeat("b", 4096)}}})
		require.NoError(t, err)
		_, err = brt.ToGo(envVal)
		require.ErrorIs(t, err, moejs.ErrOutputLimit)
		brt.ReleaseCallData()
	})
}
