package controller

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kwait "k8s.io/apimachinery/pkg/util/wait"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/actorcalls"
	wfutil "github.com/argoproj/argo-workflows/v4/workflow/util"
)

// actorCallOps are the ops of every actor runtime call the pool makes, as
// Asked names them.
var actorCallOps = []string{"start", "suspend", "checkpoint", "revert", "delete", actorcalls.OpStatus}

// callsOut counts the calls the controller's actor pool was asked to make
// for the workflow, queued or in flight, as an operation sees them through
// Asked: one per actor of the workflow as stored or as the last operation
// left it, whichever node, or the cleanup, asked for it.
func (h *actorHarness) callsOut() int {
	h.t.Helper()
	pool := h.controller.actorRuntime.currentPool()
	if pool == nil {
		return 0
	}
	calls := actorcalls.NewCaller(pool, h.wf.Namespace+"/"+h.wf.Name)
	wfs := []*wfv1.Workflow{h.stored()}
	if h.woc != nil {
		wfs = append(wfs, h.woc.wf)
	}
	actorNames := map[string]bool{}
	callers := map[string]bool{actorcalls.CleanupCaller: true}
	for _, wf := range wfs {
		for _, rec := range wf.Status.Actors {
			actorNames[rec.Name] = true
		}
		for id := range wf.Status.Nodes {
			callers[id] = true
		}
	}
	out := 0
	for name := range actorNames {
		for caller := range callers {
			if asked, answered := calls.Asked(actors.ActorRef{Namespace: h.wf.Namespace, Name: name}, caller, actorCallOps...); asked && !answered {
				out++
			}
		}
	}
	return out
}

// waitActorPool waits until every call the controller's actor pool was asked
// to make for the workflow has returned.
func (h *actorHarness) waitActorPool() {
	h.t.Helper()
	require.Eventually(h.t, func() bool { return h.callsOut() == 0 }, 10*time.Second, time.Millisecond, "the actor pool's calls return")
}

// currentPool is the pool, nil without a runtime.
func (h *actorRuntimeHolder) currentPool() *actorcalls.Pool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.pool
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
	inner.AddNamespace("default")
	rt := fake.NewGated(inner)
	controller.SetActorRuntime(ctx, rt, ActorSettings{})
	defer rt.SetOpen(true)

	workerCtx, stopWorkers := context.WithCancel(ctx)
	defer stopWorkers()
	for range workers {
		go kwait.UntilWithContext(workerCtx, controller.runWorker, time.Second)
	}
	// The informer queued both actor workflows when it listed them; each
	// operation calls Agent Substrate, which does not answer.
	require.Eventually(t, func() bool { return rt.Waiting.Load() >= workers }, 10*time.Second, 10*time.Millisecond, "both actor workflows call Agent Substrate")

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
	h := newActorHarness(t, ownStep, pollHourly)
	h.readyForStarts()
	h.reconcileOnce()
	require.Equal(t, 1, h.callsOut())
	assert.Equal(t, "the actor is starting", h.node("a0").Message)
	for range 3 {
		h.reconcileOnce()
		assert.Equal(t, 1, h.callsOut(), "no other call while the start is out")
		assert.Equal(t, "the actor is starting", h.node("a0").Message)
	}

	// Another call for the actor, here the step being stopped, waits too.
	h.shutdown(wfv1.ShutdownStrategyStop)
	h.reconcileOnce()
	assert.Equal(t, 1, h.callsOut(), "the delete waits for the start")
	assert.Zero(t, countStarts(h.rt))

	h.runCalls()
	assert.Equal(t, 1, countStarts(h.rt), "one start, however many reconciles asked for it")
	h.reconcile()
	assert.Equal(t, wfv1.NodeFailed, h.node("a0").Phase)
	assert.Equal(t, 1, countCalls(h.rt, fake.OpDelete))
	assert.Empty(t, h.rt.Actors("default"))
}

