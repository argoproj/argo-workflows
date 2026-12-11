package templateresolution

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	listers "github.com/argoproj/argo-workflows/v4/pkg/client/listers/workflow/v1alpha1"
)

type countingWorkflowTemplateGetter struct {
	calls  int
	wftmpl *wfv1.WorkflowTemplate
}

func (g *countingWorkflowTemplateGetter) Get(_ context.Context, name string) (*wfv1.WorkflowTemplate, error) {
	g.calls++
	if g.wftmpl == nil || g.wftmpl.Name != name {
		return nil, apierr.NewNotFound(schema.GroupResource{Group: "argoproj.io", Resource: "workflowtemplates"}, name)
	}
	return g.wftmpl, nil
}

type countingClusterWorkflowTemplateGetter struct {
	calls   int
	cwftmpl *wfv1.ClusterWorkflowTemplate
}

func (g *countingClusterWorkflowTemplateGetter) Get(_ context.Context, name string) (*wfv1.ClusterWorkflowTemplate, error) {
	g.calls++
	if g.cwftmpl == nil || g.cwftmpl.Name != name {
		return nil, apierr.NewNotFound(schema.GroupResource{Group: "argoproj.io", Resource: "clusterworkflowtemplates"}, name)
	}
	return g.cwftmpl, nil
}

func workflowTemplate(name string) *wfv1.WorkflowTemplate {
	return &wfv1.WorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: metav1.NamespaceDefault}}
}

func TestWorkflowTemplateListerWithFallback(t *testing.T) {
	ctx := context.Background()

	t.Run("CacheHitSkipsFallback", func(t *testing.T) {
		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		cached := workflowTemplate("cached")
		require.NoError(t, indexer.Add(cached))
		fallback := &countingWorkflowTemplateGetter{}
		getter := WrapWorkflowTemplateListerWithFallback(listers.NewWorkflowTemplateLister(indexer).WorkflowTemplates(metav1.NamespaceDefault), fallback)

		got, err := getter.Get(ctx, "cached")

		require.NoError(t, err)
		assert.Equal(t, "cached", got.Name)
		assert.NotSame(t, cached, got)
		assert.Equal(t, 0, fallback.calls)
	})

	t.Run("CacheMissUsesFallback", func(t *testing.T) {
		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		fallback := &countingWorkflowTemplateGetter{wftmpl: workflowTemplate("new")}
		getter := WrapWorkflowTemplateListerWithFallback(listers.NewWorkflowTemplateLister(indexer).WorkflowTemplates(metav1.NamespaceDefault), fallback)

		got, err := getter.Get(ctx, "new")

		require.NoError(t, err)
		assert.Equal(t, "new", got.Name)
		assert.Equal(t, 1, fallback.calls)
	})

	t.Run("MissingEverywhereIsNotFound", func(t *testing.T) {
		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		fallback := &countingWorkflowTemplateGetter{}
		getter := WrapWorkflowTemplateListerWithFallback(listers.NewWorkflowTemplateLister(indexer).WorkflowTemplates(metav1.NamespaceDefault), fallback)

		_, err := getter.Get(ctx, "missing")

		assert.True(t, apierr.IsNotFound(err))
		assert.Equal(t, 1, fallback.calls)
	})
}

func TestClusterWorkflowTemplateListerWithFallback(t *testing.T) {
	ctx := context.Background()

	t.Run("CacheHitSkipsFallback", func(t *testing.T) {
		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		cached := &wfv1.ClusterWorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: "cached"}}
		require.NoError(t, indexer.Add(cached))
		fallback := &countingClusterWorkflowTemplateGetter{}
		getter := WrapClusterWorkflowTemplateListerWithFallback(listers.NewClusterWorkflowTemplateLister(indexer), fallback)

		got, err := getter.Get(ctx, "cached")

		require.NoError(t, err)
		assert.Equal(t, "cached", got.Name)
		assert.NotSame(t, cached, got)
		assert.Equal(t, 0, fallback.calls)
	})

	t.Run("CacheMissUsesFallback", func(t *testing.T) {
		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		fallback := &countingClusterWorkflowTemplateGetter{cwftmpl: &wfv1.ClusterWorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: "new"}}}
		getter := WrapClusterWorkflowTemplateListerWithFallback(listers.NewClusterWorkflowTemplateLister(indexer), fallback)

		got, err := getter.Get(ctx, "new")

		require.NoError(t, err)
		assert.Equal(t, "new", got.Name)
		assert.Equal(t, 1, fallback.calls)
	})
}
