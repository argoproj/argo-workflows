package pod

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	testutil "github.com/argoproj/argo-workflows/v4/test/util"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// TestPodEventCallbackReceivesOldPod drives the handlers the informer registers and
// checks that only significant updates pass the previous pod, in order, so the
// workflow controller can tell a phase transition from an add or delete. Events
// go through client-go's typed handler adapter, so a delete the watch missed
// arrives as a tombstone, the way the informer delivers it.
func TestPodEventCallbackReceivesOldPod(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	type call struct{ oldPod, newPod *apiv1.Pod }
	var calls []call
	c := &Controller{
		log: logging.RequireLoggerFromContext(ctx),
		callBack: func(_ context.Context, oldPod, newPod *apiv1.Pod) error {
			calls = append(calls, call{oldPod, newPod})
			return nil
		},
	}
	handlers := testutil.UntypedEventHandler(c.eventHandlers(ctx))

	running := &apiv1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "default", ResourceVersion: "1"}, Status: apiv1.PodStatus{Phase: apiv1.PodRunning}}
	succeeded := running.DeepCopy()
	succeeded.ResourceVersion = "2"
	succeeded.Status.Phase = apiv1.PodSucceeded
	sameVersion := succeeded.DeepCopy()
	insignificant := succeeded.DeepCopy()
	insignificant.ResourceVersion = "3"

	handlers.OnAdd(running, false)
	handlers.OnUpdate(running, succeeded)
	handlers.OnUpdate(succeeded, sameVersion)   // resync: same resource version
	handlers.OnUpdate(succeeded, insignificant) // nothing significant changed
	handlers.OnDelete(succeeded)
	handlers.OnDelete(cache.DeletedFinalStateUnknown{Key: "default/pod", Obj: succeeded})
	handlers.OnDelete(cache.DeletedFinalStateUnknown{Key: "default/gone"}) // no last known state

	assert.Equal(t, []call{{nil, running}, {running, succeeded}, {nil, succeeded}, {nil, succeeded}}, calls)
}

// TestTombstonePodDeleteRemovesFinalizer delivers a delete the watch missed:
// client-go hands the handler a tombstone holding the pod's last known state.
// The handler must still tell the workflow its pod is gone, and queue the
// removal of our finalizer, since this is its last chance to.
func TestTombstonePodDeleteRemovesFinalizer(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	defer queue.ShutDown()
	var deleted []string
	c := &Controller{
		log:       logging.RequireLoggerFromContext(ctx),
		workqueue: queue,
		callBack: func(_ context.Context, oldPod, newPod *apiv1.Pod) error {
			assert.Nil(t, oldPod)
			deleted = append(deleted, newPod.Namespace+"/"+newPod.Name)
			return nil
		},
	}
	pod := &apiv1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "default", Finalizers: []string{common.FinalizerPodStatus}}}

	testutil.UntypedEventHandler(c.eventHandlers(ctx)).OnDelete(cache.DeletedFinalStateUnknown{Key: "default/pod", Obj: pod})

	assert.Equal(t, []string{"default/pod"}, deleted)
	assert.True(t, c.TestingCleanupQueued(newPodCleanupKey("default", "pod", removeFinalizer)), "the finalizer removal should be queued")
}
