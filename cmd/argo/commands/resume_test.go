package commands

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
	workflowmocks "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow/mocks"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// heldWorkflow is a workflow named my-wf in the argo namespace, waiting at the given suspend
// nodes and, if suspended, with the workflow itself suspended too.
func heldWorkflow(suspended bool, waiting ...string) *wfv1.Workflow {
	wf := &wfv1.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "my-wf", Namespace: "argo"},
		Status:     wfv1.WorkflowStatus{Suspended: suspended, Nodes: wfv1.Nodes{}},
	}
	for _, name := range waiting {
		id := "my-wf-" + name
		wf.Status.Nodes[id] = wfv1.NodeStatus{ID: id, Name: "my-wf." + name, DisplayName: name, Type: wfv1.NodeTypeSuspend, Phase: wfv1.NodeRunning}
	}
	// a node that isn't waiting is never listed
	wf.Status.Nodes["my-wf-done"] = wfv1.NodeStatus{ID: "my-wf-done", DisplayName: "done", Type: wfv1.NodeTypeSuspend, Phase: wfv1.NodeSucceeded}
	return wf
}

func TestResumeRequest(t *testing.T) {
	for name, tt := range map[string]struct {
		ops  resumeOps
		want *workflowpkg.WorkflowResumeRequest
	}{
		"NamingNothing": {resumeOps{}, &workflowpkg.WorkflowResumeRequest{Name: "my-wf", Namespace: "argo"}},
		"Workflow":      {resumeOps{workflow: true}, &workflowpkg.WorkflowResumeRequest{Name: "my-wf", Namespace: "argo", Workflow: true}},
		"Node":          {resumeOps{nodeFieldSelector: "id=my-wf-approve"}, &workflowpkg.WorkflowResumeRequest{Name: "my-wf", Namespace: "argo", NodeFieldSelector: "id=my-wf-approve"}},
		"NodeAndWorkflow": {
			resumeOps{nodeFieldSelector: "id=my-wf-approve", workflow: true},
			&workflowpkg.WorkflowResumeRequest{Name: "my-wf", Namespace: "argo", NodeFieldSelector: "id=my-wf-approve", Workflow: true},
		},
		"AllNodes": {
			resumeOps{allNodes: wfv1.ResumeAllNodesAcknowledgement},
			&workflowpkg.WorkflowResumeRequest{Name: "my-wf", Namespace: "argo", AllNodes: wfv1.ResumeAllNodesAcknowledgement},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := &workflowmocks.WorkflowServiceClient{}
			c.On("ResumeWorkflow", mock.Anything, tt.want).Return(heldWorkflow(false), nil)
			out := &bytes.Buffer{}

			err := resumeWorkflows(logging.TestContext(t.Context()), c, "argo", tt.ops, []string{"my-wf"}, out)

			require.NoError(t, err)
			c.AssertExpectations(t)
			assert.Equal(t, "workflow my-wf resumed\n", out.String())
		})
	}
}

func TestResumeAllNodesNeedsTheAcknowledgement(t *testing.T) {
	c := &workflowmocks.WorkflowServiceClient{}

	err := resumeWorkflows(logging.TestContext(t.Context()), c, "argo", resumeOps{allNodes: "true"}, []string{"my-wf"}, &bytes.Buffer{})

	require.ErrorContains(t, err, "--all-nodes="+wfv1.ResumeAllNodesAcknowledgement)
	c.AssertNotCalled(t, "ResumeWorkflow")
}

func TestResumeNamingNothingFailsWithTheCommandsToRun(t *testing.T) {
	refused := status.Error(codes.InvalidArgument, "suspend nodes are waiting, so the Resume must name what it resumes")
	for name, tt := range map[string]struct {
		wf   *wfv1.Workflow
		want string
	}{
		"SuspendNodesWaiting": {
			heldWorkflow(false, "approve-prod", "approve-staging"),
			`failed to resume my-wf: suspend nodes are waiting, so say what to resume:
  argo resume -n argo my-wf --node-field-selector id=my-wf-approve-prod     # suspend node approve-prod
  argo resume -n argo my-wf --node-field-selector id=my-wf-approve-staging  # suspend node approve-staging`,
		},
		"SuspendedToo": {
			heldWorkflow(true, "approve"),
			`failed to resume my-wf: suspend nodes are waiting, so say what to resume:
  argo resume -n argo my-wf --node-field-selector id=my-wf-approve  # suspend node approve
  argo resume -n argo my-wf --workflow                              # the workflow's own suspension
Add --workflow to a node's command to resume both at once.`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := &workflowmocks.WorkflowServiceClient{}
			c.On("ResumeWorkflow", mock.Anything, mock.Anything).Return(nil, refused)
			c.On("GetWorkflow", mock.Anything, &workflowpkg.WorkflowGetRequest{Name: "@latest", Namespace: "argo"}).Return(tt.wf, nil)

			err := resumeWorkflows(logging.TestContext(t.Context()), c, "argo", resumeOps{}, []string{"@latest"}, &bytes.Buffer{})

			// the commands name the workflow @latest resolved to
			require.EqualError(t, err, tt.want)
		})
	}
}

