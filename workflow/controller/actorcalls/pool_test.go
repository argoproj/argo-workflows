package actorcalls

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
)

const actorImage = "my/agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func countCalls(rt *fake.Runtime, op fake.Op) int {
	n := 0
	for _, c := range rt.Calls() {
		if c.Op == op {
			n++
		}
	}
	return n
}

func newRuntime() *fake.Runtime {
	rt := fake.New()
	rt.AddNamespace("default")
	return rt
}

func ref(name string) actors.ActorRef {
	return actors.ActorRef{Namespace: "default", Name: name}
}

// testPool is a pool that records the workflows it queues, one per call
// that returned.
type testPool struct {
	*Pool
	mu     sync.Mutex
	queued []string
	// retried is what the pool said of the last call that returned.
	retried bool
}

func newTestPool(t *testing.T, rt actors.Runtime, clock *testingclock.FakeClock) *testPool {
	t.Helper()
	p := &testPool{}
	p.Pool = NewPool(logging.TestContext(t.Context()), rt, clock, func(key string, retried bool) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.queued = append(p.queued, key)
		p.retried = retried
	}, func(context.Context) {})
	t.Cleanup(func() { p.Stop() })
	return p
}

func (p *testPool) Queued() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.queued)
}

// waitReturned waits until n calls have returned, each queueing its
// workflow.
func (p *testPool) waitReturned(t *testing.T, n int) {
	t.Helper()
	require.Eventually(t, func() bool { return len(p.Queued()) >= n }, 10*time.Second, time.Millisecond)
	assert.Len(t, p.Queued(), n)
}

// The pool makes a call once, has the workflow queued when it returns,
// and hands its outcome to the one operation that asks for that call. An
// outcome asked for under another name is dropped, and the call asked for
// is made instead.
func TestActorPoolOutcomes(t *testing.T) {
	rt := newRuntime()
	pool := newTestPool(t, rt, testingclock.NewFakeClock(time.Now()))
	calls := NewCaller(pool.Pool, "default/wf")
	a := ref("a")
	start := actors.StartRequest{Actor: a, Image: actorImage}

	_, err := calls.Start("node-1", start)
	require.True(t, IsPending(err), err)
	assert.Equal(t, "the actor is starting", err.Error())
	assert.True(t, actors.IsTransient(err), "the node waits Pending")
	pool.waitReturned(t, 1)
	assert.Equal(t, []string{"default/wf"}, pool.Queued(), "the workflow is queued as the call returns")
	asked, answered := calls.Asked(a, "node-1", opStart)
	assert.True(t, asked)
	assert.True(t, answered)

	res, err := calls.Start("node-1", start)
	require.NoError(t, err)
	assert.True(t, res.Ready)
	assert.Equal(t, 1, countCalls(rt, fake.OpStart))
	asked, _ = calls.Asked(a, "node-1", opStart)
	assert.False(t, asked, "taken")

	_, err = calls.Start("node-1", start)
	assert.True(t, IsPending(err), "an outcome is taken once: asking again makes the call again")
	pool.waitReturned(t, 2)
	assert.Equal(t, 2, countCalls(rt, fake.OpStart))

	err = calls.Suspend("node-1", a)
	assert.True(t, IsPending(err), "the start's outcome is not the suspend's")
	pool.waitReturned(t, 3)
	require.NoError(t, calls.Suspend("node-1", a))
	_, err = calls.Start("node-1", start)
	assert.True(t, IsPending(err), "the second start's outcome was dropped for the suspend")
	pool.waitReturned(t, 4)

	_, err = calls.Start("node-2", start)
	assert.True(t, IsPending(err), "an outcome for another node is not this node's")
	pool.waitReturned(t, 5)
	assert.Equal(t, 4, countCalls(rt, fake.OpStart))
	status, err := rt.Status(t.Context(), a)
	require.NoError(t, err)
	assert.Equal(t, actors.StateRunning, status.State)
}

