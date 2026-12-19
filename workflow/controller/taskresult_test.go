package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
)

// r4FailedUnsyncedPodNode operates a fresh r4C28DAG controller up to the
// state the task-result timeout rescues: A's pod failed while its
// WorkflowTaskResult stayed incomplete, so A is Failed and unsynced — and
// pod assessment has recorded the pod's finish time on the node.
//
//nolint:revive // t before ctx, as every r4 helper takes them, for its many callers
func r4FailedUnsyncedPodNode(t *testing.T, ctx context.Context) (*WorkflowController, *wfOperationCtx, *wfv1.NodeStatus) {
	t.Helper()
	wf := wfv1.MustUnmarshalWorkflow(r4C28DAG)
	require.NoError(t, validate.Workflow(ctx, nil, nil, wf.DeepCopy(), nil, validate.Opts{}))
	cancel, controller := newController(ctx, wf)
	t.Cleanup(cancel)

	woc := r4Operate(t, ctx, controller, wf)
	makePodsPhase(ctx, woc, apiv1.PodRunning, r4IncompleteTaskResult(ctx, t))
	woc = r4Operate(t, ctx, controller, woc.wf)
	makePodsPhase(ctx, woc, apiv1.PodFailed, withTerminatedContainers)
	woc = r4Operate(t, ctx, controller, woc.wf)

	a := woc.wf.Status.Nodes.FindByDisplayName("A")
	require.NotNil(t, a)
	require.Equal(t, wfv1.NodeFailed, a.Phase)
	require.False(t, a.Fulfilled(), "A must be unsynced: its task result is incomplete")
	return controller, woc, a
}

// r4BackDateFinish rewinds a node's finish time and persists the workflow,
// as if the pod had finished ago earlier — the task-result timeout is
// measured from this stamp.
//
//nolint:revive // t before ctx, as every r4 helper takes them, for its many callers
func r4BackDateFinish(t *testing.T, ctx context.Context, controller *WorkflowController, woc *wfOperationCtx, nodeID string, ago time.Duration) {
	t.Helper()
	node := woc.wf.Status.Nodes[nodeID]
	node.FinishedAt = metav1.NewTime(time.Now().Add(-ago))
	woc.wf.Status.Nodes[nodeID] = node
	updated, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(woc.wf.Namespace).Update(ctx, woc.wf, metav1.UpdateOptions{})
	require.NoError(t, err)
	woc.wf = updated
}

// TestTaskResultTimeout_PodStillPresent: A's pod fails before its
// WorkflowTaskResult is complete, so A is Failed but unsynced (not
// fulfilled). The pod itself is still around — nothing deletes it — so pod
// reconciliation's missing-pod path never engages. Once the node's finish is
// older than TASK_RESULT_TIMEOUT_DURATION, the task-result timeout rescue
// must complete the result: A becomes fulfilled and the workflow completes.
// Before the fix the rescue was dead code for an ordinary pod node
// (MarkTaskResultIncomplete set TaskResultSynced=false, and the dead branch
// tested old.Completed(), which folds the sync status back in), so A stayed
// Failed-unsynced and the workflow stayed Running for ever.
func TestTaskResultTimeout_PodStillPresent(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	controller, woc, a := r4FailedUnsyncedPodNode(t, ctx)
	require.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)

	// Pod assessment records the pod's finish time even though the result
	// never synced, so the timeout below is measured from a real timestamp.
	require.False(t, a.FinishedAt.IsZero(), "a finished pod node must record FinishedAt even while its task result is unsynced")

	// Within TASK_RESULT_TIMEOUT_DURATION the rescue must still wait: an
	// immediate mark-complete would let dependents run before A's outputs
	// arrive.
	woc = r4Operate(t, ctx, controller, woc.wf)
	a = woc.wf.Status.Nodes.FindByDisplayName("A")
	require.False(t, a.Fulfilled(), "the rescue must wait for TASK_RESULT_TIMEOUT_DURATION after the pod finished")
	require.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)

	// The pod is still present: only the timeout may complete the result.
	// Back-date the node's finish so the default ten-minute
	// TASK_RESULT_TIMEOUT_DURATION has already elapsed.
	require.True(t, woc.nodePodExist(*a), "A's pod must still exist for the timeout rescue to be the only completion path")
	r4BackDateFinish(t, ctx, controller, woc, a.ID, time.Hour)

	for range 3 {
		woc = r4Operate(t, ctx, controller, woc.wf)
	}
	dumpNodes(t, "after task-result timeout", woc.wf)
	a = woc.wf.Status.Nodes.FindByDisplayName("A")
	require.NotNil(t, a)
	assert.True(t, a.Fulfilled(), "the task-result timeout must complete A's result, got phase=%s synced=%v", a.Phase, a.TaskResultSynced)
	assert.True(t, woc.wf.Status.Phase.Completed(), "workflow must complete, got %s", woc.wf.Status.Phase)
}

