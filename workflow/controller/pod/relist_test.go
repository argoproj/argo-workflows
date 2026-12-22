package pod

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// TestRelistReplayReachesNoPodCallback pins the resource-version check in
// eventHandlers. A relist replays every cached pod as an update with an
// unchanged resource version, and client-go delivers it to the handler even
// though the pod informer never resyncs. Without the check, every relist would
// run the callback for every pod, requeueing all their workflows at once.
func TestRelistReplayReachesNoPodCallback(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	workflowPod := func(name string) *apiv1.Pod {
		return &apiv1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       "ns",
			ResourceVersion: "1",
			Labels:          map[string]string{common.LabelKeyWorkflow: "wf", common.LabelKeyCompleted: "false"},
		}}
	}
	clientSet := fake.NewClientset(workflowPod("a-unchanged"))
	watchers := make(chan *watch.FakeWatcher, 4)
	clientSet.PrependWatchReactor("pods", func(k8stesting.Action) (bool, watch.Interface, error) {
		w := watch.NewFake()
		watchers <- w
		return true, w, nil
	})

	var mu sync.Mutex
	var callbacks []string
	sentinel := make(chan struct{})
	namespace, instanceID := "ns", ""
	c := &Controller{
		log:         logging.RequireLoggerFromContext(ctx),
		podInformer: newInformer(clientSet, &instanceID, &namespace),
		callBack: func(_ context.Context, _, newPod *apiv1.Pod) error {
			mu.Lock()
			defer mu.Unlock()
			callbacks = append(callbacks, newPod.Name)
			if newPod.Name == "z-sentinel" {
				close(sentinel)
			}
			return nil
		},
	}
	_, err := cache.NewTypedSharedIndexInformer[*apiv1.Pod](c.podInformer).AddTypedEventHandler(c.eventHandlers(ctx))
	require.NoError(t, err)
	replayed := make(chan struct{}, 1)
	_, err = c.podInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: func(oldObj, newObj any) {
			if oldObj.(*apiv1.Pod).ResourceVersion == newObj.(*apiv1.Pod).ResourceVersion {
				select {
				case replayed <- struct{}{}:
				default:
				}
			}
		},
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go c.podInformer.RunWithContext(ctx)
	first := receive(t, watchers, "the informer's watch")

	// The relist finds the cached pod unchanged, and a new pod. It lists in name
	// order, so the sentinel's add reaches the handler after the replay.
	require.NoError(t, clientSet.Tracker().Add(workflowPod("z-sentinel")))
	first.Error(&metav1.Status{Status: metav1.StatusFailure, Code: 410, Reason: metav1.StatusReasonExpired})
	receive(t, replayed, "the relist to replay the unchanged pod")
	receive(t, sentinel, "the relist to add the sentinel pod")

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"a-unchanged", "z-sentinel"}, callbacks, "only the adds run the callback")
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
