package gccontroller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	fcache "k8s.io/client-go/tools/cache/testing"
	"k8s.io/client-go/util/workqueue"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	testutil "github.com/argoproj/argo-workflows/v4/test/util"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/telemetry"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/metrics"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
)

func newTTLController(t *testing.T) *Controller {
	t.Helper()
	clock := testingclock.NewFakeClock(time.Now())
	wfclientset := fakewfclientset.NewClientset()
	wfInformer := cache.NewSharedIndexInformer(nil, nil, 0, nil)
	ctx := logging.TestContext(t.Context())
	gcMetrics, err := metrics.New(ctx, telemetry.TestScopeName, telemetry.TestScopeName, &telemetry.MetricsConfig{}, metrics.Callbacks{})
	require.NoError(t, err)
	return &Controller{
		wfclientset: wfclientset,
		wfInformer:  wfInformer,
		clock:       clock,
		workqueue:   workqueue.NewTypedDelayingQueueWithConfig[string](workqueue.TypedDelayingQueueConfig[string]{}),
		metrics:     gcMetrics,
		log:         logging.RequireLoggerFromContext(ctx),
	}
}

func enqueueWF(ctx context.Context, controller *Controller, un *unstructured.Unstructured) {
	controller.enqueueWF(ctx, un)
	time.Sleep(100*time.Millisecond + time.Second)
}

func TestEnqueueWF(t *testing.T) {
	var err error
	var un *unstructured.Unstructured

	controller := newTTLController(t)
	ctx := logging.TestContext(t.Context())

	// Veirfy we do not enqueue if not completed
	wf := wfv1.MustUnmarshalWorkflow("@testdata/completed-workflow.yaml")
	un, err = util.ToUnstructured(wf)
	require.NoError(t, err)
	enqueueWF(ctx, controller, un)
	assert.Equal(t, 0, controller.workqueue.Len())
}

func TestTTLStrategySucceeded(t *testing.T) {
	var err error
	var un *unstructured.Unstructured
	var ten int32 = 10

	controller := newTTLController(t)
	ctx := logging.TestContext(t.Context())

	// Veirfy we do not enqueue if not completed
	wf := wfv1.MustUnmarshalWorkflow("@testdata/succeeded-workflow.yaml")
	wf.Spec.TTLStrategy = &wfv1.TTLStrategy{SecondsAfterSuccess: &ten}
	wf.Status.FinishedAt = metav1.Time{Time: controller.clock.Now().Add(-5 * time.Second)}
	un, err = util.ToUnstructured(wf)
	require.NoError(t, err)
	enqueueWF(ctx, controller, un)
	assert.Equal(t, 0, controller.workqueue.Len())

	wf1 := wfv1.MustUnmarshalWorkflow("@testdata/succeeded-workflow.yaml")
	wf1.Spec.TTLStrategy = &wfv1.TTLStrategy{SecondsAfterSuccess: &ten}
	wf1.Status.FinishedAt = metav1.Time{Time: controller.clock.Now().Add(-11 * time.Second)}
	un, err = util.ToUnstructured(wf1)
	require.NoError(t, err)
	enqueueWF(ctx, controller, un)
	assert.Equal(t, 1, controller.workqueue.Len())

	wf2 := wfv1.MustUnmarshalWorkflow("@testdata/workflow-template-ref-ttl-in-template.yaml")
	wf2.Status.FinishedAt = metav1.Time{Time: controller.clock.Now().Add(-11 * time.Second)}
	un, err = util.ToUnstructured(wf2)
	require.NoError(t, err)

	_, err = controller.wfclientset.ArgoprojV1alpha1().Workflows("default").Create(ctx, wf2, metav1.CreateOptions{})
	require.NoError(t, err)
	enqueueWF(ctx, controller, un)
	controller.processNextWorkItem(ctx)
	assert.Equal(t, 1, controller.workqueue.Len())

	wf3 := wfv1.MustUnmarshalWorkflow("@testdata/workflow-template-ref-ttl-in-workflow.yaml")
	wf3.Status.FinishedAt = metav1.Time{Time: controller.clock.Now().Add(-11 * time.Second)}
	un, err = util.ToUnstructured(wf3)
	require.NoError(t, err)

	_, err = controller.wfclientset.ArgoprojV1alpha1().Workflows("default").Create(ctx, wf3, metav1.CreateOptions{})
	require.NoError(t, err)
	enqueueWF(ctx, controller, un)
	controller.processNextWorkItem(ctx)
	assert.Equal(t, 1, controller.workqueue.Len())
}

