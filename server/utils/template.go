package utils

import (
	"context"
	"errors"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	"github.com/argoproj/argo-workflows/v4/util/instanceid"
)

// ErrTemplateNotManaged means the template carries the instance ID of another Argo Server.
var ErrTemplateNotManaged = errors.New("template is not managed by the current Argo Server")

// GetWorkflowSpecHolder gets a ClusterWorkflowTemplate, or a WorkflowTemplate in namespace, and checks its instance ID.
// It returns the Get error as is and ErrTemplateNotManaged for another instance ID, so each caller picks its own status code.
func GetWorkflowSpecHolder(ctx context.Context, wfClient versioned.Interface, instanceIDService instanceid.Service, clusterScope bool, namespace, name string) (wfv1.WorkflowSpecHolder, error) {
	var tmpl wfv1.WorkflowSpecHolder
	if clusterScope {
		cwft, err := wfClient.ArgoprojV1alpha1().ClusterWorkflowTemplates().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		tmpl = cwft
	} else {
		wft, err := wfClient.ArgoprojV1alpha1().WorkflowTemplates(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		tmpl = wft
	}
	if err := instanceIDService.Validate(tmpl); err != nil {
		return nil, ErrTemplateNotManaged
	}
	return tmpl, nil
}
