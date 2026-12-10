//go:build moejs_jit && (amd64 || arm64) && race

package engine

import "sync"

// sync.Pool randomly drops Puts under the race detector. Keep a bounded
// free list in this build so allocation-counting tests remain deterministic.
var jitPools struct {
	mu   sync.Mutex
	free []*jitPool
}

func jitPoolTake() *jitPool {
	jitPools.mu.Lock()
	defer jitPools.mu.Unlock()
	if n := len(jitPools.free); n > 0 {
		p := jitPools.free[n-1]
		jitPools.free[n-1] = nil
		jitPools.free = jitPools.free[:n-1]
		return p
	}
	return nil
}
func jitPoolPut(p *jitPool) {
	jitPools.mu.Lock()
	if len(jitPools.free) < 64 {
		jitPools.free = append(jitPools.free, p)
	}
	jitPools.mu.Unlock()
}
