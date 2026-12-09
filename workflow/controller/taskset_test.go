package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/argoproj/argo-workflows/v4/util/logging"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

func TestCreateTaskSet(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/taskset/create-task-set-workflow.yaml")
	ctx := logging.TestContext(t.Context())
	var ts wfv1.WorkflowTaskSet
	wfv1.MustUnmarshal("@testdata/taskset/create-task-set-taskset.yaml", &ts)

	t.Run("CreateTaskSet", func(t *testing.T) {
		cancel, controller := newController(ctx, wf, ts, defaultServiceAccount)
		defer cancel()
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		tslist, err := woc.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets("default").List(ctx, v1.ListOptions{})
		require.NoError(t, err)
		assert.NotEmpty(t, tslist.Items)
		assert.Len(t, tslist.Items, 1)
		for _, ts := range tslist.Items {
			assert.NotNil(t, ts)
			assert.Equal(t, ts.Name, wf.Name)
			assert.Equal(t, ts.Namespace, wf.Namespace)
			assert.Len(t, ts.Spec.Tasks, 1)
		}
		pods, err := woc.controller.kubeclientset.CoreV1().Pods("default").List(ctx, v1.ListOptions{})
		require.NoError(t, err)
		assert.NotEmpty(t, pods.Items)
		assert.Len(t, pods.Items, 1)
		for _, pod := range pods.Items {
			assert.NotNil(t, pod)
			assert.True(t, strings.HasSuffix(pod.Name, "-agent"))
		}
	})
	t.Run("CreateTaskSetWithInstanceID", func(t *testing.T) {
		cancel, controller := newController(ctx, wf, ts, defaultServiceAccount)
		defer cancel()
		controller.Config.InstanceID = "testID"
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		tslist, err := woc.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets("default").List(ctx, v1.ListOptions{})
		require.NoError(t, err)
		assert.NotEmpty(t, tslist.Items)
		assert.Len(t, tslist.Items, 1)
		for _, ts := range tslist.Items {
			assert.NotNil(t, ts)
			assert.Equal(t, ts.Name, wf.Name)
			assert.Equal(t, ts.Namespace, wf.Namespace)
			assert.Len(t, ts.Spec.Tasks, 1)
			assert.Equal(t, "testID", ts.Labels[common.LabelKeyControllerInstanceID], "WorkflowTaskSet should have instanceID label")
		}
		pods, err := woc.controller.kubeclientset.CoreV1().Pods("default").List(ctx, v1.ListOptions{})
		require.NoError(t, err)
		assert.NotEmpty(t, pods.Items)
		assert.Len(t, pods.Items, 1)
		for _, pod := range pods.Items {
			assert.NotNil(t, pod)
			assert.True(t, strings.HasSuffix(pod.Name, "-agent"))
			assert.Equal(t, "testID", pod.Labels[common.LabelKeyControllerInstanceID])
		}
	})
}

// TestCreateTaskSetLeavesAPooledTaskSet checks that a workflow named like a
// pooled task's TaskSet doesn't patch its agent tasks into that TaskSet.
func TestCreateTaskSetLeavesAPooledTaskSet(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/taskset/create-task-set-workflow.yaml")
	ctx := logging.TestContext(t.Context())
	pooled := &wfv1.WorkflowTaskSet{
		ObjectMeta: v1.ObjectMeta{
			Namespace: wf.Namespace,
			Name:      wf.Name,
			Labels:    map[string]string{common.LabelKeyWorkflow: "victim", common.LabelKeyPoolHash: "hash-1"},
		},
		Spec: wfv1.WorkflowTaskSetSpec{Tasks: map[string]wfv1.Template{"victim-1": {Name: "work"}}},
	}
	cancel, controller := newController(ctx, wf.DeepCopy(), pooled, defaultServiceAccount)
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wf.DeepCopy(), controller)
	woc.operate(ctx)
	// The write fails on every reconcile, so the tasks fail rather than wait.
	node, err := woc.wf.GetNodeByName("http-template[0].good")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeError, node.Phase)
	assert.Contains(t, node.Message, "is a pooled task's")
	// Nor does removing the finished tasks' status, which would also label
	// the TaskSet completed.
	woc.wf.Status.Phase = wfv1.WorkflowError
	_, rmErr := woc.removeCompletedTaskSetStatus(ctx, woc.wf.Status.Nodes)
	require.ErrorIs(t, rmErr, errPooledTaskSetName)
	got, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(wf.Namespace).Get(ctx, wf.Name, v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, pooled.Spec.Tasks, got.Spec.Tasks)
	assert.Equal(t, pooled.Labels, got.Labels)
	assert.Empty(t, got.Status.Nodes)
}