func TestTTLStrategyFailed(t *testing.T) {
	var err error
	var un *unstructured.Unstructured
	var ten int32 = 10

	controller := newTTLController(t)
	ctx := logging.TestContext(t.Context())

	// Veirfy we do not enqueue if not completed
	wf := wfv1.MustUnmarshalWorkflow("@testdata/failed-workflow.yaml")
	wf.Spec.TTLStrategy = &wfv1.TTLStrategy{SecondsAfterFailure: &ten}
	wf.Status.FinishedAt = metav1.Time{Time: controller.clock.Now().Add(-5 * time.Second)}
	un, err = util.ToUnstructured(wf)
	require.NoError(t, err)
	enqueueWF(ctx, controller, un)
	assert.Equal(t, 0, controller.workqueue.Len())

	wf1 := wfv1.MustUnmarshalWorkflow("@testdata/failed-workflow.yaml")
	wf1.Spec.TTLStrategy = &wfv1.TTLStrategy{SecondsAfterFailure: &ten}
	wf1.Status.FinishedAt = metav1.Time{Time: controller.clock.Now().Add(-11 * time.Second)}
	un, err = util.ToUnstructured(wf1)
	require.NoError(t, err)
	enqueueWF(ctx, controller, un)
	assert.Equal(t, 1, controller.workqueue.Len())
}

func TestNoTTLStrategyFailed(t *testing.T) {
	var err error
	var un *unstructured.Unstructured
	controller := newTTLController(t)
	ctx := logging.TestContext(t.Context())

	// Veirfy we do not enqueue if not completed
	wf := wfv1.MustUnmarshalWorkflow("@testdata/failed-workflow.yaml")
	wf.Status.FinishedAt = metav1.Time{Time: controller.clock.Now().Add(-5 * time.Second)}
	un, err = util.ToUnstructured(wf)
	require.NoError(t, err)
	enqueueWF(ctx, controller, un)
	assert.Equal(t, 0, controller.workqueue.Len())

	wf1 := wfv1.MustUnmarshalWorkflow("@testdata/failed-workflow.yaml")
	wf1.Status.FinishedAt = metav1.Time{Time: controller.clock.Now().Add(-11 * time.Second)}
	un, err = util.ToUnstructured(wf1)
	require.NoError(t, err)
	enqueueWF(ctx, controller, un)
	assert.Equal(t, 0, controller.workqueue.Len())
}

func TestTTLStrategyFromUnstructured(t *testing.T) {
	var err error
	var un *unstructured.Unstructured
	var five int32 = 5

	controller3 := newTTLController(t)
	ctx := logging.TestContext(t.Context())
	wf3 := wfv1.MustUnmarshalWorkflow("@testdata/failed-workflow.yaml")
	ttlstrategy3 := wfv1.TTLStrategy{SecondsAfterSuccess: &five}
	wf3.Spec.TTLStrategy = &ttlstrategy3
	wf3.Status.FinishedAt = metav1.Time{Time: controller3.clock.Now().Add(-6 * time.Second)}
	un, err = util.ToUnstructured(wf3)
	t.Log(wf3.Spec.TTLStrategy)
	require.NoError(t, err)
	enqueueWF(ctx, controller3, un)
	assert.Equal(t, 0, controller3.workqueue.Len())
}

