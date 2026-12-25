//go:build moejs_jit && (amd64 || arm64)

package engine

import "testing"

// BenchmarkJITPluginOps runs 100 operations per call after warming up
// the entry and callback. The keys come from Object.keys, as in a copy
// of the enumerable properties of a schema.
func BenchmarkJITPluginOps(b *testing.B) {
	for _, tc := range []struct{ name, body string }{
		{"Store", "obj[key] = i; sum += obj.name"},
		{"Add", "const out = {}; out[key] = i; sum += out.name"},
		{"IndexOf", "sum += drop.indexOf(key)"},
		{"Keys", "sum += Object.keys(obj).length"},
		{"Map", "sum += one.map(inc)[0]"},
		{"MapFour", "sum += many.map(inc)[0]"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			r, fn := benchModule(b, `
function inc(x) { return x + 1 }
const obj = { name: 1, type: 2, id: 3 };
const key = Object.keys(obj)[0];
const drop = ["$schema", "$id", "examples"], one = [1], many = [1,2,3,4];
export function run() {
  let sum = 0;
  for (let i = 0; i < 100; i++) { `+tc.body+` }
  return sum;
}`, "run")
			run := func() {
				if v, err := r.Call(fn, Undefined(), nil); err != nil || !v.IsNumber() {
					b.Fatal(v, err)
				}
			}
			for range 1100 {
				run()
			}
			b.ReportAllocs()
			for b.Loop() {
				run()
			}
		})
	}
}
