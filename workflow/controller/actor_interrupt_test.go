package controller

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	k8stesting "k8s.io/client-go/testing"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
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
var noGrace = actorTimings{grace: time.Nanosecond, slack: time.Nanosecond}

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
`)
	node := h.dispatch("actors")
	require.NotNil(t, node.ActorTask, node.Message)
	require.NotNil(t, node.ActorTask.Deadline)
	assert.WithinDuration(t, time.Now().Add(120*time.Second), node.ActorTask.Deadline.Time, 5*time.Second, "activeDeadlineSeconds from when the task is offered is the earliest: one absolute deadline")
	task := h.taskSet().Spec.ActorDispatch[node.ID]
	require.NotNil(t, task.Deadline)
	assert.Equal(t, node.ActorTask.Deadline.Unix(), task.Deadline.Unix())
}

// A task's deadline is the earliest of those that apply to it.
func TestActorTaskDeadline(t *testing.T) {
	now := time.Now()
	in := func(minutes int) *time.Time {
		at := now.Add(time.Duration(minutes) * time.Minute)
		return &at
	}
	// The node has been waiting for a minute, which its timeout counts.
	node := &wfv1.NodeStatus{Phase: wfv1.NodePending, StartedAt: metav1.NewTime(now.Add(-time.Minute))}
	for name, tc := range map[string]struct {
		workflow              *time.Time
		maxDuration           time.Time
		timeout               string
		activeDeadlineSeconds int32
		exit                  bool
		want                  *time.Time
	}{
		"none":                  {},
		"workflow":              {workflow: in(10), maxDuration: *in(20), timeout: "31m", activeDeadlineSeconds: 2400, want: in(10)},
		"maxDuration":           {workflow: in(20), maxDuration: *in(10), timeout: "31m", activeDeadlineSeconds: 2400, want: in(10)},
		"timeout":               {workflow: in(20), maxDuration: *in(30), timeout: "11m", activeDeadlineSeconds: 2400, want: in(10)},
		"activeDeadlineSeconds": {workflow: in(20), maxDuration: *in(30), timeout: "41m", activeDeadlineSeconds: 600, want: in(10)},
		"exit handler":          {workflow: in(10), timeout: "31m", exit: true, want: in(30)},
		"exit handler, none":    {workflow: in(10), exit: true},
	} {
		t.Run(name, func(t *testing.T) {
			tmpl := &wfv1.Template{Timeout: tc.timeout}
			if tc.activeDeadlineSeconds > 0 {
				tmpl.ActiveDeadlineSeconds = new(intstr.FromInt32(tc.activeDeadlineSeconds))
			}
			got := actorTaskDeadline(tc.workflow, tmpl, node, &executeTemplateOpts{executionDeadline: tc.maxDuration, onExitTemplate: tc.exit}, now)
			if tc.want == nil {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.WithinDuration(t, *tc.want, got.Time, time.Second)
		})
	}
}

// argo-agent outlives the operation that completes the workflow until the
// workflow's actors are cleaned up.
func TestActorAgentKeptUntilCleanup(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.runStep("create")
	h.endLastStep()
	require.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
	require.Contains(t, h.stored().Finalizers, common.FinalizerActors)
	assert.True(t, h.agentPodKept(), "kept while the actors finalizer is there")
	h.reconcile()
	h.reconcile()
	require.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
	assert.False(t, h.agentPodKept())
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
`+actorTemplates), func(*fake.Runtime) {})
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
`+actorTemplates), func(*fake.Runtime) {})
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
	grace := actorGracePeriod + actorBackstopSlack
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
`+actorTemplates), actorTimings{grace: time.Hour, slack: actorBackstopSlack})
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

// unstarted is the manifest of a workflow from actorWorkflow as it is
// submitted: without a status, so its first reconcile validates it.
func unstarted(manifest string) string {
	spec, _, _ := strings.Cut(manifest, "status:\n")
	return spec
}