// An actor has one call out at a time: another call asked for it waits,
// without being queued, until that call's outcome is taken or dropped.
func TestActorPoolOneCallPerActor(t *testing.T) {
	inner := newRuntime()
	gated := fake.NewGated(inner)
	pool := newTestPool(t, gated, testingclock.NewFakeClock(time.Now()))
	calls := NewCaller(pool.Pool, "default/wf")
	a := ref("a")

	_, err := calls.Status("node-1", a)
	require.True(t, IsPending(err), err)
	require.Eventually(t, func() bool { return gated.Waiting.Load() == 1 }, 10*time.Second, time.Millisecond)
	err = calls.Delete("node-2", a)
	require.True(t, IsPending(err), err)
	assert.Equal(t, "waiting for an earlier actor runtime call for the actor to return", err.Error())
	asked, answered := calls.Asked(a, "node-1", OpStatus)
	assert.True(t, asked)
	assert.False(t, answered)
	asked, _ = calls.Asked(a, "node-1", SettleOps...)
	assert.False(t, asked, "the call out is not of these ops")
	asked, _ = calls.Asked(a, "node-2", opDelete)
	assert.False(t, asked, "not queued")

	gated.SetOpen(true)
	pool.waitReturned(t, 1)
	assert.Equal(t, []fake.Call{{Op: fake.OpStatus, Actor: a}}, inner.Calls())
	asked, _ = calls.Asked(a, "node-1", SettleOps...)
	assert.False(t, asked, "the outcome is not of these ops")
	asked, answered = calls.Asked(a, "node-1", OpStatus)
	assert.True(t, asked)
	assert.True(t, answered)
}

// A status call that finds the actor well does not have the workflow queued,
// unless another call waited for it: nothing else would have that one asked for
// again. One that finds the actor crashed or gone does.
func TestActorPoolStatusQueues(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*testing.T, *fake.Runtime, actors.ActorRef)
		waits  bool
		queued bool
	}{
		"well":                     {},
		"well, another call waits": {waits: true, queued: true},
		"crashed":                  {change: func(t *testing.T, rt *fake.Runtime, a actors.ActorRef) { require.NoError(t, rt.Crash(a, "OOMKilled")) }, queued: true},
		"gone":                     {change: func(t *testing.T, rt *fake.Runtime, a actors.ActorRef) { require.NoError(t, rt.Delete(t.Context(), a)) }, queued: true},
	} {
		t.Run(name, func(t *testing.T) {
			rt := newRuntime()
			a := ref("a")
			_, err := rt.Start(t.Context(), actors.StartRequest{Actor: a, Image: actorImage})
			require.NoError(t, err)
			if tc.change != nil {
				tc.change(t, rt, a)
			}
			gated := fake.NewGated(rt)
			pool := newTestPool(t, gated, testingclock.NewFakeClock(time.Now()))
			calls := NewCaller(pool.Pool, "default/wf")
			_, err = calls.Status("node", a)
			require.True(t, IsPending(err), err)
			if tc.waits {
				require.True(t, IsPending(calls.Suspend("node", a)))
			}
			gated.SetOpen(true)
			require.Eventually(t, func() bool {
				_, answered := calls.Asked(a, "node", OpStatus)
				return answered
			}, 10*time.Second, time.Millisecond)
			if tc.queued {
				pool.waitReturned(t, 1)
				return
			}
			// Once Stop returns, the goroutines have, so nothing is queued later.
			pool.Stop()
			assert.Empty(t, pool.Queued())
		})
	}
}

// The pool tells the controller apart a call that is made again for as long as
// it fails, which must wait, from one whose error is final.
func TestActorPoolRetried(t *testing.T) {
	transient := actors.Transient(errors.New("connection refused"))
	refused := errors.New("permission denied")
	a := ref("a")
	for name, tc := range map[string]struct {
		op   fake.Op
		call func(*Caller) error
		// final are the errors that are.
		final []error
		// again are the errors after which the call is made again.
		again []error
	}{
		"start": {fake.OpStart, func(c *Caller) error {
			_, err := c.Start("node", actors.StartRequest{Actor: a, Image: actorImage})
			return err
		}, []error{nil, refused, actors.ErrCrashed, actors.ErrNamespaceNotServed}, []error{transient}},
		"checkpoint": {fake.OpCheckpoint, func(c *Caller) error {
			_, _, err := c.Checkpoint("node", a)
			return err
		}, []error{nil, refused, actors.ErrNotFound}, []error{transient}},
		"revert": {fake.OpRevert, func(c *Caller) error {
			return c.Revert("node", actors.RevertRequest{Actor: a, Generation: 1})
		}, []error{refused, actors.ErrNotFound}, []error{transient}},
		"suspend": {fake.OpSuspend, func(c *Caller) error { return c.Suspend("node", a) },
			[]error{nil, actors.ErrNotFound, actors.ErrCrashed}, []error{transient, refused}},
		"status": {fake.OpStatus, func(c *Caller) error {
			_, err := c.Status("node", a)
			return err
		}, []error{actors.ErrNotFound, actors.ErrCrashed}, []error{transient, refused}},
		"delete": {fake.OpDelete, func(c *Caller) error { return c.Delete("node", a) },
			[]error{nil}, []error{transient, refused}},
	} {
		t.Run(name, func(t *testing.T) {
			check := func(fail error, want bool) {
				t.Helper()
				rt := newRuntime()
				_, err := rt.Start(t.Context(), actors.StartRequest{Actor: a, Image: actorImage})
				require.NoError(t, err)
				if fail != nil {
					rt.FailNext(tc.op, fail)
				}
				pool := newTestPool(t, rt, testingclock.NewFakeClock(time.Now()))
				require.True(t, IsPending(tc.call(NewCaller(pool.Pool, "default/wf"))))
				pool.waitReturned(t, 1)
				pool.Stop()
				assert.Equal(t, want, pool.retried, "%v", fail)
			}
			for _, err := range tc.final {
				check(err, false)
			}
			for _, err := range tc.again {
				check(err, true)
			}
		})
	}
}