func TestResumeFailureWithoutWaitingNodesIsReportedAsIs(t *testing.T) {
	for name, tt := range map[string]struct {
		ops     resumeOps
		err     error
		getsWf  bool
		wantErr string
	}{
		"NotFound": {
			resumeOps{}, status.Error(codes.NotFound, "workflows.argoproj.io \"my-wf\" not found"), false,
			`failed to resume my-wf: rpc error: code = NotFound desc = workflows.argoproj.io "my-wf" not found`,
		},
		"NamedSomething": {
			resumeOps{nodeFieldSelector: "id=nope"}, status.Error(codes.InvalidArgument, "no suspend nodes matching nodeFieldSelector: id=nope"), false,
			"failed to resume my-wf: rpc error: code = InvalidArgument desc = no suspend nodes matching nodeFieldSelector: id=nope",
		},
		"NothingWaiting": {
			resumeOps{}, status.Error(codes.InvalidArgument, "something else"), true,
			"failed to resume my-wf: rpc error: code = InvalidArgument desc = something else",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := &workflowmocks.WorkflowServiceClient{}
			c.On("ResumeWorkflow", mock.Anything, mock.Anything).Return(nil, tt.err)
			c.On("GetWorkflow", mock.Anything, mock.Anything).Return(heldWorkflow(true), nil)

			err := resumeWorkflows(logging.TestContext(t.Context()), c, "argo", tt.ops, []string{"my-wf"}, &bytes.Buffer{})

			require.EqualError(t, err, tt.wantErr)
			if !tt.getsWf {
				c.AssertNotCalled(t, "GetWorkflow")
			}
		})
	}
}

func TestResumeSaysWhatStillHoldsTheWorkflow(t *testing.T) {
	for name, tt := range map[string]struct {
		ops  resumeOps
		wf   *wfv1.Workflow // as the server returns it after the resume
		want string
	}{
		"WorkflowResumedWithNodesWaiting": {
			resumeOps{workflow: true}, heldWorkflow(false, "approve"),
			`workflow my-wf resumed
my-wf is still held by:
  argo resume -n argo my-wf --node-field-selector id=my-wf-approve  # suspend node approve
`,
		},
		"NodeResumedInASuspendedWorkflow": {
			resumeOps{nodeFieldSelector: "id=my-wf-done"}, heldWorkflow(true),
			`workflow my-wf resumed
my-wf is still held by:
  argo resume -n argo my-wf --workflow  # the workflow's own suspension
`,
		},
		"SuspendedByAnOldClient": {
			resumeOps{nodeFieldSelector: "id=my-wf-done"},
			func() *wfv1.Workflow { wf := heldWorkflow(false); wf.Spec.Suspend = new(true); return wf }(),
			`workflow my-wf resumed
my-wf is still held by:
  argo resume -n argo my-wf --workflow  # the workflow's own suspension
`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := &workflowmocks.WorkflowServiceClient{}
			c.On("ResumeWorkflow", mock.Anything, mock.Anything).Return(tt.wf, nil)
			out := &bytes.Buffer{}

			err := resumeWorkflows(logging.TestContext(t.Context()), c, "argo", tt.ops, []string{"my-wf"}, out)

			require.NoError(t, err)
			assert.Equal(t, tt.want, out.String())
		})
	}
}

func TestResumeListsAtMostTenWaitingNodes(t *testing.T) {
	names := []string{"g00", "g01", "g02", "g03", "g04", "g05", "g06", "g07", "g08", "g09", "g10", "g11"}
	c := &workflowmocks.WorkflowServiceClient{}
	c.On("ResumeWorkflow", mock.Anything, mock.Anything).Return(heldWorkflow(false, names...), nil)
	out := &bytes.Buffer{}

	err := resumeWorkflows(logging.TestContext(t.Context()), c, "argo", resumeOps{workflow: true}, []string{"my-wf"}, out)

	require.NoError(t, err)
	assert.Contains(t, out.String(), "# suspend node g09\n")
	assert.NotContains(t, out.String(), "g10")
	assert.Contains(t, out.String(), "  and 2 more suspend nodes\n")
}