// TestPatchTaskSetReadsNoTaskSet checks that guarding a workflow's own agent
// TaskSet against a pooled task's name reads nothing from the API server,
// even when the agent TaskSet isn't cached yet.
func TestPatchTaskSetReadsNoTaskSet(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/taskset/create-task-set-workflow.yaml")
	ctx := logging.TestContext(t.Context())
	own := &wfv1.WorkflowTaskSet{ObjectMeta: v1.ObjectMeta{Namespace: wf.Namespace, Name: wf.Name}}
	cancel, controller := newController(ctx, wf.DeepCopy(), own, defaultServiceAccount)
	defer cancel()
	// As just after the agent TaskSet was created.
	require.NoError(t, controller.wfTaskSetInformer.Informer().GetStore().Delete(own))
	clientset := controller.wfclientset.(*fakewfclientset.Clientset)
	clientset.ClearActions()

	woc := newWorkflowOperationCtx(ctx, wf.DeepCopy(), controller)
	woc.operate(ctx)
	var patched bool
	for _, action := range clientset.Actions() {
		if action.GetResource().Resource != "workflowtasksets" {
			continue
		}
		assert.NotEqual(t, "get", action.GetVerb(), "the guard reads the pooled TaskSet cache")
		patched = patched || action.GetVerb() == "patch"
	}
	assert.True(t, patched, "the agent tasks were patched in")
}

func TestRemoveCompletedTaskSetStatus(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/taskset/remove-completed-task-set-status-workflow.yaml")
	ctx := logging.TestContext(t.Context())
	var ts wfv1.WorkflowTaskSet
	wfv1.MustUnmarshal("@testdata/taskset/remove-completed-task-set-status-taskset.yaml", &ts)
	t.Run("RemoveCompletedTaskSetStatus", func(t *testing.T) {
		cancel, controller := newController(ctx, wf, ts)
		defer cancel()
		_, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets("default").Create(ctx, &ts, v1.CreateOptions{})
		require.NoError(t, err)
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		_, err = woc.removeCompletedTaskSetStatus(ctx, woc.wf.Status.Nodes)
		require.NoError(t, err)
		tslist, err := woc.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets("default").List(ctx, v1.ListOptions{})
		require.NoError(t, err)
		assert.NotEmpty(t, tslist.Items)
		assert.Len(t, tslist.Items, 1)

		for _, ts := range tslist.Items {
			assert.NotNil(t, ts)
			assert.Equal(t, ts.Name, wf.Name)
			assert.Equal(t, ts.Namespace, wf.Namespace)
			assert.Empty(t, ts.Spec.Tasks)
			assert.Empty(t, ts.Status.Nodes)
		}
	})
}

func TestNonHTTPTemplateScenario(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	wf := wfv1.MustUnmarshalWorkflow(helloWorldWf)
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	t.Run("removeCompletedTaskSetStatus", func(t *testing.T) {
		woc.operate(ctx)
		_, err := woc.removeCompletedTaskSetStatus(ctx, woc.wf.Status.Nodes)
		require.NoError(t, err)
	})
}

// reconcileTaskSetNodeID is the ID of the HTTP node in the reconcile-task-set
// fixtures (testdata/taskset/reconcile-task-set-with-memoization-*.yaml): the
// key of the node in the workflow's status.nodes and of its task in the task
// set's spec.tasks and status.nodes. Node IDs are the workflow name plus a hash
// of the node name, so it must match those files.
const reconcileTaskSetNodeID = "http-template-fqgsf-2338098285"

