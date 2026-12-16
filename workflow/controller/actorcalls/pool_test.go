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

	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
)

const actorImage = "my/agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// testClock is a clock that moves only when told to. The pool reads it
// from its goroutines.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *testClock { return &testClock{t: time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)} }

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func unavailableErr() error {
	return actors.Unavailable(errors.New("rpc error: code = DeadlineExceeded desc = no answer from Agent Substrate within 10s"))
}

func countCalls(rt *fake.Runtime, op fake.Op) int {
	n := 0
	for _, c := range rt.Calls() {
		if c.Op == op {
			n++
		}
	}
	return n
}

// gatedRuntime is a runtime whose Status calls wait until its gate is
// open, so a test decides when the pool's calls are made.
type gatedRuntime struct {
	actors.Runtime
	mu   sync.Mutex
	gate chan struct{}
	// waiting counts the calls that have reached the gate.
	waiting atomic.Int32
}

func newGatedRuntime(rt actors.Runtime) *gatedRuntime {
	return &gatedRuntime{Runtime: rt, gate: make(chan struct{})}
}

// setOpen opens or closes the gate.
func (r *gatedRuntime) setOpen(open bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	select {
	case <-r.gate:
		if !open {
			r.gate = make(chan struct{})
		}
	default:
		if open {
			close(r.gate)
		}
	}
}

func (r *gatedRuntime) Status(ctx context.Context, ref actors.ActorRef) (actors.Status, error) {
	r.waiting.Add(1)
	r.mu.Lock()
	gate := r.gate
	r.mu.Unlock()
	select {
	case <-gate:
	case <-ctx.Done():
		return actors.Status{}, ctx.Err()
	}
	return r.Runtime.Status(ctx, ref)
}

// newTestActorPool is a pool calling rt, with the breaker of a 10s
// callTimeout on clock, that records the workflows it queues.
func newTestActorPool(t *testing.T, rt actors.Runtime, clock *testClock) (*Pool, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var queued []string
	pool := NewPool(logging.TestContext(t.Context()), rt, NewBreaker(10*time.Second), clock.now, func(key string) {
		mu.Lock()
		defer mu.Unlock()
		queued = append(queued, key)
	})
	t.Cleanup(func() { pool.Stop() })
	return pool, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(queued)
	}
}

// waitPoolIdle waits until every call of pool has returned.
func waitPoolIdle(t *testing.T, pool *Pool) {
	t.Helper()
	require.Eventually(t, func() bool { return pool.Outstanding() == 0 }, 10*time.Second, time.Millisecond)
}

// The pool makes a call once, queues the workflow at once when it returns,
// and hands its outcome to the one operation that asks for that call. An
// outcome asked for under another name is dropped, and the call asked for
// is made instead.
func TestActorPoolOutcomes(t *testing.T) {
	rt := fake.New()
	rt.AddNamespace("default", "argo-default")
	pool, queued := newTestActorPool(t, rt, newTestClock())
	calls := NewCaller(pool, "default/wf")
	ref := actors.ActorRef{Namespace: "default", Scope: "argo-default", Name: "a"}
	start := actors.StartRequest{Actor: ref, Image: actorImage}

	_, err := calls.Start("node-1", start)
	require.True(t, IsPending(err), err)
	assert.Equal(t, "the actor is starting", err.Error())
	assert.True(t, actors.IsTransient(err), "the node waits Pending")
	waitPoolIdle(t, pool)
	assert.Equal(t, []string{"default/wf"}, queued(), "the workflow is queued as the call returns")

	res, err := calls.Start("node-1", start)
	require.NoError(t, err)
	assert.True(t, res.Ready)
	assert.Equal(t, 1, countCalls(rt, fake.OpStart))

	_, err = calls.Start("node-1", start)
	assert.True(t, IsPending(err), "an outcome is taken once: asking again makes the call again")
	waitPoolIdle(t, pool)
	assert.Equal(t, 2, countCalls(rt, fake.OpStart))

	err = calls.Suspend("node-1", ref)
	assert.True(t, IsPending(err), "the start's outcome is not the suspend's")
	waitPoolIdle(t, pool)
	require.NoError(t, calls.Suspend("node-1", ref))
	_, err = calls.Start("node-1", start)
	assert.True(t, IsPending(err), "the second start's outcome was dropped for the suspend")
	waitPoolIdle(t, pool)

	_, err = calls.Start("node-2", start)
	assert.True(t, IsPending(err), "an outcome for another node is not this node's")
	waitPoolIdle(t, pool)
	assert.Equal(t, 4, countCalls(rt, fake.OpStart))
	status, err := rt.Status(t.Context(), ref)
	require.NoError(t, err)
	assert.Equal(t, actors.StateRunning, status.State)
}

