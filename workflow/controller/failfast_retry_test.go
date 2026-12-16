package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	apiv1 "k8s.io/api/core/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// TestStepsFailFastRetryNodeFulfilled: when failFast ends a Steps template while the
// failing item is wrapped in a Retry node, the Retry node is never moved out of Running,
// which keeps the workflow Running forever (#16849).
func TestStepsFailFastRetryNodeFulfilled(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/operator/steps-fail-fast-retry.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	setPodPhases(ctx, woc, func(*wfv1.NodeStatus) apiv1.PodPhase { return apiv1.PodFailed })
	for range 4 {
		woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
		woc.operate(ctx)
	}
	assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
	for _, n := range woc.wf.Status.Nodes {
		assert.True(t, n.Fulfilled(), "node %s (%s) left %s", n.Name, n.Type, n.Phase)
	}
}
