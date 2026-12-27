package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	apiv1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/deprecation"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/telemetry"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	hydratorfake "github.com/argoproj/argo-workflows/v4/workflow/hydrator/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
)

func newTestAction(name, wfName string, action wfv1.WorkflowActionType, opts ...func(*wfv1.WorkflowAction)) *wfv1.WorkflowAction {
	a := &wfv1.WorkflowAction{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "argo",
			UID:               types.UID("uid-" + name),
			CreationTimestamp: metav1.Time{Time: time.Now().Add(-time.Minute)},
		},
		Spec: wfv1.WorkflowActionSpec{
			WorkflowRef: wfv1.WorkflowActionRef{Name: wfName},
			Action:      action,
		},
	}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

func getTestAction(t *testing.T, wfc *WorkflowController, name string) *wfv1.WorkflowAction {
	t.Helper()
	return storedAction(logging.TestContext(t.Context()), t, wfc, name)
}

// storedAction is getTestAction for where there is a context to pass.
func storedAction(ctx context.Context, t *testing.T, wfc *WorkflowController, name string) *wfv1.WorkflowAction {
	t.Helper()
	a, err := wfc.wfclientset.ArgoprojV1alpha1().WorkflowActions("argo").Get(ctx, name, metav1.GetOptions{})
	require.NoError(t, err)
	return a
}

func TestWorkflowActionBinderWorkflowNotFound(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// created before the grace period: the workflow informer has had every chance to catch up
	stale := newTestAction("a1", "does-not-exist", wfv1.ActionTypeTerminate, func(a *wfv1.WorkflowAction) {
		a.CreationTimestamp = metav1.Time{Time: time.Now().Add(-2 * actionBindGracePeriod)}
	})
	cancel, wfc := newController(ctx, stale)
	defer cancel()

	require.True(t, wfc.processNextActionItem(ctx))

	a := getTestAction(t, wfc, "a1")
	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonWorkflowNotFound, a.Status.Reason)
	assert.NotNil(t, a.Status.CompletionTime)
}

func TestWorkflowActionBinderRetriesWhileWorkflowInformerLags(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// a just-created action whose workflow is not (yet) in the cache is requeued, not failed
	fresh := newTestAction("a1", "not-yet-visible", wfv1.ActionTypeTerminate, func(a *wfv1.WorkflowAction) {
		a.CreationTimestamp = metav1.Now()
	})
	cancel, wfc := newController(ctx, fresh)
	defer cancel()

	require.True(t, wfc.processNextActionItem(ctx))

	a := getTestAction(t, wfc, "a1")
	assert.Empty(t, a.Status.Phase)
	assert.Equal(t, 1, wfc.wfActionQueue.NumRequeues("argo/a1"))
}

func TestWorkflowActionBinderUIDMismatch(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	wf.UID = "current-uid"
	action := newTestAction("u1", "suspend", wfv1.ActionTypeTerminate, func(a *wfv1.WorkflowAction) {
		a.Spec.WorkflowRef.UID = "stale-uid"
	})
	cancel, wfc := newController(ctx, wf, action)
	defer cancel()

	assert.True(t, wfc.processNextActionItem(ctx))

	a := getTestAction(t, wfc, "u1")
	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonWorkflowNotFound, a.Status.Reason)
	assert.Contains(t, a.Status.Message, "uid")
}

func TestWorkflowActionBinderWorkflowCompleted(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: done-wf
  namespace: argo
  labels:
    workflows.argoproj.io/completed: "true"
status:
  phase: Succeeded
`)
	cancel, wfc := newController(ctx, wf, newTestAction("a2", "done-wf", wfv1.ActionTypeResume))
	defer cancel()

	assert.True(t, wfc.processNextActionItem(ctx))

	a := getTestAction(t, wfc, "a2")
	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonWorkflowCompleted, a.Status.Reason)
}

func TestWorkflowActionBinderWALRecovery(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// The workflow completed, but this action's UID is recorded as applied: the effect was
	// persisted before a crash, so the action must report success, not WorkflowCompleted.
	wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: crashed-wf
  namespace: argo
  labels:
    workflows.argoproj.io/completed: "true"
status:
  phase: Failed
  appliedActions:
  - uid-a3
`)
	cancel, wfc := newController(ctx, wf, newTestAction("a3", "crashed-wf", wfv1.ActionTypeTerminate))
	defer cancel()

	assert.True(t, wfc.processNextActionItem(ctx))

	a := getTestAction(t, wfc, "a3")
	assert.Equal(t, wfv1.WorkflowActionSucceeded, a.Status.Phase)
}

func TestPendingActionsForOrdering(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	older := newTestAction("b-older", "my-wf", wfv1.ActionTypeSuspend, func(a *wfv1.WorkflowAction) {
		a.CreationTimestamp = metav1.Time{Time: time.Now().Add(-2 * time.Hour)}
	})
	newer := newTestAction("a-newer", "my-wf", wfv1.ActionTypeTerminate, func(a *wfv1.WorkflowAction) {
		a.CreationTimestamp = metav1.Time{Time: time.Now().Add(-time.Hour)}
	})
	fulfilled := newTestAction("c-done", "my-wf", wfv1.ActionTypeStop, func(a *wfv1.WorkflowAction) {
		a.Status = wfv1.WorkflowActionStatus{Phase: wfv1.WorkflowActionSucceeded}
	})
	cancel, wfc := newController(ctx, newer, older, fulfilled)
	defer cancel()

	actions := wfc.pendingActionsFor("argo", "my-wf")
	require.Len(t, actions, 2)
	assert.Equal(t, "b-older", actions[0].Name)
	assert.Equal(t, "a-newer", actions[1].Name)

	assert.True(t, hasPendingTerminate(actions, "any-uid"))
	assert.False(t, hasPendingTerminate(wfc.pendingActionsFor("argo", "other-wf"), "any-uid"))
}