// newReconcileTaskSetWoc builds an operation context for the reconcile-task-set
// workflow and its task set, after mutate (if any) adjusts them. The task set is
// created and its results reported, as the agent would.
func newReconcileTaskSetWoc(t *testing.T, mutate func(wf *wfv1.Workflow, ts *wfv1.WorkflowTaskSet)) (*wfOperationCtx, *WorkflowController) {
	t.Helper()
	wf := wfv1.MustUnmarshalWorkflow("@testdata/taskset/reconcile-task-set-with-memoization-workflow.yaml")
	var ts wfv1.WorkflowTaskSet
	wfv1.MustUnmarshal("@testdata/taskset/reconcile-task-set-with-memoization-taskset.yaml", &ts)
	if mutate != nil {
		mutate(wf, &ts)
	}
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf, ts)
	t.Cleanup(cancel)
	results := ts.Status.Nodes
	ts.Status.Nodes = nil
	_, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets("default").Create(ctx, &ts, v1.CreateOptions{})
	require.NoError(t, err)
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	r4ReportTaskSet(ctx, t, woc, results)
	return woc, controller
}

func TestReconcileTaskSetWithMemoization(t *testing.T) {
	t.Run("MemoizeOnTaskSetSucceeded", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		woc, controller := newReconcileTaskSetWoc(t, nil)
		err := woc.mergeTaskSetResults(ctx)
		require.NoError(t, err)
		memo, err := controller.kubeclientset.CoreV1().ConfigMaps("default").Get(ctx, "cache-demo-1", v1.GetOptions{})
		require.NoError(t, err)
		assert.NotEmpty(t, memo.Data["cache-demo-1"])
	})
}

var taskSetTooLargeWf = `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: taskset-too-large
  namespace: default
spec:
  entrypoint: main
  templates:
    - name: main
      steps:
        - - name: running
            template: http
          - name: new
            template: http
    - name: http
      http:
        url: https://www.google.com/
`

