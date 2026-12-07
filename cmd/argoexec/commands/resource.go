package commands

import (
	"github.com/spf13/cobra"

	argoexecexecutor "github.com/argoproj/argo-workflows/v4/cmd/argoexec/executor"
	wfexecutor "github.com/argoproj/argo-workflows/v4/workflow/executor"
)

func NewResourceCommand() *cobra.Command {
	command := cobra.Command{
		Use:   "resource",
		Short: "update a resource and wait for resource conditions",
		// The controller passes the action, which older versions read. This version reads it from the template.
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Returned unwrapped: main() reads the exit code with a type assertion.
			return argoexecexecutor.RunHarness(cmd.Context(), clientConfig, varRunArgo, wfexecutor.ResourceContainerRole)
		},
	}
	return &command
}
