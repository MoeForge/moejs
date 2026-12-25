//go:build moejs_jit && (amd64 || arm64)

package engine

import "testing"

// BenchmarkJITMemoryLimit times steady-state loops with a 64 MiB budget.
// The first full run supplies the checksum before the short calls warm
// the template. intLoop uses the same arithmetic as BenchmarkCompute.
func BenchmarkJITMemoryLimit(b *testing.B) {
	for _, tc := range []struct {
		name string
		n    int
		src  string
	}{
		{"sum", 100000, `export function sum(n) {
			let s = 0;
			for (let i = 0; i < n; i++) s += i;
			return s;
		}`},
		{"intLoop", 1000000, `export function intLoop(n) {
			let s = 0;
			for (let i = 0; i < n; i++) s = (s + (i ^ (i >>> 3)) * 7) % 1000003;
			return s;
		}`},
		{"stencil", 131072, `
		const a = new Float64Array(131073);
		for (let i = 0; i < a.length; i++) a[i] = (i % 31) / 16;
		export function stencil(n) {
			let s = 0;
			for (let i = 128; i < n - 128; i++) {
				s += (a[i-128] + a[i+128] + a[i-1] + a[i+1]) * 0.25 - a[i];
			}
			return s;
		}`},
		{"property", 100000, `
		const point = {x: 0, y: 7};
		export function property(n) {
			let p = point;
			p.x = 0;
			for (let i = 0; i < n; i++) p.x = (p.x + p.y) & 65535;
			return p.x;
		}`},
	} {
		b.Run(tc.name, func(b *testing.B) {
			r, fn := benchModule(b, tc.src, tc.name)
			r.SetMemoryLimit(64 << 20)
			args := []Value{IntValue(tc.n)}
			want, err := r.Call(fn, Undefined(), args)
			if err != nil || !want.IsNumber() {
				b.Fatalf("initial call: %v, %v", want, err)
			}
			for range 20 {
				if _, err := r.Call(fn, Undefined(), []Value{IntValue(512)}); err != nil {
					b.Fatal(err)
				}
			}
			for range 4 {
				if got, err := r.Call(fn, Undefined(), args); err != nil || got != want {
					b.Fatalf("warmup: %v, %v, want %v", got, err, want)
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				if got, err := r.Call(fn, Undefined(), args); err != nil || got != want {
					b.Fatalf("got %v, %v, want %v", got, err, want)
				}
			}
		})
	}
}
