package eventloop_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/eventloop"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTaskTimeoutCallbacksAndJobs(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{"timer", `setTimeout(() => { for (;;) {} }, 0);`},
		{"immediate", `setImmediate(() => { for (;;) {} });`},
		{"microtask", `setTimeout(() => { queueMicrotask(() => { for (;;) {} }); }, 0);`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var onErrorCalled atomic.Bool
			e := newEnv(t, eventloop.Options{
				TaskTimeout: 40 * time.Millisecond,
				OnError: func(error) {
					onErrorCalled.Store(true)
				},
			})
			err := e.loop.Run(script(t, tc.src))
			var ie *moejs.InterruptedError
			require.ErrorAs(t, err, &ie)
			require.ErrorIs(t, err, eventloop.ErrTaskTimeout)
			assert.False(t, onErrorCalled.Load(), "timeout interrupt must not be routed to OnError")

			// Clearing the interrupt allows reusing the loop without a stale timeout firing.
			e.rt.ClearInterrupt()
			assert.Equal(t, []string{"recovered"}, e.run(t, `setTimeout(() => log("recovered"), 0);`))
		})
	}
}

func TestTaskTimeoutPostedTask(t *testing.T) {
	e := newEnv(t, eventloop.Options{TaskTimeout: 40 * time.Millisecond})
	require.NoError(t, e.loop.Start())
	spin, err := moejs.CompileScript("spin.js", `for (;;) {}`)
	require.NoError(t, err)
	started := make(chan struct{})
	require.True(t, e.loop.RunOnLoop(func(rt *moejs.Runtime) {
		close(started)
		_, _ = rt.RunScript(spin)
	}))
	<-started

	err = e.loop.Stop()
	var ie *moejs.InterruptedError
	require.ErrorAs(t, err, &ie)
	require.ErrorIs(t, err, eventloop.ErrTaskTimeout)

	e.rt.ClearInterrupt()
	assert.Equal(t, []string{"after"}, e.run(t, `setImmediate(() => log("after"));`))
}

func TestTaskTimeoutPerTaskBudgetDoesNotAccumulate(t *testing.T) {
	// Each callback sleeps 20ms while TaskTimeout is 100ms; 6 callbacks total 120ms > 100ms
	// and must all succeed because the budget resets per macrotask.
	e := newEnv(t, eventloop.Options{TaskTimeout: 100 * time.Millisecond})
	require.NoError(t, e.rt.SetGlobal("sleep20", moejs.NativeFunc(func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
		time.Sleep(20 * time.Millisecond)
		return moejs.Undefined(), nil
	})))
	got := e.run(t, `
for (let i = 0; i < 6; i++) {
	setImmediate(() => { sleep20(); log(i); });
}
`)
	assert.Equal(t, []string{"0", "1", "2", "3", "4", "5"}, got)
}

func TestTaskContext(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		e := newEnv(t, eventloop.Options{})
		require.Nil(t, e.loop.TaskContext())
		var sawCtx atomic.Bool
		require.NoError(t, e.rt.SetGlobal("checkCtx", moejs.NativeFunc(func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			if e.loop.TaskContext() != nil {
				sawCtx.Store(true)
			}
			return moejs.Undefined(), nil
		})))
		e.run(t, `setTimeout(checkCtx, 0); setImmediate(checkCtx);`)
		assert.False(t, sawCtx.Load())
	})

	t.Run("lifecycle and deadline", func(t *testing.T) {
		e := newEnv(t, eventloop.Options{TaskTimeout: 200 * time.Millisecond})
		require.Nil(t, e.loop.TaskContext())

		var captured []context.Context
		require.NoError(t, e.rt.SetGlobal("recordCtx", moejs.NativeFunc(func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			ctx := e.loop.TaskContext()
			require.NotNil(t, ctx)
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			remaining := time.Until(deadline)
			require.Greater(t, remaining, time.Duration(0))
			require.LessOrEqual(t, remaining, 250*time.Millisecond)
			captured = append(captured, ctx)
			e.add(args[0].String())
			return moejs.Undefined(), nil
		})))

		err := e.loop.Run(func(rt *moejs.Runtime) error {
			// Run's own fn is outside any callback or posted task.
			assert.Nil(t, e.loop.TaskContext())
			require.True(t, e.loop.RunOnLoop(func(*moejs.Runtime) {
				ctx := e.loop.TaskContext()
				require.NotNil(t, ctx)
				_, ok := ctx.Deadline()
				require.True(t, ok)
				captured = append(captured, ctx)
				e.add("posted")
			}))
			return script(t, `
setTimeout(() => recordCtx("timer"), 0);
setImmediate(() => recordCtx("immediate"));
`)(rt)
		})
		require.NoError(t, err)
		require.Nil(t, e.loop.TaskContext())
		assert.ElementsMatch(t, []string{"posted", "timer", "immediate"}, e.log())
		require.Len(t, captured, 3)
		for _, ctx := range captured {
			assert.ErrorIs(t, ctx.Err(), context.Canceled, "task context must be canceled when its task finishes")
		}
	})

	t.Run("host function observes timeout via TaskContext", func(t *testing.T) {
		e := newEnv(t, eventloop.Options{TaskTimeout: 40 * time.Millisecond})
		var hostCtxErr error
		require.NoError(t, e.rt.SetGlobal("waitCtx", moejs.NativeFunc(func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			ctx := e.loop.TaskContext()
			require.NotNil(t, ctx)
			<-ctx.Done()
			hostCtxErr = ctx.Err()
			return moejs.Undefined(), nil
		})))
		err := e.loop.Run(script(t, `setImmediate(() => { waitCtx(); for (;;) {} });`))
		var ie *moejs.InterruptedError
		require.ErrorAs(t, err, &ie)
		require.ErrorIs(t, err, eventloop.ErrTaskTimeout)
		assert.ErrorIs(t, hostCtxErr, context.DeadlineExceeded)
	})
}

