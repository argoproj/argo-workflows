package controller

import (
	"context"
	"errors"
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
	"github.com/argoproj/argo-workflows/v4/workflow/controller/actorcalls"
	wfutil "github.com/argoproj/argo-workflows/v4/workflow/util"
)

// actorPoolOutstanding counts the calls of the controller's actor pool that
// are queued or in flight.
func actorPoolOutstanding(controller *WorkflowController) int {
	pool := controller.actorRuntime.currentPool()
	if pool == nil {
		return 0
	}
	return pool.Outstanding()
}

// currentPool is the pool, nil without a runtime.
func (h *actorRuntimeHolder) currentPool() *actorcalls.Pool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.pool
}

// waitActorPool waits until every call the controller's actor pool was asked
// to make has returned.
func waitActorPool(t *testing.T, controller *WorkflowController) {
	t.Helper()
	require.Eventually(t, func() bool { return actorPoolOutstanding(controller) == 0 }, 10*time.Second, time.Millisecond, "the actor pool's calls return")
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

// A reconcile that finds a call out for the actor waits for it, and asks for
// no other: the pool has at most one call per actor.
func TestActorPoolOneCallPerActor(t *testing.T) {
	h := newActorHarness(t, ownSteps(1), pollHourly)
	h.readyForStarts()
	h.reconcileOnce()
	require.Equal(t, 1, actorPoolOutstanding(h.controller))
	assert.Equal(t, "the actor is starting", h.node("a0").Message)
	for range 3 {
		h.reconcileOnce()
		assert.Equal(t, 1, actorPoolOutstanding(h.controller), "no other call while the start is out")
		assert.Equal(t, "the actor is starting", h.node("a0").Message)
	}

	// Another call for the actor, here the step being stopped, waits too.
	h.shutdown(wfv1.ShutdownStrategyStop)
	h.reconcileOnce()
	assert.Equal(t, 1, actorPoolOutstanding(h.controller), "the delete waits for the start")
	assert.Zero(t, countStarts(h.rt))

	h.runCalls()
	assert.Equal(t, 1, countStarts(h.rt), "one start, however many reconciles asked for it")
	h.reconcile()
	assert.Equal(t, wfv1.NodeFailed, h.node("a0").Phase)
	assert.Equal(t, 1, countCalls(h.rt, fake.OpDelete))
	assert.Empty(t, h.rt.Actors("default"))
}

// A call returning queues the workflow at once, not after the workflow
// queue's rate limit. That limit is an hour here, so the requeues it delays,
// such as the informer's on each status write, cannot arrive mid-test.
func TestActorPoolQueuesWorkflow(t *testing.T) {
	h := newActorHarness(t, ownSteps(1), pollHourly, &fixedItemIntervalRateLimiter{requeueTime: time.Hour})
	h.readyForStarts()
	for h.controller.wfQueue.Len() > 0 {
		key, _ := h.controller.wfQueue.Get()
		h.controller.wfQueue.Done(key)
	}
	h.reconcileOnce()
	require.Zero(t, h.controller.wfQueue.Len(), "nothing queued yet")
	h.runCalls()
	// The pool records the outcome before it queues the workflow, so the
	// queue can still be empty for an instant after the pool goes idle.
	require.Eventually(t, func() bool { return h.controller.wfQueue.Len() > 0 }, 10*time.Second, time.Millisecond, "queued as the start returned")
	assert.Equal(t, 1, h.controller.wfQueue.Len(), "queued once")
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
	assert.Zero(t, countStarts(h.rt), "the start was cancelled before it reached the runtime")

	h.reconcile()
	assert.Equal(t, 1, countStarts(h.rt), "asked for again by the next reconcile")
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
	assert.Zero(t, actorPoolOutstanding(h.controller), "so the actor is not started")

	for range 6 {
		recorded := len(h.stored().Status.Actors) > 0
		h.runCalls()
		h.reconcileOnce()
		if actorPoolOutstanding(h.controller) > 0 {
			assert.True(t, recorded, "the operation that creates the actor found its record persisted")
			h.runCalls()
			h.reconcileOnce()
			h.readyAgentIfCreated()
			h.reconcile()
			assert.NotNil(t, h.node("a0").ActorTask)
			return
		}
		h.readyAgentIfCreated()
	}
	require.FailNow(t, "the actor was never started")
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
	_, err := actorcalls.NewCaller(pool, "default/wf").Status("node", actors.ActorRef{Namespace: "default", Name: "a"})
	require.ErrorContains(t, err, "the actor runtime is being replaced", "the replaced runtime's pool is stopped")
	calls, _ = controller.actorRuntime.forOperation(ctx, "default/wf")
	assert.Nil(t, calls)
	assert.Nil(t, controller.actorRuntime.currentPool())
}

// Replacing the runtime loses the calls queued and in flight, and nothing
// else would look at a workflow that only waits for one: it is queued again,
// and asks the new runtime's pool. Stopping the controller queues nothing.
func TestActorPoolReplacedRuntimeQueuesWaitingWorkflow(t *testing.T) {
	// waiting is a harness whose failed attempt's actor is being reverted: the
	// retry, and so the workflow, waits for that call only.
	waiting := func(t *testing.T) *actorHarness {
		h := newActorHarness(t, retriedJoin("      limit: 1"), pollHourly)
		h.runStep("create")
		fix := h.dispatch("fix(0)")
		h.handOut(fix.ID)
		h.complete(fix.ID, wfv1.NodeFailed, "")
		h.runCalls()
		h.controller.wfQueue.Forget("default/actors")
		h.reconcileOnce()
		// The informers queue the workflow for the test's own writes, after
		// the queue's back-off, which had reached a third of a second.
		for quiet := time.Now(); time.Since(quiet) < time.Second; time.Sleep(time.Millisecond) {
			if h.controller.wfQueue.Len() > 0 {
				key, _ := h.controller.wfQueue.Get()
				h.controller.wfQueue.Done(key)
				quiet = time.Now()
			}
		}
		require.Equal(t, 1, actorPoolOutstanding(h.controller))
		require.Zero(t, countCalls(h.rt, fake.OpRevert))
		require.Nil(t, h.stored().Status.Nodes.FindByDisplayName("fix(1)"), "the retry waits for the revert")
		return h
	}
	t.Run("replaced", func(t *testing.T) {
		h := waiting(t)
		h.setRuntime(h.rt, h.controller.actorRuntime.settings)
		require.Equal(t, 1, h.controller.wfQueue.Len(), "queued, once")
		key, _ := h.controller.wfQueue.Get()
		h.controller.wfQueue.Done(key)
		assert.Equal(t, "default/actors", key)
		h.reconcile()
		assert.Equal(t, 1, countCalls(h.rt, fake.OpRevert), "the new runtime is asked, once")
		assert.NotNil(t, h.stored().Status.Nodes.FindByDisplayName("fix(1)"), "and the step is retried")
	})
	t.Run("removed", func(t *testing.T) {
		h := waiting(t)
		h.setRuntime(nil, ActorSettings{})
		assert.Equal(t, 1, h.controller.wfQueue.Len(), "queued to fail with the reason")
	})
	t.Run("controller stops", func(t *testing.T) {
		h := waiting(t)
		h.controller.actorRuntime.stopPool()
		assert.Zero(t, h.controller.wfQueue.Len())
	})
}
