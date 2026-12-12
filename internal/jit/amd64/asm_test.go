package amd64

import (
	"bytes"
	"testing"
)

// TestPrototypeBytes checks a few encodings against a reference
// assembler's objdump listing.
func TestPrototypeBytes(t *testing.T) {
	cases := []struct {
		name string
		emit func(a *Asm)
		want []byte
	}{
		{"mov -0x30(%r12),%rbx", func(a *Asm) { a.Load(S64, BX, M(R12, -0x30)) }, []byte{0x49, 0x8b, 0x5c, 0x24, 0xd0}},
		{"cmpq $0x2,-0x28(%r12)", func(a *Asm) { a.AluMI(S64, AluCmp, M(R12, -0x28), 2) }, []byte{0x49, 0x83, 0x7c, 0x24, 0xd8, 0x02}},
		{"test %rbx,%rbx", func(a *Asm) { a.TestRR(S64, BX, BX) }, []byte{0x48, 0x85, 0xdb}},
		{"mov (%rbx),%rax", func(a *Asm) { a.Load(S64, AX, M(BX, 0)) }, []byte{0x48, 0x8b, 0x03}},
		{"movabs $0x3ff0000000000000,%rdx", func(a *Asm) { a.MovImm64(DX, 0x3ff0000000000000) }, []byte{0x48, 0xba, 0, 0, 0, 0, 0, 0, 0xf0, 0x3f}},
		{"movq %rdx,%xmm1", func(a *Asm) { a.MovqXR(1, DX) }, []byte{0x66, 0x48, 0x0f, 0x6e, 0xca}},
		{"addsd %xmm1,%xmm0", func(a *Asm) { a.Addsd(0, 1) }, []byte{0xf2, 0x0f, 0x58, 0xc1}},
		{"movsd %xmm0,0x18(%rax)", func(a *Asm) { a.MovsdStore(M(AX, 0x18), 0) }, []byte{0xf2, 0x0f, 0x11, 0x40, 0x18}},
		{"sub %r11,%r12", func(a *Asm) { a.AluRR(S64, AluSub, R12, R11) }, []byte{0x4d, 0x29, 0xdc}},
		{"jmp *%r10", func(a *Asm) { a.JmpR(R10) }, []byte{0x41, 0xff, 0xe2}},
		{"movq $0x1,0x28(%r13)", func(a *Asm) { a.StoreImm(S64, M(R13, 0x28), 1) }, []byte{0x49, 0xc7, 0x45, 0x28, 0x01, 0, 0, 0}},
		{"jmp *0x48(%r13)", func(a *Asm) { a.JmpM(M(R13, 0x48)) }, []byte{0x41, 0xff, 0x65, 0x48}},
		{"mov %r12,%rax", func(a *Asm) { a.MovRR(S64, AX, R12) }, []byte{0x4c, 0x89, 0xe0}},
		{"sub 0x10(%r13),%rax", func(a *Asm) { a.AluRM(S64, AluSub, AX, M(R13, 0x10)) }, []byte{0x49, 0x2b, 0x45, 0x10}},
	}
	for _, c := range cases {
		a := New()
		c.emit(a)
		got, err := a.Finish()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, c.want) {
			t.Errorf("%s: got % x, want % x", c.name, got, c.want)
		}
	}
}

func TestLabels(t *testing.T) {
	a := New()
	fwd := a.NewLabel()
	back := a.NewLabel()
	a.Bind(back)
	a.Jcc(CcE, fwd) // 6 bytes at 0
	a.Jmp(back)     // 5 bytes at 6
	a.Bind(fwd)
	lea := a.NewLabel()
	a.LeaLabel(AX, lea) // 7 bytes at 11
	a.Bind(lea)
	got, err := a.Finish()
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{0x0f, 0x84, 5, 0, 0, 0, 0xe9, 0xf5, 0xff, 0xff, 0xff, 0x48, 0x8d, 0x05, 0, 0, 0, 0}
	if !bytes.Equal(got, want) {
		t.Errorf("got % x\nwant % x", got, want)
	}
	if a.Offset(fwd) != 11 || a.Offset(lea) != 18 {
		t.Errorf("offsets %d %d", a.Offset(fwd), a.Offset(lea))
	}
}

func TestShortRange(t *testing.T) {
	a := New()
	l := a.NewLabel()
	a.Jmp8(l)
	a.Nops(200)
	a.Bind(l)
	if _, err := a.Finish(); err != ErrRange {
		t.Fatalf("err = %v, want ErrRange", err)
	}
}

func TestUnbound(t *testing.T) {
	a := New()
	a.Jmp(a.NewLabel())
	if _, err := a.Finish(); err == nil {
		t.Fatal("no error for an unbound label")
	}
}
