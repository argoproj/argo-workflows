package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	"github.com/upper/db/v4"

	"github.com/argoproj/argo-workflows/v4/persist/sqldb"
	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/hydrator"
	"github.com/argoproj/argo-workflows/v4/workflow/packer"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
)

const retryTargetKey = "argo/retry-target"

// failedWorkflow runs a two-step workflow whose first step succeeds and second fails, and returns
// it as the controller left it, completed.
func failedWorkflow(ctx context.Context, t *testing.T) *wfv1.Workflow {
	t.Helper()
	wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: retry-target
  namespace: argo
  uid: target-uid
spec:
  entrypoint: main
  arguments:
    parameters: [{name: pass, value: "false"}]
  templates:
    - name: main
      steps:
        - - {name: ok, template: run}
        - - {name: bad, template: run}
    - name: run
      container:
        image: argoproj/argosay:v2
        args: ["{{workflow.parameters.pass}}"]
`)
	cancel, controller := newController(ctx, wf)
	defer cancel()
	woc := runToCompletion(ctx, t, controller, wf, func(node *wfv1.NodeStatus) apiv1.PodPhase {
		if node.DisplayName == "bad" {
			return apiv1.PodFailed
		}
		return apiv1.PodSucceeded
	})
	require.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
	require.Equal(t, "true", woc.wf.Labels[common.LabelKeyCompleted])
	failed := woc.wf.DeepCopy()
	failed.ResourceVersion = ""
	return failed
}

func newRetryAction(retry *wfv1.RetryAction) *wfv1.WorkflowAction {
	return newTestAction("r1", "retry-target", wfv1.ActionTypeRetry, func(a *wfv1.WorkflowAction) {
		a.Labels = map[string]string{common.LabelKeyAction: "Retry"}
		a.Spec.Retry = retry
	})
}

func retryTargetPodName(wf *wfv1.Workflow, displayName string) string {
	node := wf.Status.Nodes.FindByDisplayName(displayName)
	return util.GeneratePodName(wf.Name, node.Name, util.GetTemplateFromNode(*node), node.ID, util.GetWorkflowPodNameVersion(wf))
}

// createStepPod stores the pod a step of wf ran in, as it is after the step finished.
func createStepPod(ctx context.Context, t *testing.T, controller *WorkflowController, wf *wfv1.Workflow, displayName string, opts ...func(*apiv1.Pod)) *apiv1.Pod {
	t.Helper()
	name := retryTargetPodName(wf, displayName)
	pod := &apiv1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: wf.Namespace, UID: types.UID(displayName + "-pod-uid"),
			Labels:      map[string]string{common.LabelKeyWorkflow: wf.Name, common.LabelKeyCompleted: "false"},
			Annotations: map[string]string{common.AnnotationKeyNodeID: wf.Status.Nodes.FindByDisplayName(displayName).ID},
		},
		Status: apiv1.PodStatus{Phase: apiv1.PodFailed},
	}
	for _, opt := range opts {
		opt(pod)
	}
	pod, err := controller.kubeclientset.CoreV1().Pods(wf.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	require.NoError(t, err)
	waitForPodInInformer(t, controller, pod.Namespace, name, true)
	return pod
}

func waitForPodInInformer(t *testing.T, controller *WorkflowController, namespace, name string, want bool) {
	t.Helper()
	require.Eventually(t, func() bool {
		pod, err := controller.PodController.GetPod(namespace, name)
		return err == nil && (pod != nil) == want
	}, 10*time.Second, 5*time.Millisecond)
}

// observeStored has the workflow informer see what the controller wrote, its handlers included: the
// fake clientset the controller writes to and the dynamic client the informer watches don't share
// their objects.
func observeStored(ctx context.Context, t *testing.T, controller *WorkflowController, name string) *wfv1.Workflow {
	t.Helper()
	wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows("argo").Get(ctx, name, metav1.GetOptions{})
	require.NoError(t, err)
	un, err := util.ToUnstructured(wf)
	require.NoError(t, err)
	drainQueue(controller)
	workflows := controller.dynamicInterface.Resource(wfv1.SchemeGroupVersion.WithResource(workflow.WorkflowPlural)).Namespace("argo")
	_, err = workflows.Update(ctx, un, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return controller.wfQueue.Len() == 1 }, 5*time.Second, 5*time.Millisecond,
		"the informer admits the workflow again once it is incomplete")
	return wf
}

// reconcileTarget processes the target's key, and nothing else that may be queued.
func reconcileTarget(ctx context.Context, t *testing.T, controller *WorkflowController) {
	t.Helper()
	drainQueue(controller)
	controller.wfQueue.Add(retryTargetKey)
	require.True(t, controller.processNextItem(ctx))
}

func drainQueue(controller *WorkflowController) {
	for controller.wfQueue.Len() > 0 {
		key, _ := controller.wfQueue.Get()
		controller.wfQueue.Done(key)
	}
}

func storedTarget(ctx context.Context, t *testing.T, controller *WorkflowController) *wfv1.Workflow {
	t.Helper()
	wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows("argo").Get(ctx, "retry-target", metav1.GetOptions{})
	require.NoError(t, err)
	return wf
}

func workflowUpdates(controller *WorkflowController) int {
	n := 0
	for _, action := range controller.wfclientset.(*fakewfclientset.Clientset).Actions() {
		if action.Matches("update", "workflows") {
			n++
		}
	}
	return n
}

func TestRetryAction(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	failed := failedWorkflow(ctx, t)
	cancel, controller := newController(ctx, failed, newRetryAction(&wfv1.RetryAction{Parameters: map[string]string{"pass": "true"}}))
	defer cancel()

	// the binder hands the action to the workflow's own key, completed or not
	drainQueue(controller)
	require.True(t, controller.processNextActionItem(ctx))
	require.Equal(t, 1, controller.wfQueue.Len())
	require.True(t, controller.processNextItem(ctx))

	wf := storedTarget(ctx, t, controller)
	assert.NotContains(t, wf.Labels, common.LabelKeyCompleted)
	assert.Equal(t, wfv1.WorkflowUnknown, wf.Status.Phase)
	require.NotNil(t, wf.Status.Nodes.FindByDisplayName("ok"), "a succeeded step is kept")
	assert.Nil(t, wf.Status.Nodes.FindByDisplayName("bad"), "a failed step is dropped, to run again")
	assert.Contains(t, wf.Status.AppliedActions, "uid-r1")
	assert.Equal(t, "Retry", wf.Labels[common.LabelKeyAction])
	assert.Equal(t, "true", wf.Spec.Arguments.Parameters[0].Value.String())
	a := storedAction(ctx, t, controller, "r1")
	assert.Equal(t, wfv1.WorkflowActionSucceeded, a.Status.Phase, a.Status.Message)
	assert.Nil(t, a.Status.ResultingWorkflow, "the same workflow was retried")

	observeStored(ctx, t, controller, "retry-target")
	reconcileTarget(ctx, t, controller)
	bad := storedTarget(ctx, t, controller).Status.Nodes.FindByDisplayName("bad")
	require.NotNil(t, bad)
	_, err := controller.kubeclientset.CoreV1().Pods("argo").Get(ctx, retryTargetPodName(failed, "bad"), metav1.GetOptions{})
	require.NoError(t, err, "the failed step runs again")
}

func TestRetryActionWaitsForPods(t *testing.T) {
	setup := func(t *testing.T) (context.Context, *WorkflowController, *wfv1.Workflow) {
		t.Helper()
		ctx := logging.TestContext(t.Context())
		failed := failedWorkflow(ctx, t)
		retry := newRetryAction(nil)
		retry.CreationTimestamp = metav1.Now() // the pods are looked at again soonest when it is new
		cancel, controller := newController(ctx, failed, retry)
		t.Cleanup(cancel)
		return ctx, controller, failed
	}
	assertWaiting := func(ctx context.Context, t *testing.T, controller *WorkflowController) {
		t.Helper()
		assert.Equal(t, "true", storedTarget(ctx, t, controller).Labels[common.LabelKeyCompleted], "not reset while the old pod exists")
		assert.False(t, storedAction(ctx, t, controller, "r1").Status.Fulfilled())
	}
	assertApplied := func(ctx context.Context, t *testing.T, controller *WorkflowController) {
		t.Helper()
		reconcileTarget(ctx, t, controller)
		assert.NotContains(t, storedTarget(ctx, t, controller).Labels, common.LabelKeyCompleted)
		assert.Equal(t, wfv1.WorkflowActionSucceeded, storedAction(ctx, t, controller, "r1").Status.Phase)
	}
	cleanupKey := func(pod *apiv1.Pod) string {
		return pod.Namespace + "/" + pod.Name + "/deletePodByUID/" + string(pod.UID)
	}

	t.Run("DeletesThem", func(t *testing.T) {
		ctx, controller, failed := setup(t)
		ok := createStepPod(ctx, t, controller, failed, "ok")
		bad := createStepPod(ctx, t, controller, failed, "bad")

		reconcileTarget(ctx, t, controller)
		assertWaiting(ctx, t, controller)
		assert.True(t, controller.PodController.TestingCleanupQueued(cleanupKey(bad)))
		assert.False(t, controller.PodController.TestingCleanupQueued(cleanupKey(ok)), "the succeeded step keeps its pod")

		require.NoError(t, controller.kubeclientset.CoreV1().Pods("argo").Delete(ctx, bad.Name, metav1.DeleteOptions{}))
		waitForPodInInformer(t, controller, "argo", bad.Name, false)
		assertApplied(ctx, t, controller)
	})
	t.Run("LooksAgainAndSaysWhy", func(t *testing.T) {
		ctx, controller, failed := setup(t)
		bad := createStepPod(ctx, t, controller, failed, "bad")

		reconcileTarget(ctx, t, controller)

		assertWaiting(ctx, t, controller)
		assert.Eventually(t, func() bool { return controller.wfQueue.Len() == 1 }, 5*time.Second, 50*time.Millisecond)
		select {
		case event := <-controller.eventRecorderManager.(*testEventRecorderManager).eventRecorder.Events:
			assert.Contains(t, event, "WorkflowActionWaiting")
			assert.Contains(t, event, bad.Name)
		default:
			assert.Fail(t, "no event")
		}
		// actions of the same second are ordered by resource version, so writing to this one would
		// move it after a Suspend meant for the retried run
		for _, action := range controller.wfclientset.(*fakewfclientset.Clientset).Actions() {
			assert.False(t, action.Matches("update", "workflowactions"))
		}
	})
	t.Run("ActionDeletedMeanwhile", func(t *testing.T) {
		ctx, controller, failed := setup(t)
		bad := createStepPod(ctx, t, controller, failed, "bad")
		reconcileTarget(ctx, t, controller)
		// the informer is yet to see it go
		require.NoError(t, controller.wfclientset.ArgoprojV1alpha1().WorkflowActions("argo").Delete(ctx, "r1", metav1.DeleteOptions{}))
		require.NoError(t, controller.kubeclientset.CoreV1().Pods("argo").Delete(ctx, bad.Name, metav1.DeleteOptions{}))
		waitForPodInInformer(t, controller, "argo", bad.Name, false)

		reconcileTarget(ctx, t, controller)

		assert.Zero(t, workflowUpdates(controller))
	})
	t.Run("PageTokenExpires", func(t *testing.T) {
		ctx, controller, failed := setup(t)
		bad := createStepPod(ctx, t, controller, failed, "bad")
		requests := 0
		controller.kubeclientset.(interface {
			PrependReactor(verb, resource string, reaction k8stesting.ReactionFunc)
		}).PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			requests++
			switch requests {
			case 1:
				return true, &apiv1.PodList{ListMeta: metav1.ListMeta{Continue: "next"}}, nil
			case 2:
				return true, nil, apierr.NewResourceExpired("the continue token is too old")
			default:
				return false, nil, nil
			}
		})

		reconcileTarget(ctx, t, controller)

		assertWaiting(ctx, t, controller)
		assert.True(t, controller.PodController.TestingCleanupQueued(cleanupKey(bad)))
	})
	t.Run("AlreadyTerminating", func(t *testing.T) {
		ctx, controller, failed := setup(t)
		bad := createStepPod(ctx, t, controller, failed, "bad", func(p *apiv1.Pod) { p.DeletionTimestamp = new(metav1.Now()) })

		reconcileTarget(ctx, t, controller)
		assertWaiting(ctx, t, controller)
		assert.False(t, controller.PodController.TestingCleanupQueued(cleanupKey(bad)))
	})
	t.Run("TerminatingWithOurFinalizer", func(t *testing.T) {
		ctx, controller, failed := setup(t)
		bad := createStepPod(ctx, t, controller, failed, "bad", func(p *apiv1.Pod) {
			p.DeletionTimestamp = new(metav1.Now())
			p.Finalizers = []string{common.FinalizerPodStatus}
		})

		reconcileTarget(ctx, t, controller)
		assertWaiting(ctx, t, controller)
		assert.True(t, controller.PodController.TestingCleanupQueued(cleanupKey(bad)), "the cleanup removes the finalizer the pod waits on")
	})
	t.Run("GoneButStillInTheInformer", func(t *testing.T) {
		ctx, controller, failed := setup(t)
		bad := createStepPod(ctx, t, controller, failed, "bad")
		// hide it from the API only: until the informer drops it, the retried step would adopt it
		controller.kubeclientset.(interface {
			PrependReactor(verb, resource string, reaction k8stesting.ReactionFunc)
		}).PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, &apiv1.PodList{}, nil
		})

		reconcileTarget(ctx, t, controller)
		assertWaiting(ctx, t, controller)

		require.NoError(t, controller.PodController.TestingPodInformer().GetStore().Delete(bad))
		assertApplied(ctx, t, controller)
	})
}

func TestRetryActionInvalid(t *testing.T) {
	for name, tt := range map[string]struct {
		mutate  func(*wfv1.Workflow)
		retry   *wfv1.RetryAction
		wantMsg string
	}{
		"MalformedSelector": {
			retry:   &wfv1.RetryAction{RestartSuccessful: true, NodeFieldSelector: "displayName"},
			wantMsg: "invalid selector",
		},
		"ParameterNameWithEquals": {
			retry:   &wfv1.RetryAction{Parameters: map[string]string{"pass=true": "x"}},
			wantMsg: `"pass=true" is not a parameter name`,
		},
		"SucceededWithoutRestartSuccessful": {
			mutate:  func(wf *wfv1.Workflow) { wf.Status.Phase = wfv1.WorkflowSucceeded },
			wantMsg: "To retry a succeeded workflow",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			failed := failedWorkflow(ctx, t)
			if tt.mutate != nil {
				tt.mutate(failed)
			}
			cancel, controller := newController(ctx, failed, newRetryAction(tt.retry))
			defer cancel()
			bad := createStepPod(ctx, t, controller, failed, "bad")

			reconcileTarget(ctx, t, controller)

			a := storedAction(ctx, t, controller, "r1")
			assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
			assert.Equal(t, wfv1.WorkflowActionReasonInvalidAction, a.Status.Reason)
			assert.Contains(t, a.Status.Message, tt.wantMsg)
			assert.Zero(t, workflowUpdates(controller))
			assert.False(t, controller.PodController.TestingCleanupQueued("argo/"+bad.Name+"/deletePodByUID/"+string(bad.UID)))
		})
	}
}

func TestRetryActionTooLarge(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	failed := failedWorkflow(ctx, t)
	cancel, controller := newController(ctx, failed, newRetryAction(nil), func(controller *WorkflowController) {
		controller.offloadNodeStatusRepo = sqldb.ExplosiveOffloadNodeStatusRepo
		controller.hydrator = hydrator.New(sqldb.ExplosiveOffloadNodeStatusRepo)
	})
	defer cancel()
	bad := createStepPod(ctx, t, controller, failed, "bad")
	t.Cleanup(packer.SetMaxWorkflowSize(10)) // and there is nowhere to offload to

	reconcileTarget(ctx, t, controller)

	a := storedAction(ctx, t, controller, "r1")
	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonInternalError, a.Status.Reason)
	assert.False(t, controller.PodController.TestingCleanupQueued("argo/"+bad.Name+"/deletePodByUID/"+string(bad.UID)), "the failed run keeps its pods")
}

func TestRetryActionForReplacedWorkflow(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	action := newRetryAction(nil)
	action.Spec.WorkflowRef.UID = "another-uid"
	cancel, controller := newController(ctx, failedWorkflow(ctx, t), action)
	defer cancel()

	reconcileTarget(ctx, t, controller)

	a := storedAction(ctx, t, controller, "r1")
	assert.Equal(t, wfv1.WorkflowActionReasonWorkflowNotFound, a.Status.Reason)
	assert.Contains(t, a.Status.Message, "target-uid")
	assert.Zero(t, workflowUpdates(controller))
}

// What can't be read however often it is tried fails the Retry.
func TestRetryActionUnreadableNodes(t *testing.T) {
	for name, tt := range map[string]struct {
		err     error
		waiting bool
	}{
		"Unavailable":    {err: errors.New("connection refused"), waiting: true},
		"OffloadingOff":  {err: sqldb.ErrOffloadNotSupported},
		"NotThere":       {err: db.ErrNoMoreRows},
		"CorruptedNodes": {err: json.Unmarshal([]byte("{"), &struct{}{})},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			failed := failedWorkflow(ctx, t)
			failed.Status.Nodes, failed.Status.OffloadNodeStatusVersion = nil, "v1"
			repo := newMemoryOffloadRepo()
			repo.getErr = tt.err
			cancel, controller := newController(ctx, failed, newRetryAction(nil), offloadTo(t, repo))
			defer cancel()

			reconcileTarget(ctx, t, controller)

			a := storedAction(ctx, t, controller, "r1")
			assert.Equal(t, !tt.waiting, a.Status.Fulfilled(), a.Status.Message)
			if !tt.waiting {
				assert.Equal(t, wfv1.WorkflowActionReasonInternalError, a.Status.Reason)
			}
		})
	}
}

func TestRetryActionOnRunningWorkflow(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	cancel, controller := newController(ctx, wf, newTestAction("r1", "suspend", wfv1.ActionTypeRetry))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	a := storedAction(ctx, t, controller, "r1")
	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonInvalidAction, a.Status.Reason)
	assert.Contains(t, a.Status.Message, "cannot retry a workflow that has not completed")
}

func TestRetryActionOrdering(t *testing.T) {
	stopAt := func(name string, age time.Duration) *wfv1.WorkflowAction {
		return newTestAction(name, "retry-target", wfv1.ActionTypeStop, func(a *wfv1.WorkflowAction) {
			a.CreationTimestamp = metav1.NewTime(time.Now().Add(-age))
		})
	}
	ctx := logging.TestContext(t.Context())
	failed := failedWorkflow(ctx, t)
	retry := newRetryAction(nil)
	retry.CreationTimestamp = metav1.NewTime(time.Now().Add(-2 * time.Minute))
	cancel, controller := newController(ctx, failed, stopAt("before", 3*time.Minute), retry, stopAt("after", time.Minute))
	defer cancel()
	bad := createStepPod(ctx, t, controller, failed, "bad")

	// while the Retry waits for the old pod, the later Stop is not failed, by the binder either
	for range 3 {
		require.True(t, controller.processNextActionItem(ctx))
	}
	reconcileTarget(ctx, t, controller)
	before := storedAction(ctx, t, controller, "before")
	assert.Equal(t, wfv1.WorkflowActionReasonWorkflowCompleted, before.Status.Reason)
	assert.False(t, storedAction(ctx, t, controller, "r1").Status.Fulfilled())
	assert.False(t, storedAction(ctx, t, controller, "after").Status.Fulfilled())

	require.NoError(t, controller.kubeclientset.CoreV1().Pods("argo").Delete(ctx, bad.Name, metav1.DeleteOptions{}))
	waitForPodInInformer(t, controller, "argo", bad.Name, false)
	reconcileTarget(ctx, t, controller)
	assert.Equal(t, wfv1.WorkflowActionSucceeded, storedAction(ctx, t, controller, "r1").Status.Phase)
	assert.False(t, storedAction(ctx, t, controller, "after").Status.Fulfilled(), "left for the retried run")

	observeStored(ctx, t, controller, "retry-target")
	reconcileTarget(ctx, t, controller)
	assert.Equal(t, wfv1.WorkflowActionSucceeded, storedAction(ctx, t, controller, "after").Status.Phase)
	assert.Equal(t, wfv1.ShutdownStrategyStop, storedTarget(ctx, t, controller).Status.Shutdown)
}

func TestRetryActionReplay(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// the retry was written, and the retried run has since completed, before its outcome was recorded
	failed := failedWorkflow(ctx, t)
	failed.Status.AppliedActions = []string{"uid-r1"}
	cancel, controller := newController(ctx, failed, newRetryAction(nil))
	defer cancel()

	reconcileTarget(ctx, t, controller)

	assert.Equal(t, wfv1.WorkflowActionSucceeded, storedAction(ctx, t, controller, "r1").Status.Phase)
	assert.Zero(t, workflowUpdates(controller), "a replayed retry does not retry again")
}

func TestRetryActionWriteErrors(t *testing.T) {
	gr := schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}
	for name, tt := range map[string]struct {
		err        error
		wantReason string // empty: stays pending, and applies on the next pass
	}{
		"Conflict":  {err: apierr.NewConflict(gr, "retry-target", errors.New("changed"))},
		"Transient": {err: apierr.NewTooManyRequests("slow down", 1)},
		"Forbidden": {err: apierr.NewForbidden(gr, "retry-target", errors.New("no")), wantReason: wfv1.WorkflowActionReasonInternalError},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			cancel, controller := newController(ctx, failedWorkflow(ctx, t), newRetryAction(nil))
			defer cancel()
			fail := true
			controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
				return fail, nil, tt.err
			})

			reconcileTarget(ctx, t, controller)

			a := storedAction(ctx, t, controller, "r1")
			if tt.wantReason != "" {
				assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
				assert.Equal(t, tt.wantReason, a.Status.Reason)
				return
			}
			assert.False(t, a.Status.Fulfilled())
			assert.Positive(t, controller.wfQueue.NumRequeues(retryTargetKey))
			fail = false
			reconcileTarget(ctx, t, controller)
			assert.Equal(t, wfv1.WorkflowActionSucceeded, storedAction(ctx, t, controller, "r1").Status.Phase)
		})
	}
}

func TestRetryActionPendingAcrossCompletion(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// requested after the completing operation drained its actions, and before the informer's
	// handler dropped the workflow
	failed := failedWorkflow(ctx, t)
	cancel, controller := newController(ctx, failed, newRetryAction(nil))
	defer cancel()
	drainQueue(controller)
	old := failed.DeepCopy()
	old.Labels = nil
	old.Status = wfv1.WorkflowStatus{Phase: wfv1.WorkflowRunning}
	un, err := util.ToUnstructured(old)
	require.NoError(t, err)

	controller.settleDroppedWorkflowActions(ctx, un)

	assert.False(t, storedAction(ctx, t, controller, "r1").Status.Fulfilled())
	require.Equal(t, 1, controller.wfQueue.Len())
	require.True(t, controller.processNextItem(ctx))
	assert.Equal(t, wfv1.WorkflowActionSucceeded, storedAction(ctx, t, controller, "r1").Status.Phase)
}

// Deleting a workflow gives up on its Retry: it must not come back, from the archive, and run.
func TestRetryActionWorkflowDeletedWhileWaiting(t *testing.T) {
	for _, pinned := range []bool{true, false} {
		t.Run(fmt.Sprintf("Pinned=%t", pinned), func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			failed := failedWorkflow(ctx, t)
			action := newRetryAction(nil)
			if pinned {
				action.Spec.WorkflowRef.UID = failed.UID // as the server does
			}
			cancel, controller := newController(ctx, failed, action, useArchive(&archiveOf{workflows: []*wfv1.Workflow{archivedWorkflow(ctx, t)}}))
			defer cancel()
			createStepPod(ctx, t, controller, failed, "bad")
			reconcileTarget(ctx, t, controller)
			a := storedAction(ctx, t, controller, "r1")
			require.False(t, a.Status.Fulfilled())

			require.NoError(t, controller.wfclientset.ArgoprojV1alpha1().Workflows("argo").Delete(ctx, failed.Name, metav1.DeleteOptions{}))
			// the informer's handlers never hear of it, as their filter rejects a completed workflow
			un, err := util.ToUnstructured(failed)
			require.NoError(t, err)
			require.NoError(t, controller.wfInformer.GetStore().Delete(un))
			drainActionQueue(controller)
			reconcileTarget(ctx, t, controller)
			require.Equal(t, 1, controller.wfActionQueue.Len(), "handed back to the binder")
			require.True(t, controller.processNextActionItem(ctx))

			a = storedAction(ctx, t, controller, "r1")
			assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
			assert.Equal(t, wfv1.WorkflowActionReasonWorkflowNotFound, a.Status.Reason)
			assert.Empty(t, storedWorkflows(ctx, t, controller))
		})
	}
}

// Applied in place, an archived Retry would bring the workflow back if that was deleted meanwhile.
func TestRetryArchivedWorkflowStillLive(t *testing.T) {
	setup := func(t *testing.T) (context.Context, *WorkflowController, *wfv1.Workflow) {
		t.Helper()
		ctx := logging.TestContext(t.Context())
		failed := failedWorkflow(ctx, t)
		cancel, controller := newController(ctx, failed, newArchivedRetryAction(), useArchive(&archiveOf{workflows: []*wfv1.Workflow{archivedWorkflow(ctx, t)}}))
		t.Cleanup(cancel)
		assignNewUID(controller)
		return ctx, controller, failed
	}
	t.Run("Live", func(t *testing.T) {
		ctx, controller, failed := setup(t)
		bad := createStepPod(ctx, t, controller, failed, "bad")

		reconcileTarget(ctx, t, controller)

		a := storedAction(ctx, t, controller, "r1")
		assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
		assert.Equal(t, wfv1.WorkflowActionReasonInvalidAction, a.Status.Reason)
		assert.Contains(t, a.Status.Message, "is still in the cluster")
		assert.Zero(t, workflowUpdates(controller))
		assert.False(t, controller.PodController.TestingCleanupQueued("argo/"+bad.Name+"/deletePodByUID/"+string(bad.UID)))
	})
	t.Run("DeletedButStillInTheInformer", func(t *testing.T) {
		ctx, controller, failed := setup(t)
		require.NoError(t, controller.wfclientset.ArgoprojV1alpha1().Workflows("argo").Delete(ctx, failed.Name, metav1.DeleteOptions{}))

		reconcileTarget(ctx, t, controller)
		assert.False(t, storedAction(ctx, t, controller, "r1").Status.Fulfilled(), "waits for the informer")
		assert.Positive(t, controller.wfQueue.NumRequeues(retryTargetKey))

		un, err := util.ToUnstructured(failed)
		require.NoError(t, err)
		require.NoError(t, controller.wfInformer.GetStore().Delete(un))
		a := processAction(ctx, t, controller, "r1")
		assert.Equal(t, wfv1.WorkflowActionSucceeded, a.Status.Phase, a.Status.Message)
		assert.Equal(t, types.UID("new-uid"), storedTarget(ctx, t, controller).UID)
	})
}

// A Retry pending on an incomplete workflow when that is deleted was for the live one too.
func TestRetryActionRunningWorkflowDeleted(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	running := failedWorkflow(ctx, t)
	running.Labels, running.Status.Phase = nil, wfv1.WorkflowRunning
	action := newRetryAction(nil)
	action.Spec.WorkflowRef.UID = running.UID
	cancel, controller := newController(ctx, action)
	defer cancel()
	un, err := util.ToUnstructured(running)
	require.NoError(t, err)

	controller.settleDroppedWorkflowActions(ctx, un)

	a := storedAction(ctx, t, controller, "r1")
	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonWorkflowNotFound, a.Status.Reason)
}

func TestReplacedPodsPollDelay(t *testing.T) {
	for age, want := range map[time.Duration]time.Duration{
		0: time.Second, 5 * time.Second: time.Second, time.Minute: 6 * time.Second, time.Hour: 30 * time.Second,
	} {
		a := newRetryAction(nil)
		a.CreationTimestamp = metav1.NewTime(time.Now().Add(-age))
		assert.InDelta(t, want.Seconds(), replacedPodsPollDelay(a).Seconds(), 0.5, age.String())
	}
}

func TestRetryActionStaleCompletedCopy(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	failed := failedWorkflow(ctx, t)
	failed.ResourceVersion = "5"
	cancel, controller := newController(ctx, failed, newRetryAction(nil))
	defer cancel()
	newer := failed.DeepCopy()
	newer.ResourceVersion = "7"
	controller.recordWorkflowCompleted(newer)

	reconcileTarget(ctx, t, controller)

	assert.Zero(t, workflowUpdates(controller))
	assert.False(t, storedAction(ctx, t, controller, "r1").Status.Fulfilled())
	assert.Positive(t, controller.wfQueue.NumRequeues(retryTargetKey), "looked at again once the informer catches up")
}

func TestRetryActionWithArtifactGCFinalizer(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// held by this finalizer, a completed workflow still goes through operate()
	failed := failedWorkflow(ctx, t)
	failed.Finalizers = []string{common.FinalizerArtifactGC}
	failed.Status.ArtifactGCStatus = nil // which artifact GC would set
	cancel, controller := newController(ctx, failed, newRetryAction(nil))
	defer cancel()

	reconcileTarget(ctx, t, controller)

	wf := storedTarget(ctx, t, controller)
	assert.NotContains(t, wf.Labels, common.LabelKeyCompleted)
	assert.Equal(t, wfv1.WorkflowActionSucceeded, storedAction(ctx, t, controller, "r1").Status.Phase)
	assert.Nil(t, wf.Status.ArtifactGCStatus, "artifact GC did not run")
	assert.Equal(t, 1, workflowUpdates(controller))
}

func TestRetryActionOffloadedNodes(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	failed := failedWorkflow(ctx, t)
	repo := newMemoryOffloadRepo()
	version, err := repo.Save(ctx, string(failed.UID), failed.Namespace, failed.Status.Nodes)
	require.NoError(t, err)
	failed.Status.Nodes = nil
	failed.Status.OffloadNodeStatusVersion = version
	cancel, controller := newController(ctx, failed, newRetryAction(nil), offloadTo(t, repo))
	defer cancel()

	reconcileTarget(ctx, t, controller)

	a := storedAction(ctx, t, controller, "r1")
	require.Equal(t, wfv1.WorkflowActionSucceeded, a.Status.Phase, a.Status.Message)
	wf := storedTarget(ctx, t, controller)
	require.NotEmpty(t, wf.Status.OffloadNodeStatusVersion, "still offloaded")
	nodes, err := repo.Get(ctx, string(wf.UID), wf.Status.OffloadNodeStatusVersion)
	require.NoError(t, err)
	assert.NotNil(t, nodes.FindByDisplayName("ok"))
	assert.Nil(t, nodes.FindByDisplayName("bad"))
}

// memoryOffloadRepo is an offload repository that keeps its records in memory.
type memoryOffloadRepo struct {
	sqldb.OffloadNodeStatusRepo
	records map[sqldb.UUIDVersion]wfv1.Nodes
	// namespaces holds the namespace of each UID
	namespaces map[string]string
	saveErr    func(uid string) error
	getErr     error
}

func newMemoryOffloadRepo() *memoryOffloadRepo {
	return &memoryOffloadRepo{records: map[sqldb.UUIDVersion]wfv1.Nodes{}, namespaces: map[string]string{}}
}

func (r *memoryOffloadRepo) IsEnabled() bool { return true }

func (r *memoryOffloadRepo) Save(_ context.Context, uid, namespace string, nodes wfv1.Nodes) (string, error) {
	if r.saveErr != nil {
		if err := r.saveErr(uid); err != nil {
			return "", err
		}
	}
	data, err := json.Marshal(nodes)
	if err != nil {
		return "", err
	}
	version := fmt.Sprintf("crc32:%x", crc32.ChecksumIEEE(data))
	r.records[sqldb.UUIDVersion{UID: uid, Version: version}] = nodes.DeepCopy()
	r.namespaces[uid] = namespace
	return version, nil
}

func (r *memoryOffloadRepo) GetInNamespace(ctx context.Context, uid, namespace, version string) (wfv1.Nodes, error) {
	if r.namespaces[uid] != namespace {
		return nil, db.ErrNoMoreRows
	}
	return r.Get(ctx, uid, version)
}

func (r *memoryOffloadRepo) Get(_ context.Context, uid, version string) (wfv1.Nodes, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	nodes, ok := r.records[sqldb.UUIDVersion{UID: uid, Version: version}]
	if !ok {
		return nil, fmt.Errorf("no offloaded nodes for uid %q version %q: %w", uid, version, db.ErrNoMoreRows)
	}
	return nodes.DeepCopy(), nil
}

// offloadTo makes the controller offload every workflow's nodes to repo.
func offloadTo(t *testing.T, repo sqldb.OffloadNodeStatusRepo) func(*WorkflowController) {
	t.Helper()
	t.Setenv("ALWAYS_OFFLOAD_NODE_STATUS", "true")
	return func(controller *WorkflowController) {
		controller.offloadNodeStatusRepo = repo
		controller.hydrator = hydrator.New(repo)
	}
}

// archiveOf is a workflow archive holding the given workflows, read by UID.
type archiveOf struct {
	sqldb.WorkflowArchive
	workflows []*wfv1.Workflow
	err       error
	reads     int
}

func (a *archiveOf) IsEnabled() bool { return true }

func (a *archiveOf) GetWorkflow(_ context.Context, uid, _, _ string) (*wfv1.Workflow, error) {
	a.reads++
	if a.err != nil {
		return nil, a.err
	}
	for _, wf := range a.workflows {
		if string(wf.UID) == uid {
			return wf.DeepCopy(), nil
		}
	}
	return nil, nil
}

func useArchive(archive sqldb.WorkflowArchive) func(*WorkflowController) {
	return func(controller *WorkflowController) { controller.wfArchive = archive }
}

// archivedWorkflow is failedWorkflow as the archive returns it.
func archivedWorkflow(ctx context.Context, t *testing.T) *wfv1.Workflow {
	t.Helper()
	wf := failedWorkflow(ctx, t)
	wf.Labels[common.LabelKeyWorkflowArchivingStatus] = "Persisted"
	wf.ResourceVersion = "42"
	return wf
}

func newArchivedRetryAction() *wfv1.WorkflowAction {
	a := newRetryAction(&wfv1.RetryAction{Archived: true})
	a.Spec.WorkflowRef.UID = "target-uid"
	// created just now: a pinned Retry is not held back by the bind grace period
	a.CreationTimestamp = metav1.Now()
	return a
}

// assignNewUID gives a workflow the controller creates the UID new-uid, as the API server would.
func assignNewUID(controller *WorkflowController) {
	controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("create", "workflows", func(action k8stesting.Action) (bool, runtime.Object, error) {
		wf := action.(k8stesting.CreateAction).GetObject().(*wfv1.Workflow)
		if wf.UID != "" || wf.ResourceVersion != "" {
			return true, nil, apierr.NewBadRequest("uid and resourceVersion must not be set on create")
		}
		wf.UID = "new-uid"
		return false, nil, nil
	})
}

func storedWorkflows(ctx context.Context, t *testing.T, controller *WorkflowController) []wfv1.Workflow {
	t.Helper()
	list, err := controller.wfclientset.ArgoprojV1alpha1().Workflows("").List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	return list.Items
}

// processAction has the binder process the named action, and nothing else that may be queued.
func processAction(ctx context.Context, t *testing.T, controller *WorkflowController, name string) *wfv1.WorkflowAction {
	t.Helper()
	drainActionQueue(controller)
	controller.wfActionQueue.Add("argo/" + name)
	require.True(t, controller.processNextActionItem(ctx))
	return storedAction(ctx, t, controller, name)
}

func drainActionQueue(controller *WorkflowController) {
	for controller.wfActionQueue.Len() > 0 {
		key, _ := controller.wfActionQueue.Get()
		controller.wfActionQueue.Done(key)
	}
}

func TestRetryArchivedWorkflow(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, newArchivedRetryAction(), useArchive(&archiveOf{workflows: []*wfv1.Workflow{archivedWorkflow(ctx, t)}}))
	defer cancel()
	assignNewUID(controller)

	a := processAction(ctx, t, controller, "r1")

	require.Equal(t, wfv1.WorkflowActionSucceeded, a.Status.Phase, a.Status.Message)
	assert.Equal(t, &wfv1.WorkflowActionRef{Name: "retry-target", UID: "new-uid"}, a.Status.ResultingWorkflow)
	wf := storedTarget(ctx, t, controller)
	assert.Equal(t, types.UID("new-uid"), wf.UID)
	assert.NotContains(t, wf.Labels, common.LabelKeyCompleted)
	assert.NotContains(t, wf.Labels, common.LabelKeyWorkflowArchivingStatus)
	assert.Equal(t, "Retry", wf.Labels[common.LabelKeyAction])
	assert.Equal(t, []string{"uid-r1"}, wf.Status.AppliedActions)
	assert.NotNil(t, wf.Status.Nodes.FindByDisplayName("ok"))
	assert.Nil(t, wf.Status.Nodes.FindByDisplayName("bad"))
}

func TestRetryArchivedWorkflowNotFound(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	archivedAs := func(mutate func(*wfv1.Workflow)) sqldb.WorkflowArchive {
		wf := archivedWorkflow(ctx, t)
		mutate(wf)
		return &archiveOf{workflows: []*wfv1.Workflow{wf}}
	}
	const unknown = `workflow "argo/retry-target" with uid "target-uid" not found`
	for name, tt := range map[string]struct {
		archive sqldb.WorkflowArchive
		mutate  func(*wfv1.WorkflowAction)
		wantMsg string
	}{
		"NoSuchUID": {archive: &archiveOf{}, wantMsg: unknown},
		// the same answer as for a UID that isn't archived: anything else would confirm it exists
		"AnotherNamespace": {archive: archivedAs(func(wf *wfv1.Workflow) { wf.Namespace = "secret" }), wantMsg: unknown},
		"AnotherName":      {archive: archivedAs(func(wf *wfv1.Workflow) { wf.Name = "other" }), wantMsg: unknown},
		"ArchiveDisabled":  {archive: sqldb.NullWorkflowArchive, wantMsg: unknown},
		// as the server creates it for a live workflow, which must not come back once deleted
		"NotAskedFor": {
			archive: archivedAs(func(*wfv1.Workflow) {}),
			mutate: func(a *wfv1.WorkflowAction) {
				a.Spec.Retry = nil
				a.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Minute))
			},
			wantMsg: `workflow "argo/retry-target" not found; to retry an archived workflow, set retry.archived`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			action := newArchivedRetryAction()
			if tt.mutate != nil {
				tt.mutate(action)
			}
			cancel, controller := newController(ctx, action, useArchive(tt.archive))
			defer cancel()

			a := processAction(ctx, t, controller, "r1")

			assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
			assert.Equal(t, wfv1.WorkflowActionReasonWorkflowNotFound, a.Status.Reason)
			assert.Equal(t, tt.wantMsg, a.Status.Message)
			assert.Empty(t, storedWorkflows(ctx, t, controller))
		})
	}
}

func TestRetryArchivedWorkflowInvalid(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	action := newArchivedRetryAction()
	action.Spec.Retry.RestartSuccessful, action.Spec.Retry.NodeFieldSelector = true, "displayName"
	cancel, controller := newController(ctx, action, useArchive(&archiveOf{workflows: []*wfv1.Workflow{archivedWorkflow(ctx, t)}}))
	defer cancel()

	a := processAction(ctx, t, controller, "r1")

	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonInvalidAction, a.Status.Reason)
	assert.Empty(t, storedWorkflows(ctx, t, controller))
}

// storeLive stores a workflow the informer does not hold.
func storeLive(ctx context.Context, t *testing.T, controller *WorkflowController, wf *wfv1.Workflow) {
	t.Helper()
	_, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
}

func TestRetryArchivedWorkflowNameTaken(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	archive := &archiveOf{workflows: []*wfv1.Workflow{archivedWorkflow(ctx, t)}}
	cancel, controller := newController(ctx, newArchivedRetryAction(), useArchive(archive))
	defer cancel()
	other := wfv1.MustUnmarshalWorkflow(freshWf)
	other.Name, other.UID = "retry-target", "other-uid"
	storeLive(ctx, t, controller, other)

	a := processAction(ctx, t, controller, "r1")

	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonWorkflowNotFound, a.Status.Reason)
	assert.Contains(t, a.Status.Message, "other-uid")
	assert.Equal(t, types.UID("other-uid"), storedTarget(ctx, t, controller).UID)
}

func TestRetryArchivedWorkflowInformerLag(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	failed := failedWorkflow(ctx, t)
	archive := &archiveOf{workflows: []*wfv1.Workflow{archivedWorkflow(ctx, t)}}
	cancel, controller := newController(ctx, newArchivedRetryAction(), useArchive(archive))
	defer cancel()
	storeLive(ctx, t, controller, failed)

	a := processAction(ctx, t, controller, "r1")

	assert.False(t, a.Status.Fulfilled(), "still to be retried, once the informer has the live workflow")
	assert.Positive(t, controller.wfActionQueue.NumRequeues("argo/r1"))
	assert.Zero(t, archive.reads)
}

func TestRetryArchivedWorkflowOfAnotherInstance(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// the informer only holds workflows with this controller's instance ID, so it is not lagging
	live := failedWorkflow(ctx, t)
	live.Labels[common.LabelKeyControllerInstanceID] = "another"
	action := newArchivedRetryAction()
	action.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Minute))
	cancel, controller := newController(ctx, action, useArchive(&archiveOf{}))
	defer cancel()
	storeLive(ctx, t, controller, live)

	a := processAction(ctx, t, controller, "r1")

	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonWorkflowNotFound, a.Status.Reason)
}

func TestRetryArchivedWorkflowUnavailable(t *testing.T) {
	gr := schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}
	for name, fault := range map[string]struct {
		archiveErr error
		verb       string
		apiErr     error
	}{
		"Archive":       {archiveErr: errors.New("connection refused")},
		"Get":           {verb: "get", apiErr: apierr.NewTooManyRequests("slow down", 1)},
		"Create":        {verb: "create", apiErr: apierr.NewTooManyRequests("slow down", 1)},
		"AlreadyExists": {verb: "create", apiErr: apierr.NewAlreadyExists(gr, "retry-target")},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			archive := &archiveOf{workflows: []*wfv1.Workflow{archivedWorkflow(ctx, t)}, err: fault.archiveErr}
			cancel, controller := newController(ctx, newArchivedRetryAction(), useArchive(archive))
			defer cancel()
			assignNewUID(controller)
			failing := fault.verb != ""
			if failing {
				controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor(fault.verb, "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
					return failing, nil, fault.apiErr
				})
			}

			a := processAction(ctx, t, controller, "r1")
			assert.False(t, a.Status.Fulfilled(), a.Status.Message)
			assert.Positive(t, controller.wfActionQueue.NumRequeues("argo/r1"))

			archive.err, failing = nil, false
			a = processAction(ctx, t, controller, "r1")
			assert.Equal(t, wfv1.WorkflowActionSucceeded, a.Status.Phase, a.Status.Message)
			assert.Zero(t, controller.wfActionQueue.NumRequeues("argo/r1"), "its backoff is dropped")
		})
	}
}

func TestRetryArchivedWorkflowCorrupted(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	archive := &archiveOf{err: json.Unmarshal([]byte("{"), &struct{}{})}
	cancel, controller := newController(ctx, newArchivedRetryAction(), useArchive(archive))
	defer cancel()

	a := processAction(ctx, t, controller, "r1")

	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonInternalError, a.Status.Reason)
}

func TestRetryPendingKeepsWorkflow(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, failedWorkflow(ctx, t), newRetryAction(nil), newTestAction("other", "not-retried", wfv1.ActionTypeStop))
	defer cancel()

	assert.True(t, controller.retryPending(retryTargetKey))
	assert.False(t, controller.retryPending("argo/not-retried"))
}

func TestRetryArchivedWorkflowCreateForbidden(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, newArchivedRetryAction(), useArchive(&archiveOf{workflows: []*wfv1.Workflow{archivedWorkflow(ctx, t)}}))
	defer cancel()
	controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("create", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierr.NewForbidden(schema.GroupResource{Resource: "workflows"}, "retry-target", errors.New("exceeded its count"))
	})

	a := processAction(ctx, t, controller, "r1")

	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonInternalError, a.Status.Reason)
	assert.Contains(t, a.Status.Message, "exceeded its count")
}

func TestRetryArchivedWorkflowReplay(t *testing.T) {
	// the workflow was recreated, and then the controller stopped before recording the outcome
	for _, inInformer := range []bool{true, false} {
		t.Run(fmt.Sprintf("InInformer=%t", inInformer), func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			archive := &archiveOf{workflows: []*wfv1.Workflow{archivedWorkflow(ctx, t)}}
			recreated := wfv1.MustUnmarshalWorkflow(freshWf)
			recreated.Name, recreated.UID = "retry-target", "new-uid"
			recreated.Status.AppliedActions = []string{"uid-r1"}
			options := []any{newArchivedRetryAction(), useArchive(archive)}
			if inInformer {
				options = append(options, recreated)
			}
			cancel, controller := newController(ctx, options...)
			defer cancel()
			if !inInformer {
				storeLive(ctx, t, controller, recreated)
			}

			a := processAction(ctx, t, controller, "r1")

			assert.Equal(t, wfv1.WorkflowActionSucceeded, a.Status.Phase, a.Status.Message)
			assert.Equal(t, &wfv1.WorkflowActionRef{Name: "retry-target", UID: "new-uid"}, a.Status.ResultingWorkflow)
			assert.Len(t, storedWorkflows(ctx, t, controller), 1)
			assert.Zero(t, archive.reads)
		})
	}
}

func TestRetryArchivedWorkflowOffload(t *testing.T) {
	setup := func(t *testing.T) (context.Context, *WorkflowController, *memoryOffloadRepo) {
		t.Helper()
		ctx := logging.TestContext(t.Context())
		archived := archivedWorkflow(ctx, t)
		repo := newMemoryOffloadRepo()
		cancel, controller := newController(ctx, newArchivedRetryAction(), useArchive(&archiveOf{workflows: []*wfv1.Workflow{archived}}), offloadTo(t, repo))
		t.Cleanup(cancel)
		assignNewUID(controller)
		return ctx, controller, repo
	}
	t.Run("SavedUnderTheNewUID", func(t *testing.T) {
		ctx, controller, _ := setup(t)
		a := processAction(ctx, t, controller, "r1")
		require.Equal(t, wfv1.WorkflowActionSucceeded, a.Status.Phase, a.Status.Message)
		wf := storedTarget(ctx, t, controller)
		require.NotEmpty(t, wf.Status.OffloadNodeStatusVersion)
		assert.NotContains(t, wf.Annotations, common.AnnotationKeyOffloadedNodesUID)
		require.NoError(t, controller.hydrator.Hydrate(ctx, wf), "the controller can read the recreated workflow's nodes")
		assert.NotNil(t, wf.Status.Nodes.FindByDisplayName("ok"))
	})
	// assertUsable checks that the action is settled, and the controller can run what it reports
	assertUsable := func(ctx context.Context, t *testing.T, controller *WorkflowController) {
		t.Helper()
		a := storedAction(ctx, t, controller, "r1")
		require.Equal(t, wfv1.WorkflowActionSucceeded, a.Status.Phase, a.Status.Message)
		wf := storedTarget(ctx, t, controller)
		assert.Equal(t, wf.UID, a.Status.ResultingWorkflow.UID)
		require.NoError(t, controller.hydrator.Hydrate(ctx, wf))
	}
	failNewUID := func(uid string) error {
		if uid == "new-uid" {
			return errors.New("pq: the database system is shutting down")
		}
		return nil
	}
	t.Run("SaveFails", func(t *testing.T) {
		ctx, controller, repo := setup(t)
		repo.saveErr = failNewUID
		a := processAction(ctx, t, controller, "r1")
		assert.False(t, a.Status.Fulfilled())
		assert.Positive(t, controller.wfActionQueue.NumRequeues("argo/r1"))

		// the informer has the new workflow, which records the action as applied, but its nodes
		// can't be read: neither the action nor the workflow may go on
		observeCreated(ctx, t, controller)
		a = processAction(ctx, t, controller, "r1")
		assert.False(t, a.Status.Fulfilled(), "recorded as applied, but not usable yet")
		reconcileTarget(ctx, t, controller)
		assert.Equal(t, wfv1.WorkflowUnknown, storedTarget(ctx, t, controller).Status.Phase, "not failed for want of its nodes")

		repo.saveErr = nil
		processAction(ctx, t, controller, "r1")
		assertUsable(ctx, t, controller)
	})
	t.Run("CreateTimesOutButIsStored", func(t *testing.T) {
		ctx, controller, _ := setup(t)
		clientset := controller.wfclientset.(*fakewfclientset.Clientset)
		first := true
		clientset.PrependReactor("create", "workflows", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if !first {
				return false, nil, nil
			}
			first = false
			wf := action.(k8stesting.CreateAction).GetObject().(*wfv1.Workflow).DeepCopy()
			wf.UID = "new-uid"
			require.NoError(t, clientset.Tracker().Add(wf))
			return true, nil, apierr.NewTimeoutError("timed out", 1)
		})
		a := processAction(ctx, t, controller, "r1")
		assert.False(t, a.Status.Fulfilled())
		processAction(ctx, t, controller, "r1")
		assertUsable(ctx, t, controller)
		assert.Len(t, storedWorkflows(ctx, t, controller), 1)
	})
	t.Run("NodesGarbageCollected", func(t *testing.T) {
		ctx, controller, repo := setup(t)
		repo.saveErr = failNewUID
		processAction(ctx, t, controller, "r1")
		observeCreated(ctx, t, controller)
		// nothing can be read for this workflow any more: start over from the archive
		repo.saveErr = nil
		clear(repo.records)
		a := processAction(ctx, t, controller, "r1")
		assert.False(t, a.Status.Fulfilled())
		assert.Empty(t, storedWorkflows(ctx, t, controller))
		processAction(ctx, t, controller, "r1")
		assertUsable(ctx, t, controller)
	})
	// the workflow was recreated, but the Retry that did is gone before its nodes were stored
	retryDeleted := func(t *testing.T) (context.Context, *WorkflowController, *memoryOffloadRepo) {
		t.Helper()
		ctx, controller, repo := setup(t)
		repo.saveErr = failNewUID
		processAction(ctx, t, controller, "r1")
		observeCreated(ctx, t, controller)
		require.NoError(t, controller.wfclientset.ArgoprojV1alpha1().WorkflowActions("argo").Delete(ctx, "r1", metav1.DeleteOptions{}))
		require.Eventually(t, func() bool { return len(controller.pendingActionsForKey(retryTargetKey)) == 0 }, 5*time.Second, 5*time.Millisecond)
		return ctx, controller, repo
	}
	t.Run("RetryDeletedBeforeItWasUsable", func(t *testing.T) {
		ctx, controller, repo := retryDeleted(t)
		reconcileTarget(ctx, t, controller)
		assert.Equal(t, wfv1.WorkflowUnknown, storedTarget(ctx, t, controller).Status.Phase, "not failed for want of its nodes")
		assert.Positive(t, controller.wfQueue.NumRequeues(retryTargetKey))

		repo.saveErr, repo.getErr = nil, sqldb.ErrOffloadNotSupported
		reconcileTarget(ctx, t, controller)
		assert.Equal(t, wfv1.WorkflowUnknown, storedTarget(ctx, t, controller).Status.Phase, "offloading may be configured again")

		repo.getErr = nil
		reconcileTarget(ctx, t, controller)
		wf := storedTarget(ctx, t, controller)
		assert.NotContains(t, wf.Annotations, common.AnnotationKeyOffloadedNodesUID)
		require.NoError(t, controller.hydrator.Hydrate(ctx, wf))
		assert.NotNil(t, wf.Status.Nodes.FindByDisplayName("ok"))
	})
	t.Run("RetryDeletedAndNodesGarbageCollected", func(t *testing.T) {
		ctx, controller, repo := retryDeleted(t)
		clear(repo.records)
		reconcileTarget(ctx, t, controller)
		assert.Equal(t, wfv1.WorkflowError, storedTarget(ctx, t, controller).Status.Phase)
	})
	t.Run("NodesOfAnotherNamespace", func(t *testing.T) {
		ctx, controller, repo := retryDeleted(t)
		repo.saveErr = nil
		repo.namespaces["target-uid"] = "secret"
		reconcileTarget(ctx, t, controller)
		assert.Equal(t, wfv1.WorkflowError, storedTarget(ctx, t, controller).Status.Phase)
		assert.NotContains(t, repo.namespaces, "new-uid", "they are not copied")
	})
	t.Run("DeletedBeforeItWasUsable", func(t *testing.T) {
		ctx, controller, repo := setup(t)
		repo.saveErr = failNewUID
		processAction(ctx, t, controller, "r1")
		un, err := util.ToUnstructured(storedTarget(ctx, t, controller))
		require.NoError(t, err)
		controller.settlePendingActions(ctx, un, wfv1.WorkflowActionReasonWorkflowNotFound)
		assert.False(t, storedAction(ctx, t, controller, "r1").Status.Fulfilled(), "not reported as applied to a workflow that is gone")
	})
}

// observeCreated has the informer see a workflow the controller created.
func observeCreated(ctx context.Context, t *testing.T, controller *WorkflowController) {
	t.Helper()
	un, err := util.ToUnstructured(storedTarget(ctx, t, controller))
	require.NoError(t, err)
	workflows := controller.dynamicInterface.Resource(wfv1.SchemeGroupVersion.WithResource(workflow.WorkflowPlural)).Namespace("argo")
	_, err = workflows.Create(ctx, un, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, exists, err := controller.wfInformer.GetStore().GetByKey(retryTargetKey)
		return err == nil && exists
	}, 5*time.Second, 5*time.Millisecond)
}

func TestRetryArchivedWorkflowWaitsForPods(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	archived := archivedWorkflow(ctx, t)
	cancel, controller := newController(ctx, newArchivedRetryAction(), useArchive(&archiveOf{workflows: []*wfv1.Workflow{archived}}))
	defer cancel()
	assignNewUID(controller)
	bad := createStepPod(ctx, t, controller, archived, "bad")

	a := processAction(ctx, t, controller, "r1")
	assert.False(t, a.Status.Fulfilled())
	assert.Empty(t, storedWorkflows(ctx, t, controller))
	assert.True(t, controller.PodController.TestingCleanupQueued("argo/"+bad.Name+"/deletePodByUID/"+string(bad.UID)))

	require.NoError(t, controller.kubeclientset.CoreV1().Pods("argo").Delete(ctx, bad.Name, metav1.DeleteOptions{}))
	waitForPodInInformer(t, controller, "argo", bad.Name, false)
	a = processAction(ctx, t, controller, "r1")
	assert.Equal(t, wfv1.WorkflowActionSucceeded, a.Status.Phase, a.Status.Message)
}

func newStopAction(age time.Duration) *wfv1.WorkflowAction {
	return newTestAction("stop", "retry-target", wfv1.ActionTypeStop, func(a *wfv1.WorkflowAction) {
		a.CreationTimestamp = metav1.NewTime(time.Now().Add(-age))
	})
}

// A Stop can follow a Retry that has just succeeded before the informer has seen the workflow reset.
func TestActionAfterRetrySeesStaleCompletedCopy(t *testing.T) {
	setup := func(t *testing.T) (context.Context, *WorkflowController, *wfv1.Workflow) {
		t.Helper()
		ctx := logging.TestContext(t.Context())
		failed := failedWorkflow(ctx, t)
		failed.ResourceVersion = "5"
		cancel, controller := newController(ctx, failed, newStopAction(time.Second))
		t.Cleanup(cancel)
		retried := failed.DeepCopy()
		retried.ResourceVersion = "7"
		controller.recordWorkflowWrite(retried)
		return ctx, controller, failed
	}
	t.Run("Binder", func(t *testing.T) {
		ctx, controller, _ := setup(t)
		assert.False(t, processAction(ctx, t, controller, "stop").Status.Fulfilled())
		assert.Positive(t, controller.wfActionQueue.NumRequeues("argo/stop"))
	})
	t.Run("Settle", func(t *testing.T) {
		ctx, controller, failed := setup(t)
		un, err := util.ToUnstructured(failed)
		require.NoError(t, err)
		controller.settleDroppedWorkflowActions(ctx, un)
		assert.False(t, storedAction(ctx, t, controller, "stop").Status.Fulfilled())
	})
}

func TestActionAfterArchivedRetryWaits(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	archived := archivedWorkflow(ctx, t)
	retry := newArchivedRetryAction()
	retry.CreationTimestamp = metav1.NewTime(time.Now().Add(-2 * time.Minute))
	cancel, controller := newController(ctx, retry, newStopAction(time.Minute), useArchive(&archiveOf{workflows: []*wfv1.Workflow{archived}}))
	defer cancel()

	// the workflow the Stop is for has yet to be recreated
	assert.False(t, processAction(ctx, t, controller, "stop").Status.Fulfilled())
	assert.Positive(t, controller.wfActionQueue.NumRequeues("argo/stop"))
}

// A newer archived Retry must not recreate the workflow while an older one waits.
func TestRetryArchivedWorkflowAfterOlderRetry(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	older := newArchivedRetryAction()
	older.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Minute))
	newer := newArchivedRetryAction()
	newer.Name, newer.UID = "r2", "uid-r2"
	archive := &archiveOf{workflows: []*wfv1.Workflow{archivedWorkflow(ctx, t)}}
	cancel, controller := newController(ctx, older, newer, useArchive(archive))
	defer cancel()
	assignNewUID(controller)

	assert.False(t, processAction(ctx, t, controller, "r2").Status.Fulfilled())
	assert.Empty(t, storedWorkflows(ctx, t, controller))
	assert.Positive(t, controller.wfActionQueue.NumRequeues("argo/r2"))

	assert.Equal(t, wfv1.WorkflowActionSucceeded, processAction(ctx, t, controller, "r1").Status.Phase)
	assert.Equal(t, []string{"uid-r1"}, storedTarget(ctx, t, controller).Status.AppliedActions)
}

func TestRetryActionWorkflowBeingDeleted(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	failed := failedWorkflow(ctx, t)
	failed.DeletionTimestamp = new(metav1.Now())
	failed.Finalizers = []string{"example.com/hold"}
	cancel, controller := newController(ctx, failed, newRetryAction(nil))
	defer cancel()

	reconcileTarget(ctx, t, controller)

	a := storedAction(ctx, t, controller, "r1")
	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonWorkflowNotFound, a.Status.Reason)
	assert.Contains(t, a.Status.Message, "is being deleted")
	assert.Zero(t, workflowUpdates(controller))
}

func TestRetryActionOffloadErrors(t *testing.T) {
	setup := func(t *testing.T) (context.Context, *WorkflowController, *memoryOffloadRepo) {
		t.Helper()
		ctx := logging.TestContext(t.Context())
		failed := failedWorkflow(ctx, t)
		repo := newMemoryOffloadRepo()
		version, err := repo.Save(ctx, string(failed.UID), failed.Namespace, failed.Status.Nodes)
		require.NoError(t, err)
		failed.Status.Nodes, failed.Status.OffloadNodeStatusVersion = nil, version
		cancel, controller := newController(ctx, failed, newRetryAction(nil), offloadTo(t, repo))
		t.Cleanup(cancel)
		return ctx, controller, repo
	}
	// not errors that IsTransientErr knows
	down := errors.New("pq: the database system is shutting down")
	t.Run("CannotRead", func(t *testing.T) {
		ctx, controller, repo := setup(t)
		repo.getErr = down
		reconcileTarget(ctx, t, controller)
		assert.False(t, storedAction(ctx, t, controller, "r1").Status.Fulfilled())
		assert.Positive(t, controller.wfQueue.NumRequeues(retryTargetKey))
		repo.getErr = nil
		reconcileTarget(ctx, t, controller)
		assert.Equal(t, wfv1.WorkflowActionSucceeded, storedAction(ctx, t, controller, "r1").Status.Phase)
	})
	t.Run("CannotWrite", func(t *testing.T) {
		ctx, controller, repo := setup(t)
		repo.saveErr = func(string) error { return down }
		reconcileTarget(ctx, t, controller)
		assert.False(t, storedAction(ctx, t, controller, "r1").Status.Fulfilled())
		assert.Zero(t, workflowUpdates(controller))
	})
	t.Run("NoRecord", func(t *testing.T) {
		ctx, controller, repo := setup(t)
		clear(repo.records)
		reconcileTarget(ctx, t, controller)
		a := storedAction(ctx, t, controller, "r1")
		assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase, "waiting would not bring the nodes back")
		assert.Equal(t, wfv1.WorkflowActionReasonInternalError, a.Status.Reason)
	})
}

func TestRetryActionAlreadySettled(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// the informer still has the action pending, but it has failed since
	cancel, controller := newController(ctx, failedWorkflow(ctx, t), newRetryAction(nil))
	defer cancel()
	a := storedAction(ctx, t, controller, "r1")
	a.Status.Phase = wfv1.WorkflowActionFailed
	require.NoError(t, controller.wfclientset.(*fakewfclientset.Clientset).Tracker().Update(wfv1.SchemeGroupVersion.WithResource(workflow.WorkflowActionPlural), a, "argo"))
	require.Eventually(t, func() bool { return len(controller.pendingActionsForKey(retryTargetKey)) == 0 }, 5*time.Second, 5*time.Millisecond)
	stale := a.DeepCopy()
	stale.Status = wfv1.WorkflowActionStatus{}
	require.NoError(t, controller.wfActionInformer.GetStore().Update(stale))

	reconcileTarget(ctx, t, controller)

	assert.Zero(t, workflowUpdates(controller), "an action reported as failed has no effect")
}

func TestRetryActionWorkflowGoneOnWrite(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	failed := failedWorkflow(ctx, t)
	cancel, controller := newController(ctx, failed, newRetryAction(nil))
	defer cancel()
	// the informer has yet to see the deletion
	require.NoError(t, controller.wfclientset.ArgoprojV1alpha1().Workflows("argo").Delete(ctx, failed.Name, metav1.DeleteOptions{}))

	reconcileTarget(ctx, t, controller)

	a := storedAction(ctx, t, controller, "r1")
	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonWorkflowNotFound, a.Status.Reason)
}
