package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/actorcalls"
)

// retriedJoin creates the actor of key s, then runs fix in it with the
// retryStrategy given.
func retriedJoin(retryStrategy string) string {
	return actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: fix
        template: fix-retried
` + actorTemplates + `
  - name: fix-retried
    retryStrategy:
` + retryStrategy + `
    actor:
      key: s
      command: [true]
`)
}

// countCalls counts the runtime calls of op.
func countCalls(rt *fake.Runtime, op fake.Op) int {
	n := 0
	for _, c := range rt.Calls() {
		if c.Op == op {
			n++
		}
	}
	return n
}

// countStarts counts the Start calls made on rt.
func countStarts(rt *fake.Runtime) int {
	n := 0
	for _, c := range rt.Calls() {
		if c.Op == fake.OpStart {
			n++
		}
	}
	return n
}

// failAttempt dispatches the attempt, writes value under key in its actor as
// the step would, and fails it.
func (h *actorHarness) failAttempt(name, value string) *wfv1.NodeStatus {
	h.t.Helper()
	node := h.dispatch(name)
	require.NotNil(h.t, node.ActorTask, "%s: %s", name, node.Message)
	h.handOut(node.ID)
	require.NoError(h.t, h.rt.Write(h.ref(node.ActorTask.ActorName), "state", value))
	h.complete(node.ID, wfv1.NodeFailed, "main: Error (exit code 1)")
	h.reconcile()
	return node
}

const retryNotice = `retrying in actor for key "s", reverted to its checkpoint from before attempt 1`

func TestActorRetryRevertsToCheckpoint(t *testing.T) {
	h := newActorHarness(t, retriedJoin("      limit: 2"))
	create := h.dispatch("create")
	h.handOut(create.ID)
	name := create.ActorTask.ActorName
	require.NoError(t, h.rt.Write(h.ref(name), "state", "base"))
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	h.reconcile()

	first := h.failAttempt("fix(0)", "broken")
	retry := h.node("fix")
	rec := h.sRecord()
	require.NotNil(t, rec.Checkpoint, "a step with a retryStrategy checkpoints a reused actor before attempt 1")
	assert.Equal(t, retry.ID, rec.Checkpoint.NodeID)
	assert.Positive(t, rec.Checkpoint.Generation)
	status, err := h.rt.Status(h.ctx(), h.ref(name))
	require.NoError(t, err)
	assert.Equal(t, actors.StateSuspended, status.State, "reverted, and not yet resumed for the next attempt")
	v, _ := h.rt.Read(h.ref(name), "state")
	assert.Equal(t, "base", v, "the failed attempt's changes are reverted at once")
	assert.Equal(t, name, first.ActorTask.ActorName)

	second := h.dispatch("fix(1)")
	require.NotNil(t, second.ActorTask, second.Message)
	assert.Equal(t, name, second.ActorTask.ActorName, "the retry runs in the reverted actor")
	assert.Equal(t, retryNotice, second.Message)
	h.handOut(second.ID)
	h.complete(second.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	assert.Equal(t, wfv1.NodeSucceeded, h.node("fix").Phase)
	assert.Equal(t, retryNotice, h.node("fix(1)").Message)
	assert.Equal(t, 1, countCalls(h.rt, fake.OpCheckpoint), "checkpoint only before attempt 1")
	h.reconcile()
	rec = h.sRecord()
	assert.Nil(t, rec.Checkpoint, "the checkpoint is dropped once the Retry node has ended and its actor is settled")
}

func TestActorRetryFinalFailureReverts(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: fix
        template: fix-retried
        continueOn:
          failed: true
    - - name: join
        template: join
`+actorTemplates+`
  - name: fix-retried
    retryStrategy:
      limit: 1
    actor:
      key: s
      command: [true]
`))
	create := h.dispatch("create")
	h.handOut(create.ID)
	name := create.ActorTask.ActorName
	require.NoError(t, h.rt.Write(h.ref(name), "state", "base"))
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	h.failAttempt("fix(0)", "broken")
	h.failAttempt("fix(1)", "broken again")
	assert.Equal(t, wfv1.NodeFailed, h.node("fix").Phase)
	v, _ := h.rt.Read(h.ref(name), "state")
	assert.Equal(t, "base", v, "the final failed attempt is reverted too")
	join := h.dispatch("join")
	require.NotNil(t, join.ActorTask, "a later joiner runs on the base: %s", join.Message)
}

