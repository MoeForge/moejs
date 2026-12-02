package engine

import (
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/stretchr/testify/require"
)

type hostStringNamed string
type hostStringText string

func (s hostStringText) MarshalText() ([]byte, error) { return []byte("text:" + string(s)), nil }

type hostStringPointer string

func (s *hostStringPointer) MarshalJSON() ([]byte, error) {
	return json.Marshal("pointer:" + string(*s))
}

// Build conflicting tags dynamically so go vet can still check ordinary fixtures.
func hostStringDuplicateFields() any {
	t := reflect.StructOf([]reflect.StructField{
		{Name: "A", Type: reflect.TypeFor[string](), Tag: `json:"x"`},
		{Name: "B", Type: reflect.TypeFor[int](), Tag: `json:"x"`},
		{Name: "Keep", Type: reflect.TypeFor[string]()},
	})
	v := reflect.New(t).Elem()
	v.Field(0).SetString("ignored")
	v.Field(1).SetInt(42)
	v.Field(2).SetString("keep")
	return v.Interface()
}

// Exercise unusual tags at runtime without adding malformed static fixtures.
func hostStringTagged(tag, text string) any {
	t := reflect.StructOf([]reflect.StructField{{Name: "Text", Type: reflect.TypeFor[string](), Tag: reflect.StructTag(tag)}})
	v := reflect.New(t).Elem()
	v.Field(0).SetString(text)
	return v.Interface()
}

func TestFromGoStringStructJSON(t *testing.T) {
	type embedded struct{ Text string }
	cases := []any{
		struct{}{},
		struct{ Text string }{"text"},
		struct {
			Text    hostStringNamed `json:"text"`
			Empty   string          `json:"empty,omitempty"`
			Keep    string          `json:"keep"`
			Ignored int             `json:"-"`
			private int
		}{Text: "\x00\n\t\"\\<>&\u2028\u2029文\U0001f600\xff\xed\xa0\x80"},
		hostStringDuplicateFields(),
		struct {
			X      string
			Tagged string `json:"X"`
		}{"ignored", "tagged"},
		struct {
			X    string `json:"__proto__"`
			Zero string `json:"0"`
			Ten  string `json:"10"`
			Two  string `json:"2"`
		}{"own", "zero", "ten", "two"},
		hostStringTagged(`json:",omitempty,omitempty"`, ""),
		hostStringTagged(`json:"text,,"`, "text"),
		struct {
			Text string `json:",string"`
		}{"quoted"},
		struct {
			Text string `json:",omitzero"`
		}{},
		hostStringTagged(`json:",unknown_option"`, "text"),
		struct{ embedded }{embedded{"promoted"}},
		struct{ Text fromGoUpper }{"upper"},
		struct{ Text hostStringText }{"text"},
		struct{ Text hostStringPointer }{"plain"},
		&struct{ Text hostStringPointer }{"custom"},
		struct {
			Text   string
			Number int
		}{"text", 42},
		hostStringTagged(`json:"bad\\name"`, "fallback"),
	}
	for _, input := range cases {
		t.Run(reflect.TypeOf(input).String(), func(t *testing.T) {
			for _, limited := range []bool{false, true} {
				r := NewRealmWith(RealmOptions{MemoryLimit: 0})
				if limited {
					r = NewRealmWith(RealmOptions{MemoryLimit: 1 << 20})
				}
				text, err := json.Marshal(input)
				require.NoError(t, err)
				want, err := r.JSONParse(FromGoString(string(text)))
				require.NoError(t, err)
				got, err := r.FromGo(input)
				require.NoError(t, err)
				require.Equal(t, stringifyGo(t, r, want), stringifyGo(t, r, got))
				require.Equal(t, want.AsObject().OwnPropertyKeys(), got.AsObject().OwnPropertyKeys())
				require.Same(t, r.ObjectPrototype, got.AsObject().Proto())
			}
		})
	}
}

