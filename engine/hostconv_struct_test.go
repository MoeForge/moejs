package engine

import (
	stdjson "encoding/json"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unsafe"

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

type hostBoolNamed bool
type hostIntNamed int64
type hostUintNamed uint64
type hostFloatNamed float64

type hostZeroInt int

func (z hostZeroInt) IsZero() bool { return z == -1 }

type hostPtrZeroInt int

func (z *hostPtrZeroInt) IsZero() bool { return *z == -2 }

type hostStructValMarshaler struct{ Text string }

func (s hostStructValMarshaler) MarshalJSON() ([]byte, error) {
	return json.Marshal("val:" + s.Text)
}

type hostStructPtrMarshaler struct{ Text string }

func (s *hostStructPtrMarshaler) MarshalJSON() ([]byte, error) {
	return json.Marshal("ptr:" + s.Text)
}

type hostNamedStructPtr *hostStructValMarshaler
type hostNamedPtrMarshalerPtr *hostStructPtrMarshaler

type hostPlainScalar struct {
	ID     int     `json:"id"`
	Name   string  `json:"name"`
	Active bool    `json:"active"`
	Score  float64 `json:"score"`
}

type hostNamedPlainPtr *hostPlainScalar

type HostExportedEmbed struct {
	BaseID   int64  `json:"base_id"`
	BaseName string `json:"base_name,omitempty"`
}

type hostUnexportedEmbed struct {
	InnerFlag bool    `json:"inner_flag"`
	InnerRate float64 `json:"inner_rate,omitempty"`
	secret    string
}

type hostDeepEmbed struct {
	HostExportedEmbed
	Level string `json:"level"`
}

type hostShadowBase struct {
	Keep   string `json:"keep"`
	Shadow string `json:"shadow"`
	Hidden []int  `json:"hidden"`
}

type HostDiamondA struct{ HostExportedEmbed }
type HostDiamondB struct{ HostExportedEmbed }

type hostPtrEmbedOuter struct {
	*HostExportedEmbed
	Title string `json:"title"`
}

type hostNestedPtrEmbedInner struct {
	*HostExportedEmbed
}

type hostNestedPtrEmbedOuter struct {
	hostNestedPtrEmbedInner
	Title string `json:"title"`
}

type hostIgnoredPtrEmbed struct {
	*HostExportedEmbed `json:"-"`
	Title              string `json:"title"`
}

type HostExportedScalarEmbed string
type hostUnexportedScalarEmbed string

// Build diamond embedded struct dynamically so go vet passes cleanly.
func hostDiamondStruct() any {
	t := reflect.StructOf([]reflect.StructField{
		{Name: "HostDiamondA", Type: reflect.TypeFor[HostDiamondA](), Anonymous: true},
		{Name: "HostDiamondB", Type: reflect.TypeFor[HostDiamondB](), Anonymous: true},
		{Name: "Own", Type: reflect.TypeFor[string](), Tag: `json:"own"`},
	})
	v := reflect.New(t).Elem()
	v.Field(0).Field(0).Field(0).SetInt(1)
	v.Field(1).Field(0).Field(0).SetInt(2)
	v.Field(2).SetString("kept")
	return v.Interface()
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

// assertSameJSObject compares got and want structurally and bit-for-bit on
// every own property value (catching -0 vs +0 and int64/uint64 rounding).
func assertSameJSObject(t *testing.T, r *Realm, want, got Value) {
	t.Helper()
	require.Equal(t, want.Type(), got.Type())
	require.Equal(t, stringifyGo(t, r, want), stringifyGo(t, r, got))
	if !want.IsObject() {
		require.Equal(t, want.Bits(), got.Bits())
		return
	}
	wo, goObj := want.AsObject(), got.AsObject()
	require.Same(t, wo.Proto(), goObj.Proto())
	wKeys := wo.OwnPropertyKeys()
	gKeys := goObj.OwnPropertyKeys()
	require.Equal(t, wKeys, gKeys)
	for _, k := range wKeys {
		wv, err := wo.Get(r, k, want)
		require.NoError(t, err)
		gv, err := goObj.Get(r, k, got)
		require.NoError(t, err)
		require.Equal(t, wv.Type(), gv.Type(), "key %s type", k.GoString())
		switch wv.Type() {
		case TypeNumber:
			require.Equal(t, wv.Bits(), gv.Bits(), "key %s number bits", k.GoString())
		case TypeString:
			require.Equal(t, wv.AsString().GoString(), gv.AsString().GoString(), "key %s string", k.GoString())
		case TypeBoolean, TypeNull, TypeUndefined:
			require.Equal(t, wv.Bits(), gv.Bits(), "key %s primitive", k.GoString())
		default:
			require.Equal(t, stringifyGo(t, r, wv), stringifyGo(t, r, gv), "key %s value", k.GoString())
		}
	}
}

func TestFromGoStringStructJSON(t *testing.T) {
	require.Equal(t, reflect.TypeFor[stdjson.Number](), reflect.TypeFor[json.Number]())

	negZero := math.Copysign(0, -1)
	plain := hostPlainScalar{ID: 7, Name: "alice", Active: true, Score: 12.5}
	plainPtr := &plain
	var nilPlain *hostPlainScalar
	var nilDoublePlain **hostPlainScalar
	var nilChanStruct *struct{ C chan int }
	valM := hostStructValMarshaler{Text: "hello"}
	ptrM := hostStructPtrMarshaler{Text: "world"}
	var nilValMPtr hostNamedStructPtr
	var nilPtrMPtr hostNamedPtrMarshalerPtr

	type allScalars struct {
		S   string          `json:"s"`
		B   bool            `json:"b"`
		I   int             `json:"i"`
		I8  int8            `json:"i8"`
		I16 int16           `json:"i16"`
		I32 int32           `json:"i32"`
		I64 int64           `json:"i64"`
		U   uint            `json:"u"`
		U8  uint8           `json:"u8"`
		U16 uint16          `json:"u16"`
		U32 uint32          `json:"u32"`
		U64 uint64          `json:"u64"`
		UP  uintptr         `json:"up"`
		F64 float64         `json:"f64"`
		NS  hostStringNamed `json:"ns"`
		NB  hostBoolNamed   `json:"nb"`
		NI  hostIntNamed    `json:"ni"`
		NU  hostUintNamed   `json:"nu"`
		NF  hostFloatNamed  `json:"nf"`
	}
	allVal := allScalars{
		S: "hello", B: true,
		I: -42, I8: math.MinInt8, I16: math.MaxInt16, I32: math.MinInt32, I64: math.MaxInt64,
		U: 99, U8: math.MaxUint8, U16: math.MaxUint16, U32: math.MaxUint32, U64: math.MaxUint64,
		UP:  ^uintptr(0),
		F64: -3.141592653589793,
		NS:  "named", NB: true, NI: math.MinInt64, NU: (1 << 53) + 3, NF: hostFloatNamed(negZero),
	}

	type largeInts struct {
		MaxI64   int64  `json:"max_i64"`
		MinI64   int64  `json:"min_i64"`
		MaxI64M  int64  `json:"max_i64_m"`
		Safe     int64  `json:"safe"`
		SafeP1   int64  `json:"safe_p1"`
		SafeP2   int64  `json:"safe_p2"`
		SafeP3   int64  `json:"safe_p3"`
		NegSafe1 int64  `json:"neg_safe1"`
		MaxU64   uint64 `json:"max_u64"`
		MaxU64M  uint64 `json:"max_u64_m"`
		U63P512  uint64 `json:"u63_p512"`
		U63P1024 uint64 `json:"u63_p1024"`
		USafeP1  uint64 `json:"u_safe_p1"`
	}
	bigInts := largeInts{
		MaxI64:   math.MaxInt64,
		MinI64:   math.MinInt64,
		MaxI64M:  math.MaxInt64 - 512,
		Safe:     1 << 53,
		SafeP1:   (1 << 53) + 1,
		SafeP2:   (1 << 53) + 2,
		SafeP3:   (1 << 53) + 3,
		NegSafe1: -(1 << 53) - 1,
		MaxU64:   math.MaxUint64,
		MaxU64M:  math.MaxUint64 - 1024,
		U63P512:  (1 << 63) + 512,
		U63P1024: (1 << 63) + 1024,
		USafeP1:  (1 << 53) + 1,
	}

	type omitAllKinds struct {
		S   string  `json:"s,omitempty"`
		B   bool    `json:"b,omitempty"`
		I   int64   `json:"i,omitempty"`
		U   uint64  `json:"u,omitempty"`
		F   float64 `json:"f,omitempty"`
		SZ  string  `json:"sz,omitzero"`
		BZ  bool    `json:"bz,omitzero"`
		IZ  int64   `json:"iz,omitzero"`
		UZ  uint64  `json:"uz,omitzero"`
		FZ  float64 `json:"fz,omitzero"`
		FB  float64 `json:"fb,omitempty,omitzero"`
		Neg float64 `json:"neg"`
	}

	type customIsZero struct {
		A hostZeroInt    `json:"a,omitzero"`
		B hostZeroInt    `json:"b,omitzero"`
		C hostZeroInt    `json:"c,omitempty"` // IsZero ignored for omitempty
		D hostPtrZeroInt `json:"d,omitzero"`
		E hostPtrZeroInt `json:"e,omitzero"`
		F hostPtrZeroInt `json:"f,omitempty"` // IsZero ignored for omitempty
	}

	type jsonNumStruct struct {
		N     json.Number    `json:"n"`
		StdN  stdjson.Number `json:"std_n"`
		Empty json.Number    `json:"empty"`
		Omit  json.Number    `json:"omit,omitempty"`
		Neg   json.Number    `json:"neg"`
		Text  string         `json:"text"`
	}

	type embeddedNumber struct {
		json.Number
		Text string `json:"text"`
	}

	type float32Struct struct {
		A float32 `json:"a"`
		B float32 `json:"b"`
		C float32 `json:"c"`
		D float32 `json:"d"`
		S string  `json:"s"`
	}

	type onlyIndexTags struct {
		Ten  string `json:"10"`
		Zero int    `json:"0"`
		Two  bool   `json:"2"`
		Max  string `json:"4294967294"`
		Omit string `json:"5,omitempty"`
	}

	type mixedIndexAndSpecialKeys struct {
		Proto string `json:"__proto__"`
		Zero  string `json:"0"`
		Ten   int    `json:"10"`
		Two   bool   `json:"2"`
		Max   int64  `json:"4294967294"`
		Over  int64  `json:"4294967295"`
		Lead  string `json:"01"`
		Dash  string `json:"-,"`
		Skip  int    `json:"-"`
	}

	cases := []any{
		struct{}{},
		&struct{}{},
		(*struct{})(nil),
		struct{ Text string }{"text"},
		&struct{ Text string }{"text"},
		struct {
			Text    hostStringNamed `json:"text"`
			Empty   string          `json:"empty,omitempty"`
			Keep    string          `json:"keep"`
			Ignored int             `json:"-"`
			private int
		}{Text: "\x00\n\t\"\\<>&\u2028\u2029文\U0001f600\xff\xed\xa0\x80"},
		allVal,
		&allVal,
		bigInts,
		&bigInts,
		plain,
		&plain,
		&plainPtr,
		nilPlain,
		nilDoublePlain,
		nilChanStruct,
		hostNamedPlainPtr(&plain),
		hostNamedPlainPtr(nil),
		valM,
		&valM,
		hostNamedStructPtr(&valM),
		nilValMPtr,
		ptrM,
		&ptrM,
		hostNamedPtrMarshalerPtr(&ptrM),
		nilPtrMPtr,
		omitAllKinds{},
		omitAllKinds{F: negZero, FZ: negZero, FB: negZero, Neg: negZero},
		omitAllKinds{S: "x", B: true, I: -1, U: 1, F: 0.5, SZ: "y", BZ: true, IZ: 2, UZ: 3, FZ: 1.5, FB: -0.5, Neg: 0},
		&omitAllKinds{F: negZero, FZ: negZero, FB: negZero, Neg: negZero},
		customIsZero{A: -1, B: 0, C: -1, D: -2, E: 0, F: -2},
		&customIsZero{A: -1, B: 0, C: -1, D: -2, E: 0, F: -2},
		jsonNumStruct{N: "42", StdN: "3.14", Empty: "", Omit: "", Neg: "-1e5", Text: "ok"},
		&jsonNumStruct{N: "9007199254740993", StdN: "-0", Empty: "", Omit: "7", Neg: "0.25", Text: "ptr"},
		embeddedNumber{Number: "123.5", Text: "emb"},
		float32Struct{A: 0.1, B: 0.3, C: 1e-7, D: math.MaxFloat32, S: "f32"},
		&float32Struct{A: 0.1, B: float32(negZero), C: -0.25, D: 1.5, S: "ptr"},
		hostStringDuplicateFields(),
		struct {
			X      string
			Tagged string `json:"X"`
		}{"ignored", "tagged"},
		onlyIndexTags{Ten: "ten", Zero: 100, Two: true, Max: "max"},
		onlyIndexTags{},
		mixedIndexAndSpecialKeys{Proto: "own", Zero: "zero", Ten: 10, Two: true, Max: 1, Over: 2, Lead: "01", Dash: "literal-dash", Skip: 99},
		hostStringTagged(`json:",omitempty,omitempty"`, ""),
		hostStringTagged(`json:"text,,"`, "text"),
		struct {
			Text string `json:",string"`
			Num  int    `json:",string"`
			Flag bool   `json:",string"`
		}{"quoted", 7, true},
		struct {
			Text string `json:",omitzero"`
		}{},
		hostStringTagged(`json:",unknown_option"`, "text"),
		// Embedded value structs (exported, unexported, multi-level, shadowing, diamond).
		struct {
			HostExportedEmbed
			Extra string `json:"extra"`
		}{HostExportedEmbed{BaseID: 42, BaseName: "base"}, "extra"},
		&struct {
			HostExportedEmbed
			Extra string `json:"extra"`
		}{HostExportedEmbed{BaseID: 42}, "extra"},
		struct {
			hostUnexportedEmbed
			Title string `json:"title"`
		}{hostUnexportedEmbed{InnerFlag: true, InnerRate: 2.5, secret: "no"}, "doc"},
		struct {
			hostDeepEmbed
			Leaf int `json:"leaf"`
		}{hostDeepEmbed{HostExportedEmbed: HostExportedEmbed{BaseID: 9}, Level: "deep"}, 3},
		struct {
			hostShadowBase
			Shadow int    `json:"shadow"`
			Hidden string `json:"hidden"`
		}{hostShadowBase{Keep: "k", Shadow: "old", Hidden: []int{1, 2}}, 99, "now-scalar"},
		hostDiamondStruct(),
		struct {
			HostExportedEmbed `json:"nested"`
			Own               string `json:"own"`
		}{HostExportedEmbed{BaseID: 5, BaseName: "n"}, "o"},
		// Embedded pointer structs (nil and non-nil, nested, ignored).
		hostPtrEmbedOuter{HostExportedEmbed: nil, Title: "nil-embed"},
		hostPtrEmbedOuter{HostExportedEmbed: &HostExportedEmbed{BaseID: 8, BaseName: "ptr"}, Title: "non-nil"},
		&hostPtrEmbedOuter{HostExportedEmbed: nil, Title: "ptr-nil-embed"},
		hostNestedPtrEmbedOuter{hostNestedPtrEmbedInner: hostNestedPtrEmbedInner{HostExportedEmbed: nil}, Title: "nested-nil"},
		hostNestedPtrEmbedOuter{hostNestedPtrEmbedInner: hostNestedPtrEmbedInner{HostExportedEmbed: &HostExportedEmbed{BaseID: 11}}, Title: "nested-non-nil"},
		hostIgnoredPtrEmbed{HostExportedEmbed: nil, Title: "ignored-nil"},
		hostIgnoredPtrEmbed{HostExportedEmbed: &HostExportedEmbed{BaseID: 12}, Title: "ignored-non-nil"},
		// Embedded non-struct scalars.
		struct {
			HostExportedScalarEmbed
			hostUnexportedScalarEmbed
			Keep int `json:"keep"`
		}{"exp", "unexp", 5},
		struct{ Text fromGoUpper }{"upper"},
		struct{ Text hostStringText }{"text"},
		struct{ Text hostStringPointer }{"plain"},
		&struct{ Text hostStringPointer }{"custom"},
		struct {
			Text   string
			Number int
		}{"text", 42},
		hostStringTagged(`json:"bad\\name"`, "fallback"),
		// Non-eligible container fields.
		struct {
			Tags []string       `json:"tags"`
			Meta map[string]int `json:"meta"`
		}{[]string{"a", "b"}, map[string]int{"x": 1}},
	}
	for _, input := range cases {
		name := "<nil>"
		if input != nil {
			name = reflect.TypeOf(input).String()
		}
		t.Run(name, func(t *testing.T) {
			for _, limited := range []bool{false, true} {
				r := NewRealmWith(RealmOptions{MemoryLimit: 0})
				if limited {
					r = NewRealmWith(RealmOptions{MemoryLimit: 1 << 20})
				}
				text, err := json.Marshal(input)
				require.NoError(t, err)
				want, err := r.parseQuiet(string(text))
				require.NoError(t, err)
				got, err := r.FromGo(input)
				require.NoError(t, err)
				assertSameJSObject(t, r, want, got)
			}
		})
	}
}

func TestHostStructPlan(t *testing.T) {
	for _, tc := range []struct {
		name   string
		input  any
		direct bool
	}{
		{"empty", struct{}{}, true},
		{"string", struct{ Text string }{}, true},
		{"named-string-omitempty", struct {
			Text hostStringNamed `json:",omitempty"`
		}{}, true},
		{"plain-scalars", hostPlainScalar{}, true},
		{"all-int-uint-bool-float64", struct {
			B   bool
			I   int
			I8  int8
			I16 int16
			I32 int32
			I64 int64
			U   uint
			U8  uint8
			U16 uint16
			U32 uint32
			U64 uint64
			UP  uintptr
			F64 float64
		}{}, true},
		{"omitzero-plain", struct {
			Text string `json:",omitzero"`
			Num  int    `json:",omitzero"`
		}{}, true},
		{"embedded-value-struct", struct {
			HostExportedEmbed
			hostUnexportedEmbed
			Title string
		}{}, true},
		{"embedded-shadow-non-scalar", struct {
			hostShadowBase
			Hidden string `json:"hidden"`
		}{}, true},
		{"embedded-ignored-ptr", hostIgnoredPtrEmbed{}, true},
		{"duplicate-cancelled", hostStringDuplicateFields(), true},
		{"json-number", struct{ N json.Number }{}, false},
		{"std-json-number", struct{ N stdjson.Number }{}, false},
		{"embedded-json-number", struct{ json.Number }{}, false},
		{"float32", struct{ F float32 }{}, false},
		{"custom-iszero-omitzero", struct {
			Z hostZeroInt `json:",omitzero"`
		}{}, false},
		{"custom-ptr-iszero-omitzero", struct {
			Z hostPtrZeroInt `json:",omitzero"`
		}{}, false},
		{"custom-iszero-without-omitzero", struct {
			Z hostZeroInt `json:",omitempty"`
		}{}, true},
		{"embedded-ptr-struct", hostPtrEmbedOuter{}, false},
		{"nested-embedded-ptr-struct", hostNestedPtrEmbedOuter{}, false},
		{"named-embedded-struct", struct {
			HostExportedEmbed `json:"nested"`
		}{}, false},
		{"embedded-with-opts", struct {
			HostExportedEmbed `json:",omitempty"`
		}{}, false},
		{"field-marshaler-val", struct{ Text fromGoUpper }{}, false},
		{"field-text-marshaler", struct{ Text hostStringText }{}, false},
		{"field-marshaler-ptr", struct{ Text hostStringPointer }{}, false},
		{"struct-marshaler-val", hostStructValMarshaler{}, false},
		{"struct-marshaler-ptr", hostStructPtrMarshaler{}, false},
		{"quoted-string-opt", struct {
			Text string `json:",string"`
		}{}, false},
		{"unknown-opt", hostStringTagged(`json:",unknown_option"`, ""), false},
		{"slice-field", struct{ Tags []string }{}, false},
		{"map-field", struct{ Meta map[string]int }{}, false},
		{"ptr-field", struct{ P *string }{}, false},
		{"any-field", struct{ V any }{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			typ := reflect.TypeOf(tc.input)
			plan := hostStructPlanOf(typ)
			require.Equal(t, tc.direct, plan.ok)
			require.Same(t, plan, hostStructPlanOf(typ))
		})
	}
}

func TestFromGoScalarStructErrors(t *testing.T) {
	r := NewRealmWith(RealmOptions{MemoryLimit: 1 << 20})

	// Invalid json.Number falls back to json.Marshal and returns its error.
	_, err := r.FromGo(struct{ N json.Number }{N: "not-a-number"})
	require.Error(t, err)
	require.ErrorContains(t, err, "json:")

	// NaN and ±Inf fall back to json.Marshal with identical error and leak no
	// memory charges from preceding string fields.
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		r.ResetAllocation()
		before := r.Stats().RequestAllocatedBytes
		input := struct {
			Text  string  `json:"text"`
			Score float64 `json:"score"`
		}{Text: strings.Repeat("a", 64<<10), Score: bad}
		_, err := r.FromGo(input)
		require.Error(t, err)
		var uve *json.UnsupportedValueError
		require.ErrorAs(t, err, &uve)
		require.Equal(t, before, r.Stats().RequestAllocatedBytes, "failed float64 must not leak charges")

		// Same for pointer-to-struct and with omitempty/omitzero.
		_, err = r.FromGo(&struct {
			Score float64 `json:"score,omitempty"`
		}{Score: bad})
		require.ErrorAs(t, err, &uve)
		_, err = r.FromGo(&struct {
			Score float64 `json:"score,omitzero"`
		}{Score: bad})
		require.ErrorAs(t, err, &uve)
	}

	// Nil pointer to unexported-only struct preserves exact noExported error.
	var nilHidden *fromGoHidden
	_, err = r.FromGo(nilHidden)
	require.ErrorContains(t, err, "no exported fields")

	// Inside a container, NaN throws TypeError on member read.
	host := mustFromGo(t, r, map[string]any{
		"bad": &hostPlainScalar{ID: 1, Name: "x", Score: math.NaN()},
		"ok":  &hostPlainScalar{ID: 2, Name: "y", Active: true, Score: 3.5},
	})
	o := host.AsObject()
	_, err = o.GetProp(r, key(r, "bad"))
	require.ErrorContains(t, err, "NaN")
	okv, err := o.GetProp(r, key(r, "ok"))
	require.NoError(t, err)
	require.Equal(t, `{"id":2,"name":"y","active":true,"score":3.5}`, stringifyGo(t, r, okv))
}

func TestFromGoStringStructSnapshot(t *testing.T) {
	r := NewRealm()
	// Value struct snapshot.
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

	// Pointer struct snapshot: mutating after FromGo must not be observed.
	p := &hostPlainScalar{ID: 10, Name: strings.Repeat("ptr-snap\n", 1024), Active: true, Score: 9.25}
	wantName := p.Name
	pv, err := r.FromGo(p)
	require.NoError(t, err)
	p.ID = 999
	p.Name = "mutated"
	p.Active = false
	p.Score = -1
	gotID, err := pv.AsObject().Get(r, r.KeyFromGoString("id"), pv)
	require.NoError(t, err)
	require.Equal(t, float64(10), gotID.AsNumber())
	gotName, err := pv.AsObject().Get(r, r.KeyFromGoString("name"), pv)
	require.NoError(t, err)
	require.Equal(t, wantName, gotName.AsString().GoString())
	gotActive, err := pv.AsObject().Get(r, r.KeyFromGoString("active"), pv)
	require.NoError(t, err)
	require.True(t, gotActive.AsBool())
	gotScore, err := pv.AsObject().Get(r, r.KeyFromGoString("score"), pv)
	require.NoError(t, err)
	require.Equal(t, 9.25, gotScore.AsNumber())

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

func TestFromGoStructUnicodeMemoryAccounting(t *testing.T) {
	// Regression test for Bug #2: 48K Chinese chars (~144 KiB UTF-8, ~96 KiB
	// decoded UTF-16) must not be double-charged (source + decoded = ~240 KiB).
	// Under MemoryLimit = 160 KiB, conversion and reading must succeed with
	// MemoryLimitHits == 0, matching map[string]string and MeasureLive.
	text := strings.Repeat("文", 48<<10) // 49,152 chars -> 98,304 UTF-16 bytes
	const limit = 160 << 10

	r := NewRealmWith(RealmOptions{MemoryLimit: limit})
	env := evalModuleOn(t, r, `export function read(v) { return v.text.length; }`)
	r.ResetAllocation()

	v, err := r.FromGo(struct {
		Text string `json:"text"`
	}{Text: text})
	require.NoError(t, err)
	charged := r.Stats().RequestAllocatedBytes
	require.Zero(t, r.Stats().MemoryLimitHits)
	require.GreaterOrEqual(t, charged, int64(2*(48<<10)))
	require.Less(t, charged, int64(104<<10), "must not double-charge UTF-8 source bytes")

	// Verify parity with MeasureLive (within object/shape overhead).
	live := r.MeasureLive(func(add func(Value)) { add(v) })
	require.Less(t, live, int64(limit))

	remove := r.AddLiveRoots(func(add func(Value)) { add(v) })
	defer remove()
	fn, ok := env.GetBindingValue("read")
	require.True(t, ok)
	res, err := r.Call(fn, Undefined(), []Value{v})
	require.NoError(t, err)
	require.Equal(t, float64(48<<10), res.AsNumber())
	require.Zero(t, r.Stats().MemoryLimitHits)

	// Compare against map[string]string materialization under the same limit.
	rm := NewRealmWith(RealmOptions{MemoryLimit: limit})
	rm.ResetAllocation()
	mv, err := rm.FromGo(map[string]string{"text": text})
	require.NoError(t, err)
	require.True(t, mv.AsObject().materializeHost())
	require.Zero(t, rm.Stats().MemoryLimitHits)
	mapCharged := rm.Stats().RequestAllocatedBytes
	require.InDelta(t, float64(mapCharged), float64(charged), 4096)

	// ASCII lazy string (>= 64 KiB) must charge source bytes once (not zero and not double).
	ascii := strings.Repeat("a", 64<<10)
	ra := NewRealmWith(RealmOptions{MemoryLimit: limit})
	ra.ResetAllocation()
	av, err := ra.FromGo(struct {
		Text string `json:"text"`
	}{Text: ascii})
	require.NoError(t, err)
	asciiCharged := ra.Stats().RequestAllocatedBytes
	require.Zero(t, ra.Stats().MemoryLimitHits)
	require.GreaterOrEqual(t, asciiCharged, int64(len(ascii)))
	require.Less(t, asciiCharged, int64(len(ascii)+4096))
	asciiLive := ra.MeasureLive(func(add func(Value)) { add(av) })
	require.GreaterOrEqual(t, asciiLive, int64(len(ascii)))
	require.Less(t, asciiLive, int64(limit))
}

func TestFromGoStructEmptyStringNoOvercharge(t *testing.T) {
	r := NewRealmWith(RealmOptions{MemoryLimit: 1 << 20})
	// Warm shape/keys first.
	type emptyFields struct {
		A string `json:"a"`
		B string `json:"b"`
		C string `json:"c"`
		D string `json:"d"`
	}
	_, err := r.FromGo(emptyFields{})
	require.NoError(t, err)

	r.ResetAllocation()
	stringsBefore := r.Stats().Strings
	v, err := r.FromGo(emptyFields{})
	require.NoError(t, err)
	require.Equal(t, stringsBefore, r.Stats().Strings, "empty strings must not charge Stats.Strings")
	// Only the object + 4 slots (112 B), zero string charges.
	objBytes := int64(unsafe.Sizeof(Object{})) + int64(4*valueSize)
	require.Equal(t, objBytes, r.Stats().RequestAllocatedBytes)
	require.Equal(t, `{"a":"","b":"","c":"","d":""}`, stringifyGo(t, r, v))
}

func TestHostStringStructOmittedCapacity(t *testing.T) {
	fields := make([]reflect.StructField, 1024)
	for i := range fields {
		fields[i] = reflect.StructField{Name: "Field" + strconv.Itoa(i), Type: reflect.TypeFor[string](), Tag: `json:",omitempty"`}
	}
	input := reflect.New(reflect.StructOf(fields)).Elem().Interface()
	r := NewRealmWith(RealmOptions{MemoryLimit: 1 << 20})
	r.ResetAllocation()
	v, err := r.FromGo(input)
	require.NoError(t, err)
	require.Zero(t, cap(v.AsObject().slots))
	require.Equal(t, int64(unsafe.Sizeof(Object{})), r.Stats().RequestAllocatedBytes)
	require.Equal(t, "{}", stringifyGo(t, r, v))

	// Empty struct{} also uses NewObject() (48 B, 0 slots).
	r.ResetAllocation()
	ev, err := r.FromGo(struct{}{})
	require.NoError(t, err)
	require.Zero(t, cap(ev.AsObject().slots))
	require.Equal(t, int64(unsafe.Sizeof(Object{})), r.Stats().RequestAllocatedBytes)
	require.Equal(t, "{}", stringifyGo(t, r, ev))
}

func TestFromGoStructWideFields(t *testing.T) {
	// Exercise > maxShapeProps (64) active fields, including omitEmpty/omitZero
	// and float64 past index 64.
	const total = 80
	fields := make([]reflect.StructField, total)
	for i := range total {
		name := "F" + strconv.Itoa(i)
		switch i % 5 {
		case 0:
			fields[i] = reflect.StructField{Name: name, Type: reflect.TypeFor[string](), Tag: `json:",omitempty"`}
		case 1:
			fields[i] = reflect.StructField{Name: name, Type: reflect.TypeFor[int](), Tag: `json:",omitzero"`}
		case 2:
			fields[i] = reflect.StructField{Name: name, Type: reflect.TypeFor[bool]()}
		case 3:
			fields[i] = reflect.StructField{Name: name, Type: reflect.TypeFor[uint64](), Tag: `json:",omitempty"`}
		case 4:
			fields[i] = reflect.StructField{Name: name, Type: reflect.TypeFor[float64](), Tag: `json:",omitempty"`}
		}
	}
	st := reflect.StructOf(fields)
	val := reflect.New(st).Elem()
	for i := range total {
		if i%7 == 0 {
			continue // leave some zero to exercise omit at both <64 and >=64
		}
		switch i % 5 {
		case 0:
			val.Field(i).SetString("v" + strconv.Itoa(i))
		case 1:
			val.Field(i).SetInt(int64(i + 1))
		case 2:
			val.Field(i).SetBool(i%2 == 0)
		case 3:
			val.Field(i).SetUint(uint64(i * 100))
		case 4:
			val.Field(i).SetFloat(float64(i) + 0.5)
		}
	}

	r := NewRealmWith(RealmOptions{MemoryLimit: 1 << 20})
	input := val.Interface()
	text, err := json.Marshal(input)
	require.NoError(t, err)
	want, err := r.parseQuiet(string(text))
	require.NoError(t, err)
	got, err := r.FromGo(input)
	require.NoError(t, err)
	require.True(t, got.AsObject().IsDictionaryMode())
	assertSameJSObject(t, r, want, got)

	// Non-finite float64 at index >= 64 must fail cleanly with 0 leaked charges.
	val.Field(69).SetFloat(math.NaN())
	r.ResetAllocation()
	before := r.Stats().RequestAllocatedBytes
	_, err = r.FromGo(val.Interface())
	require.Error(t, err)
	var uve *json.UnsupportedValueError
	require.ErrorAs(t, err, &uve)
	require.Equal(t, before, r.Stats().RequestAllocatedBytes)
}

func TestHostStringStructConcurrent(t *testing.T) {
	for range 8 {
		t.Run("realm", func(t *testing.T) {
			t.Parallel()
			r := NewRealm()
			for i := range 100 {
				v, err := r.FromGo(struct {
					Concurrent string `json:"concurrent,omitempty"`
				}{"text"})
				require.NoError(t, err)
				require.Equal(t, `{"concurrent":"text"}`, stringifyGo(t, r, v))

				p := &hostPlainScalar{ID: i, Name: "u", Active: i%2 == 0, Score: float64(i) * 0.5}
				pv, err := r.FromGo(p)
				require.NoError(t, err)
				want, err := json.Marshal(p)
				require.NoError(t, err)
				require.Equal(t, string(want), stringifyGo(t, r, pv))
			}
		})
	}
}
