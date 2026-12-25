package engine

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJSONBytesAccounting(t *testing.T) {
	r := NewRealmWith(RealmOptions{MemoryLimit: 32 << 20})
	for _, raw := range []string{
		"plain", strings.Repeat("p", 256),
		"é😀", "bad\xff\xfe", `\ud800`, `x\ny`, `\uD83D\uDE00`,
		strings.Repeat("é", 4096), strings.Repeat(`\n`, 4096),
	} {
		r.ResetAllocation()
		input := []byte(`"` + raw + `"`)
		v, err := r.JSONParseBytes(input)
		clear(input)
		require.NoError(t, err)
		s := v.AsString()
		want := stringHeaderSize + len(s.s)
		if s.isLazy() {
			require.Nil(t, s.lazyShareRoot())
			require.Nil(t, s.lazyPublished())
			want = s.lazyBlockSize() + len(s.s) + s.lazyDecodedSize()
		} else {
			require.Nil(t, s.right)
		}
		check := func() {
			require.Equal(t, int64(want), r.Stats().RequestAllocatedBytes)
			require.Equal(t, int64(want), r.MeasureLive(func(add func(Value)) { add(v) })-r.MeasureLive(nil))
		}
		check()
		_ = s.UTF16()
		check()
	}
}

func TestJSONBytesKeepOnlySelectedString(t *testing.T) {
	r := NewRealmWith(RealmOptions{MemoryLimit: 32 << 20})
	image := strings.Repeat("ABCD", 1<<18)
	input := []byte(`["` + image + `","ok","猫","` + image + `"]`)
	v, err := r.JSONParseBytes(input)
	clear(input)
	require.NoError(t, err)
	e := v.AsObject().Elements()
	require.Same(t, e[0].AsString(), e[3].AsString())
	require.Equal(t, image, e[0].AsString().GoString())
	require.Less(t, r.Stats().RequestAllocatedBytes, int64(len(image)+2*jsonChunk))
	for _, x := range e[1:3] {
		live := r.MeasureLive(func(add func(Value)) { add(x) }) - r.MeasureLive(nil)
		require.Less(t, live, int64(jsonChunk+256))
		require.Equal(t, liveSize(x.AsString()), live)
	}
}

// The first two literals share a chunk. Filling another chunk closes that
// one, and finishing the parse closes the last. Counting either chunk
// through both a plain value and a lazy value must charge its storage once.
func TestJSONBytesSharedChunks(t *testing.T) {
	a := strings.Repeat("a", 100)
	b := strings.Repeat("b", 100)
	var src strings.Builder
	src.WriteString(strings.Repeat(" ", jsonPlainMin))
	src.WriteString(`["` + a + `","x\n",`)
	for i := range 12 {
		src.WriteString(`"` + strings.Repeat(string(rune('c'+i)), 400) + `",`)
	}
	src.WriteString(`"` + b + `","猫"]`)
	for _, limit := range []int64{0, 1 << 20} {
		r := NewRealmWith(RealmOptions{MemoryLimit: limit})
		input := []byte(src.String())
		v, err := r.JSONParseBytes(input)
		clear(input)
		require.NoError(t, err)
		e := v.AsObject().Elements()
		require.NotSame(t, e[0].AsString().right, e[14].AsString().right)
		for _, i := range []int{0, 14} {
			plain, lazy := e[i].AsString(), e[i+1].AsString()
			require.NotNil(t, plain.right)
			require.Same(t, plain.right, lazy.lazyShareRoot())
			want := int64(stringHeaderSize*2 + jsonChunk + lazy.lazyBlockSize() + lazy.lazyDecodedSize())
			measure := func() int64 {
				return r.MeasureLive(func(add func(Value)) {
					add(e[i])
					add(e[i+1])
				}) - r.MeasureLive(nil)
			}
			require.Equal(t, want, measure())
			_ = lazy.UTF16()
			require.Equal(t, want, measure())
		}
		require.Equal(t, a, e[0].AsString().GoString())
		require.Equal(t, "x\n", e[1].AsString().GoString())
		require.Equal(t, b, e[14].AsString().GoString())
		require.Equal(t, "猫", e[15].AsString().GoString())
	}
}

// A retained short field must not keep the larger bodies, and one
// retained body must not keep every chunk of a long request.
func TestJSONBytesLargeLazyChunks(t *testing.T) {
	var src strings.Builder
	src.WriteString(`["small\n"`)
	var want []string
	for i := range 24 {
		s := strings.Repeat(string(rune('a'+i)), 6200)
		src.WriteString(`,"` + s + `\n猫"`)
		want = append(want, s+"\n猫")
	}
	src.WriteString("]")
	r := NewRealmWith(RealmOptions{MemoryLimit: 1 << 20})
	input := []byte(src.String())
	v, err := r.JSONParseBytes(input)
	clear(input)
	require.NoError(t, err)
	e := v.AsObject().Elements()
	short := e[0].AsString().lazyShareRoot()
	first := e[1].AsString().lazyShareRoot()
	last := e[len(e)-1].AsString().lazyShareRoot()
	require.NotNil(t, first)
	require.NotSame(t, short, first)
	require.Same(t, first, e[2].AsString().lazyShareRoot())
	require.NotSame(t, first, last)
	require.Less(t, len(last.s), len(first.s))
	for i, text := range want {
		s := e[i+1].AsString()
		require.Equal(t, text, s.GoString())
		require.LessOrEqual(t, len(s.lazyShareRoot().s), 64<<10)
	}
}