func TestActorRetryGenerationMismatch(t *testing.T) {
	h := newActorHarness(t, retriedJoin("      limit: 3"))
	h.runStep("create")
	first := h.dispatch("fix(0)")
	h.handOut(first.ID)
	// The actor's durable snapshot moves past the checkpoint.
	ref := h.ref(first.ActorTask.ActorName)
	require.NoError(t, h.rt.Suspend(h.ctx(), ref))
	h.complete(first.ID, wfv1.NodeFailed, "main: Error (exit code 1)")
	h.reconcile()
	retry := h.node("fix")
	assert.Equal(t, wfv1.NodeFailed, retry.Phase, "the step is not retried")
	assert.Regexp(t, `^cannot revert actor for key "s": its snapshot moved past the checkpoint taken before this step \(expected generation \d+, found \d+\)$`, retry.Message)
	assert.Len(t, retry.Children, 1)
	rec := h.sRecord()
	assert.Nil(t, rec.Checkpoint, "the actor is left as the failure left it")
	_, err := h.rt.Status(h.ctx(), ref)
	assert.NoError(t, err)
}

func TestActorRetryRecreatesCreatedActor(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create-retried
  - name: create-retried
    retryStrategy:
      limit: 1
    actor:
      key: s
      image: `+actorImage+`
      command: [true]
`))
	first := h.failAttempt("create(0)", "broken")
	old := first.ActorTask.ActorName
	assert.NotContains(t, h.rt.Actors("default"), old, "the actor the failed attempt created is deleted")
	second := h.dispatch("create(1)")
	require.NotNil(t, second.ActorTask, second.Message)
	assert.NotEqual(t, old, second.ActorTask.ActorName, "and created again under a new name")
	recs := h.stored().Status.Actors
	require.Len(t, recs, 1, "the key keeps one record")
	assert.Equal(t, second.ActorTask.ActorName, recs[0].Name, "the new actor's, in place of the deleted one's")
	_, found := h.rt.Read(h.ref(second.ActorTask.ActorName), "state")
	assert.False(t, found, "from the image")
	assert.Equal(t, 0, countCalls(h.rt, fake.OpCheckpoint), "an actor created by the step needs no checkpoint")
}

func TestActorRetryRecreatesFork(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: attempt
        template: attempt
  - name: attempt
    retryStrategy:
      limit: 1
    actor:
      key: attempt
      forkFrom: s
      command: [true]
`+actorTemplates))
	create := h.dispatch("create")
	h.handOut(create.ID)
	require.NoError(t, h.rt.Write(h.ref(create.ActorTask.ActorName), "state", "base"))
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	first := h.failAttempt("attempt(0)", "broken")
	second := h.dispatch("attempt(1)")
	require.NotNil(t, second.ActorTask, second.Message)
	assert.NotEqual(t, first.ActorTask.ActorName, second.ActorTask.ActorName)
	v, _ := h.rt.Read(h.ref(second.ActorTask.ActorName), "state")
	assert.Equal(t, "base", v, "the fork is created again from its source")
}

// retryStrategy {limit: 0} is a retryStrategy like any other: the actor is
// checkpointed before the step, and its final failure reverts it.
func TestActorRetryLimitZero(t *testing.T) {
	h := newActorHarness(t, retriedJoin("      limit: 0"))
	create := h.dispatch("create")
	h.handOut(create.ID)
	name := create.ActorTask.ActorName
	require.NoError(t, h.rt.Write(h.ref(name), "state", "base"))
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	h.failAttempt("fix(0)", "broken")
	assert.Equal(t, 1, countCalls(h.rt, fake.OpCheckpoint), "limit 0 takes a checkpoint")
	assert.Equal(t, wfv1.NodeFailed, h.node("fix").Phase)
	v, _ := h.rt.Read(h.ref(name), "state")
	assert.Equal(t, "base", v, "and its final failure is reverted")
}

