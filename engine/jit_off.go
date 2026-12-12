//go:build !(moejs_jit && (amd64 || arm64))

package engine

import "github.com/MoeForge/moejs/bytecode"

// jitBuilt reports whether the engine was built with the JIT:
// -tags moejs_jit on
// amd64 or arm64. Without it no JIT code is in the binary, and nothing in
// the interpreter tests for it at run time: every test of jitBuilt folds away,
// so run, callAt, callValue and enterFrame compile as they do without the
// tag (jit_offcheck.sh).
const jitBuilt = false

// The hooks the engine calls behind jitBuilt. They are never called
// without the JIT; they exist so that the code that names them compiles.

func jitClosureKind(*bytecode.Function, *funcMeta) FuncKind { return FuncBytecode }

func (r *Realm) jitCallOther(*FunctionData, Value, []Value) (Value, error) {
	panic("engine: no JIT in this build")
}

func (r *Realm) jitConstruct(*Object, *FunctionData, []Value, *Object) (Value, error) {
	panic("engine: no JIT in this build")
}

// jitRegExpSubject is never called without the JIT (jit_regexp.go).
func jitRegExpSubject(*reSubject, *String, *compiledRegExp) bool { return false }

// SetJIT reports false: the JIT is only in a build with -tags moejs_jit on
// amd64 or arm64.
func SetJIT(bool) bool { return false }

// JITEnabled reports false: this build has no JIT.
func JITEnabled() bool { return false }

func jitFreeze() {}
