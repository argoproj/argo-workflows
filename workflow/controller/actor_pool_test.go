package controller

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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kwait "k8s.io/apimachinery/pkg/util/wait"
	k8stesting "k8s.io/client-go/testing"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
	wfutil "github.com/argoproj/argo-workflows/v4/workflow/util"
)

// actorPoolSubmitted counts the calls the controller's actor pool was asked
// to make.
func actorPoolSubmitted(controller *WorkflowController) int {
	pool := controller.actorRuntime.currentPool()
	if pool == nil {
		return 0
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.submitted
}

// waitActorPool waits until every call the controller's actor pool was asked
// to make has returned.
func waitActorPool(t *testing.T, controller *WorkflowController) {
	t.Helper()
	pool := controller.actorRuntime.currentPool()
	if pool == nil {
		return
	}
	require.Eventually(t, func() bool {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		for _, c := range pool.calls {
			if !c.done {
				return false
			}
		}
		return true
	}, 10*time.Second, time.Millisecond, "the actor pool's calls return")
}

// gatedRuntime is a runtime whose calls to Agent Substrate, every call but
// Agent, wait until its gate is open, so a test decides when the actor pool's
// calls are made.
type gatedRuntime struct {
	actors.Runtime
	mu   sync.Mutex
	gate chan struct{}
	// waiting counts the calls that have reached the gate, and atGate
	// those waiting there now.
	waiting atomic.Int32
	atGate  atomic.Int32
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

func (r *gatedRuntime) pass(ctx context.Context) error {
	r.waiting.Add(1)
	r.atGate.Add(1)
	defer r.atGate.Add(-1)
	r.mu.Lock()
	gate := r.gate
	r.mu.Unlock()
	select {
	case <-gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *gatedRuntime) Start(ctx context.Context, req actors.StartRequest) (actors.StartResult, error) {
	if err := r.pass(ctx); err != nil {
		return actors.StartResult{}, err
	}
	return r.Runtime.Start(ctx, req)
}

func (r *gatedRuntime) Suspend(ctx context.Context, ref actors.ActorRef) error {
	if err := r.pass(ctx); err != nil {
		return err
	}
	return r.Runtime.Suspend(ctx, ref)
}

func (r *gatedRuntime) Checkpoint(ctx context.Context, ref actors.ActorRef) (int64, bool, error) {
	if err := r.pass(ctx); err != nil {
		return 0, false, err
	}
	return r.Runtime.Checkpoint(ctx, ref)
}

func (r *gatedRuntime) Revert(ctx context.Context, req actors.RevertRequest) error {
	if err := r.pass(ctx); err != nil {
		return err
	}
	return r.Runtime.Revert(ctx, req)
}

func (r *gatedRuntime) Delete(ctx context.Context, ref actors.ActorRef) error {
	if err := r.pass(ctx); err != nil {
		return err
	}
	return r.Runtime.Delete(ctx, ref)
}

func (r *gatedRuntime) Status(ctx context.Context, ref actors.ActorRef) (actors.Status, error) {
	if err := r.pass(ctx); err != nil {
		return actors.Status{}, err
	}
	return r.Runtime.Status(ctx, ref)
}

// blockingRuntime is a runtime whose calls to Agent Substrate, every call
// but Agent, block until release is closed, as calls to a slow Agent
// Substrate do.
type blockingRuntime struct {
	actors.Runtime
	release chan struct{}
	// calls counts the calls made, including those still blocked.
	calls atomic.Int32
}

func newBlockingRuntime(rt actors.Runtime) *blockingRuntime {
	return &blockingRuntime{Runtime: rt, release: make(chan struct{})}
}

func (r *blockingRuntime) block(ctx context.Context) error {
	r.calls.Add(1)
	select {
	case <-r.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *blockingRuntime) Start(ctx context.Context, req actors.StartRequest) (actors.StartResult, error) {
	if err := r.block(ctx); err != nil {
		return actors.StartResult{}, err
	}
	return r.Runtime.Start(ctx, req)
}

func (r *blockingRuntime) Suspend(ctx context.Context, ref actors.ActorRef) error {
	if err := r.block(ctx); err != nil {
		return err
	}
	return r.Runtime.Suspend(ctx, ref)
}

func (r *blockingRuntime) Checkpoint(ctx context.Context, ref actors.ActorRef) (int64, bool, error) {
	if err := r.block(ctx); err != nil {
		return 0, false, err
	}
	return r.Runtime.Checkpoint(ctx, ref)
}

func (r *blockingRuntime) Revert(ctx context.Context, req actors.RevertRequest) error {
	if err := r.block(ctx); err != nil {
		return err
	}
	return r.Runtime.Revert(ctx, req)
}

func (r *blockingRuntime) Delete(ctx context.Context, ref actors.ActorRef) error {
	if err := r.block(ctx); err != nil {
		return err
	}
	return r.Runtime.Delete(ctx, ref)
}

func (r *blockingRuntime) Status(ctx context.Context, ref actors.ActorRef) (actors.Status, error) {
	if err := r.block(ctx); err != nil {
		return actors.Status{}, err
	}
	return r.Runtime.Status(ctx, ref)
}

// polledActorWorkflow is a Running workflow, named name, whose one actor
// step has its task out, so each operation polls its actor for a crash.
func polledActorWorkflow(name string) *wfv1.Workflow {
	now := time.Now().UTC().Format(time.RFC3339)
	return wfv1.MustUnmarshalWorkflow(`
metadata:
  name: ` + name + `
  namespace: default
  uid: ` + name + `-uid
spec:
  entrypoint: main
  templates:
  - name: main
    actor:
      image: ` + actorImage + `
      command: [sleep, "3600"]
status:
  phase: Running
  startedAt: "` + now + `"
  nodes:
    ` + name + `:
      id: ` + name + `
      name: ` + name + `
      displayName: ` + name + `
      type: Actor
      templateName: main
      phase: Running
      startedAt: "` + now + `"
      actorTask:
        actorName: ` + name + `-actor
        dispatchedAt: "` + now + `"
  actors:
  - name: ` + name + `-actor
    scope: argo-default
    state: Running
    stepCount: 1
    lastNodeID: ` + name + `
`)
}

// Workflows with actor steps waiting on a slow Agent Substrate never hold
// every workflow worker: with as many such workflows as workers, a workflow
// without actor steps is still reconciled at once.
func TestActorCallsDoNotHoldWorkflowWorkers(t *testing.T) {
	const workers = 2
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, polledActorWorkflow("a1"), polledActorWorkflow("a2"), defaultServiceAccount)
	defer cancel()
	inner := fake.New()
	inner.AddNamespace("default", "argo-default")
	rt := newBlockingRuntime(inner)
	controller.SetActorRuntime(ctx, rt, ActorSettings{crashPollInterval: time.Nanosecond})
	defer close(rt.release)

	workerCtx, stopWorkers := context.WithCancel(ctx)
	defer stopWorkers()
	for range workers {
		go kwait.UntilWithContext(workerCtx, controller.runWorker, time.Second)
	}
	// The informer queued both actor workflows when it listed them; each
	// operation calls Agent Substrate, which does not answer.
	require.Eventually(t, func() bool { return rt.calls.Load() >= workers }, 10*time.Second, 10*time.Millisecond, "both actor workflows call Agent Substrate")

	pods := wfv1.MustUnmarshalWorkflow(`
metadata:
  name: pods
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    container:
      image: argoproj/argosay:v2
`)
	// The operation writes through the typed client, and the informer, which
	// queues it, lists through the dynamic one.
	_, err := controller.wfclientset.ArgoprojV1alpha1().Workflows("default").Create(ctx, pods, metav1.CreateOptions{})
	require.NoError(t, err)
	un, err := wfutil.ToUnstructured(pods)
	require.NoError(t, err)
	_, err = controller.dynamicInterface.Resource(wfv1.SchemeGroupVersion.WithResource(workflow.WorkflowPlural)).Namespace("default").Create(ctx, un, metav1.CreateOptions{})
	require.NoError(t, err)
	assert.Eventually(t, func() bool {
		wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows("default").Get(ctx, "pods", metav1.GetOptions{})
		return err == nil && wf.Status.Phase == wfv1.WorkflowRunning
	}, 5*time.Second, 10*time.Millisecond, "the workflow without actor steps is reconciled while Agent Substrate does not answer")
}

// newTestActorPool is a pool calling rt, with the breaker of a 10s
// callTimeout on clock, that records the workflows it queues.
func newTestActorPool(t *testing.T, rt actors.Runtime, clock *testClock) (*actorPool, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var queued []string
	pool := newActorPool(logging.TestContext(t.Context()), rt, newActorBreaker(10*time.Second), clock.now, func(key string) {
		mu.Lock()
		defer mu.Unlock()
		queued = append(queued, key)
	})
	t.Cleanup(pool.stop)
	return pool, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(queued)
	}
}

// waitPoolIdle waits until every call of pool has returned.
func waitPoolIdle(t *testing.T, pool *actorPool) {
	t.Helper()
	require.Eventually(t, func() bool {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		for _, c := range pool.calls {
			if !c.done {
				return false
			}
		}
		return true
	}, 10*time.Second, time.Millisecond)
}

// The pool makes a call once, queues the workflow at once when it returns,
// and hands its outcome to the one operation that asks for that call. An
// outcome asked for under another name is dropped, and the call asked for
// is made instead.
func TestActorPoolOutcomes(t *testing.T) {
	rt := fake.New()
	rt.AddNamespace("default", "argo-default")
	pool, queued := newTestActorPool(t, rt, newTestClock())
	calls := &actorCaller{pool: pool, wfKey: "default/wf"}
	ref := actors.ActorRef{Namespace: "default", Scope: "argo-default", Name: "a"}
	start := actors.StartRequest{Actor: ref, Image: actorImage}

	_, err := calls.Start("node-1", start)
	require.True(t, isActorCallPending(err), err)
	assert.Equal(t, "the actor is starting", err.Error())
	assert.True(t, actors.IsTransient(err), "the node waits Pending")
	waitPoolIdle(t, pool)
	assert.Equal(t, []string{"default/wf"}, queued(), "the workflow is queued as the call returns")

	res, err := calls.Start("node-1", start)
	require.NoError(t, err)
	assert.True(t, res.Ready)
	assert.Equal(t, 1, countCalls(rt, fake.OpStart))

	_, err = calls.Start("node-1", start)
	assert.True(t, isActorCallPending(err), "an outcome is taken once: asking again makes the call again")
	waitPoolIdle(t, pool)
	assert.Equal(t, 2, countCalls(rt, fake.OpStart))

	err = calls.Suspend("node-1", ref)
	assert.True(t, isActorCallPending(err), "the start's outcome is not the suspend's")
	waitPoolIdle(t, pool)
	require.NoError(t, calls.Suspend("node-1", ref))
	_, err = calls.Start("node-1", start)
	assert.True(t, isActorCallPending(err), "the second start's outcome was dropped for the suspend")
	waitPoolIdle(t, pool)

	_, err = calls.Start("node-2", start)
	assert.True(t, isActorCallPending(err), "an outcome for another node is not this node's")
	waitPoolIdle(t, pool)
	assert.Equal(t, 4, countCalls(rt, fake.OpStart))
	status, err := rt.Status(t.Context(), ref)
	require.NoError(t, err)
	assert.Equal(t, actors.StateRunning, status.State)
}

// A reconcile that finds a call out for the actor waits for it, and asks for
// no other: the pool has at most one call per actor.
func TestActorPoolOneCallPerActor(t *testing.T) {
	h := newActorHarness(t, ownSteps(1), pollHourly)
	h.readyForStarts()
	submitted := actorPoolSubmitted(h.controller)
	h.reconcileOnce()
	require.Equal(t, submitted+1, actorPoolSubmitted(h.controller))
	assert.Equal(t, "the actor is starting", h.node("a0").Message)
	for range 3 {
		h.reconcileOnce()
		assert.Equal(t, submitted+1, actorPoolSubmitted(h.controller), "no other call while the start is out")
		assert.Equal(t, "the actor is starting", h.node("a0").Message)
	}

	// Another call for the actor, here the step being stopped, waits too.
	h.shutdown(wfv1.ShutdownStrategyStop)
	h.reconcileOnce()
	assert.Equal(t, submitted+1, actorPoolSubmitted(h.controller), "the delete waits for the start")
	assert.Zero(t, countCalls(h.rt, fake.OpStart))

	h.runCalls()
	assert.Equal(t, 1, countCalls(h.rt, fake.OpStart), "one start, however many reconciles asked for it")
	h.reconcile()
	assert.Equal(t, wfv1.NodeFailed, h.node("a0").Phase)
	assert.Equal(t, 1, countCalls(h.rt, fake.OpDelete))
	assert.Empty(t, h.rt.Actors("default"))
}

// A call returning queues the workflow at once, not after the workflow
// queue's rate limit.
func TestActorPoolQueuesWorkflow(t *testing.T) {
	h := newActorHarness(t, ownSteps(1), pollHourly)
	h.readyForStarts()
	for h.controller.wfQueue.Len() > 0 {
		key, _ := h.controller.wfQueue.Get()
		h.controller.wfQueue.Done(key)
	}
	h.reconcileOnce()
	require.Zero(t, h.controller.wfQueue.Len(), "nothing queued yet")
	h.runCalls()
	assert.Equal(t, 1, h.controller.wfQueue.Len(), "queued as the start returned")
	key, _ := h.controller.wfQueue.Get()
	h.controller.wfQueue.Done(key)
	assert.Equal(t, "default/actors", key)
}

// A controller restart loses the calls in flight and the outcomes not yet
// taken: the next reconcile asks for them again.
func TestActorPoolRestartAsksAgain(t *testing.T) {
	h := newActorHarness(t, ownSteps(1), pollHourly)
	h.readyForStarts()
	h.reconcileOnce()
	require.Equal(t, "the actor is starting", h.node("a0").Message)

	// The controller stops while the start is out.
	h.controller.actorRuntime.stopPool()
	assert.Nil(t, h.controller.actorRuntime.currentPool())
	assert.Zero(t, countCalls(h.rt, fake.OpStart), "the start was cancelled before it reached the runtime")

	h.reconcile()
	assert.Equal(t, 1, countCalls(h.rt, fake.OpStart), "asked for again by the next reconcile")
	assert.NotNil(t, h.node("a0").ActorTask)

	// The outcome of a call that returned but was not taken is lost too.
	h.handOut(h.node("a0").ID)
	h.complete(h.node("a0").ID, wfv1.NodeSucceeded, "")
	h.reconcileOnce()
	h.runCalls()
	require.Equal(t, 1, countCalls(h.rt, fake.OpDelete))
	h.controller.actorRuntime.stopPool()
	h.reconcile()
	assert.Equal(t, 2, countCalls(h.rt, fake.OpDelete), "deleted again: a repeated delete is harmless")
	assert.Empty(t, h.rt.Actors("default"))
	assert.Empty(t, h.stored().Status.Actors, "the step's own actor's record is dropped once it is deleted")
}

// An actor is started only by an operation that found its record persisted:
// an operation whose status write failed leaves no call behind.
func TestActorPoolRecordPersistedBeforeStart(t *testing.T) {
	h := newActorHarness(t, ownSteps(1), pollHourly)
	var failUpdates atomic.Bool
	h.controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failUpdates.Load() {
			return true, nil, errors.New("the status write is lost")
		}
		return false, nil, nil
	})
	failUpdates.Store(true)
	h.reconcileOnce()
	failUpdates.Store(false)
	require.Empty(t, h.stored().Status.Actors, "the record was not persisted")
	assert.Zero(t, actorPoolSubmitted(h.controller), "so the actor is not started")

	for range 6 {
		recorded := len(h.stored().Status.Actors) > 0
		before := actorPoolSubmitted(h.controller)
		h.reconcileOnce()
		if actorPoolSubmitted(h.controller) > before {
			assert.True(t, recorded, "the operation that starts the actor found its record persisted")
			h.runCalls()
			h.reconcileOnce()
			assert.NotNil(t, h.node("a0").ActorTask)
			return
		}
		h.readyAgentIfCreated()
	}
	require.FailNow(t, "the actor was never started")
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
	calls := &actorCaller{pool: pool, wfKey: "default/wf"}
	ref := func(i int) actors.ActorRef {
		return actors.ActorRef{Namespace: "default", Scope: "argo-default", Name: fmt.Sprintf("a%d", i)}
	}

	// Every goroutine takes a call, and one more is queued behind them.
	for i := range actorPoolSize + 1 {
		_, err := calls.Status("node", ref(i))
		require.True(t, isActorCallPending(err), err)
	}
	require.Eventually(t, func() bool { return gated.waiting.Load() == actorPoolSize }, 10*time.Second, time.Millisecond, "every goroutine's call is at the gate")
	pool.mu.Lock()
	require.Len(t, pool.queue, 1)
	pool.mu.Unlock()
	pool.breaker.record(false, unavailableErr(), clock.now())
	gated.setOpen(true)
	waitPoolIdle(t, pool)
	assert.Len(t, inner.Calls(), actorPoolSize, "the queued call is not made")
	_, err := calls.Status("node", ref(actorPoolSize))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not calling the actor runtime for now")

	_, err = calls.Status("node", ref(0))
	require.ErrorIs(t, err, actors.ErrNotFound, "the calls out before it opened answer")
	_, err = calls.Status("node", ref(0))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not calling the actor runtime for now", "none is queued while it is open")
	assert.Len(t, inner.Calls(), actorPoolSize)

	clock.advance(30 * time.Second)
	_, err = calls.Status("node", ref(0))
	require.True(t, isActorCallPending(err), "the probe")
	_, err = calls.Status("node", ref(1))
	require.Error(t, err)
	assert.False(t, isActorCallPending(err), "one probe at a time")
	waitPoolIdle(t, pool)
	_, err = calls.Status("node", ref(0))
	require.ErrorIs(t, err, actors.ErrNotFound, "Agent Substrate answered")
	_, err = calls.Status("node", ref(1))
	assert.True(t, isActorCallPending(err), "the probe's answer closed it")
}

// Without an actor runtime the controller has no pool; replacing the
// runtime stops the old pool.
func TestActorPoolOnlyWithRuntime(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	assert.Nil(t, controller.actorRuntime.currentPool())
	calls, _ := controller.actorRuntime.forOperation(ctx, "default/wf")
	assert.Nil(t, calls, "no runtime, no calls")
	assert.Nil(t, controller.actorRuntime.currentPool(), "and no pool")

	controller.SetActorRuntime(ctx, fake.New(), ActorSettings{})
	pool := controller.actorRuntime.currentPool()
	require.NotNil(t, pool)
	controller.SetActorRuntime(ctx, nil, ActorSettings{})
	assert.Nil(t, controller.actorRuntime.currentPool())
	assert.True(t, pool.stopped, "the replaced runtime's pool is stopped")
	calls, _ = controller.actorRuntime.forOperation(ctx, "default/wf")
	assert.Nil(t, calls)
	assert.Nil(t, controller.actorRuntime.currentPool())
}