// sameSecond gives an action a creation timestamp shared with the other actions of a test, and
// the resource version the API server stored it with.
func sameSecond(resourceVersion string) func(*wfv1.WorkflowAction) {
	created := metav1.Time{Time: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
	return func(a *wfv1.WorkflowAction) {
		a.CreationTimestamp = created
		a.ResourceVersion = resourceVersion
	}
}

func TestPendingActionsForSameSecondOrdering(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// Creation timestamps have a resolution of one second. Within a second the order is that of
	// the resource versions, compared as numbers; the names the Argo Server generates would
	// put a Resume before a Suspend whichever was created first.
	cancel, wfc := newController(ctx,
		newTestAction("my-wf-resume-zzzzz", "my-wf", wfv1.ActionTypeResume, sameSecond("1000")),
		newTestAction("my-wf-suspend-abcde", "my-wf", wfv1.ActionTypeSuspend, sameSecond("999")),
		// not resource versions an API server writes, so these are ordered by name
		newTestAction("b", "other-wf", wfv1.ActionTypeSuspend, sameSecond("first")),
		newTestAction("a", "other-wf", wfv1.ActionTypeResume, sameSecond("second")))
	defer cancel()

	actions := wfc.pendingActionsFor("argo", "my-wf")
	require.Len(t, actions, 2)
	assert.Equal(t, "my-wf-suspend-abcde", actions[0].Name)
	assert.Equal(t, "my-wf-resume-zzzzz", actions[1].Name)

	actions = wfc.pendingActionsFor("argo", "other-wf")
	require.Len(t, actions, 2)
	assert.Equal(t, "a", actions[0].Name)
	assert.Equal(t, "b", actions[1].Name)
}

func TestWorkflowActionBinderEnqueuesWorkflow(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	cancel, wfc := newController(ctx, wf, newTestAction("live", "suspend", wfv1.ActionTypeSuspend))
	defer cancel()

	// The workflow informer queues the workflow when it first sees it. Take that off the queue,
	// so that the queue only holds what the binder adds.
	require.Eventually(t, func() bool { return wfc.wfQueue.Len() == 1 }, 5*time.Second, 5*time.Millisecond)
	key, _ := wfc.wfQueue.Get()
	wfc.wfQueue.Done(key)
	require.Zero(t, wfc.wfQueue.Len())

	require.True(t, wfc.processNextActionItem(ctx))

	require.Equal(t, 1, wfc.wfQueue.Len(), "the binder must queue the workflow, or the action waits for a resync")
	key, _ = wfc.wfQueue.Get()
	assert.Equal(t, "argo/suspend", key)
	assert.Empty(t, getTestAction(t, wfc, "live").Status.Phase, "the action is settled by the workflow's reconciliation")
}

// actionTargetWf is a valid running workflow with one active suspend node ("approve"),
// adapted from workflow/util's suspend fixture. Tests may prepend modifications via
// MustUnmarshalWorkflow and direct field edits.
var actionTargetWf = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: suspend
  namespace: argo
  labels:
    workflows.argoproj.io/phase: Running
spec:
  entrypoint: suspend
  templates:
  - name: suspend
    steps:
    - - name: approve
        template: approve
  - name: approve
    suspend: {}
status:
  phase: Running
  startedAt: "2020-04-10T15:21:23Z"
  finishedAt: null
  nodes:
    suspend:
      children:
      - suspend-1186457231
      displayName: suspend
      finishedAt: null
      id: suspend
      name: suspend
      phase: Running
      startedAt: "2020-04-10T15:21:23Z"
      templateName: suspend
      templateScope: local/suspend
      type: Steps
    suspend-1186457231:
      boundaryID: suspend
      children:
      - suspend-3422888088
      displayName: '[0]'
      finishedAt: null
      id: suspend-1186457231
      name: suspend[0]
      phase: Running
      startedAt: "2020-04-10T15:21:23Z"
      templateScope: local/suspend
      type: StepGroup
    suspend-3422888088:
      boundaryID: suspend
      displayName: approve
      finishedAt: null
      id: suspend-3422888088
      name: suspend[0].approve
      phase: Running
      startedAt: "2020-04-10T15:21:23Z"
      templateName: approve
      templateScope: local/suspend
      type: Suspend
`

func TestActionReconciliationTerminate(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	action := newTestAction("t1", "suspend", wfv1.ActionTypeTerminate, func(a *wfv1.WorkflowAction) {
		a.Labels = map[string]string{"workflows.argoproj.io/action": "terminate"}
	})
	cancel, controller := newController(ctx, wf, action)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.Equal(t, wfv1.ShutdownStrategyTerminate, woc.wf.Status.Shutdown)
	assert.Contains(t, woc.wf.Status.AppliedActions, "uid-t1")
	assert.Equal(t, "terminate", woc.wf.Labels["workflows.argoproj.io/action"])
	a := getTestAction(t, controller, "t1")
	assert.Equal(t, wfv1.WorkflowActionSucceeded, a.Status.Phase)
}

func TestActionReconciliationSuspend(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	cancel, controller := newController(ctx, wf, newTestAction("s1", "suspend", wfv1.ActionTypeSuspend))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.True(t, woc.wf.Status.Suspended)
	// mirrored into spec.suspend so older clients can resume it
	require.NotNil(t, woc.wf.Spec.Suspend)
	assert.True(t, *woc.wf.Spec.Suspend)
	a := getTestAction(t, controller, "s1")
	assert.Equal(t, wfv1.WorkflowActionSucceeded, a.Status.Phase)
}

func TestActionReconciliationResume(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	wf.Spec.Suspend = new(true)
	cancel, controller := newController(ctx, wf, newTestAction("r1", "suspend", wfv1.ActionTypeResume))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.Nil(t, woc.wf.Spec.Suspend)
	assert.False(t, woc.wf.Status.Suspended)
	assert.Equal(t, wfv1.NodeSucceeded, woc.wf.Status.Nodes.FindByDisplayName("approve").Phase)
	a := getTestAction(t, controller, "r1")
	assert.Equal(t, wfv1.WorkflowActionSucceeded, a.Status.Phase)
}

func TestActionReconciliationStopSelector(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	action := newTestAction("st1", "suspend", wfv1.ActionTypeStop, func(a *wfv1.WorkflowAction) {
		a.Spec.Stop = &wfv1.StopAction{Message: "stop it", NodeFieldSelector: "displayName=approve"}
	})
	cancel, controller := newController(ctx, wf, action)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	node := woc.wf.Status.Nodes.FindByDisplayName("approve")
	assert.Equal(t, wfv1.NodeFailed, node.Phase)
	assert.Equal(t, "stop it", node.Message)
	assert.Equal(t, wfv1.ShutdownStrategyNone, woc.wf.Status.Shutdown)
	a := getTestAction(t, controller, "st1")
	assert.Equal(t, wfv1.WorkflowActionSucceeded, a.Status.Phase)
}

func TestActionReconciliationResumeSelectorNoMatch(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	action := newTestAction("r2", "suspend", wfv1.ActionTypeResume, func(a *wfv1.WorkflowAction) {
		a.Spec.Resume = &wfv1.ResumeAction{NodeFieldSelector: "displayName=nonexistent"}
	})
	cancel, controller := newController(ctx, wf, action)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.Empty(t, woc.wf.Status.AppliedActions)
	a := getTestAction(t, controller, "r2")
	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonInvalidAction, a.Status.Reason)
	assert.Contains(t, a.Status.Message, "no suspend nodes matching")
}

func TestActionReconciliationOrdering(t *testing.T) {
	// Suspend and Resume are order-sensitive: the end state tells which was applied last, so a
	// drain that ignored creationTimestamp would be caught. Names sort against the timestamps.
	for name, tt := range map[string]struct {
		first, second wfv1.WorkflowActionType
		suspended     bool
	}{
		"SuspendThenResume": {wfv1.ActionTypeSuspend, wfv1.ActionTypeResume, false},
		"ResumeThenSuspend": {wfv1.ActionTypeResume, wfv1.ActionTypeSuspend, true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
			older := newTestAction("z-first", "suspend", tt.first, func(a *wfv1.WorkflowAction) {
				a.CreationTimestamp = metav1.Time{Time: time.Now().Add(-2 * time.Hour)}
			})
			newer := newTestAction("a-second", "suspend", tt.second, func(a *wfv1.WorkflowAction) {
				a.CreationTimestamp = metav1.Time{Time: time.Now().Add(-time.Hour)}
			})
			cancel, controller := newController(ctx, wf, newer, older)
			defer cancel()

			woc := newWorkflowOperationCtx(ctx, wf, controller)
			woc.operate(ctx)

			assert.Equal(t, tt.suspended, woc.wf.Status.Suspended)
			for _, name := range []string{"z-first", "a-second"} {
				a := getTestAction(t, controller, name)
				assert.Equal(t, wfv1.WorkflowActionSucceeded, a.Status.Phase, name)
			}
		})
	}
}

func TestActionReconciliationSameSecondOrdering(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// the Suspend was created first, although the Resume's name sorts before it
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	cancel, controller := newController(ctx, wf,
		newTestAction("suspend-resume-zzzzz", "suspend", wfv1.ActionTypeResume, sameSecond("101")),
		newTestAction("suspend-suspend-abcde", "suspend", wfv1.ActionTypeSuspend, sameSecond("100")))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.False(t, woc.wf.Status.Suspended, "the Resume was created last")
	for _, name := range []string{"suspend-suspend-abcde", "suspend-resume-zzzzz"} {
		assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, name).Status.Phase, name)
	}
}

// withSuppliedOutput gives the workflow's suspend node an output parameter that has to be
// supplied, and that has no default.
func withSuppliedOutput(wf *wfv1.Workflow, globalName string) {
	node := wf.Status.Nodes["suspend-3422888088"]
	node.Outputs = &wfv1.Outputs{Parameters: []wfv1.Parameter{{
		Name:       "approved",
		GlobalName: globalName,
		ValueFrom:  &wfv1.ValueFrom{Supplied: &wfv1.SuppliedValueFrom{}},
	}}}
	wf.Status.Nodes["suspend-3422888088"] = node
}

func TestFailedResumeLeavesWorkflowUntouched(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// A Resume clears the workflow's suspension before it reaches the node, which it can't
	// resume: the node's output parameter was never supplied and has no default.
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	wf.Spec.Suspend = new(true)
	wf.Status.Suspended = true
	withSuppliedOutput(wf, "")
	cancel, controller := newController(ctx, wf, newTestAction("r1", "suspend", wfv1.ActionTypeResume))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	a := getTestAction(t, controller, "r1")
	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonInvalidAction, a.Status.Reason)
	assert.Contains(t, a.Status.Message, "does not have a default value")
	assert.True(t, woc.wf.Status.Suspended, "a failed action must leave no partial effect")
	assert.True(t, woc.wf.Spec.SuspendRequested(), "a failed action must leave no partial effect")
	assert.Equal(t, wfv1.NodeRunning, woc.wf.Status.Nodes.FindByDisplayName("approve").Phase)
	assert.Empty(t, woc.wf.Status.AppliedActions)
}

func TestFailedNodeSetLeavesWorkflowUntouched(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	action := newTestAction("r1", "suspend", wfv1.ActionTypeResume)
	values := util.SetOperationValues{
		Phase:            wfv1.NodeSucceeded,
		OutputParameters: map[string]string{"approved": "true", "unknown": "x"},
	}
	// The parameters are set in map order, so only some runs set "approved", and export it as a
	// global output, before "unknown" fails the action: repeat to see one of those.
	for range 20 {
		wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
		withSuppliedOutput(wf, "approved-global")
		woc := newWorkflowOperationCtx(ctx, wf, controller)

		changed, err := woc.applyNodeSet(ctx, action, "displayName=approve", values)

		require.ErrorContains(t, err, "not expecting output parameter 'unknown'")
		assert.False(t, changed)
		node := woc.wf.Status.Nodes.FindByDisplayName("approve")
		assert.Equal(t, wfv1.NodeRunning, node.Phase)
		assert.Nil(t, node.Outputs.Parameters[0].Value, "a failed action must leave no partial effect")
		assert.Nil(t, woc.wf.Status.Outputs, "a failed action must leave no partial effect")
	}
}

func TestActionStaysPendingUntilItsEffectIsPersisted(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	cancel, controller := newController(ctx, wf, newTestAction("t1", "suspend", wfv1.ActionTypeTerminate))
	defer cancel()
	failUpdates := true
	controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failUpdates {
			return true, nil, apierr.NewInternalError(errors.New("connection reset by peer"))
		}
		return false, nil, nil
	})

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.Empty(t, getTestAction(t, controller, "t1").Status.Phase, "the workflow wasn't written, so the action hasn't taken effect")
	expectNamespacedWorkflow(ctx, controller, "argo", "suspend", func(stored *wfv1.Workflow) {
		assert.Empty(t, stored.Status.Shutdown)
		assert.Empty(t, stored.Status.AppliedActions)
	})

	// the next reconcile starts from the workflow as it is stored, and applies the action
	failUpdates = false
	expectNamespacedWorkflow(ctx, controller, "argo", "suspend", func(stored *wfv1.Workflow) {
		woc = newWorkflowOperationCtx(ctx, stored, controller)
		woc.operate(ctx)
	})

	assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, "t1").Status.Phase)
	expectNamespacedWorkflow(ctx, controller, "argo", "suspend", func(stored *wfv1.Workflow) {
		assert.Equal(t, wfv1.ShutdownStrategyTerminate, stored.Status.Shutdown)
	})
}

func actionsProcessed(ctx context.Context, action wfv1.WorkflowActionType, outcome wfv1.WorkflowActionPhase) int64 {
	attribs := attribute.NewSet(
		attribute.String("action", string(action)),
		attribute.String("outcome", string(outcome)),
		attribute.String("namespace", "argo"),
	)
	// an error means the counter was never incremented with these attributes
	val, _ := testExporter.GetInt64CounterValue(ctx, telemetry.InstrumentWorkflowactionsProcessedTotal.Name(), &attribs)
	return val
}

func TestActionReplayedWhenItsOutcomeWriteFails(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	cancel, controller := newController(ctx, wf, newTestAction("t1", "suspend", wfv1.ActionTypeTerminate))
	defer cancel()
	failStatusWrites := true
	controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflowactions", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if failStatusWrites && action.GetSubresource() == "status" {
			return true, nil, apierr.NewBadRequest("the controller stopped here")
		}
		return false, nil, nil
	})

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	// the effect and its write-ahead record are stored, but the action's status isn't
	assert.Empty(t, getTestAction(t, controller, "t1").Status.Phase)
	expectNamespacedWorkflow(ctx, controller, "argo", "suspend", func(stored *wfv1.Workflow) {
		assert.Equal(t, wfv1.ShutdownStrategyTerminate, stored.Status.Shutdown)
		assert.Equal(t, []string{"uid-t1"}, stored.Status.AppliedActions)
	})
	assert.Zero(t, actionsProcessed(ctx, wfv1.ActionTypeTerminate, wfv1.WorkflowActionSucceeded))

	failStatusWrites = false
	expectNamespacedWorkflow(ctx, controller, "argo", "suspend", func(stored *wfv1.Workflow) {
		woc = newWorkflowOperationCtx(ctx, stored, controller)
		woc.operate(ctx)
	})

	assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, "t1").Status.Phase)
	assert.Equal(t, int64(1), actionsProcessed(ctx, wfv1.ActionTypeTerminate, wfv1.WorkflowActionSucceeded))
}

func TestRecordActionOutcome(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	settled := newTestAction("settled", "wf", wfv1.ActionTypeStop, func(a *wfv1.WorkflowAction) {
		a.Status = wfv1.WorkflowActionStatus{Phase: wfv1.WorkflowActionSucceeded}
	})
	cancel, controller := newController(ctx, newTestAction("failing", "wf", wfv1.ActionTypeResume), settled)
	defer cancel()

	// a pending action gets the phase, an Event and a count on the metric
	controller.failActionOutcome(ctx, newTestAction("failing", "wf", wfv1.ActionTypeResume), wfv1.WorkflowActionReasonInvalidAction, "nothing matches")

	a := getTestAction(t, controller, "failing")
	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonInvalidAction, a.Status.Reason)
	assert.Equal(t, "nothing matches", a.Status.Message)
	assert.NotNil(t, a.Status.CompletionTime)
	assert.Equal(t, 1, countEvents(controller, "WorkflowActionFailed"))
	assert.Equal(t, int64(1), actionsProcessed(ctx, wfv1.ActionTypeResume, wfv1.WorkflowActionFailed))

	// an action that already has an outcome keeps it
	controller.failActionOutcome(ctx, settled, wfv1.WorkflowActionReasonWorkflowNotFound, "too late")

	a = getTestAction(t, controller, "settled")
	assert.Equal(t, wfv1.WorkflowActionSucceeded, a.Status.Phase)
	assert.Empty(t, a.Status.Reason)
	assert.Zero(t, countEvents(controller, "WorkflowActionFailed"))
	assert.Zero(t, actionsProcessed(ctx, wfv1.ActionTypeStop, wfv1.WorkflowActionFailed))

	// an action that was deleted is left alone
	controller.failActionOutcome(ctx, newTestAction("deleted", "wf", wfv1.ActionTypeSuspend), wfv1.WorkflowActionReasonWorkflowNotFound, "gone")

	_, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowActions("argo").Get(ctx, "deleted", metav1.GetOptions{})
	assert.True(t, apierr.IsNotFound(err))
	assert.Zero(t, actionsProcessed(ctx, wfv1.ActionTypeSuspend, wfv1.WorkflowActionFailed))
}

func TestActionOutcomeEvents(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	cancel, controller := newController(ctx, wf, newTestAction("s1", "suspend", wfv1.ActionTypeSuspend))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	// one Event on the action and one on the workflow; countEvents empties the recorder
	events := controller.eventRecorderManager.(*testEventRecorderManager).eventRecorder.Events
	var reasons []string
	for len(events) > 0 {
		reasons = append(reasons, strings.Fields(<-events)[1])
	}
	assert.Contains(t, reasons, "WorkflowActionSucceeded")
	assert.Contains(t, reasons, "WorkflowActionApplied")
}

func TestWorkflowDeleteHandlerSettlesActions(t *testing.T) {
	// deliver gives an event to the handler the controller registers on the workflow informer
	handler := func(t *testing.T, controller *WorkflowController) cache.ResourceEventHandler {
		t.Helper()
		recorder := &recordingInformer{SharedIndexInformer: controller.wfInformer}
		controller.wfInformer = recorder
		_, err := controller.addWorkflowInformerHandlers(logging.TestContext(t.Context()))
		require.NoError(t, err)
		require.NotEmpty(t, recorder.handlers)
		return recorder.handlers[0]
	}

	t.Run("Deleted", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		cancel, controller := newController(ctx, newTestAction("orphan", "suspend", wfv1.ActionTypeStop))
		defer cancel()

		handler(t, controller).OnDelete(unstructuredWorkflow(t, wfv1.MustUnmarshalWorkflow(actionTargetWf)))

		a := getTestAction(t, controller, "orphan")
		assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
		assert.Equal(t, wfv1.WorkflowActionReasonWorkflowNotFound, a.Status.Reason)
		assert.Contains(t, a.Status.Message, "deleted")
	})

	// The informer's filter rejects a completed workflow, so client-go calls the delete handler
	// when a workflow completes, with the workflow as it was before. The actions the completing
	// reconcile applied are only in the completed copy's write-ahead record.
	t.Run("Completed", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		running := wfv1.MustUnmarshalWorkflow(actionTargetWf)
		running.UID = "wf-uid"
		completed := running.DeepCopy()
		completed.Labels[common.LabelKeyCompleted] = "true"
		completed.Status.Phase = wfv1.WorkflowFailed
		completed.Status.AppliedActions = []string{"uid-applied"}
		cancel, controller := newController(ctx, completed,
			newTestAction("applied", "suspend", wfv1.ActionTypeTerminate),
			newTestAction("late", "suspend", wfv1.ActionTypeSuspend))
		defer cancel()

		handler(t, controller).OnUpdate(unstructuredWorkflow(t, running), unstructuredWorkflow(t, completed))

		// settled from the completed copy, not the one the handler was given
		assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, "applied").Status.Phase)
		late := getTestAction(t, controller, "late")
		assert.Equal(t, wfv1.WorkflowActionFailed, late.Status.Phase)
		assert.Equal(t, wfv1.WorkflowActionReasonWorkflowCompleted, late.Status.Reason, "a completed workflow is not a deleted one")
	})
}

func TestNodeResumeLeavesSuspendedWorkflowSuspended(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// a suspended workflow whose suspend node is followed by a step that runs a pod
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	wf.Spec.Suspend = new(true)
	wf.Status.Suspended = true
	wf.Spec.Templates[0].Steps = append(wf.Spec.Templates[0].Steps, wfv1.ParallelSteps{
		Steps: []wfv1.WorkflowStep{{Name: "run", Template: "run"}},
	})
	wf.Spec.Templates = append(wf.Spec.Templates, wfv1.Template{
		Name:      "run",
		Container: &apiv1.Container{Image: "argoproj/argosay:v2"},
	})
	action := newTestAction("r1", "suspend", wfv1.ActionTypeResume, func(a *wfv1.WorkflowAction) {
		a.Spec.Resume = &wfv1.ResumeAction{NodeFieldSelector: "displayName=approve"}
	})
	cancel, controller := newController(ctx, wf, action)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, "r1").Status.Phase)
	assert.Equal(t, wfv1.NodeSucceeded, woc.wf.Status.Nodes.FindByDisplayName("approve").Phase)
	assert.True(t, woc.wf.Status.Suspended, "resuming a node does not resume the workflow")
	assert.Nil(t, woc.wf.Status.Nodes.FindByDisplayName("run"), "a suspended workflow must not start its next step")
	pods, err := listPods(ctx, woc)
	require.NoError(t, err)
	assert.Empty(t, pods.Items)
}

func TestActionReconciliationWALReplay(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// The effect was persisted (status.shutdown and the write-ahead record) but the controller
	// crashed before writing the action's status: the pending action must be reported as
	// Succeeded on replay, without being re-applied, and its record kept until it is terminal.
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	wf.Status.Shutdown = wfv1.ShutdownStrategyTerminate
	wf.Status.AppliedActions = []string{"uid-rp1"}
	cancel, controller := newController(ctx, wf, newTestAction("rp1", "suspend", wfv1.ActionTypeTerminate))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	a := getTestAction(t, controller, "rp1")
	assert.Equal(t, wfv1.WorkflowActionSucceeded, a.Status.Phase)
	assert.Equal(t, []string{"uid-rp1"}, woc.wf.Status.AppliedActions)
}

func TestActionReconciliationReplacesActorLabels(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// the actor labels describe the latest action (#14102): an action without identity (created
	// with kubectl) must not leave the previous requester's labels behind
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	wf.Labels["workflows.argoproj.io/action"] = "suspend"
	wf.Labels["workflows.argoproj.io/actor"] = "alice"
	wf.Labels["workflows.argoproj.io/actor-email"] = "alice.at.example.com"
	cancel, controller := newController(ctx, wf, newTestAction("bare", "suspend", wfv1.ActionTypeTerminate))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.NotContains(t, woc.wf.Labels, "workflows.argoproj.io/action")
	assert.NotContains(t, woc.wf.Labels, "workflows.argoproj.io/actor")
	assert.NotContains(t, woc.wf.Labels, "workflows.argoproj.io/actor-email")
}

func TestResumeMessageIdentity(t *testing.T) {
	a := newTestAction("r", "wf", wfv1.ActionTypeResume, func(a *wfv1.WorkflowAction) {
		a.Labels = map[string]string{
			"workflows.argoproj.io/actor":                    "system.serviceaccount.argo.argo-server",
			"workflows.argoproj.io/actor-preferred-username": "alice",
		}
	})
	// the subject is present even when there is no email claim (client and server auth modes)
	assert.Equal(t, "Resumed by WorkflowAction r (system.serviceaccount.argo.argo-server, alice)", resumeMessage(a))
	assert.Equal(t, "Resumed by WorkflowAction bare", resumeMessage(newTestAction("bare", "wf", wfv1.ActionTypeResume)))
}

func TestSettlePendingActionsWorkflowCompletedAfterBind(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// The binder saw the workflow incomplete and enqueued it, but it completed before the
	// workflow worker got to it: operate() never runs, so processNextItem itself must settle
	// the actions, succeeding one already recorded as applied and failing the rest.
	wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: raced-wf
  namespace: argo
  labels:
    workflows.argoproj.io/completed: "true"
status:
  phase: Succeeded
  appliedActions:
  - uid-applied
`)
	cancel, wfc := newController(ctx, wf,
		newTestAction("applied", "raced-wf", wfv1.ActionTypeSuspend),
		newTestAction("late", "raced-wf", wfv1.ActionTypeSuspend))
	defer cancel()

	// completed workflows are filtered from the informer handlers, so enqueue as the binder would
	wfc.wfQueue.Add("argo/raced-wf")
	require.True(t, wfc.processNextItem(ctx))

	assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, wfc, "applied").Status.Phase)
	late := getTestAction(t, wfc, "late")
	assert.Equal(t, wfv1.WorkflowActionFailed, late.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonWorkflowCompleted, late.Status.Reason)
}