// The pool queues the workflow as a call returns, after a delay, so calls that
// return together or one after another share reconciles
// (TestActorCallsReturnedShareReconciles).
func TestActorPoolQueuesWorkflow(t *testing.T) {
	queue := &delayQueue{}
	h := newActorHarness(t, ownStep, pollHourly, queue)
	h.readyForStarts()
	h.reconcileOnce()
	queue.take()
	h.runCalls()
	// The pool records the outcome before it queues the workflow, so the
	// queue can still be untouched for an instant after the pool goes idle.
	var delays []time.Duration
	require.Eventually(t, func() bool {
		delays = append(delays, queue.take()...)
		return len(delays) > 0
	}, 10*time.Second, time.Millisecond, "queued as the start returned")
	assert.Equal(t, []time.Duration{time.Second}, delays, "queued once, after a second")
}

// A call that returned queues the workflow after a second, or, if it failed and
// is made again, after DEFAULT_REQUEUE_TIME, which also bounds the second.
// COMPLETED_REQUEUE_TIME_MS, which is only for a node seen to complete, changes
// neither, but has the wait recorded, with the trigger actor_call.
func TestActorCallReturnedCompletionDelay(t *testing.T) {
	for name, tc := range map[string]struct {
		requeueTime time.Duration
		retried     bool
		want        time.Duration
	}{
		"succeeded":                   {10 * time.Second, false, time.Second},
		"retried":                     {10 * time.Second, true, 10 * time.Second},
		"succeeded, low requeue time": {200 * time.Millisecond, false, 200 * time.Millisecond},
	} {
		for setting, floor := range map[string]*time.Duration{"unset": nil, "set": new(time.Millisecond)} {
			t.Run(name+", completion delay "+setting, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					controller, exporter := newCompletionDelayController(t, tc.requeueTime, floor)
					controller.enqueueActorCallReturned(logging.TestContext(t.Context()), "default/actors", tc.retried)
					assertReadyAfter(t, controller.wfQueue, tc.want)
					if floor != nil {
						assertCompletionDelayRecorded(t, exporter, requeueTriggerActorCall, tc.want)
					}
				})
			})
		}
	}
}

// Many calls that return together, or one after another, do not reconcile
// the workflow back to back: those of a second share one reconcile.
func TestActorCallsReturnedShareReconciles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		controller, _ := newCompletionDelayController(t, 10*time.Second, nil)
		ctx := logging.TestContext(t.Context())
		start := time.Now()
		var reconciles []time.Duration
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				key, quit := controller.wfQueue.Get()
				if quit {
					return
				}
				reconciles = append(reconciles, time.Since(start))
				controller.wfQueue.Done(key)
			}
		}()
		// 50 at once, then one every 100ms for 3s.
		for range 50 {
			controller.enqueueActorCallReturned(ctx, "default/actors", false)
		}
		for range 30 {
			time.Sleep(100 * time.Millisecond)
			controller.enqueueActorCallReturned(ctx, "default/actors", false)
		}
		time.Sleep(time.Minute)
		controller.wfQueue.ShutDown()
		<-done
		require.NotEmpty(t, reconciles)
		assert.Equal(t, time.Second, reconciles[0])
		assert.LessOrEqual(t, len(reconciles), 4, "%v", reconciles)
		for i := 1; i < len(reconciles); i++ {
			assert.GreaterOrEqual(t, reconciles[i]-reconciles[i-1], time.Second, "%v", reconciles)
		}
	})
}

// scheduleQueue is a workflow queue that queues nothing, but records when the
// workflow is to be reconciled next.
type scheduleQueue struct {
	workqueue.TypedRateLimitingInterface[string]
	limit time.Duration
	mu    sync.Mutex
	waits []time.Duration
}

func (q *scheduleQueue) Add(string) { q.AddAfter("", 0) }

func (q *scheduleQueue) AddRateLimited(string) { q.AddAfter("", q.limit) }

func (q *scheduleQueue) AddAfter(_ string, d time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.waits = append(q.waits, d)
}

// next is the shortest wait asked for since the last call, and forgets them.
func (q *scheduleQueue) next() (time.Duration, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.waits) == 0 {
		return 0, false
	}
	wait := slices.Min(q.waits)
	q.waits = nil
	return wait, true
}