func TestTaskSetRequestEntityTooLarge(t *testing.T) {
	tooLarge := apierr.NewRequestEntityTooLargeError("limit is 3145728")

	t.Run("Create", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		wf := wfv1.MustUnmarshalWorkflow(httpwf)
		cancel, controller := newController(ctx, wf, defaultServiceAccount)
		defer cancel()
		creates := 0
		controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("create", "workflowtasksets", func(k8stesting.Action) (bool, runtime.Object, error) {
			creates++
			return true, nil, tooLarge
		})
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)

		node := woc.wf.Status.Nodes[wf.Name]
		assert.Equal(t, wfv1.NodeError, node.Phase)
		assert.Contains(t, node.Message, "size limit")
		assert.Contains(t, node.Message, "limit is 3145728")
		_, err := controller.kubeclientset.CoreV1().Pods(wf.Namespace).Get(ctx, woc.getAgentPodName(), v1.GetOptions{})
		assert.True(t, apierr.IsNotFound(err), "no agent pod is created for a taskset that was never written")

		woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
		woc.operate(ctx)
		assert.Equal(t, wfv1.WorkflowError, woc.wf.Status.Phase)
		assert.Equal(t, 1, creates, "the errored task is not written again")
	})

	t.Run("Patch", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		wf := wfv1.MustUnmarshalWorkflow(taskSetTooLargeWf)
		runningID := wf.NodeID(wf.Name + "[0].running")
		newID := wf.NodeID(wf.Name + "[0].new")
		ts := &wfv1.WorkflowTaskSet{
			ObjectMeta: v1.ObjectMeta{Name: wf.Name, Namespace: wf.Namespace},
			Spec: wfv1.WorkflowTaskSetSpec{
				Tasks: map[string]wfv1.Template{runningID: *wf.GetTemplateByName("http")},
			},
		}
		cancel, controller := newController(ctx, wf, ts, defaultServiceAccount)
		defer cancel()
		controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("patch", "workflowtasksets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, tooLarge
		})
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)

		running := woc.wf.Status.Nodes[runningID]
		assert.Equal(t, wfv1.NodePending, running.Phase, "a task already in the taskset is left to the agent")
		added := woc.wf.Status.Nodes[newID]
		assert.Equal(t, wfv1.NodeError, added.Phase)
		assert.Contains(t, added.Message, "size limit")
	})

	// newPatchTooLarge returns an operation context over a workflow whose
	// taskset, as the informer has it, holds the running task only, with
	// patches rejected as too large and gets answered by get.
	newPatchTooLarge := func(ctx context.Context, t *testing.T, get k8stesting.ReactionFunc) (*wfOperationCtx, string) {
		t.Helper()
		wf := wfv1.MustUnmarshalWorkflow(taskSetTooLargeWf)
		runningID := wf.NodeID(wf.Name + "[0].running")
		ts := &wfv1.WorkflowTaskSet{
			ObjectMeta: v1.ObjectMeta{Name: wf.Name, Namespace: wf.Namespace},
			Spec: wfv1.WorkflowTaskSetSpec{
				Tasks: map[string]wfv1.Template{runningID: *wf.GetTemplateByName("http")},
			},
		}
		cancel, controller := newController(ctx, wf, ts, defaultServiceAccount)
		t.Cleanup(cancel)
		fake := controller.wfclientset.(*fakewfclientset.Clientset)
		fake.PrependReactor("patch", "workflowtasksets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, tooLarge
		})
		fake.PrependReactor("get", "workflowtasksets", get)
		return newWorkflowOperationCtx(ctx, wf, controller), wf.NodeID(wf.Name + "[0].new")
	}

	t.Run("TaskSetNewerThanInformer", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		woc, newID := newPatchTooLarge(ctx, t, func(k8stesting.Action) (bool, runtime.Object, error) {
			// an earlier write the informer has not seen yet holds both tasks
			wf := wfv1.MustUnmarshalWorkflow(taskSetTooLargeWf)
			return true, &wfv1.WorkflowTaskSet{
				ObjectMeta: v1.ObjectMeta{Name: wf.Name, Namespace: wf.Namespace},
				Spec: wfv1.WorkflowTaskSetSpec{Tasks: map[string]wfv1.Template{
					wf.NodeID(wf.Name + "[0].running"): *wf.GetTemplateByName("http"),
					wf.NodeID(wf.Name + "[0].new"):     *wf.GetTemplateByName("http"),
				}},
			}, nil
		})
		woc.operate(ctx)
		assert.Equal(t, wfv1.NodePending, woc.wf.Status.Nodes[newID].Phase, "a task the API server has is left to the agent")
	})

	t.Run("TaskSetUnreadable", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		woc, newID := newPatchTooLarge(ctx, t, func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierr.NewInternalError(errors.New("unavailable"))
		})
		woc.operate(ctx)
		assert.Equal(t, wfv1.NodePending, woc.wf.Status.Nodes[newID].Phase, "nothing is errored until the taskset can be read")
	})
}

// A node that has already finished, such as one errored because its agent
// pod failed, keeps its phase and message when the task set still holds a
// stale result for it (#14200).
func TestReconcileTaskSetKeepsFinishedNode(t *testing.T) {
	const message = `agent pod failed with reason:"The node was low on resource: ephemeral-storage."`
	woc, _ := newReconcileTaskSetWoc(t, func(wf *wfv1.Workflow, ts *wfv1.WorkflowTaskSet) {
		node := wf.Status.Nodes[reconcileTaskSetNodeID]
		node.Phase = wfv1.NodeError
		node.Message = message
		wf.Status.Nodes[reconcileTaskSetNodeID] = node
		ts.Status.Nodes[reconcileTaskSetNodeID] = wfv1.NodeResult{Phase: wfv1.NodePending, Message: "Queuing"}
	})
	require.NoError(t, woc.mergeTaskSetResults(logging.TestContext(t.Context())))
	assert.Equal(t, wfv1.NodeError, woc.wf.Status.Nodes[reconcileTaskSetNodeID].Phase)
	assert.Equal(t, message, woc.wf.Status.Nodes[reconcileTaskSetNodeID].Message)
}