// uncacheResult takes the node's task result out of the informer's cache, as
// if the informer had not delivered it yet. It never does: it has no resync.
func (h *actorHarness) uncacheResult(nodeID string) {
	h.t.Helper()
	require.NoError(h.t, h.controller.taskResultInformer.GetStore().Delete(&wfv1.WorkflowTaskResult{ObjectMeta: metav1.ObjectMeta{Name: nodeID, Namespace: h.wf.Namespace}}))
}

// A step stopped just after argo-agent handed its task out, before the
// informer delivered the task's result, waits for the task's final result as
// any other: its actor is not touched while its command still runs.
func TestActorStopBeforeResultIsCached(t *testing.T) {
	h := newActorHarness(t, unstarted(keyedSteps))
	create := h.dispatch("create")
	require.NotNil(t, create.ActorTask, create.Message)
	h.handOut(create.ID)
	h.uncacheResult(create.ID)
	h.shutdown(wfv1.ShutdownStrategyStop)
	h.reconcile()
	h.reconcile()

	create = h.node("create")
	assert.Equal(t, wfv1.NodeFailed, create.Phase)
	assert.Equal(t, types.UID("result-"+create.ID), create.ActorTask.TaskResultUID, "the task is out")
	assert.False(t, create.Fulfilled(), "it waits for the task's final result")
	assert.Equal(t, wfv1.WorkflowRunning, h.stored().Status.Phase)
	status, err := h.rt.Status(h.ctx(), h.ref(create.ActorTask.ActorName))
	require.NoError(t, err)
	assert.Equal(t, actors.StateRunning, status.State, "the actor is not suspended while its command runs")
}

// A step that ended just before its workflow was stopped, or before its
// pendingTimeout passed, keeps its own result, though the informer has not
// delivered it yet.
func TestActorEndedBeforeResultIsCached(t *testing.T) {
	for name, end := range endings {
		t.Run(name, func(t *testing.T) {
			h := newActorHarness(t, endedSteps)
			create := h.dispatch("create")
			require.NotNil(t, create.ActorTask, create.Message)
			h.complete(create.ID, wfv1.NodeSucceeded, "")
			h.uncacheResult(create.ID)
			end(h)
			h.reconcileOnce()
			create = h.node("create")
			assert.Equal(t, wfv1.NodeSucceeded, create.Phase, create.Message)
			assert.True(t, create.Fulfilled())
			assert.Equal(t, &wfv1.Outputs{ExitCode: new("0")}, create.Outputs)
		})
	}
}

// A stopped step that waits for its task's final result keeps its phase and
// message when argo-agent's pod then fails.
func TestActorStoppedStepKeptWhenAgentFails(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	h.handOut(create.ID)
	h.reconcile()
	h.shutdown(wfv1.ShutdownStrategyStop)
	h.reconcile()
	stopped := h.node("create")
	require.Equal(t, wfv1.NodeFailed, stopped.Phase)
	require.False(t, stopped.Fulfilled(), "it waits for the task's final result")

	pod := h.agentPod()
	pod.Status.Phase = apiv1.PodFailed
	pod.Status.Message = "The node was low on resource: memory."
	h.woc = newWorkflowOperationCtx(h.ctx(), h.stored(), h.controller)
	h.woc.updateAgentPodStatus(h.ctx(), pod)
	node, err := h.woc.wf.Status.Nodes.Get(create.ID)
	require.NoError(t, err)
	assert.Equal(t, stopped, node)
}