func TestSettlePendingActionsWorkflowDeleted(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	cancel, wfc := newController(ctx, wf, newTestAction("orphan", "suspend", wfv1.ActionTypeStop))
	defer cancel()

	un, err := util.ToUnstructured(wf)
	require.NoError(t, err)
	wfc.settlePendingActions(ctx, un, wfv1.WorkflowActionReasonWorkflowNotFound)

	a := getTestAction(t, wfc, "orphan")
	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonWorkflowNotFound, a.Status.Reason)
	assert.Contains(t, a.Status.Message, "deleted")
}

func TestSettleDroppedWorkflowActionsOnCompletion(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// The workflow handler's filter rejects a completed workflow, so its completion reaches
	// DeleteFunc with the old, pre-completion object, which lacks the applied action recorded in
	// the completing write. The informer holds the completed workflow: settle against that one.
	completed := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: done-wf
  namespace: argo
  uid: wf-uid
  labels:
    workflows.argoproj.io/completed: "true"
status:
  phase: Failed
  appliedActions:
  - uid-applied
`)
	cancel, wfc := newController(ctx, completed,
		newTestAction("applied", "done-wf", wfv1.ActionTypeStop),
		newTestAction("late", "done-wf", wfv1.ActionTypeSuspend))
	defer cancel()

	old := completed.DeepCopy()
	old.Labels = nil
	old.Status = wfv1.WorkflowStatus{Phase: wfv1.WorkflowRunning}
	un, err := util.ToUnstructured(old)
	require.NoError(t, err)
	wfc.settleDroppedWorkflowActions(ctx, un)

	assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, wfc, "applied").Status.Phase)
	late := getTestAction(t, wfc, "late")
	assert.Equal(t, wfv1.WorkflowActionFailed, late.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonWorkflowCompleted, late.Status.Reason)
}

func TestSettleDroppedWorkflowActionsOnDelete(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// a real delete: the informer no longer holds the workflow
	cancel, wfc := newController(ctx, newTestAction("orphan", "suspend", wfv1.ActionTypeStop))
	defer cancel()

	un, err := util.ToUnstructured(wfv1.MustUnmarshalWorkflow(actionTargetWf))
	require.NoError(t, err)
	wfc.settleDroppedWorkflowActions(ctx, un)

	a := getTestAction(t, wfc, "orphan")
	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonWorkflowNotFound, a.Status.Reason)
	assert.Contains(t, a.Status.Message, "deleted")
}

func TestSettleDroppedWorkflowActionsRetriedSince(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// the completion event is handled after `argo retry` put the workflow back in play
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	cancel, wfc := newController(ctx, wf, newTestAction("pending", "suspend", wfv1.ActionTypeStop))
	defer cancel()

	un, err := util.ToUnstructured(wf)
	require.NoError(t, err)
	wfc.settleDroppedWorkflowActions(ctx, un)

	assert.Empty(t, getTestAction(t, wfc, "pending").Status.Phase)
}

func TestSettlePendingActionsDeleteAfterRecreate(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// the informer already holds a replacement workflow when the old one's delete event arrives
	replacement := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	replacement.UID = "new-uid"
	cancel, wfc := newController(ctx, replacement,
		newTestAction("pinned-old", "suspend", wfv1.ActionTypeStop, func(a *wfv1.WorkflowAction) { a.Spec.WorkflowRef.UID = "old-uid" }),
		newTestAction("pinned-new", "suspend", wfv1.ActionTypeStop, func(a *wfv1.WorkflowAction) { a.Spec.WorkflowRef.UID = "new-uid" }),
		newTestAction("unpinned", "suspend", wfv1.ActionTypeStop))
	defer cancel()

	deleted := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	deleted.UID = "old-uid"
	un, err := util.ToUnstructured(deleted)
	require.NoError(t, err)
	wfc.settlePendingActions(ctx, un, wfv1.WorkflowActionReasonWorkflowNotFound)

	old := getTestAction(t, wfc, "pinned-old")
	assert.Equal(t, wfv1.WorkflowActionFailed, old.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonWorkflowNotFound, old.Status.Reason)
	assert.Empty(t, getTestAction(t, wfc, "pinned-new").Status.Phase)
	assert.Empty(t, getTestAction(t, wfc, "unpinned").Status.Phase)
}

func TestActionReconciliationWALReplayAfterNoOp(t *testing.T) {
	// On a suspended workflow, Suspend A is a no-op and Resume B resumes it. If the controller
	// stops after persisting the drain but before reporting the outcomes, both actions are still
	// Pending when it restarts: the replay must skip both, not re-apply A against the resumed state.
	older := newTestAction("a-suspend", "suspend", wfv1.ActionTypeSuspend, func(a *wfv1.WorkflowAction) {
		a.CreationTimestamp = metav1.Time{Time: time.Now().Add(-2 * time.Hour)}
	})
	newer := newTestAction("b-resume", "suspend", wfv1.ActionTypeResume, func(a *wfv1.WorkflowAction) {
		a.CreationTimestamp = metav1.Time{Time: time.Now().Add(-time.Hour)}
	})

	ctx := logging.TestContext(t.Context())
	// a step after the approval keeps the workflow running once it is resumed
	wf := wfv1.MustUnmarshalWorkflow(strings.Replace(actionTargetWf, `
  - name: approve
    suspend: {}`, `
    - - name: work
        template: work
  - name: approve
    suspend: {}
  - name: work
    container:
      image: argoproj/argosay:v2`, 1))
	wf.Spec.Suspend = new(true)
	wf.Status.Suspended = true
	cancel, controller := newController(ctx, wf, older.DeepCopy(), newer.DeepCopy())
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	cancel()
	require.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
	require.False(t, woc.wf.Status.Suspended)

	// restart with the persisted workflow and the outcomes never recorded
	restarted := woc.wf.DeepCopy()
	cancel, controller = newController(ctx, restarted, older.DeepCopy(), newer.DeepCopy())
	defer cancel()
	woc = newWorkflowOperationCtx(ctx, restarted, controller)
	woc.operate(ctx)

	assert.False(t, woc.wf.Status.Suspended)
	for _, name := range []string{"a-suspend", "b-resume"} {
		assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, name).Status.Phase, name)
	}
}

func TestActionReconciliationUIDMismatch(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// the replacement reconciles before the binder has failed an action pinned to its predecessor
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	wf.UID = "new-uid"
	cancel, controller := newController(ctx, wf, newTestAction("t1", "suspend", wfv1.ActionTypeTerminate, func(a *wfv1.WorkflowAction) {
		a.Spec.WorkflowRef.UID = "old-uid"
	}))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.Empty(t, woc.wf.Status.Shutdown)
	assert.NotContains(t, woc.wf.Status.AppliedActions, "uid-t1")
	a := getTestAction(t, controller, "t1")
	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonWorkflowNotFound, a.Status.Reason)
}

func TestPostponedWorkflowDrainsActions(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// my-wf-1 is postponed by the parallelism limit and never reaches operate(); a Suspend
	// requested against it must still be applied (and reported) while it waits.
	cancel, controller := newController(ctx,
		wfv1.MustUnmarshalWorkflow(freshWf),
		wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: queued
  namespace: argo
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: argoproj/argosay:v2
`),
		newTestAction("q-suspend", "queued", wfv1.ActionTypeSuspend),
		func(x *WorkflowController) { x.Config.Parallelism = 1 },
	)
	defer cancel()

	assert.True(t, controller.processNextItem(ctx))
	assert.True(t, controller.processNextItem(ctx))

	expectNamespacedWorkflow(ctx, controller, "argo", "fresh", func(wf *wfv1.Workflow) {
		assert.Equal(t, wfv1.WorkflowRunning, wf.Status.Phase)
	})
	expectNamespacedWorkflow(ctx, controller, "argo", "queued", func(wf *wfv1.Workflow) {
		assert.Equal(t, wfv1.WorkflowPending, wf.Status.Phase)
		assert.True(t, wf.Status.Suspended)
		assert.Empty(t, wf.Status.Nodes, "a postponed workflow must not start")
	})
	assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, "q-suspend").Status.Phase)
}

