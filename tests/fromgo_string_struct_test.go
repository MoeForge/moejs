package tests

import (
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

func BenchmarkFromGoDocument(b *testing.B) {
	for _, size := range []int{1024, 64 << 10, 1 << 20} {
		for _, unicode := range []bool{false, true} {
			b.Run(fmt.Sprintf("bytes=%d/unicode=%t", size, unicode), func(b *testing.B) {
				line := "# Document\n\nText with <html>, & links and \"quotes\".\n"
				if unicode {
					line = "# Document\n\n文档内容 \U0001f600 <html> & \"quotes\".\n"
				}
				in := documentInput{Title: "Document", Markdown: strings.Repeat(line, size/len(line))}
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
		arg, err := rt.FromGo(in)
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
