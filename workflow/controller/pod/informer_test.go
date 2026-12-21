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
	clientfeatures "k8s.io/client-go/features"
	clientfeaturestesting "k8s.io/client-go/features/testing"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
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
	ctx, cancel := context.WithCancel(t.Context())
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
		return append([]metav1.ListOptions(nil), watches...)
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
	c := &Controller{namespace: "ns", selector: informerSelector("instance")}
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
	assert.False(t, c.Watches(nil))
	assert.True(t, (&Controller{selector: informerSelector("")}).Watches(watchedPod("1")), "every namespace")
}

// TestPatchPodForCleanupRecordsWrite checks that a cleanup patch is passed to
// podWritten as the API server returned it, including one that labels the pod
// completed, which takes it out of the informer's selector: the informer sees
// that as a deletion.
func TestPatchPodForCleanupRecordsWrite(t *testing.T) {
	t.Setenv(common.EnvVarPodStatusCaptureFinalizer, "true")
	for _, tt := range []struct {
		name          string
		labelComplete bool
		finalizers    []string
		want          *apiv1.Pod
	}{
		{name: "label completed", labelComplete: true, want: func() *apiv1.Pod {
			p := watchedPod("")
			p.Labels[common.LabelKeyCompleted] = "true"
			return p
		}()},
		{name: "remove finalizer", finalizers: []string{common.FinalizerPodStatus}, want: watchedPod("")},
		{name: "nothing to patch"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			p := watchedPod("")
			p.Finalizers = tt.finalizers
			client := fake.NewClientset(p)
			informer := newInformer(client, new(""), new(""))
			require.NoError(t, informer.GetStore().Add(p))
			var written []*apiv1.Pod
			c := &Controller{
				config: &config.Config{}, kubeclientset: client, podInformer: informer, log: logging.RequireLoggerFromContext(ctx),
				selector: informerSelector(""), podWritten: func(p *apiv1.Pod) { written = append(written, p) },
			}
			require.NoError(t, c.patchPodForCleanup(ctx, client.CoreV1().Pods("ns"), "ns", "step", tt.labelComplete, ""))
			if tt.want == nil {
				assert.Empty(t, written)
				return
			}
			require.Len(t, written, 1)
			assert.Equal(t, tt.want.Labels, written[0].Labels)
			assert.Empty(t, written[0].Finalizers)
		})
	}
}