func TestActorRetryAfterCrash(t *testing.T) {
	h := newActorHarness(t, retriedJoin("      limit: 1\n      retryPolicy: Always"))
	h.runStep("create")
	first := h.dispatch("fix(0)")
	h.handOut(first.ID)
	require.NoError(t, h.rt.Crash(h.ref(first.ActorTask.ActorName), "OOMKilled"))
	h.reconcile()
	assert.Equal(t, wfv1.NodeError, h.node("fix(0)").Phase)
	assert.Len(t, h.node("fix").Children, 1, "the next attempt waits for the revert")
	h.runCalls()
	status, err := h.rt.Status(h.ctx(), h.ref(first.ActorTask.ActorName))
	require.NoError(t, err)
	assert.Equal(t, actors.StateSuspended, status.State, "a crashed actor is reverted to its checkpoint")
	second := h.dispatch("fix(1)")
	require.NotNil(t, second.ActorTask, second.Message)
}

// The backstop ends a step whose task did not end by its deadline, and the
// step's actor is reverted to its checkpoint like after any failed attempt.
func TestActorBackstopReverts(t *testing.T) {
	h := newActorHarness(t, retriedJoin("      limit: 1"), noGrace)
	create := h.dispatch("create")
	h.handOut(create.ID)
	name := create.ActorTask.ActorName
	require.NoError(t, h.rt.Write(h.ref(name), "state", "base"))
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	first := h.dispatch("fix(0)")
	h.handOut(first.ID)
	require.NoError(t, h.rt.Write(h.ref(name), "state", "broken"))
	h.reconcile()
	h.updateStored(func(wf *wfv1.Workflow) {
		n := wf.Status.Nodes[first.ID]
		n.ActorTask.Deadline = &metav1.Time{Time: time.Now().Add(-time.Second)}
		wf.Status.Nodes[first.ID] = n
	})
	h.reconcile()
	assert.Equal(t, wfv1.NodeFailed, h.node("fix(0)").Phase)
	assert.Equal(t, common.DeadlineExceededMessage, h.node("fix(0)").Message)
	h.reconcile()
	v, _ := h.rt.Read(h.ref(name), "state")
	assert.Equal(t, "base", v, "the backstop reverts a step that holds a checkpoint")
}

// A checkpoint whose snapshot is not stored yet is polled: the task is
// offered only once the snapshot is stored and the checkpoint is recorded.
func TestActorRetryWaitsForCheckpoint(t *testing.T) {
	h := newActorHarness(t, retriedJoin("      limit: 1"))
	uploads := &slowUploads{Runtime: h.rt}
	h.setRuntime(uploads, testActorsConfig())
	create := h.dispatch("create")
	h.handOut(create.ID)
	// fix(0) starts in the reconcile that ends create.
	uploads.pending.Store(true)
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	for range 3 {
		h.reconcile()
	}
	fix := h.node("fix(0)")
	assert.Equal(t, wfv1.NodePending, fix.Phase)
	assert.Equal(t, actorcalls.CheckpointMessage, fix.Message)
	assert.Nil(t, fix.ActorTask, "not offered before the checkpoint is stored")
	assert.Nil(t, h.sRecord().Checkpoint)

	uploads.pending.Store(false)
	fix = h.dispatch("fix(0)")
	require.NotNil(t, fix.ActorTask, fix.Message)
	require.NotNil(t, h.sRecord().Checkpoint)
	assert.Positive(t, h.sRecord().Checkpoint.Generation)
}

