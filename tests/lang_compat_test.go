package tests

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/MoeForge/moejs"
	"github.com/stretchr/testify/require"
)

func TestJSONNumberNegativeZeroParity(t *testing.T) {
	rt := moejs.NewRuntime(moejs.Options{})
	mod, err := moejs.Compile("sign.js", `export function isNegZero(x) { return Object.is(x, -0); }`)
	require.NoError(t, err)
	require.NoError(t, rt.Load(mod))
	hook, err := mod.Hook("isNegZero")
	require.NoError(t, err)

	evalSign := func(v moejs.Value) bool {
		res, err := rt.Call(hook, v)
		require.NoError(t, err)
		g, err := rt.ToGo(res)
		require.NoError(t, err)
		b, ok := g.(bool)
		require.True(t, ok)
		return b
	}

	for _, s := range []string{"-0", "-0.0", "-0e0", "0", "1"} {
		want := strings.HasPrefix(s, "-")
		var x any
		d := json.NewDecoder(strings.NewReader(s))
		d.UseNumber()
		require.NoError(t, d.Decode(&x))

		fromGoVal, err := rt.FromGo(x)
		require.NoError(t, err)
		parsedVal, err := rt.ParseJSONString(s)
		require.NoError(t, err)
		require.Equal(t, want, evalSign(fromGoVal), "FromGo(%s)", s)
		require.Equal(t, want, evalSign(parsedVal), "ParseJSONString(%s)", s)
		rt.ReleaseCallData()
	}
}
