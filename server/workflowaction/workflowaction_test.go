package workflowaction

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

func TestFailureError(t *testing.T) {
	for reason, code := range map[string]codes.Code{
		v1alpha1.WorkflowActionReasonWorkflowNotFound:  codes.NotFound,
		v1alpha1.WorkflowActionReasonWorkflowCompleted: codes.FailedPrecondition,
		v1alpha1.WorkflowActionReasonInvalidAction:     codes.InvalidArgument,
		v1alpha1.WorkflowActionReasonInternalError:     codes.Internal,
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

// The endpoints have always ignored either option without the other, which the API rejects.
func TestRetrySpecIncompleteSelection(t *testing.T) {
	for name, tt := range map[string]struct {
		restartSuccessful bool
		selector          string
		want              v1alpha1.RetryAction
	}{
		"Both":                  {true, "id=1", v1alpha1.RetryAction{RestartSuccessful: true, NodeFieldSelector: "id=1"}},
		"RestartSuccessfulOnly": {true, "", v1alpha1.RetryAction{}},
		"SelectorOnly":          {false, "id=1", v1alpha1.RetryAction{}},
	} {
		t.Run(name, func(t *testing.T) {
			spec, err := RetrySpec(&v1alpha1.Workflow{}, tt.restartSuccessful, tt.selector, nil)
			require.NoError(t, err)
			assert.Equal(t, &tt.want, spec.Retry)
		})
	}
}