// A reverted actor resumes only once the lost attempt's task has left the
// task set, so argo-agent doesn't hand it out again.
func TestActorRetryWaitsForLostTask(t *testing.T) {
	h := newActorHarness(t, retriedJoin("      limit: 1"))
	h.runStep("create")
	first := h.dispatch("fix(0)")
	require.NotNil(t, first.ActorTask, first.Message)
	h.handOut(first.ID)
	h.complete(first.ID, wfv1.NodeFailed, "main: Error (exit code 1)")
	// One operation, which asks for the revert: the next one applies it,
	// and would start the next attempt.
	h.reconcileOnce()

	// The task set still offers the lost attempt's task, as a lagging
	// task set would.
	ts := h.taskSet()
	ts.Spec.ActorDispatch[first.ID] = wfv1.ActorTask{ActorName: first.ActorTask.ActorName}
	updated, err := h.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(ts.Namespace).Update(h.ctx(), ts, metav1.UpdateOptions{})
	require.NoError(t, err)
	waitForInformer(h.ctx(), h.controller.wfTaskSetInformer.Informer(), updated, func(obj any) bool {
		_, ok := obj.(*wfv1.WorkflowTaskSet).Spec.ActorDispatch[first.ID]
		return ok
	})
	startsBefore := countCalls(h.rt, fake.OpStart)
	h.reconcile()
	second := h.node("fix(1)")
	assert.Equal(t, "waiting for the previous attempt's task to leave the task set", second.Message)
	assert.Nil(t, second.ActorTask)
	assert.Equal(t, startsBefore, countCalls(h.rt, fake.OpStart), "the reverted actor is not resumed")

	ts = h.taskSet()
	delete(ts.Spec.ActorDispatch, first.ID)
	updated, err = h.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(ts.Namespace).Update(h.ctx(), ts, metav1.UpdateOptions{})
	require.NoError(t, err)
	waitForInformer(h.ctx(), h.controller.wfTaskSetInformer.Informer(), updated, func(obj any) bool {
		_, ok := obj.(*wfv1.WorkflowTaskSet).Spec.ActorDispatch[first.ID]
		return !ok
	})
	second = h.dispatch("fix(1)")
	require.NotNil(t, second.ActorTask, second.Message)
}

// A retry whose previous attempt's task could not be removed from the task
// set removes it once it can, though nothing else changes the workflow.
func TestActorRetryRemovesLostTaskAgain(t *testing.T) {
	for name, tt := range map[string]struct {
		patchErr error
		message  string
	}{
		"Transient": {
			patchErr: apierr.NewServiceUnavailable("try again"),
			message:  actorTaskOfferedMessage,
		},
		"Forbidden": {
			patchErr: apierr.NewForbidden(schema.GroupResource{Group: workflow.Group, Resource: "workflowtasksets/status"}, "my-wf", errors.New("no patch")),
			message:  actorTaskOfferedMessage + `: failed patching taskset: workflowtasksets/status.argoproj.io "my-wf" is forbidden: no patch`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newActorHarness(t, retriedJoin("      limit: 1"))
			h.runStep("create")
			first := h.dispatch("fix(0)")
			require.NotNil(t, first.ActorTask, first.Message)
			h.handOut(first.ID)

			patchErr := tt.patchErr
			var patches []string
			h.controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("patch", "workflowtasksets", func(action k8stesting.Action) (bool, runtime.Object, error) {
				patches = append(patches, string(action.(k8stesting.PatchAction).GetPatch()))
				return patchErr != nil && action.GetSubresource() == "status", nil, patchErr
			})
			h.complete(first.ID, wfv1.NodeFailed, "main: Error (exit code 1)")
			for range 5 {
				h.reconcile()
			}
			assert.Equal(t, tt.message, h.node("fix(1)").Message)
			require.Contains(t, h.taskSet().Spec.ActorDispatch, first.ID)

			patchErr, patches = nil, nil
			h.reconcileOnce()
			require.NotEmpty(t, patches)
			assert.JSONEq(t, fmt.Sprintf(`{"status": {"nodes": {%q: null}}}`, first.ID), patches[0], "only the task waited for is removed")
			ts := h.taskSet()
			require.NotContains(t, ts.Spec.ActorDispatch, first.ID)
			assert.NotContains(t, ts.Spec.Tasks, first.ID)
			waitForInformer(h.ctx(), h.controller.wfTaskSetInformer.Informer(), ts, func(obj any) bool {
				_, ok := obj.(*wfv1.WorkflowTaskSet).Spec.ActorDispatch[first.ID]
				return !ok
			})
			second := h.dispatch("fix(1)")
			require.NotNil(t, second.ActorTask, second.Message)
			assert.Equal(t, retryNotice, second.Message)
		})
	}
}

