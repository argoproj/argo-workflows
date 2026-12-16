package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// updateStored applies change to the stored workflow.
func (h *actorHarness) updateStored(change func(wf *wfv1.Workflow)) {
	h.t.Helper()
	wf := h.stored()
	change(wf)
	_, err := h.controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Update(h.ctx(), wf, metav1.UpdateOptions{})
	require.NoError(h.t, err)
}

// shutdown stops or terminates the workflow.
func (h *actorHarness) shutdown(strategy wfv1.ShutdownStrategy) {
	h.t.Helper()
	h.updateStored(func(wf *wfv1.Workflow) { wf.Spec.Shutdown = strategy })
}

// offered reports whether the workflow's task set still offers the node's
// task: its leaving the task set is the interrupt.
func (h *actorHarness) offered(nodeID string) bool {
	h.t.Helper()
	_, ok := h.taskSet().Spec.ActorDispatch[nodeID]
	return ok
}

// agentPodKept reports whether the workflow's argo-agent pod exists and is
// not queued for deletion.
func (h *actorHarness) agentPodKept() bool {
	h.t.Helper()
	_, err := h.controller.kubeclientset.CoreV1().Pods(h.wf.Namespace).Get(h.ctx(), h.woc.getAgentPodName(), metav1.GetOptions{})
	if apierr.IsNotFound(err) {
		return false
	}
	require.NoError(h.t, err)
	return !h.controller.PodController.TestingCleanupQueued(h.wf.Namespace + "/" + h.woc.getAgentPodName() + "/deletePod")
}

// noGrace gives interrupted steps no grace period.
func noGrace(_ *fake.Runtime, s *ActorSettings) {
	s.gracePeriod = time.Nanosecond
	s.backstopSlack = time.Nanosecond
}

func TestActorTaskDispatchDeadlines(t *testing.T) {
	h := newActorHarness(t, `
metadata:
  name: actors
  namespace: default
  uid: actors-uid
spec:
  entrypoint: main
  activeDeadlineSeconds: 3600
  templates:
  - name: main
    timeout: 10m
    activeDeadlineSeconds: 120
    actor:
      image: `+actorImage+`
      command: [true]
status:
  phase: Running
  startedAt: "`+time.Now().UTC().Format(time.RFC3339)+`"
`, func(_ *fake.Runtime, s *ActorSettings) { s.gracePeriod = 45 * time.Second })
	node := h.dispatch("actors")
	require.NotNil(t, node.ActorTask, node.Message)
	require.NotNil(t, node.ActorTask.Deadline)
	assert.WithinDuration(t, time.Now().Add(120*time.Second), node.ActorTask.Deadline.Time, 5*time.Second, "activeDeadlineSeconds from when the task is offered is the earliest: one absolute deadline")
	task := h.taskSet().Spec.ActorDispatch[node.ID]
	require.NotNil(t, task.Deadline)
	assert.Equal(t, node.ActorTask.Deadline.Unix(), task.Deadline.Unix())
	require.NotNil(t, task.GracePeriod)
	assert.Equal(t, 45*time.Second, task.GracePeriod.Duration)
}

