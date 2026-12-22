package unstructured

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientfeatures "k8s.io/client-go/features"
	clientfeaturestesting "k8s.io/client-go/features/testing"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

var testResource = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "workflows"}

func testWorkflow(name, resourceVersion string) *unstructured.Unstructured {
	wf := &unstructured.Unstructured{}
	wf.SetAPIVersion("argoproj.io/v1alpha1")
	wf.SetKind("Workflow")
	wf.SetNamespace("default")
	wf.SetName(name)
	wf.SetResourceVersion(resourceVersion)
	return wf
}

func newFakeClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{testResource: "WorkflowList"}, objects...)
}

// firstWatch waits for the informer to start a watch and returns its options.
func firstWatch(t *testing.T, fake *dynamicfake.FakeDynamicClient) metav1.ListOptions {
	t.Helper()
	var options metav1.ListOptions
	require.Eventually(t, func() bool {
		for _, action := range fake.Actions() {
			if w, ok := action.(k8stesting.WatchActionImpl); ok {
				options = w.ListOptions
				return true
			}
		}
		return false
	}, 5*time.Second, time.Millisecond)
	return options
}

// TestInformerStoreResourceVersion checks that the informer's store reports the
// resource version it has reached, from the initial list and then from each
// event, and that the watch starts from the list's version and asks for
// bookmarks, which move that version in quiet periods. Stores only report a
// version with the client-go AtomicFIFO feature gate on.
func TestInformerStoreResourceVersion(t *testing.T) {
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.AtomicFIFO, true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := newFakeClient(testWorkflow("my-wf", "5"))
	// The watch tweak only sets a label selector, as the controller's does.
	tweakWatch := func(options *metav1.ListOptions) {
		options.LabelSelector = "!workflows.argoproj.io/controller-instanceid"
	}
	informer := NewFilteredUnstructuredInformer(ctx, testResource, fake, "", 0, cache.Indexers{}, nil, tweakWatch)
	go informer.RunWithContext(ctx)
	require.True(t, cache.WaitForCacheSync(ctx.Done(), informer.HasSynced))

	list, err := fake.Resource(testResource).Namespace("").List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	listRV := list.GetResourceVersion()
	require.NotEmpty(t, listRV)
	assert.Equal(t, listRV, informer.GetStore().LastStoreSyncResourceVersion(), "the store reports the list's resource version")

	watchOpts := firstWatch(t, fake)
	assert.True(t, watchOpts.AllowWatchBookmarks, "the watch must ask for bookmarks")
	assert.Equal(t, listRV, watchOpts.ResourceVersion, "the watch starts from the list's resource version")
	assert.Equal(t, "!workflows.argoproj.io/controller-instanceid", watchOpts.LabelSelector)

	// The fake keeps the resource version it is given.
	_, err = fake.Resource(testResource).Namespace("default").Update(ctx, testWorkflow("my-wf", "100"), metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return informer.GetStore().LastStoreSyncResourceVersion() == "100" }, 5*time.Second, time.Millisecond,
		"an event moves the store's resource version")
}

// TestInformerPaginatedList checks that a list served in several pages keeps
// every page's items and the first page's resource version, which the watch
// starts from, and that only the first page asks for a resource version.
func TestInformerPaginatedList(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := newFakeClient()
	fake.PrependReactor("list", testResource.Resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
		options := action.(k8stesting.ListActionImpl).ListOptions
		page := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "argoproj.io/v1alpha1", "kind": "WorkflowList"}}
		page.SetResourceVersion("7")
		assert.Equal(t, int64(workflowPaginationLimit), options.Limit)
		if options.Continue == "" {
			page.Items = []unstructured.Unstructured{*testWorkflow("first", "5")}
			page.SetContinue("next")
			return true, page, nil
		}
		assert.Equal(t, "next", options.Continue)
		assert.Empty(t, options.ResourceVersion, "the API server rejects a resource version with a continue token")
		page.Items = []unstructured.Unstructured{*testWorkflow("second", "6")}
		return true, page, nil
	})
	// The fake only passes a list's paging options on when it has a namespace.
	informer := NewFilteredUnstructuredInformer(ctx, testResource, fake, "default", 0, cache.Indexers{}, nil, nil)
	go informer.RunWithContext(ctx)
	require.True(t, cache.WaitForCacheSync(ctx.Done(), informer.HasSynced))

	assert.ElementsMatch(t, []string{"default/first", "default/second"}, informer.GetStore().ListKeys())
	assert.Equal(t, "7", firstWatch(t, fake).ResourceVersion, "the watch starts from the list's resource version")
}