func TestTTLlExpired(t *testing.T) {
	controller := newTTLController(t)
	var ten int32 = 10

	wf := wfv1.MustUnmarshalWorkflow("@testdata/failed-workflow.yaml")
	wf.Spec.TTLStrategy = &wfv1.TTLStrategy{SecondsAfterFailure: &ten}
	wf.Status.FinishedAt = metav1.Time{Time: controller.clock.Now().Add(-11 * time.Second)}
	assert.True(t, wf.Status.Failed())
	now := controller.clock.Now()
	assert.True(t, now.After(wf.Status.FinishedAt.Add(time.Second*time.Duration(*wf.Spec.TTLStrategy.SecondsAfterFailure))))
	assert.True(t, wf.Status.Failed() && wf.Spec.TTLStrategy.SecondsAfterFailure != nil)
	expiresIn, ok := controller.expiresIn(wf)
	assert.True(t, ok)
	assert.LessOrEqual(t, int(expiresIn), 0)

	wf1 := wfv1.MustUnmarshalWorkflow("@testdata/failed-workflow.yaml")
	wf1.Spec.TTLStrategy = &wfv1.TTLStrategy{SecondsAfterFailure: &ten}
	wf1.Status.FinishedAt = metav1.Time{Time: controller.clock.Now().Add(-5 * time.Second)}
	expiresIn, ok = controller.expiresIn(wf1)
	assert.True(t, ok)
	assert.GreaterOrEqual(t, int(expiresIn), 0)

	wf2 := wfv1.MustUnmarshalWorkflow("@testdata/failed-workflow.yaml")
	wf2.Spec.TTLStrategy = &wfv1.TTLStrategy{SecondsAfterFailure: &ten}
	wf2.Status.FinishedAt = metav1.Time{Time: controller.clock.Now().Add(-11 * time.Second)}
	expiresIn, ok = controller.expiresIn(wf2)
	assert.True(t, ok)
	assert.LessOrEqual(t, int(expiresIn), 0)

	wf3 := wfv1.MustUnmarshalWorkflow("@testdata/failed-workflow.yaml")
	wf3.Spec.TTLStrategy = &wfv1.TTLStrategy{SecondsAfterCompletion: &ten}
	wf3.Status.FinishedAt = metav1.Time{Time: controller.clock.Now().Add(-5 * time.Second)}
	expiresIn, ok = controller.expiresIn(wf3)
	assert.True(t, ok)
	assert.GreaterOrEqual(t, int(expiresIn), 0)

	wf4 := wfv1.MustUnmarshalWorkflow("@testdata/failed-workflow.yaml")
	wf4.Spec.TTLStrategy = &wfv1.TTLStrategy{SecondsAfterCompletion: &ten}
	wf4.Status.FinishedAt = metav1.Time{Time: controller.clock.Now().Add(-11 * time.Second)}
	expiresIn, ok = controller.expiresIn(wf4)
	assert.True(t, ok)
	assert.LessOrEqual(t, int(expiresIn), 0)

	wf5 := wfv1.MustUnmarshalWorkflow("@testdata/succeeded-workflow.yaml")
	wf5.Spec.TTLStrategy = &wfv1.TTLStrategy{SecondsAfterSuccess: &ten}
	wf5.Status.FinishedAt = metav1.Time{Time: controller.clock.Now().Add(-5 * time.Second)}
	expiresIn, ok = controller.expiresIn(wf5)
	assert.True(t, ok)
	assert.GreaterOrEqual(t, int(expiresIn), 0)

	wf6 := wfv1.MustUnmarshalWorkflow("@testdata/succeeded-workflow.yaml")
	wf6.Spec.TTLStrategy = &wfv1.TTLStrategy{SecondsAfterSuccess: &ten}
	wf6.Status.FinishedAt = metav1.Time{Time: controller.clock.Now().Add(-11 * time.Second)}
	expiresIn, ok = controller.expiresIn(wf6)
	assert.True(t, ok)
	assert.LessOrEqual(t, int(expiresIn), 0)
}

func TestGetTTLStrategy(t *testing.T) {
	var ten int32 = 10

	t.Run("TTLFromWorkflow", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow("@testdata/succeeded-workflow.yaml")
		wf.Spec.TTLStrategy = &wfv1.TTLStrategy{
			SecondsAfterCompletion: &ten,
		}
		ttl := wf.GetTTLStrategy()
		assert.NotNil(t, ttl)
		assert.Equal(t, ten, *ttl.SecondsAfterCompletion)
	})

	t.Run("TTLInWfwithWorkflowTemplate", func(t *testing.T) {
		wf1 := wfv1.MustUnmarshalWorkflow("@testdata/workflow-template-ref-ttl-in-workflow.yaml")
		ttl := wf1.GetTTLStrategy()
		assert.NotNil(t, ttl)
		assert.Equal(t, ten, *ttl.SecondsAfterCompletion)

		wf1.Spec.TTLStrategy = nil
		wf1.Status.StoredWorkflowSpec.TTLStrategy = nil
		ttl = wf1.GetTTLStrategy()
		assert.Nil(t, ttl)
	})
}

