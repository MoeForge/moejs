//go:build moejs_jit

package engine

import "github.com/MoeForge/moejs/internal/jit/opt"

// The D tier on arm64: opt emits arm64 code. jitOptArch is the switch
// that turns it off on an architecture (no region made, no exit stub
// built, as with MOEJS_JIT_OPT=0).
const (
	jitOptTarget = opt.ARM64
	jitOptArch   = true
)
