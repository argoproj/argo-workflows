package controller

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// events drains the events recorded so far.
func (h *actorHarness) events() []string {
	recorder := h.controller.eventRecorderManager.(*testEventRecorderManager).eventRecorder
	var events []string
	for {
		select {
		case e := <-recorder.Events:
			events = append(events, e)
		default:
			return events
		}
	}
}

// eventWithReason is the first of events with reason, or "".
func eventWithReason(events []string, reason string) string {
	for _, e := range events {
		if strings.HasPrefix(e, "Warning "+reason+" ") {
			return e
		}
	}
	return ""
}

// annotate sets the workflows.argoproj.io/actors-abandon annotation on the
// stored workflow.
func (h *actorHarness) annotateAbandon(value string) {
	h.t.Helper()
	h.updateStored(func(wf *wfv1.Workflow) {
		if wf.Annotations == nil {
			wf.Annotations = map[string]string{}
		}
		wf.Annotations[common.AnnotationKeyActorsAbandon] = value
	})
}

// A completed workflow whose actors cannot be deleted keeps its finalizer,
// and the Warning event names the annotation. The annotation releases the
// finalizer without a runtime, leaves the actors where they are, and names
// them in an event.
func TestActorsAbandon(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.runStep("create")
	h.runStep("join")
	require.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
	name := h.stored().Status.Actors[0].Name
	h.events()

	h.setRuntime(nil, ActorSettings{})
	h.reconcile()
	assert.Contains(t, h.stored().Finalizers, common.FinalizerActors)
	blocked := eventWithReason(h.events(), "ActorCleanupBlocked")
	assert.Contains(t, blocked, `until the workflow is annotated workflows.argoproj.io/actors-abandon="true", which removes it and leaves them in the actor runtime`)

	h.annotateAbandon("false")
	h.reconcile()
	assert.Contains(t, h.stored().Finalizers, common.FinalizerActors, `only "true" abandons the actors`)

	h.annotateAbandon("true")
	h.reconcile()
	wf := h.stored()
	assert.NotContains(t, wf.Finalizers, common.FinalizerActors)
	assert.False(t, reconciliationNeeded(wf))
	assert.Equal(t, wfv1.ActorRunning, wf.Status.Actors[0].State, "the record is left as it was")
	assert.Equal(t, []string{name}, h.rt.Actors("default"), "the actor is left in the runtime")
	assert.Equal(t, `Warning ActorsAbandoned workflows.argoproj.io/actors-abandon is "true": removed the workflows.argoproj.io/actors finalizer and left 1 actors in the actor runtime, to be deleted there: argo-default/`+name, eventWithReason(h.events(), "ActorsAbandoned"))
}

// With a runtime, the annotation still makes no call: the actors are left
// as they are, and what the controller remembers of them is dropped.
func TestActorsAbandonMakesNoRuntimeCall(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.runStep("create")
	h.endLastStep("join")
	require.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
	holder := &h.controller.actorRuntime
	ref := h.ref(h.stored().Status.Actors[0].Name)
	require.Contains(t, holder.polledAt, ref.String())
	holder.setPrepared(ref, true)
	h.annotateAbandon("true")
	calls := len(h.rt.Calls())
	h.reconcile()
	assert.NotContains(t, holder.polledAt, ref.String())
	assert.False(t, holder.prepared(ref))
	assert.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
	assert.Len(t, h.rt.Calls(), calls)
	assert.Len(t, h.rt.Actors("default"), 1)
}

// On a running workflow the annotation changes nothing until the workflow
// completes: its actor steps run as usual, and at completion its actors are
// left instead of deleted.
func TestActorsAbandonRunningWorkflow(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	h.annotateAbandon("true")
	h.handOut(create.ID)
	h.reconcile()
	assert.Contains(t, h.stored().Finalizers, common.FinalizerActors, "kept while the workflow runs")
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	h.runStep("join")
	require.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
	h.reconcile()
	assert.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
	assert.Len(t, h.rt.Actors("default"), 1, "left, not deleted")
	assert.Zero(t, countCalls(h.rt, fake.OpDelete))
}

// The event names at most actorsAbandonedListed actors, and counts the
// rest.
func TestActorsAbandonManyActors(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.runStep("create")
	h.runStep("join")
	h.events()
	woc := h.woc
	woc.wf.Status.Actors = nil
	for i := range actorsAbandonedListed + 2 {
		woc.wf.Status.Actors = append(woc.wf.Status.Actors, wfv1.ActorStatus{Name: fmt.Sprintf("a%d", i), Scope: "argo-default", State: wfv1.ActorSuspended})
	}
	woc.wf.Status.Actors = append(woc.wf.Status.Actors, wfv1.ActorStatus{Name: "gone", Scope: "argo-default", State: wfv1.ActorDeleted})
	woc.abandonWorkflowActors(h.ctx())
	event := eventWithReason(h.events(), "ActorsAbandoned")
	assert.Contains(t, event, "left 17 actors in the actor runtime")
	assert.Contains(t, event, "argo-default/a0, argo-default/a1,")
	assert.Contains(t, event, "argo-default/a14 and 2 more (see status.actors)")
	assert.NotContains(t, event, "a15")
	assert.NotContains(t, event, "gone", "a deleted actor is not abandoned")
	assert.NotContains(t, woc.wf.GetFinalizers(), common.FinalizerActors)
}
