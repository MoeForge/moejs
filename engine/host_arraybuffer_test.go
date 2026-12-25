package engine

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
)

func TestArrayBufferLayout(t *testing.T) {
	require.Equal(t, uintptr(40), unsafe.Sizeof(arrayBuffer{}), "arrayBuffer must stay 40 bytes")
	require.Equal(t, uintptr(88), unsafe.Sizeof(bufferObject{}), "bufferObject must fit in the 96-byte size class")
	require.Equal(t, uintptr(0), unsafe.Offsetof(arrayBuffer{}.data))
	require.Equal(t, uintptr(24), unsafe.Offsetof(arrayBuffer{}.detachKey))
	require.Equal(t, uintptr(32), unsafe.Offsetof(arrayBuffer{}.detached))
	require.Equal(t, uintptr(33), unsafe.Offsetof(arrayBuffer{}.externallyAccounted))
	require.Equal(t, uintptr(36), unsafe.Offsetof(arrayBuffer{}.max))
}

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
			require.ErrorContains(t, r.DetachArrayBuffer(ObjectValue(buffer)), "host detach key")
			require.ErrorContains(t, r.DetachArrayBufferWithKey(ObjectValue(buffer), otherKey), "detach key mismatch")
			require.NoError(t, r.DetachArrayBufferWithKey(ObjectValue(buffer), key))
			require.Less(t, r.MeasureLive(nil), int64(size/2))

			plain, err := r.NewArrayBuffer(make([]byte, 16))
			require.NoError(t, err)
			require.ErrorContains(t, r.DetachArrayBufferWithKey(ObjectValue(plain), key), "detach key mismatch")
			require.NoError(t, r.DetachArrayBuffer(ObjectValue(plain)))
		})
	}
}

func TestHostArrayBufferExternalTransferCopiesAndCharges(t *testing.T) {
	const size = 1 << 20
	exprs := []string{
		"host.transfer()",
		"host.transferToFixedLength()",
		"structuredClone(host, { transfer: [host] })",
	}
	for _, expr := range exprs {
		t.Run("copy/"+expr, func(t *testing.T) {
			r := NewRealmWith(RealmOptions{SharedIntrinsics: true})
			backing := make([]byte, size)
			backing[0] = 0x5a
			backing[size-1] = 0xa5
			buf, err := r.NewArrayBufferWithOptions(backing, ArrayBufferOptions{ExternallyAccounted: true})
			require.NoError(t, err)
			require.NoError(t, r.Global.SetProp(r, r.KeyFromGoString("host"), ObjectValue(buf)))
			base := r.MeasureLive(nil)
			require.Less(t, base, int64(size/2))

			v, err := runScriptValue(t, r, "globalThis.moved = "+expr+"; globalThis.moved")
			require.NoError(t, err)
			require.True(t, buf.IsDetachedBuffer())
			got, ok := v.AsObject().BufferData()
			require.True(t, ok)
			require.Len(t, got, size)
			require.Equal(t, byte(0x5a), got[0])
			require.Equal(t, byte(0xa5), got[size-1])
			require.NotSame(t, &backing[0], &got[0], "transfer must copy externally-accounted buffer instead of stealing host slice")
			require.GreaterOrEqual(t, r.MeasureLive(nil)-base, int64(size), "transferred copy must be charged to MeasureLive")
		})
		t.Run("memlimit/"+expr, func(t *testing.T) {
			r := NewRealmWith(RealmOptions{SharedIntrinsics: true, MemoryLimit: 256 << 10})
			backing := make([]byte, size)
			buf, err := r.NewArrayBufferWithOptions(backing, ArrayBufferOptions{ExternallyAccounted: true})
			require.NoError(t, err)
			require.NoError(t, r.Global.SetProp(r, r.KeyFromGoString("host"), ObjectValue(buf)))

			_, err = runScriptValue(t, r, expr)
			require.ErrorIs(t, err, ErrMemoryLimit)
			require.False(t, buf.IsDetachedBuffer(), "source buffer must remain attached when allocation fails")
		})
	}
}