var taskSetChainWf = `
metadata:
  name: taskset-chain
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
            template: wait
            depends: driver
    - name: http
      http:
        url: http://localhost
    - name: wait
      suspend: {}
`

// startTaskSetWorkflow runs the first operation of manifest, which hands its
// HTTP and plugin nodes to the agent, and has the agent pod report Running, as
// the kubelet would: the fake clientset creates the pod with no phase, which
// pod reconciliation treats as an agent failure.
func startTaskSetWorkflow(ctx context.Context, t *testing.T, manifest string) *wfOperationCtx {
	t.Helper()
	wf := wfv1.MustUnmarshalWorkflow(manifest)
	cancel, controller := newController(ctx, wf, defaultServiceAccount)
	t.Cleanup(cancel)
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	r4SetPodsPhase(t, ctx, woc, apiv1.PodRunning, r4AgentPod(woc))
	return woc
}

// reportTaskSetResults has the agent report results, then returns a fresh
// operation context for woc's workflow, changed by mutate if it is not nil.
func reportTaskSetResults(ctx context.Context, t *testing.T, woc *wfOperationCtx, results map[string]wfv1.NodeResult, mutate func(wf *wfv1.Workflow)) *wfOperationCtx {
	t.Helper()
	r4ReportTaskSet(ctx, t, woc, results)
	next := woc.wf.DeepCopy()
	if mutate != nil {
		mutate(next)
	}
	return newWorkflowOperationCtx(ctx, next, woc.controller)
}

// dispatchTaskSetChain starts taskSetChainWf, which hands the driver to the
// agent, then has the agent report the driver as succeeded. It returns a
// fresh operation context and the driver's node ID.
func dispatchTaskSetChain(ctx context.Context, t *testing.T, mutate func(wf *wfv1.Workflow)) (*wfOperationCtx, string) {
	t.Helper()
	woc := startTaskSetWorkflow(ctx, t, taskSetChainWf)
	require.Nil(t, woc.wf.Status.Nodes.FindByDisplayName("component"))
	driver := woc.wf.Status.Nodes.FindByDisplayName("driver")
	require.NotNil(t, driver)
	return reportTaskSetResults(ctx, t, woc, map[string]wfv1.NodeResult{driver.ID: {Phase: wfv1.NodeSucceeded}}, mutate), driver.ID
}

// The operation that merges an HTTP or plugin node's result starts the nodes
// that depend on it, as for pod nodes, rather than leaving them to the next
// reconcile.
func TestTaskSetResultStartsDependantsInSameOperation(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	woc, driverID := dispatchTaskSetChain(ctx, t, nil)
	woc.operate(ctx)
	assert.Equal(t, wfv1.NodeSucceeded, woc.wf.Status.Nodes[driverID].Phase)
	component := woc.wf.Status.Nodes.FindByDisplayName("component")
	require.NotNil(t, component, "the dependant starts in the operation that merges the result")
	assert.Equal(t, wfv1.NodeRunning, component.Phase)
}

// assertTaskSetChainDependantOmitted checks that taskSetChainWf's dependant was
// omitted, as its driver failed, rather than started.
func assertTaskSetChainDependantOmitted(t *testing.T, woc *wfOperationCtx) {
	t.Helper()
	component := woc.wf.Status.Nodes.FindByDisplayName("component")
	require.NotNil(t, component)
	assert.Equal(t, wfv1.NodeOmitted, component.Phase, "the dependant does not start")
}

// A result that arrives once the workflow is being shut down does not
// complete the node. HTTP and plugin nodes have no shutdown guard of their
// own, so shutdown fails them before results are merged, and a dependant
// never starts.
func TestTaskSetResultNotMergedOnShutdown(t *testing.T) {
	for _, strategy := range []wfv1.ShutdownStrategy{wfv1.ShutdownStrategyStop, wfv1.ShutdownStrategyTerminate} {
		t.Run(string(strategy), func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			woc, driverID := dispatchTaskSetChain(ctx, t, func(wf *wfv1.Workflow) {
				wf.Spec.Shutdown = strategy
				for i := range wf.Spec.Templates {
					if wf.Spec.Templates[i].Name == "wait" {
						wf.Spec.Templates[i].Suspend = nil
						wf.Spec.Templates[i].HTTP = &wfv1.HTTP{URL: "http://localhost"}
					}
				}
			})
			woc.operate(ctx)
			driver := woc.wf.Status.Nodes[driverID]
			assert.Equal(t, wfv1.NodeFailed, driver.Phase)
			assert.Equal(t, "Stopped with strategy '"+string(strategy)+"'", driver.Message)
			assertTaskSetChainDependantOmitted(t, woc)
			assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
		})
	}
}

