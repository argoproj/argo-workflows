package controller

import (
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
	wf := wfv1.MustUnmarshalWorkflow(r4C28DAG)
	require.NoError(t, validate.Workflow(ctx, nil, nil, wf.DeepCopy(), nil, validate.Opts{}))
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := r4Operate(t, ctx, controller, wf)
	makePodsPhase(ctx, woc, apiv1.PodRunning, r4IncompleteTaskResult(ctx, t))
	woc = r4Operate(t, ctx, controller, woc.wf)
	makePodsPhase(ctx, woc, apiv1.PodFailed, withTerminatedContainers)
	woc = r4Operate(t, ctx, controller, woc.wf)

	a := woc.wf.Status.Nodes.FindByDisplayName("A")
	require.NotNil(t, a)
	require.Equal(t, wfv1.NodeFailed, a.Phase)
	require.False(t, a.Fulfilled(), "A must be unsynced: its task result is incomplete")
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
	podExists := false
	for _, obj := range woc.controller.PodController.TestingPodInformer().GetStore().List() {
		if woc.nodeID(obj.(*apiv1.Pod)) == a.ID {
			podExists = true
		}
	}
	require.True(t, podExists, "A's pod must still exist for the timeout rescue to be the only completion path")
	node := woc.wf.Status.Nodes[a.ID]
	node.FinishedAt = metav1.NewTime(time.Now().Add(-time.Hour))
	woc.wf.Status.Nodes[a.ID] = node
	updated, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(woc.wf.Namespace).Update(ctx, woc.wf, metav1.UpdateOptions{})
	require.NoError(t, err)
	woc.wf = updated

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
	wf := wfv1.MustUnmarshalWorkflow(r4C28DAG)
	require.NoError(t, validate.Workflow(ctx, nil, nil, wf.DeepCopy(), nil, validate.Opts{}))
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := r4Operate(t, ctx, controller, wf)
	makePodsPhase(ctx, woc, apiv1.PodRunning, r4IncompleteTaskResult(ctx, t))
	woc = r4Operate(t, ctx, controller, woc.wf)
	makePodsPhase(ctx, woc, apiv1.PodFailed, withTerminatedContainers)
	woc = r4Operate(t, ctx, controller, woc.wf)

	a := woc.wf.Status.Nodes.FindByDisplayName("A")
	require.NotNil(t, a)
	require.Equal(t, wfv1.NodeFailed, a.Phase)
	require.False(t, a.Fulfilled(), "A must be unsynced: its task result is incomplete")

	// Back-date the finish so TASK_RESULT_TIMEOUT_DURATION has elapsed.
	node := woc.wf.Status.Nodes[a.ID]
	node.FinishedAt = metav1.NewTime(time.Now().Add(-time.Hour))
	woc.wf.Status.Nodes[a.ID] = node
	updated, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(woc.wf.Namespace).Update(ctx, woc.wf, metav1.UpdateOptions{})
	require.NoError(t, err)
	woc.wf = updated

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
