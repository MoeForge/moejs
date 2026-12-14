package tests

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moejs"
	"github.com/stretchr/testify/require"
)

// documentInput matches the string-only input passed by mory's document plugins.
type documentInput struct {
	Title    string `json:"title"`
	Markdown string `json:"markdown"`
	ID       string `json:"id,omitempty"`
	Date     string `json:"date,omitempty"`
	Cover    string `json:"cover,omitempty"`
}

type scalarBenchInput struct {
	ID     int     `json:"id"`
	Name   string  `json:"name"`
	Active bool    `json:"active"`
	Score  float64 `json:"score"`
}

type allOmittedBenchInput struct {
	A string  `json:"a,omitempty"`
	B int     `json:"b,omitempty"`
	C bool    `json:"c,omitempty"`
	D float64 `json:"d,omitempty"`
}

type nonEligibleBenchInput struct {
	Tags []string       `json:"tags"`
	Meta map[string]int `json:"meta"`
}

func makeDocInput(size int, unicode bool) documentInput {
	line := "# Document\n\nText with <html>, & links and \"quotes\".\n"
	if unicode {
		line = "# Document\n\n文档内容 \U0001f600 <html> & \"quotes\".\n"
	}
	return documentInput{Title: "Document", Markdown: strings.Repeat(line, size/len(line))}
}

func BenchmarkFromGoDocument(b *testing.B) {
	for _, size := range []int{1024, 64 << 10, 1 << 20} {
		for _, unicode := range []bool{false, true} {
			b.Run(fmt.Sprintf("bytes=%d/unicode=%t", size, unicode), func(b *testing.B) {
				in := makeDocInput(size, unicode)
				rt := moejs.NewRuntime(moejs.Options{MemoryLimit: 32 << 20})
				b.SetBytes(int64(len(in.Markdown)))
				b.ReportAllocs()
				for b.Loop() {
					_, err := rt.FromGo(in)
					if err != nil {
						b.Fatal(err)
					}
					rt.ReleaseCallData()
				}
			})
		}
	}
}

func BenchmarkFromGoStruct(b *testing.B) {
	for _, unicode := range []bool{false, true} {
		b.Run(fmt.Sprintf("DocumentPtr/bytes=%d/unicode=%t", 64<<10, unicode), func(b *testing.B) {
			in := makeDocInput(64<<10, unicode)
			ptr := &in
			rt := moejs.NewRuntime(moejs.Options{MemoryLimit: 32 << 20})
			b.SetBytes(int64(len(in.Markdown)))
			b.ReportAllocs()
			for b.Loop() {
				_, err := rt.FromGo(ptr)
				if err != nil {
					b.Fatal(err)
				}
				rt.ReleaseCallData()
			}
		})
	}

	scalar := scalarBenchInput{ID: 42, Name: "widget", Active: true, Score: 98.5}
	nonEligible := nonEligibleBenchInput{Tags: []string{"go", "js"}, Meta: map[string]int{"a": 1, "b": 2}}
	mapAny := map[string]any{"id": 42, "name": "widget", "active": true, "score": 98.5}
	mapStr := map[string]string{"title": "Document", "lang": "en", "status": "ok"}
	sliceStr := []string{"alpha", "beta", "gamma", "delta"}
	primStr := strings.Repeat("hello world ", 128)

	for _, tc := range []struct {
		name  string
		input any
	}{
		{"ScalarValue", scalar},
		{"ScalarPtr", &scalar},
		{"EmptyStruct", struct{}{}},
		{"AllOmitted", allOmittedBenchInput{}},
		{"NonEligible", nonEligible},
		{"MapStringAny", mapAny},
		{"MapStringString", mapStr},
		{"SliceString", sliceStr},
		{"PrimitiveString", primStr},
	} {
		b.Run(tc.name, func(b *testing.B) {
			rt := moejs.NewRuntime(moejs.Options{MemoryLimit: 32 << 20})
			b.ReportAllocs()
			for b.Loop() {
				_, err := rt.FromGo(tc.input)
				if err != nil {
					b.Fatal(err)
				}
				rt.ReleaseCallData()
			}
		})
	}
}

func BenchmarkFromGoParallel(b *testing.B) {
	doc := makeDocInput(64<<10, false)
	scalar := scalarBenchInput{ID: 42, Name: "widget", Active: true, Score: 98.5}
	nonEligible := nonEligibleBenchInput{Tags: []string{"go", "js"}, Meta: map[string]int{"a": 1, "b": 2}}

	for _, tc := range []struct {
		name  string
		input any
	}{
		{"StringStruct", doc},
		{"ScalarStruct", scalar},
		{"PointerStruct", &doc},
		{"NonEligibleStruct", nonEligible},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				rt := moejs.NewRuntime(moejs.Options{MemoryLimit: 32 << 20})
				for pb.Next() {
					_, err := rt.FromGo(tc.input)
					if err != nil {
						b.Fatal(err)
					}
					rt.ReleaseCallData()
				}
			})
		})
	}
}