// TestTaskResultTimeout_MergesOutputs: same scenario as
// TestTaskResultTimeout_PodStillPresent, but the incomplete
// WorkflowTaskResult carries outputs. When the timeout rescue completes the
// result, the merge must not store the pre-mark snapshot's
// TaskResultSynced=false back over the completion: A must end fulfilled AND
// keep the merged outputs.
func TestTaskResultTimeout_MergesOutputs(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	controller, woc, a := r4FailedUnsyncedPodNode(t, ctx)

	// Back-date the finish so TASK_RESULT_TIMEOUT_DURATION has elapsed.
	r4BackDateFinish(t, ctx, controller, woc, a.ID, time.Hour)

	// The incomplete result then reports an output in its final write, so the
	// reconciles below merge outputs AND run the timeout rescue on the same
	// pass: the merge must not store the pre-mark snapshot's
	// TaskResultSynced=false back over the completion.
	trs := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskResults(woc.wf.Namespace)
	tr, err := trs.Get(ctx, a.ID, metav1.GetOptions{})
	require.NoError(t, err)
	tr.Outputs = &wfv1.Outputs{Parameters: []wfv1.Parameter{{Name: "p", Value: wfv1.AnyStringPtr("v")}}}
	updatedTR, err := trs.Update(ctx, tr, metav1.UpdateOptions{})
	require.NoError(t, err)
	waitForInformer(ctx, controller.taskResultInformer, updatedTR, func(obj any) bool {
		return obj.(*wfv1.WorkflowTaskResult).Outputs != nil
	})

	// One pass is enough to expose the ordering: on it the rescue and the
	// outputs merge both run, and the completion must survive the merge.
	woc = r4Operate(t, ctx, controller, woc.wf)
	a = woc.wf.Status.Nodes.FindByDisplayName("A")
	require.NotNil(t, a)
	assert.True(t, a.Fulfilled(), "the rescue must complete A's result even when it carried outputs, got phase=%s synced=%v", a.Phase, a.TaskResultSynced)
	require.NotNil(t, a.Outputs)
	require.Len(t, a.Outputs.Parameters, 1)
	assert.Equal(t, "p", a.Outputs.Parameters[0].Name)
	assert.Equal(t, wfv1.AnyString("v"), *a.Outputs.Parameters[0].Value)

	for range 2 {
		woc = r4Operate(t, ctx, controller, woc.wf)
	}
	assert.True(t, woc.wf.Status.Phase.Completed(), "workflow must complete, got %s", woc.wf.Status.Phase)
}

// withTerminatedContainers reports every container of the pod as Terminated
// with a finish time, the way kubelet reports a completed pod: pod
// assessment derives the node's FinishedAt from these statuses. The aux
// (wait/supervisor) container exits 0 — a non-zero aux exit would make pod
// assessment mark the task result complete itself, bypassing the timeout
// rescue under test.
func withTerminatedContainers(pod *apiv1.Pod, _ *wfOperationCtx) {
	pod.Status.ContainerStatuses = nil
	for _, c := range pod.Spec.Containers {
		exitCode := int32(1)
		if c.Name == common.WaitContainerName || c.Name == common.SupervisorContainerName {
			exitCode = 0
		}
		pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, apiv1.ContainerStatus{
			Name: c.Name,
			State: apiv1.ContainerState{Terminated: &apiv1.ContainerStateTerminated{
				ExitCode:   exitCode,
				FinishedAt: metav1.Now(),
			}},
		})
	}
}

const r4TwoTaskDAG = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: r4-two-task-dag
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: A
        template: work
      - name: B
        template: work
  - name: work
    container:
      image: alpine
      command: [sh, -c, "exit 1"]