// When it cannot be made certain whether an interrupted step's task is out, the step
// waits as if it were, for the grace period at most.
func TestActorStopResultUnreadable(t *testing.T) {
	failCalls := func(h *actorHarness) *int {
		calls := new(int)
		h.controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("*", "workflowtaskresults", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetVerb() != "get" {
				return false, nil, nil
			}
			*calls++
			return true, nil, apierr.NewServerTimeout(schema.GroupResource{}, action.GetVerb(), 1)
		})
		return calls
	}
	t.Run("Waits", func(t *testing.T) {
		h := newActorHarness(t, unstarted(keyedSteps))
		h.dispatch("create")
		failCalls(h)
		h.shutdown(wfv1.ShutdownStrategyStop)
		h.reconcile()
		h.reconcile()
		create := h.node("create")
		assert.Equal(t, wfv1.NodeFailed, create.Phase)
		assert.False(t, create.Fulfilled(), "its task may be out")
		assert.False(t, h.offered(create.ID), "interrupted")
		assert.Equal(t, wfv1.WorkflowRunning, h.stored().Status.Phase)
		status, err := h.rt.Status(h.ctx(), h.ref(create.ActorTask.ActorName))
		require.NoError(t, err)
		assert.Equal(t, actors.StateRunning, status.State)

		// The informer catches up.
		require.NoError(t, h.controller.taskResultInformer.GetStore().Add(&wfv1.WorkflowTaskResult{
			ObjectMeta: metav1.ObjectMeta{Name: create.ID, Namespace: h.wf.Namespace, UID: "r", Labels: map[string]string{
				common.LabelKeyWorkflow: h.wf.Name, common.LabelKeyReportOutputsCompleted: "true",
			}, Annotations: handedTo(create.ActorTask.ActorName)},
			NodeResult: wfv1.NodeResult{Phase: wfv1.NodeFailed, Outputs: &wfv1.Outputs{ExitCode: new("143")}},
		}))
		h.reconcile()
		create = h.node("create")
		assert.True(t, create.Fulfilled())
		assert.Equal(t, &wfv1.Outputs{ExitCode: new("143")}, create.Outputs)
		assert.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
	})
	t.Run("GraceOver", func(t *testing.T) {
		h := newActorHarness(t, unstarted(keyedSteps), noGrace)
		h.dispatch("create")
		failCalls(h)
		h.shutdown(wfv1.ShutdownStrategyStop)
		for range 3 {
			h.reconcile()
		}
		assert.True(t, h.node("create").Fulfilled())
		assert.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
	})
	t.Run("NotWithdrawn", func(t *testing.T) {
		h := newActorHarness(t, unstarted(keyedSteps))
		h.dispatch("create")
		failed := false
		h.controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("patch", "workflowtasksets", func(k8stesting.Action) (bool, runtime.Object, error) {
			if failed {
				return false, nil, nil
			}
			failed = true
			return true, nil, apierr.NewServerTimeout(schema.GroupResource{}, "patch", 1)
		})
		h.shutdown(wfv1.ShutdownStrategyStop)
		h.reconcile()
		create := h.node("create")
		assert.Equal(t, wfv1.NodeFailed, create.Phase)
		assert.False(t, create.Fulfilled(), "argo-agent may hand out a task that could not be removed")
	})
	t.Run("NotReadWhenKnown", func(t *testing.T) {
		h := newActorHarness(t, unstarted(keyedSteps))
		create := h.dispatch("create")
		h.handOut(create.ID)
		h.reconcile()
		calls := failCalls(h)
		h.shutdown(wfv1.ShutdownStrategyStop)
		h.reconcile()
		assert.Equal(t, wfv1.NodeFailed, h.node("create").Phase)
		assert.Zero(t, *calls, "the API server is asked only when neither the node nor the cache says the task is out")
	})
}

// handOutLate is argo-agent handing the task out with a cache that still
// offers it, after the controller ended its step. It reports whether the task
// went out: argo-agent creates its result, and then reads whether the task set
// still offers it.
func (h *actorHarness) handOutLate(nodeID string) bool {
	h.t.Helper()
	results := h.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskResults(h.wf.Namespace)
	_, err := results.Create(h.ctx(), common.NewTaskResult(h.wf.Namespace, nodeID, h.wf.Name, h.wf.UID, ""), metav1.CreateOptions{})
	require.NoError(h.t, err)
	return h.offered(nodeID)
}

