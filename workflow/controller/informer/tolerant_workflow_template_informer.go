package informer

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/tools/cache"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	extwfv1 "github.com/argoproj/argo-workflows/v4/pkg/client/informers/externalversions/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/client/listers/workflow/v1alpha1"
	informerutil "github.com/argoproj/argo-workflows/v4/util/informer"
)

type tolerantWorkflowTemplateInformer struct {
	delegate informers.GenericInformer
}

// NewTolerantWorkflowTemplateInformer is a drop-in replacement for `extwfv1.WorkflowTemplateInformer` that ignores malformed resources.
// It publishes client-go's informer metrics under name, or none if name is nil.
func NewTolerantWorkflowTemplateInformer(dynamicInterface dynamic.Interface, defaultResync time.Duration, namespace string, name *cache.InformerName) extwfv1.WorkflowTemplateInformer {
	gvr := schema.GroupVersionResource{Group: workflow.Group, Version: workflow.Version, Resource: workflow.WorkflowTemplatePlural}
	delegate := informerutil.NewFilteredDynamicInformer(dynamicInterface, gvr, namespace, defaultResync, func(options *metav1.ListOptions) {
		// `ResourceVersion=0` does not honor the `limit` in API calls, which results in making significant List calls
		// without `limit`. For details, see https://github.com/argoproj/argo-workflows/pull/11343
		// Check if ResourceVersion is "0" and reset it to empty string to ensure proper pagination behavior
		if options.ResourceVersion == "0" {
			options.ResourceVersion = ""
		}
	}, name)
	//nolint:errcheck // the error only happens if the informer was already started, and it hasn't been
	delegate.Informer().SetTransform(informerutil.StripManagedFields)
	return &tolerantWorkflowTemplateInformer{delegate: delegate}
}

func (t *tolerantWorkflowTemplateInformer) Informer() cache.SharedIndexInformer {
	return t.delegate.Informer()
}

func (t *tolerantWorkflowTemplateInformer) Lister() v1alpha1.WorkflowTemplateLister {
	return &tolerantWorkflowTemplateLister{delegate: t.delegate.Lister()}
}
