package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	apiv1 "k8s.io/api/core/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// approveNodeID is the ID of actionTargetWf's waiting suspend node.
const approveNodeID = "suspend-3422888088"

// resumeEverything is what a Resume that named nothing used to do: resume the workflow and every
// suspend node that is waiting.
var resumeEverything = wfv1.ResumeAction{Workflow: true, AllNodes: wfv1.ResumeAllNodesAcknowledgement}

// resuming sets the Resume parameters of a test action.
func resuming(resume wfv1.ResumeAction) func(*wfv1.WorkflowAction) {
	return func(a *wfv1.WorkflowAction) { a.Spec.Resume = &resume }
}

// newResumeAction is a Resume, named r1, of the workflow in actionTargetWf.
func newResumeAction(resume *wfv1.ResumeAction) *wfv1.WorkflowAction {
	return newTestAction("r1", "suspend", wfv1.ActionTypeResume, func(a *wfv1.WorkflowAction) {
		a.Spec.Resume = resume
	})
}

// suspendedWf is actionTargetWf, a workflow waiting at the suspend node "approve", with the
// workflow itself suspended too.
func suspendedWf() *wfv1.Workflow {
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	wf.Spec.Suspend = new(true)
	wf.Status.Suspended = true
	return wf
}

// withRunStep adds a step that runs a pod after the suspend node, so a test can see whether the
// workflow carried on.
func withRunStep(wf *wfv1.Workflow) *wfv1.Workflow {
	wf.Spec.Templates[0].Steps = append(wf.Spec.Templates[0].Steps, wfv1.ParallelSteps{
		Steps: []wfv1.WorkflowStep{{Name: "run", Template: "run"}},
	})
	wf.Spec.Templates = append(wf.Spec.Templates, wfv1.Template{
		Name:      "run",
		Container: &apiv1.Container{Image: "argoproj/argosay:v2"},
	})
	return wf
}

func TestResumeNamingNothingFailsWhileSuspendNodeWaits(t *testing.T) {
	for name, tt := range map[string]struct {
		wf     *wfv1.Workflow
		resume *wfv1.ResumeAction
	}{
		"NotSuspended":       {wf: wfv1.MustUnmarshalWorkflow(actionTargetWf)},
		"Suspended":          {wf: suspendedWf()},
		"EmptyResumeBlock":   {wf: suspendedWf(), resume: &wfv1.ResumeAction{}},
		"SuspendedByOldSpec": {wf: func() *wfv1.Workflow { wf := suspendedWf(); wf.Status.Suspended = false; return wf }()},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			suspended := tt.wf.Spec.SuspendRequested()
			cancel, controller := newController(ctx, tt.wf, newResumeAction(tt.resume))
			defer cancel()

			woc := newWorkflowOperationCtx(ctx, tt.wf, controller)
			woc.operate(ctx)

			a := getTestAction(t, controller, "r1")
			assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
			assert.Equal(t, wfv1.WorkflowActionReasonInvalidAction, a.Status.Reason)
			// the message names the waiting node and how to select it
			assert.Contains(t, a.Status.Message, "approve")
			assert.Contains(t, a.Status.Message, "id="+approveNodeID)
			assert.Equal(t, wfv1.NodeRunning, woc.wf.Status.Nodes.FindByDisplayName("approve").Phase)
			assert.Equal(t, suspended, woc.wf.Spec.SuspendRequested(), "a failed action must leave no partial effect")
			assert.Empty(t, woc.wf.Status.AppliedActions)
		})
	}
}

func TestResumeNamingNothingLiftsSuspensionWhenNoSuspendNodeWaits(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(freshWf)
	wf.Spec.Suspend = new(true)
	cancel, controller := newController(ctx, wf, newTestAction("r1", "fresh", wfv1.ActionTypeResume))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, "r1").Status.Phase)
	assert.False(t, woc.wf.Status.Suspended)
	assert.False(t, woc.wf.Spec.SuspendRequested())
}

func TestWorkflowResumeLeavesSuspendNodesWaiting(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := suspendedWf()
	cancel, controller := newController(ctx, wf, newResumeAction(&wfv1.ResumeAction{Workflow: true}))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, "r1").Status.Phase)
	assert.False(t, woc.wf.Status.Suspended)
	assert.False(t, woc.wf.Spec.SuspendRequested())
	assert.Equal(t, wfv1.NodeRunning, woc.wf.Status.Nodes.FindByDisplayName("approve").Phase, "only the workflow's suspension was named")
}