// withdrawals are the places, in the client's calls, of the first patch that
// takes a task off offer, and of the first read of a task result.
func (h *actorHarness) withdrawals() (removed, read int) {
	actions := h.controller.wfclientset.(*fakewfclientset.Clientset).Actions()
	removed = slices.IndexFunc(actions, func(a k8stesting.Action) bool {
		patch, ok := a.(k8stesting.PatchAction)
		return ok && a.GetResource().Resource == "workflowtasksets" && strings.Contains(string(patch.GetPatch()), `"actorDispatch":{"`) && strings.Contains(string(patch.GetPatch()), `:null`)
	})
	read = slices.IndexFunc(actions, func(a k8stesting.Action) bool { return a.Matches("get", "workflowtaskresults") })
	return removed, read
}

// endedSteps runs create, whose ending the tests look at, beside other, which
// keeps the workflow running.
var endedSteps = unstarted(actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
      - name: other
        template: other
  - name: create
    pendingTimeout: 1h
    actor: {key: s, image: "` + actorImage + `", command: ["true"]}
  - name: other
    actor: {key: t, image: "` + actorImage + `", command: ["true"]}
`))

// expireCreate makes the create step have started two hours ago.
func (h *actorHarness) expireCreate() {
	h.t.Helper()
	id := h.node("create").ID
	h.updateStored(func(wf *wfv1.Workflow) {
		node := wf.Status.Nodes[id]
		node.StartedAt = metav1.NewTime(time.Now().Add(-2 * time.Hour))
		wf.Status.Nodes[id] = node
	})
}

// endings are the ways the controller ends a step whose task is offered and
// not known to be handed out.
var endings = map[string]func(*actorHarness){
	"Stop":           func(h *actorHarness) { h.shutdown(wfv1.ShutdownStrategyStop) },
	"PendingTimeout": func(h *actorHarness) { h.expireCreate() },
}

// Once the controller has ended a step as never handed out, argo-agent does
// not hand its task out, however late it learns that the task is gone: its
// keyed actor is suspended, or runs the next step.
func TestActorTaskNotHandedOutAfterStepEnded(t *testing.T) {
	for name, end := range endings {
		t.Run(name, func(t *testing.T) {
			h := newActorHarness(t, endedSteps)
			create := h.dispatch("create")
			require.NotNil(t, create.ActorTask, create.Message)
			h.handOut(h.dispatch("other").ID)
			end(h)
			h.controller.wfclientset.(*fakewfclientset.Clientset).ClearActions()
			h.reconcileOnce()
			create = h.node("create")
			require.Equal(t, wfv1.NodeFailed, create.Phase)
			require.True(t, create.Fulfilled(), "nothing to wait for")
			require.Equal(t, wfv1.WorkflowRunning, h.stored().Status.Phase)
			removed, read := h.withdrawals()
			require.NotEqual(t, -1, removed)
			assert.Less(t, removed, read, "a task handed out before it was removed is found only by a read that follows")
			assert.False(t, h.handOutLate(create.ID), "the controller has taken the task back")
		})
	}
}

// A step past its pendingTimeout just as argo-agent handed its task out, before
// the informer delivered the result, waits for the task to stop, and keeps its
// actor, as a stopped one does (TestActorStopBeforeResultIsCached).
func TestActorPendingTimeoutBeforeResultIsCached(t *testing.T) {
	h := newActorHarness(t, endedSteps)
	create := h.dispatch("create")
	require.NotNil(t, create.ActorTask, create.Message)
	h.handOut(create.ID)
	h.uncacheResult(create.ID)
	h.expireCreate()
	h.reconcile()
	h.reconcile()
	create = h.node("create")
	assert.Equal(t, wfv1.NodeFailed, create.Phase)
	assert.Equal(t, ErrTimeout.Error(), create.Message)
	assert.False(t, create.Fulfilled(), "it waits for the task's final result")
	assert.False(t, h.offered(create.ID), "the task is interrupted")
	status, err := h.rt.Status(h.ctx(), h.ref(create.ActorTask.ActorName))
	require.NoError(t, err)
	assert.Equal(t, actors.StateRunning, status.State)

	h.complete(create.ID, wfv1.NodeFailed, "interrupted")
	h.reconcile()
	assert.True(t, h.node("create").Fulfilled())
}

// If the workflow's write fails after the controller withdrew an ended step's
// task, and argo-agent was handing it out, the next operation ends the step
// with the controller's reason all the same, or, with none any more, says what
// happened rather than wait for a task that can't be offered again.
func TestActorTaskTakenBackThenFailedWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		end, undo func(*actorHarness)
		message   string
	}{
		"Stop":           {end: endings["Stop"], message: "Stopped with strategy 'Stop'"},
		"PendingTimeout": {end: endings["PendingTimeout"], message: ErrTimeout.Error()},
		"NoLongerEnded": {
			end:     func(h *actorHarness) { h.setAgentPodPhase(unexpectedPodPhase) },
			undo:    func(h *actorHarness) { h.setAgentPodPhase(apiv1.PodRunning) },
			message: "the step's task was taken back before its actor received it",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newActorHarness(t, endedSteps)
			create := h.dispatch("create")
			h.handOut(h.dispatch("other").ID)
			tc.end(h)
			before := h.stored()
			h.reconcileOnce()
			require.True(t, h.node("create").Phase.Completed())
			if tc.undo != nil {
				tc.undo(h)
			}
			h.updateStored(func(wf *wfv1.Workflow) { wf.Status = before.Status })
			require.Equal(t, wfv1.NodePending, h.node("create").Phase, "the write failed")
			h.writeResult(create.ID, true, wfv1.NodeResult{Message: "the controller took the task back before its actor received it"})
			h.reconcileOnce()
			create = h.node("create")
			assert.Equal(t, wfv1.NodeFailed, create.Phase)
			assert.Equal(t, tc.message, create.Message)
			assert.True(t, create.Fulfilled(), "nothing to wait for")
			assert.Zero(t, h.woc.actorGraceLeft(create), "its actor is free")
		})
	}
}

// A step that waits for its task's result, as argo-agent was handing the task
// out, waits no more once argo-agent says it didn't.
func TestActorInterruptedStepEndsWhenTaskTakenBack(t *testing.T) {
	h := newActorHarness(t, endedSteps)
	create := h.dispatch("create")
	h.handOut(h.dispatch("other").ID)
	h.handOut(create.ID)
	h.expireCreate()
	h.uncacheResult(create.ID)
	h.reconcileOnce()
	create = h.node("create")
	require.Equal(t, wfv1.NodeFailed, create.Phase)
	require.False(t, create.Fulfilled())
	h.writeResult(create.ID, true, wfv1.NodeResult{Message: "taken back"})
	h.reconcileOnce()
	create = h.node("create")
	assert.True(t, create.Fulfilled())
	assert.Equal(t, ErrTimeout.Error(), create.Message)
}

// A withdrawn task stays off offer though the same operation writes the task
// set again, as for a hook.
func TestActorTaskNotOfferedAgainInSameOperation(t *testing.T) {
	h := newActorHarness(t, endedSteps)
	create := h.dispatch("create")
	h.reconcileOnce()
	require.Contains(t, h.woc.taskSet, create.ID, "the operation offers it")
	h.woc.interruptActorNode(h.ctx(), h.node("create"), wfv1.NodeError, "no argo-agent")
	require.False(t, h.offered(create.ID))
	h.woc.taskSetReconciliation(h.ctx())
	assert.False(t, h.offered(create.ID))
	assert.NotContains(t, h.taskSet().Spec.Tasks, create.ID)
	assert.Contains(t, h.taskSet().Spec.Tasks, h.node("other").ID, "the other tasks stay on offer")
}

// The results of a completed workflow's actor steps are deleted as any
// workflow's are, from a list that may miss some, as a consistent one can be
// slow: a result that is missed does not end its step when the workflow is
// retried, as it is fenced to the task it was handed out for
// (TestActorResultOfAnotherActorIgnored, TestActorRetryStaleResultIgnored).
func TestActorTaskResultsDeletedAsAnyWorkflows(t *testing.T) {
	waitSteps := func(first string) string {
		return unstarted(actorWorkflow(`
  - name: main
    steps:
    - - name: first
        template: ` + first + `
    - - name: wait
        template: wait
  - name: wait
    suspend: {}
  - name: noop
    suspend: {duration: "0"}
  - name: keyed
    actor: {key: s, image: "` + actorImage + `", command: ["true"]}
  - name: own
    actor: {image: "` + actorImage + `", command: ["true"]}
`))
	}
	for first, tc := range map[string]struct {
		actors int
	}{
		"keyed": {actors: 1},
		"own":   {actors: 0},
		"noop":  {actors: 0},
	} {
		t.Run(first, func(t *testing.T) {
			h := newActorHarness(t, waitSteps(first))
			if first != "noop" {
				require.Equal(t, wfv1.NodeSucceeded, h.runStep("first").Phase)
			}
			for range 4 {
				h.reconcile()
			}
			require.NotNil(t, h.stored().Status.Nodes.FindByDisplayName("wait"))
			require.Len(t, h.stored().Status.Actors, tc.actors)
			var versions []string
			h.controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("delete-collection", "workflowtaskresults", func(action k8stesting.Action) (bool, runtime.Object, error) {
				versions = append(versions, action.(k8stesting.DeleteCollectionActionImpl).ListOptions.ResourceVersion)
				return false, nil, nil
			})
			h.shutdown(wfv1.ShutdownStrategyStop)
			h.reconcileOnce()
			require.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
			assert.Equal(t, []string{"0"}, versions)
		})
	}
}

// If the workflow's write fails after the controller withdrew an ended step's
// task, and the next operation doesn't end the step, its task is offered again.
func TestActorTaskOfferedAgainAfterFailedWrite(t *testing.T) {
	h := newActorHarness(t, endedSteps)
	create := h.dispatch("create")
	h.handOut(h.dispatch("other").ID)
	h.setAgentPodPhase(unexpectedPodPhase)
	before := h.stored()
	h.reconcileOnce()
	require.False(t, h.offered(create.ID))
	h.setAgentPodPhase(apiv1.PodRunning)
	h.updateStored(func(wf *wfv1.Workflow) { wf.Status = before.Status })
	h.reconcileOnce()
	assert.True(t, h.offered(create.ID))
	assert.Equal(t, wfv1.NodeSucceeded, h.runStep("create").Phase)
}

// Stop and the workflow's deadline spare a retried exit handler, as they do
// any other.
func TestActorRetriedExitHandlerSpared(t *testing.T) {
	for name, end := range map[string]func(h *actorHarness){
		"Stop": func(h *actorHarness) { h.shutdown(wfv1.ShutdownStrategyStop) },
		"Deadline": func(h *actorHarness) {
			h.updateStored(func(wf *wfv1.Workflow) {
				wf.Spec.ActiveDeadlineSeconds = new(int64(1))
				wf.Status.StartedAt = metav1.NewTime(time.Now().Add(-time.Hour))
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newActorHarness(t, retriedExitHandler(`
    actor:
      image: `+actorImage+`
      command: [true]
`))
			h.runStep("create")
			exit := h.dispatch("actors.onExit(0)")
			require.NotNil(t, exit.ActorTask, exit.Message)
			h.handOut(exit.ID)
			h.reconcile()
			end(h)
			h.reconcile()
			exit = h.node("actors.onExit(0)")
			assert.False(t, exit.Fulfilled(), exit.Message)
			assert.True(t, h.offered(exit.ID))
		})
	}
}