// At the default DEFAULT_REQUEUE_TIME, the controller's own waits add up to a
// few seconds before the task of a step with a new actor is offered: one after
// the actor's record is written, one after argo-agent's pod is created, and
// one after the start returns.
func TestActorStepRequeueDelay(t *testing.T) {
	queue := &scheduleQueue{limit: 10 * time.Second}
	h := newActorHarness(t, ownStep, pollHourly, func(q workqueue.TypedRateLimitingInterface[string]) workqueue.TypedRateLimitingInterface[string] {
		queue.TypedRateLimitingInterface = q
		return queue
	})
	require.Equal(t, 10*time.Second, h.controller.requeueTime)
	queue.next() // the new workflow, queued as the controller started
	var waits []time.Duration
	total := time.Duration(0)
	for range 10 {
		h.reconcileOnce()
		h.readyAgentIfCreated()
		node := h.node("a0")
		if node.ActorTask != nil {
			break
		}
		require.False(t, node.Fulfilled(), node.Message)
		called := h.callsOut() > 0
		if called {
			// The operation's own requeues don't count: the call returns
			// first, and its requeue is the one looked at.
			queue.next()
			h.runCalls()
		}
		var wait time.Duration
		require.Eventually(t, func() bool {
			var ok bool
			wait, ok = queue.next()
			return ok
		}, 10*time.Second, time.Millisecond, "nothing queues the workflow again: %s", node.Message)
		waits = append(waits, wait)
		total += wait
	}
	require.NotNil(t, h.node("a0").ActorTask, "the task is offered")
	assert.GreaterOrEqual(t, len(waits), 3, "%v", waits)
	assert.LessOrEqual(t, total, 5*time.Second, "%v", waits)
	assert.NotContains(t, waits, time.Duration(0), "nor is the workflow reconciled back to back")
}

// The actor of a step whose task is out is polled once every
// actorCrashPollInterval, by the reconciles queued for it alone: the answer
// that it is well queues no other. A crash is handled a second after it is
// found.
func TestActorPollRequeue(t *testing.T) {
	const interval = 50 * time.Millisecond
	queue := &scheduleQueue{limit: 10 * time.Second}
	h := newActorHarness(t, ownStep, actorPollInterval(interval), func(q workqueue.TypedRateLimitingInterface[string]) workqueue.TypedRateLimitingInterface[string] {
		queue.TypedRateLimitingInterface = q
		return queue
	})
	node := h.dispatch("a0")
	require.NotNil(t, node.ActorTask)
	h.handOut(node.ID)
	h.runCalls()
	time.Sleep(interval)
	queue.next() // what the steps up to here queued
	h.reconcileOnce()
	before := countCalls(h.rt, fake.OpStatus)
	for i := range 5 {
		// The operation has asked for a poll, and queued the workflow for the
		// next one.
		require.Equal(t, 1, h.callsOut(), "poll %d", i)
		wait, ok := queue.next()
		require.True(t, ok)
		assert.Equal(t, interval, wait, "queued for the next poll")
		h.runCalls()
		assert.Equal(t, before+i+1, countCalls(h.rt, fake.OpStatus))
		time.Sleep(interval)
		_, ok = queue.next()
		assert.False(t, ok, "the answer queues nothing")
		h.reconcileOnce()
	}

	queue.next()
	require.NoError(t, h.rt.Crash(h.ref(node.ActorTask.ActorName), "OOMKilled"))
	h.runCalls()
	var wait time.Duration
	require.Eventually(t, func() bool {
		var ok bool
		wait, ok = queue.next()
		return ok
	}, 10*time.Second, time.Millisecond)
	assert.Equal(t, time.Second, wait, "a crash is handled soon")
	h.reconcileOnce()
	assert.Equal(t, "actor crashed: OOMKilled", h.node("a0").Message)
}