func TestWorkflowResumeOfUnsuspendedWorkflowIsANoOp(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(actionTargetWf)
	cancel, controller := newController(ctx, wf, newResumeAction(&wfv1.ResumeAction{Workflow: true}))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, "r1").Status.Phase, "a repeated Resume of the workflow succeeds")
	assert.Equal(t, wfv1.NodeRunning, woc.wf.Status.Nodes.FindByDisplayName("approve").Phase)
}

func TestNodeAndWorkflowResumeTogether(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := withRunStep(suspendedWf())
	cancel, controller := newController(ctx, wf, newResumeAction(&wfv1.ResumeAction{
		Workflow:          true,
		NodeFieldSelector: "id=" + approveNodeID,
	}))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, "r1").Status.Phase)
	assert.Equal(t, wfv1.NodeSucceeded, woc.wf.Status.Nodes.FindByDisplayName("approve").Phase)
	assert.False(t, woc.wf.Status.Suspended)
	assert.False(t, woc.wf.Spec.SuspendRequested())
	assert.NotNil(t, woc.wf.Status.Nodes.FindByDisplayName("run"), "the workflow carries on in the same reconcile")
}

func TestNodeAndWorkflowResumeFailsAsOne(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := suspendedWf()
	cancel, controller := newController(ctx, wf, newResumeAction(&wfv1.ResumeAction{
		Workflow:          true,
		NodeFieldSelector: "displayName=nonexistent",
	}))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	a := getTestAction(t, controller, "r1")
	assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
	assert.Contains(t, a.Status.Message, "no suspend nodes matching")
	assert.True(t, woc.wf.Status.Suspended, "a failed action must leave no partial effect")
	assert.True(t, woc.wf.Spec.SuspendRequested(), "a failed action must leave no partial effect")
}

func TestAllNodesResume(t *testing.T) {
	for name, tt := range map[string]struct {
		workflow      bool
		wantSuspended bool
	}{
		"NodesOnly":        {workflow: false, wantSuspended: true},
		"NodesAndWorkflow": {workflow: true, wantSuspended: false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			wf := suspendedWf()
			cancel, controller := newController(ctx, wf, newResumeAction(&wfv1.ResumeAction{
				Workflow: tt.workflow,
				AllNodes: wfv1.ResumeAllNodesAcknowledgement,
			}))
			defer cancel()

			woc := newWorkflowOperationCtx(ctx, wf, controller)
			woc.operate(ctx)

			assert.Equal(t, wfv1.WorkflowActionSucceeded, getTestAction(t, controller, "r1").Status.Phase)
			assert.Equal(t, wfv1.NodeSucceeded, woc.wf.Status.Nodes.FindByDisplayName("approve").Phase)
			assert.Equal(t, tt.wantSuspended, woc.wf.Status.Suspended)
			assert.Equal(t, tt.wantSuspended, woc.wf.Spec.SuspendRequested())
		})
	}
}

func TestInvalidResumeIsRejectedByTheController(t *testing.T) {
	// admission is not the only way an action reaches the controller, so it checks again
	for name, tt := range map[string]struct {
		resume  *wfv1.ResumeAction
		message string
	}{
		"AllNodesWithoutTheAcknowledgement": {&wfv1.ResumeAction{AllNodes: "true"}, wfv1.ResumeAllNodesAcknowledgement},
		"AllNodesWithASelector":             {&wfv1.ResumeAction{AllNodes: wfv1.ResumeAllNodesAcknowledgement, NodeFieldSelector: "displayName=approve"}, "cannot be combined"},
		"OutputParametersWithoutASelector":  {&wfv1.ResumeAction{Workflow: true, OutputParameters: map[string]string{"approved": "true"}}, "requires a nodeFieldSelector"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			wf := suspendedWf()
			cancel, controller := newController(ctx, wf, newResumeAction(tt.resume))
			defer cancel()

			woc := newWorkflowOperationCtx(ctx, wf, controller)
			woc.operate(ctx)

			a := getTestAction(t, controller, "r1")
			assert.Equal(t, wfv1.WorkflowActionFailed, a.Status.Phase)
			assert.Equal(t, wfv1.WorkflowActionReasonInvalidAction, a.Status.Reason)
			assert.Contains(t, a.Status.Message, tt.message)
			assert.True(t, woc.wf.Status.Suspended)
			assert.Equal(t, wfv1.NodeRunning, woc.wf.Status.Nodes.FindByDisplayName("approve").Phase)
		})
	}
}