func TestHostArrayBufferTransferViewExternalCopiesAndCharges(t *testing.T) {
	const size = 1 << 20
	t.Run("copy", func(t *testing.T) {
		r := NewRealmWith(RealmOptions{SharedIntrinsics: true})
		backing := make([]byte, size)
		backing[16] = 0x5a
		backing[79] = 0xa5
		buf, err := r.NewArrayBufferWithOptions(backing, ArrayBufferOptions{ExternallyAccounted: true})
		require.NoError(t, err)
		require.NoError(t, r.Global.SetProp(r, r.KeyFromGoString("host"), ObjectValue(buf)))
		base := r.MeasureLive(nil)
		require.Less(t, base, int64(size/2))

		view, err := runScriptValue(t, r, "new Uint8Array(host, 16, 64)")
		require.NoError(t, err)
		nb, offset, length, err := r.TransferView(view)
		require.NoError(t, err)
		require.True(t, buf.IsDetachedBuffer())
		require.Equal(t, 16, offset)
		require.Equal(t, 64, length)
		got, ok := nb.BufferData()
		require.True(t, ok)
		require.Len(t, got, size)
		require.Equal(t, byte(0x5a), got[16])
		require.Equal(t, byte(0xa5), got[79])
		require.NotSame(t, &backing[0], &got[0], "TransferView must copy externally-accounted buffer")
		require.NoError(t, r.Global.SetProp(r, r.KeyFromGoString("moved"), ObjectValue(nb)))
		require.GreaterOrEqual(t, r.MeasureLive(nil)-base, int64(size), "TransferView copy must be charged to MeasureLive")
	})

	t.Run("memlimit", func(t *testing.T) {
		r := NewRealmWith(RealmOptions{SharedIntrinsics: true, MemoryLimit: 256 << 10})
		backing := make([]byte, size)
		buf, err := r.NewArrayBufferWithOptions(backing, ArrayBufferOptions{ExternallyAccounted: true})
		require.NoError(t, err)
		require.NoError(t, r.Global.SetProp(r, r.KeyFromGoString("host"), ObjectValue(buf)))

		view, err := runScriptValue(t, r, "new Uint8Array(host, 16, 64)")
		require.NoError(t, err)
		nb, _, _, err := r.TransferView(view)
		require.ErrorIs(t, err, ErrMemoryLimit)
		require.Nil(t, nb)
		require.False(t, buf.IsDetachedBuffer(), "source buffer must remain attached when allocation fails")
	})
}

func TestHostArrayBufferTransferViewDetachKey(t *testing.T) {
	r := NewRealmWith(RealmOptions{SharedIntrinsics: true})
	key := new(ArrayBufferDetachKey)
	buf, err := r.NewArrayBufferWithOptions([]byte{1, 2, 3}, ArrayBufferOptions{DetachKey: key})
	require.NoError(t, err)
	require.NoError(t, r.Global.SetProp(r, r.KeyFromGoString("host"), ObjectValue(buf)))
	for _, expr := range []string{"new Uint8Array(host)", "new DataView(host, 1)"} {
		view, err := runScriptValue(t, r, expr)
		require.NoError(t, err)
		moved, _, _, err := r.TransferView(view)
		assertErrorKind(t, err, KindTypeError, "host detach key")
		require.Nil(t, moved)
		require.False(t, buf.IsDetachedBuffer())
		data, ok := buf.BufferData()
		require.True(t, ok)
		require.Equal(t, []byte{1, 2, 3}, data)
	}
	require.NoError(t, r.DetachArrayBufferWithKey(ObjectValue(buf), key))
}

func TestTransferViewToUint8ArrayAccounting(t *testing.T) {
	r := NewRealmWith(RealmOptions{SharedIntrinsics: true, MemoryLimit: 1 << 20})
	data := []byte{9, 1, 2, 3, 4, 9}
	buf, err := r.NewArrayBuffer(data)
	require.NoError(t, err)
	require.NoError(t, r.Global.SetProp(r, r.KeyFromGoString("host"), ObjectValue(buf)))
	src, err := runScriptValue(t, r, "new Uint8Array(host, 1, 4)")
	require.NoError(t, err)
	live := func(v Value) int64 {
		return r.MeasureLive(func(add func(Value)) {
			add(src)
			add(v)
		})
	}
	base := live(Undefined())
	before := r.Stats()
	dst, err := r.TransferViewToUint8Array(src)
	require.NoError(t, err)
	after := r.Stats()

	// Two new wrappers, with the same backing store counted exactly once.
	const wrappers = int64(unsafe.Sizeof(bufferObject{}) + unsafe.Sizeof(typedArrayObject{}))
	require.Equal(t, int64(2), after.Objects-before.Objects)
	require.Equal(t, wrappers, after.AllocatedBytes-before.AllocatedBytes)
	require.Equal(t, wrappers, live(dst)-base)
	require.True(t, buf.IsDetachedBuffer())
	o := dst.AsObject()
	require.Equal(t, ClassTypedArray, o.Class())
	require.True(t, o.IsExtensible())
	require.Same(t, r.binaryIntr().typedArrayPrototypes[elemUint8], o.Proto())
	ta := dataOf(o, kindTypedArray)
	require.Equal(t, elemUint8, ta.kind)
	require.Equal(t, 1, ta.view.offset)
	require.Equal(t, 4, ta.view.length)
	require.Same(t, r.binaryIntr().ArrayBufferPrototype, ta.view.buf.Proto())
	require.Same(t, &data[1], &ta.viewed()[0])
}
