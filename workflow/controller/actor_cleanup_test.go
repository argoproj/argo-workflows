package controller

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
	armocks "github.com/argoproj/argo-workflows/v4/workflow/artifactrepositories/mocks"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// withActorGC sets spec.actorGC.strategy in a manifest from actorWorkflow.
func withActorGC(manifest string, strategy wfv1.ActorGCStrategy) string {
	return strings.Replace(manifest, "spec:\n  entrypoint: main\n", "spec:\n  entrypoint: main\n  actorGC:\n    strategy: "+string(strategy)+"\n", 1)
}

// keyedAndOwnSteps runs a keyed step, then a step in a one-off actor.
var keyedAndOwnSteps = actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: lint
        template: lint
  - name: create
    actor:
      key: s
      image: ` + actorImage + `
      command: [sh, -c, "echo create"]
  - name: lint
    actor:
      image: ` + actorImage + `
      command: [sh, -c, "echo lint"]
`)

// actorCalls counts the runtime calls of op on the actor named name.
func actorCalls(rt *fake.Runtime, op fake.Op, name string) int {
	n := 0
	for _, c := range rt.Calls() {
		if c.Op == op && c.Actor.Name == name {
			n++
		}
	}
	return n
}

// Under actorGC Retain, a completed workflow's keyed actor is suspended and
// released: recorded as Released, left in the runtime, and the finalizer
// dropped. The one-off actor is deleted as always.
func TestActorGCRetainReleasesKeyedActors(t *testing.T) {
	h := newActorHarness(t, withActorGC(keyedAndOwnSteps, wfv1.ActorGCRetain))
	create := h.runStep("create")
	keyed := create.ActorTask.ActorName
	lint := h.runStep("lint")
	own := lint.ActorTask.ActorName
	h.reconcile()
	require.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
	h.reconcile()

	wf := h.stored()
	assert.NotContains(t, wf.Finalizers, common.FinalizerActors, "released actors do not hold the workflow")
	assert.Equal(t, wfv1.ActorReleased, h.actor(keyed).State)
	assert.Equal(t, []string{keyed}, h.rt.Actors("default"), "the keyed actor stays; the one-off actor is deleted")
	status, err := h.rt.Status(h.ctx(), h.ref(keyed))
	require.NoError(t, err)
	assert.Equal(t, actors.StateSuspended, status.State, "a released actor uses storage only")
	assert.Zero(t, actorCalls(h.rt, fake.OpDelete, keyed))
	assert.Positive(t, actorCalls(h.rt, fake.OpDelete, own))
	assert.False(t, reconciliationNeeded(wf))

	calls := len(h.rt.Calls())
	h.reconcile()
	assert.Len(t, h.rt.Calls(), calls, "nothing touches a released actor again")
}

// The default strategy, and OnWorkflowCompletion set explicitly, delete the
// keyed actors.
func TestActorGCOnWorkflowCompletionDeletes(t *testing.T) {
	for name, manifest := range map[string]string{
		"default":  keyedSteps,
		"explicit": withActorGC(keyedSteps, wfv1.ActorGCOnWorkflowCompletion),
	} {
		t.Run(name, func(t *testing.T) {
			h := newActorHarness(t, manifest)
			h.runStep("create")
			h.runStep("join")
			h.reconcile()
			h.reconcile()
			wf := h.stored()
			assert.NotContains(t, wf.Finalizers, common.FinalizerActors)
			assert.Equal(t, wfv1.ActorDeleted, wf.Status.Actors[0].State)
			assert.Empty(t, h.rt.Actors("default"))
		})
	}
}

// Under actorGC Retain, a crashed keyed actor cannot be suspended, and is
// released as it is, with state Crashed.
func TestActorGCRetainCrashedActor(t *testing.T) {
	h := newActorHarness(t, withActorGC(keyedSteps, wfv1.ActorGCRetain))
	create := h.dispatch("create")
	h.handOut(create.ID)
	name := create.ActorTask.ActorName
	require.NoError(t, h.rt.Crash(h.ref(name), "OOMKilled"))
	for range 3 {
		h.reconcile()
	}
	wf := h.stored()
	require.True(t, wf.Status.Fulfilled(), wf.Status.Phase)
	assert.NotContains(t, wf.Finalizers, common.FinalizerActors)
	assert.Equal(t, wfv1.ActorCrashed, h.actor(name).State)
	assert.Equal(t, []string{name}, h.rt.Actors("default"), "a crashed actor is left as it is")
	status, err := h.rt.Status(h.ctx(), h.ref(name))
	require.NoError(t, err)
	assert.Equal(t, actors.StateCrashed, status.State)
	assert.Zero(t, actorCalls(h.rt, fake.OpDelete, name))
}

// Under actorGC Retain, a keyed actor that went missing is recorded as
// Deleted, and does not hold the workflow.
func TestActorGCRetainMissingActor(t *testing.T) {
	h := newActorHarness(t, withActorGC(keyedSteps, wfv1.ActorGCRetain))
	create := h.runStep("create")
	h.runStep("join")
	h.rt.Remove(h.ref(create.ActorTask.ActorName))
	h.reconcile()
	h.reconcile()
	wf := h.stored()
	require.Equal(t, wfv1.WorkflowSucceeded, wf.Status.Phase)
	assert.NotContains(t, wf.Finalizers, common.FinalizerActors)
	assert.Equal(t, wfv1.ActorDeleted, h.actor(create.ActorTask.ActorName).State)
}

// Under actorGC Retain, a suspend that fails with a transient error keeps the
// finalizer and is tried again.
func TestActorGCRetainSuspendRetried(t *testing.T) {
	h := newActorHarness(t, withActorGC(keyedSteps, wfv1.ActorGCRetain))
	create := h.runStep("create")
	h.runStep("join")
	require.Equal(t, wfv1.ActorSuspended, h.actor(create.ActorTask.ActorName).State, "the idle actor is suspended before the workflow completes")
	h.rt.FailNext(fake.OpSuspend, actors.Transient(assert.AnError))
	h.reconcile()
	require.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
	assert.Contains(t, h.stored().Finalizers, common.FinalizerActors, "kept while the actor is not released")
	assert.NotEqual(t, wfv1.ActorReleased, h.actor(create.ActorTask.ActorName).State)
	h.reconcile()
	assert.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
	assert.Equal(t, wfv1.ActorReleased, h.actor(create.ActorTask.ActorName).State)
}

// A completed workflow's actors are deleted though its artifact repository
// can no longer be read, which ends the operation early.
func TestActorCleanupWithoutArtifactRepository(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.runStep("create")
	h.runStep("join")
	require.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
	require.Len(t, h.rt.Actors("default"), 1)
	repos := &armocks.Interface{}
	repos.On("Get", mock.Anything, mock.Anything).Return(nil, apierr.NewNotFound(apiv1.Resource("configmaps"), "artifact-repositories"))
	h.controller.artifactRepositories = repos
	h.reconcile()
	h.reconcile()
	assert.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
	assert.Empty(t, h.rt.Actors("default"))
}

// A completed workflow's actors are deleted though its artifact GC fails,
// which ends the operation early.
func TestActorCleanupWhenArtifactGCFails(t *testing.T) {
	h := newActorHarness(t, strings.Replace(actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: join
        template: join
  - name: create
    actor:
      key: s
      image: `+actorImage+`
      command: [true]
  - name: join
    actor:
      key: s
      command: [true]
    outputs:
      artifacts:
      - name: out
        path: /tmp/out
`), "spec:\n  entrypoint: main\n", "spec:\n  entrypoint: main\n  artifactGC:\n    strategy: OnWorkflowCompletion\n", 1))
	h.runStep("create")
	node := h.dispatch("join")
	require.NotNil(t, node.ActorTask, node.Message)
	h.handOut(node.ID)
	h.writeResult(node.ID, true, wfv1.NodeResult{Phase: wfv1.NodeSucceeded, Outputs: &wfv1.Outputs{
		ExitCode:  new("0"),
		Artifacts: wfv1.Artifacts{{Name: "out", Path: "/tmp/out", ArtifactLocation: wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{Key: "out.tgz"}}}},
	}})
	// The GC is retried, failing every operation, for an hour.
	h.controller.artifactGCRetryWindow = time.Hour
	failPodCreates(h.controller, func(string) bool { return true })
	for range 3 {
		h.reconcile()
	}
	wf := h.stored()
	require.Equal(t, wfv1.WorkflowSucceeded, wf.Status.Phase)
	require.NotNil(t, artGCErrorConditionOf(wf), "the artifact GC failed")
	assert.NotContains(t, wf.Finalizers, common.FinalizerActors)
	assert.Empty(t, h.rt.Actors("default"))
}

