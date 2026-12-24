//go:build functional

package e2e

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/test/e2e/fixtures"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

type WorkflowActionSuite struct {
	fixtures.E2ESuite
}

const actionSleepWf = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  generateName: action-sleep-
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: argoproj/argosay:v2
        args: [sleep, 300s]
`

const actionSuspendNodeWf = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  generateName: action-suspend-
spec:
  entrypoint: main
  templates:
    - name: main
      steps:
        - - name: approve
            template: approve
        - - name: run
            template: run
    - name: approve
      suspend: {}
    - name: run
      container:
        image: argoproj/argosay:v2
`

func actionSucceeded(a *wfv1.WorkflowAction) bool {
	return a.Status.Phase == wfv1.WorkflowActionSucceeded
}

func (s *WorkflowActionSuite) TestSuspendResumeViaAction() {
	s.Given().
		Workflow(actionSuspendNodeWf).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeRunning).
		CreateWorkflowAction(wfv1.WorkflowActionSpec{Action: wfv1.ActionTypeSuspend}).
		WaitForWorkflowAction(30*time.Second, actionSucceeded).
		WaitForWorkflow(fixtures.Condition(func(wf *wfv1.Workflow) (bool, string) {
			return wf.Status.Suspended, "workflow suspended"
		})).
		// A Resume that names nothing completes no suspend node: it fails and changes nothing.
		CreateWorkflowAction(wfv1.WorkflowActionSpec{Action: wfv1.ActionTypeResume}).
		WaitForWorkflowAction(30*time.Second, func(a *wfv1.WorkflowAction) bool {
			return a.Status.Phase == wfv1.WorkflowActionFailed && a.Status.Reason == wfv1.WorkflowActionReasonInvalidAction
		}).
		// Resuming only the workflow leaves its suspend node waiting.
		CreateWorkflowAction(wfv1.WorkflowActionSpec{Action: wfv1.ActionTypeResume, Resume: &wfv1.ResumeAction{Workflow: true}}).
		WaitForWorkflowAction(30*time.Second, actionSucceeded).
		WaitForWorkflow(fixtures.Condition(func(wf *wfv1.Workflow) (bool, string) {
			return !wf.Status.Suspended && wf.Status.AnyActiveSuspendNode(), "workflow resumed, approve still waiting"
		})).
		CreateWorkflowAction(wfv1.WorkflowActionSpec{Action: wfv1.ActionTypeSuspend}).
		WaitForWorkflowAction(30*time.Second, actionSucceeded).
		// Resuming only the node leaves the workflow suspended. The controller stores the
		// resumed node before it settles the action, in the reconcile that would also start
		// the next step if the workflow weren't suspended.
		CreateWorkflowAction(wfv1.WorkflowActionSpec{
			Action: wfv1.ActionTypeResume,
			Resume: &wfv1.ResumeAction{NodeFieldSelector: "displayName=approve"},
		}).
		WaitForWorkflowAction(30*time.Second, actionSucceeded).
		WaitForWorkflow(fixtures.Condition(func(wf *wfv1.Workflow) (bool, string) {
			approve := wf.Status.Nodes.FindByDisplayName("approve")
			resumed := approve != nil && approve.Phase == wfv1.NodeSucceeded
			return resumed && wf.Status.Suspended && wf.Status.Nodes.FindByDisplayName("run") == nil,
				"approve resumed, and the next step of the suspended workflow not started"
		})).
		CreateWorkflowAction(wfv1.WorkflowActionSpec{Action: wfv1.ActionTypeResume}).
		WaitForWorkflowAction(30*time.Second, actionSucceeded).
		WaitForWorkflow(fixtures.ToBeSucceeded).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			assert.Equal(t, wfv1.WorkflowSucceeded, status.Phase)
			run := status.Nodes.FindByDisplayName("run")
			if assert.NotNil(t, run) {
				assert.Equal(t, wfv1.NodeSucceeded, run.Phase)
			}
		})
}

func (s *WorkflowActionSuite) TestSetViaAction() {
	s.Given().
		Workflow(actionSuspendNodeWf).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeRunning).
		// a Set without a phase leaves the node suspended
		CreateWorkflowAction(wfv1.WorkflowActionSpec{
			Action: wfv1.ActionTypeSet,
			Set:    &wfv1.SetAction{NodeFieldSelector: "displayName=approve", Message: "set by action"},
		}).
		WaitForWorkflowAction(30*time.Second, actionSucceeded).
		WaitForWorkflow(fixtures.Condition(func(wf *wfv1.Workflow) (bool, string) {
			approve := wf.Status.Nodes.FindByDisplayName("approve")
			return approve != nil && approve.Message == "set by action" && approve.Phase == wfv1.NodeRunning,
				"approve has the message and is still suspended"
		})).
		CreateWorkflowAction(wfv1.WorkflowActionSpec{
			Action: wfv1.ActionTypeSet,
			Set:    &wfv1.SetAction{NodeFieldSelector: "displayName=approve", Phase: wfv1.NodeSucceeded},
		}).
		WaitForWorkflowAction(30*time.Second, actionSucceeded).
		WaitForWorkflow(fixtures.ToBeSucceeded).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			approve := status.Nodes.FindByDisplayName("approve")
			if assert.NotNil(t, approve) {
				assert.Equal(t, wfv1.NodeSucceeded, approve.Phase)
				assert.Equal(t, "set by action", approve.Message)
			}
		})
}

