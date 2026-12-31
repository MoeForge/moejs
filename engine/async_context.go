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

// SetAsyncContextTracker installs t for new promise reactions, awaits,
// thenable jobs and microtasks. Passing nil disables capture. Existing
// jobs keep their original tracker.
func (r *Realm) SetAsyncContextTracker(t AsyncContextTracker) {
	if t != nil {
		r.jobState().asyncTracker = &asyncTracker{t}
	} else if r.asyncTracker() != nil {
		r.lazy.jobs.asyncTracker = nil
	}
}

type asyncTracker struct{ AsyncContextTracker }

func (r *Realm) asyncTracker() *asyncTracker {
	if lz := r.lazy; lz != nil && lz.jobs != nil {
		return lz.jobs.asyncTracker
	}
	return nil
}

// trackedJob substitutes its own reaction in the pending list or queue.
// The original record can be embedded in a derived promise, or reused by
// the next await. Neither should keep this registration's token alive.
type trackedJob struct {
	re          promiseReaction
	tracker     *asyncTracker
	token       any
	target      *promiseReaction
	promise, fn *Object
}

func (r *Realm) trackJob(t *asyncTracker, re *promiseReaction, promise, fn *Object) *promiseReaction {
	x := &trackedJob{
		tracker: t,
		token:   t.Capture(),
		target:  re,
		promise: promise,
		fn:      fn,
	}
	r.chargeObject(unsafe.Sizeof(*x))
	x.re.reactor = x
	return &x.re
}

// enqueueNew captures jobs created directly in the queue. A reaction
// registered by performPromiseThen already captured its context there,
// so settlement uses enqueue, even if tracking changed since.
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
	j.asyncEntered = true
	x.tracker.Enter(x.token)
	defer func() {
		j.asyncEntered = false
		x.tracker.Exit()
	}()
	return r.runJob(&job{reaction: x.target, promise: x.promise, fn: x.fn, arg: v, rejected: rejected})
}
