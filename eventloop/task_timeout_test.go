package eventloop_test

import (
	"context"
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
