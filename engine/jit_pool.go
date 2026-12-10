//go:build moejs_jit && (amd64 || arm64)

package engine

import "unsafe"

// The allocation pool (convention 6): plain objects Go makes ahead of
// time, which the allocation templates (jit_ops_alloc.go) and the D
// tier's allocation sites take from native code by bumping ctx.poolIdx or
// ctx.pool2Idx. It has two parts of the same size: object4s (ctx.pool,
// internal/jit/opt Conv.PoolSlots, which the D tier takes) and object2s
// (ctx.pool2, which only the templates take, for an object of room 1 or
// 2: run makes those an object2 too, NewObjectCap, and an object4 would
// spend 32 more bytes of the heap on each). Each object is of class
// Object, flags extensible only, no shape yet, slots of length 0 over the
// Values after its header. Native code never clears a pool slot (that
// would be a heap pointer store, which needs the barrier), so an object it
// took stays reachable from the pool until Go refills the slot, by which
// time the frame holds it, or forgets it when the session ends
// (jitPool.release): the pool holds the objects of at most one session.
//
// The pool is off in a realm with a memory limit (ctx.memLim): Go charges
// every object as it makes it, which a refill made ahead of the takes is
// not. Everything that takes from it tests ctx.memLim first.
//
// Only the sessions of code with an allocation template take a pool
// (jitCode.allocs), at their first entry, and fill it again when a
// template found either part empty and left through its ExitOp
// (jitCtx.poolEmpty); the objects a session did not take go back with the
// pool to the next one, of any realm (the template that takes an object
// gives it its realm's shape).

// jitPoolSize is the number of objects each part of a pool holds.
const jitPoolSize = 64

type jitPool struct {
	objs   [jitPoolSize]*Object // object4s
	objs2  [jitPoolSize]*Object // object2s
	taken  uint64               // the object4s taken, from the start (all of a new pool)
	taken2 uint64               // the object2s taken
}

// jitPoolGet takes a pool cached by the Go scheduler, or a new one.
func jitPoolGet() *jitPool {
	if p := jitPoolTake(); p != nil {
		return p
	}
	return &jitPool{taken: jitPoolSize, taken2: jitPoolSize}
}

// release gives the pool back for another session once its session took
// the first n of its object4s and n2 of its object2s: it forgets them
// (Go's store, with its barrier), which the next refill replaces.
func (p *jitPool) release(n, n2 uint64) {
	clear(p.objs[:n])
	clear(p.objs2[:n2])
	p.taken, p.taken2 = n, n2
	jitPoolPut(p)
}

// refill makes new objects for the taken slots and points ctx at the pool.
func (p *jitPool) refill(ctx *jitCtx) {
	for i := range p.taken {
		x := &object4{}
		x.slots = x.buf[:0]
		p.objs[i] = initObject(&x.Object, ClassObject, nil)
	}
	for i := range p.taken2 {
		x := &object2{}
		x.slots = x.buf[:0]
		p.objs2[i] = initObject(&x.Object, ClassObject, nil)
	}
	p.taken, p.taken2 = 0, 0
	ctx.pool = uintptr(unsafe.Pointer(&p.objs[0]))
	ctx.poolIdx, ctx.poolLen = 0, jitPoolSize
	ctx.pool2 = uintptr(unsafe.Pointer(&p.objs2[0]))
	ctx.pool2Idx, ctx.pool2Len = 0, jitPoolSize
}