// When pod reconciliation fails, the shutdown handling does not run, so a
// result is not merged either: it could complete a node shutdown should fail.
func TestTaskSetResultNotMergedWhenPodReconciliationFails(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	woc, driverID := dispatchTaskSetChain(ctx, t, func(wf *wfv1.Workflow) {
		wf.Spec.Shutdown = wfv1.ShutdownStrategyStop
	})
	// An object that is not a pod in the pod informer makes listing the
	// workflow's pods fail.
	require.NoError(t, woc.controller.PodController.TestingPodInformer().GetIndexer().Add(&apiv1.ConfigMap{
		ObjectMeta: v1.ObjectMeta{Name: "not-a-pod", Namespace: woc.wf.Namespace, Labels: map[string]string{common.LabelKeyWorkflow: woc.wf.Name}},
	}))
	woc.operate(ctx)
	assert.False(t, woc.wf.Status.Nodes[driverID].Fulfilled(), "the result is not merged")
	assert.Nil(t, woc.wf.Status.Nodes.FindByDisplayName("component"), "the dependant does not start")
}

// A result that arrives once the workflow has passed its deadline does not
// complete the node: the deadline fails it before results are merged, and a
// dependant never starts.
func TestTaskSetResultNotMergedAfterDeadline(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	woc, driverID := dispatchTaskSetChain(ctx, t, func(wf *wfv1.Workflow) {
		wf.Spec.ActiveDeadlineSeconds = new(int64(1))
		wf.Status.StartedAt = v1.NewTime(time.Now().Add(-time.Hour))
	})
	woc.operate(ctx)
	driver := woc.wf.Status.Nodes[driverID]
	assert.Equal(t, wfv1.NodeFailed, driver.Phase)
	assert.Equal(t, common.DeadlineExceededMessage, driver.Message)
	assertTaskSetChainDependantOmitted(t, woc)
	assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
}

// A task set result for a node the workflow does not have is skipped, and the
// other results are still merged.
func TestTaskSetResultForUnknownNodeSkipped(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	woc := startTaskSetWorkflow(ctx, t, taskSetChainWf)
	driver := woc.wf.Status.Nodes.FindByDisplayName("driver")
	require.NotNil(t, driver)
	woc = reportTaskSetResults(ctx, t, woc, map[string]wfv1.NodeResult{
		"no-such-node": {Phase: wfv1.NodeSucceeded},
		driver.ID:      {Phase: wfv1.NodeSucceeded},
	}, nil)
	require.NoError(t, woc.mergeTaskSetResults(ctx))
	assert.Equal(t, wfv1.NodeSucceeded, woc.wf.Status.Nodes[driver.ID].Phase)
	assert.NotContains(t, woc.wf.Status.Nodes, "no-such-node")
}