// While the breaker is open the pool queues no call and makes none of those
// already queued, which return its error; once the window ends one call
// goes through as the probe, and its answer closes it.
func TestActorPoolBreaker(t *testing.T) {
	clock := newTestClock()
	inner := fake.New()
	inner.AddNamespace("default", "argo-default")
	gated := newGatedRuntime(inner)
	pool, _ := newTestActorPool(t, gated, clock)
	calls := NewCaller(pool, "default/wf")
	ref := func(i int) actors.ActorRef {
		return actors.ActorRef{Namespace: "default", Scope: "argo-default", Name: fmt.Sprintf("a%d", i)}
	}

	// Every goroutine takes a call, and one more is queued behind them.
	for i := range PoolSize + 1 {
		_, err := calls.Status("node", ref(i))
		require.True(t, IsPending(err), err)
	}
	require.Eventually(t, func() bool { return gated.waiting.Load() == PoolSize }, 10*time.Second, time.Millisecond, "every goroutine's call is at the gate")
	pool.mu.Lock()
	require.Len(t, pool.queue, 1)
	pool.mu.Unlock()
	pool.breaker.Record(false, unavailableErr(), clock.now())
	gated.setOpen(true)
	waitPoolIdle(t, pool)
	assert.Len(t, inner.Calls(), PoolSize, "the queued call is not made")
	_, err := calls.Status("node", ref(PoolSize))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not calling the actor runtime for now")

	_, err = calls.Status("node", ref(0))
	require.ErrorIs(t, err, actors.ErrNotFound, "the calls out before it opened answer")
	_, err = calls.Status("node", ref(0))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not calling the actor runtime for now", "none is queued while it is open")
	assert.Len(t, inner.Calls(), PoolSize)

	clock.advance(30 * time.Second)
	_, err = calls.Status("node", ref(0))
	require.True(t, IsPending(err), "the probe")
	_, err = calls.Status("node", ref(1))
	require.Error(t, err)
	assert.False(t, IsPending(err), "one probe at a time")
	waitPoolIdle(t, pool)
	_, err = calls.Status("node", ref(0))
	require.ErrorIs(t, err, actors.ErrNotFound, "Agent Substrate answered")
	_, err = calls.Status("node", ref(1))
	assert.True(t, IsPending(err), "the probe's answer closed it")
}

// An outcome no operation takes, as the workflow is gone, is dropped once it
// is older than outcomeTTL, when another call is asked for.
func TestActorPoolDropsOldOutcomes(t *testing.T) {
	clock := newTestClock()
	rt := fake.New()
	rt.AddNamespace("default", "argo-default")
	pool, _ := newTestActorPool(t, rt, clock)
	calls := NewCaller(pool, "default/wf")
	a := actors.ActorRef{Namespace: "default", Scope: "argo-default", Name: "a"}
	b := actors.ActorRef{Namespace: "default", Scope: "argo-default", Name: "b"}
	kept := func() bool {
		_, answered := calls.Asked(a, "node", OpStatus)
		return answered
	}
	ask := func() {
		_, _ = calls.Status("node", b)
		waitPoolIdle(t, pool)
	}

	_, err := calls.Status("node", a)
	require.True(t, IsPending(err), err)
	waitPoolIdle(t, pool)
	clock.advance(outcomeTTL)
	ask()
	assert.True(t, kept(), "kept for outcomeTTL")
	clock.advance(time.Minute)
	ask()
	assert.False(t, kept(), "then dropped")
}

// Stop returns the workflows whose calls it dropped, queued or in flight,
// each once, and queues none itself; one whose call had returned was queued
// then. No dropped call reaches the runtime.
func TestActorPoolStopReturnsDroppedCalls(t *testing.T) {
	inner := fake.New()
	inner.AddNamespace("default", "argo-default")
	gated := newGatedRuntime(inner)
	pool, queued := newTestActorPool(t, gated, newTestClock())
	ask := func(wf, actor string) {
		_, err := NewCaller(pool, "default/"+wf).Status("node", actors.ActorRef{Namespace: "default", Scope: "argo-default", Name: actor})
		require.True(t, IsPending(err), err)
	}
	gated.setOpen(true)
	ask("returned", "returned")
	waitPoolIdle(t, pool)
	gated.setOpen(false)
	made := len(inner.Calls())
	for i := range PoolSize {
		ask(fmt.Sprintf("flight%d", i%2), fmt.Sprintf("flight%d", i))
	}
	require.Eventually(t, func() bool { return gated.waiting.Load() == PoolSize+1 }, 10*time.Second, time.Millisecond)
	ask("flight0", "queued0")
	ask("queued", "queued1")

	assert.ElementsMatch(t, []string{"default/flight0", "default/flight1", "default/queued"}, pool.Stop())
	assert.Equal(t, []string{"default/returned"}, queued())
	assert.Len(t, inner.Calls(), made)
	assert.Empty(t, pool.Stop(), "stopping again drops nothing")
}
