package informer

import (
	"context"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamiclister"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/tools/cache"
)

// NewFilteredDynamicInformer is dynamicinformer.NewFilteredDynamicInformer
// with an informer name, which client-go's dynamic informers can't take
// (unlike its typed and our generated ones), so that the informer publishes
// client-go's informer metrics. A nil name publishes none. Like the dynamic
// informer factory's, the informer is indexed by namespace.
func NewFilteredDynamicInformer(client dynamic.Interface, gvr schema.GroupVersionResource, namespace string, resyncPeriod time.Duration, tweakListOptions func(*metav1.ListOptions), name *cache.InformerName) informers.GenericInformer {
	resource := client.Resource(gvr).Namespace(namespace)
	informer := cache.NewSharedIndexInformerWithOptions(
		cache.ToListWatcherWithWatchListSemantics(listWatch(resource.List, resource.Watch, tweakListOptions), client),
		&unstructured.Unstructured{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod:      resyncPeriod,
			Indexers:          cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc},
			ObjectDescription: gvr.String(),
			Identifier:        name.WithResource(gvr),
		},
	)
	return &genericInformer{
		informer: informer,
		lister:   dynamiclister.NewRuntimeObjectShim(dynamiclister.New(informer.GetIndexer(), gvr)),
	}
}

// NewFilteredMetadataInformer is metadatainformer.NewFilteredMetadataInformer
// with an informer name, for the same reason as NewFilteredDynamicInformer.
// A nil name publishes no metrics.
func NewFilteredMetadataInformer(client metadata.Interface, gvr schema.GroupVersionResource, namespace string, resyncPeriod time.Duration, indexers cache.Indexers, tweakListOptions func(*metav1.ListOptions), name *cache.InformerName) cache.SharedIndexInformer {
	resource := client.Resource(gvr).Namespace(namespace)
	return cache.NewSharedIndexInformerWithOptions(
		cache.ToListWatcherWithWatchListSemantics(listWatch(resource.List, resource.Watch, tweakListOptions), client),
		&metav1.PartialObjectMetadata{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod: resyncPeriod,
			Indexers:     indexers,
			Identifier:   name.WithResource(gvr),
		},
	)
}

// listWatch is the ListWatch client-go's dynamic and metadata informers build.
func listWatch[L runtime.Object](
	list func(context.Context, metav1.ListOptions) (L, error),
	watchFunc func(context.Context, metav1.ListOptions) (watch.Interface, error),
	tweakListOptions func(*metav1.ListOptions),
) *cache.ListWatch {
	tweak := func(options *metav1.ListOptions) {
		if tweakListOptions != nil {
			tweakListOptions(options)
		}
	}
	return &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
			tweak(&options)
			return list(ctx, options)
		},
		WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
			tweak(&options)
			return watchFunc(ctx, options)
		},
	}
}

type genericInformer struct {
	informer cache.SharedIndexInformer
	lister   cache.GenericLister
}

func (g *genericInformer) Informer() cache.SharedIndexInformer { return g.informer }

func (g *genericInformer) Lister() cache.GenericLister { return g.lister }
