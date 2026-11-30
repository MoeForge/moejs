package engine

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHostArrayBufferAccounting(t *testing.T) {
	const size = 1 << 20
	for _, external := range []bool{false, true} {
		t.Run(map[bool]string{false: "charged", true: "external"}[external], func(t *testing.T) {
			r := NewRealmWith(RealmOptions{SharedIntrinsics: true})
			key := new(ArrayBufferDetachKey)
			otherKey := new(ArrayBufferDetachKey)
			buffer, err := r.NewArrayBufferWithOptions(make([]byte, size), ArrayBufferOptions{DetachKey: key, ExternallyAccounted: external})
			require.NoError(t, err)
			require.NoError(t, r.Global.SetProp(r, r.KeyFromGoString("host"), ObjectValue(buffer)))
			base := r.MeasureLive(nil)
			if external {
				require.Less(t, base, int64(size/2), "only the wrapper is charged")
			} else {
				require.GreaterOrEqual(t, base, int64(size))
			}
			for _, expression := range []string{"host.slice(0)", "structuredClone(host)", "new Uint8Array(new Uint8Array(host)).buffer"} {
				_, err := runScriptValue(t, r, "globalThis.copy = "+expression)
				require.NoError(t, err)
				require.GreaterOrEqual(t, r.MeasureLive(nil)-base, int64(size), expression)
				_, err = runScriptValue(t, r, "globalThis.copy = undefined")
				require.NoError(t, err)
			}
			for _, expression := range []string{
				"host.transfer()",
				"host.transferToFixedLength()",
				"structuredClone(host, { transfer: [host] })",
			} {
				_, err := runScriptValue(t, r, expression)
				require.Error(t, err, expression)
			}
			require.Error(t, r.DetachArrayBuffer(ObjectValue(buffer)))
			require.Error(t, r.DetachArrayBufferWithKey(ObjectValue(buffer), otherKey))
			require.NoError(t, r.DetachArrayBufferWithKey(ObjectValue(buffer), key))
			require.Less(t, r.MeasureLive(nil), int64(size/2))
		})
	}
}
