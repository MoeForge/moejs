//go:build moejs_jit

package engine

import "github.com/MoeForge/moejs/internal/jit/opt"

// The D tier on amd64: opt emits for this architecture, and regions run
// (jitOptArch).
const (
	jitOptTarget = opt.AMD64
	jitOptArch   = true
)
