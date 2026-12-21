package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	wfutil "github.com/argoproj/argo-workflows/v4/workflow/util"
)

// retryWorkflow stores the workflow as argo retry makes it. Its task results
// are deleted first, as they were when it completed: the fake clientset
// ignores that deletion (retryKeepingResults).
func (h *actorHarness) retryWorkflow() {
	h.t.Helper()
	results := h.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskResults(h.wf.Namespace)
	list, err := results.List(h.ctx(), metav1.ListOptions{})
	require.NoError(h.t, err)
	for _, result := range list.Items {
		require.NoError(h.t, results.Delete(h.ctx(), result.Name, metav1.DeleteOptions{}))
	}
	require.Eventually(h.t, func() bool { return len(h.controller.taskResultInformer.GetStore().ListKeys()) == 0 }, 10*time.Second, time.Millisecond)
	h.retryKeepingResults()
}

// retryKeepingResults stores the workflow as argo retry makes it, with the
// task results of its earlier run left, as the deletion when it completed may
// miss some.
func (h *actorHarness) retryKeepingResults() {
	h.t.Helper()
	h.updateStored(func(wf *wfv1.Workflow) {
		retried, _, err := wfutil.FormulateRetryWorkflow(h.ctx(), wf.DeepCopy(), false, "", nil)
		require.NoError(h.t, err)
		*wf = *retried
	})
}

