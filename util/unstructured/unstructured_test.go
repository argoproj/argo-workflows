package unstructured

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientfeatures "k8s.io/client-go/features"
	clientfeaturestesting "k8s.io/client-go/features/testing"
	"k8s.io/client-go/tools/cache"
)

var testResource = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "workflows"}

func testWorkflow(resourceVersion string) *unstructured.Unstructured {
	wf := &unstructured.Unstructured{}
	wf.SetAPIVersion("argoproj.io/v1alpha1")
	wf.SetKind("Workflow")
	wf.SetNamespace("default")
	wf.SetName("my-wf")
	wf.SetResourceVersion(resourceVersion)
	return wf
}

// watchRecorder records the options of every watch the informer starts. Like
// the fake it wraps, it does not support watch-list, so the reflector lists
// and then watches.
type watchRecorder struct {
	dynamic.Interface
	mutex   sync.Mutex
	watches []metav1.ListOptions
}

func (w *watchRecorder) IsWatchListSemanticsUnSupported() bool { return true }

func (w *watchRecorder) Resource(resource schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return recordingResource{w.Interface.Resource(resource), w}
}

func (w *watchRecorder) recorded() []metav1.ListOptions {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	return append([]metav1.ListOptions(nil), w.watches...)
}

type recordingResource struct {
	dynamic.NamespaceableResourceInterface
	recorder *watchRecorder
}

func (r recordingResource) Namespace(namespace string) dynamic.ResourceInterface {
	return recordingNamespacedResource{r.NamespaceableResourceInterface.Namespace(namespace), r.recorder}
}

type recordingNamespacedResource struct {
	dynamic.ResourceInterface
	recorder *watchRecorder
}

func (r recordingNamespacedResource) Watch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	r.recorder.mutex.Lock()
	r.recorder.watches = append(r.recorder.watches, opts)
	r.recorder.mutex.Unlock()
	return r.ResourceInterface.Watch(ctx, opts)
}

// TestInformerStoreResourceVersion checks what client-go's ConsistencyStore
// needs from the workflow informer: with the AtomicFIFO feature gate on, its
// store reports the resource version it has reached, from the initial list and
// then from each event, and the watch asks for bookmarks, which move that
// version in quiet periods.
func TestInformerStoreResourceVersion(t *testing.T) {
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.AtomicFIFO, true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{testResource: "WorkflowList"}, testWorkflow("5"))
	client := &watchRecorder{Interface: fake}
	// The watch tweak only sets a label selector, as the controller's does.
	tweakWatch := func(options *metav1.ListOptions) {
		options.LabelSelector = "!workflows.argoproj.io/controller-instanceid"
	}
	informer := NewFilteredUnstructuredInformer(ctx, testResource, client, "", 0, cache.Indexers{}, nil, tweakWatch)
	go informer.RunWithContext(ctx)
	require.True(t, cache.WaitForCacheSync(ctx.Done(), informer.HasSynced))

	list, err := fake.Resource(testResource).Namespace("").List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	listRV := list.GetResourceVersion()
	require.NotEmpty(t, listRV)
	assert.Equal(t, listRV, informer.GetStore().LastStoreSyncResourceVersion(), "the store reports the list's resource version")

	require.Eventually(t, func() bool { return len(client.recorded()) > 0 }, 5*time.Second, time.Millisecond)
	watchOpts := client.recorded()[0]
	assert.True(t, watchOpts.AllowWatchBookmarks, "the watch must ask for bookmarks")
	assert.Equal(t, listRV, watchOpts.ResourceVersion, "the watch starts from the list's resource version")
	assert.Equal(t, "!workflows.argoproj.io/controller-instanceid", watchOpts.LabelSelector)

	// The fake keeps the resource version it is given.
	_, err = fake.Resource(testResource).Namespace("default").Update(ctx, testWorkflow("100"), metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return informer.GetStore().LastStoreSyncResourceVersion() == "100" }, 5*time.Second, time.Millisecond,
		"an event moves the store's resource version")

	// The store reads the gate on every call. Stop the informer first, since it
	// also read the gate when it started.
	cancel()
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.AtomicFIFO, false)
	assert.Empty(t, informer.GetStore().LastStoreSyncResourceVersion(), "without AtomicFIFO the store reports nothing")
}
