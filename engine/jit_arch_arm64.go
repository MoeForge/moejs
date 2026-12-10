//go:build moejs_jit

package engine

import "github.com/MoeForge/moejs/internal/jit/arm64"

// jitNewMasm returns the macro-assembler templates emit through on this
// architecture (masm.Frame = X19, masm.Ctx = X20; jit_arm64.s).
func jitNewMasm() *arm64.MAsm { return arm64.NewMasm() }
