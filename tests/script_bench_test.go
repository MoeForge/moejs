package tests

import (
	"testing"

	"github.com/MoeForge/moejs"
)

const classicSource = `var total = 0; for (var i = 0; i < 10; i++) total += i; total`

func BenchmarkCompileScript(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if _, err := moejs.CompileScript("classic.js", classicSource); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRunScript(b *testing.B) {
	s, err := moejs.CompileScript("classic.js", classicSource)
	if err != nil {
		b.Fatal(err)
	}
	rt := moejs.NewRuntime(moejs.Options{})
	b.ReportAllocs()
	for b.Loop() {
		v, err := rt.RunScript(s)
		if err != nil || v != moejs.Int(45) {
			b.Fatalf("RunScript returned %v, %v", v, err)
		}
	}
}
