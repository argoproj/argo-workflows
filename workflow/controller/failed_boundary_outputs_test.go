package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestFailedStepsTemplateOutputDefault(t *testing.T) {
	t.Run("InnerContainerProducesOutput", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		wf := wfv1.MustUnmarshalWorkflow("@testdata/failed_boundary_outputs/steps-continue-on-default.yaml")
		controller, woc := operateWorkflow(ctx, t, wf)

		// Simulate the failing container pod finishing while still reporting its output default.
		innerPodNode := woc.wf.Status.Nodes.FindByDisplayName("run-failing-container")
		require.NotNil(t, innerPodNode)
		innerPodNode.Outputs = &wfv1.Outputs{
			Parameters: []wfv1.Parameter{{
				Name:  "message",
				Value: wfv1.AnyStringPtr("container-default"),
			}},
		}
		woc.wf.Status.Nodes.Set(ctx, innerPodNode.ID, *innerPodNode)
		makePodsPhase(ctx, woc, apiv1.PodFailed)

		// Reconcile the failed nested steps boundary and start print-output.
		woc = operate(ctx, woc.wf, controller)
		nested := woc.wf.Status.Nodes.FindByDisplayName("run-steps-template")
		require.NotNil(t, nested)
		assert.Equal(t, wfv1.NodeFailed, nested.Phase)
		require.NotNil(t, nested.Outputs)
		require.Len(t, nested.Outputs.Parameters, 1)
		assert.Equal(t, "container-default", nested.Outputs.Parameters[0].Value.String())

		consumer := woc.wf.Status.Nodes.FindByDisplayName("print-output")
		require.NotNil(t, consumer)
		require.NotNil(t, consumer.Inputs)
		require.Len(t, consumer.Inputs.Parameters, 1)
		assert.Equal(t, "container-default", consumer.Inputs.Parameters[0].Value.String())

		// Complete print-output pod and verify workflow finishes Succeeded.
		setPodPhases(ctx, woc, func(node *wfv1.NodeStatus) apiv1.PodPhase {
			if node.DisplayName == "print-output" {
				return apiv1.PodSucceeded
			}
			return ""
		})
		woc = operate(ctx, woc.wf, controller)
		assert.Equal(t, wfv1.WorkflowSucceeded, woc.wf.Status.Phase)
	})

	t.Run("InnerContainerProducesNoOutput", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		wf := wfv1.MustUnmarshalWorkflow("@testdata/failed_boundary_outputs/steps-continue-on-default.yaml")
		controller, woc := operateWorkflow(ctx, t, wf)

		// Fail the inner container with no outputs so the nested steps template falls back to its own default.
		makePodsPhase(ctx, woc, apiv1.PodFailed)
		woc = operate(ctx, woc.wf, controller)

		nested := woc.wf.Status.Nodes.FindByDisplayName("run-steps-template")
		require.NotNil(t, nested)
		assert.Equal(t, wfv1.NodeFailed, nested.Phase)
		require.NotNil(t, nested.Outputs)
		require.Len(t, nested.Outputs.Parameters, 1)
		assert.Equal(t, "steps-template-default", nested.Outputs.Parameters[0].Value.String())

		consumer := woc.wf.Status.Nodes.FindByDisplayName("print-output")
		require.NotNil(t, consumer)
		require.NotNil(t, consumer.Inputs)
		require.Len(t, consumer.Inputs.Parameters, 1)
		assert.Equal(t, "steps-template-default", consumer.Inputs.Parameters[0].Value.String())

		setPodPhases(ctx, woc, func(node *wfv1.NodeStatus) apiv1.PodPhase {
			if node.DisplayName == "print-output" {
				return apiv1.PodSucceeded
			}
			return ""
		})
		woc = operate(ctx, woc.wf, controller)
		assert.Equal(t, wfv1.WorkflowSucceeded, woc.wf.Status.Phase)
	})
}

func TestFailedDAGTemplateOutputDefault(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow("@testdata/failed_boundary_outputs/dag-continue-on-default.yaml")
	controller, woc := operateWorkflow(ctx, t, wf)

	makePodsPhase(ctx, woc, apiv1.PodFailed)
	woc = operate(ctx, woc.wf, controller)

	nested := woc.wf.Status.Nodes.FindByDisplayName("run-dag-template")
	require.NotNil(t, nested)
	assert.Equal(t, wfv1.NodeFailed, nested.Phase)
	require.NotNil(t, nested.Outputs)
	require.Len(t, nested.Outputs.Parameters, 1)
	assert.Equal(t, "dag-template-default", nested.Outputs.Parameters[0].Value.String())

	consumer := woc.wf.Status.Nodes.FindByDisplayName("print-output")
	require.NotNil(t, consumer)
	require.NotNil(t, consumer.Inputs)
	require.Len(t, consumer.Inputs.Parameters, 1)
	assert.Equal(t, "dag-template-default", consumer.Inputs.Parameters[0].Value.String())

	setPodPhases(ctx, woc, func(node *wfv1.NodeStatus) apiv1.PodPhase {
		if node.DisplayName == "print-output" {
			return apiv1.PodSucceeded
		}
		return ""
	})
	woc = operate(ctx, woc.wf, controller)
	assert.Equal(t, wfv1.WorkflowSucceeded, woc.wf.Status.Phase)
}

func TestFailedStepsTemplateMixedOutputsPreservesFailure(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow("@testdata/failed_boundary_outputs/steps-mixed-outputs.yaml")
	controller, woc := operateWorkflow(ctx, t, wf)

	podcs := controller.kubeclientset.CoreV1().Pods(wf.Namespace)
	pods, err := podcs.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, pods.Items, 1)
	stepAID := woc.nodeID(&pods.Items[0])

	makePodsPhase(ctx, woc, apiv1.PodFailed)
	woc = operate(ctx, woc.wf, controller)

	nested := woc.wf.Status.Nodes.FindByDisplayName("run-steps-template")
	require.NotNil(t, nested)
	assert.Equal(t, wfv1.NodeFailed, nested.Phase)
	assert.Equal(t, "child '"+stepAID+"' failed", nested.Message)
	require.NotNil(t, nested.Outputs)
	require.Len(t, nested.Outputs.Parameters, 1)
	assert.Equal(t, "defaulted", nested.Outputs.Parameters[0].Name)
	assert.Equal(t, "fallback", nested.Outputs.Parameters[0].Value.String())
}
