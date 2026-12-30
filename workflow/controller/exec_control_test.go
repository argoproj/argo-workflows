package controller

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestKillDaemonChildrenUnmarkPod(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, &v1alpha1.Workflow{
		Status: v1alpha1.WorkflowStatus{
			Nodes: v1alpha1.Nodes{
				"a": v1alpha1.NodeStatus{
					ID:         "a",
					BoundaryID: "a",
					Daemoned:   new(true),
				},
			},
		},
	}, controller)

	assert.NotNil(t, woc.wf.Status.Nodes["a"].Daemoned)
	// Error will be that it cannot find the pod, but we only care about the node status for this test
	woc.killDaemonedChildren(ctx, "a")
	assert.Nil(t, woc.wf.Status.Nodes["a"].Daemoned)
}

func TestHandleExecutionControlErrorMarksProvidedNode(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()

	workflow := v1alpha1.MustUnmarshalWorkflow("@testdata/exec_control/container-set-pod-pending.yaml")

	woc := newWorkflowOperationCtx(ctx, workflow, controller)

	containerSetNodeName := "container-set-termination-demopw5vv-842041608"

	assert.Equal(t, v1alpha1.NodePending, woc.wf.Status.Nodes[containerSetNodeName].Phase)

	woc.handleExecutionControlError(ctx, containerSetNodeName, &sync.RWMutex{}, "terminated")

	assert.Equal(t, v1alpha1.NodeFailed, woc.wf.Status.Nodes[containerSetNodeName].Phase)
}

func TestHandleExecutionControlErrorMarksChildNodes(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()

	workflow := v1alpha1.MustUnmarshalWorkflow("@testdata/exec_control/container-set-pod-pending.yaml")

	woc := newWorkflowOperationCtx(ctx, workflow, controller)

	containerSetNodeName := "container-set-termination-demopw5vv-842041608"
	step1NodeName := "container-set-termination-demopw5vv-893664226"
	step2NodeName := "container-set-termination-demopw5vv-876886607"

	assert.Equal(t, v1alpha1.NodePending, woc.wf.Status.Nodes[step1NodeName].Phase)
	assert.Equal(t, v1alpha1.NodePending, woc.wf.Status.Nodes[step2NodeName].Phase)

	woc.handleExecutionControlError(ctx, containerSetNodeName, &sync.RWMutex{}, "terminated")

	assert.Equal(t, v1alpha1.NodeFailed, woc.wf.Status.Nodes[step1NodeName].Phase)
	assert.Equal(t, v1alpha1.NodeFailed, woc.wf.Status.Nodes[step2NodeName].Phase)
}