// On stop, an actor step whose task is out fails at once, as a pod step
// does, and the workflow waits for its final result. The task leaves the
// task set, which is the interrupt. The actor is settled, and argo-agent
// deleted, only after the grace period, so the interrupt reaches the
// executor, or once the executor has reported.
func TestActorStopFailsHandedOutTask(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	h.handOut(create.ID)
	h.reconcile()
	h.shutdown(wfv1.ShutdownStrategyStop)
	h.reconcile()
	h.reconcile()

	create = h.node("create")
	assert.Equal(t, wfv1.NodeFailed, create.Phase, "failed at once")
	assert.Equal(t, "Stopped with strategy 'Stop'", create.Message, "as a task set node's")
	assert.False(t, h.offered(create.ID), "the task left the task set: the interrupt")
	assert.Equal(t, wfv1.WorkflowRunning, h.stored().Status.Phase, "the workflow waits for the task's final result")
	assert.Contains(t, h.stored().Finalizers, common.FinalizerActors)
	assert.Equal(t, []string{create.ActorTask.ActorName}, h.rt.Actors("default"), "the actor is not touched during the grace period")
	status, err := h.rt.Status(h.ctx(), h.ref(create.ActorTask.ActorName))
	require.NoError(t, err)
	assert.Equal(t, actors.StateRunning, status.State)
	assert.True(t, h.agentPodKept(), "argo-agent is kept for the interrupt")

	// A late result gives the node its outputs, not its phase or message.
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	create = h.node("create")
	assert.Equal(t, wfv1.NodeFailed, create.Phase)
	assert.Equal(t, "Stopped with strategy 'Stop'", create.Message)
	assert.Equal(t, &wfv1.Outputs{ExitCode: new("0")}, create.Outputs)
	assert.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
}

func TestActorStopCleansUpAfterGrace(t *testing.T) {
	h := newActorHarness(t, keyedSteps, noGrace)
	create := h.dispatch("create")
	h.handOut(create.ID)
	h.reconcile()
	h.shutdown(wfv1.ShutdownStrategyStop)
	for range 3 {
		h.reconcile()
	}
	assert.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
	assert.Empty(t, h.rt.Actors("default"), "the actor is deleted once the grace period is over")
	assert.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
	assert.False(t, h.agentPodKept(), "then argo-agent goes")
}

// Under actorGC Retain, the keyed actor of a stopped step is suspended and
// released once the grace period is over; the one-off actor of a stopped
// step is deleted, as always.
func TestActorGCRetainStoppedSteps(t *testing.T) {
	t.Run("keyed", func(t *testing.T) {
		h := newActorHarness(t, withActorGC(keyedSteps, wfv1.ActorGCRetain), noGrace)
		create := h.dispatch("create")
		h.handOut(create.ID)
		h.reconcile()
		h.shutdown(wfv1.ShutdownStrategyStop)
		for range 3 {
			h.reconcile()
		}
		name := create.ActorTask.ActorName
		assert.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
		assert.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
		assert.Equal(t, wfv1.ActorReleased, h.actor(name).State)
		status, err := h.rt.Status(h.ctx(), h.ref(name))
		require.NoError(t, err)
		assert.Equal(t, actors.StateSuspended, status.State, "suspended after the grace period")
		assert.False(t, h.agentPodKept())
	})
	t.Run("one-off", func(t *testing.T) {
		h := newActorHarness(t, withActorGC(actorWorkflow(`
  - name: main
    actor:
      image: `+actorImage+`
      command: [sleep, "60"]
`), wfv1.ActorGCRetain), noGrace)
		node := h.dispatch("actors")
		require.NotNil(t, node.ActorTask, node.Message)
		h.handOut(node.ID)
		h.reconcile()
		h.shutdown(wfv1.ShutdownStrategyStop)
		for range 3 {
			h.reconcile()
		}
		assert.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
		assert.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
		assert.Empty(t, h.rt.Actors("default"), "a one-off actor is deleted whatever the strategy")
	})
}

func TestActorShutdownFailsTaskNotHandedOut(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	require.NotNil(t, create.ActorTask)
	require.Contains(t, h.taskSet().Spec.Tasks, create.ID)
	h.shutdown(wfv1.ShutdownStrategyTerminate)
	h.reconcile()
	create = h.node("create")
	assert.Equal(t, wfv1.NodeFailed, create.Phase, "a task not handed out has nothing to stop")
	assert.NotContains(t, h.taskSet().Spec.Tasks, create.ID)
	assert.NotContains(t, h.taskSet().Spec.ActorDispatch, create.ID)
}

