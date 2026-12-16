package workflowaction

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

func TestFailureError(t *testing.T) {
	for reason, code := range map[string]codes.Code{
		v1alpha1.WorkflowActionReasonWorkflowNotFound:  codes.NotFound,
		v1alpha1.WorkflowActionReasonWorkflowCompleted: codes.FailedPrecondition,
		v1alpha1.WorkflowActionReasonInvalidAction:     codes.InvalidArgument,
		"AReasonFromANewerController":                  codes.InvalidArgument,
	} {
		err := FailureError(&v1alpha1.WorkflowAction{Status: v1alpha1.WorkflowActionStatus{Phase: v1alpha1.WorkflowActionFailed, Reason: reason, Message: "the details"}})
		assert.Equal(t, code, status.Code(err), reason)
		assert.Contains(t, err.Error(), "the details", reason)
	}
	// the reason stands in for a missing message
	err := FailureError(&v1alpha1.WorkflowAction{Status: v1alpha1.WorkflowActionStatus{Phase: v1alpha1.WorkflowActionFailed, Reason: v1alpha1.WorkflowActionReasonWorkflowCompleted}})
	assert.Contains(t, err.Error(), v1alpha1.WorkflowActionReasonWorkflowCompleted)
}
