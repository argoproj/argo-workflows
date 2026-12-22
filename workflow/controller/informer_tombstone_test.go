package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/plugins/spec"
	testutil "github.com/argoproj/argo-workflows/v4/test/util"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	controllercache "github.com/argoproj/argo-workflows/v4/workflow/controller/cache"
	syncmocks "github.com/argoproj/argo-workflows/v4/workflow/sync/mocks"
)

// The tests here deliver deletes the watch missed. client-go hands the handler
// a cache.DeletedFinalStateUnknown tombstone holding the key and, if the
// informer still had it, the object's last known state. Each handler is
// registered through testutil.UntypedEventHandler, so the tombstone goes
// through client-go's own conversion to a cache.DeletedObject.

func TestControllerConfigMapTombstoneDelete(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cc := &recordingConfigController{namespace: "default", name: "workflow-controller-configmap"}
	controller := &WorkflowController{kubeclientset: fake.NewClientset(), configController: cc}
	controller.cacheFactory = controllercache.NewCacheFactory(controller.kubeclientset, "default")
	handler := testutil.UntypedEventHandler(controller.controllerConfigMapEventHandlers(ctx))

	cm := &apiv1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: cc.name, Namespace: cc.namespace}}
	handler.OnDelete(cache.DeletedFinalStateUnknown{Key: "default/workflow-controller-configmap", Obj: cm})
	assert.Equal(t, int32(1), cc.reloads.Load(), "a tombstone delete should reload the config")
	handler.OnDelete(cache.DeletedFinalStateUnknown{Key: "default/workflow-controller-configmap"})
	assert.Equal(t, int32(2), cc.reloads.Load(), "so should one with no last known state")
}

func TestSemaphoreConfigMapTombstoneDelete(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wfv1.MustUnmarshalWorkflow(wfWithSema))
	defer cancel()
	drain := func() []string {
		var keys []string
		for controller.wfQueue.Len() > 0 {
			key, _ := controller.wfQueue.Get()
			controller.wfQueue.Done(key)
			controller.wfQueue.Forget(key)
			keys = append(keys, key)
		}
		return keys
	}
	require.Eventually(t, func() bool { return controller.wfQueue.Len() == 1 }, 10*time.Second, 100*time.Millisecond)
	drain()
	handler := testutil.UntypedEventHandler(controller.semaphoreConfigMapEventHandlers(ctx))

	cm := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: "my-config", Namespace: "default"}}
	handler.OnDelete(cache.DeletedFinalStateUnknown{Key: "default/my-config", Obj: cm})
	require.Eventually(t, func() bool { return controller.wfQueue.Len() == 1 }, 10*time.Second, 100*time.Millisecond)
	assert.Equal(t, []string{"default/hello-world"}, drain(), "the waiting workflow should be requeued")

	// The key alone is enough to find the waiting workflows.
	handler.OnDelete(cache.DeletedFinalStateUnknown{Key: "default/my-config"})
	require.Eventually(t, func() bool { return controller.wfQueue.Len() == 1 }, 10*time.Second, 100*time.Millisecond)
	assert.Equal(t, []string{"default/hello-world"}, drain(), "the waiting workflow should be requeued")
}

func TestExecutorPluginTombstoneDelete(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	controller := &WorkflowController{executorPlugins: map[string]map[string]*spec.Plugin{
		"argo": {"my-plugin": {}, "other-plugin": {}, "no-last-state": {}},
	}}
	handler := testutil.UntypedEventHandler[*apiv1.ConfigMap](controller.executorPluginEventHandler(ctx))
	configMap := func(name, configMapType string) *apiv1.ConfigMap {
		return &apiv1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "argo",
			Labels: map[string]string{common.LabelKeyConfigMapType: configMapType},
		}}
	}

	handler.OnDelete(cache.DeletedFinalStateUnknown{Key: "argo/my-plugin", Obj: configMap("my-plugin", common.LabelValueTypeConfigMapExecutorPlugin)})
	// Not a plugin configmap, so the filter drops it, as for an ordinary delete.
	handler.OnDelete(cache.DeletedFinalStateUnknown{Key: "argo/other-plugin", Obj: configMap("other-plugin", "Parameter")})
	// With no last known state, the filter can't tell it was a plugin, and drops it.
	handler.OnDelete(cache.DeletedFinalStateUnknown{Key: "argo/no-last-state"})

	assert.NotContains(t, controller.executorPlugins["argo"], "my-plugin", "a tombstone delete should remove the plugin")
	assert.Contains(t, controller.executorPlugins["argo"], "other-plugin")
	assert.Contains(t, controller.executorPlugins["argo"], "no-last-state")
}

func TestNamespaceTombstoneDeleteResetsParallelism(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	throttler := syncmocks.NewThrottler(t)
	throttler.EXPECT().ResetNamespaceParallelism("my-ns").Once()
	throttler.EXPECT().ResetNamespaceParallelism("no-last-state").Once()
	controller := &WorkflowController{throttler: throttler}
	handler := testutil.UntypedEventHandler(controller.namespaceEventHandlers(ctx))

	handler.OnDelete(cache.DeletedFinalStateUnknown{Key: "my-ns", Obj: &apiv1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "my-ns"}}})
	// A namespace is cluster scoped, so its key is its name.
	handler.OnDelete(cache.DeletedFinalStateUnknown{Key: "no-last-state"})
}

// A tombstone with no last known state can't say whether the workflow needed
// reconciling, so the workflow handlers drop it, as they did before typed
// handlers, rather than act on a nil workflow.
func TestWorkflowTombstoneWithoutLastKnownState(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, func(c *WorkflowController) {
		c.Config.Parallelism = 1
	})
	defer cancel()
	recorder := &testutil.HandlerRecorder{SharedIndexInformer: controller.wfInformer}
	controller.wfInformer = recorder
	_, err := controller.addWorkflowInformerHandlers(ctx)
	require.NoError(t, err)
	require.Len(t, recorder.Handlers, 3)

	controller.throttler.Add("argo/wf-1", 0, time.Now())
	controller.throttler.Add("argo/wf-2", 0, time.Now())
	require.True(t, controller.throttler.Admit("argo/wf-1"))
	for _, h := range recorder.Handlers {
		assert.NotPanics(t, func() { h.OnDelete(cache.DeletedFinalStateUnknown{Key: "argo/wf-1"}) })
	}
	assert.False(t, controller.throttler.Admit("argo/wf-2"), "wf-1 should still hold the slot")
}