func TestPostponedWorkflowWithOffloadedNodesDrainsActions(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// A retried workflow keeps its nodes, which may be offloaded, and can be postponed in Pending.
	// Draining an action against it persists the workflow; if that write conflicts, the re-apply
	// must not build its patch from an unhydrated (empty) node map and drop the nodes.
	queued := wfv1.MustUnmarshalWorkflow(queuedWf)
	queued.Status.Phase = wfv1.WorkflowPending
	queued.Status.Nodes = wfv1.Nodes{"queued": wfv1.NodeStatus{ID: "queued", Name: "queued", Phase: wfv1.NodeFailed}}
	require.NoError(t, hydratorfake.Always.Dehydrate(ctx, queued))
	cancel, controller := newController(ctx,
		wfv1.MustUnmarshalWorkflow(freshWf),
		queued,
		newTestAction("q-suspend", "queued", wfv1.ActionTypeSuspend),
		func(x *WorkflowController) {
			x.Config.Parallelism = 1
			x.hydrator = hydratorfake.Always
		},
	)
	defer cancel()
	conflicted := false
	controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(action k8stesting.Action) (bool, runtime.Object, error) {
		wf := action.(k8stesting.UpdateAction).GetObject().(*wfv1.Workflow)
		if wf.Name == "queued" && !conflicted {
			conflicted = true
			return true, nil, apierr.NewConflict(schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}, wf.Name, fmt.Errorf("the object has been modified"))
		}
		return false, nil, nil
	})

	assert.True(t, controller.processNextItem(ctx))
	assert.True(t, controller.processNextItem(ctx))

	require.True(t, conflicted)
	stored, err := controller.wfclientset.ArgoprojV1alpha1().Workflows("argo").Get(ctx, "queued", metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, hydratorfake.Always.Hydrate(ctx, stored))
	assert.Equal(t, wfv1.WorkflowPending, stored.Status.Phase)
	assert.True(t, stored.Status.Suspended)
	assert.Contains(t, stored.Status.Nodes, "queued")
	assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, "q-suspend").Status.Phase)
}

