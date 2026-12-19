package controller

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

const resourceAgentWorkflow = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: resource-agent
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    inputs:
      artifacts:
      - name: manifest
        path: /tmp/manifest.yaml
        raw:
          data: x
    resource:
      action: create
      mode: %s
      setOwnerReference: true
      successCondition: data.state == ready
      %s
`

const inlineManifest = `manifest: |
        apiVersion: v1
        kind: ConfigMap
        metadata:
          name: my-configmap
        data:
          state: ready`

func TestResourceAgentMode(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(fmt.Sprintf(resourceAgentWorkflow, "agent", inlineManifest))
	cancel, controller := newController(ctx, wf, defaultServiceAccount)
	defer cancel()
	taskSets := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets("default")
	const nodeID = "resource-agent"

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	node := woc.wf.Status.Nodes[nodeID]
	assert.Equal(t, wfv1.NodeTypeResourceAgent, node.Type)
	assert.Equal(t, wfv1.NodePending, node.Phase)
	taskSet, err := taskSets.Get(ctx, "resource-agent", metav1.GetOptions{})
	require.NoError(t, err)
	require.Contains(t, taskSet.Spec.Tasks, nodeID)
	assert.Contains(t, taskSet.Spec.Tasks[nodeID].Resource.Manifest, "ownerReferences")
	pods, err := listPods(ctx, woc)
	require.NoError(t, err)
	require.Len(t, pods.Items, 1)
	assert.Equal(t, woc.getAgentPodName(), pods.Items[0].Name)

	makePodsPhase(ctx, woc, apiv1.PodRunning)

	report := func(result wfv1.NodeResult) *wfOperationCtx {
		taskSet, err := taskSets.Get(ctx, "resource-agent", metav1.GetOptions{})
		require.NoError(t, err)
		taskSet.Status.Nodes = map[string]wfv1.NodeResult{nodeID: result}
		_, err = taskSets.Update(ctx, taskSet, metav1.UpdateOptions{})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			cached, err := woc.getWorkflowTaskSet()
			return err == nil && cached != nil && cached.Status.Nodes[nodeID].Phase == result.Phase
		}, 5*time.Second, 10*time.Millisecond)
		next := newWorkflowOperationCtx(ctx, woc.wf, controller)
		next.operate(ctx)
		return next
	}

	woc = report(wfv1.NodeResult{Phase: wfv1.NodeRunning})
	node = woc.wf.Status.Nodes[nodeID]
	assert.Equal(t, wfv1.NodeRunning, node.Phase)
	assert.True(t, node.FinishedAt.IsZero())
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)

	name := "my-configmap"
	woc = report(wfv1.NodeResult{Phase: wfv1.NodeSucceeded, Outputs: &wfv1.Outputs{Parameters: []wfv1.Parameter{{Name: "name", Value: wfv1.AnyStringPtr(name)}}}})
	node = woc.wf.Status.Nodes[nodeID]
	assert.Equal(t, wfv1.NodeSucceeded, node.Phase)
	assert.False(t, node.FinishedAt.IsZero())
	assert.Equal(t, name, node.Outputs.Parameters[0].Value.String())

	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowSucceeded, woc.wf.Status.Phase)
}

func TestResourcePodModeIsUnchanged(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(fmt.Sprintf(resourceAgentWorkflow, "pod", inlineManifest))
	cancel, controller := newController(ctx, wf, defaultServiceAccount)
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.Equal(t, wfv1.NodeTypePod, woc.wf.Status.Nodes["resource-agent"].Type)
	pods, err := listPods(ctx, woc)
	require.NoError(t, err)
	require.Len(t, pods.Items, 1)
	assert.Equal(t, "resource-agent", pods.Items[0].Name)
	assert.False(t, woc.hasTaskSetNodes())
}

func TestResourceAgentModeRejectsManifestFrom(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(fmt.Sprintf(resourceAgentWorkflow, "agent", "manifestFrom: {artifact: {name: manifest}}"))
	cancel, controller := newController(ctx, wf, defaultServiceAccount)
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	node := woc.wf.Status.Nodes["resource-agent"]
	assert.Equal(t, wfv1.NodeError, node.Phase)
	assert.Contains(t, node.Message, "does not support manifestFrom")
}