// A Retry that waits leaves the workflow completed until it is applied.
func TestDeleteWorkflowWithPendingRetry(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	controller := newTTLController(t)
	wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: failed
  namespace: argo
  labels:
    workflows.argoproj.io/completed: "true"
status:
  phase: Failed
`)
	_, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	un, err := util.ToUnstructured(wf)
	require.NoError(t, err)
	require.NoError(t, controller.wfInformer.GetStore().Add(un))
	key := wf.Namespace + "/" + wf.Name
	retryPending := true
	controller.retryPending = func(k string) bool { return k == key && retryPending }

	require.NoError(t, controller.deleteWorkflow(ctx, key))
	_, err = controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err, "kept for its retry")

	// the retry failed, so the workflow is still completed
	retryPending = false
	require.NoError(t, controller.deleteWorkflow(ctx, key))
	_, err = controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	assert.True(t, apierr.IsNotFound(err))
}

// The informer can still hold the completed copy of a workflow that a Retry has reset since.
func TestDeleteWorkflowChangedSinceTheInformer(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	controller := newTTLController(t)
	wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: failed
  namespace: argo
  uid: failed-uid
  resourceVersion: "5"
  labels:
    workflows.argoproj.io/completed: "true"
status:
  phase: Failed
`)
	un, err := util.ToUnstructured(wf)
	require.NoError(t, err)
	require.NoError(t, controller.wfInformer.GetStore().Add(un))
	var got *metav1.Preconditions
	controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("delete", "workflows", func(action k8stesting.Action) (bool, runtime.Object, error) {
		got = action.(k8stesting.DeleteAction).GetDeleteOptions().Preconditions
		return true, nil, apierr.NewConflict(schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}, wf.Name, errors.New("the ResourceVersion in the precondition does not match"))
	})

	require.NoError(t, controller.deleteWorkflow(ctx, wf.Namespace+"/"+wf.Name))

	require.NotNil(t, got)
	assert.Equal(t, wf.UID, *got.UID)
	assert.Equal(t, "5", *got.ResourceVersion)
	assert.Eventually(t, func() bool { return controller.workqueue.Len() == 1 }, 5*time.Second, 10*time.Millisecond, "looked at again")
}

// A workflow which something else deleted, or which was retried, must not use up the retention limit.
func TestRetentionCountsOnlyCompletedWorkflows(t *testing.T) {
	completed := func(name string, age time.Duration) *unstructured.Unstructured {
		un := testutil.MustUnmarshalUnstructured("@testdata/succeeded-workflow.yaml")
		un.SetName(name)
		un.SetCreationTimestamp(metav1.NewTime(time.Now().Add(-age)))
		return un
	}
	tests := map[string]func(source *fcache.FakeControllerSource, un *unstructured.Unstructured){
		"Deleted": func(source *fcache.FakeControllerSource, un *unstructured.Unstructured) {
			source.Delete(un)
		},
		"DeletedDuringWatchGap": func(source *fcache.FakeControllerSource, un *unstructured.Unstructured) {
			source.DeleteDropWatch(un)
			source.ResetWatch()
		},
		"Retried": func(source *fcache.FakeControllerSource, un *unstructured.Unstructured) {
			un.SetLabels(map[string]string{common.LabelKeyCompleted: "false", common.LabelKeyPhase: "Running"})
			source.Modify(un)
		},
	}
	for name, stopCounting := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			source := fcache.NewFakeControllerSource()
			informer := cache.NewSharedIndexInformer(source, &unstructured.Unstructured{}, 0, nil)
			policy := &config.RetentionPolicy{Completed: 2, Failed: 0}
			controller := NewController(ctx, fakewfclientset.NewClientset(), informer, newTTLController(t).metrics, policy, nil)
			go informer.Run(ctx.Done())

			source.Add(completed("oldest", 3*time.Hour))
			source.Add(completed("middle", 2*time.Hour))
			require.Eventually(t, func() bool { return len(informer.GetStore().ListKeys()) == 2 }, 10*time.Second, 10*time.Millisecond)
			stopCounting(source, completed("middle", 2*time.Hour))
			require.Eventually(t, func() bool {
				obj, exists, _ := informer.GetStore().GetByKey("default/middle")
				return !exists || !common.IsDone(obj.(*unstructured.Unstructured))
			}, 10*time.Second, 10*time.Millisecond)
			source.Add(completed("newest", time.Hour))

			// events are handled in order, so this is queued only once "newest" has been counted
			failed := completed("failed", time.Hour)
			failed.SetLabels(map[string]string{common.LabelKeyCompleted: "true", common.LabelKeyPhase: "Failed"})
			source.Add(failed)
			key, _ := controller.workqueue.Get()
			assert.Equal(t, "default/failed", key, "no succeeded workflow is over the limit")
		})
	}
}