func TestHostStringStructPlan(t *testing.T) {
	for _, tc := range []struct {
		input  any
		direct bool
	}{
		{struct{}{}, true},
		{struct{ Text string }{}, true},
		{struct {
			Text hostStringNamed `json:",omitempty"`
		}{}, true},
		{hostStringDuplicateFields(), true},
		{struct{ Text fromGoUpper }{}, false},
		{struct{ Text hostStringText }{}, false},
		{struct{ Text hostStringPointer }{}, false},
		{struct {
			Text string `json:",string"`
		}{}, false},
		{struct {
			Text string `json:",omitzero"`
		}{}, false},
		{hostStringTagged(`json:",unknown_option"`, ""), false},
		{struct{ Number int }{}, false},
	} {
		t.Run(reflect.TypeOf(tc.input).String(), func(t *testing.T) {
			typ := reflect.TypeOf(tc.input)
			plan := hostStringStructOf(typ)
			require.Equal(t, tc.direct, plan.ok)
			require.Same(t, plan, hostStringStructOf(typ))
		})
	}
}

func TestFromGoStringStructSnapshot(t *testing.T) {
	r := NewRealm()
	input := struct {
		Text string `json:"text"`
	}{strings.Repeat("snapshot\n", 1024)}
	want := input.Text
	v, err := r.FromGo(input)
	require.NoError(t, err)
	input.Text = "changed"
	got, err := v.AsObject().Get(r, r.KeyFromGoString("text"), v)
	require.NoError(t, err)
	require.Equal(t, want, got.AsString().GoString())
	// Host conversion defines ordinary own data properties, including __proto__.
	v, err = r.FromGo(struct {
		Text string `json:"__proto__"`
	}{"own"})
	require.NoError(t, err)
	got, err = v.AsObject().Get(r, r.KeyFromGoString("__proto__"), v)
	require.NoError(t, err)
	require.Equal(t, "own", got.AsString().GoString())
	require.Same(t, r.ObjectPrototype, v.AsObject().Proto())
}

func TestFromGoStringStructMemoryLimit(t *testing.T) {
	for _, text := range []string{strings.Repeat("a", 64<<10), strings.Repeat("文", 32<<10)} {
		r := NewRealmWith(RealmOptions{MemoryLimit: 1 << 20})
		env := evalModuleOn(t, r, `export function read(v) { return v.Text.length; }`)
		r.SetMemoryLimit(1024)
		r.ResetAllocation()
		// FromGo observes no interrupt; the next JavaScript operation does.
		v, err := r.FromGo(struct{ Text string }{text})
		require.NoError(t, err)
		require.GreaterOrEqual(t, r.Stats().RequestAllocatedBytes, int64(len(text)/3))
		remove := r.AddLiveRoots(func(add func(Value)) { add(v) })
		defer remove()
		fn, ok := env.GetBindingValue("read")
		require.True(t, ok)
		_, err = r.Call(fn, Undefined(), []Value{v})
		require.ErrorIs(t, err, ErrMemoryLimit)
	}
}

func TestHostStringStructOmittedCapacity(t *testing.T) {
	fields := make([]reflect.StructField, 1024)
	for i := range fields {
		fields[i] = reflect.StructField{Name: "Field" + strconv.Itoa(i), Type: reflect.TypeFor[string](), Tag: `json:",omitempty"`}
	}
	input := reflect.New(reflect.StructOf(fields)).Elem().Interface()
	r := NewRealmWith(RealmOptions{MemoryLimit: 1 << 20})
	before := r.Stats().RequestAllocatedBytes
	v, err := r.FromGo(input)
	require.NoError(t, err)
	require.Equal(t, "{}", stringifyGo(t, r, v))
	require.LessOrEqual(t, cap(v.AsObject().slots), 4)
	require.Less(t, r.Stats().RequestAllocatedBytes-before, int64(1024))
}

func TestHostStringStructConcurrent(t *testing.T) {
	for range 8 {
		t.Run("realm", func(t *testing.T) {
			t.Parallel()
			r := NewRealm()
			for range 100 {
				v, err := r.FromGo(struct {
					Concurrent string `json:"concurrent,omitempty"`
				}{"text"})
				require.NoError(t, err)
				require.Equal(t, `{"concurrent":"text"}`, stringifyGo(t, r, v))
			}
		})
	}
}