func TestPendingTerminateActionBypassesParallelism(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// like spec.shutdown: Terminate (TestParallelism), a pending Terminate action is never
	// postponed by the parallelism limit
	cancel, controller := newController(ctx,
		wfv1.MustUnmarshalWorkflow(freshWf),
		wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: doomed
  namespace: argo
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: argoproj/argosay:v2
`),
		newTestAction("d-terminate", "doomed", wfv1.ActionTypeTerminate),
		func(x *WorkflowController) { x.Config.Parallelism = 1 },
	)
	defer cancel()

	assert.True(t, controller.processNextItem(ctx))
	assert.True(t, controller.processNextItem(ctx))

	expectNamespacedWorkflow(ctx, controller, "argo", "doomed", func(wf *wfv1.Workflow) {
		assert.Equal(t, wfv1.WorkflowFailed, wf.Status.Phase)
		assert.Equal(t, wfv1.ShutdownStrategyTerminate, wf.Status.Shutdown)
	})
	assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, "d-terminate").Status.Phase)
}

func TestStaleTerminateActionDoesNotBypassParallelism(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// a Terminate pinned to a deleted predecessor of the same name is failed by the drain, so it
	// must not admit the replacement past the parallelism limit
	cancel, controller := newController(ctx,
		wfv1.MustUnmarshalWorkflow(freshWf),
		wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: replaced
  namespace: argo
  uid: new-uid
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: argoproj/argosay:v2
`),
		newTestAction("r-terminate", "replaced", wfv1.ActionTypeTerminate, func(a *wfv1.WorkflowAction) {
			a.Spec.WorkflowRef.UID = "old-uid"
		}),
		func(x *WorkflowController) { x.Config.Parallelism = 1 },
	)
	defer cancel()

	assert.True(t, controller.processNextItem(ctx))
	assert.True(t, controller.processNextItem(ctx))

	expectNamespacedWorkflow(ctx, controller, "argo", "replaced", func(wf *wfv1.Workflow) {
		assert.Equal(t, wfv1.WorkflowPending, wf.Status.Phase)
		assert.Empty(t, wf.Status.Nodes, "a postponed workflow must not start")
	})
	a := getTestAction(t, controller, "r-terminate")
	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Equal(t, wfv1.WorkflowActionReasonWorkflowNotFound, a.Status.Reason)
}

func TestAppliedActionsPrune(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	wf.Status.AppliedActions = []string{"uid-p1"}
	done := newTestAction("p1", "suspend", wfv1.ActionTypeSuspend, func(a *wfv1.WorkflowAction) {
		a.Status = wfv1.WorkflowActionStatus{Phase: wfv1.WorkflowActionSucceeded}
	})
	cancel, controller := newController(ctx, wf, done)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.Empty(t, woc.wf.Status.AppliedActions)
}

func TestGetShutdownStrategyPrefersStatus(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	wf.Spec.Shutdown = wfv1.ShutdownStrategyTerminate
	wf.Status.Shutdown = wfv1.ShutdownStrategyStop
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	assert.Equal(t, wfv1.ShutdownStrategyStop, woc.GetShutdownStrategy())
}

const freshWf = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: fresh
  namespace: argo
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: argoproj/argosay:v2
`

func deprecationCount(t *testing.T) (int64, error) {
	t.Helper()
	ctx := logging.TestContext(t.Context())
	attribs := attribute.NewSet(attribute.String("feature", "workflow spec.suspend"))
	return testExporter.GetInt64CounterValue(ctx, telemetry.InstrumentDeprecatedFeature.Name(), &attribs)
}

func TestStartSuspended(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(freshWf)
	wf.Spec.StartSuspended = new(true)
	cancel, controller := newController(ctx, wf)
	defer cancel()
	deprecation.Initialize(controller.metrics.DeprecatedFeature)

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.True(t, woc.wf.Status.Suspended)
	// mirrored into spec.suspend so older clients can resume it
	require.NotNil(t, woc.wf.Spec.Suspend)
	assert.True(t, *woc.wf.Spec.Suspend)
	assert.Empty(t, woc.wf.Status.Nodes)
	// a controller-made suspension is not a deprecated spec.suspend use
	_, err := deprecationCount(t)
	assert.Error(t, err)
}

func TestStartSuspendedNotReappliedWhilePending(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// A startSuspended workflow parked Pending (e.g. on a synchronization lock) has no
	// StartedAt; after a Resume cleared the suspension, the next reconcile must not re-apply
	// startSuspended, which is honoured only on the reconcile that leaves the Unknown phase.
	wf := wfv1.MustUnmarshalWorkflow(freshWf)
	wf.Spec.StartSuspended = new(true)
	wf.Status.Phase = wfv1.WorkflowPending
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.False(t, woc.wf.Status.Suspended)
	assert.Nil(t, woc.wf.Spec.Suspend)
}

func TestStartSuspendedNotReappliedAfterResumeWhileUnknown(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// PDB creation fails after the startSuspended suspension and a Resume were applied, so the
	// workflow is persisted resumed but still in the Unknown phase. The next reconcile must not
	// suspend it again: the Resume is already recorded, so it would not be replayed.
	wf := wfv1.MustUnmarshalWorkflow(freshWf)
	wf.Spec.StartSuspended = new(true)
	wf.Spec.PodDisruptionBudget = &policyv1.PodDisruptionBudgetSpec{}
	cancel, controller := newController(ctx, wf, newTestAction("r1", "fresh", wfv1.ActionTypeResume))
	defer cancel()
	pdbFails := true
	controller.kubeclientset.(*fake.Clientset).PrependReactor("create", "poddisruptionbudgets", func(k8stesting.Action) (bool, runtime.Object, error) {
		if pdbFails {
			return true, nil, apierr.NewInternalError(fmt.Errorf("pdb create failed"))
		}
		return false, nil, nil
	})

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	require.Equal(t, wfv1.WorkflowUnknown, woc.wf.Status.Phase)
	require.False(t, woc.wf.Status.Suspended)
	require.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, "r1").Status.Phase)

	pdbFails = false
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
	assert.False(t, woc.wf.Status.Suspended)
	assert.False(t, woc.wf.Spec.SuspendRequested())
}

func TestStartSuspendedNotReappliedAfterOldClientResumeWhileUnknown(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// as above, with the resume made by an old client clearing spec.suspend
	wf := wfv1.MustUnmarshalWorkflow(freshWf)
	wf.Spec.StartSuspended = new(true)
	wf.Spec.PodDisruptionBudget = &policyv1.PodDisruptionBudgetSpec{}
	cancel, controller := newController(ctx, wf)
	defer cancel()
	pdbFails := true
	controller.kubeclientset.(*fake.Clientset).PrependReactor("create", "poddisruptionbudgets", func(k8stesting.Action) (bool, runtime.Object, error) {
		if pdbFails {
			return true, nil, apierr.NewInternalError(fmt.Errorf("pdb create failed"))
		}
		return false, nil, nil
	})

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	require.Equal(t, wfv1.WorkflowUnknown, woc.wf.Status.Phase)
	require.True(t, woc.wf.Status.Suspended)

	resumed := woc.wf.DeepCopy()
	resumed.Spec.Suspend = nil
	woc = newWorkflowOperationCtx(ctx, resumed, controller)
	woc.operate(ctx)
	require.Equal(t, wfv1.WorkflowUnknown, woc.wf.Status.Phase)
	require.False(t, woc.wf.Status.Suspended)

	pdbFails = false
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
	assert.False(t, woc.wf.Status.Suspended)
}

func TestCreationTimeSpecSuspendNotCountedAsDeprecated(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// spec.suspend set at creation time ("start suspended") remains supported: it is mirrored
	// into status.suspended without counting on the deprecated_feature metric
	wf := wfv1.MustUnmarshalWorkflow(freshWf)
	wf.Spec.Suspend = new(true)
	cancel, controller := newController(ctx, wf)
	defer cancel()
	deprecation.Initialize(controller.metrics.DeprecatedFeature)

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.True(t, woc.wf.Status.Suspended)
	assert.Empty(t, woc.wf.Status.Nodes)
	_, err := deprecationCount(t)
	assert.Error(t, err)
}

func TestStartSuspendedIgnoredAfterStart(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	wf.Spec.StartSuspended = new(true)
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	// the workflow already started, so flipping startSuspended does nothing
	assert.False(t, woc.wf.Status.Suspended)
	assert.Nil(t, woc.wf.Spec.Suspend)
}

const queuedWf = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: queued
  namespace: argo
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: argoproj/argosay:v2
`

// postponeAndAdmit runs fresh (taking the only parallelism slot) and postpones queued, then
// admits queued, returning queued's persisted state after each step.
func postponeAndAdmit(t *testing.T, objs ...any) (postponed, admitted *wfv1.Workflow) {
	t.Helper()
	ctx := logging.TestContext(t.Context())
	objs = append(objs, wfv1.MustUnmarshalWorkflow(freshWf), func(x *WorkflowController) { x.Config.Parallelism = 1 })
	cancel, controller := newController(ctx, objs...)
	defer cancel()

	assert.True(t, controller.processNextItem(ctx))
	assert.True(t, controller.processNextItem(ctx))
	expectNamespacedWorkflow(ctx, controller, "argo", "queued", func(wf *wfv1.Workflow) {
		postponed = wf
	})
	require.Equal(t, wfv1.WorkflowPending, postponed.Status.Phase)

	woc := newWorkflowOperationCtx(ctx, postponed, controller)
	woc.operate(ctx)
	return postponed, woc.wf
}

