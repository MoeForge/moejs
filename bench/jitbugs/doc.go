// Package jitbugs holds regression tests for bugs found in the JIT (and a
// few in the interpreter that the JIT's differential tests exposed), with stable test names. The tests that run JavaScript run it under
// the interpreter and under the JIT in child processes, as bench/jitdiff
// does; the build tests compile packages for other targets.
//
//	go test -tags moejs_jit ./jitbugs/
package jitbugs