// BenchmarkDocumentPlugin includes the per-run runtime and module setup used by
// mory, and reads and decodes the document so deferred work stays in the timing.
func BenchmarkDocumentPlugin(b *testing.B) {
	mod, err := moejs.Compile("document.js", `
export function transform(input) {
  return {markdown: input.markdown.trim(), title: input.title, message: "done"};
}`)
	require.NoError(b, err)
	hook := mustHook(b, mod, "transform")
	for _, unicode := range []bool{false, true} {
		b.Run(fmt.Sprintf("unicode=%t", unicode), func(b *testing.B) {
			line := "# Document\n\nText <html> & \"quotes\".\n"
			if unicode {
				line = "# Document\n\n文档内容 \U0001f600 <html> & \"quotes\".\n"
			}
			in := documentInput{Title: "Document", Markdown: strings.Repeat(line, (64<<10)/len(line))}
			b.ReportAllocs()
			for b.Loop() {
				rt := moejs.NewRuntime(moejs.Options{MemoryLimit: 32 << 20})
				if err := rt.Load(mod); err != nil {
					b.Fatal(err)
				}
				arg, err := rt.FromGo(in)
				if err != nil {
					b.Fatal(err)
				}
				value, err := rt.Call(hook, arg)
				if err != nil {
					b.Fatal(err)
				}
				var out struct {
					Markdown *string `json:"markdown"`
					Title    string  `json:"title"`
					Message  string  `json:"message"`
				}
				if err := rt.Unmarshal(value, &out); err != nil {
					b.Fatal(err)
				}
				if out.Markdown == nil || len(*out.Markdown) != len(in.Markdown)-1 || out.Title != in.Title || out.Message != "done" {
					b.Fatal("unexpected plugin result")
				}
				rt.ReleaseCallData()
			}
		})
	}
}

func TestFromGoDocumentRoundTrip(t *testing.T) {
	mod, err := moejs.Compile("document.js", `
export function transform(input) {
  return {markdown: input.markdown, title: input.title,
    message: [input.id, input.date, input.cover].join("|")};
}`)
	require.NoError(t, err)
	hook := mustHook(t, mod, "transform")
	rt := moejs.NewRuntime(moejs.Options{MemoryLimit: 32 << 20})
	require.NoError(t, rt.Load(mod))
	for _, in := range []documentInput{
		{Title: "Document", Markdown: ""},
		{Title: "Document", Markdown: strings.Repeat("# Text\n<html> & \"quotes\"\n", 4096)},
		{Title: "文档", Markdown: "内容 \U0001f600", ID: "doc", Date: "2026-01-01", Cover: "cover.png"},
	} {
		for _, v := range []any{in, &in} {
			arg, err := rt.FromGo(v)
			require.NoError(t, err)
			value, err := rt.Call(hook, arg)
			require.NoError(t, err)
			var out struct {
				Markdown *string `json:"markdown"`
				Title    string  `json:"title"`
				Message  string  `json:"message"`
			}
			require.NoError(t, rt.Unmarshal(value, &out))
			require.NotNil(t, out.Markdown)
			require.Equal(t, in.Markdown, *out.Markdown)
			require.Equal(t, in.Title, out.Title)
			require.Equal(t, in.ID+"|"+in.Date+"|"+in.Cover, out.Message)
			rt.ReleaseCallData()
		}
	}
}

func TestFromGoScalarStructRoundTrip(t *testing.T) {
	mod, err := moejs.Compile("scalar.js", `
export function inspect(v) {
  if (v === null) return "null";
  return JSON.stringify(v) + "|" + Object.keys(v).join(",") + "|" + typeof v.num;
}`)
	require.NoError(t, err)
	hook := mustHook(t, mod, "inspect")
	rt := moejs.NewRuntime(moejs.Options{MemoryLimit: 32 << 20})
	require.NoError(t, rt.Load(mod))

	s := scalarBenchInput{ID: 7, Name: "moejs", Active: true, Score: 12.5}
	for _, v := range []any{s, &s} {
		arg, err := rt.FromGo(v)
		require.NoError(t, err)
		res, err := rt.Call(hook, arg)
		require.NoError(t, err)
		require.Equal(t, `{"id":7,"name":"moejs","active":true,"score":12.5}|id,name,active,score|undefined`, res.String())
		rt.ReleaseCallData()
	}

	var nilPtr *scalarBenchInput
	arg, err := rt.FromGo(nilPtr)
	require.NoError(t, err)
	res, err := rt.Call(hook, arg)
	require.NoError(t, err)
	require.Equal(t, "null", res.String())
	rt.ReleaseCallData()

	// json.Number field must produce a JS number, not a string.
	numArg, err := rt.FromGo(struct {
		Num json.Number `json:"num"`
	}{Num: "42.5"})
	require.NoError(t, err)
	res, err = rt.Call(hook, numArg)
	require.NoError(t, err)
	require.Equal(t, `{"num":42.5}|num|number`, res.String())
	rt.ReleaseCallData()

	// float32(0.1) must preserve encoding/json decimal representation (0.1).
	f32Arg, err := rt.FromGo(struct {
		F float32 `json:"f"`
	}{F: 0.1})
	require.NoError(t, err)
	res, err = rt.Call(hook, f32Arg)
	require.NoError(t, err)
	require.Equal(t, `{"f":0.1}|f|undefined`, res.String())
	rt.ReleaseCallData()

	// 48K Chinese chars under 160 KiB memory limit must not double-charge.
	docMod, err := moejs.Compile("len.js", `export function len(d) { return d.markdown.length; }`)
	require.NoError(t, err)
	lenHook := mustHook(t, docMod, "len")
	limitedRT := moejs.NewRuntime(moejs.Options{MemoryLimit: 160 << 10})
	require.NoError(t, limitedRT.Load(docMod))
	limitedRT.ReleaseCallData()
	bigDoc := documentInput{Title: "doc", Markdown: strings.Repeat("文", 48<<10)}
	docArg, err := limitedRT.FromGo(&bigDoc)
	require.NoError(t, err)
	lenRes, err := limitedRT.Call(lenHook, docArg)
	require.NoError(t, err)
	require.Equal(t, "49152", lenRes.String())
	require.Zero(t, limitedRT.Stats().MemoryLimitHits)
}
