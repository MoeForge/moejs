package tests

import (
	"strings"
	"testing"

	"github.com/MoeForge/moejs"
	"github.com/stretchr/testify/require"
)

// Overwrite the input before even a lazy read or a property lookup. Exercise
// both a new key and subsequent parses that find the same shape.
func TestParseJSONReuseBytes(t *testing.T) {
	mod, err := moejs.Compile("read.js", `
export function read(x) {
    const a = x["byte-parse-key"]["日本語"];
    return a.map(s => s.length + ":" + s.charCodeAt(0)).join("|") +
        "|" + x["escaped-key"].join("|") + "|" + x["bad�"];
}`)
	require.NoError(t, err)
	large := strings.Repeat("ABC+/123", 8193)
	src := `{"byte-parse-key":{"日本語":["","a","abc","abc","a medium plain string","` +
		large + `","日本語","é😀","a\n\t\"","\uD83D\uDE00","\ud800","\udc00","` +
		"\xed\xa0\x80\xff\xe2\x82" + `","\n` + "\xc3" + `","\u00e9"]},"escaped\u002dkey":["\u4e2d","\u5e2d","` +
		large + `"],"bad` + "\xff" + `":"original"}`
	for _, limit := range []int64{0, 16 << 20} {
		rt := moejs.NewRuntime(moejs.Options{MemoryLimit: limit})
		require.NoError(t, rt.Load(mod))
		h := mustHook(t, mod, "read")
		for _, fill := range []byte{0xff, 'X'} {
			input := []byte(src)
			got, err := rt.ParseJSON(input)
			for i := range input {
				input[i] = fill
			}
			require.NoError(t, err)
			want, err := rt.ParseJSONString(src)
			require.NoError(t, err)
			require.Equal(t, mustAppendJSON(t, rt, want), mustAppendJSON(t, rt, got))
			read := func(v moejs.Value) string {
				s, err := rt.Call(h, v)
				require.NoError(t, err)
				return s.String()
			}
			require.Equal(t, read(want), read(got))
			g, err := rt.ToGo(got)
			require.NoError(t, err)
			w, err := rt.ToGo(want)
			require.NoError(t, err)
			require.Equal(t, w, g)
			var decoded, expected any
			require.NoError(t, rt.Unmarshal(got, &decoded))
			require.NoError(t, rt.Unmarshal(want, &expected))
			require.Equal(t, expected, decoded)
			rt.ReleaseCallData()
		}
	}
}

func TestParseJSONBytesMemoryLimit(t *testing.T) {
	const limit = 1 << 20
	rt := moejs.NewRuntime(moejs.Options{MemoryLimit: limit})
	pad := strings.Repeat(" ", 2*limit)
	for _, text := range []string{`true`, `"ok"`, "\"bad\xff\"", `{"a":42}`} {
		rt.ResetAllocation()
		input := []byte(pad + text)
		var v moejs.Value
		var err error
		allocated := allocatedBy(func() { v, err = rt.ParseJSON(input) })
		require.NoError(t, err)
		require.False(t, v.IsUndefined())
		require.Less(t, allocated, uint64(limit))
		require.Less(t, rt.Stats().RequestAllocatedBytes, int64(4096))
	}
	for _, text := range []string{
		`{"` + strings.Repeat("k", 4*limit) + `":false}`,
		`"` + strings.Repeat("x", 4*limit) + `"`,
		`"` + strings.Repeat(`\n`, 2*limit) + `"`,
		`"` + strings.Repeat("猫", limit) + `"`,
		`"` + strings.Repeat("\xff", limit) + `"`,
	} {
		rt.ResetAllocation()
		input := []byte(text)
		var err error
		allocated := allocatedBy(func() { _, err = rt.ParseJSON(input) })
		require.ErrorIs(t, err, moejs.ErrMemoryLimit)
		require.Less(t, allocated, uint64(limit), "stop before copying an oversized token")
		rt.ClearInterrupt()
	}
}
