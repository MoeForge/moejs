//go:build moejs_jit && (amd64 || arm64) && !race

package engine

import "sync"

// A per-P cache avoids serializing independent realms at every native
// session. Pools contain only unused objects after release, and may be
// discarded at a GC without retaining values from completed calls.
var jitPools sync.Pool

func jitPoolTake() *jitPool {
	if p := jitPools.Get(); p != nil {
		return p.(*jitPool)
	}
	return nil
}
func jitPoolPut(p *jitPool) { jitPools.Put(p) }
