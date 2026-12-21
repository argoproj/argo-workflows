package informer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	"k8s.io/client-go/tools/cache"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

var podsGVR = apiv1.SchemeGroupVersion.WithResource("pods")

func pod(name string, labels map[string]string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("v1")
	u.SetKind("Pod")
	u.SetNamespace("ns")
	u.SetName(name)
	u.SetLabels(labels)
	return u
}

func runUntilSynced(t *testing.T, informer cache.SharedIndexInformer) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go informer.RunWithContext(ctx)
	require.True(t, cache.WaitForCacheSync(ctx.Done(), informer.HasSynced))
}

func selectPicked(options *metav1.ListOptions) { options.LabelSelector = "picked=true" }

func TestNewFilteredDynamicInformer(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, apiv1.AddToScheme(scheme))
	client := dynamicfake.NewSimpleDynamicClient(scheme,
		pod("picked", map[string]string{"picked": "true"}),
		pod("not-picked", nil),
	)
	name := (&Names{}).Reserve(logging.TestContext(t.Context()), "test_new_filtered_dynamic_informer")
	require.NotNil(t, name)
	t.Cleanup(name.Release)

	informer := NewFilteredDynamicInformer(client, podsGVR, "ns", 0, selectPicked, name)
	runUntilSynced(t, informer.Informer())

	assert.Equal(t, []string{"ns/picked"}, informer.Informer().GetStore().ListKeys())
	obj, err := informer.Lister().ByNamespace("ns").Get("picked")
	require.NoError(t, err)
	assert.Equal(t, "picked", obj.(*unstructured.Unstructured).GetName())
	byNamespace, err := informer.Informer().GetIndexer().ByIndex(cache.NamespaceIndex, "ns")
	require.NoError(t, err)
	assert.Len(t, byNamespace, 1)
}

func TestNewFilteredMetadataInformer(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, metav1.AddMetaToScheme(scheme))
	partial := func(name string, labels map[string]string) *metav1.PartialObjectMetadata {
		return &metav1.PartialObjectMetadata{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name, Labels: labels},
		}
	}
	client := metadatafake.NewSimpleMetadataClient(scheme,
		partial("picked", map[string]string{"picked": "true"}),
		partial("not-picked", nil),
	)

	// A nil name builds the informer without metrics.
	informer := NewFilteredMetadataInformer(client, podsGVR, "ns", 0, cache.Indexers{}, selectPicked, nil)
	runUntilSynced(t, informer)

	assert.Equal(t, []string{"ns/picked"}, informer.GetStore().ListKeys())
}