func TestOnStop(t *testing.T) {
	t.Run("clean stop", func(t *testing.T) {
		var called atomic.Bool
		var gotErr error
		e := newEnv(t, eventloop.Options{
			OnStop: func(err error) {
				gotErr = err
				called.Store(true)
			},
		})
		require.NoError(t, e.loop.Start())
		err := e.loop.Stop()
		require.NoError(t, err)
		assert.True(t, called.Load(), "OnStop must finish before Stop returns")
		assert.NoError(t, gotErr)
	})

	t.Run("uncaught error", func(t *testing.T) {
		done := make(chan error, 1)
		e := newEnv(t, eventloop.Options{
			OnStop: func(err error) {
				done <- err
			},
		})
		require.NoError(t, e.loop.Start())
		boom, err := moejs.CompileScript("boom.js", `setImmediate(() => { throw new Error("boom"); });`)
		require.NoError(t, err)
		require.True(t, e.loop.RunOnLoop(func(rt *moejs.Runtime) {
			_, _ = rt.RunScript(boom)
		}))

		select {
		case onStopErr := <-done:
			require.Error(t, onStopErr)
			assert.Contains(t, onStopErr.Error(), "boom")
			stopErr := e.loop.Stop()
			assert.Equal(t, onStopErr, stopErr)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for OnStop")
		}
	})

	t.Run("task timeout", func(t *testing.T) {
		done := make(chan error, 1)
		e := newEnv(t, eventloop.Options{
			TaskTimeout: 40 * time.Millisecond,
			OnStop: func(err error) {
				done <- err
			},
		})
		require.NoError(t, e.loop.Start())
		spin, err := moejs.CompileScript("spin.js", `setImmediate(() => { for (;;) {} });`)
		require.NoError(t, err)
		require.True(t, e.loop.RunOnLoop(func(rt *moejs.Runtime) {
			_, _ = rt.RunScript(spin)
		}))

		select {
		case onStopErr := <-done:
			var ie *moejs.InterruptedError
			require.ErrorAs(t, onStopErr, &ie)
			require.ErrorIs(t, onStopErr, eventloop.ErrTaskTimeout)
			assert.Equal(t, onStopErr, e.loop.Stop())
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for OnStop")
		}
	})

	t.Run("terminate", func(t *testing.T) {
		var called atomic.Bool
		var gotErr error
		e := newEnv(t, eventloop.Options{
			OnStop: func(err error) {
				gotErr = err
				called.Store(true)
			},
		})
		require.NoError(t, e.loop.Start())
		e.loop.Terminate()
		assert.True(t, called.Load(), "OnStop must finish before Terminate returns")
		assert.ErrorIs(t, gotErr, eventloop.ErrTerminated)
		assert.ErrorIs(t, e.loop.Stop(), eventloop.ErrTerminated)
	})
}

