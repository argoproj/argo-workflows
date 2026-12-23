package pod

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	argoConfig "github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/metrics"
)

func listedPod(name, resourceVersion string) apiv1.Pod {
	return apiv1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace:       "default",
		Name:            name,
		ResourceVersion: resourceVersion,
		Labels:          map[string]string{common.LabelKeyWorkflow: "my-wf", common.LabelKeyCompleted: "false"},
	}}
}

// runPodInformer runs a pod controller's informer against the given lists and
// watches.
func runPodInformer(ctx context.Context, t *testing.T, list func(metav1.ListOptions) (*apiv1.PodList, error), watchPods func(metav1.ListOptions) (watch.Interface, error)) cache.SharedIndexInformer {
	t.Helper()
	client := fake.NewClientset()
	client.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pods, err := list(action.(k8stesting.ListActionImpl).ListOptions)
		return true, pods, err
	})
	client.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
		w, err := watchPods(action.(k8stesting.WatchActionImpl).ListOptions)
		return true, w, err
	})
	testMetrics, _, err := metrics.CreateDefaultTestMetrics(ctx)
	require.NoError(t, err)
	callback := func(context.Context, *apiv1.Pod, *apiv1.Pod) error { return nil }
	controller := NewController(ctx, &argoConfig.Config{}, nil, "default", client, nil, testMetrics, callback)
	go controller.podInformer.RunWithContext(ctx)
	return controller.podInformer
}

// TestPodInformerPaginatedList checks that a list served in several pages keeps
// every page's pods and the resource version, which the watch starts from, and
// that only the first page asks for a resource version.
func TestPodInformerPaginatedList(t *testing.T) {
	ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
	defer cancel()
	watches := make(chan metav1.ListOptions, 1)
	informer := runPodInformer(ctx, t, func(options metav1.ListOptions) (*apiv1.PodList, error) {
		assert.Equal(t, int64(podPaginationLimit), options.Limit)
		if options.Continue == "" {
			return &apiv1.PodList{ListMeta: metav1.ListMeta{ResourceVersion: "7", Continue: "next"}, Items: []apiv1.Pod{listedPod("first", "5")}}, nil
		}
		assert.Equal(t, "next", options.Continue)
		assert.Empty(t, options.ResourceVersion, "the API server rejects a resource version with a continue token")
		return &apiv1.PodList{ListMeta: metav1.ListMeta{ResourceVersion: "7"}, Items: []apiv1.Pod{listedPod("second", "6")}}, nil
	}, func(options metav1.ListOptions) (watch.Interface, error) {
		select {
		case watches <- options:
		default:
		}
		return watch.NewFake(), nil
	})
	require.True(t, cache.WaitForCacheSync(ctx.Done(), informer.HasSynced))

	assert.ElementsMatch(t, []string{"default/first", "default/second"}, informer.GetStore().ListKeys())
	select {
	case options := <-watches:
		assert.Equal(t, "7", options.ResourceVersion, "the watch starts from the list's resource version")
	case <-time.After(5 * time.Second):
		require.Fail(t, "the informer didn't start a watch")
	}
}

// TestPodInformerRelistAfterExpiredWatch checks that the informer catches up
// when the API server no longer has the events after the version it has reached.
// The relist from that version must get newer data, or the next watch would
// expire too.
func TestPodInformerRelistAfterExpiredWatch(t *testing.T) {
	ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
	defer cancel()
	informer := runPodInformer(ctx, t, func(options metav1.ListOptions) (*apiv1.PodList, error) {
		// The first list is served from a cache that is behind. After that, like
		// the API server, read at exactly the version asked for when there's a
		// limit and no resourceVersionMatch.
		exact := options.ResourceVersion == "7" && options.Limit > 0 && options.ResourceVersionMatch == ""
		if options.ResourceVersion == "0" || exact {
			return &apiv1.PodList{ListMeta: metav1.ListMeta{ResourceVersion: "7"}, Items: []apiv1.Pod{listedPod("deleted", "5")}}, nil
		}
		return &apiv1.PodList{ListMeta: metav1.ListMeta{ResourceVersion: "9"}, Items: []apiv1.Pod{listedPod("created", "9")}}, nil
	}, func(options metav1.ListOptions) (watch.Interface, error) {
		if options.ResourceVersion == "7" {
			return nil, apierrors.NewResourceExpired("too old resource version: 7 (8)")
		}
		return watch.NewFake(), nil
	})

	// The reflector backs off for about a second before it relists.
	require.Eventually(t, func() bool {
		keys := informer.GetStore().ListKeys()
		return len(keys) == 1 && keys[0] == "default/created"
	}, 10*time.Second, 10*time.Millisecond, "the relist must return data newer than the expired version")
}
