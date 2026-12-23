package unstructured

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/cache"
)

var testResource = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "workflows"}

// stubClient serves lists and watches from functions. client-go's fake dynamic
// client doesn't pass on every list option in all the versions our release
// branches use.
type stubClient struct {
	dynamic.NamespaceableResourceInterface
	list  func(options metav1.ListOptions) (*unstructured.UnstructuredList, error)
	watch func(options metav1.ListOptions) (watch.Interface, error)
}

func (c *stubClient) Resource(schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return c
}

func (c *stubClient) Namespace(string) dynamic.ResourceInterface {
	return c
}

func (c *stubClient) List(_ context.Context, options metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	return c.list(options)
}

func (c *stubClient) Watch(_ context.Context, options metav1.ListOptions) (watch.Interface, error) {
	return c.watch(options)
}

// IsWatchListSemanticsUnSupported makes the reflector do a plain list.
func (c *stubClient) IsWatchListSemanticsUnSupported() bool {
	return true
}

func testWorkflow(name, resourceVersion string) unstructured.Unstructured {
	wf := unstructured.Unstructured{}
	wf.SetAPIVersion("argoproj.io/v1alpha1")
	wf.SetKind("Workflow")
	wf.SetNamespace("default")
	wf.SetName(name)
	wf.SetResourceVersion(resourceVersion)
	return wf
}

func testList(resourceVersion string, items ...unstructured.Unstructured) *unstructured.UnstructuredList {
	list := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "argoproj.io/v1alpha1", "kind": "WorkflowList"}, Items: items}
	list.SetResourceVersion(resourceVersion)
	return list
}

// TestInformerPaginatedList checks that a list served in several pages keeps
// every page's items and the first page's resource version, which the watch
// starts from, and that only the first page asks for a resource version.
func TestInformerPaginatedList(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	watches := make(chan metav1.ListOptions, 1)
	client := &stubClient{
		list: func(options metav1.ListOptions) (*unstructured.UnstructuredList, error) {
			assert.Equal(t, int64(workflowPaginationLimit), options.Limit)
			if options.Continue == "" {
				page := testList("7", testWorkflow("first", "5"))
				page.SetContinue("next")
				return page, nil
			}
			assert.Equal(t, "next", options.Continue)
			assert.Empty(t, options.ResourceVersion, "the API server rejects a resource version with a continue token")
			return testList("7", testWorkflow("second", "6")), nil
		},
		watch: func(options metav1.ListOptions) (watch.Interface, error) {
			select {
			case watches <- options:
			default:
			}
			return watch.NewFake(), nil
		},
	}
	informer := NewFilteredUnstructuredInformer(ctx, testResource, client, "default", 0, cache.Indexers{}, nil, nil)
	go informer.RunWithContext(ctx)
	require.True(t, cache.WaitForCacheSync(ctx.Done(), informer.HasSynced))

	assert.ElementsMatch(t, []string{"default/first", "default/second"}, informer.GetStore().ListKeys())
	select {
	case options := <-watches:
		assert.Equal(t, "7", options.ResourceVersion, "the watch starts from the list's resource version")
	case <-time.After(5 * time.Second):
		require.Fail(t, "the informer didn't start a watch")
	}
}

// TestInformerRelistAfterExpiredWatch checks that the informer catches up when
// the API server no longer has the events after the version it has reached. The
// reflector relists from that version, and must get newer data: the watch would
// only expire again if the list returned the same version.
func TestInformerRelistAfterExpiredWatch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := &stubClient{
		list: func(options metav1.ListOptions) (*unstructured.UnstructuredList, error) {
			// The first list is served from a cache that is behind. After that,
			// like the API server, read at exactly the version asked for when
			// there's a limit and no resourceVersionMatch.
			exact := options.ResourceVersion == "7" && options.Limit > 0 && options.ResourceVersionMatch == ""
			if options.ResourceVersion == "0" || exact {
				return testList("7", testWorkflow("deleted", "5")), nil
			}
			return testList("9", testWorkflow("created", "9")), nil
		},
		watch: func(options metav1.ListOptions) (watch.Interface, error) {
			if options.ResourceVersion == "7" {
				return nil, apierrors.NewResourceExpired("too old resource version: 7 (8)")
			}
			return watch.NewFake(), nil
		},
	}
	informer := NewFilteredUnstructuredInformer(ctx, testResource, client, "default", 0, cache.Indexers{}, nil, nil)
	go informer.RunWithContext(ctx)

	// The reflector backs off for about a second before it relists.
	require.Eventually(t, func() bool {
		keys := informer.GetStore().ListKeys()
		return len(keys) == 1 && keys[0] == "default/created"
	}, 10*time.Second, 10*time.Millisecond, "the relist must return data newer than the expired version")
}