// While an actor stays the same, as when its template's first snapshot is made
// or the runtime fails for a moment, starting it again and again writes nothing:
// its node's message is the last answer's until the next one.
func TestActorStartWaitWritesNothing(t *testing.T) {
	const starting = "the actor is starting"
	for name, tc := range map[string]struct {
		prepare func(*fake.Runtime)
		waiting string
	}{
		"not ready": {func(rt *fake.Runtime) { rt.SetStartDelay(6) }, "waiting for the actor to resume"},
		"failing": {func(rt *fake.Runtime) {
			refused := actors.Transient(errors.New("connection refused"))
			rt.FailNext(fake.OpStart, refused, refused, refused, refused, refused, refused)
		}, "connection refused"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newActorHarness(t, ownStep, pollHourly)
			h.readyForStarts()
			tc.prepare(h.rt)
			writes := 0
			h.controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
				writes++
				return false, nil, nil
			})
			h.reconcileOnce()
			require.Equal(t, starting, h.node("a0").Message)
			h.runCalls()
			h.reconcileOnce()
			require.Equal(t, tc.waiting, h.node("a0").Message)
			writes = 0
			starts := countStarts(h.rt)
			for range 8 {
				h.runCalls()
				h.reconcileOnce()
				assert.Equal(t, tc.waiting, h.node("a0").Message)
			}
			assert.Equal(t, starts+4, countStarts(h.rt), "started again and again")
			assert.Zero(t, writes)

			for range 6 {
				h.runCalls()
				h.reconcileOnce()
			}
			assert.NotNil(t, h.node("a0").ActorTask, "and once it is ready, the task is offered")
			assert.NotEqual(t, tc.waiting, h.node("a0").Message)
		})
	}
}

// What a node's checkpoint waited for is not what its start waits for.
func TestActorCheckpointWaitMessage(t *testing.T) {
	h := newActorHarness(t, retriedJoin("      limit: 1"), pollHourly)
	refused := actors.Transient(errors.New("connection refused"))
	h.rt.FailNext(fake.OpCheckpoint, refused, refused)
	h.runStep("create")
	var messages []string
	for range 20 {
		h.reconcileOnce()
		if node := h.stored().Status.Nodes.FindByDisplayName("fix(0)"); node != nil {
			if node.ActorTask != nil {
				break
			}
			if len(messages) == 0 || messages[len(messages)-1] != node.Message {
				messages = append(messages, node.Message)
			}
		}
		h.runCalls()
	}
	assert.NotNil(t, h.node("fix(0)").ActorTask)
	assert.Equal(t, []string{"connection refused", actorcalls.CheckpointMessage, "the actor is starting"}, messages)
}

// An error that ends the step shows a second after the call returns, and one
// that is retried after DEFAULT_REQUEUE_TIME.
func TestActorCallErrorRequeue(t *testing.T) {
	refused := errors.New("permission denied")
	for name, tc := range map[string]struct {
		err     error
		want    time.Duration
		phase   wfv1.NodePhase
		message string
	}{
		"final":   {refused, time.Second, wfv1.NodeError, "permission denied"},
		"retried": {actors.Transient(refused), 10 * time.Second, wfv1.NodePending, "permission denied"},
	} {
		t.Run(name, func(t *testing.T) {
			queue := &delayQueue{}
			h := newActorHarness(t, ownStep, pollHourly, queue)
			h.readyForStarts()
			h.reconcileOnce()
			require.Equal(t, 1, h.callsOut())
			queue.take()
			h.rt.FailNext(fake.OpStart, tc.err)
			h.runCalls()
			var delays []time.Duration
			require.Eventually(t, func() bool {
				delays = append(delays, queue.take()...)
				return len(delays) > 0
			}, 10*time.Second, time.Millisecond)
			assert.Equal(t, []time.Duration{tc.want}, delays)
			h.reconcileOnce()
			assert.Equal(t, tc.phase, h.node("a0").Phase)
			assert.Equal(t, tc.message, h.node("a0").Message)
		})
	}
}