// An outcome no operation takes, as the workflow is gone, is dropped once it
// is older than outcomeTTL.
func TestActorPoolDropsOldOutcomes(t *testing.T) {
	clock := testingclock.NewFakeClock(time.Now())
	pool := newTestPool(t, newRuntime(), clock)
	calls := NewCaller(pool.Pool, "default/wf")
	a := ref("a")
	kept := func() bool {
		_, answered := calls.Asked(a, "node", OpStatus)
		return answered
	}

	_, err := calls.Status("node", a)
	require.True(t, IsPending(err), err)
	pool.waitReturned(t, 1)
	clock.Step(outcomeTTL - time.Second)
	assert.True(t, kept(), "kept for outcomeTTL")
	clock.Step(time.Second)
	assert.False(t, kept(), "then dropped")
	_, err = calls.Status("node", a)
	assert.True(t, IsPending(err), "the call is made again")
}

// Stop returns the workflows whose calls it dropped, queued or in flight,
// each once, and queues none itself; one whose call had returned was queued
// then. No dropped call reaches the runtime, and no call asked for after
// Stop is queued.
func TestActorPoolStopReturnsDroppedCalls(t *testing.T) {
	inner := newRuntime()
	gated := fake.NewGated(inner)
	pool := newTestPool(t, gated, testingclock.NewFakeClock(time.Now()))
	ask := func(wf, actor string) error {
		_, err := NewCaller(pool.Pool, "default/"+wf).Status("node", ref(actor))
		return err
	}
	gated.SetOpen(true)
	require.True(t, IsPending(ask("returned", "returned")))
	pool.waitReturned(t, 1)
	gated.SetOpen(false)
	made := len(inner.Calls())
	for i := range FastCallWorkers {
		require.True(t, IsPending(ask(fmt.Sprintf("flight%d", i%2), fmt.Sprintf("flight%d", i))))
	}
	require.Eventually(t, func() bool { return gated.Waiting.Load() == FastCallWorkers+1 }, 10*time.Second, time.Millisecond)
	require.True(t, IsPending(ask("flight0", "queued0")))
	require.True(t, IsPending(ask("queued", "queued1")))

	assert.ElementsMatch(t, []string{"default/flight0", "default/flight1", "default/queued"}, pool.Stop())
	assert.Equal(t, []string{"default/returned"}, pool.Queued())
	assert.Len(t, inner.Calls(), made)
	assert.Empty(t, pool.Stop(), "stopping again drops nothing")

	err := ask("late", "late")
	require.ErrorIs(t, err, errStopped)
	assert.True(t, actors.IsTransient(err))
	assert.False(t, IsPending(err), "the workflow is not left waiting for a call")
	asked, _ := NewCaller(pool.Pool, "default/late").Asked(ref("late"), "node", OpStatus)
	assert.False(t, asked, "nothing is queued")
}

