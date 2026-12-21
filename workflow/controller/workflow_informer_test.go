package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
)

// TestRelistReplayDoesNotRequeueWorkflows pins the resource-version check in
// the workflow informer's queueing handler. A relist replays every cached
// workflow as an update with an unchanged resource version, and client-go
// delivers it to every handler on an informer whose resync check hasn't run
// (always, for one that never resyncs, as in this test). Without the check,
// every relist would requeue every workflow at once.
func TestRelistReplayDoesNotRequeueWorkflows(t *testing.T) {
	workflow := func(name string) *wfv1.Workflow {
		return &wfv1.Workflow{
			TypeMeta:   metav1.TypeMeta{APIVersion: wfv1.SchemeGroupVersion.String(), Kind: "Workflow"},
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", ResourceVersion: "1"},
		}
	}
	var dynamicClient *dynamicfake.FakeDynamicClient
	watchers := make(chan *watch.FakeWatcher, 4)
	cancel, controller := newController(logging.TestContext(t.Context()), workflow("a-unchanged"), func(wfc *WorkflowController) {
		dynamicClient = wfc.dynamicInterface.(*dynamicfake.FakeDynamicClient)
		dynamicClient.PrependWatchReactor("workflows", func(k8stesting.Action) (bool, watch.Interface, error) {
			w := watch.NewFake()
			watchers <- w
			return true, w, nil
		})
	})
	defer cancel()
	first := receiveWithin(t, watchers, "the informer's watch")

	// The initial add queued the workflow. Take it off, so anything queued
	// from here on came from the relist.
	key, _ := controller.wfQueue.Get()
	controller.wfQueue.Done(key)
	require.Equal(t, "default/a-unchanged", key)

	replayed := make(chan struct{}, 1)
	_, err := controller.wfInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: func(oldObj, newObj any) {
			if oldObj.(*unstructured.Unstructured).GetResourceVersion() == newObj.(*unstructured.Unstructured).GetResourceVersion() {
				select {
				case replayed <- struct{}{}:
				default:
				}
			}
		},
	})
	require.NoError(t, err)

	// The relist finds the cached workflow unchanged, and a new workflow. It
	// lists in name order, so the queueing handler sees the sentinel's add
	// after the replay.
	sentinel, err := util.ToUnstructured(workflow("z-sentinel"))
	require.NoError(t, err)
	require.NoError(t, dynamicClient.Tracker().Add(sentinel))
	first.Error(&metav1.Status{Status: metav1.StatusFailure, Code: 410, Reason: metav1.StatusReasonExpired})
	receiveWithin(t, replayed, "the relist to replay the unchanged workflow")

	require.Eventually(t, func() bool { return controller.wfQueue.Len() > 0 }, 10*time.Second, 10*time.Millisecond, "the relist to queue the sentinel")
	key, _ = controller.wfQueue.Get()
	controller.wfQueue.Done(key)
	assert.Equal(t, "default/z-sentinel", key, "the relist queues only the new workflow")
	assert.Zero(t, controller.wfQueue.Len())
	assert.Zero(t, controller.wfQueue.NumRequeues("default/a-unchanged"), "the replay is not requeued with rate limiting")
}

func receiveWithin[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}
