package engine

// funcJIT is the kind of a bytecode closure whose calls go to the JIT.
// It exists in every build so
// that the engine's kind tests can name it behind jitBuilt, a constant:
// without the moejs_jit tag (jit_off.go) no closure has it and those tests
// fold away, so the default build compiles as it did. With the tag and
// the JIT on (the default; MOEJS_JIT=0 or SetJIT(false) turns it off),
// newClosure gives it to the closures of the templates the JIT
// can compile instead of FuncBytecode, so that callValue, callAt and Call
// send their calls to their default arm, callOther, where the JIT takes
// them (jitCallOther): run, callAt, callValue and enterFrame are not
// changed. Everything else treats it as FuncBytecode (isBytecode, Kind).
const funcJIT FuncKind = FuncProxy + 1

// isBytecode reports whether fd is a bytecode closure: FuncBytecode, or
// funcJIT in a build with the JIT. Without the JIT the if folds away before
// the inliner counts it, so its callers cost what they did.
func (fd *FunctionData) isBytecode() bool {
	if jitBuilt {
		return fd.kind == FuncBytecode || fd.kind == funcJIT
	}
	return fd.kind == FuncBytecode
}