func TestPostponedStartSuspendedFromTemplateRef(t *testing.T) {
	// startSuspended set on a WorkflowTemplate is only visible once execWf is resolved, which
	// the parallelism-postponed path must do before it moves the workflow out of Unknown
	tmpl := wfv1.MustUnmarshalWorkflowTemplate(`
apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata:
  name: start-suspended
  namespace: argo
spec:
  startSuspended: true
  entrypoint: main
  templates:
    - name: main
      container:
        image: argoproj/argosay:v2
`)
	wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: queued
  namespace: argo
spec:
  workflowTemplateRef:
    name: start-suspended
`)
	postponed, admitted := postponeAndAdmit(t, tmpl, wf)

	assert.True(t, postponed.Status.Suspended)
	assert.Empty(t, postponed.Status.Nodes)
	assert.True(t, admitted.Status.Suspended)
	assert.Empty(t, admitted.Status.Nodes, "an admitted startSuspended workflow must not start")
}

func TestPostponedStartSuspendedFromDefaults(t *testing.T) {
	postponed, admitted := postponeAndAdmit(t,
		wfv1.MustUnmarshalWorkflow(queuedWf),
		func(x *WorkflowController) {
			x.Config.WorkflowDefaults = &wfv1.Workflow{Spec: wfv1.WorkflowSpec{StartSuspended: new(true)}}
		},
	)

	assert.True(t, postponed.Status.Suspended)
	assert.Empty(t, postponed.Status.Nodes)
	assert.True(t, admitted.Status.Suspended)
	assert.Empty(t, admitted.Status.Nodes, "an admitted startSuspended workflow must not start")
}

func TestStartSuspendedFalseOverridesDefaults(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	defaults := func(x *WorkflowController) {
		x.Config.WorkflowDefaults = &wfv1.Workflow{Spec: wfv1.WorkflowSpec{StartSuspended: new(true)}}
	}

	// the default is merged into, and persisted with, the workflow's spec, which is what lets a
	// retry find and turn it off
	wf := wfv1.MustUnmarshalWorkflow(freshWf)
	cancel, controller := newController(ctx, wf, defaults)
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	assert.True(t, woc.wf.Status.Suspended)
	assert.True(t, woc.wf.Spec.StartSuspendedRequested())

	// an explicit false, as a retry writes, survives the defaults merge
	wf = wfv1.MustUnmarshalWorkflow(freshWf)
	wf.Spec.StartSuspended = new(false)
	cancel2, controller2 := newController(ctx, wf, defaults)
	defer cancel2()
	woc = newWorkflowOperationCtx(ctx, wf, controller2)
	woc.operate(ctx)
	assert.False(t, woc.wf.Status.Suspended)
	assert.NotEmpty(t, woc.wf.Status.Nodes)
}

func TestRetryIgnoresStartSuspendedDefaultAddedLater(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// the workflow ran, and failed, before the operator added startSuspended to workflowDefaults,
	// so neither its spec nor its stored spec carries the field
	wf := wfv1.MustUnmarshalWorkflow(freshWf)
	wf.Status.Phase = wfv1.WorkflowFailed
	wf.Status.Nodes = wfv1.Nodes{"fresh": {ID: "fresh", Name: "fresh", Type: wfv1.NodeTypePod, Phase: wfv1.NodeFailed}}
	retried, _, err := util.FormulateRetryWorkflow(ctx, wf, false, "", nil)
	require.NoError(t, err)

	cancel, controller := newController(ctx, retried, func(x *WorkflowController) {
		x.Config.WorkflowDefaults = &wfv1.Workflow{Spec: wfv1.WorkflowSpec{StartSuspended: new(true)}}
	})
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, retried, controller)
	woc.operate(ctx)

	assert.False(t, woc.wf.Status.Suspended)
	assert.NotEmpty(t, woc.wf.Status.Nodes)
}

func TestRetryAfterStartSuspendedTerminated(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// started suspended, then terminated without ever being resumed
	wf := wfv1.MustUnmarshalWorkflow(freshWf)
	wf.Spec.StartSuspended = new(true)
	cancel, controller := newController(ctx, wf)
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	require.True(t, woc.wf.Status.Suspended)

	woc.wf.Status.Shutdown = wfv1.ShutdownStrategyTerminate
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)
	require.True(t, woc.wf.Status.Fulfilled())

	retried, _, err := util.FormulateRetryWorkflow(ctx, woc.wf, false, "", nil)
	require.NoError(t, err)
	woc = newWorkflowOperationCtx(ctx, retried, controller)
	woc.operate(ctx)

	assert.False(t, woc.wf.Status.Suspended)
	assert.NotEmpty(t, woc.wf.Status.Nodes)
}

func TestResumeGlobalOutputVisibleInSameReconcile(t *testing.T) {
	// a Resume's output parameter with a globalName lands in status.outputs; the pod for the
	// next step, created in the same reconcile, must see it as workflow.outputs.parameters.*
	for name, tt := range map[string]struct {
		resume *wfv1.ResumeAction
		want   string
	}{
		"NodeFieldSelector": {
			resume: &wfv1.ResumeAction{
				NodeFieldSelector: "displayName=approve",
				OutputParameters:  map[string]string{"message": "hello"},
			},
			want: "hello",
		},
		// a Resume without a selector takes the output from the parameter's default
		"WholeWorkflow": {want: "from-default"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: global-out
  namespace: argo
spec:
  entrypoint: main
  templates:
    - name: main
      steps:
        - - name: approve
            template: approve
        - - name: use
            template: use
    - name: approve
      suspend: {}
      outputs:
        parameters:
          - name: message
            globalName: msg
            valueFrom:
              supplied: {}
              default: from-default
    - name: use
      container:
        image: argoproj/argosay:v2
        args: ["{{workflow.outputs.parameters.msg}}"]
`)
			cancel, controller := newController(ctx, wf)
			defer cancel()
			woc := newWorkflowOperationCtx(ctx, wf, controller)
			woc.operate(ctx)
			require.Equal(t, wfv1.NodeRunning, woc.wf.Status.Nodes.FindByDisplayName("approve").Phase)

			resume := newTestAction("r-global", "global-out", wfv1.ActionTypeResume, func(a *wfv1.WorkflowAction) {
				a.Spec.Resume = tt.resume
			})
			cancel2, controller2 := newController(ctx, woc.wf, resume)
			defer cancel2()
			woc = newWorkflowOperationCtx(ctx, woc.wf, controller2)
			woc.operate(ctx)

			require.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller2, "r-global").Status.Phase)
			pods, err := listPods(ctx, woc)
			require.NoError(t, err)
			require.Len(t, pods.Items, 1)
			var args []string
			for _, c := range pods.Items[0].Spec.Containers {
				if c.Name == "main" {
					args = slices.Concat(c.Command, c.Args)
				}
			}
			joined := strings.Join(args, " ")
			assert.Contains(t, joined, tt.want)
			assert.NotContains(t, joined, "{{workflow.outputs.parameters.msg}}")
		})
	}
}

func TestSpecSuspendDeprecationCounted(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// the controller writes spec.suspend and status.suspended together, so a mismatch is a
	// client toggling the deprecated field; the mirror counts it once per toggle
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	wf.Spec.Suspend = new(true)
	cancel, controller := newController(ctx, wf)
	defer cancel()
	deprecation.Initialize(controller.metrics.DeprecatedFeature)

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	val, err := deprecationCount(t)
	require.NoError(t, err)
	assert.Equal(t, int64(1), val)
	assert.True(t, woc.wf.Status.Suspended)

	// mirrored now, so the same suspension episode is not recounted
	woc2 := newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc2.operate(ctx)
	val, err = deprecationCount(t)
	require.NoError(t, err)
	assert.Equal(t, int64(1), val)
}

func TestOldClientResumeMirrors(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// an old client resumes by clearing spec.suspend; the mirror follows it down so the
	// workflow actually resumes, without counting deprecated use
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	wf.Status.Suspended = true
	cancel, controller := newController(ctx, wf)
	defer cancel()
	deprecation.Initialize(controller.metrics.DeprecatedFeature)

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.False(t, woc.wf.Status.Suspended)
	_, err := deprecationCount(t)
	assert.Error(t, err)
}

func TestSpecShutdownDeprecationMetric(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	wf.Spec.Shutdown = wfv1.ShutdownStrategyStop
	cancel, controller := newController(ctx, wf)
	defer cancel()
	deprecation.Initialize(controller.metrics.DeprecatedFeature)

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	// counted once for each reconcile of the incomplete workflow
	attribs := attribute.NewSet(attribute.String("feature", "workflow spec.shutdown"))
	val, err := testExporter.GetInt64CounterValue(ctx, telemetry.InstrumentDeprecatedFeature.Name(), &attribs)
	require.NoError(t, err)
	assert.Equal(t, int64(1), val)

	// The stop completed the workflow. A completed workflow is still reconciled while it waits
	// for artifact GC, and nothing is using the deprecated field then.
	expectNamespacedWorkflow(ctx, controller, "argo", "suspend", func(stored *wfv1.Workflow) {
		require.True(t, stored.Status.Fulfilled())
		woc = newWorkflowOperationCtx(ctx, stored, controller)
		woc.operate(ctx)
	})
	val, err = testExporter.GetInt64CounterValue(ctx, telemetry.InstrumentDeprecatedFeature.Name(), &attribs)
	require.NoError(t, err)
	assert.Equal(t, int64(1), val)
}

func TestCompletedWorkflowSuspensionNotMirrored(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// a workflow that completed before status.suspended existed, with spec.suspend still set
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	wf.Spec.Suspend = new(true)
	wf.Labels[common.LabelKeyCompleted] = "true"
	wf.Status.Phase = wfv1.WorkflowFailed
	cancel, controller := newController(ctx, wf)
	defer cancel()
	deprecation.Initialize(controller.metrics.DeprecatedFeature)

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.False(t, woc.wf.Status.Suspended, "a completed workflow must be left as it is")
	_, err := deprecationCount(t)
	require.Error(t, err, "nothing used spec.suspend")
}