// A creator's final failure deletes its actor and resets the key, so a
// later step creates it afresh.
func TestActorRetryFinalFailureOfCreatorResetsKey(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create-retried
        continueOn:
          failed: true
    - - name: again
        template: create
  - name: create-retried
    retryStrategy:
      limit: 0
    actor:
      key: s
      image: `+actorImage+`
      command: [true]
`+actorTemplates))
	first := h.failAttempt("create(0)", "broken")
	assert.Equal(t, wfv1.NodeFailed, h.node("create").Phase)
	assert.NotContains(t, h.rt.Actors("default"), first.ActorTask.ActorName)
	again := h.runStep("again")
	assert.NotEqual(t, first.ActorTask.ActorName, again.ActorTask.ActorName)
	assert.Equal(t, wfv1.NodeSucceeded, again.Phase, again.Message)
	_, found := h.rt.Read(h.ref(again.ActorTask.ActorName), "state")
	assert.False(t, found, "created afresh from the image")
}

// The final failure of a retried step that created its key's actor leaves
// the key as never created: one record, Deleted and never run, and no record
// for an attempt that never runs.
func TestActorRetryFinalFailureOfCreatorLeavesNoSpareRecord(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create-retried
  - name: create-retried
    retryStrategy:
      limit: 1
    actor:
      key: s
      image: `+actorImage+`
      command: [true]
`))
	h.failAttempt("create(0)", "broken")
	last := h.failAttempt("create(1)", "broken")
	for range 2 {
		h.reconcile()
	}
	assert.Equal(t, wfv1.NodeFailed, h.node("create").Phase)
	recs := h.stored().Status.Actors
	require.Len(t, recs, 1)
	assert.Equal(t, wfv1.ActorStatus{Name: last.ActorTask.ActorName, Key: "s", State: wfv1.ActorDeleted, StepCount: 0, LastNodeID: last.ID, Image: actorImage, Resources: recs[0].Resources}, recs[0])
	assert.Empty(t, h.rt.Actors("default"))
}

// A checkpoint the runtime refuses fails the attempt with the reason, and
// records what it found of the actor.
func TestActorRetryCheckpointErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		message string
		state   wfv1.ActorState
	}{
		{"refused", errors.New("checkpoint refused"), "checkpoint refused", ""},
		{"crashed", fmt.Errorf("OOMKilled: %w", actors.ErrCrashed), "actor crashed: OOMKilled: actor crashed", wfv1.ActorCrashed},
		{"missing", actors.ErrNotFound, `actor key "s" has run and is now missing; it is not created again`, wfv1.ActorDeleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newActorHarness(t, retriedJoin("      limit: 1"))
			// fix takes create's actor over as create ends, and checkpoints
			// it at once.
			h.rt.FailNext(fake.OpCheckpoint, tc.err)
			create := h.dispatch("create")
			h.handOut(create.ID)
			h.complete(create.ID, wfv1.NodeSucceeded, "")
			h.reconcile()
			fix := h.node("fix(0)")
			assert.Equal(t, wfv1.NodeError, fix.Phase)
			assert.Equal(t, tc.message, fix.Message)
			assert.Nil(t, fix.ActorTask, "not offered")
			assert.Nil(t, h.sRecord().Checkpoint)
			if tc.state != "" {
				assert.Equal(t, tc.state, h.sRecord().State)
			}
		})
	}
}

// A checkpoint that fails for a transient reason is tried again: the attempt
// waits, and is offered once the checkpoint is taken.
func TestActorRetryCheckpointRetried(t *testing.T) {
	h := newActorHarness(t, retriedJoin("      limit: 1"))
	h.rt.FailNext(fake.OpCheckpoint, actors.Transient(errors.New("actor is suspending")))
	create := h.dispatch("create")
	h.handOut(create.ID)
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	fix := h.node("fix(0)")
	assert.Equal(t, wfv1.NodePending, fix.Phase, fix.Message)
	assert.Nil(t, fix.ActorTask, "not offered before the checkpoint is taken")
	assert.Nil(t, h.sRecord().Checkpoint)
	fix = h.dispatch("fix(0)")
	require.NotNil(t, fix.ActorTask, fix.Message)
	require.NotNil(t, h.sRecord().Checkpoint)
	assert.Positive(t, h.sRecord().Checkpoint.Generation)
	assert.Equal(t, 2, countCalls(h.rt, fake.OpCheckpoint), "asked again")
}

