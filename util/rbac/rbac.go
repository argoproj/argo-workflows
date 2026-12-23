package rbac

import (
	"context"

	"k8s.io/client-go/kubernetes"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	authutil "github.com/argoproj/argo-workflows/v4/util/auth"
	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
)

// HasAccessToClusterWorkflowTemplates reports whether the client may get, list and watch
// ClusterWorkflowTemplates. It exits the process if the access review fails.
func HasAccessToClusterWorkflowTemplates(ctx context.Context, kubeclientset kubernetes.Interface) bool {
	allowed, err := CanAccessClusterWorkflowTemplates(ctx, kubeclientset)
	errorsutil.CheckError(ctx, err)
	return allowed
}

// CanAccessClusterWorkflowTemplates reports whether the client may get, list and watch
// ClusterWorkflowTemplates, or the error from the access review.
func CanAccessClusterWorkflowTemplates(ctx context.Context, kubeclientset kubernetes.Interface) (bool, error) {
	return authutil.CanI(ctx, kubeclientset, []string{"get", "list", "watch"}, workflow.Group, "", workflow.ClusterWorkflowTemplatePlural)
}
