//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/internal/jit/masm"
	"github.com/MoeForge/moejs/internal/jit/masm/arch"
)

// Count reads of the shared slot, including implicit loads in comparisons
// and code emitted out of line by Finish.
type jitEntryReads struct {
	masm.Assembler
	slot            masm.Addr
	loads, compares int
}

func (a *jitEntryReads) Load(sz masm.Size, dst masm.Reg, m masm.Addr) {
	if m == a.slot && sz == masm.W64 {
		a.loads++
	}
	a.Assembler.Load(sz, dst, m)
}

func (a *jitEntryReads) BranchCmpMemImm(c masm.Cond, sz masm.Size, m masm.Addr, imm int64, l masm.Label) {
	if m == a.slot {
		a.compares++
	}
	a.Assembler.BranchCmpMemImm(c, sz, m, imm, l)
}

func TestJITEntrySingleLoad(t *testing.T) {
	for _, target := range []string{"amd64", "arm64"} {
		check := func(name string, slot masm.Addr, emit func(*Lower)) {
			t.Run(target+"/"+name, func(t *testing.T) {
				asm, err := arch.New(target)
				if err != nil {
					t.Fatal(err)
				}
				a := &jitEntryReads{Assembler: asm, slot: slot}
				emit(&Lower{A: a, Code: &bytecode.Function{NumRegs: 4}, code: &jitCode{}})
				if _, err := a.Finish(); err != nil {
					t.Fatal(err)
				}
				if a.loads != 1 || a.compares != 0 {
					t.Fatalf("entry slot: %d loads, %d memory comparisons, want one load only", a.loads, a.compares)
				}
			})
		}
		for _, jump := range []bool{false, true} {
			name := "fallthrough"
			if jump {
				name = "jump"
			}
			check(name, masm.Mem(masm.R0, 0), func(L *Lower) {
				L.code.d = &jitD{slot: make([]uintptr, 1)}
				in := L.A.NewLabel()
				jitEmitRegionCheck(L, 0, in, jump)
				L.A.Bind(in)
				L.A.Ret()
			})
		}
		check("new", masm.Mem(masm.R2, jitEntryPath[2]), func(L *Lower) {
			L.w = bytecode.EncodeABC(bytecode.New, 0, 2, bytecode.CallOverlap)
			jcNew(L)
		})
	}
}

// Exercise the baseline's header check in separate realms sharing one
// compiled loop. Clearing the slot cannot revoke a jump already in flight.
func TestJITRegionCheckConcurrent(t *testing.T) {
	jitFreeze()
	if !jitCfg.on || !jitCfg.opt || jitDStubAddr == 0 {
		t.Skip("needs the D tier")
	}
	saved, fast := jitCfg.threshold, jitOptFast
	defer func() { jitCfg.threshold, jitOptFast = saved, fast }()
	jitCfg.threshold, jitOptFast = 0, true

	script := verifyScript(t, `function sum(n) {
		var s = 0;
		for (var i = 0; i < n; i++) s += i;
		return s;
	} sum`)
	const workers = 4
	var realms [workers]*Realm
	var sums [workers]Value
	var reg *jitRegion
	for i := range workers {
		r := NewRealm()
		fn, err := r.RunScript(script)
		if err != nil {
			t.Fatal(err)
		}
		v, err := r.Call(fn, Undefined(), []Value{IntValue(256)})
		if err != nil || v != IntValue(256*255/2) {
			t.Fatalf("warmup: got %v, %v", v, err)
		}
		c := jitFuncOf(fn.AsObject().funcData().meta).code.Load()
		if c == nil || c.d == nil || len(c.d.hdrs) != 1 {
			t.Fatal("expected baseline code with one loop")
		}
		live := c.d.regionAt(0)
		if live == nil {
			t.Fatal("no live loop region")
		}
		if i == 0 {
			reg = live
		} else if live != reg {
			t.Fatal("realms do not share the region")
		}
		realms[i], sums[i] = r, fn
	}
	// Do not let a fuel exit compile a replacement while the slot is empty.
	reg.d.try[reg.hi] = jitOptTries
	slot := &reg.d.slot[reg.hi]
	start := make(chan struct{})
	var wg sync.WaitGroup
	var active atomic.Int32
	active.Store(workers)
	for i := range workers {
		wg.Go(func() {
			defer active.Add(-1)
			<-start
			for k := range 2000 {
				n := 8 + (k+i)%8
				v, err := realms[i].Call(sums[i], Undefined(), []Value{IntValue(n)})
				if err != nil || v != IntValue(n*(n-1)/2) {
					t.Errorf("sum(%d): got %v, %v", n, v, err)
					return
				}
			}
		})
	}
	close(start)
	for active.Load() != 0 {
		for range 128 {
			atomic.StoreUintptr(slot, 0)
			atomic.StoreUintptr(slot, reg.entry)
		}
		runtime.Gosched()
	}
	wg.Wait()
}
