package commands

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/retry"
	"github.com/argoproj/argo-workflows/v4/workflow/executor"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/actor"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/emissary"
)

// actorDefaultGracePeriod is the grace period of an actor's task that has
// none of its own, a pod's default terminationGracePeriodSeconds.
const actorDefaultGracePeriod = 30 * time.Second

// actorOptions are `argoexec actor`'s flags.
type actorOptions struct {
	agentURL string
	nameFile string
	listen   string
	tasksDir string
}

// NewActorCommand returns `argoexec actor`, the executor inside an Agent
// Substrate actor: it pulls the actor's tasks from the workflow's argo-agent
// and runs each, one at a time, until the actor is deleted. It never exits
// on its own, and survives SIGTERM, because Substrate treats an exited
// process as a crashed actor. EXPERIMENTAL and not yet functional.
func NewActorCommand() *cobra.Command {
	var opts actorOptions
	command := &cobra.Command{
		Use:   "actor",
		Short: "Run an actor's tasks, pulled from the workflow's argo-agent (EXPERIMENTAL, not yet functional)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runActor(cmd.Context(), opts)
		},
	}
	command.Flags().StringVar(&opts.agentURL, "agent-url", "", "argo-agent's base URL; "+actor.AgentKeyPlaceholder+" in it is replaced by the agent key from the actor's name")
	command.Flags().StringVar(&opts.nameFile, "name-file", "", "file holding the actor's name, read for every request when --agent-url contains "+actor.AgentKeyPlaceholder)
	command.Flags().StringVar(&opts.listen, "listen", ":80", "address to serve "+actor.ReadyzPath+" on")
	command.Flags().StringVar(&opts.tasksDir, "tasks-dir", "/argo-tasks", "directory each task gets a directory tree of its own beneath")
	_ = command.MarkFlagRequired("agent-url")
	return command
}

func runActor(ctx context.Context, opts actorOptions) error {
	// The actor's tasks run on a context SIGTERM never ends: argoexec's root
	// context ends on SIGTERM (main.go).
	ctx = context.WithoutCancel(ctx)
	stop := dropSIGTERM(ctx)
	defer stop()
	workingDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("get the working directory: %w", err)
	}
	// No API clients: an actor reaches the cluster only through argo-agent.
	process, err := executor.NewProcess(ctx, nil, nil, nil,
		func(paths executor.TaskPaths) executor.ContainerRuntimeExecutor {
			// Reads the outputs the actor's executor staged for the task as
			// a pod's emissary stages them.
			return emissary.New(paths.VarRunArgo)
		},
		executor.ProcessConfig{
			TerminationGracePeriod: actorDefaultGracePeriod,
			RetryBackoff:           retry.ExecutorRetry(ctx),
			TaskResultRetryTimeout: retry.ExecutorTaskResultRetryTimeout(ctx),
			Actor:                  executor.ActorProcessConfig{Environ: os.Environ(), WorkingDir: workingDir},
		})
	if err != nil {
		return err
	}
	defer func() {
		if shutdownErr := process.Tracing.Shutdown(ctx); shutdownErr != nil {
			logging.RequireLoggerFromContext(ctx).WithError(shutdownErr).Error(ctx, "Failed to shutdown tracing")
		}
	}()
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", opts.listen)
	if err != nil {
		return fmt.Errorf("listen for %s: %w", actor.ReadyzPath, err)
	}
	return actor.Run(ctx, process, actor.Config{
		Client:   &actor.Client{AgentURL: opts.agentURL, NameFile: opts.nameFile},
		Listener: listener,
		TasksDir: opts.tasksDir,
	})
}

// dropSIGTERM makes SIGTERM do nothing but say so, until stop is called.
// It catches SIGTERM with signal.Notify, never signal.Ignore: an ignored
// signal stays ignored across fork and exec, so every task's command would
// ignore SIGTERM too, and stopping it would always wait for SIGKILL.
func dropSIGTERM(ctx context.Context) (stop func()) {
	logger := logging.RequireLoggerFromContext(ctx)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	stopLogging := goUntilStopped(ctx, func(ctx context.Context) {
		for {
			select {
			case <-ctx.Done():
				return
			case <-signals:
				logger.Info(ctx, "Ignoring SIGTERM: an actor's executor runs until the actor is deleted")
			}
		}
	})
	return func() {
		signal.Stop(signals)
		stopLogging()
	}
}