// TestTaskTimeoutNotMaskedByHostError checks that a normal error returned by a
// host function or posted task right after TaskTimeout fires cannot mask
// ErrTaskTimeout, trigger OnError, or leave a stale interrupt after ClearInterrupt.
func TestTaskTimeoutNotMaskedByHostError(t *testing.T) {
	for _, withOnError := range []bool{false, true} {
		name := "noOnError"
		if withOnError {
			name = "withOnError"
		}
		t.Run("callback/"+name, func(t *testing.T) {
			var onErrorCalled atomic.Bool
			opts := eventloop.Options{TaskTimeout: 30 * time.Millisecond}
			if withOnError {
				opts.OnError = func(error) { onErrorCalled.Store(true) }
			}
			e := newEnv(t, opts)
			require.NoError(t, e.rt.SetGlobal("failAfterTimeout", moejs.NativeFunc(func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
				ctx := e.loop.TaskContext()
				require.NotNil(t, ctx)
				<-ctx.Done()
				return moejs.Undefined(), errors.New("host failed after timeout")
			})))
			err := e.loop.Run(script(t, `setImmediate(() => { failAfterTimeout(); });`))
			var ie *moejs.InterruptedError
			require.ErrorAs(t, err, &ie)
			require.ErrorIs(t, err, eventloop.ErrTaskTimeout)
			assert.False(t, onErrorCalled.Load(), "timed-out task must not invoke OnError")

			e.rt.ClearInterrupt()
			assert.NoError(t, e.rt.Realm().CheckInterrupt())
			assert.Equal(t, []string{"ok"}, e.run(t, `setImmediate(() => log("ok"));`))
		})

		t.Run("posted/"+name, func(t *testing.T) {
			var onErrorCalled atomic.Bool
			opts := eventloop.Options{TaskTimeout: 30 * time.Millisecond}
			if withOnError {
				opts.OnError = func(error) { onErrorCalled.Store(true) }
			}
			e := newEnv(t, opts)
			require.True(t, eventloop.Post(e.loop, func(*moejs.Runtime) error {
				ctx := e.loop.TaskContext()
				require.NotNil(t, ctx)
				<-ctx.Done()
				return errors.New("posted task error after timeout")
			}))
			err := e.loop.Run(nil)
			var ie *moejs.InterruptedError
			require.ErrorAs(t, err, &ie)
			require.ErrorIs(t, err, eventloop.ErrTaskTimeout)
			assert.False(t, onErrorCalled.Load(), "timed-out posted task must not invoke OnError")

			e.rt.ClearInterrupt()
			assert.NoError(t, e.rt.Realm().CheckInterrupt())
			assert.Equal(t, []string{"ok"}, e.run(t, `setImmediate(() => log("ok"));`))
		})
	}
}

// TestOnStopConcurrentTerminate checks that Terminate racing while OnStop is
// running cannot cause Stop() and OnStop to observe different final errors,
// and that Terminate waits for OnStop to finish.
func TestOnStopConcurrentTerminate(t *testing.T) {
	t.Run("clean stop", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		var onStopErr error
		var onStopDone atomic.Bool
		e := newEnv(t, eventloop.Options{
			OnStop: func(err error) {
				onStopErr = err
				close(entered)
				<-release
				onStopDone.Store(true)
			},
		})
		require.NoError(t, e.loop.Start())

		stopRes := make(chan error, 1)
		go func() { stopRes <- e.loop.Stop() }()

		<-entered
		termDone := make(chan struct{})
		go func() {
			e.loop.Terminate()
			close(termDone)
		}()

		// Give Terminate time to acquire l.mu and set l.terminated before releasing OnStop.
		time.Sleep(15 * time.Millisecond)
		select {
		case <-termDone:
			t.Fatal("Terminate returned before OnStop finished")
		default:
		}
		close(release)

		<-termDone
		assert.True(t, onStopDone.Load())
		stopErr := <-stopRes
		assert.NoError(t, onStopErr)
		assert.Equal(t, onStopErr, stopErr)
		assert.ErrorIs(t, e.loop.Start(), eventloop.ErrTerminated)
	})

	t.Run("uncaught error", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		var onStopErr error
		e := newEnv(t, eventloop.Options{
			OnStop: func(err error) {
				onStopErr = err
				close(entered)
				<-release
			},
		})
		require.NoError(t, e.loop.Start())
		boom, err := moejs.CompileScript("boom.js", `setImmediate(() => { throw new Error("boom"); });`)
		require.NoError(t, err)
		require.True(t, e.loop.RunOnLoop(func(rt *moejs.Runtime) {
			_, _ = rt.RunScript(boom)
		}))

		<-entered
		termDone := make(chan struct{})
		go func() {
			e.loop.Terminate()
			close(termDone)
		}()
		time.Sleep(15 * time.Millisecond)
		close(release)
		<-termDone

		require.Error(t, onStopErr)
		assert.Contains(t, onStopErr.Error(), "boom")
		assert.Equal(t, onStopErr, e.loop.Stop())
	})
}