func TestActionShutdownNotCountedAsDeprecated(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	cancel, controller := newController(ctx, wf, newTestAction("d1", "suspend", wfv1.ActionTypeTerminate))
	defer cancel()
	deprecation.Initialize(controller.metrics.DeprecatedFeature)

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	// shutdown arrived via a WorkflowAction (status.shutdown), so the deprecated
	// spec.shutdown path must not be counted
	attribs := attribute.NewSet(attribute.String("feature", "workflow spec.shutdown"))
	_, err := testExporter.GetInt64CounterValue(ctx, telemetry.InstrumentDeprecatedFeature.Name(), &attribs)
	assert.Error(t, err)
}

func TestWorkflowActionGC(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	completed := metav1.Time{Time: time.Now().Add(-time.Minute)}
	done := newTestAction("gc-me", "gone-wf", wfv1.ActionTypeTerminate, func(a *wfv1.WorkflowAction) {
		a.Status = wfv1.WorkflowActionStatus{Phase: wfv1.WorkflowActionSucceeded, CompletionTime: &completed}
	})
	cancel, wfc := newController(ctx, done, func(wfc *WorkflowController) {
		wfc.Config.WorkflowActionTTLSeconds = ptr.To[int64](0)
	})
	defer cancel()

	// The binder routes terminal actions to the GC queue.
	assert.True(t, wfc.processNextActionItem(ctx))
	// TTL 0 and completion in the past: eligible immediately.
	assert.True(t, wfc.processNextActionGCItem(ctx))

	_, err := wfc.wfclientset.ArgoprojV1alpha1().WorkflowActions("argo").Get(ctx, "gc-me", metav1.GetOptions{})
	assert.True(t, apierr.IsNotFound(err))
}

func TestWorkflowActionGCWaitsForTTL(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	completed := metav1.Now()
	done := newTestAction("keep-me", "gone-wf", wfv1.ActionTypeTerminate, func(a *wfv1.WorkflowAction) {
		a.Status = wfv1.WorkflowActionStatus{Phase: wfv1.WorkflowActionSucceeded, CompletionTime: &completed}
	})
	cancel, wfc := newController(ctx, done, func(wfc *WorkflowController) {
		wfc.Config.WorkflowActionTTLSeconds = ptr.To[int64](3600)
	})
	defer cancel()

	remaining := wfc.actionTTLRemaining(done)
	assert.Greater(t, remaining, 59*time.Minute)
	assert.LessOrEqual(t, remaining, time.Hour)

	// the GC worker re-schedules an action whose TTL has not expired instead of deleting it
	wfc.wfActionGCQueue.Add("argo/keep-me")
	assert.True(t, wfc.processNextActionGCItem(ctx))
	_, err := wfc.wfclientset.ArgoprojV1alpha1().WorkflowActions("argo").Get(ctx, "keep-me", metav1.GetOptions{})
	require.NoError(t, err)
}

func TestRecordActionOutcomeSkipsReplacement(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// The evaluated action was deleted and recreated under the same name before its outcome was
	// written: the replacement must stay Pending for its own evaluation.
	replacement := newTestAction("same-name", "suspend", wfv1.ActionTypeResume, func(a *wfv1.WorkflowAction) {
		a.UID = "uid-replacement"
	})
	cancel, wfc := newController(ctx, replacement)
	defer cancel()

	evaluated := newTestAction("same-name", "suspend", wfv1.ActionTypeSuspend)
	wfc.recordActionOutcome(ctx, evaluated, wfv1.WorkflowActionSucceeded, "", "", nil)

	a := getTestAction(t, wfc, "same-name")
	assert.Equal(t, types.UID("uid-replacement"), a.UID)
	assert.Empty(t, a.Status.Phase)
}

// enforceActionDeleteUIDPrecondition makes the fake clientset honour a delete's UID precondition,
// as the API server does; the fake object tracker ignores preconditions.
func enforceActionDeleteUIDPrecondition(wfc *WorkflowController) {
	client := wfc.wfclientset.(*fakewfclientset.Clientset)
	client.PrependReactor("delete", workflow.WorkflowActionPlural, func(action k8stesting.Action) (bool, runtime.Object, error) {
		del := action.(k8stesting.DeleteAction)
		p := del.GetDeleteOptions().Preconditions
		if p == nil || p.UID == nil {
			return false, nil, nil
		}
		// a missing object falls through to the default reactor, which reports it NotFound
		if live, err := client.Tracker().Get(del.GetResource(), del.GetNamespace(), del.GetName()); err == nil {
			if uid := live.(metav1.Object).GetUID(); uid != *p.UID {
				return true, nil, apierr.NewConflict(del.GetResource().GroupResource(), del.GetName(),
					fmt.Errorf("precondition failed: UID in precondition: %v, UID in object meta: %v", *p.UID, uid))
			}
		}
		return false, nil, nil
	})
}

func TestWorkflowActionGCSparesReplacement(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	completed := metav1.Time{Time: time.Now().Add(-time.Minute)}
	expired := newTestAction("reused", "gone-wf", wfv1.ActionTypeTerminate, func(a *wfv1.WorkflowAction) {
		a.Status = wfv1.WorkflowActionStatus{Phase: wfv1.WorkflowActionSucceeded, CompletionTime: &completed}
	})
	replacement := newTestAction("reused", "gone-wf", wfv1.ActionTypeTerminate, func(a *wfv1.WorkflowAction) {
		a.UID = "uid-replacement"
	})
	cancel, wfc := newController(ctx, replacement, func(wfc *WorkflowController) {
		wfc.Config.WorkflowActionTTLSeconds = ptr.To[int64](0)
	})
	defer cancel()
	enforceActionDeleteUIDPrecondition(wfc)
	// the informer still holds the expired action that the API server has since replaced
	require.NoError(t, wfc.wfActionInformer.GetStore().Update(expired))

	wfc.wfActionGCQueue.Add("argo/reused")
	assert.True(t, wfc.processNextActionGCItem(ctx))

	a := getTestAction(t, wfc, "reused")
	assert.Equal(t, types.UID("uid-replacement"), a.UID)
	assert.Equal(t, 0, wfc.wfActionGCQueue.NumRequeues("argo/reused"))
}

func TestWorkflowActionGCRetriesTransientDeleteError(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	completed := metav1.Time{Time: time.Now().Add(-time.Minute)}
	done := newTestAction("gc-retry", "gone-wf", wfv1.ActionTypeTerminate, func(a *wfv1.WorkflowAction) {
		a.Status = wfv1.WorkflowActionStatus{Phase: wfv1.WorkflowActionSucceeded, CompletionTime: &completed}
	})
	cancel, wfc := newController(ctx, done, func(wfc *WorkflowController) {
		wfc.Config.WorkflowActionTTLSeconds = ptr.To[int64](0)
	})
	defer cancel()
	failures := 1
	wfc.wfclientset.(*fakewfclientset.Clientset).PrependReactor("delete", workflow.WorkflowActionPlural, func(k8stesting.Action) (bool, runtime.Object, error) {
		if failures > 0 {
			failures--
			return true, nil, apierr.NewServiceUnavailable("etcd leader changed")
		}
		return false, nil, nil
	})

	wfc.wfActionGCQueue.Add("argo/gc-retry")
	assert.True(t, wfc.processNextActionGCItem(ctx))
	require.Equal(t, 1, wfc.wfActionGCQueue.NumRequeues("argo/gc-retry"), "a transient delete failure is retried")

	assert.True(t, wfc.processNextActionGCItem(ctx))
	_, err := wfc.wfclientset.ArgoprojV1alpha1().WorkflowActions("argo").Get(ctx, "gc-retry", metav1.GetOptions{})
	assert.True(t, apierr.IsNotFound(err))
	assert.Equal(t, 0, wfc.wfActionGCQueue.NumRequeues("argo/gc-retry"))
}

func newSetAction(name string, set *wfv1.SetAction) *wfv1.WorkflowAction {
	return newTestAction(name, "suspend", wfv1.ActionTypeSet, func(a *wfv1.WorkflowAction) {
		a.Labels = map[string]string{"workflows.argoproj.io/action": "Set"}
		a.Spec.Set = set
	})
}

func TestActionReconciliationSet(t *testing.T) {
	for _, phase := range []wfv1.NodePhase{wfv1.NodeSucceeded, wfv1.NodeFailed, wfv1.NodeError} {
		t.Run(string(phase), func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
			cancel, controller := newController(ctx, wf, newSetAction("set1", &wfv1.SetAction{
				NodeFieldSelector: "displayName=approve",
				Phase:             phase,
				Message:           "set it",
			}))
			defer cancel()

			woc := newWorkflowOperationCtx(ctx, wf, controller)
			woc.operate(ctx)

			node := woc.wf.Status.Nodes.FindByDisplayName("approve")
			assert.Equal(t, phase, node.Phase)
			assert.Equal(t, "set it", node.Message, "a Set's message is used verbatim")
			assert.False(t, node.FinishedAt.IsZero())
			assert.Equal(t, wfv1.ShutdownStrategyNone, woc.wf.Status.Shutdown)
			assert.Contains(t, woc.wf.Status.AppliedActions, "uid-set1")
			assert.Equal(t, "Set", woc.wf.Labels["workflows.argoproj.io/action"])
			assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, "set1").Status.Phase)
		})
	}
}

func TestActionReconciliationSetMessageKeepsNodeSuspended(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	cancel, controller := newController(ctx, wf, newSetAction("set1", &wfv1.SetAction{
		NodeFieldSelector: "displayName=approve",
		Message:           "Test message",
	}))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	require.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, "set1").Status.Phase)
	node := woc.wf.Status.Nodes.FindByDisplayName("approve")
	assert.Equal(t, wfv1.NodeRunning, node.Phase, "a Set without a phase leaves the node suspended")
	assert.Equal(t, "Test message", node.Message)

	// a later Resume appends to the message the Set left
	cancel2, controller2 := newController(ctx, woc.wf, newTestAction("r1", "suspend", wfv1.ActionTypeResume))
	defer cancel2()
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller2)
	woc.operate(ctx)

	node = woc.wf.Status.Nodes.FindByDisplayName("approve")
	assert.Equal(t, wfv1.NodeSucceeded, node.Phase)
	assert.True(t, strings.HasPrefix(node.Message, "Test message; Resumed by WorkflowAction r1"), node.Message)
}