// artGCErrorConditionOf is the workflow's artifact GC error condition, or
// nil.
func artGCErrorConditionOf(wf *wfv1.Workflow) *wfv1.Condition {
	for i, c := range wf.Status.Conditions {
		if c.Type == wfv1.ConditionTypeArtifactGCError {
			return &wf.Status.Conditions[i]
		}
	}
	return nil
}

// A workflow deleted while its actor step runs has its actor deleted, and
// its actors finalizer removed.
func TestActorCleanupOfDeletedWorkflow(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	require.NotNil(t, create.ActorTask, create.Message)
	h.handOut(create.ID)
	h.reconcile()
	require.Len(t, h.rt.Actors("default"), 1)
	h.updateStored(func(wf *wfv1.Workflow) {
		now := metav1.Now()
		wf.DeletionTimestamp = &now
	})
	h.reconcile()
	h.reconcile()
	assert.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
	assert.Empty(t, h.rt.Actors("default"))
}

// A delete the runtime refuses, not for a transient reason, keeps the
// finalizer and names the actor in an ActorCleanupBlocked event; the
// delete is tried again.
func TestActorCleanupBlockedByDeleteError(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.runStep("create")
	h.runStep("join")
	require.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
	name := create.ActorTask.ActorName
	h.events()
	h.rt.FailNext(fake.OpDelete, errors.New("permission denied"))
	h.reconcile()
	assert.Contains(t, h.stored().Finalizers, common.FinalizerActors)
	assert.Equal(t, []string{name}, h.rt.Actors("default"))
	blocked := eventWithReason(h.events(), "ActorCleanupBlocked")
	assert.Contains(t, blocked, "cannot delete the workflow's actors: actor "+name+": permission denied;")

	h.reconcile()
	assert.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
	assert.Empty(t, h.rt.Actors("default"))
}

