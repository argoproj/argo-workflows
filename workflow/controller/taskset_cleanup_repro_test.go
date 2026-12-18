package controller

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/argoproj/argo-workflows/v4/persist/sqldb/mocks"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/hydrator"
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
// like test/e2e's massive-executor workflow. The real hydrator is installed
// so the stored workflow is actually compressed: a cleanup that read the
// dehydrated Status.Nodes instead of the nodes captured before Dehydrate
// would leave the taskset entries behind.
func TestTaskSetCleanedWhenCompressedWorkflowCompletes(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	restoreSize := packer.SetMaxWorkflowSize(4096)
	defer restoreSize()
	repo := &mocks.OffloadNodeStatusRepo{}
	repo.On("Save", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("my-offloaded-version", nil)
	repo.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(wfv1.Nodes{}, nil)
	repo.On("IsEnabled").Return(true)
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
	cancel, controller := newController(ctx, wf, defaultServiceAccount, func(wfc *WorkflowController) {
		wfc.hydrator = hydrator.New(repo)
	})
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

	stored, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotEmpty(t, stored.Status.CompressedNodes, "stored workflow was not compressed")
	assert.Empty(t, stored.Status.Nodes, "stored workflow kept plain nodes")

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

// Covers #17878: the completing reconcile fails to update the workflow. The
// task set is untouched — its finished entries are removed only after a
// successful update — and the next reconcile re-merges the result and
// completes.
func TestTaskSetUntouchedWhenWorkflowUpdateFails(t *testing.T) {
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

	// Fail the workflow update the completing reconcile saves.
	failing := true
	controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failing {
			return true, nil, apierr.NewInternalError(fmt.Errorf("connection reset by peer"))
		}
		return false, nil, nil
	})

	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)

	// The update failed, so nothing was persisted and the task set is
	// untouched: the component's task and result remain for the next
	// reconcile to merge.
	ts, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Len(t, ts.Spec.Tasks, 1, "the component's task was removed before its completion was persisted")
	assert.Len(t, ts.Status.Nodes, 1, "the component's result was removed before its completion was persisted")
	assert.NotEqual(t, "true", ts.Labels[common.LabelKeyCompleted])

	stored, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, wfv1.WorkflowRunning, stored.Status.Phase)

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

// When the completing update is a conflict, the re-apply can still succeed —
// and the entries are removed after that persisted update, not before it.
func TestTaskSetEntriesRemovedAfterConflictRecovers(t *testing.T) {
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

	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{driver.ID: {Phase: wfv1.NodeSucceeded}})
	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)
	component := woc.wf.Status.Nodes.FindByDisplayName("component")
	require.NotNil(t, component)
	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{component.ID: {Phase: wfv1.NodeSucceeded}})

	// The first update conflicts; the re-apply then succeeds.
	conflicted := true
	controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
		if conflicted {
			conflicted = false
			return true, nil, apierr.NewConflict(schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}, wf.Name, fmt.Errorf("the object has been modified"))
		}
		return false, nil, nil
	})

	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)

	stored, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, wfv1.WorkflowSucceeded, stored.Status.Phase)

	ts, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, ts.Status.Nodes, "status nodes restored after a successful re-apply")
	assert.Empty(t, ts.Spec.Tasks, "spec tasks restored after a successful re-apply")
	assert.Equal(t, "true", ts.Labels[common.LabelKeyCompleted])
}

// The same rule on the size-limit path: when the completing update is rejected
// as too large but the terminal-Error fallback persist goes through, the
// entries are removed after it — a terminal workflow is never reconciled
// again, so nothing else would clean them up.
func TestTaskSetEntriesRemovedAfterSizeErrPersist(t *testing.T) {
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

	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{driver.ID: {Phase: wfv1.NodeSucceeded}})
	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)
	component := woc.wf.Status.Nodes.FindByDisplayName("component")
	require.NotNil(t, component)
	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{component.ID: {Phase: wfv1.NodeSucceeded}})

	// The completing update is too large; the terminal-Error fallback persists.
	tooLarge := true
	controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
		if tooLarge {
			tooLarge = false
			return true, nil, apierr.NewRequestEntityTooLargeError("limit is 3145728")
		}
		return false, nil, nil
	})

	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)

	stored, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, wfv1.WorkflowError, stored.Status.Phase)

	ts, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, ts.Status.Nodes, "status nodes left after a terminal workflow persisted")
	assert.Empty(t, ts.Spec.Tasks, "spec tasks left after a terminal workflow persisted")
	assert.Equal(t, "true", ts.Labels[common.LabelKeyCompleted])
}

// When the terminal-Error fallback persist fails too, nothing persisted: the
// workflow is still running on the API, so the task set is untouched for the
// next reconcile to merge the results again.
func TestTaskSetUntouchedWhenSizeErrPersistFails(t *testing.T) {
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

	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{driver.ID: {Phase: wfv1.NodeSucceeded}})
	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)
	component := woc.wf.Status.Nodes.FindByDisplayName("component")
	require.NotNil(t, component)
	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{component.ID: {Phase: wfv1.NodeSucceeded}})

	// Both the completing update and the terminal-Error fallback are too large.
	controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierr.NewRequestEntityTooLargeError("limit is 3145728")
	})

	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)

	stored, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, wfv1.WorkflowRunning, stored.Status.Phase)

	ts, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Len(t, ts.Spec.Tasks, 1, "the component's task was removed before its completion was persisted")
	assert.Len(t, ts.Status.Nodes, 1, "the component's result was removed before its completion was persisted")
	assert.NotEqual(t, "true", ts.Labels[common.LabelKeyCompleted])
}