// slowUploads is a runtime whose snapshots are not stored yet while pending
// is set.
type slowUploads struct {
	*fake.Runtime
	pending atomic.Bool
}

func (r *slowUploads) Checkpoint(ctx context.Context, ref actors.ActorRef) (int64, bool, error) {
	gen, stored, err := r.Runtime.Checkpoint(ctx, ref)
	return gen, stored && !r.pending.Load(), err
}

// zeroCheckpoints is a runtime whose checkpoints have generation 0, which a
// record keeps for an actor the step created.
type zeroCheckpoints struct{ *fake.Runtime }

func (zeroCheckpoints) Checkpoint(context.Context, actors.ActorRef) (int64, bool, error) {
	return 0, true, nil
}

// A checkpoint of generation 0 fails the attempt: it would read as an actor
// the step created, which a failed attempt deletes.
func TestActorRetryCheckpointGenerationZero(t *testing.T) {
	h := newActorHarness(t, retriedJoin("      limit: 1"))
	h.setRuntime(zeroCheckpoints{h.rt}, testActorsConfig())
	create := h.dispatch("create")
	h.handOut(create.ID)
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	fix := h.node("fix(0)")
	assert.Equal(t, wfv1.NodeError, fix.Phase)
	assert.Equal(t, `cannot checkpoint actor for key "s": the runtime returned snapshot generation 0`, fix.Message)
	assert.Nil(t, fix.ActorTask, "not offered")
	assert.Nil(t, h.sRecord().Checkpoint)
}

// A revert that fails for a transient reason is tried again, and the next
// attempt waits for it.
func TestActorRetryRevertRetried(t *testing.T) {
	h := newActorHarness(t, retriedJoin("      limit: 1"))
	create := h.dispatch("create")
	h.handOut(create.ID)
	name := create.ActorTask.ActorName
	require.NoError(t, h.rt.Write(h.ref(name), "state", "base"))
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	h.rt.FailNext(fake.OpRevert, actors.Transient(errors.New("actor is suspending")))
	h.failAttempt("fix(0)", "broken")
	v, _ := h.rt.Read(h.ref(name), "state")
	assert.Equal(t, "broken", v, "not reverted yet")
	assert.Len(t, h.node("fix").Children, 1, "the next attempt waits for the revert")
	h.reconcile()
	v, _ = h.rt.Read(h.ref(name), "state")
	assert.Equal(t, "base", v, "reverted at a later reconcile")
	second := h.dispatch("fix(1)")
	require.NotNil(t, second.ActorTask, second.Message)
	assert.Equal(t, name, second.ActorTask.ActorName)
}

// A revert that finds the actor gone records it as deleted: the next
// attempt fails, as an actor that ran is never created again.
func TestActorRetryRevertFindsActorMissing(t *testing.T) {
	h := newActorHarness(t, retriedJoin("      limit: 1"))
	h.runStep("create")
	h.rt.FailNext(fake.OpRevert, actors.ErrNotFound)
	first := h.failAttempt("fix(0)", "broken")
	assert.Equal(t, wfv1.ActorDeleted, h.actor(first.ActorTask.ActorName).State)
	second := h.dispatch("fix(1)")
	assert.Equal(t, wfv1.NodeError, second.Phase)
	assert.Equal(t, `actor key "s" has run and is now missing; it is not created again`, second.Message)
}

