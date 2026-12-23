package pod

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	clientfeatures "k8s.io/client-go/features"
	clientfeaturestesting "k8s.io/client-go/features/testing"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/metrics"
)

func watchedPod(resourceVersion string) *apiv1.Pod {
	return &apiv1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace:       "ns",
		Name:            "step",
		ResourceVersion: resourceVersion,
		Labels:          map[string]string{common.LabelKeyWorkflow: "my-wf", common.LabelKeyCompleted: "false"},
	}}
}

// TestInformerStoreResourceVersion checks what client-go's ConsistencyStore
// needs from the pod informer: with the AtomicFIFO feature gate on, its store
// reports the resource version it has reached, from the initial list and then
// from each event, and the watch asks for bookmarks, which move that version
// when no watched pod changes.
func TestInformerStoreResourceVersion(t *testing.T) {
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.AtomicFIFO, true)
	ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
	defer cancel()
	// The fake does not support watch-list, so the reflector lists and then
	// watches.
	client := fake.NewClientset(watchedPod("5"))
	var mutex sync.Mutex
	var watches []metav1.ListOptions
	client.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
		mutex.Lock()
		defer mutex.Unlock()
		watches = append(watches, action.(k8stesting.WatchActionImpl).GetListOptions())
		return false, nil, nil
	})
	recorded := func() []metav1.ListOptions {
		mutex.Lock()
		defer mutex.Unlock()
		return slices.Clone(watches)
	}
	informer := newInformer(client, new(""), new(""))
	go informer.RunWithContext(ctx)
	require.True(t, cache.WaitForCacheSync(ctx.Done(), informer.HasSynced))

	list, err := client.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	listRV := list.ResourceVersion
	require.NotEmpty(t, listRV)
	assert.Equal(t, listRV, informer.GetStore().LastStoreSyncResourceVersion(), "the store reports the list's resource version")

	require.Eventually(t, func() bool { return len(recorded()) > 0 }, 5*time.Second, time.Millisecond)
	watchOpts := recorded()[0]
	assert.True(t, watchOpts.AllowWatchBookmarks, "the watch must ask for bookmarks")
	assert.Equal(t, listRV, watchOpts.ResourceVersion, "the watch starts from the list's resource version")
	assert.Equal(t, informerSelector("").String(), watchOpts.LabelSelector)

	// The fake keeps the resource version it is given.
	_, err = client.CoreV1().Pods("ns").Update(ctx, watchedPod("100"), metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return informer.GetStore().LastStoreSyncResourceVersion() == "100" }, 5*time.Second, time.Millisecond,
		"an event moves the store's resource version")
}

func TestWatches(t *testing.T) {
	newController := func(namespace string) *Controller {
		m, _, err := metrics.CreateDefaultTestMetrics(logging.TestContext(t.Context()))
		require.NoError(t, err)
		return NewController(logging.TestContext(t.Context()), &config.Config{InstanceID: "instance"}, nil, namespace, fake.NewClientset(), nil, m, nil)
	}
	c := newController("ns")
	watched := func() *apiv1.Pod {
		p := watchedPod("1")
		p.Labels[common.LabelKeyControllerInstanceID] = "instance"
		return p
	}
	for _, tt := range []struct {
		name  string
		pod   func(*apiv1.Pod)
		watch bool
	}{
		{name: "watched", watch: true},
		{name: "other namespace", pod: func(p *apiv1.Pod) { p.Namespace = "other" }},
		{name: "completed", pod: func(p *apiv1.Pod) { p.Labels[common.LabelKeyCompleted] = "true" }},
		{name: "no workflow", pod: func(p *apiv1.Pod) { delete(p.Labels, common.LabelKeyWorkflow) }},
		{name: "other instance", pod: func(p *apiv1.Pod) { p.Labels[common.LabelKeyControllerInstanceID] = "other" }},
		{name: "no instance", pod: func(p *apiv1.Pod) { delete(p.Labels, common.LabelKeyControllerInstanceID) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := watched()
			if tt.pod != nil {
				tt.pod(p)
			}
			assert.Equal(t, tt.watch, c.Watches(p))
		})
	}
	assert.True(t, newController("").Watches(watched()), "every namespace")
}

// TestPaginatedListResourceVersion checks that a pod list that takes more than
// one page has every page's pods and keeps the list's resource version.
func TestPaginatedListResourceVersion(t *testing.T) {
	client := fake.NewClientset()
	client.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		page := &apiv1.PodList{ListMeta: metav1.ListMeta{ResourceVersion: "42"}}
		switch action.(k8stesting.ListActionImpl).GetListOptions().Continue {
		case "":
			page.Continue = "next"
			page.Items = []apiv1.Pod{*watchedPod("1")}
		case "next":
			second := watchedPod("2")
			second.Name = "second"
			page.Items = []apiv1.Pod{*second}
		}
		return true, page, nil
	})
	list, err := newWorkflowPodWatch(client, new(""), new("")).ListWithContext(logging.TestContext(t.Context()), metav1.ListOptions{})
	require.NoError(t, err)
	pods := list.(*apiv1.PodList)
	assert.Len(t, pods.Items, 2)
	assert.Equal(t, "42", pods.ResourceVersion)
}