// A workflow whose execution spec cannot be resolved, which fails it, keeps
// its actors, as their actorGC strategy is unknown, until the abandon
// annotation releases them.
func TestActorCleanupWithoutExecSpec(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	require.NotNil(t, create.ActorTask, create.Message)
	h.handOut(create.ID)
	h.reconcile()
	h.updateStored(func(wf *wfv1.Workflow) {
		wf.Spec.Arguments.Parameters = []wfv1.Parameter{{Name: "unset"}}
	})
	h.events()
	h.reconcile()
	require.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
	assert.Contains(t, h.stored().Finalizers, common.FinalizerActors)
	assert.Len(t, h.rt.Actors("default"), 1)
	assert.Contains(t, eventWithReason(h.events(), "ActorCleanupBlocked"), "the workflow's spec cannot be resolved, so its actorGC strategy is unknown")

	h.annotateAbandon("true")
	h.reconcile()
	assert.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
	assert.Len(t, h.rt.Actors("default"), 1, "left in the runtime")
}

// The last step's actor is deleted as it is when the workflow completes: a
// snapshot of it would only be thrown away. Under actorGC Retain it is kept,
// so it is suspended, and so is an actor that a step still to come uses.
func TestActorNotSuspendedBeforeDeletion(t *testing.T) {
	h := newActorHarness(t, keyedAndOwnSteps)
	create := h.runStep("create")
	h.runStep("lint")
	h.reconcile()
	require.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
	assert.Equal(t, 1, actorCalls(h.rt, fake.OpSuspend, create.ActorTask.ActorName), "suspended while another step runs")

	for strategy, suspends := range map[wfv1.ActorGCStrategy]bool{wfv1.ActorGCOnWorkflowCompletion: false, wfv1.ActorGCRetain: true} {
		t.Run(string(strategy), func(t *testing.T) {
			h := newActorHarness(t, withActorGC(keyedSteps, strategy))
			h.runStep("create")
			h.runStep("join")
			for range 3 {
				h.reconcile()
			}
			require.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
			assert.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
			assert.Equal(t, suspends, countCalls(h.rt, fake.OpSuspend) > 0)
			assert.Equal(t, !suspends, len(h.rt.Actors("default")) == 0)
		})
	}
}

