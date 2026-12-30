package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	informerutil "github.com/argoproj/argo-workflows/v4/util/informer"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
)

// TestRelistReplayDoesNotRequeueWorkflows pins the resource-version check in
// the workflow informer's queueing handler. Without it, every relist would
// requeue every workflow at once.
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
	first := receive(t, watchers, "the informer's watch")

	// The initial add queued the workflow. Take it off, so anything queued
	// from here on came from the relist.
	require.Equal(t, []string{"default/a-unchanged"}, queued(t, controller.wfQueue))

	replayed := make(chan struct{}, 1)
	_, err := controller.wfInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: func(oldObj, newObj any) {
			if informerutil.ResourceVersionUnchanged(oldObj, newObj) {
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
	first.Error(&apierr.NewResourceExpired("too old resource version").ErrStatus)
	receive(t, replayed, "the relist to replay the unchanged workflow")

	// The add handler queues a workflow both directly and through the throttler,
	// so the sentinel can appear twice if it is drained between the two.
	keys := queued(t, controller.wfQueue)
	assert.Contains(t, keys, "default/z-sentinel", "the relist queues the new workflow")
	assert.NotContains(t, keys, "default/a-unchanged", "the relist doesn't queue the unchanged workflow")
	assert.Zero(t, controller.wfQueue.NumRequeues("default/a-unchanged"), "the replay is not requeued with rate limiting")
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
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