// Argo retry of a workflow whose actors still await cleanup gives an own
// step a fresh actor: its old one may have run the node's task, which an
// executor never runs twice, or be gone or crashed. The old actor is still
// deleted, and its record kept until it is.
func TestActorRetryBeforeCleanup(t *testing.T) {
	const deletesOut = "deletes asked for"
	for name, before := range map[string]func(h *actorHarness, old string){
		deletesOut: nil,
		"actor running": func(*actorHarness, string) {
		},
		"actor crashed": func(h *actorHarness, old string) {
			require.NoError(h.t, h.rt.Crash(h.ref(old), "out of memory"))
		},
		"delete not recorded": func(h *actorHarness, old string) {
			require.NoError(h.t, h.rt.Delete(h.ctx(), h.ref(old)))
		},
	} {
		for _, fields := range []string{"", "\n    retryStrategy: {limit: 1}"} {
			t.Run(name+strings.ReplaceAll(fields, "\n   ", ""), func(t *testing.T) {
				h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: lint
        template: lint
    - - name: join
        template: join
  - name: lint`+fields+`
    actor:
      image: `+actorImage+`
      command: [sh, -c, "echo lint"]
`+actorTemplates), noGrace)
				keyed := h.runStep("create").ActorTask.ActorName
				step := "lint"
				if fields != "" {
					step = "lint(0)"
				}
				node := h.dispatch(step)
				require.NotNil(t, node.ActorTask, node.Message)
				old := node.ActorTask.ActorName
				h.handOut(node.ID)
				h.reconcile()
				h.complete(node.ID, wfv1.NodeFailed, "failed")
				h.shutdown(wfv1.ShutdownStrategyStop)
				for range 3 {
					// The calls that settle the actors stay out.
					h.reconcileOnce()
				}
				stored := h.stored()
				require.Equal(t, wfv1.WorkflowFailed, stored.Status.Phase)
				require.Contains(t, stored.Finalizers, common.FinalizerActors)
				h.actor(old)
				if before != nil {
					// The controller restarts, which loses the calls asked for.
					h.setRuntime(h.rt, h.controller.actorRuntime.settings)
					before(h, old)
				}

				h.retryWorkflow()
				node = h.dispatch(step)
				require.NotNil(t, node.ActorTask, "%s: %s", node.Phase, node.Message)
				assert.NotEqual(t, old, node.ActorTask.ActorName, "a fresh actor")
				for range 2 {
					h.reconcile()
				}
				assert.NotContains(t, h.rt.Actors("default"), old, "the old actor is deleted")
				assert.Contains(t, h.rt.Actors("default"), node.ActorTask.ActorName)
				assert.Len(t, h.stored().Status.Actors, 2, "and then its record is dropped")

				h.handOut(node.ID)
				h.complete(node.ID, wfv1.NodeSucceeded, "")
				h.reconcile()
				assert.Equal(t, 1, actorCalls(h.rt, fake.OpDelete, node.ActorTask.ActorName))
				end := wfv1.WorkflowSucceeded
				if name == deletesOut {
					// The keyed actor's delete was out as well, so what it held
					// is gone.
					end = wfv1.WorkflowFailed
					join := h.dispatch("join")
					assert.Equal(t, `actor key "s" has run and is now missing; it is not created again`, join.Message)
				} else {
					assert.Equal(t, keyed, h.runStep("join").ActorTask.ActorName, "the key's actor is used again")
				}
				for range 3 {
					h.reconcile()
				}
				assert.Equal(t, end, h.stored().Status.Phase)
				assert.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
				assert.Empty(t, h.rt.Actors("default"))
			})
		}
	}
}

// A task result left from before an argo retry does not end the step that runs
// again under the same node ID. It is deleted before the new task is offered,
// or argo-agent would find it and not hand the task out.
func TestActorRetryStaleResultIgnored(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    actor:
      image: `+actorImage+`
      command: [sh, -c, "echo lint"]
`), noGrace)
	first := h.dispatch("actors")
	require.NotNil(t, first.ActorTask, first.Message)
	h.handOut(first.ID)
	h.complete(first.ID, wfv1.NodeFailed, "the earlier run failed")
	for range 3 {
		h.reconcile()
	}
	require.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
	h.retryKeepingResults()
	require.NotNil(t, h.woc.cachedTaskResult(first.ID), "left from before the retry")

	const removing = "removing the task result of an earlier run of the step"
	for range 6 {
		h.reconcile()
		if h.node("actors").Message == removing {
			break
		}
		h.readyAgentIfCreated()
	}
	node := h.node("actors")
	require.Equal(t, first.ID, node.ID)
	require.Equal(t, removing, node.Message)
	assert.Equal(t, wfv1.NodePending, node.Phase, "the earlier run's result does not end the node")
	require.Eventually(t, func() bool { return h.woc.cachedTaskResult(first.ID) == nil }, 10*time.Second, time.Millisecond, "deleted")

	node = h.dispatch("actors")
	require.NotNil(t, node.ActorTask, "%s: %s", node.Phase, node.Message)
	assert.NotEqual(t, first.ActorTask.ActorName, node.ActorTask.ActorName)
	assert.Empty(t, node.ActorTask.TaskResultUID)
	h.handOut(node.ID)
	h.complete(node.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	assert.Equal(t, wfv1.NodeSucceeded, h.node("actors").Phase)
}

// An old actor whose deletion fails after an argo retry is tried again, and
// at the latest when the workflow finishes.
func TestActorRetryOldActorDeletedLater(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    actor:
      image: `+actorImage+`
      command: [sh, -c, "echo lint"]
`), noGrace)
	node := h.dispatch("actors")
	old := node.ActorTask.ActorName
	h.handOut(node.ID)
	h.complete(node.ID, wfv1.NodeFailed, "failed")
	h.reconcileOnce()
	require.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)

	settings := h.controller.actorRuntime.settings
	h.setRuntime(nil, settings)
	h.retryWorkflow()
	h.reconcileOnce()
	h.reconcileOnce()
	h.actor(old)

	h.setRuntime(h.rt, settings)
	h.updateStored(func(wf *wfv1.Workflow) { wf.Spec.Shutdown = wfv1.ShutdownStrategyTerminate })
	// The cleanup blocked without a runtime is tried again a minute later.
	h.cleanupRetryDue()
	for range 4 {
		h.reconcile()
	}
	assert.Empty(t, h.rt.Actors("default"))
	assert.Empty(t, h.stored().Status.Actors)
	assert.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
}

// {{lastRetry.*}} in an attempt are the attempt's before it, though the
// attempt stays Pending over several operations while its actor starts. The
// first attempt gets what a pod's does.
func TestActorLastRetry(t *testing.T) {
	for name, actorFields := range map[string]string{"own": "", "keyed": "\n      key: s"} {
		t.Run(name, func(t *testing.T) {
			h := newActorHarness(t, actorWorkflow(`
  - name: main
    retryStrategy:
      limit: 5
      expression: 'lastRetry.exitCode == "3" && lastRetry.status == "Failed" && lastRetry.message == "exit code 3"'
    actor:`+actorFields+`
      image: `+actorImage+`
      command: [echo, "r={{retries}} x={{lastRetry.exitCode}} st={{lastRetry.status}} d={{lastRetry.duration}} m={{lastRetry.message}}"]
`))
			offered := func(node *wfv1.NodeStatus) string {
				t.Helper()
				require.NotNil(t, node.ActorTask, node.Message)
				h.reconcile() // it is offered again until it is handed out
				return h.taskSet().Spec.Tasks[node.ID].Container.Command[1]
			}
			fail := func(node *wfv1.NodeStatus, exitCode string) {
				t.Helper()
				h.handOut(node.ID)
				h.writeResult(node.ID, true, wfv1.NodeResult{Phase: wfv1.NodeFailed, Message: "exit code " + exitCode, Outputs: &wfv1.Outputs{ExitCode: &exitCode}})
			}

			first := h.dispatch("actors(0)")
			assert.Equal(t, "r=0 x=0 st= d=0 m=", offered(first))
			h.updateStored(func(wf *wfv1.Workflow) {
				n := wf.Status.Nodes[first.ID]
				n.StartedAt = metav1.NewTime(time.Now().Add(-time.Hour))
				wf.Status.Nodes[first.ID] = n
			})
			fail(first, "3")
			second := h.dispatch("actors(1)")
			assert.Regexp(t, `^r=1 x=3 st=Failed d=36\d\d\S* m=exit code 3$`, offered(second))
			fail(second, "4")
			for range 4 {
				h.reconcile()
			}
			assert.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
			assert.Equal(t, "retryStrategy.expression evaluated to false", h.node("actors").Message, "the expression sees the last attempt")
		})
	}
}

// A retried workflow that the parallelism limit postpones is Pending when it
// first runs; its own steps still get fresh actors.
func TestActorRetryPostponed(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    actor:
      image: `+actorImage+`
      command: [sh, -c, "exit 1"]
`), noGrace, func(c *WorkflowController) { c.Config.Parallelism = 1 })
	key := h.wf.Namespace + "/" + h.wf.Name
	node := h.dispatch(h.wf.Name)
	old := node.ActorTask.ActorName
	h.handOut(node.ID)
	h.complete(node.ID, wfv1.NodeFailed, "failed")
	for range 3 {
		// The calls that settle the actor stay out.
		h.reconcileOnce()
	}
	require.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
	h.actor(old)
	h.retryWorkflow()

	throttler := h.controller.throttler
	throttler.Remove(key)
	throttler.Add("default/other", 0, time.Now())
	require.True(t, throttler.Admit("default/other"))
	throttler.Add(key, 0, time.Now())
	require.Eventually(t, func() bool {
		wf := h.processStored()
		return wf != nil && wf.Status.Phase == wfv1.WorkflowPending
	}, 10*time.Second, time.Millisecond, "postponed")

	throttler.Remove("default/other")
	node = h.dispatch(h.wf.Name)
	require.NotNil(t, node.ActorTask, "%s: %s", node.Phase, node.Message)
	assert.NotEqual(t, old, node.ActorTask.ActorName, "a fresh actor")
}

// A step that reaches a released key, which only a workflow edited by hand
// can, as argo retry refuses a workflow that released an actor, fails
// without touching the actor: Argo never uses a released actor again.
func TestActorReleasedKeyRefused(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: join
        template: join
`+actorTemplates)+`  actors:
  - {name: released, key: s, state: Released, stepCount: 1}
`)
	join := h.dispatch("join")
	assert.Equal(t, wfv1.NodeError, join.Phase)
	assert.Equal(t, actorReleasedMessage("s"), join.Message)
	assert.Equal(t, wfv1.ActorReleased, h.actor("released").State)
	assert.Empty(t, h.rt.Calls(), "the released actor is not touched")
}