// delayQueue records how long the workflows queued for later wait.
type delayQueue struct {
	workqueue.TypedRateLimitingInterface[string]
	mu     sync.Mutex
	delays []time.Duration
}

func (q *delayQueue) AddAfter(key string, d time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.delays = append(q.delays, d)
	q.TypedRateLimitingInterface.AddAfter(key, d)
}

// take returns the delays recorded since it was last called.
func (q *delayQueue) take() []time.Duration {
	q.mu.Lock()
	defer q.mu.Unlock()
	delays := q.delays
	q.delays = nil
	return delays
}

// While Agent Substrate is unavailable, a finished workflow with many actors
// tries again once in a while, and logs it once, not per actor.
func TestActorCleanupBacksOffWhileUnavailable(t *testing.T) {
	queue := &delayQueue{}
	h := newActorHarness(t, keyedSteps, queue)
	h.runStep("create")
	h.runStep("join")
	h.updateStored(func(wf *wfv1.Workflow) {
		for i := range 5 {
			wf.Status.Actors = append(wf.Status.Actors, wfv1.ActorStatus{Name: fmt.Sprintf("a%d", i), Key: fmt.Sprintf("k%d", i), Scope: "argo-default", State: wfv1.ActorSuspended})
		}
	})
	down := actors.Unavailable(errors.New("connection refused"))
	h.rt.FailNext(fake.OpDelete, down, down, down, down, down, down)
	h.reconcileOnce()
	h.runCalls()

	hook := logging.NewTestHook()
	ctx := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Info, logging.JSON, hook))
	for range 2 {
		hook.Reset()
		queue.take()
		h.woc = newWorkflowOperationCtx(ctx, h.stored(), h.controller)
		h.woc.log = h.woc.log.WithField("test", "true")
		h.woc.operate(ctx)
		warnings := 0
		for _, e := range hook.AllEntries() {
			if e.Level == logging.Warn {
				warnings++
			}
		}
		assert.Equal(t, 1, warnings, "%v", hook.AllEntries())
	}
	delays := queue.take()
	require.NotEmpty(t, delays)
	assert.GreaterOrEqual(t, slices.Min(delays), actorCleanupUnavailableInterval)
	assert.Contains(t, h.stored().Finalizers, common.FinalizerActors)
}

// A completed workflow that is reconciled for its actors only has no
// artifact GC finalizer to remove, and its log doesn't say it removes one.
func TestActorCleanupRemovesNoArtifactGCFinalizer(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.runStep("create")
	h.endLastStep("join")
	require.Equal(t, []string{common.FinalizerActors}, h.stored().Finalizers)

	hook := logging.NewTestHook()
	ctx := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Info, logging.JSON, hook))
	woc := newWorkflowOperationCtx(ctx, h.stored(), h.controller)
	woc.log = woc.log.WithField("test", "true")
	woc.operate(ctx)
	require.NotEmpty(t, hook.AllEntries())
	for _, e := range hook.AllEntries() {
		assert.NotContains(t, e.Msg, "removing artifact GC finalizer")
	}
}
