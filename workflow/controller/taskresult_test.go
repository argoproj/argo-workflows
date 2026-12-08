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
	makePodsPhase(ctx, woc, apiv1.PodFailed)
	woc = r4Operate(t, ctx, controller, woc.wf)

	a := woc.wf.Status.Nodes.FindByDisplayName("A")
	require.NotNil(t, a)
	require.Equal(t, wfv1.NodeFailed, a.Phase)
	require.False(t, a.Fulfilled(), "A must be unsynced: its task result is incomplete")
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
