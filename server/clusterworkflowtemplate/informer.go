package clusterworkflowtemplate

import (
	"context"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"

	wfextvv1alpha1 "github.com/argoproj/argo-workflows/v4/pkg/client/informers/externalversions/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/server/types"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/informer"
	"github.com/argoproj/argo-workflows/v4/workflow/templateresolution"
)

const (
	workflowTemplateResyncPeriod = 20 * time.Minute
)

type Informer interface {
	Run(ctx context.Context, stopCh <-chan struct{})
	Getter(ctx context.Context) templateresolution.ClusterWorkflowTemplateGetter
}

var _ types.ClusterWorkflowTemplateStore = &informerImpl{}

type informerImpl struct {
	informer wfextvv1alpha1.ClusterWorkflowTemplateInformer
}

func NewInformer(restConfig *rest.Config) (Informer, error) {
	dynamicInterface, err := dynamic.NewForConfig(restConfig)
	if err != nil {
		return nil, err
	}
	informer := informer.NewTolerantClusterWorkflowTemplateInformer(
		dynamicInterface,
		workflowTemplateResyncPeriod,
	)
	return &informerImpl{
		informer: informer,
	}, nil
}

// Start informer in separate go-routine and block until cache sync
func (cwti *informerImpl) Run(ctx context.Context, stopCh <-chan struct{}) {
	go cwti.informer.Informer().Run(stopCh)

	// Callers close stopCh only after ctx is done, so waiting on ctx also stops
	// waiting when a shutdown signal arrives before the cache has synced.
	// The caller checks ctx.Err() to tell that from a synced cache.
	cache.WaitForCacheSync(ctx.Done(), cwti.informer.Informer().HasSynced)
}

// if namespace contains empty string Lister will use the namespace provided during initialization
func (cwti *informerImpl) Getter(ctx context.Context) templateresolution.ClusterWorkflowTemplateGetter {
	if cwti == nil || cwti.informer == nil {
		logging.RequireLoggerFromContext(ctx).Error(ctx, "Template informer not started")
		return nil
	}
	return templateresolution.WrapClusterWorkflowTemplateLister(cwti.informer.Lister())
}
