//go:build moejs_jit && (amd64 || arm64)

package engine

// The JIT's conventions, which the engine's JIT files and internal/jit/opt
// refer to by number:
//
//  1. Build tags. The engine's JIT files carry moejs_jit and the
//     architecture; jit_off.go, the complement, keeps the engine building
//     on every target with no JIT code.
//  2. Run-time switches: read once per process from the environment
//     (jit_state.go). Only a tag-on build reads them.
//  3. Code is per template. Compiled code belongs to a funcMeta, which every
//     realm running the template shares. Nothing realm-specific is baked
//     into code: the inline-cache table, the realm, its intrinsics and
//     epochs are loaded through the session context, and the cache table
//     can move at any exit.
//  4. Frames. JS registers are 16-byte Values (pointer word at +0, bits at
//     +8) in an array on the goroutine stack. Register i of the current
//     frame is at base + 16*i, with base in a fixed machine register; a
//     second fixed register holds the session context. Frames follow the
//     interpreter's overlapping call windows (bytecode.CallOverlap).
//  5. Native code never calls Go. Every slow path exits to the session
//     loop, through a returning trampoline. No assembly writes SP by hand.
//  6. Heap pointer stores test the runtime's write-barrier flag and leave
//     native code while it is set, so that Go performs the store with its
//     barrier (the buffered barrier of jit_wb.go makes the stores that
//     overwrite no pointer natively). Allocation takes objects from a pool
//     that Go refills.
//  7. Fuel is counted at function entry and on back edges, so that a
//     stop-the-world or an interrupt is never held up for long.
//  8. Baseline pc map. Baseline code keeps a pc-to-native-offset table for
//     every pc that is a branch target, an exception handler or a resume
//     point. D regions side-exit by storing every live unboxed value back
//     into its frame slot as a boxed Value and jumping to the baseline
//     offset of the exit pc, so D needs no deoptimization of its own.
//  9. Feedback for D. internal/jit/opt defines the interfaces it consumes
//     (the bytecode function, observed operand kinds per pc, the baseline
//     pc map) and the region it produces; the engine implements them
//     (jit_opt.go, jit_opt_fb.go).
