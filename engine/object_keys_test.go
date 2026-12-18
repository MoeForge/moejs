package engine

import (
	"slices"
	"testing"
)

func TestObjectAppendOwnPropertyKeys(t *testing.T) {
	r := NewRealm()
	runScriptsIn(t, r, `
		const sym = Symbol("s");
		globalThis.obj = { b: 1, 2: "two", a: 2, 0: "zero", [sym]: 3 };
		globalThis.arr = [10, 20];
	`)
	obj := jsGlobal(t, r, "obj").AsObject()
	want := obj.OwnPropertyKeys()

	prefix := StringKey(r.InternGoString("keep"))
	buf := make([]PropertyKey, 1, 16)
	buf[0] = prefix
	got := obj.AppendOwnPropertyKeys(buf)
	if len(got) != 1+len(want) {
		t.Fatalf("len(got) = %d, want %d", len(got), 1+len(want))
	}
	if got[0] != prefix {
		t.Fatalf("prefix overwritten: got %v, want %v", got[0], prefix)
	}
	if !slices.Equal(got[1:], want) {
		t.Fatalf("keys = %v, want %v", got[1:], want)
	}
	if cap(got) != 16 {
		t.Fatalf("unexpected reallocation: cap = %d, want 16", cap(got))
	}

	arr := jsGlobal(t, r, "arr").AsObject()
	if gotArr, wantArr := arr.AppendOwnPropertyKeys(nil), arr.OwnPropertyKeys(); !slices.Equal(gotArr, wantArr) {
		t.Fatalf("array keys = %v, want %v", gotArr, wantArr)
	}
}
