package rbac

import (
	"context"

	"k8s.io/client-go/kubernetes"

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
	allowedAll := true
	for _, verb := range []string{"get", "list", "watch"} {
		allowed, err := authutil.CanIArgo(ctx, kubeclientset, verb, "clusterworkflowtemplates", "", "")
		if err != nil {
			return false, err
		}
		allowedAll = allowedAll && allowed
	}
	return allowedAll, nil
}
