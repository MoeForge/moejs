package opt

import (
	"testing"
	"unsafe"

	"github.com/MoeForge/moejs/bytecode"
)

// TestPolySentinels: CalleePoly is the address of a zero
// *bytecode.Function, so a conversion of Site.Callee to that type is
// valid for checkptr (-race) whatever the site saw; ShapePoly is a
// word-aligned block of its own. inlineTargets converted Site.Callee
// before comparing it with CalleePoly, and CalleePoly was a one-byte
// marker: every polymorphic call site stopped a -race process.
func TestPolySentinels(t *testing.T) {
	if ShapePoly == CalleePoly {
		t.Fatal("ShapePoly and CalleePoly are one pointer")
	}
	if uintptr(CalleePoly)%unsafe.Alignof(bytecode.Function{}) != 0 || uintptr(ShapePoly)%8 != 0 {
		t.Fatalf("misaligned sentinels: CalleePoly %#x, ShapePoly %#x", uintptr(CalleePoly), uintptr(ShapePoly))
	}
	fn := (*bytecode.Function)(CalleePoly) // checkptr checks this conversion under -race
	if len(fn.Code) != 0 || len(fn.Consts) != 0 || fn.NumRegs != 0 {
		t.Fatal("CalleePoly is not a zero Function")
	}
}