`

// TestTaskResultTimeout_RescuedPodDeleted: the timeout rescue has completed
// A's result — A is Failed but synced — and pod GC then deletes A's pod
// while B keeps the workflow running. A's WorkflowTaskResult keeps its
// "false" label until the workflow ends (the executor's final write never
// came; that is why the rescue fired), so on the next reconcile the
// incomplete mark must not clear A's sync flag again. Before this fix it
// did: the rescue's podExist||old.Completed() guard then failed because the
// flag had just been cleared, and pod reconciliation's missing-pod path
// turned the rescued Failed node into Error "pod deleted".
func TestTaskResultTimeout_RescuedPodDeleted(t *testing.T) {
	t.Setenv("RECENTLY_STARTED_POD_DURATION", "0s")
	t.Setenv("RECENTLY_DELETED_POD_DURATION", "0s")
	t.Setenv("TASK_RESULT_TIMEOUT_DURATION", "0s")
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(r4TwoTaskDAG)
	require.NoError(t, validate.Workflow(ctx, nil, nil, wf.DeepCopy(), nil, validate.Opts{}))
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := r4Operate(t, ctx, controller, wf)
	makePodsPhase(ctx, woc, apiv1.PodRunning, r4IncompleteTaskResult(ctx, t))
	woc = r4Operate(t, ctx, controller, woc.wf)

	// A's pod fails; B's keeps running.
	setPodPhases(ctx, woc, func(node *wfv1.NodeStatus) apiv1.PodPhase {
		if node.DisplayName == "A" {
			return apiv1.PodFailed
		}
		return ""
	}, withTerminatedContainers)
	woc = r4Operate(t, ctx, controller, woc.wf)

	a := woc.wf.Status.Nodes.FindByDisplayName("A")
	require.NotNil(t, a)
	require.Equal(t, wfv1.NodeFailed, a.Phase)
	require.False(t, a.Fulfilled(), "A must be unsynced: its task result is incomplete")
	require.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase, "B is still running")

	// TASK_RESULT_TIMEOUT_DURATION=0s means the timeout has already elapsed;
	// the pod is still present, so the rescue completes A's result.
	woc = r4Operate(t, ctx, controller, woc.wf)
	a = woc.wf.Status.Nodes.FindByDisplayName("A")
	require.NotNil(t, a)
	require.Equal(t, wfv1.NodeFailed, a.Phase)
	require.True(t, a.Fulfilled(), "the timeout rescue must complete A's result, got synced=%v", a.TaskResultSynced)
	require.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase, "B is still running")

	// Pod GC deletes A's pod (podGC: OnPodCompletion) while B runs on.
	require.True(t, woc.nodePodExist(*a), "A's pod must exist to be deleted")
	deletePods(ctx, woc, a.ID)

	// The stale "false" label must not un-complete the rescued node: A stays
	// Failed and fulfilled instead of becoming Error "pod deleted".
	for range 3 {
		woc = r4Operate(t, ctx, controller, woc.wf)
	}
	dumpNodes(t, "after rescued pod deleted", woc.wf)
	a = woc.wf.Status.Nodes.FindByDisplayName("A")
	require.NotNil(t, a)
	assert.Equal(t, wfv1.NodeFailed, a.Phase, "a rescued node must remain Failed until the workflow completes")
	assert.True(t, a.Fulfilled(), "a rescued node must remain synced, got synced=%v", a.TaskResultSynced)
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase, "B is still running")
}

// TestTaskResultTimeout_LegacyCompletionMap: a workflow persisted by an
// older controller keeps its task-result sync state in the legacy
// TaskResultsCompletionStatus map instead of the node's TaskResultSynced
// flag: MarkTaskResultIncomplete and MarkTaskResultComplete write the map
// and leave the flag alone when the map exists. The timeout rescue must
// complete the entry there as well — a false entry keeps
// TaskResultsInProgress() true, and markWorkflowPhase then refuses to
// complete the workflow, so it stays Running for ever.
//
// The state below is what such a workflow looks like once its node has
// finished: the phase is completed, the node's sync flag is unset, and the
// map still says the result never completed — the map entry is then the
// only record of the incomplete result.
func TestTaskResultTimeout_LegacyCompletionMap(t *testing.T) {
	t.Setenv("RECENTLY_STARTED_POD_DURATION", "0s")
	t.Setenv("RECENTLY_DELETED_POD_DURATION", "0s")
	t.Setenv("TASK_RESULT_TIMEOUT_DURATION", "0s")
	ctx := logging.TestContext(t.Context())
	controller, woc, a := r4FailedUnsyncedPodNode(t, ctx)

	// The legacy shape: the map holds the sync state, the flag is unset, and
	// the entry still says the result never completed.
	node := woc.wf.Status.Nodes[a.ID]
	node.TaskResultSynced = nil
	woc.wf.Status.Nodes[a.ID] = node
	woc.wf.Status.TaskResultsCompletionStatus = map[string]bool{a.ID: false}
	updated, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(woc.wf.Namespace).Update(ctx, woc.wf, metav1.UpdateOptions{})
	require.NoError(t, err)
	woc.wf = updated

	woc = r4Operate(t, ctx, controller, woc.wf)
	dumpNodes(t, "after task-result timeout with a legacy completion map", woc.wf)

	require.NotNil(t, woc.wf.Status.TaskResultsCompletionStatus)
	assert.True(t, woc.wf.Status.TaskResultsCompletionStatus[a.ID],
		"the timeout rescue must complete the legacy completion-map entry")
	assert.False(t, woc.wf.Status.TaskResultsInProgress(),
		"a false completion-map entry keeps the workflow from ever completing")
	assert.True(t, woc.wf.Status.Phase.Completed(),
		"the workflow must complete, got %s", woc.wf.Status.Phase)
}

// TestTaskResultTimeout_LegacyCompletionMapPodDeleted: the same legacy
// completion-map state, but the node's pod has also been deleted. podExist
// is false, so the node reaches the rescue only through the old.Completed()
// half of the guard — without it the false map entry is never completed:
// pod reconciliation's missing-pod path Errors the node but never touches
// the map, TaskResultsInProgress() stays true, and the workflow stays
// Running for ever.
func TestTaskResultTimeout_LegacyCompletionMapPodDeleted(t *testing.T) {
	t.Setenv("RECENTLY_STARTED_POD_DURATION", "0s")
	t.Setenv("RECENTLY_DELETED_POD_DURATION", "0s")
	t.Setenv("TASK_RESULT_TIMEOUT_DURATION", "0s")
	ctx := logging.TestContext(t.Context())
	controller, woc, a := r4FailedUnsyncedPodNode(t, ctx)

	// The legacy shape, with the pod gone: the map holds the sync state, the
	// flag is unset, and the entry still says the result never completed.
	node := woc.wf.Status.Nodes[a.ID]
	node.TaskResultSynced = nil
	woc.wf.Status.Nodes[a.ID] = node
	woc.wf.Status.TaskResultsCompletionStatus = map[string]bool{a.ID: false}
	updated, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(woc.wf.Namespace).Update(ctx, woc.wf, metav1.UpdateOptions{})
	require.NoError(t, err)
	woc.wf = updated

	require.True(t, woc.nodePodExist(*a), "A's pod must exist to be deleted")
	deletePods(ctx, woc, a.ID)

	for range 3 {
		woc = r4Operate(t, ctx, controller, woc.wf)
	}
	dumpNodes(t, "after task-result timeout with a legacy completion map and a deleted pod", woc.wf)

	require.NotNil(t, woc.wf.Status.TaskResultsCompletionStatus)
	assert.True(t, woc.wf.Status.TaskResultsCompletionStatus[a.ID],
		"the timeout rescue must complete the legacy completion-map entry even with the pod gone")
	assert.False(t, woc.wf.Status.TaskResultsInProgress(),
		"a false completion-map entry keeps the workflow from ever completing")
	assert.True(t, woc.wf.Status.Phase.Completed(),
		"the workflow must complete, got %s", woc.wf.Status.Phase)
}

// TestTaskResultTimeout_StopWaitsForPodFinish: A's pod is Running with an
// incomplete result when the workflow is stopped: applyExecutionControl
// marks A Failed through markNodePhase, which stamps no finish time for a
// node that is not fulfilled. A missing finish time must count as "not yet
// timed out" — the timeout runs from the pod's actual finish — so the
// reconcile after the Stop must not complete A's result while the pod is
// still running; otherwise the workflow ends before the executor's outputs
// can arrive. Once the pod finishes, pod assessment stamps the finish time
// and the timeout runs from it.
func TestTaskResultTimeout_StopWaitsForPodFinish(t *testing.T) {
	t.Setenv("TASK_RESULT_TIMEOUT_DURATION", "0s")
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(r4C28DAG)
	require.NoError(t, validate.Workflow(ctx, nil, nil, wf.DeepCopy(), nil, validate.Opts{}))
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := r4Operate(t, ctx, controller, wf)
	makePodsPhase(ctx, woc, apiv1.PodRunning, r4IncompleteTaskResult(ctx, t))
	woc = r4Operate(t, ctx, controller, woc.wf)

	// spec.shutdown: Stop — applyExecutionControl fails A through
	// markNodePhase while its pod is still running.
	stored, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(woc.wf.Namespace).Get(ctx, woc.wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	stored.Spec.Shutdown = wfv1.ShutdownStrategyStop
	_, err = controller.wfclientset.ArgoprojV1alpha1().Workflows(woc.wf.Namespace).Update(ctx, stored, metav1.UpdateOptions{})
	require.NoError(t, err)
	woc = r4Operate(t, ctx, controller, woc.wf)

	a := woc.wf.Status.Nodes.FindByDisplayName("A")
	require.NotNil(t, a)
	require.Equal(t, wfv1.NodeFailed, a.Phase)
	require.True(t, a.FinishedAt.IsZero(), "markNodePhase leaves the finish time unset for a stopped pod node")
	require.True(t, woc.nodePodExist(*a), "the stopped pod still exists")

	// With no finish time the timeout has not started: the result stays
	// incomplete and the workflow stays Running until the pod finishes.
	for range 3 {
		woc = r4Operate(t, ctx, controller, woc.wf)
	}
	dumpNodes(t, "after stop with a running pod", woc.wf)
	a = woc.wf.Status.Nodes.FindByDisplayName("A")
	assert.False(t, a.Fulfilled(), "a node Failed by Stop must wait for the pod's finish before the timeout starts, got synced=%v", a.TaskResultSynced)
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)

	// The pod then finishes: assessment stamps its finish time, and with
	// TASK_RESULT_TIMEOUT_DURATION=0s the rescue completes the result on the
	// following pass.
	makePodsPhase(ctx, woc, apiv1.PodFailed, withTerminatedContainers)
	for range 3 {
		woc = r4Operate(t, ctx, controller, woc.wf)
	}
	dumpNodes(t, "after the stopped pod finished", woc.wf)
	a = woc.wf.Status.Nodes.FindByDisplayName("A")
	assert.True(t, a.Fulfilled(), "once the pod finishes and the timeout elapses the rescue must complete A's result, got phase=%s synced=%v", a.Phase, a.TaskResultSynced)
	assert.True(t, woc.wf.Status.Phase.Completed(), "workflow must complete, got %s", woc.wf.Status.Phase)
}

// withSucceededContainers reports every container of the pod as Terminated
// with exit code 0 and a finish time, the way kubelet reports a Succeeded
// pod.
func withSucceededContainers(pod *apiv1.Pod, _ *wfOperationCtx) {
	pod.Status.ContainerStatuses = nil
	for _, c := range pod.Spec.Containers {
		pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, apiv1.ContainerStatus{
			Name: c.Name,
			State: apiv1.ContainerState{Terminated: &apiv1.ContainerStateTerminated{
				ExitCode:   0,
				FinishedAt: metav1.Now(),
			}},
		})
	}
}

// TestTaskResultTimeout_LateIncompleteResult: A's pod succeeds before the
// task-result informer has delivered A's placeholder WorkflowTaskResult, so
// the node's phase completes while it is still synced — a node's starting
// state. When the "false" result then arrives, the incomplete mark must
// still apply: a completed node inside its timeout has not been rescued,
// and skipping the mark lets the workflow finish while the executor's final
// write is still pending. On the merge base the late result un-syncs the
// node and holds the workflow; B keeps it Running here.
func TestTaskResultTimeout_LateIncompleteResult(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(r4TwoTaskDAG)
	require.NoError(t, validate.Workflow(ctx, nil, nil, wf.DeepCopy(), nil, validate.Opts{}))
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := r4Operate(t, ctx, controller, wf)
	makePodsPhase(ctx, woc, apiv1.PodRunning)
	woc = r4Operate(t, ctx, controller, woc.wf)

	// A's pod succeeds with no result object seen yet; B's keeps running.
	setPodPhases(ctx, woc, func(node *wfv1.NodeStatus) apiv1.PodPhase {
		if node.DisplayName == "A" {
			return apiv1.PodSucceeded
		}
		return ""
	}, withSucceededContainers)
	woc = r4Operate(t, ctx, controller, woc.wf)

	a := woc.wf.Status.Nodes.FindByDisplayName("A")
	require.NotNil(t, a)
	require.Equal(t, wfv1.NodeSucceeded, a.Phase)
	require.True(t, a.Fulfilled(), "with no result seen yet A is still synced")
	require.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase, "B is still running")

	// The placeholder "false" result arrives late — after the node's phase
	// already completed. It must un-sync A again until the result's final
	// write or the timeout.
	var ap *apiv1.Pod
	for _, obj := range woc.controller.PodController.TestingPodInformer().GetStore().List() {
		pod := obj.(*apiv1.Pod)
		if woc.nodeID(pod) == a.ID {
			ap = pod
		}
	}
	require.NotNil(t, ap)
	r4IncompleteTaskResult(ctx, t)(ap, woc)

	woc = r4Operate(t, ctx, controller, woc.wf)
	a = woc.wf.Status.Nodes.FindByDisplayName("A")
	assert.False(t, a.Fulfilled(), "the late incomplete result must un-sync A, got synced=%v", a.TaskResultSynced)
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase, "B is still running")
}