// A successful fallback update does not guarantee a terminal workflow: while a
// task result is still syncing, markWorkflowPhase refuses the completed
// transition, so the persisted workflow stays Running and reconciles again.
// The entries stay — they still hold a result the workflow has not persisted —
// for that next save to remove once it saves the completions.
func TestTaskSetEntriesKeptWhenSizeErrPersistIsNonterminal(t *testing.T) {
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

	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{driver.ID: {Phase: wfv1.NodeSucceeded}})
	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)
	component := woc.wf.Status.Nodes.FindByDisplayName("component")
	require.NotNil(t, component)
	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{component.ID: {Phase: wfv1.NodeSucceeded}})

	// A task result still syncing blocks the completed-phase transition, so
	// the fallback's markWorkflowError leaves the workflow Running.
	next := woc.wf.DeepCopy()
	next.Status.TaskResultsCompletionStatus = map[string]bool{component.ID: false}

	// The completing update is too large; the fallback update succeeds.
	tooLarge := true
	controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
		if tooLarge {
			tooLarge = false
			return true, nil, apierr.NewRequestEntityTooLargeError("limit is 3145728")
		}
		return false, nil, nil
	})

	woc = newWorkflowOperationCtx(ctx, next, controller)
	woc.operate(ctx)

	stored, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, wfv1.WorkflowRunning, stored.Status.Phase)

	ts, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Len(t, ts.Spec.Tasks, 1, "the component's task was removed while the workflow keeps reconciling")
	assert.Len(t, ts.Status.Nodes, 1, "the component's result was removed while the workflow keeps reconciling")
	assert.NotEqual(t, "true", ts.Labels[common.LabelKeyCompleted])
}

// A failed removal while the workflow still runs is retried by the next save:
// the delete patch is rebuilt from every fulfilled node, so the entries a
// save failed to remove are removed once a later update succeeds.
func TestTaskSetRemovalRetriedByNextSave(t *testing.T) {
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
      - name: slow
        template: http
  - name: http
    http:
      url: https://example.com
`)
	cancel, controller := newController(ctx, wf, defaultServiceAccount)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	driver := woc.wf.Status.Nodes.FindByDisplayName("driver")
	slow := woc.wf.Status.Nodes.FindByDisplayName("slow")
	require.NotNil(t, driver)
	require.NotNil(t, slow)
	r4SetPodsPhase(t, ctx, woc, apiv1.PodRunning, func(pod *apiv1.Pod) bool { return pod.Name == woc.getAgentPodName() })

	// The driver completes; the slow task has only reported a running result so far.
	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{
		driver.ID: {Phase: wfv1.NodeSucceeded},
		slow.ID:   {Phase: wfv1.NodeRunning},
	})

	// Fail the reconcile's taskset patches — both the unfinished tasks' write
	// and the removal after the update.
	failing := true
	controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("patch", "workflowtasksets", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failing {
			return true, nil, apierr.NewInternalError(fmt.Errorf("connection reset by peer"))
		}
		return false, nil, nil
	})

	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)
	require.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
	failing = false

	// The removal failed, so the finished driver's entries are still there.
	ts, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Contains(t, ts.Spec.Tasks, driver.ID)
	assert.Contains(t, ts.Status.Nodes, driver.ID)

	// The next save rebuilds the delete set and removes them.
	stored, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	woc = newWorkflowOperationCtx(ctx, stored.DeepCopy(), controller)
	woc.operate(ctx)
	require.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)

	ts, err = controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotContains(t, ts.Spec.Tasks, driver.ID, "the failed removal was not retried")
	assert.NotContains(t, ts.Status.Nodes, driver.ID, "the failed removal was not retried")
	assert.Contains(t, ts.Spec.Tasks, slow.ID, "the running task was removed")
	assert.Contains(t, ts.Status.Nodes, slow.ID, "the running task's result was removed")
}

// A fulfilled workflow is never reconciled again, so the removal in its last
// save retries transient errors: after a transient failure the same operation
// still leaves a clean, completed-labeled task set.
func TestTaskSetRemovalRetriedOnTransientError(t *testing.T) {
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

	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{driver.ID: {Phase: wfv1.NodeSucceeded}})
	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)
	component := woc.wf.Status.Nodes.FindByDisplayName("component")
	require.NotNil(t, component)
	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{component.ID: {Phase: wfv1.NodeSucceeded}})

	// Fail the first removal patch with a transient error; the fulfilled
	// workflow's removal must retry it.
	patches := 0
	controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("patch", "workflowtasksets", func(k8stesting.Action) (bool, runtime.Object, error) {
		patches++
		if patches == 1 {
			return true, nil, apierr.NewInternalError(fmt.Errorf("connection reset by peer"))
		}
		return false, nil, nil
	})

	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowSucceeded, woc.wf.Status.Phase)
	assert.Greater(t, patches, 1, "the transient failure was not retried")

	ts, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, ts.Status.Nodes, "status nodes left after completion")
	assert.Empty(t, ts.Spec.Tasks, "spec tasks left after completion")
	assert.Equal(t, "true", ts.Labels[common.LabelKeyCompleted])
}
