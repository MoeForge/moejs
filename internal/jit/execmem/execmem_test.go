package execmem

import (
	"errors"
	"runtime"
	"testing"
)

func supported() bool {
	if !jitTag {
		return false
	}
	switch runtime.GOOS {
	case "linux", "darwin", "freebsd", "windows":
		return runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64"
	}
	return false
}

func TestAvailable(t *testing.T) {
	if Available() != supported() {
		t.Fatalf("Available() = %v on %s/%s (err %v)", Available(), runtime.GOOS, runtime.GOARCH, availableErr())
	}
	if !supported() {
		_, err := Alloc([]byte{1})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("Alloc on an unsupported platform: %v", err)
		}
	}
}

func TestAllocFree(t *testing.T) {
	if !Available() {
		t.Skip("no executable memory")
	}
	before := ReadStats()
	code := make([]byte, 5000)
	for i := range code {
		code[i] = byte(i)
	}
	b, err := Alloc(code)
	if err != nil {
		t.Fatal(err)
	}
	if b.Len() != len(code) || b.Size()%pageSize() != 0 || b.Size() < len(code) {
		t.Fatalf("Len %d Size %d", b.Len(), b.Size())
	}
	got := b.Code()
	for i := range code {
		if got[i] != code[i] {
			t.Fatalf("byte %d = %d", i, got[i])
		}
	}
	if !b.Contains(b.Addr()) || b.Contains(b.Addr()+uintptr(b.Len())) {
		t.Fatal("Contains")
	}
	mid := ReadStats()
	if mid.InUse-before.InUse != int64(b.Size()) || mid.Allocs != before.Allocs+1 {
		t.Fatalf("stats %+v -> %+v", before, mid)
	}
	if err := b.Free(); err != nil {
		t.Fatal(err)
	}
	if err := b.Free(); err != ErrFreed {
		t.Fatalf("second Free: %v", err)
	}
	after := ReadStats()
	if after.InUse != before.InUse || after.Frees != before.Frees+1 {
		t.Fatalf("stats %+v -> %+v", mid, after)
	}
}

func TestLimit(t *testing.T) {
	if !Available() {
		t.Skip("no executable memory")
	}
	old := SetLimit(ReadStats().InUse + int64(pageSize()))
	defer SetLimit(old)
	b, err := Alloc(make([]byte, 10))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Alloc(make([]byte, 10)); err != ErrLimit {
		t.Fatalf("over the limit: %v", err)
	}
	b.Free()
	b2, err := Alloc(make([]byte, 10))
	if err != nil {
		t.Fatalf("after Free: %v", err)
	}
	b2.Free()
}

func TestAllocFuncAddr(t *testing.T) {
	if !Available() {
		t.Skip("no executable memory")
	}
	var seen uintptr
	b, err := AllocFunc(16, func(rw []byte, addr uintptr) { seen = addr; rw[0] = 0xAA })
	if err != nil {
		t.Fatal(err)
	}
	defer b.Free()
	if seen != b.Addr() || b.Code()[0] != 0xAA {
		t.Fatalf("addr %#x vs %#x", seen, b.Addr())
	}
}