func (s *WorkflowActionSuite) TestShutdownViaAction() {
	for _, tt := range []struct {
		action   wfv1.WorkflowActionType
		strategy wfv1.ShutdownStrategy
	}{
		{wfv1.ActionTypeTerminate, wfv1.ShutdownStrategyTerminate},
		{wfv1.ActionTypeStop, wfv1.ShutdownStrategyStop},
	} {
		s.Run(string(tt.action), func() {
			s.Given().
				Workflow(actionSleepWf).
				When().
				SubmitWorkflow().
				WaitForWorkflow(fixtures.ToBeRunning).
				CreateWorkflowAction(wfv1.WorkflowActionSpec{Action: tt.action}).
				WaitForWorkflowAction(30*time.Second, actionSucceeded).
				WaitForWorkflow(fixtures.ToBeFailed).
				Then().
				ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
					assert.Equal(t, tt.strategy, status.Shutdown)
				})
		})
	}
}

// actionRetryWf fails in its second step unless pass=true.
const actionRetryWf = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  generateName: action-retry-
spec:
  entrypoint: main
  arguments:
    parameters:
      - name: pass
        value: "false"
  templates:
    - name: main
      steps:
        - - name: first
            template: first
        - - name: second
            template: second
    - name: first
      container:
        image: argoproj/argosay:v2
    - name: second
      container:
        image: argoproj/argosay:v2
        command: [test, "{{workflow.parameters.pass}}", "=", "true"]
`

func (s *WorkflowActionSuite) TestRetryViaAction() {
	w := s.Given().
		Workflow(actionRetryWf).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeFailed)
	first := w.GetWorkflow().Status.Nodes.FindByDisplayName("first")
	s.Require().NotNil(first)
	w.CreateWorkflowAction(wfv1.WorkflowActionSpec{
		Action: wfv1.ActionTypeRetry,
		Retry:  &wfv1.RetryAction{Parameters: map[string]string{"pass": "true"}},
	}).
		WaitForWorkflowAction(60*time.Second, actionSucceeded).
		WaitForWorkflow(fixtures.ToBeSucceeded).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			again := status.Nodes.FindByDisplayName("first")
			if assert.NotNil(t, again) {
				assert.Equal(t, first.FinishedAt, again.FinishedAt, "a step that succeeded isn't run again")
			}
		})
}

// TestRetryImmediately retries a workflow the moment it fails, while the controller still has the
// failed step's pod: the step has to run again in a new pod, rather than adopt the failed one.
func (s *WorkflowActionSuite) TestRetryImmediately() {
	w := s.Given().
		Workflow(actionRetryWf).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeFailed)
	failed := w.GetWorkflow().Status.Nodes.FindByDisplayName("second")
	s.Require().NotNil(failed)
	pods, err := s.KubeClient.CoreV1().Pods(fixtures.Namespace).List(s.T().Context(), metav1.ListOptions{LabelSelector: common.LabelKeyWorkflow + "=" + w.GetWorkflow().Name})
	s.Require().NoError(err)
	var failedPod *apiv1.Pod
	for _, pod := range pods.Items {
		if pod.Annotations[common.AnnotationKeyNodeID] == failed.ID {
			failedPod = &pod
		}
	}
	s.Require().NotNil(failedPod)
	w.CreateWorkflowAction(wfv1.WorkflowActionSpec{Action: wfv1.ActionTypeRetry}).
		// the workflow is written as incomplete before the action succeeds
		WaitForWorkflowAction(60*time.Second, actionSucceeded).
		WaitForWorkflow(fixtures.ToBeFailed).
		Then().
		ExpectWorkflowNode(wfv1.NodeWithDisplayName("second"), func(t *testing.T, node *wfv1.NodeStatus, pod *apiv1.Pod) {
			if assert.NotNil(t, pod) {
				assert.NotEqual(t, failedPod.UID, pod.UID, "in a new pod")
			}
		})
}

func (s *WorkflowActionSuite) TestRetryRunningWorkflow() {
	s.Given().
		Workflow(actionSleepWf).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeRunning).
		CreateWorkflowAction(wfv1.WorkflowActionSpec{Action: wfv1.ActionTypeRetry}).
		WaitForWorkflowAction(30*time.Second, func(a *wfv1.WorkflowAction) bool {
			return a.Status.Phase == wfv1.WorkflowActionFailed &&
				a.Status.Reason == wfv1.WorkflowActionReasonInvalidAction
		})
}

func (s *WorkflowActionSuite) TestActionOnMissingWorkflow() {
	s.Given().
		When().
		CreateWorkflowAction(wfv1.WorkflowActionSpec{
			WorkflowRef: wfv1.WorkflowActionRef{Name: "does-not-exist"},
			Action:      wfv1.ActionTypeTerminate,
		}).
		WaitForWorkflowAction(30*time.Second, func(a *wfv1.WorkflowAction) bool {
			return a.Status.Phase == wfv1.WorkflowActionFailed &&
				a.Status.Reason == wfv1.WorkflowActionReasonWorkflowNotFound
		})
}

func (s *WorkflowActionSuite) TestActionOnCompletedWorkflow() {
	s.Given().
		Workflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  generateName: action-quick-
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: argoproj/argosay:v2
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeSucceeded).
		CreateWorkflowAction(wfv1.WorkflowActionSpec{Action: wfv1.ActionTypeTerminate}).
		WaitForWorkflowAction(30*time.Second, func(a *wfv1.WorkflowAction) bool {
			return a.Status.Phase == wfv1.WorkflowActionFailed &&
				a.Status.Reason == wfv1.WorkflowActionReasonWorkflowCompleted
		})
}

func TestWorkflowActionSuite(t *testing.T) {
	suite.Run(t, new(WorkflowActionSuite))
}