// An actor that can no longer be restored, as the runtime was removed or no
// longer serves its namespace, ends the Retry node with the reason, rather
// than leave the next attempt waiting for it.
func TestActorRetryEndsWhenActorCannotBeRestored(t *testing.T) {
	const always = "      limit: 5\n      retryPolicy: Always"
	for name, tc := range map[string]struct {
		manifest string
		step     string
		change   func(h *actorHarness)
		reason   string
	}{
		"runtime removed": {retriedJoin(always), "fix", func(h *actorHarness) { h.setRuntime(nil, nil) }, actorRuntimeNotConfiguredMessage},
		"revert refused":  {retriedJoin(always), "fix", func(h *actorHarness) { h.rt.FailNext(fake.OpRevert, errors.New("the snapshot is corrupt")) }, "the snapshot is corrupt"},
		"actor created by the attempt": {actorWorkflow(`
  - name: main
    steps:
    - - name: make
        template: make
  - name: make
    retryStrategy:
` + always + `
    actor:
      key: s
      image: ` + actorImage + `
      command: [true]
`), "make", func(h *actorHarness) { h.rt.FailNext(fake.OpDelete, errors.New("permission denied")) }, "permission denied"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newActorHarness(t, tc.manifest)
			if tc.step == "fix" {
				h.runStep("create")
			}
			first := h.dispatch(tc.step + "(0)")
			require.NotNil(t, first.ActorTask, first.Message)
			h.handOut(first.ID)
			h.reconcile()
			tc.change(h)
			h.complete(first.ID, wfv1.NodeFailed, "main: Error (exit code 1)")
			for range 3 {
				h.reconcile()
			}
			retry := h.node(tc.step)
			assert.True(t, retry.FailedOrError(), "%s: %s", retry.Phase, retry.Message)
			assert.Contains(t, retry.Message, `cannot restore actor for key "s" for the next attempt: `)
			assert.Contains(t, retry.Message, tc.reason)
			assert.Len(t, retry.Children, 1, "no attempt runs in an actor that is not restored")
			assert.Equal(t, retry.Phase, wfv1.NodePhase(h.stored().Status.Phase), "the workflow ends")
		})
	}
}

// A step that waits for the actor of a failed attempt to be restored, here
// the exit handler of a stopped workflow, is looked at again only after
// DEFAULT_REQUEUE_TIME while the revert keeps failing for a transient reason,
// and soon once it is done.
func TestActorRestoreWaitRateLimited(t *testing.T) {
	requeued := &requeues{}
	h := newActorHarness(t, strings.Replace(retriedJoin("      limit: 5"), "spec:\n", "spec:\n  onExit: join\n", 1), noGrace, pollHourly, func(q workqueue.TypedRateLimitingInterface[string]) workqueue.TypedRateLimitingInterface[string] {
		requeued.TypedRateLimitingInterface = q
		return requeued
	})
	h.runStep("create")
	fix := h.dispatch("fix(0)")
	require.NotNil(t, fix.ActorTask, fix.Message)
	h.handOut(fix.ID)
	h.reconcile()
	h.rt.FailNext(fake.OpRevert, slices.Repeat([]error{actors.Transient(errors.New("actor is suspending"))}, 3)...)
	h.complete(fix.ID, wfv1.NodeFailed, "main: Error (exit code 1)")
	h.shutdown(wfv1.ShutdownStrategyStop)
	const restoring = "restoring the actor before the retry"
	requeued.take()
	reverts := func() int { return countCalls(h.rt, fake.OpRevert) }
	exitMessage := func() string {
		if exit := h.stored().Status.Nodes.FindByDisplayName("actors.onExit"); exit != nil {
			return exit.Message
		}
		return ""
	}
	waited := 0
	for reverts() < 3 {
		h.reconcileOnce()
		if exitMessage() == restoring {
			waited++
		}
		h.runCalls()
	}
	h.reconcileOnce() // takes the third failure
	require.Equal(t, restoring, exitMessage())
	require.Positive(t, waited, "also while the call is out")
	limited, after := requeued.take()
	assert.Positive(t, limited)
	for _, delay := range after {
		assert.GreaterOrEqual(t, delay, h.controller.requeueTime, "a failing revert is not tried again soon")
	}

	h.reconcileOnce() // asks again
	h.runCalls()
	require.Equal(t, 4, reverts())
	require.Eventually(t, func() bool {
		_, after := requeued.take()
		return slices.Contains(after, actorRequeueDelay)
	}, 10*time.Second, time.Millisecond, "looked at soon after the revert succeeded")
	exit := h.dispatch("actors.onExit")
	require.NotNil(t, exit.ActorTask, "%s: %s", exit.Phase, exit.Message)
	assert.Equal(t, fix.ActorTask.ActorName, exit.ActorTask.ActorName, "the exit handler runs in the restored actor")
}

