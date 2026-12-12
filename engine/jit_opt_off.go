//go:build !(moejs_jit && (amd64 || arm64))

package engine

// jitProtoKeepShape is the JIT's (jit_opt.go). Without the JIT it is
// read only behind jitBuilt, so materializePrototype compiles as without
// the tag.
const jitProtoKeepShape = false