func TestActorStopLetsExitHandlerRun(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
  - name: exit
    actor:
      key: s
      command: [true]
`+actorTemplates), func(*fake.Runtime, *ActorSettings) {})
	h.updateStored(func(wf *wfv1.Workflow) { wf.Spec.OnExit = "exit" })
	h.runStep("create")
	exit := h.dispatch("actors.onExit")
	require.NotNil(t, exit.ActorTask, exit.Message)
	h.handOut(exit.ID)
	h.shutdown(wfv1.ShutdownStrategyStop)
	h.reconcile()
	exit = h.node("actors.onExit")
	assert.False(t, exit.Fulfilled(), "stop lets exit handlers run")
	assert.True(t, h.offered(exit.ID))
	h.shutdown(wfv1.ShutdownStrategyTerminate)
	h.reconcile()
	exit = h.node("actors.onExit")
	assert.Equal(t, wfv1.NodeFailed, exit.Phase, "terminate fails exit handlers too")
	assert.False(t, h.offered(exit.ID))
}

// After stop, a later step on the key, here the exit handler, neither takes
// the actor over nor is offered while the stopped step's task may still
// run: it waits for the task to stop, or for the grace period to pass.
func TestActorStopExitHandlerWaitsForInterruptedTask(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
  - name: exit
    actor:
      key: s
      command: [true]
`+actorTemplates), func(*fake.Runtime, *ActorSettings) {})
	h.updateStored(func(wf *wfv1.Workflow) { wf.Spec.OnExit = "exit" })
	create := h.dispatch("create")
	require.NotNil(t, create.ActorTask, create.Message)
	h.handOut(create.ID)
	h.reconcile()
	h.shutdown(wfv1.ShutdownStrategyStop)
	for range 3 {
		h.reconcile()
	}
	assert.Equal(t, wfv1.NodeFailed, h.node("create").Phase)
	exit := h.node("actors.onExit")
	assert.Equal(t, wfv1.NodePending, exit.Phase)
	assert.Equal(t, `waiting for the interrupted task of step "create" to stop`, exit.Message)
	assert.Nil(t, exit.ActorTask, "not offered while the stopped task may still run")
	assert.Equal(t, create.ID, h.actor(create.ActorTask.ActorName).LastNodeID, "the stopped step keeps the actor")

	// The executor reports that the task stopped: the exit handler runs in
	// the actor.
	h.complete(create.ID, wfv1.NodeFailed, "interrupted")
	exit = h.dispatch("actors.onExit")
	require.NotNil(t, exit.ActorTask, exit.Message)
	assert.Equal(t, create.ActorTask.ActorName, exit.ActorTask.ActorName)
}

func TestActorWorkflowDeadlineFails(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	h.handOut(create.ID)
	h.reconcile()
	h.updateStored(func(wf *wfv1.Workflow) {
		wf.Spec.ActiveDeadlineSeconds = new(int64(1))
		wf.Status.StartedAt = metav1.NewTime(time.Now().Add(-time.Hour))
	})
	h.reconcile()
	create = h.node("create")
	assert.Equal(t, wfv1.NodeFailed, create.Phase, "failed at once")
	assert.Equal(t, common.DeadlineExceededMessage, create.Message)
	assert.False(t, h.offered(create.ID))
}

func TestActorBackstop(t *testing.T) {
	defaults := actorSettingsFromConfig(nil).withDefaults()
	grace := defaults.gracePeriod + defaults.backstopSlack
	t.Run("Deadline", func(t *testing.T) {
		h := newActorHarness(t, keyedSteps)
		create := h.dispatch("create")
		h.handOut(create.ID)
		h.reconcile()
		h.updateStored(func(wf *wfv1.Workflow) {
			n := wf.Status.Nodes[create.ID]
			n.ActorTask.Deadline = &metav1.Time{Time: time.Now().Add(-grace - time.Second)}
			wf.Status.Nodes[create.ID] = n
		})
		h.reconcile()
		create = h.node("create")
		assert.Equal(t, wfv1.NodeFailed, create.Phase)
		assert.Equal(t, common.DeadlineExceededMessage, create.Message)
	})
	t.Run("NotYetDue", func(t *testing.T) {
		h := newActorHarness(t, keyedSteps)
		create := h.dispatch("create")
		h.handOut(create.ID)
		h.reconcile()
		h.updateStored(func(wf *wfv1.Workflow) {
			n := wf.Status.Nodes[create.ID]
			n.ActorTask.Deadline = &metav1.Time{Time: time.Now().Add(-time.Second)}
			wf.Status.Nodes[create.ID] = n
		})
		h.reconcile()
		assert.Equal(t, wfv1.NodeRunning, h.node("create").Phase, "the executor has its grace period to report the deadline")
	})
}

