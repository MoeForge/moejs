//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"bytes"
	"os"
)

// JITStats returns the JIT's counters so far (MOEJS_JIT_STATS), one
// "moejs-jit:" line each, or "" when the JIT or its counters are off. It
// exists only in a build with the JIT, for the test programs outside
// the engine package (v8bench, jitdiff, pluginbench); the default build's
// API does not have it.
func JITStats() string {
	if !jitCfg.on || !jitCfg.stats {
		return ""
	}
	var b bytes.Buffer
	jitWriteStats(&b)
	return b.String()
}

// JITPrintStats writes JITStats to stderr.
func JITPrintStats() {
	if s := JITStats(); s != "" {
		os.Stderr.WriteString(s)
	}
}
