package clusterworkflowtemplate

import (
	"context"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	wfextvv1alpha1 "github.com/argoproj/argo-workflows/v4/pkg/client/informers/externalversions/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/server/types"
	utilinformer "github.com/argoproj/argo-workflows/v4/util/informer"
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
		nil, // argo-server's informers publish no informer metrics
	)
	return &informerImpl{
		informer: informer,
	}, nil
}

// Start informer in separate go-routine and block until cache sync
func (cwti *informerImpl) Run(ctx context.Context, stopCh <-chan struct{}) {
	go cwti.informer.Informer().Run(stopCh)

	// Returns early, with the cache unsynced, if ctx is done or stopCh closes first.
	utilinformer.WaitForCacheSync(ctx, stopCh, cwti.informer.Informer().HasSynced)
}

// if namespace contains empty string Lister will use the namespace provided during initialization
func (cwti *informerImpl) Getter(ctx context.Context) templateresolution.ClusterWorkflowTemplateGetter {
	if cwti == nil || cwti.informer == nil {
		logging.RequireLoggerFromContext(ctx).Error(ctx, "Template informer not started")
		return nil
	}
	return templateresolution.WrapClusterWorkflowTemplateLister(cwti.informer.Lister())
}
