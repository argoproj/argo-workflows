package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kwait "k8s.io/apimachinery/pkg/util/wait"
	k8stesting "k8s.io/client-go/testing"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/packer"
)

// Reproduces the e2e regression: when a workflow's last HTTP/plugin nodes
// complete and the workflow update succeeds, the taskset must be cleaned
// (status nodes removed, spec tasks removed, completed label set).
func TestTaskSetCleanedWhenWorkflowCompletes(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(`
metadata:
  name: http-chain
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: driver
        template: http
      - name: component
        template: http
        depends: driver
  - name: http
    http:
      url: https://example.com
`)
	cancel, controller := newController(ctx, wf, defaultServiceAccount)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	driver := woc.wf.Status.Nodes.FindByDisplayName("driver")
	require.NotNil(t, driver)
	r4SetPodsPhase(t, ctx, woc, apiv1.PodRunning, func(pod *apiv1.Pod) bool { return pod.Name == woc.getAgentPodName() })

	// The agent reports the driver's result; the dependent node is then dispatched too.
	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{driver.ID: {Phase: wfv1.NodeSucceeded}})
	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)
	component := woc.wf.Status.Nodes.FindByDisplayName("component")
	require.NotNil(t, component)

	// The agent reports the component's result; the workflow completes.
	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{component.ID: {Phase: wfv1.NodeSucceeded}})
	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowSucceeded, woc.wf.Status.Phase)

	ts, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, ts.Status.Nodes, "status nodes left after completion")
	assert.Empty(t, ts.Spec.Tasks, "spec tasks left after completion")
	assert.Equal(t, "true", ts.Labels[common.LabelKeyCompleted])
}

// Same as above, but the workflow status is large enough to be compressed,
// like test/e2e's massive-executor workflow.
func TestTaskSetCleanedWhenCompressedWorkflowCompletes(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	restoreSize := packer.SetMaxWorkflowSize(4096)
	defer restoreSize()
	wf := wfv1.MustUnmarshalWorkflow(`
metadata:
  name: http-chain
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: driver
        template: http
      - name: component
        template: http
        depends: driver
  - name: http
    http:
      url: https://example.com
`)
	cancel, controller := newController(ctx, wf, defaultServiceAccount)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	driver := woc.wf.Status.Nodes.FindByDisplayName("driver")
	require.NotNil(t, driver)
	r4SetPodsPhase(t, ctx, woc, apiv1.PodRunning, func(pod *apiv1.Pod) bool { return pod.Name == woc.getAgentPodName() })

	big := strings.Repeat("HELLO_WORLD_123 ", 400)
	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{driver.ID: {
		Phase:   wfv1.NodeSucceeded,
		Outputs: &wfv1.Outputs{Parameters: []wfv1.Parameter{{Name: "big-text", Value: wfv1.AnyStringPtr(big)}}},
	}})
	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)
	component := woc.wf.Status.Nodes.FindByDisplayName("component")
	require.NotNil(t, component)

	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{component.ID: {
		Phase:   wfv1.NodeSucceeded,
		Outputs: &wfv1.Outputs{Parameters: []wfv1.Parameter{{Name: "big-text", Value: wfv1.AnyStringPtr(big)}}},
	}})
	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowSucceeded, woc.wf.Status.Phase)

	ts, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, ts.Status.Nodes, "status nodes left after completion")
	assert.Empty(t, ts.Spec.Tasks, "spec tasks left after completion")
	assert.Equal(t, "true", ts.Labels[common.LabelKeyCompleted])
}

// Covers #17878: the completing reconcile removes the taskset's entries and
// then fails to update the workflow. The removed entries must be put back —
// the agent runs each node once, so a lost result would leave its node pending
// forever — and the next reconcile must re-merge them and complete.
func TestTaskSetEntriesRestoredWhenWorkflowUpdateFails(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(`
metadata:
  name: http-chain
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: driver
        template: http
      - name: component
        template: http
        depends: driver
  - name: http
    http:
      url: https://example.com
`)
	cancel, controller := newController(ctx, wf, defaultServiceAccount)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	driver := woc.wf.Status.Nodes.FindByDisplayName("driver")
	require.NotNil(t, driver)
	r4SetPodsPhase(t, ctx, woc, apiv1.PodRunning, func(pod *apiv1.Pod) bool { return pod.Name == woc.getAgentPodName() })

	// The driver result is merged and cleaned up; the component is dispatched.
	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{driver.ID: {Phase: wfv1.NodeSucceeded}})
	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)
	component := woc.wf.Status.Nodes.FindByDisplayName("component")
	require.NotNil(t, component)
	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{component.ID: {Phase: wfv1.NodeSucceeded}})

	// Fail the workflow update that follows the taskset cleanup.
	failing := true
	controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failing {
			return true, nil, apierr.NewInternalError(fmt.Errorf("connection reset by peer"))
		}
		return false, nil, nil
	})

	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)

	// The update failed, so the workflow is still running on the API and the
	// component's task and result must have been restored.
	ts, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Len(t, ts.Spec.Tasks, 1, "restored taskset lost its remaining task")
	assert.Len(t, ts.Status.Nodes, 1, "restored taskset lost the reported result")
	assert.Equal(t, "false", ts.Labels[common.LabelKeyCompleted])

	stored, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, wfv1.WorkflowRunning, stored.Status.Phase)

	// Wait for the informer to see the restored result, then reconcile the
	// stored (unmerged) workflow: it re-merges the result and completes.
	require.NoError(t, kwait.PollUntilContextTimeout(ctx, 20*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		obj, exists, getErr := controller.wfTaskSetInformer.Informer().GetIndexer().GetByKey(wf.Namespace + "/" + wf.Name)
		if getErr != nil || !exists {
			return false, getErr
		}
		_, found := obj.(*wfv1.WorkflowTaskSet).Status.Nodes[component.ID]
		return found, nil
	}), "task set informer never saw the restored result")

	failing = false
	woc = newWorkflowOperationCtx(ctx, stored.DeepCopy(), controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowSucceeded, woc.wf.Status.Phase)

	ts, err = controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, ts.Status.Nodes, "status nodes left after completion")
	assert.Empty(t, ts.Spec.Tasks, "spec tasks left after completion")
	assert.Equal(t, "true", ts.Labels[common.LabelKeyCompleted])
}
