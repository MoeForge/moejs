//go:build moejs_jit && (amd64 || arm64)

package jitdiff

import "github.com/MoeForge/moejs/engine"

// In a build with the JIT, the transcripts carry its counters
// (engine.JITStats: empty unless the JIT is on and MOEJS_JIT_STATS=1), so a
// run shows that the JIT compiled what it ran.
func init() { JITStats = engine.JITStats }
