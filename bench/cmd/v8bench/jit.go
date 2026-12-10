//go:build moejs_jit && (amd64 || arm64)

package main

import "github.com/MoeForge/moejs/engine"

func init() { printJITStats = engine.JITPrintStats }
