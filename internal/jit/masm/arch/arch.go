// Package arch selects the masm implementation for an architecture.
package arch

import (
	"fmt"
	"runtime"

	"github.com/MoeForge/moejs/internal/jit/amd64"
	"github.com/MoeForge/moejs/internal/jit/arm64"
	"github.com/MoeForge/moejs/internal/jit/masm"
)

// New returns a macro-assembler emitting code for goarch ("amd64" or
// "arm64"). It works on every host: code for another architecture can be
// generated (and inspected), just not run.
func New(goarch string) (masm.Assembler, error) {
	switch goarch {
	case "amd64":
		return amd64.NewMasm(), nil
	case "arm64":
		return arm64.NewMasm(), nil
	}
	return nil, fmt.Errorf("masm: no backend for %s", goarch)
}

// Native returns the macro-assembler for runtime.GOARCH, or an error where
// the JIT has no backend.
func Native() (masm.Assembler, error) { return New(runtime.GOARCH) }

// Supported reports whether goarch has a backend.
func Supported(goarch string) bool {
	switch goarch {
	case "amd64", "arm64":
		return true
	}
	return false
}