// An actor the runtime refuses to delete is tried again without end, so never
// fast.
func TestActorDeleteRefusedWaits(t *testing.T) {
	queue := &scheduleQueue{limit: 10 * time.Second}
	h := newActorHarness(t, ownStep, pollHourly, func(q workqueue.TypedRateLimitingInterface[string]) workqueue.TypedRateLimitingInterface[string] {
		queue.TypedRateLimitingInterface = q
		return queue
	})
	node := h.dispatch("a0")
	h.handOut(node.ID)
	h.complete(node.ID, wfv1.NodeSucceeded, "")
	h.runCalls()
	h.reconcileOnce()
	refused := errors.New("permission denied")
	h.rt.FailNext(fake.OpDelete, refused, refused, refused)
	for range 3 {
		require.Equal(t, 1, h.callsOut())
		queue.next()
		h.runCalls()
		var wait time.Duration
		require.Eventually(t, func() bool {
			var ok bool
			wait, ok = queue.next()
			return ok
		}, 10*time.Second, time.Millisecond)
		assert.Equal(t, 10*time.Second, wait)
		h.reconcileOnce() // logs the refusal
		wait, _ = queue.next()
		assert.Equal(t, 10*time.Second, wait)
		h.reconcileOnce() // asks again
	}
	h.runCalls()
	h.reconcileOnce()
	assert.Empty(t, h.rt.Actors("default"))
}

// A pool that already runs when the controller starts to lead, as the runtime
// was set before, is replaced and stopped, not left running.
func TestActorPoolSetBeforeLeading(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	controller.SetActorRuntime(ctx, fake.New(), ActorSettings{})
	before := controller.actorRuntime.currentPool()
	require.NotNil(t, before)
	controller.actorRuntime.startPool(ctx)
	defer controller.actorRuntime.stopPool()
	assert.NotSame(t, before, controller.actorRuntime.currentPool())
	_, err := actorcalls.NewCaller(before, "default/wf").Status("node", actors.ActorRef{Namespace: "default", Name: "a"})
	require.Error(t, err)
	assert.False(t, actorcalls.IsPending(err), "the pool takes no more calls: %v", err)
}

// A controller restart loses the calls in flight and the outcomes not yet
// taken: the next reconcile asks for them again.
func TestActorPoolRestartAsksAgain(t *testing.T) {
	h := newActorHarness(t, ownStep, pollHourly)
	h.readyForStarts()
	h.reconcileOnce()
	require.Equal(t, "the actor is starting", h.node("a0").Message)

	// The controller stops leading while the start is out.
	h.controller.actorRuntime.stopPool()
	stopped := h.controller.actorRuntime.currentPool()
	assert.Zero(t, countStarts(h.rt), "the start was cancelled before it reached the runtime")
	// A worker still draining the queue gets the stopped pool, which makes
	// no call, and starts no pool of its own.
	h.reconcileOnce()
	assert.Same(t, stopped, h.controller.actorRuntime.currentPool())
	assert.Zero(t, countStarts(h.rt))

	// Leading again builds a new pool, as a stopped one stays stopped.
	h.controller.actorRuntime.startPool(h.ctx())
	assert.NotSame(t, stopped, h.controller.actorRuntime.currentPool())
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
	stopped = h.controller.actorRuntime.currentPool()
	h.controller.actorRuntime.startPool(h.ctx())
	require.NotSame(t, stopped, h.controller.actorRuntime.currentPool())
	h.reconcile()
	assert.Equal(t, 2, countCalls(h.rt, fake.OpDelete), "deleted again: a repeated delete is harmless")
	assert.Empty(t, h.rt.Actors("default"))
	assert.Empty(t, h.stored().Status.Actors, "the step's own actor's record is dropped once it is deleted")
}

// An actor is started only by an operation that found its record persisted:
// an operation whose status write failed leaves no call behind.
func TestActorPoolRecordPersistedBeforeStart(t *testing.T) {
	h := newActorHarness(t, ownStep, pollHourly)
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
	assert.Zero(t, h.callsOut(), "so the actor is not started")

	for range 6 {
		recorded := len(h.stored().Status.Actors) > 0
		h.runCalls()
		h.reconcileOnce()
		if h.callsOut() > 0 {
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
		require.Equal(t, 1, h.callsOut())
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