// When the operation that completes a pod node and dispatches its HTTP
// dependant fails to save the workflow, the agent may report the dependant's
// result before the workflow has the node. The next operation completes the
// pod node again and creates the dependant again, with the same ID, and its
// result is then merged, so the workflow completes.
func TestTaskSetResultRecoversFromFailedWorkflowUpdate(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	woc := startTaskSetWorkflow(ctx, t, `
metadata:
  name: taskset-update-fails
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: driver
        template: pod
      - name: component
        template: http
        depends: driver
  - name: pod
    container:
      image: alpine
  - name: http
    http:
      url: http://localhost
`)
	controller := woc.controller
	driver := woc.wf.Status.Nodes.FindByDisplayName("driver")
	require.NotNil(t, driver)
	r4SetPodsPhase(t, ctx, woc, apiv1.PodSucceeded, r4PodForNode(driver.Name))

	failUpdate := true
	controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failUpdate {
			return true, nil, apierr.NewInternalError(errors.New("connection reset by peer"))
		}
		return false, nil, nil
	})
	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), controller)
	woc.operate(ctx)
	require.True(t, woc.reapplyFailed, "the workflow update failed")
	component := woc.wf.Status.Nodes.FindByDisplayName("component")
	require.NotNil(t, component)
	r4SetPodsPhase(t, ctx, woc, apiv1.PodRunning, r4AgentPod(woc))
	r4ReportTaskSet(ctx, t, woc, map[string]wfv1.NodeResult{component.ID: {Phase: wfv1.NodeSucceeded}})
	failUpdate = false

	workflows := controller.wfclientset.ArgoprojV1alpha1().Workflows(woc.wf.Namespace)
	stored, err := workflows.Get(ctx, woc.wf.Name, v1.GetOptions{})
	require.NoError(t, err)
	require.NotContains(t, stored.Status.Nodes, component.ID, "the stored workflow does not have the dependant")
	for i := 0; i < 3 && !stored.Status.Phase.Completed(); i++ {
		newWorkflowOperationCtx(ctx, stored, controller).operate(ctx)
		stored, err = workflows.Get(ctx, woc.wf.Name, v1.GetOptions{})
		require.NoError(t, err)
	}
	assert.Equal(t, wfv1.NodeSucceeded, stored.Status.Nodes[component.ID].Phase)
	assert.Equal(t, wfv1.WorkflowSucceeded, stored.Status.Phase)
}

// A workflow labelled completed is not processed further, so a stale task set
// result does not change its nodes.
func TestTaskSetResultNotMergedIntoCompletedWorkflow(t *testing.T) {
	woc, _ := newReconcileTaskSetWoc(t, func(wf *wfv1.Workflow, _ *wfv1.WorkflowTaskSet) {
		if wf.Labels == nil {
			wf.Labels = map[string]string{}
		}
		wf.Labels[common.LabelKeyCompleted] = "true"
	})
	woc.operate(logging.TestContext(t.Context()))
	assert.Equal(t, wfv1.NodePending, woc.wf.Status.Nodes[reconcileTaskSetNodeID].Phase)
}

// When an HTTP result and a pod both complete nodes before the same operation,
// their globalName outputs are exported together in FinishedAt order, and the
// merge sets an HTTP or plugin node's FinishedAt to the time of the merge. So
// the HTTP task a, merged after the pod task z finished, wins, although its
// name sorts first.
func TestTaskSetResultGlobalsExportedInFinishedAtOrder(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	woc := startTaskSetWorkflow(ctx, t, `
metadata:
  name: taskset-globals
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: z
        template: produce
      - name: a
        template: http`+r4GlobalHTTPTemplate+r4GlobalTemplates)
	a := woc.wf.Status.Nodes.FindByDisplayName("a")
	require.NotNil(t, a)
	r4SetPodsPhase(t, ctx, woc, apiv1.PodSucceeded, r4PodForNode(woc.wf.Status.Nodes.FindByDisplayName("z").Name), withOutputs(ctx, *r4GlobalOut("Z")))
	woc = reportTaskSetResults(ctx, t, woc, map[string]wfv1.NodeResult{a.ID: {Phase: wfv1.NodeSucceeded, Outputs: r4GlobalOut("A")}}, nil)
	woc.operate(ctx)
	require.Equal(t, wfv1.NodeSucceeded, woc.wf.Status.Nodes.FindByDisplayName("z").Phase)
	require.Equal(t, wfv1.NodeSucceeded, woc.wf.Status.Nodes[a.ID].Phase)
	assert.Equal(t, "A", r4GlobalParam(woc.wf))
}

