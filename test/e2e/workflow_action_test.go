//go:build functional

package e2e

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/test/e2e/fixtures"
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
