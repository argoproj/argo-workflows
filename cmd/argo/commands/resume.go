package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/fields"

	"github.com/argoproj/argo-workflows/v4/cmd/argo/commands/client"
	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

type resumeOps struct {
	nodeFieldSelector string // --node-field-selector
	workflow          bool   // --workflow
	allNodes          string // --all-nodes
}

// namesNothing reports whether the resume names neither the workflow's own suspension nor any
// suspend node. The controller refuses such a resume while suspend nodes are waiting.
func (o resumeOps) namesNothing() bool {
	return !o.workflow && o.nodeFieldSelector == "" && o.allNodes == ""
}

// maxListedSuspendNodes bounds how many waiting suspend nodes are listed for a workflow.
const maxListedSuspendNodes = 10

func NewResumeCommand() *cobra.Command {
	var resumeArgs resumeOps

	command := &cobra.Command{
		Use:   "resume WORKFLOW1 WORKFLOW2...",
		Short: "resume zero or more workflows (opposite of suspend)",
		Long: `Resume zero or more workflows.

A workflow can be held by its own suspension (from "argo suspend", or because it was created
suspended) and by suspend nodes that are waiting. A resume says which of them it resumes.
Without --workflow, --node-field-selector or --all-nodes it resumes the workflow's own suspension,
and fails while suspend nodes are waiting, listing the command that resumes each of them.`,
		Example: `# Resume a workflow that has been suspended:

  argo resume my-wf

# Resume multiple workflows:
		
  argo resume my-wf my-other-wf my-third-wf		
		
# Resume the latest workflow:
		
  argo resume @latest
		
# Resume one waiting suspend node:

  argo resume my-wf --node-field-selector id=my-wf-1234567890

# Resume a waiting suspend node and the suspended workflow it is in:

  argo resume my-wf --workflow --node-field-selector displayName=approve

# Resume only the workflow's own suspension, leaving its suspend nodes waiting:

  argo resume my-wf --workflow

# Resume multiple workflows by node field selector:
		
  argo resume --node-field-selector inputs.parameters.myparam.value=abc		
`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 && resumeArgs.nodeFieldSelector == "" {
				return errors.New("requires either node field selector or workflow")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			ctx, apiClient, err := client.NewAPIClient(ctx)
			if err != nil {
				return err
			}
			serviceClient := apiClient.NewWorkflowServiceClient(ctx)
			namespace := client.Namespace(ctx)

			selector, err := fields.ParseSelector(resumeArgs.nodeFieldSelector)
			if err != nil {
				return fmt.Errorf("unable to parse node field selector '%s': %w", resumeArgs.nodeFieldSelector, err)
			}
			resumeArgs.nodeFieldSelector = selector.String()

			return resumeWorkflows(ctx, serviceClient, namespace, resumeArgs, args, cmd.OutOrStdout())
		},
	}
	command.Flags().StringVar(&resumeArgs.nodeFieldSelector, "node-field-selector", "", "selector of the waiting suspend nodes to resume, eg: --node-field-selector inputs.parameters.myparam.value=abc")
	command.Flags().BoolVar(&resumeArgs.workflow, "workflow", false, "resume the workflow's own suspension; on its own this leaves suspend nodes waiting")
	command.Flags().StringVar(&resumeArgs.allNodes, "all-nodes", "", "resume every waiting suspend node, including any you have not seen: to do that, pass --all-nodes="+wfv1.ResumeAllNodesAcknowledgement+". Prefer --node-field-selector")
	command.MarkFlagsMutuallyExclusive("node-field-selector", "all-nodes")
	return command
}

