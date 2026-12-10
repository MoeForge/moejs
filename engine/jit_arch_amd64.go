//go:build moejs_jit

package engine

import "github.com/MoeForge/moejs/internal/jit/amd64"

// jitNewMasm returns the macro-assembler templates emit through on this
// architecture (masm.Frame = R12, masm.Ctx = R13; jit_amd64.s).
func jitNewMasm() *amd64.MAsm { return amd64.NewMasm() }