// TestTaskContextSingleTimerAndReuse verifies single-timer lockstep
// cancellation, lazy context caching, post-fire TaskContext(), and timer reuse
// across many tasks without stale-generation misfires.
func TestTaskContextSingleTimerAndReuse(t *testing.T) {
	t.Run("lockstep and same instance", func(t *testing.T) {
		e := newEnv(t, eventloop.Options{TaskTimeout: 30 * time.Millisecond})
		var sameCtx, interruptedAtDone bool
		require.NoError(t, e.rt.SetGlobal("checkLockstep", moejs.NativeFunc(func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			c1 := e.loop.TaskContext()
			c2 := e.loop.TaskContext()
			sameCtx = (c1 == c2)
			<-c1.Done()
			interruptedAtDone = e.rt.Realm().Interrupted()
			return moejs.Undefined(), nil
		})))
		err := e.loop.Run(script(t, `setImmediate(() => { checkLockstep(); });`))
		var ie *moejs.InterruptedError
		require.ErrorAs(t, err, &ie)
		require.ErrorIs(t, err, eventloop.ErrTaskTimeout)
		assert.True(t, sameCtx, "repeated TaskContext calls in one task must return the same context")
		assert.True(t, interruptedAtDone, "runtime interrupt must already be set when TaskContext.Done closes")
	})

	t.Run("late TaskContext after timeout fired", func(t *testing.T) {
		e := newEnv(t, eventloop.Options{TaskTimeout: 20 * time.Millisecond})
		var lateErr error
		require.NoError(t, e.rt.SetGlobal("sleepThenReadCtx", moejs.NativeFunc(func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			time.Sleep(50 * time.Millisecond)
			ctx := e.loop.TaskContext()
			require.NotNil(t, ctx)
			select {
			case <-ctx.Done():
				lateErr = ctx.Err()
			default:
				t.Error("expected late TaskContext to already be done")
			}
			return moejs.Undefined(), nil
		})))
		err := e.loop.Run(script(t, `setImmediate(() => { sleepThenReadCtx(); });`))
		require.ErrorIs(t, err, eventloop.ErrTaskTimeout)
		assert.ErrorIs(t, lateErr, context.DeadlineExceeded)
	})

	t.Run("timer reuse without stale misfires", func(t *testing.T) {
		e := newEnv(t, eventloop.Options{TaskTimeout: 30 * time.Millisecond})
		require.NoError(t, e.rt.SetGlobal("touchCtx", moejs.NativeFunc(func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			ctx := e.loop.TaskContext()
			require.NotNil(t, ctx)
			require.NoError(t, ctx.Err())
			return moejs.Undefined(), nil
		})))
		got := e.run(t, `
let n = 0;
function step() {
	if (n % 5 === 0) touchCtx();
	if (++n < 200) setImmediate(step);
	else log(String(n));
}
setImmediate(step);
`)
		assert.Equal(t, []string{"200"}, got)

		// Trigger a timeout, clear it, and run 50 more tasks to ensure no stale firing.
		err := e.loop.Run(script(t, `setImmediate(() => { for (;;) {} });`))
		require.ErrorIs(t, err, eventloop.ErrTaskTimeout)
		e.rt.ClearInterrupt()
		got = e.run(t, `
let m = 0;
function step2() {
	if (++m < 50) setImmediate(step2);
	else log("after:" + m);
}
setImmediate(step2);
`)
		assert.Equal(t, []string{"200", "after:50"}, got)
	})
}

func TestTaskTimeoutPanicCleanup(t *testing.T) {
	e := newEnv(t, eventloop.Options{TaskTimeout: 30 * time.Millisecond})
	require.True(t, e.loop.RunOnLoop(func(*moejs.Runtime) {
		require.NotNil(t, e.loop.TaskContext())
		panic("boom")
	}))
	assert.PanicsWithValue(t, "boom", func() {
		_ = e.loop.Run(nil)
	})
	assert.Nil(t, e.loop.TaskContext())
	// Wait past TaskTimeout to prove the timer was stopped on panic unwind.
	time.Sleep(50 * time.Millisecond)
	assert.NoError(t, e.rt.Realm().CheckInterrupt())
	assert.Equal(t, []string{"recovered"}, e.run(t, `setImmediate(() => log("recovered"));`))
}