// A step whose executor reports its deadline has stopped: its actor needs
// no grace period, so it is settled at once and the next step on its key
// runs, unlike after an interrupt.
func TestActorExecutorDeadlineResult(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
        continueOn: {failed: true}
    - - name: join
        template: join
`+actorTemplates), func(_ *fake.Runtime, s *ActorSettings) { s.gracePeriod = time.Hour })
	create := h.dispatch("create")
	h.handOut(create.ID)
	h.complete(create.ID, wfv1.NodeFailed, common.DeadlineExceededMessage)
	h.reconcile()
	create = h.node("create")
	assert.Equal(t, wfv1.NodeFailed, create.Phase)
	assert.Equal(t, common.DeadlineExceededMessage, create.Message)
	assert.Zero(t, h.woc.actorGraceLeft(create), "the executor reported the end")
	join := h.dispatch("join")
	require.NotNil(t, join.ActorTask, join.Message)
	assert.Equal(t, create.ActorTask.ActorName, join.ActorTask.ActorName)
}

// An actor step that a stop, a terminate or the workflow deadline ends has
// the resources duration of the time its actor was its own, as one its own
// result ends.
func TestActorInterruptedStepResourcesDuration(t *testing.T) {
	for name, end := range map[string]func(wf *wfv1.Workflow){
		"stop":      func(wf *wfv1.Workflow) { wf.Spec.Shutdown = wfv1.ShutdownStrategyStop },
		"terminate": func(wf *wfv1.Workflow) { wf.Spec.Shutdown = wfv1.ShutdownStrategyTerminate },
		"deadline": func(wf *wfv1.Workflow) {
			wf.Spec.ActiveDeadlineSeconds = new(int64(1))
			wf.Status.StartedAt = metav1.NewTime(time.Now().Add(-time.Hour))
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newActorHarness(t, keyedSteps)
			create := h.dispatch("create")
			h.handOut(create.ID)
			h.reconcile()
			h.updateStored(func(wf *wfv1.Workflow) {
				n := wf.Status.Nodes[create.ID]
				n.ActorTask.DispatchedAt = metav1.NewTime(time.Now().Add(-100 * time.Second))
				wf.Status.Nodes[create.ID] = n
				end(wf)
			})
			h.reconcile()
			create = h.node("create")
			require.Equal(t, wfv1.NodeFailed, create.Phase)
			assert.InDelta(t, 100, int64(create.ResourcesDuration[apiv1.ResourceCPU]), 5, "1 CPU, the default, for 100s")
			assert.InDelta(t, 100, int64(h.stored().Status.ResourcesDuration[apiv1.ResourceCPU]), 5, "and it counts for the workflow")
		})
	}
}

// A task that argo-agent handed out after the operation that ended its step
// read the results is out all the same: its actor stays busy for the grace
// period.
func TestActorGraceForHandOutNotRecorded(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	create.Phase = wfv1.NodeFailed
	create.FinishedAt = metav1.Now()
	require.Empty(t, create.ActorTask.TaskResultUID)
	assert.Zero(t, h.woc.actorGraceLeft(create), "not handed out: nothing to stop")
	h.handOut(create.ID)
	assert.Positive(t, h.woc.actorGraceLeft(create), "handed out, as the result shows")
	h.complete(create.ID, wfv1.NodeFailed, "interrupted")
	assert.Zero(t, h.woc.actorGraceLeft(create), "stopped")
}
