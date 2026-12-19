package controller

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// An HTTP node's result is merged, then the workflow update fails. The result
// must not be lost: the next operations must merge it again and complete the
// node.
func TestTaskSetResultSurvivesFailedWorkflowUpdate(t *testing.T) {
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

	// 1. Hand the driver to the agent, and have the agent pod run.
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	driver := woc.wf.Status.Nodes.FindByDisplayName("driver")
	require.NotNil(t, driver)
	r4SetPodsPhase(t, ctx, woc, apiv1.PodRunning, func(pod *apiv1.Pod) bool { return pod.Name == woc.getAgentPodName() })

	// 2. The agent reports the driver's result.
	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{driver.ID: {Phase: wfv1.NodeSucceeded}})

	// 3. Merge the result, and fail the workflow update.
	failUpdate := true
	controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failUpdate {
			return true, nil, apierr.NewInternalError(errors.New("connection reset by peer"))
		}
		return false, nil, nil
	})
	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)
	require.Equal(t, wfv1.NodeSucceeded, woc.wf.Status.Nodes[driver.ID].Phase, "the result is merged")
	failUpdate = false

	// 4. Operate from the stored workflow, as the controller does next.
	workflows := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace)
	stored, err := workflows.Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	for range 3 {
		newWorkflowOperationCtx(ctx, stored, controller).operate(ctx)
		stored, err = workflows.Get(ctx, wf.Name, metav1.GetOptions{})
		require.NoError(t, err)
	}
	assert.Equal(t, wfv1.NodeSucceeded, stored.Status.Nodes[driver.ID].Phase, "the driver's result is merged again")
}
