// Package workflowaction has the workflow controller perform actions on Workflows on behalf of the
// Argo Server's endpoints.
package workflowaction

import (
	"context"
	stderrors "errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	watchtools "k8s.io/client-go/tools/watch"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/server/auth"
	sutils "github.com/argoproj/argo-workflows/v4/server/utils"
	"github.com/argoproj/argo-workflows/v4/util/instanceid"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/creator"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
)

// Timeout is how long Perform waits for the controller to perform a requested action before
// returning DeadlineExceeded. A variable so tests can shorten it.
var Timeout = 30 * time.Second

// Perform requests an action on wf by creating a WorkflowAction (using the caller's own client, so
// RBAC maps to the requester) and watching it until the controller records a terminal phase. It
// returns the action if it succeeded, and otherwise a gRPC status error.
func Perform(ctx context.Context, instanceIDService instanceid.Service, wf *wfv1.Workflow, spec wfv1.WorkflowActionSpec, action creator.ActionType) (*wfv1.WorkflowAction, error) {
	wfClient := auth.GetWfClient(ctx)
	a := &wfv1.WorkflowAction{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: generateName(wf.Name, spec.Action),
			Namespace:    wf.Namespace,
			Labels:       map[string]string{common.LabelKeyWorkflow: wf.Name},
		},
		Spec: spec,
	}
	creator.LabelActor(ctx, a, action)
	instanceIDService.Label(a)
	created, err := wfClient.ArgoprojV1alpha1().WorkflowActions(wf.Namespace).Create(ctx, a, metav1.CreateOptions{})
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}
	callerCtx := ctx
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	w, err := wfClient.ArgoprojV1alpha1().WorkflowActions(wf.Namespace).Watch(ctx, metav1.ListOptions{
		FieldSelector:   "metadata.name=" + created.Name,
		ResourceVersion: created.ResourceVersion,
	})
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}
	// The controller may have recorded a terminal phase between the create and the watch
	// starting; check once so that case cannot wait out the timeout.
	if latest, getErr := wfClient.ArgoprojV1alpha1().WorkflowActions(wf.Namespace).Get(ctx, created.Name, metav1.GetOptions{}); getErr == nil && latest.Status.Fulfilled() {
		w.Stop()
		return outcome(latest)
	}
	var settled *wfv1.WorkflowAction
	_, err = watchtools.UntilWithoutRetry(ctx, w, func(ev watch.Event) (bool, error) {
		switch ev.Type {
		case watch.Error:
			// e.g. 410 Gone: surface the API server's reason rather than a closed channel
			return false, sutils.ToStatusError(apierr.FromObject(ev.Object), codes.Internal)
		case watch.Deleted:
			return false, status.Errorf(codes.Aborted, "WorkflowAction %q was deleted before the workflow controller performed %s", created.Name, spec.Action)
		}
		got, ok := ev.Object.(*wfv1.WorkflowAction)
		if !ok || got.Name != created.Name || !got.Status.Fulfilled() {
			return false, nil
		}
		settled = got
		return true, nil
	})
	switch {
	case err == nil:
		return outcome(settled)
	case wait.Interrupted(err):
		if callerCtx.Err() != nil {
			// the caller went away or hit its own deadline; do not report a controller timeout
			return nil, status.FromContextError(callerCtx.Err()).Err()
		}
		return nil, status.Errorf(codes.DeadlineExceeded,
			"timed out waiting for the workflow controller to perform %s; the request is recorded as WorkflowAction %q and may still be applied", spec.Action, created.Name)
	case stderrors.Is(err, watchtools.ErrWatchClosed):
		return nil, status.Error(codes.Internal, "watch on WorkflowAction closed unexpectedly")
	default:
		return nil, err
	}
}

func outcome(a *wfv1.WorkflowAction) (*wfv1.WorkflowAction, error) {
	if a.Status.Phase == wfv1.WorkflowActionFailed {
		return nil, FailureError(a)
	}
	return a, nil
}

// FailureError maps a Failed WorkflowAction's reason to a gRPC code: NotFound for a missing
// target, FailedPrecondition for a completed one, Internal for a valid request that the controller
// could not carry out, InvalidArgument for anything the controller rejected.
func FailureError(a *wfv1.WorkflowAction) error {
	msg := a.Status.Message
	if msg == "" {
		msg = a.Status.Reason
	}
	switch a.Status.Reason {
	case wfv1.WorkflowActionReasonWorkflowNotFound:
		return status.Error(codes.NotFound, msg)
	case wfv1.WorkflowActionReasonWorkflowCompleted:
		return status.Error(codes.FailedPrecondition, msg)
	case wfv1.WorkflowActionReasonInternalError:
		return status.Error(codes.Internal, msg)
	default:
		return status.Error(codes.InvalidArgument, msg)
	}
}

func generateName(wfName string, action wfv1.WorkflowActionType) string {
	prefix := fmt.Sprintf("%s-%s-", wfName, strings.ToLower(string(action)))
	if len(prefix) > 240 {
		prefix = prefix[:240]
	}
	return prefix
}

// Ref pins the action to the workflow the caller just looked at, by UID as well as name, so
// that a workflow recreated under the same name in the meantime is not acted on by mistake.
func Ref(wf *wfv1.Workflow) wfv1.WorkflowActionRef {
	return wfv1.WorkflowActionRef{Name: wf.Name, UID: wf.UID}
}

// RetrySpec returns the spec of an action that retries wf, with the parameter overrides in the
// NAME=VALUE form the retry endpoints take. restartSuccessful and nodeFieldSelector have no effect
// without each other there, and a WorkflowAction can't have only one of them.
func RetrySpec(wf *wfv1.Workflow, restartSuccessful bool, nodeFieldSelector string, parameters []string) (wfv1.WorkflowActionSpec, error) {
	retry := &wfv1.RetryAction{}
	if restartSuccessful && nodeFieldSelector != "" {
		retry.RestartSuccessful, retry.NodeFieldSelector = true, nodeFieldSelector
	}
	for _, parameter := range parameters {
		name, value, err := util.ParseParameter(parameter)
		if err != nil {
			return wfv1.WorkflowActionSpec{}, status.Error(codes.InvalidArgument, err.Error())
		}
		if retry.Parameters == nil {
			retry.Parameters = map[string]string{}
		}
		retry.Parameters[name] = value
	}
	return wfv1.WorkflowActionSpec{WorkflowRef: Ref(wf), Action: wfv1.ActionTypeRetry, Retry: retry}, nil
}