// createBase runs create, whose actor of key s then holds the state base, and
// returns the actor's name.
func (h *actorHarness) createBase(name string) string {
	h.t.Helper()
	create := h.dispatch(name)
	require.NotNil(h.t, create.ActorTask, create.Message)
	h.handOut(create.ID)
	require.NoError(h.t, h.rt.Write(h.ref(create.ActorTask.ActorName), "state", "base"))
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	return create.ActorTask.ActorName
}

// An actor that Start finds crashed, once its checkpoint is taken, is
// reverted to it like one that crashes under a step.
func TestActorRetryAfterCrashFoundByStart(t *testing.T) {
	h := newActorHarness(t, retriedJoin("      limit: 1\n      retryPolicy: Always"))
	name := h.createBase("create")
	for range 6 {
		if h.sRecord().Checkpoint != nil {
			break
		}
		h.reconcileOnce()
		h.runCalls()
	}
	require.NotNil(t, h.sRecord().Checkpoint)
	require.Nil(t, h.node("fix(0)").ActorTask)
	require.NoError(t, h.rt.Crash(h.ref(name), "OOMKilled"))
	first := h.dispatch("fix(0)")
	require.Equal(t, wfv1.NodeError, first.Phase, first.Message)
	assert.Contains(t, first.Message, "actor crashed: ")
	second := h.dispatch("fix(1)")
	require.NotNil(t, second.ActorTask, second.Message)
	assert.Equal(t, name, second.ActorTask.ActorName)
	v, _ := h.rt.Read(h.ref(name), "state")
	assert.Equal(t, "base", v)
}

// A retryStrategy from templateDefaults restarts a step from its checkpoint
// like the template's own.
func TestActorRetryStrategyFromTemplateDefaults(t *testing.T) {
	h := newActorHarness(t, strings.Replace(actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: fix
        template: fix
`+actorTemplates), "spec:\n", "spec:\n  templateDefaults:\n    retryStrategy: {limit: 1}\n", 1))
	name := h.createBase("create(0)")
	h.failAttempt("fix(0)", "broken")
	require.NotNil(t, h.sRecord().Checkpoint)
	v, _ := h.rt.Read(h.ref(name), "state")
	assert.Equal(t, "base", v, "the failed attempt's changes are reverted")
}

// Only an attempt whose actor was reverted says so: not the first, whatever
// else its Retry node runs, nor one that creates its actor again.
func TestActorRetryNoticeOnlyWhenReverted(t *testing.T) {
	t.Run("FirstAttemptWithHook", func(t *testing.T) {
		h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: fix
        template: fix-retried
        hooks:
          running:
            template: hook
            expression: steps.fix.status == "Running"
  - name: hook
    suspend: {}
  - name: fix-retried
    retryStrategy: {limit: 1}
    actor:
      key: s
      command: [true]
`+actorTemplates))
		h.runStep("create")
		fix := h.dispatch("fix(0)")
		require.NotNil(t, fix.ActorTask, fix.Message)
		require.Len(t, h.node("fix").Children, 2, "the attempt and its hook")
		assert.Empty(t, fix.Message)
	})
	t.Run("ActorCreatedAgain", func(t *testing.T) {
		h := newActorHarness(t, actorWorkflow(`
  - name: main
    retryStrategy: {limit: 1}
    actor:
      key: s
      image: `+actorImage+`
      command: [true]
`))
		h.failAttempt("actors(0)", "broken")
		second := h.dispatch("actors(1)")
		require.NotNil(t, second.ActorTask, second.Message)
		assert.Empty(t, second.Message)
	})
}
