package commands

import (
	"context"
	"fmt"
	"os"
	"os/signal"

	"github.com/argoproj/pkg/stats"
	"github.com/spf13/cobra"

	"github.com/argoproj/argo-workflows/v4/cmd/argoexec/executor"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

func NewArtifactPluginInitCommand() *cobra.Command {
	var artifactPlugin string
	command := cobra.Command{
		Use:   "artifact-plugin-init",
		Short: "Load artifacts from an artifact plugin only, as an init container",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			logger := logging.RequireLoggerFromContext(ctx)
			containerName := os.Getenv(common.EnvVarContainerName)
			includeScriptOutput := os.Getenv(common.EnvVarIncludeScriptOutput) == "true"

			// The plugin server binds its socket inside this directory, so it has to exist
			// before the server starts. If the server wins that race, bind() fails with
			// ENOENT, the server exits, and the load below waits out its full 120s timeout
			// for a socket that can never appear.
			pluginName := wfv1.ArtifactPluginName(artifactPlugin)
			if err := os.MkdirAll(pluginName.SocketDir(), 0o755); err != nil {
				return fmt.Errorf("failed to create artifact plugin socket directory: %w", err)
			}

			name, args := args[0], args[1:]
			logger.WithFields(logging.Fields{"name": name, "args": args}).Debug(ctx, "starting command")

			stop, err := startPluginServer(ctx, name, args, containerName, includeScriptOutput)
			if err != nil {
				logger.WithError(err).Error(ctx, "failed to start command")
			} else {
				defer stop()
			}
			err = loadArtifactPlugin(ctx, pluginName)
			if err != nil {
				return fmt.Errorf("%w", err)
			}
			return nil
		},
	}
	command.Flags().StringVar(&artifactPlugin, "plugin-name", "", "Artifact plugin name")
	return &command
}

// startPluginServer starts the plugin server and forwards signals to it until
// the returned function is called. It does not wait for the server, which runs
// for as long as the container does.
func startPluginServer(ctx context.Context, name string, args []string, containerName string, includeScriptOutput bool) (func(), error) {
	// Cancelling ctx on SIGTERM must not kill the server: it gets the forwarded
	// signal instead, so that it can shut down cleanly.
	command, closer, err := startCommand(context.WithoutCancel(ctx), name, args, &wfv1.Template{}, containerName, includeScriptOutput)
	if err != nil {
		return nil, err
	}
	go closer()

	signals := make(chan os.Signal, 1)
	signal.Notify(signals)
	stopForwarding := forwardSignals(ctx, signals, command.Process.Pid, false)
	return func() {
		stopForwarding()
		// Not signal.Reset, which would also drop the SIGTERM handling of main.
		signal.Stop(signals)
	}, nil
}

func loadArtifactPlugin(ctx context.Context, pluginName wfv1.ArtifactPluginName) error {
	wfExecutor := executor.Init(ctx, clientConfig, varRunArgo)
	errHandler := wfExecutor.HandleError(ctx)
	defer errHandler()
	defer stats.LogStats()

	err := wfExecutor.LoadArtifactsFromPlugin(ctx, pluginName)
	if err != nil {
		wfExecutor.AddError(ctx, err)
		return err
	}
	return nil
}