// An HTTP node whose result is merged is finished in that operation: its mutex
// is released and its completion metric emitted once, also when the operation
// returns before reconcileTemplate, as for a suspended workflow, and for a
// retried template.
func TestTaskSetResultFinishesMergedNode(t *testing.T) {
	for _, tc := range []struct {
		name           string
		retry, suspend bool
	}{{name: "running"}, {name: "suspended", suspend: true}, {name: "retried", retry: true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			metric := "taskset_merged_" + tc.name
			mutex := "taskset-merged-" + tc.name
			retry := ""
			if tc.retry {
				retry = "    retryStrategy:\n      limit: 1\n"
			}
			manifest := `
metadata:
  name: taskset-merged
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: call
        template: http
  - name: http
` + retry + `    synchronization:
      mutexes:
      - name: ` + mutex + `
    metrics:
      prometheus:
      - name: ` + metric + `
        help: "completions"
        labels:
        - key: status
          value: "{{status}}"
        counter:
          value: "1"
    http:
      url: http://localhost
`
			woc := startTaskSetWorkflow(ctx, t, manifest)
			controller := woc.controller
			var callID string
			for _, node := range woc.wf.Status.Nodes {
				if node.Type == wfv1.NodeTypeHTTP {
					callID = node.ID
				}
			}
			require.NotEmpty(t, callID)
			woc = reportTaskSetResults(ctx, t, woc, map[string]wfv1.NodeResult{callID: {Phase: wfv1.NodeSucceeded}}, func(wf *wfv1.Workflow) {
				if tc.suspend {
					wf.Spec.Suspend = new(true)
				}
			})
			woc.operate(ctx)
			require.Equal(t, wfv1.NodeSucceeded, woc.wf.Status.Nodes[callID].Phase)

			other := woc.wf.DeepCopy()
			other.Name, other.UID = "other", "other"
			acquired, _, msg, _, err := controller.syncManager.TryAcquire(ctx, other, "other", r4NamespacedMutex(mutex))
			require.NoError(t, err)
			assert.True(t, acquired, "the merged node releases its mutex: %s", msg)
			assert.InDelta(t, 1, r4C65Counter(t, metric, "status", "Succeeded"), 0.001, "one completion metric")
		})
	}
}

// A workflow-level onExit HTTP node is handed to the agent and its result is
// merged, so the workflow completes, also when the workflow is stopped.
func TestTaskSetWorkflowOnExitResultMerged(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stop  bool
		phase wfv1.WorkflowPhase
	}{{name: "succeeded", phase: wfv1.WorkflowSucceeded}, {name: "stopped", stop: true, phase: wfv1.WorkflowFailed}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			woc := startTaskSetWorkflow(ctx, t, `
metadata:
  name: taskset-onexit
  namespace: default
spec:
  entrypoint: main
  onExit: http
  templates:
  - name: main
    dag:
      tasks:
      - name: call
        template: http
  - name: http
    http:
      url: http://localhost
`)
			call := woc.wf.Status.Nodes.FindByDisplayName("call")
			require.NotNil(t, call)
			results := map[string]wfv1.NodeResult{call.ID: {Phase: wfv1.NodeSucceeded}}
			if tc.stop {
				results = nil
			}
			woc = reportTaskSetResults(ctx, t, woc, results, func(wf *wfv1.Workflow) {
				if tc.stop {
					wf.Spec.Shutdown = wfv1.ShutdownStrategyStop
				}
			})
			woc.operate(ctx)
			exit, err := woc.wf.GetNodeByName(woc.wf.Name + ".onExit")
			require.NoError(t, err)
			ts, err := woc.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(woc.wf.Namespace).Get(ctx, woc.wf.Name, v1.GetOptions{})
			require.NoError(t, err)
			require.Contains(t, ts.Spec.Tasks, exit.ID, "the onExit node is handed to the agent")

			woc = reportTaskSetResults(ctx, t, woc, map[string]wfv1.NodeResult{exit.ID: {Phase: wfv1.NodeSucceeded}}, nil)
			woc.operate(ctx)
			assert.Equal(t, wfv1.NodeSucceeded, woc.wf.Status.Nodes[exit.ID].Phase)
			assert.Equal(t, tc.phase, woc.wf.Status.Phase)
		})
	}
}