func resumeWorkflows(ctx context.Context, serviceClient workflowpkg.WorkflowServiceClient, namespace string, resumeArgs resumeOps, names []string, out io.Writer) error {
	if resumeArgs.allNodes != "" && resumeArgs.allNodes != wfv1.ResumeAllNodesAcknowledgement {
		return fmt.Errorf("--all-nodes resumes every waiting suspend node, including any you have not seen: to do that, pass --all-nodes=%s", wfv1.ResumeAllNodesAcknowledgement)
	}
	for _, wfName := range names {
		wf, err := serviceClient.ResumeWorkflow(ctx, &workflowpkg.WorkflowResumeRequest{
			Name:              wfName,
			Namespace:         namespace,
			NodeFieldSelector: resumeArgs.nodeFieldSelector,
			Workflow:          resumeArgs.workflow,
			AllNodes:          resumeArgs.allNodes,
		})
		if err != nil {
			if resumeArgs.namesNothing() && status.Code(err) == codes.InvalidArgument {
				if msg := waitingSuspendNodesMessage(ctx, serviceClient, namespace, wfName); msg != "" {
					return errors.New(msg)
				}
			}
			return fmt.Errorf("failed to resume %s: %w", wfName, err)
		}
		fmt.Fprintf(out, "workflow %s resumed\n", wfName)
		if held, _, _ := resumeCommands(wf); held != "" {
			fmt.Fprintf(out, "%s is still held by:\n%s", wf.Name, held)
		}
	}
	return nil
}

// waitingSuspendNodesMessage explains a refused resume that named nothing: if the workflow has
// suspend nodes waiting, it lists the command that resumes each thing holding the workflow. It is
// empty if the workflow can't be read or has none waiting, as the resume was then refused for
// another reason.
func waitingSuspendNodesMessage(ctx context.Context, serviceClient workflowpkg.WorkflowServiceClient, namespace, wfName string) string {
	wf, err := serviceClient.GetWorkflow(ctx, &workflowpkg.WorkflowGetRequest{Name: wfName, Namespace: namespace})
	if err != nil {
		return ""
	}
	commands, nodes, suspended := resumeCommands(wf)
	if nodes == 0 {
		return ""
	}
	msg := fmt.Sprintf("failed to resume %s: suspend nodes are waiting, so say what to resume:\n%s", wf.Name, commands)
	if suspended {
		msg += "Add --workflow to a node's command to resume both at once.\n"
	}
	return strings.TrimSuffix(msg, "\n")
}

// resumeCommands lists what is holding a workflow, one line each, as the command that resumes it:
// its waiting suspend nodes in name order, then the workflow's own suspension. It also returns
// how many suspend nodes are waiting and whether the workflow itself is suspended.
func resumeCommands(wf *wfv1.Workflow) (commands string, nodes int, suspended bool) {
	var waiting []wfv1.NodeStatus
	for _, node := range wf.Status.Nodes {
		if node.IsActiveSuspendNode() {
			waiting = append(waiting, node)
		}
	}
	slices.SortFunc(waiting, func(a, b wfv1.NodeStatus) int { return strings.Compare(a.Name, b.Name) })
	suspended = wf.Status.Suspended || wf.Spec.SuspendRequested()

	base := fmt.Sprintf("argo resume -n %s %s", wf.Namespace, wf.Name)
	type line struct{ command, what string }
	var lines []line
	for _, node := range waiting[:min(len(waiting), maxListedSuspendNodes)] {
		lines = append(lines, line{base + " --node-field-selector id=" + node.ID, "suspend node " + node.DisplayName})
	}
	if suspended {
		lines = append(lines, line{base + " --workflow", "the workflow's own suspension"})
	}
	width := 0
	for _, l := range lines {
		width = max(width, len(l.command))
	}
	var b strings.Builder
	for i, l := range lines {
		fmt.Fprintf(&b, "  %-*s  # %s\n", width, l.command, l.what)
		if more := len(waiting) - maxListedSuspendNodes; more > 0 && i == maxListedSuspendNodes-1 {
			fmt.Fprintf(&b, "  and %d more suspend nodes\n", more)
		}
	}
	return b.String(), len(waiting), suspended
}