func TestActionReconciliationSetOutputs(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	withSuppliedOutput(wf, "approved-global")
	cancel, controller := newController(ctx, wf, newSetAction("set1", &wfv1.SetAction{
		NodeFieldSelector: "displayName=approve",
		OutputParameters:  map[string]string{"approved": "true"},
	}))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	require.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, "set1").Status.Phase)
	node := woc.wf.Status.Nodes.FindByDisplayName("approve")
	assert.Equal(t, wfv1.NodeRunning, node.Phase)
	require.NotNil(t, node.Outputs.Parameters[0].Value)
	assert.Equal(t, "true", node.Outputs.Parameters[0].Value.String())
	assert.Nil(t, node.Outputs.Parameters[0].ValueFrom)
	require.NotNil(t, woc.wf.Status.Outputs)
	require.Len(t, woc.wf.Status.Outputs.Parameters, 1)
	assert.Equal(t, "approved-global", woc.wf.Status.Outputs.Parameters[0].Name)
	assert.Equal(t, "true", woc.wf.Status.Outputs.Parameters[0].Value.String())
}

// The outputs of a node that an action completes are exported as it is applied, so that they don't
// replace what a later action in the same reconcile exports under the same global name.
func TestActionReconciliationGlobalOutputsInActionOrder(t *testing.T) {
	const selectA, selectB = "displayName=a", "displayName=b"
	first, second := map[string]string{"p": "first"}, map[string]string{"p": "second"}
	for name, completeA := range map[string]func(*wfv1.WorkflowAction){
		"Set": func(a *wfv1.WorkflowAction) {
			a.Spec.Action = wfv1.ActionTypeSet
			a.Spec.Set = &wfv1.SetAction{NodeFieldSelector: selectA, Phase: wfv1.NodeSucceeded, OutputParameters: first}
		},
		"Resume": func(a *wfv1.WorkflowAction) {
			a.Spec.Action = wfv1.ActionTypeResume
			a.Spec.Resume = &wfv1.ResumeAction{NodeFieldSelector: selectA, OutputParameters: first}
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: global-order
  namespace: argo
spec:
  entrypoint: main
  templates:
    - name: main
      steps:
        - - {name: a, template: approve}
          - {name: b, template: approve}
    - name: approve
      suspend: {}
      outputs:
        parameters:
          - {name: p, globalName: g, valueFrom: {supplied: {}}}
          - {name: unset, globalName: unset-g, valueFrom: {supplied: {}, default: none}}
`)
			cancel, controller := newController(ctx, wf)
			defer cancel()
			woc := newWorkflowOperationCtx(ctx, wf, controller)
			woc.operate(ctx)

			older := newTestAction("older", "global-order", wfv1.ActionTypeSet, completeA)
			newer := newTestAction("newer", "global-order", wfv1.ActionTypeSet, func(a *wfv1.WorkflowAction) {
				a.CreationTimestamp = metav1.Now()
				a.Spec.Set = &wfv1.SetAction{NodeFieldSelector: selectB, OutputParameters: second}
			})
			cancel2, controller2 := newController(ctx, woc.wf, older, newer)
			defer cancel2()
			woc = newWorkflowOperationCtx(ctx, woc.wf, controller2)
			woc.operate(ctx)

			require.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller2, "older").Status.Phase, getTestAction(t, controller2, "older").Status.Message)
			require.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller2, "newer").Status.Phase, getTestAction(t, controller2, "newer").Status.Message)
			require.Equal(t, wfv1.NodeSucceeded, woc.wf.Status.Nodes.FindByDisplayName("a").Phase)
			require.Equal(t, wfv1.NodeRunning, woc.wf.Status.Nodes.FindByDisplayName("b").Phase)
			got := map[string]string{}
			for _, p := range woc.wf.Status.Outputs.Parameters {
				got[p.Name] = p.GetValue()
			}
			assert.Equal(t, map[string]string{"g": "second", "unset-g": ""}, got)
		})
	}
}

// An action that completes several nodes exporting the same globalName must pick the same one every
// time, though it visits them in random order: the last by name, as they all finish together.
func TestActionReconciliationGlobalOutputsOfNodesCompletedTogether(t *testing.T) {
	const selector = "templateName=approve"
	for name, completeAll := range map[string]func(*wfv1.WorkflowAction){
		"ResumeWorkflow": func(a *wfv1.WorkflowAction) {
			a.Spec.Action = wfv1.ActionTypeResume
		},
		"ResumeNodes": func(a *wfv1.WorkflowAction) {
			a.Spec.Action = wfv1.ActionTypeResume
			a.Spec.Resume = &wfv1.ResumeAction{NodeFieldSelector: selector}
		},
		"Set": func(a *wfv1.WorkflowAction) {
			a.Spec.Action = wfv1.ActionTypeSet
			a.Spec.Set = &wfv1.SetAction{NodeFieldSelector: selector, Phase: wfv1.NodeSucceeded}
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: global-together
  namespace: argo
spec:
  entrypoint: main
  templates:
    - name: main
      steps:
        - - {name: a, template: approve, withSequence: {count: "10"}}
    - name: approve
      suspend: {}
      outputs:
        parameters:
          - {name: p, globalName: g, valueFrom: {supplied: {}}}
`)
			cancel, controller := newController(ctx, wf)
			defer cancel()
			woc := newWorkflowOperationCtx(ctx, wf, controller)
			woc.operate(ctx)

			// supply each node its own value, as an earlier Set without a phase would
			supplied := 0
			for id, node := range woc.wf.Status.Nodes {
				if node.Type == wfv1.NodeTypeSuspend {
					node.Outputs.Parameters[0].Value = wfv1.AnyStringPtr(node.DisplayName)
					node.Outputs.Parameters[0].ValueFrom = nil
					woc.wf.Status.Nodes.Set(ctx, id, node)
					supplied++
				}
			}
			require.Equal(t, 10, supplied)

			cancel2, controller2 := newController(ctx, woc.wf, newTestAction("all", "global-together", wfv1.ActionTypeSet, completeAll))
			defer cancel2()
			woc = newWorkflowOperationCtx(ctx, woc.wf, controller2)
			woc.operate(ctx)

			status := getTestAction(t, controller2, "all").Status
			require.Equal(t, wfv1.WorkflowActionSucceeded, status.Phase, status.Message)
			require.Len(t, woc.wf.Status.Outputs.Parameters, 1)
			assert.Equal(t, "a(9:9)", woc.wf.Status.Outputs.Parameters[0].GetValue())
		})
	}
}

func TestActionReconciliationSetInvalid(t *testing.T) {
	// The fake clientset runs no CRD validation, as a client that bypasses admission would not
	// either: the controller must reject what the rules would, rather than apply it. The rules
	// themselves are tested on util.ValidateSetAction.
	for name, tt := range map[string]struct {
		set     *wfv1.SetAction
		wantMsg string
	}{
		"NoParameters": {wantMsg: "action: Set requires set parameters"},
		// an empty selector would otherwise match every suspend node
		"NoSelector":     {set: &wfv1.SetAction{Phase: wfv1.NodeSucceeded}, wantMsg: "use a node field selector"},
		"NoMatchingNode": {set: &wfv1.SetAction{NodeFieldSelector: "displayName=nonexistent", Phase: wfv1.NodeSucceeded}, wantMsg: "no suspend nodes matching"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
			cancel, controller := newController(ctx, wf, newSetAction("bad", tt.set))
			defer cancel()

			woc := newWorkflowOperationCtx(ctx, wf, controller)
			woc.operate(ctx)

			assert.Empty(t, woc.wf.Status.AppliedActions)
			assert.Equal(t, wfv1.NodeRunning, woc.wf.Status.Nodes.FindByDisplayName("approve").Phase)
			a := getTestAction(t, controller, "bad")
			assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
			assert.Equal(t, wfv1.WorkflowActionReasonInvalidAction, a.Status.Reason)
			assert.Contains(t, a.Status.Message, tt.wantMsg)
		})
	}
}

// An action recorded in a workflow's appliedActions took effect on that workflow, whatever UID it
// names, so it is neither failed for the mismatch nor applied again.
func TestAppliedActionSucceedsDespiteUIDMismatch(t *testing.T) {
	setup := func(t *testing.T) (context.Context, *WorkflowController, *wfv1.Workflow) {
		t.Helper()
		ctx := logging.TestContext(t.Context())
		wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
		wf.UID = "new-uid"
		wf.Status.AppliedActions = []string{"uid-x"}
		cancel, wfc := newController(ctx, wf, newTestAction("x", "suspend", wfv1.ActionTypeTerminate, func(a *wfv1.WorkflowAction) {
			a.Spec.WorkflowRef.UID = "old-uid"
		}))
		t.Cleanup(cancel)
		return ctx, wfc, wf
	}
	t.Run("Binder", func(t *testing.T) {
		ctx, wfc, _ := setup(t)
		require.True(t, wfc.processNextActionItem(ctx))
		assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, wfc, "x").Status.Phase)
	})
	t.Run("Drain", func(t *testing.T) {
		ctx, wfc, wf := setup(t)
		woc := newWorkflowOperationCtx(ctx, wf, wfc)
		woc.operate(ctx)
		assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, wfc, "x").Status.Phase)
		assert.Empty(t, woc.wf.Status.Shutdown, "the action is not applied again")
	})
	t.Run("Settle", func(t *testing.T) {
		ctx, wfc, wf := setup(t)
		un, err := util.ToUnstructured(wf)
		require.NoError(t, err)
		wfc.settlePendingActions(ctx, un, wfv1.WorkflowActionReasonWorkflowNotFound)
		assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, wfc, "x").Status.Phase)
	})
}
