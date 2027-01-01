package controller

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	varkeys "github.com/argoproj/argo-workflows/v4/util/variables/keys"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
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

func TestFailedStepsTemplateMissingOutputWithoutDefault(t *testing.T) {
	t.Run("TerminatesConsumerWithoutInputDefault", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		wf := wfv1.MustUnmarshalWorkflow("@testdata/failed_boundary_outputs/steps-missing-output-no-default.yaml")
		require.NoError(t, validate.Workflow(ctx, nil, nil, wf.DeepCopy(), nil, validate.Opts{}))
		controller, woc := operateWorkflow(ctx, t, wf)

		makePodsPhase(ctx, woc, apiv1.PodFailed)
		woc = operate(ctx, woc.wf, controller)

		nested := woc.wf.Status.Nodes.FindByDisplayName("run-steps-template")
		require.NotNil(t, nested)
		assert.Equal(t, wfv1.NodeFailed, nested.Phase)
		assert.Nil(t, nested.Outputs)

		consumer := woc.wf.Status.Nodes.FindByDisplayName("print-output")
		require.NotNil(t, consumer)
		assert.Equal(t, wfv1.NodeError, consumer.Phase)
		assert.Contains(t, consumer.Message, "absent optional")
		assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
	})

	t.Run("UsesConsumerInputDefault", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		wf := wfv1.MustUnmarshalWorkflow("@testdata/failed_boundary_outputs/steps-missing-output-input-default.yaml")
		require.NoError(t, validate.Workflow(ctx, nil, nil, wf.DeepCopy(), nil, validate.Opts{}))
		controller, woc := operateWorkflow(ctx, t, wf)

		makePodsPhase(ctx, woc, apiv1.PodFailed)
		woc = operate(ctx, woc.wf, controller)

		nested := woc.wf.Status.Nodes.FindByDisplayName("run-steps-template")
		require.NotNil(t, nested)
		assert.Equal(t, wfv1.NodeFailed, nested.Phase)
		assert.Nil(t, nested.Outputs)

		consumer := woc.wf.Status.Nodes.FindByDisplayName("print-output")
		require.NotNil(t, consumer)
		require.NotNil(t, consumer.Inputs)
		require.Len(t, consumer.Inputs.Parameters, 1)
		assert.Equal(t, "input-fallback", consumer.Inputs.Parameters[0].Value.String())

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

func TestFailedDAGTemplateMixedOutputsAndExprFallback(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow("@testdata/failed_boundary_outputs/dag-mixed-outputs-consumers.yaml")
	require.NoError(t, validate.Workflow(ctx, nil, nil, wf.DeepCopy(), nil, validate.Opts{}))
	controller, woc := operateWorkflow(ctx, t, wf)

	makePodsPhase(ctx, woc, apiv1.PodFailed)
	woc = operate(ctx, woc.wf, controller)

	nested := woc.wf.Status.Nodes.FindByDisplayName("run-dag-template")
	require.NotNil(t, nested)
	assert.Equal(t, wfv1.NodeFailed, nested.Phase)
	require.NotNil(t, nested.Outputs)
	require.Len(t, nested.Outputs.Parameters, 1)
	assert.Equal(t, "defaulted", nested.Outputs.Parameters[0].Name)
	assert.Equal(t, "dag-fallback", nested.Outputs.Parameters[0].Value.String())

	fallback := woc.wf.Status.Nodes.FindByDisplayName("use-fallback")
	require.NotNil(t, fallback)
	require.NotNil(t, fallback.Inputs)
	require.Len(t, fallback.Inputs.Parameters, 2)
	assert.Equal(t, "dag-fallback", fallback.Inputs.Parameters[0].Value.String())
	assert.Equal(t, "expr-fallback", fallback.Inputs.Parameters[1].Value.String())

	missing := woc.wf.Status.Nodes.FindByDisplayName("use-missing")
	require.NotNil(t, missing)
	assert.Equal(t, wfv1.NodeError, missing.Phase)
	assert.Contains(t, missing.Message, "absent optional")

	setPodPhases(ctx, woc, func(node *wfv1.NodeStatus) apiv1.PodPhase {
		if node.DisplayName == "use-fallback" {
			return apiv1.PodSucceeded
		}
		return ""
	})
	woc = operate(ctx, woc.wf, controller)
	fallback = woc.wf.Status.Nodes.FindByDisplayName("use-fallback")
	require.NotNil(t, fallback)
	assert.Equal(t, wfv1.NodeSucceeded, fallback.Phase)
	assert.Equal(t, wfv1.WorkflowError, woc.wf.Status.Phase)
}

func TestFailedBoundaryHookErrSuppressesDefaultsAndTerminatesConsumer(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow("@testdata/failed_boundary_outputs/steps-hook-err-suppresses-outputs.yaml")
	require.NoError(t, validate.Workflow(ctx, nil, nil, wf.DeepCopy(), nil, validate.Opts{}))
	controller, woc := operateWorkflow(ctx, t, wf)

	r4RejectPodCreate(controller, func(pod *apiv1.Pod) bool {
		return strings.Contains(pod.Annotations[common.AnnotationKeyNodeName], ".hooks.running")
	}, apierr.NewForbidden(schema.GroupResource{Resource: "pods"}, "hook", fmt.Errorf("admission webhook denied the request")))

	makePodsPhase(ctx, woc, apiv1.PodRunning)
	woc = operate(ctx, woc.wf, controller)

	nested := woc.wf.Status.Nodes.FindByDisplayName("run-steps-template")
	require.NotNil(t, nested)
	assert.Equal(t, wfv1.NodeFailed, nested.Phase)
	assert.Nil(t, nested.Outputs, "hookErr must keep boundary outputs and defaults suppressed")

	consumer := woc.wf.Status.Nodes.FindByDisplayName("print-output")
	require.NotNil(t, consumer)
	assert.Equal(t, wfv1.NodeError, consumer.Phase)
	assert.Contains(t, consumer.Message, "absent optional")
	assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
}

func TestAddFailedBoundaryAbsentOutputsToScopeGating(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow("@testdata/failed_boundary_outputs/steps-mixed-outputs.yaml")
	_, woc := operateWorkflow(ctx, t, wf)
	tmplCtx, err := woc.createTemplateContext(ctx, wfv1.ResourceScopeLocal, "")
	require.NoError(t, err)

	boundaryHolder := &wfv1.WorkflowStep{Template: "steps-with-mixed-outputs"}

	t.Run("DoesNotMarkWhileRetryRunning", func(t *testing.T) {
		child := wfv1.NodeStatus{
			ID:    "retry-running-child",
			Type:  wfv1.NodeTypeSteps,
			Phase: wfv1.NodeFailed,
		}
		retry := wfv1.NodeStatus{
			ID:       "retry-running-node",
			Type:     wfv1.NodeTypeRetry,
			Phase:    wfv1.NodeRunning,
			Children: []string{child.ID},
		}
		woc.wf.Status.Nodes.Set(ctx, child.ID, child)
		woc.wf.Status.Nodes.Set(ctx, retry.ID, retry)

		scope := createScope(nil)
		woc.addFailedBoundaryAbsentOutputsToScope(ctx, tmplCtx, scope, varkeys.StepsNodeRef, "s", &retry, boundaryHolder)
		assert.False(t, scope.scope.IsSkipped("steps.s.outputs.parameters.missing"))
		assert.False(t, scope.scope.IsSkipped("steps.s.outputs.parameters.defaulted"))
	})

	t.Run("MarksAfterRetryExhausted", func(t *testing.T) {
		child := wfv1.NodeStatus{
			ID:    "retry-done-child",
			Type:  wfv1.NodeTypeSteps,
			Phase: wfv1.NodeFailed,
			Outputs: &wfv1.Outputs{
				Parameters: []wfv1.Parameter{{
					Name:  "defaulted",
					Value: wfv1.AnyStringPtr("v"),
				}},
			},
		}
		retry := wfv1.NodeStatus{
			ID:       "retry-done-node",
			Type:     wfv1.NodeTypeRetry,
			Phase:    wfv1.NodeFailed,
			Children: []string{child.ID},
		}
		woc.wf.Status.Nodes.Set(ctx, child.ID, child)
		woc.wf.Status.Nodes.Set(ctx, retry.ID, retry)

		scope := createScope(nil)
		woc.addFailedBoundaryAbsentOutputsToScope(ctx, tmplCtx, scope, varkeys.StepsNodeRef, "s", &retry, boundaryHolder)
		assert.False(t, scope.scope.IsSkipped("steps.s.outputs.parameters.defaulted"))
		assert.True(t, scope.scope.IsSkipped("steps.s.outputs.parameters.missing"))
	})

	t.Run("DoesNotMarkWhileHookUnfulfilled", func(t *testing.T) {
		hook := wfv1.NodeStatus{
			ID:       "hook-child",
			Type:     wfv1.NodeTypePod,
			Phase:    wfv1.NodeRunning,
			NodeFlag: &wfv1.NodeFlag{Hooked: true},
		}
		boundary := wfv1.NodeStatus{
			ID:       "hooked-boundary",
			Type:     wfv1.NodeTypeSteps,
			Phase:    wfv1.NodeFailed,
			Children: []string{hook.ID},
		}
		woc.wf.Status.Nodes.Set(ctx, hook.ID, hook)
		woc.wf.Status.Nodes.Set(ctx, boundary.ID, boundary)

		scope := createScope(nil)
		woc.addFailedBoundaryAbsentOutputsToScope(ctx, tmplCtx, scope, varkeys.StepsNodeRef, "s", &boundary, boundaryHolder)
		assert.False(t, scope.scope.IsSkipped("steps.s.outputs.parameters.missing"))

		hook.Phase = wfv1.NodeSucceeded
		woc.wf.Status.Nodes.Set(ctx, hook.ID, hook)
		woc.addFailedBoundaryAbsentOutputsToScope(ctx, tmplCtx, scope, varkeys.StepsNodeRef, "s", &boundary, boundaryHolder)
		assert.True(t, scope.scope.IsSkipped("steps.s.outputs.parameters.missing"))
	})

	t.Run("DoesNotMarkFailedPod", func(t *testing.T) {
		podNode := wfv1.NodeStatus{
			ID:    "failed-pod-node",
			Type:  wfv1.NodeTypePod,
			Phase: wfv1.NodeFailed,
		}
		woc.wf.Status.Nodes.Set(ctx, podNode.ID, podNode)

		scope := createScope(nil)
		woc.addFailedBoundaryAbsentOutputsToScope(ctx, tmplCtx, scope, varkeys.StepsNodeRef, "s", &podNode, &wfv1.WorkflowStep{Template: "failing-container"})
		assert.False(t, scope.scope.IsSkipped("steps.s.outputs.parameters.msg"))
	})
}

func TestBoundaryOutputResolutionErrorPreservesAvailableDefaults(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow("@testdata/failed_boundary_outputs/steps-output-error-preserves-default.yaml")
	require.NoError(t, validate.Workflow(ctx, nil, nil, wf.DeepCopy(), nil, validate.Opts{}))
	controller, woc := operateWorkflow(ctx, t, wf)

	makePodsPhase(ctx, woc, apiv1.PodFailed)
	woc = operate(ctx, woc.wf, controller)

	nested := woc.wf.Status.Nodes.FindByDisplayName("run-steps-template")
	require.NotNil(t, nested)
	assert.Equal(t, wfv1.NodeError, nested.Phase)
	assert.NotEmpty(t, nested.Message)
	require.NotNil(t, nested.Outputs)
	require.Len(t, nested.Outputs.Parameters, 1)
	assert.Equal(t, "defaulted", nested.Outputs.Parameters[0].Name)
	assert.Equal(t, "steps-fallback", nested.Outputs.Parameters[0].Value.String())

	defaulted := woc.wf.Status.Nodes.FindByDisplayName("print-defaulted")
	require.NotNil(t, defaulted)
	require.NotNil(t, defaulted.Inputs)
	require.Len(t, defaulted.Inputs.Parameters, 1)
	assert.Equal(t, "steps-fallback", defaulted.Inputs.Parameters[0].Value.String())

	missing := woc.wf.Status.Nodes.FindByDisplayName("print-missing")
	require.NotNil(t, missing)
	assert.Equal(t, wfv1.NodeError, missing.Phase)
	assert.Contains(t, missing.Message, "absent optional")

	setPodPhases(ctx, woc, func(node *wfv1.NodeStatus) apiv1.PodPhase {
		if node.DisplayName == "print-defaulted" {
			return apiv1.PodSucceeded
		}
		return ""
	})
	woc = operate(ctx, woc.wf, controller)
	defaulted = woc.wf.Status.Nodes.FindByDisplayName("print-defaulted")
	require.NotNil(t, defaulted)
	assert.Equal(t, wfv1.NodeSucceeded, defaulted.Phase)
	assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
}
