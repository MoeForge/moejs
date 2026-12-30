package engine

import "unsafe"

// AsyncContextTracker propagates opaque host state across asynchronous
// jobs. Capture returns the current context at registration. Enter saves
// the previous context and installs the captured one. Exit restores the
// previous context. Calls to Enter and Exit nest and always pair, even
// when a job throws, is interrupted or panics. A job that never runs
// has no Enter or Exit. Methods must not panic or reenter the realm.
type AsyncContextTracker interface {
	Capture() any
	Enter(token any)
	Exit()
}

const (
	asyncCapturing = 1 << iota
	asyncEntered
)

// SetAsyncContextTracker installs t for new promise reactions, awaits,
// queued async generator requests, thenable jobs and microtasks. Passing
// nil disables capture. Existing jobs keep their original tracker.
func (r *Realm) SetAsyncContextTracker(t AsyncContextTracker) {
	if t == nil {
		if r.lazy != nil && r.lazy.jobs != nil {
			r.lazy.jobs.asyncTracker = nil
			r.lazy.jobs.asyncFlags &^= asyncCapturing
		}
		return
	}
	j := r.jobState()
	j.asyncTracker = &asyncTracker{t}
	j.asyncFlags |= asyncCapturing
}

type asyncTracker struct{ AsyncContextTracker }

func (r *Realm) asyncTracker() *asyncTracker {
	if lz := r.lazy; lz != nil && lz.jobs != nil {
		return lz.jobs.asyncTracker
	}
	return nil
}

type asyncContext struct {
	tracker *asyncTracker
	token   any
}

// trackedJob substitutes its own reaction in the pending list or queue.
// The original record can be embedded in a derived promise, or reused by
// the next await. Neither should keep this registration's token alive.
type trackedJob struct {
	re promiseReaction
	asyncContext
	target      *promiseReaction
	promise, fn *Object
}

func (r *Realm) trackJob(t *asyncTracker, re *promiseReaction, promise, fn *Object) *promiseReaction {
	x := &trackedJob{
		asyncContext: asyncContext{t, t.Capture()},
		target:       re,
		promise:      promise,
		fn:           fn,
	}
	r.chargeObject(unsafe.Sizeof(*x))
	x.re.reactor = x
	return &x.re
}

// enqueueNew captures jobs created directly in the queue. A reaction
// registered by performPromiseThen already captured its context there,
// so settlement uses enqueueReaction, even if tracking changed since.
func (r *Realm) enqueueNew(jb job) {
	if t := r.asyncTracker(); t != nil {
		jb.reaction = r.trackJob(t, jb.reaction, jb.promise, jb.fn)
		jb.promise, jb.fn = nil, nil
	}
	r.enqueue(jb)
}

func (x *trackedJob) promiseSettled(r *Realm, v Value, rejected bool) error {
	// Jobs drain serially, even when a callback reenters the realm.
	j := r.lazy.jobs
	j.asyncFlags |= asyncEntered
	x.tracker.Enter(x.token)
	defer func() {
		j.asyncFlags &^= asyncEntered
		x.tracker.Exit()
	}()
	return r.runJob(&job{reaction: x.target, promise: x.promise, fn: x.fn, arg: v, rejected: rejected})
}