// A call that panics fails, with an error that is not retried, and leaves
// every goroutine of the pool running.
func TestActorPoolCallPanics(t *testing.T) {
	pool := newTestPool(t, fake.Panicking{Runtime: newRuntime()}, testingclock.NewFakeClock(time.Now()))
	var panics atomic.Int32
	pool.onPanic = func(context.Context) { panics.Add(1) }
	calls := NewCaller(pool.Pool, "default/wf")
	for i := range SlowCallWorkers + 1 {
		start := actors.StartRequest{Actor: ref(fmt.Sprintf("a%d", i)), Image: actorImage}
		_, err := calls.Start("node", start)
		require.True(t, IsPending(err), err)
		pool.waitReturned(t, i+1)
		_, err = calls.Start("node", start)
		require.EqualError(t, err, "the actor runtime call panicked: a bug in the runtime")
		assert.False(t, actors.IsTransient(err))
	}
	assert.Equal(t, int32(SlowCallWorkers+1), panics.Load(), "each is counted")
}

// slowGated gates only the calls of the pool's slow lane.
type slowGated struct{ *fake.Gated }

func (r slowGated) Revert(ctx context.Context, req actors.RevertRequest) error {
	return r.Runtime.Revert(ctx, req)
}

func (r slowGated) Delete(ctx context.Context, ref actors.ActorRef) error {
	return r.Runtime.Delete(ctx, ref)
}

func (r slowGated) Status(ctx context.Context, ref actors.ActorRef) (actors.Status, error) {
	return r.Runtime.Status(ctx, ref)
}

// Status, revert and delete calls are made while every goroutine for
// starts, suspends and checkpoints waits, as for a snapshot.
func TestActorPoolFastCallsPassSlowOnes(t *testing.T) {
	inner := newRuntime()
	gated := fake.NewGated(inner)
	pool := newTestPool(t, slowGated{gated}, testingclock.NewFakeClock(time.Now()))
	calls := NewCaller(pool.Pool, "default/wf")
	for i := range SlowCallWorkers + 1 {
		_, err := calls.Start("node", actors.StartRequest{Actor: ref(fmt.Sprintf("slow%d", i)), Image: actorImage})
		require.True(t, IsPending(err), err)
	}
	require.Eventually(t, func() bool { return gated.Waiting.Load() == SlowCallWorkers }, 10*time.Second, time.Millisecond)

	_, err := calls.Status("node", ref("fast"))
	require.True(t, IsPending(err), err)
	require.True(t, IsPending(calls.Revert("node", actors.RevertRequest{Actor: ref("fast-revert"), Generation: 1})))
	require.True(t, IsPending(calls.Delete("node", ref("fast-delete"))))
	pool.waitReturned(t, 3)
	_, err = calls.Status("node", ref("fast"))
	require.ErrorIs(t, err, actors.ErrNotFound)
	require.ErrorIs(t, calls.Revert("node", actors.RevertRequest{Actor: ref("fast-revert"), Generation: 1}), actors.ErrNotFound)
	require.NoError(t, calls.Delete("node", ref("fast-delete")))
	assert.Equal(t, int32(SlowCallWorkers), gated.Waiting.Load(), "one start still waits for a goroutine")
}

// Checkpoint returns the generation and whether it is stored, and a revert's
// outcome is for the generation it was asked for only.
func TestActorPoolCheckpointRevert(t *testing.T) {
	rt := newRuntime()
	pool := newTestPool(t, rt, testingclock.NewFakeClock(time.Now()))
	calls := NewCaller(pool.Pool, "default/wf")
	a := ref("a")
	_, err := rt.Start(t.Context(), actors.StartRequest{Actor: a, Image: actorImage})
	require.NoError(t, err)

	_, _, err = calls.Checkpoint("node", a)
	require.True(t, IsPending(err), err)
	assert.Equal(t, CheckpointMessage, err.Error())
	pool.waitReturned(t, 1)
	gen, stored, err := calls.Checkpoint("node", a)
	require.NoError(t, err)
	assert.Equal(t, int64(2), gen, "the created actor's snapshot is generation 1")
	assert.True(t, stored)

	require.True(t, IsPending(calls.Revert("node", actors.RevertRequest{Actor: a, Generation: 1})))
	pool.waitReturned(t, 2)
	err = calls.Revert("node", actors.RevertRequest{Actor: a, Generation: gen})
	assert.True(t, IsPending(err), "the outcome of the revert to generation 1 is not the one to generation 2")
	pool.waitReturned(t, 3)
	require.NoError(t, calls.Revert("node", actors.RevertRequest{Actor: a, Generation: gen}))
	assert.Equal(t, 2, countCalls(rt, fake.OpRevert))
}
