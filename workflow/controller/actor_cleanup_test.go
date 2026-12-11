package controller

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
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
