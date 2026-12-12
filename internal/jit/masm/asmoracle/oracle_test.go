package asmoracle

import (
	"bytes"
	"testing"
)

// TestOracleSanity checks that the oracle returns real bytes, so a broken
// pipeline cannot pass every encoder case by comparing empty slices.
func TestOracleSanity(t *testing.T) {
	as := Find(t, "amd64")
	got, err := Assemble(as, t.TempDir(), ".intel_syntax noprefix", []string{"mov rax, rbx", "nop", ""})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got[0], []byte{0x48, 0x89, 0xd8}) || !bytes.Equal(got[1], []byte{0x90}) || len(got[2]) != 0 {
		t.Fatalf("oracle bytes % x / % x / % x", got[0], got[1], got[2])
	}
	if _, err := Assemble(as, t.TempDir(), ".intel_syntax noprefix", []string{"not an instruction"}); err == nil {
		t.Fatal("no error for bad source")
	}
}

func TestOracleSanityArm64(t *testing.T) {
	as := Find(t, "arm64")
	got, err := Assemble(as, t.TempDir(), "", []string{"mov x0, #1", "ret"})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got[0], []byte{0x20, 0x00, 0x80, 0xd2}) || !bytes.Equal(got[1], []byte{0xc0, 0x03, 0x5f, 0xd6}) {
		t.Fatalf("oracle bytes % x / % x", got[0], got[1])
	}
}
