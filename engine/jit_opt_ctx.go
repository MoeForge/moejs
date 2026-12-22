//go:build moejs_jit && (amd64 || arm64)

package engine

import "unsafe"

// jitDCtx is the D tier's part of the native context (jitCtx.d): the
// words its regions address through the context register (opt's Conv).
type jitDCtx struct {
	dstub   uintptr             // the D exit stub (opt Conv.ExitStub, jit_opt.go): every region exit jumps there
	denv    uintptr             // the running region's frame environment (opt Conv.Env): set at region entry, restored by Ret
	dscr    [jitDScratch]uint64 // the D tier's scratch words (opt Conv.Scratch)
	fuelCut int64               // unused fuel discarded by the D exit stub across this session
}

// jitDScratch is the number of the D tier's scratch words.
const jitDScratch = 24

// Offsets of the D tier's context words, as native code addresses them.
const (
	jitCtxD        = int32(unsafe.Offsetof(jitCtx{}.d))
	jitCtxDStub    = jitCtxD + int32(unsafe.Offsetof(jitDCtx{}.dstub))
	jitCtxDEnv     = jitCtxD + int32(unsafe.Offsetof(jitDCtx{}.denv))
	jitCtxDScr     = jitCtxD + int32(unsafe.Offsetof(jitDCtx{}.dscr))
	jitCtxDFuelCut = jitCtxD + int32(unsafe.Offsetof(jitDCtx{}.fuelCut))
)
