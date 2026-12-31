package tests

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/MoeForge/moejs"
	"github.com/stretchr/testify/require"
)

// TestHostRoundTripFidelity verifies that read-only host passes
// preserve untouched nil slices, exact int64 IDs (> 2^53), and json.RawMessage
// payloads, while real writes, deletes, nested updates, empty-array writes,
// and host RawMessage buffer reuse behave faithfully.
func TestHostRoundTripFidelity(t *testing.T) {
	const src = `
export function pass(x) { return x; }
export function read(x) {
	if (x.model !== "chat") throw new Error("unexpected model");
	return x;
}
export function replaceModel(x) { x.model = "chat-v2"; return x; }
export function deleteTags(x) { delete x.tags; return x; }
export function setTagsNull(x) { x.tags = null; return x; }
export function setTagsEmpty(x) { x.tags = []; return x; }
export function pushPopTags(x) { x.tags.push("a"); x.tags.pop(); return x; }
export function writeNestedRaw(x) { x.extra.ok = false; return x; }
export function readExtraOk(x) { return x.extra.ok; }
`
	mod, err := moejs.Compile("host_roundtrip.js", src)
	require.NoError(t, err)
	rt := moejs.NewRuntime(moejs.Options{})
	require.NoError(t, rt.Load(mod))

	t.Run("ReadOnlyMatrix8PlusReExport", func(t *testing.T) {
		for _, id := range []int64{42, 9007199254740993} {
			for _, raw := range []bool{false, true} {
				for _, hookName := range []string{"pass", "read"} {
					name := fmt.Sprintf("id=%d/raw=%v/hook=%s", id, raw, hookName)
					t.Run(name, func(t *testing.T) {
						input := map[string]any{"model": "chat", "id": id, "tags": []string(nil)}
						if raw {
							input["extra"] = json.RawMessage(`{"ok":true}`)
						}
						wantJSON, err := json.Marshal(input)
						require.NoError(t, err)

						hook, err := mod.Hook(hookName)
						require.NoError(t, err)
						arg, err := rt.FromGo(input)
						require.NoError(t, err)
						res, err := rt.Call(hook, arg)
						require.NoError(t, err)

						g1, err := rt.ToGo(res)
						require.NoError(t, err)
						g2, err := rt.ToGo(res)
						require.NoError(t, err)

						require.Equal(t, reflect.ValueOf(input).Pointer(), reflect.ValueOf(g1).Pointer())
						require.Equal(t, reflect.ValueOf(input).Pointer(), reflect.ValueOf(g2).Pointer())

						got1, err := json.Marshal(g1)
						require.NoError(t, err)
						got2, err := json.Marshal(g2)
						require.NoError(t, err)
						require.Equal(t, string(wantJSON), string(got1))
						require.Equal(t, string(wantJSON), string(got2))
						rt.ReleaseCallData()
					})
				}
			}
		}
	})

	t.Run("MutationsDistinguishAbsentNullEmptyAndNested", func(t *testing.T) {
		makeInput := func() map[string]any {
			return map[string]any{
				"model": "chat",
				"id":    int64(9007199254740993),
				"tags":  []string(nil),
				"extra": json.RawMessage(`{"ok":true}`),
			}
		}

		callAndExport := func(hookName string, input map[string]any) map[string]any {
			hook, err := mod.Hook(hookName)
			require.NoError(t, err)
			arg, err := rt.FromGo(input)
			require.NoError(t, err)
			res, err := rt.Call(hook, arg)
			require.NoError(t, err)
			g, err := rt.ToGo(res)
			require.NoError(t, err)
			rt.ReleaseCallData()
			m, ok := g.(map[string]any)
			require.True(t, ok)
			return m
		}

		in := makeInput()
		out := callAndExport("replaceModel", in)
		require.Equal(t, "chat-v2", out["model"])
		require.Equal(t, "chat", in["model"], "original Go map must not be mutated")

		in = makeInput()
		out = callAndExport("deleteTags", in)
		_, exists := out["tags"]
		require.False(t, exists, "deleted key must be absent")
		_, origExists := in["tags"]
		require.True(t, origExists)

		in = makeInput()
		out = callAndExport("setTagsNull", in)
		v, exists := out["tags"]
		require.True(t, exists)
		require.Nil(t, v)

		in = makeInput()
		out = callAndExport("setTagsEmpty", in)
		v, exists = out["tags"]
		require.True(t, exists)
		arr, ok := v.([]any)
		require.True(t, ok, "explicit [] must export as non-nil empty slice, got %T", v)
		require.Empty(t, arr)

		in = makeInput()
		out = callAndExport("pushPopTags", in)
		arr, ok = out["tags"].([]any)
		require.True(t, ok, "push+pop on nil slice must not collapse back to nil slice")
		require.Empty(t, arr)

		in = makeInput()
		out = callAndExport("writeNestedRaw", in)
		extra, ok := out["extra"].(map[string]any)
		require.True(t, ok)
		require.Equal(t, false, extra["ok"])
		require.Equal(t, `{"ok":true}`, string(in["extra"].(json.RawMessage)))
	})

	t.Run("RawBufferReusePreservesCopiedText", func(t *testing.T) {
		raw := json.RawMessage([]byte(`{"ok":true}`))
		input := map[string]any{
			"model": "chat",
			"id":    int64(9007199254740993),
			"tags":  []string(nil),
			"extra": raw,
		}
		readHook, err := mod.Hook("read")
		require.NoError(t, err)
		extraHook, err := mod.Hook("readExtraOk")
		require.NoError(t, err)
		arg, err := rt.FromGo(input)
		require.NoError(t, err)
		res, err := rt.Call(readHook, arg)
		require.NoError(t, err)

		// Host overwrites raw bytes after container materialization.
		copy(raw, []byte(`{"ok":false}`))

		g, err := rt.ToGo(res)
		require.NoError(t, err)
		m, ok := g.(map[string]any)
		require.True(t, ok)
		require.NotEqual(t, reflect.ValueOf(input).Pointer(), reflect.ValueOf(m).Pointer(),
			"must not return host map once host mutated RawMessage bytes")
		b, err := json.Marshal(m["extra"])
		require.NoError(t, err)
		require.Equal(t, `{"ok":true}`, string(b))

		extraVal, err := rt.Call(extraHook, res)
		require.NoError(t, err)
		extraOK, err := rt.ToGo(extraVal)
		require.NoError(t, err)
		require.Equal(t, true, extraOK)
		rt.ReleaseCallData()
	})

	t.Run("PrimitiveRawMessagesPreserveHostIdentity", func(t *testing.T) {
		readHook, err := mod.Hook("read")
		require.NoError(t, err)
		for _, rawText := range []string{`"s"`, `1`, `-0`, `1.5`, `null`, `true`, `false`} {
			t.Run(rawText, func(t *testing.T) {
				input := map[string]any{
					"model": "chat",
					"id":    int64(9007199254740993),
					"tags":  []string(nil),
					"extra": json.RawMessage(rawText),
				}
				arg, err := rt.FromGo(input)
				require.NoError(t, err)
				res, err := rt.Call(readHook, arg)
				require.NoError(t, err)
				g, err := rt.ToGo(res)
				require.NoError(t, err)
				require.Equal(t, reflect.ValueOf(input).Pointer(), reflect.ValueOf(g).Pointer(),
					"primitive RawMessage %s must preserve host map identity on sibling read", rawText)
				rt.ReleaseCallData()
			})
		}
	})

	t.Run("UnpairedSurrogateRawMessageMatchesExactly", func(t *testing.T) {
		surrMod, err := moejs.Compile("surr.js", `
export function readModel(x) { if (x.model !== "chat") throw new Error("bad"); return x; }
export function writeReplacementChar(x) { x.extra = "\uFFFD"; return x; }
`)
		require.NoError(t, err)
		surrRT := moejs.NewRuntime(moejs.Options{})
		require.NoError(t, surrRT.Load(surrMod))
		readH, _ := surrMod.Hook("readModel")
		writeH, _ := surrMod.Hook("writeReplacementChar")

		// Unchanged "\ud800" must preserve original host map identity.
		in1 := map[string]any{"model": "chat", "id": int64(9007199254740993), "tags": []string(nil), "extra": json.RawMessage(`"\ud800"`)}
		a1, err := surrRT.FromGo(in1)
		require.NoError(t, err)
		r1, err := surrRT.Call(readH, a1)
		require.NoError(t, err)
		g1, err := surrRT.ToGo(r1)
		require.NoError(t, err)
		require.Equal(t, reflect.ValueOf(in1).Pointer(), reflect.ValueOf(g1).Pointer())
		surrRT.ReleaseCallData()

		// Writing "\uFFFD" must NOT falsely match "\ud800" and lose the write.
		in2 := map[string]any{"model": "chat", "id": int64(42), "tags": []string(nil), "extra": json.RawMessage(`"\ud800"`)}
		a2, err := surrRT.FromGo(in2)
		require.NoError(t, err)
		r2, err := surrRT.Call(writeH, a2)
		require.NoError(t, err)
		g2, err := surrRT.ToGo(r2)
		require.NoError(t, err)
		require.NotEqual(t, reflect.ValueOf(in2).Pointer(), reflect.ValueOf(g2).Pointer())
		require.Equal(t, "\uFFFD", g2.(map[string]any)["extra"])
		surrRT.ReleaseCallData()
	})

	t.Run("ExpandedReadsWritesAndAliases", func(t *testing.T) {
		r2Mod, err := moejs.Compile("expanded_rw.js", `
export function readExtraOk(x) { if (!x.extra.ok) throw new Error("bad"); return x; }
export function readExtraArr0(x) { if (x.extra[0] !== 1) throw new Error("bad"); return x; }
export function readExtraAlias(x) { const y = x.extra; if (!y.ok) throw new Error("bad"); return x; }
export function readExtraNested(x) { if (x.extra.nested.a !== 1) throw new Error("bad"); return x; }
export function writeSameNumID(x) { if (x.model !== "chat") throw new Error("bad"); x.id = 9007199254740992; return x; }
export function writeSelfID(x) { x.id = x.id; return x; }
export function replaceNumericRaw(x) { x.extra = 9007199254740992; return x; }
export function readModel(x) { if (x.model !== "chat") throw new Error("bad"); return x; }
export function setTypedEmpty(x) { x.headers.tags = []; return x; }
export function pushPopTyped(x) { x.headers.tags.push("a"); x.headers.tags.pop(); return x; }
export function aliasWriteRaw(x) { const y = x.extra; y.ok = false; return x; }
export function aliasWriteRawNested(x) { const z = x.extra.nested; z.a = 2; return x; }
export function deleteMissing(x) { delete x.missing; return x; }
export function frozenStrict(x) { Object.freeze(x); try { x.id = 9007199254740992; } catch (e) {} return x; }
export function makePlain() { return { extra: 0, id: 0, model: "chat", tags: [] }; }
`)
		require.NoError(t, err)
		r2RT := moejs.NewRuntime(moejs.Options{})
		require.NoError(t, r2RT.Load(r2Mod))

		callDouble := func(hookName string, in map[string]any, reuse []byte) (map[string]any, string, string, bool) {
			h, err := r2Mod.Hook(hookName)
			require.NoError(t, err)
			arg, err := r2RT.FromGo(in)
			require.NoError(t, err)
			res, err := r2RT.Call(h, arg)
			require.NoError(t, err)
			if reuse != nil {
				copy(in["extra"].(json.RawMessage), reuse)
			}
			g1, err := r2RT.ToGo(res)
			require.NoError(t, err)
			j1, err := json.Marshal(g1)
			require.NoError(t, err)
			g2, err := r2RT.ToGo(res)
			require.NoError(t, err)
			j2, err := json.Marshal(g2)
			require.NoError(t, err)
			require.Equal(t, string(j1), string(j2), "consecutive ToGo must agree on %s", hookName)
			m1 := g1.(map[string]any)
			same := reflect.ValueOf(m1).Pointer() == reflect.ValueOf(in).Pointer()
			r2RT.ReleaseCallData()
			return m1, string(j1), string(j2), same
		}

		// Expanded but unwritten preserves exact int64, nil tags, and map identity.
		for _, tc := range []struct {
			name string
			hook string
			raw  string
		}{
			{"obj", "readExtraOk", `{"ok":true}`},
			{"arr", "readExtraArr0", `[1,2]`},
			{"alias", "readExtraAlias", `{"ok":true}`},
			{"nested", "readExtraNested", `{"nested":{"a":1}}`},
			{"deleteMissing", "deleteMissing", `{"ok":true}`},
			{"frozenStrict", "frozenStrict", `{"ok":true}`},
		} {
			t.Run("ExpandedUnwritten_"+tc.name, func(t *testing.T) {
				in := map[string]any{"model": "chat", "id": int64(9007199254740993), "tags": []string(nil), "extra": json.RawMessage(tc.raw)}
				m, _, _, same := callDouble(tc.hook, in, nil)
				require.True(t, same, tc.name)
				require.Equal(t, int64(9007199254740993), m["id"])
				require.Nil(t, m["tags"].([]string))
			})
		}

		// I02: explicit write of same JS Number (cold + hot after plain same-shape warmup).
		plainH, _ := r2Mod.Hook("makePlain")
		writeH, _ := r2Mod.Hook("writeSameNumID")
		for w := 0; w < 1500; w++ {
			if w%2 == 0 {
				p, err := r2RT.Call(plainH)
				require.NoError(t, err)
				_, err = r2RT.Call(writeH, p)
				require.NoError(t, err)
			} else {
				wi := map[string]any{"model": "chat", "id": int64(42), "tags": []string(nil), "extra": json.RawMessage(`{"ok":true}`)}
				wa, err := r2RT.FromGo(wi)
				require.NoError(t, err)
				_, err = r2RT.Call(writeH, wa)
				require.NoError(t, err)
			}
			r2RT.ReleaseCallData()
		}
		for _, hook := range []string{"writeSameNumID", "writeSelfID"} {
			in := map[string]any{"model": "chat", "id": int64(9007199254740993), "tags": []string(nil), "extra": json.RawMessage(`{"ok":true}`)}
			m, j1, _, same := callDouble(hook, in, nil)
			require.False(t, same)
			require.Contains(t, j1, `"id":9007199254740992`)
			require.Equal(t, int64(9007199254740993), in["id"])
			require.NotNil(t, m["tags"])
		}

		// I03: explicit numeric RawMessage replacement.
		in3 := map[string]any{"model": "chat", "id": int64(9007199254740993), "tags": []string(nil), "extra": json.RawMessage("9007199254740993")}
		_, j3, _, same3 := callDouble("replaceNumericRaw", in3, nil)
		require.False(t, same3)
		require.Contains(t, j3, `"extra":9007199254740992`)
		require.Equal(t, "9007199254740993", string(in3["extra"].(json.RawMessage)))

		// I04: equal-length valid buffer reuse (numeric and expanded object).
		in4a := map[string]any{"model": "chat", "id": int64(9007199254740993), "tags": []string(nil), "extra": json.RawMessage([]byte("9007199254740992"))}
		_, j4a, _, same4a := callDouble("readModel", in4a, []byte("9007199254740993"))
		require.False(t, same4a)
		require.Contains(t, j4a, `"extra":9007199254740992`)

		in4b := map[string]any{"model": "chat", "id": int64(9007199254740993), "tags": []string(nil), "extra": json.RawMessage([]byte(`{"ok":true}`))}
		_, j4b, _, same4b := callDouble("readExtraOk", in4b, []byte(`{"ok":null}`))
		require.False(t, same4b)
		require.Contains(t, j4b, `"extra":{"ok":true}`)

		// I05: typed map[string][]string nil vs explicit [] and push+pop.
		for _, hook := range []string{"setTypedEmpty", "pushPopTyped"} {
			in5 := map[string]any{
				"model":   "chat",
				"id":      int64(9007199254740993),
				"tags":    []string(nil),
				"extra":   json.RawMessage(`{"ok":true}`),
				"headers": map[string][]string{"tags": nil},
			}
			_, j5, _, same5 := callDouble(hook, in5, nil)
			require.False(t, same5)
			require.Contains(t, j5, `"headers":{"tags":[]}`)
			require.Nil(t, in5["headers"].(map[string][]string)["tags"])
		}

		// Alias writes on materialized RawMessage (direct and nested child).
		inA1 := map[string]any{"model": "chat", "id": int64(9007199254740993), "tags": []string(nil), "extra": json.RawMessage(`{"ok":true}`)}
		_, jA1, _, sameA1 := callDouble("aliasWriteRaw", inA1, nil)
		require.False(t, sameA1)
		require.Contains(t, jA1, `"extra":{"ok":false}`)
		require.Equal(t, `{"ok":true}`, string(inA1["extra"].(json.RawMessage)))

		inA2 := map[string]any{"model": "chat", "id": int64(9007199254740993), "tags": []string(nil), "extra": json.RawMessage(`{"nested":{"a":1}}`)}
		_, jA2, _, sameA2 := callDouble("aliasWriteRawNested", inA2, nil)
		require.False(t, sameA2)
		require.Contains(t, jA2, `"extra":{"nested":{"a":2}}`)
		require.Equal(t, `{"nested":{"a":1}}`, string(inA2["extra"].(json.RawMessage)))

		// I05 untouched typed nil read-only control.
		readHdrMod, err := moejs.Compile("read_hdr.js", `
export function readHeadersTags(x) { if (!Array.isArray(x.headers.tags)) throw new Error("bad"); return x; }
export function mutateEmptyObj(x) { x.extra.k = 1; return x; }
export function mutateDeleteEmptyObj(x) { x.extra.k = 1; delete x.extra.k; return x; }
export function pushEmptyArr(x) { x.extra.push(1); return x; }
export function pushPopEmptyArr(x) { x.extra.push(1); x.extra.pop(); return x; }
export function pushExpandedRawArr(x) { x.extra.push(3); return x; }
export function fillExpandedRawArr(x) { x.extra.fill(9); return x; }
export function fillSameValueList(x) { x.list.fill(x.list[0]); return x; }
export function polySetID(x) { if (x.model !== "chat") return x; x.id = 9007199254740992; return x; }
export function makePlainA() { return { extra: 0, id: 0, model: "chat", tags: [] }; }
export function makePlainB() { return { a: 1, id: 0, model: "chat" }; }
`)
		require.NoError(t, err)
		readHdrRT := moejs.NewRuntime(moejs.Options{})
		require.NoError(t, readHdrRT.Load(readHdrMod))
		callR := func(name string, in map[string]any) (map[string]any, string, bool) {
			h, err := readHdrMod.Hook(name)
			require.NoError(t, err)
			arg, err := readHdrRT.FromGo(in)
			require.NoError(t, err)
			res, err := readHdrRT.Call(h, arg)
			require.NoError(t, err)
			g, err := readHdrRT.ToGo(res)
			require.NoError(t, err)
			b, err := json.Marshal(g)
			require.NoError(t, err)
			m := g.(map[string]any)
			same := reflect.ValueOf(m).Pointer() == reflect.ValueOf(in).Pointer()
			readHdrRT.ReleaseCallData()
			return m, string(b), same
		}

		// Untouched typed nil read-only control.
		inHdrRO := map[string]any{
			"model":   "chat",
			"id":      int64(9007199254740993),
			"tags":    []string(nil),
			"extra":   json.RawMessage(`{"ok":true}`),
			"headers": map[string][]string{"tags": nil},
		}
		mHdrRO, jHdrRO, sameHdrRO := callR("readHeadersTags", inHdrRO)
		require.True(t, sameHdrRO)
		require.Equal(t, int64(9007199254740993), mHdrRO["id"])
		require.Contains(t, jHdrRO, `"headers":{"tags":null}`)

		// Mutating empty nested RawMessage containers ({} and []) must detach & export writes.
		_, jEO1, sameEO1 := callR("mutateEmptyObj", map[string]any{"model": "chat", "id": int64(9007199254740993), "tags": []string(nil), "extra": json.RawMessage(`{}`)})
		require.False(t, sameEO1)
		require.Contains(t, jEO1, `"extra":{"k":1}`)
		_, jEO2, sameEO2 := callR("mutateDeleteEmptyObj", map[string]any{"model": "chat", "id": int64(9007199254740993), "tags": []string(nil), "extra": json.RawMessage(`{}`)})
		require.False(t, sameEO2)
		require.Contains(t, jEO2, `"id":9007199254740992`)
		_, jEA1, sameEA1 := callR("pushEmptyArr", map[string]any{"model": "chat", "id": int64(9007199254740993), "tags": []string(nil), "extra": json.RawMessage(`[]`)})
		require.False(t, sameEA1)
		require.Contains(t, jEA1, `"extra":[1]`)
		_, jEA2, sameEA2 := callR("pushPopEmptyArr", map[string]any{"model": "chat", "id": int64(9007199254740993), "tags": []string(nil), "extra": json.RawMessage(`[]`)})
		require.False(t, sameEA2)
		require.Contains(t, jEA2, `"id":9007199254740992`)

		// Push and fill on expanded non-empty RawMessage array must mark rawState dirty.
		inPA := map[string]any{"model": "chat", "id": int64(9007199254740993), "tags": []string(nil), "extra": json.RawMessage(`[1,2]`)}
		_, jPA, samePA := callR("pushExpandedRawArr", inPA)
		require.False(t, samePA)
		require.Contains(t, jPA, `"extra":[1,2,3]`)
		require.Equal(t, `[1,2]`, string(inPA["extra"].(json.RawMessage)))

		inFA := map[string]any{"model": "chat", "id": int64(9007199254740993), "tags": []string(nil), "extra": json.RawMessage(`[1,2]`)}
		_, jFA, sameFA := callR("fillExpandedRawArr", inFA)
		require.False(t, sameFA)
		require.Contains(t, jFA, `"extra":[9,9]`)
		require.Equal(t, `[1,2]`, string(inFA["extra"].(json.RawMessage)))

		// Same-value fill on a host []string slice must detach Go identity.
		origList := []string{"a", "b"}
		inFL := map[string]any{"model": "chat", "id": int64(9007199254740993), "tags": []string(nil), "list": origList}
		mFL, _, sameFL := callR("fillSameValueList", inFL)
		require.False(t, sameFL)
		_, isOrigSlice := mFL["list"].([]string)
		require.False(t, isOrigSlice, "same-value fill must detach host []string slice")

		// Polymorphic SetProp IC write: promote site to polyIC with two plain shapes,
		// then write same JS Number onto a materialized host map sharing shape A.
		polyH, _ := readHdrMod.Hook("polySetID")
		plainAH, _ := readHdrMod.Hook("makePlainA")
		plainBH, _ := readHdrMod.Hook("makePlainB")
		for i := 0; i < 16; i++ {
			pa, err := readHdrRT.Call(plainAH)
			require.NoError(t, err)
			_, err = readHdrRT.Call(polyH, pa)
			require.NoError(t, err)
			pb, err := readHdrRT.Call(plainBH)
			require.NoError(t, err)
			_, err = readHdrRT.Call(polyH, pb)
			require.NoError(t, err)
			readHdrRT.ReleaseCallData()
		}
		inPoly := map[string]any{"model": "chat", "id": int64(9007199254740993), "tags": []string(nil), "extra": json.RawMessage(`{"ok":true}`)}
		_, jPoly, samePoly := callR("polySetID", inPoly)
		require.False(t, samePoly)
		require.Contains(t, jPoly, `"id":9007199254740992`)
		require.Equal(t, int64(9007199254740993), inPoly["id"])
	})
}
