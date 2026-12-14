package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/argoproj/argo-workflows/v4/util/logging"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes"
	restclient "k8s.io/client-go/rest"

	"github.com/argoproj/argo-workflows/v4"
	argoexecex "github.com/argoproj/argo-workflows/v4/cmd/argoexec/executor"
	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	executorplugins "github.com/argoproj/argo-workflows/v4/pkg/plugins/executor"
	"github.com/argoproj/argo-workflows/v4/util/env"
	"github.com/argoproj/argo-workflows/v4/util/logs"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/executor"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/actoragent"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/plugins/rpc"
	"github.com/argoproj/argo-workflows/v4/workflow/tracing"
)

func NewAgentCommand() *cobra.Command {
	cmd := cobra.Command{
		Use:          "agent",
		SilenceUsage: true, // this prevents confusing usage message being printed on error
	}
	cmd.AddCommand(NewAgentInitCommand())
	cmd.AddCommand(NewAgentMainCommand())
	return &cmd
}

func NewAgentInitCommand() *cobra.Command {
	return &cobra.Command{
		Use: "init",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			logger := logging.RequireLoggerFromContext(ctx)

			for _, name := range getPluginNames(ctx) {
				filename := tokenFilename(name)
				logger.WithField("plugin", name).
					WithField("filename", filename).
					Info(ctx, "creating token file for plugin")
				if err := os.Mkdir(filepath.Dir(filename), 0o770); err != nil {
					return err
				}
				token := rand.String(32) // this could have 26^32 ~= 2 x 10^45  possible values, not guessable in reasonable time
				if err := os.WriteFile(filename, []byte(token), 0o440); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func tokenFilename(name string) string {
	return filepath.Join(common.VarRunArgoPath, name, "token")
}

func getPluginNames(ctx context.Context) []string {
	var names []string
	if err := json.Unmarshal([]byte(os.Getenv(common.EnvVarPluginNames)), &names); err != nil {
		logging.RequireLoggerFromContext(ctx).WithError(err).Error(ctx, "Failed to unmarshal plugin names")
		os.Exit(1)
	}
	return names
}

func getPluginAddresses(ctx context.Context) []string {
	var addresses []string
	if err := json.Unmarshal([]byte(os.Getenv(common.EnvVarPluginAddresses)), &addresses); err != nil {
		logging.RequireLoggerFromContext(ctx).WithError(err).Error(ctx, "Failed to unmarshal plugin addresses")
		os.Exit(1)
	}
	return addresses
}

// agentActorOptions are `argoexec agent main`'s flags for serving the
// workflow's actors (package actoragent). Beta.
type agentActorOptions struct {
	port        int
	issuerURL   string
	trustBundle string
	audience    string
	urlLifetime time.Duration
}

func NewAgentMainCommand() *cobra.Command {
	var actorOpts agentActorOptions
	command := &cobra.Command{
		Use: "main",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			ae, process := initAgentExecutor(ctx)
			defer func() {
				if err := process.Tracing.Shutdown(context.WithoutCancel(ctx)); err != nil {
					logging.RequireLoggerFromContext(ctx).WithError(err).Error(ctx, "Failed to shutdown tracing")
				}
			}()
			if actorOpts.port == 0 {
				return ae.Agent(ctx)
			}
			return runAgentServingActors(ctx, ae.Agent, func(ctx context.Context) (func(), error) {
				return serveActors(ctx, ae, process, actorOpts)
			})
		},
	}
	command.Flags().IntVar(&actorOpts.port, "actor-port", 0, "port to serve the workflow's actors on; 0 serves none (beta)")
	command.Flags().StringVar(&actorOpts.issuerURL, "actor-issuer-url", "", "URL of the issuer of actor tokens, whose keys are found through its OpenID discovery document")
	command.Flags().StringVar(&actorOpts.trustBundle, "actor-trust-bundle", "", "PEM bundle that verifies the actor token issuer's TLS certificate; empty for the system's roots")
	command.Flags().StringVar(&actorOpts.audience, "actor-audience", "", "audience every actor token must have; the controller sets it")
	command.Flags().DurationVar(&actorOpts.urlLifetime, "actor-signed-url-lifetime", config.DefaultActorsSignedURLLifetime, "longest an actor step's artifact URL stays valid; a step's URLs expire at its deadline plus grace period if sooner")
	return command
}

// runAgentServingActors runs agent, the HTTP and plugin task agent, while
// serve serves the workflow's actors.
//
// When agent fails, for example because its task set watch did, the
// listener stops and the error is returned, so the container exits and is
// restarted. When agent returns because the workflow completed, the
// listener keeps serving until ctx ends, at SIGTERM: the workflow
// controller deletes argo-agent only once it has removed the workflow's
// actors finalizer, and until then the control long polls of the actor
// steps still running must keep reaching argo-agent, which answers them
// 410 Gone once their tasks leave the task set: that is their interrupt.
func runAgentServingActors(ctx context.Context, agent func(context.Context) error, serve func(context.Context) (stop func(), err error)) error {
	serveCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop, err := serve(serveCtx)
	if err != nil {
		return err
	}
	err = agent(ctx)
	if err == nil {
		logger := logging.RequireLoggerFromContext(ctx)
		logger.Info(ctx, "Serving actors until argo-agent is deleted, once the workflow's actors finalizer is removed")
		<-ctx.Done()
	}
	cancel()
	stop()
	return err
}

// serveActors starts serving the workflow's actors until ctx ends. stop
// waits for the listener to stop.
func serveActors(ctx context.Context, ae *executor.AgentExecutor, process *executor.Process, opts agentActorOptions) (stop func(), err error) {
	logger := logging.RequireLoggerFromContext(ctx)
	workflowUID := os.Getenv(common.EnvVarWorkflowUID)
	if opts.audience == "" {
		return nil, errors.New("--actor-audience is required to serve actors")
	}
	audience := opts.audience
	namespace, _, err := clientConfig.Namespace()
	if err != nil {
		return nil, err
	}
	server, err := actoragent.New(actoragent.Config{
		Namespace:    namespace,
		WorkflowName: ae.WorkflowName,
		WorkflowUID:  types.UID(workflowUID),
		InstanceID:   os.Getenv(common.EnvVarInstanceID),
		IssuerURL:    opts.issuerURL,
		TrustBundle:  opts.trustBundle,
		Audience:     audience,
		Client:       ae.WorkflowInterface,
		// The agent's own client: it runs as the workflow's service
		// account, which reads the artifact repository's Secrets.
		KubeClient:        process.ClientSet,
		SignedURLLifetime: opts.urlLifetime,
	})
	if err != nil {
		return nil, fmt.Errorf("cannot serve actors: %w", err)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", fmt.Sprintf(":%d", opts.port))
	if err != nil {
		return nil, fmt.Errorf("cannot serve actors: %w", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := server.Serve(ctx, listener); err != nil {
			logger.WithError(err).Error(ctx, "Stopped serving actors")
		}
	}()
	return func() { <-done }, nil
}

func initAgentExecutor(ctx context.Context) (*executor.AgentExecutor, *executor.Process) {
	version := argo.GetVersion()
	logger := logging.RequireLoggerFromContext(ctx)
	logger.WithFields(logging.Fields{"version": version.Version}).Info(ctx, "Starting Workflow Executor")
	config, err := clientConfig.ClientConfig()
	argoexecex.CheckErr(err)

	config = restclient.AddUserAgent(config, fmt.Sprintf("argo-workflows/%s argo-executor/%s", version.Version, "agent Executor"))

	logs.AddK8SLogTransportWrapper(ctx, config) // lets log all request as we should typically do < 5 per pod, so this is will show up problems
	tracing.AddTracingTransportWrapper(ctx, config)

	namespace, _, err := clientConfig.Namespace()
	argoexecex.CheckErr(err)

	clientSet, err := kubernetes.NewForConfig(config)
	argoexecex.CheckErr(err)

	restClient := clientSet.RESTClient()

	workflowName, ok := os.LookupEnv(common.EnvVarWorkflowName)
	if !ok {
		logger.Error(ctx, fmt.Sprintf("Unable to determine workflow name from environment variable %s", common.EnvVarWorkflowName))
		os.Exit(1)
	}
	workflowUID, ok := os.LookupEnv(common.EnvVarWorkflowUID)
	if !ok {
		logger.Error(ctx, fmt.Sprintf("Unable to determine workflow Uid from environment variable %s", common.EnvVarWorkflowUID))
		os.Exit(1)
	}

	addresses := getPluginAddresses(ctx)
	names := getPluginNames(ctx)
	var plugins []executorplugins.TemplateExecutor
	for i, address := range addresses {
		name := names[i]
		filename := tokenFilename(name)
		logger.WithField("plugin", name).
			WithField("filename", filename).
			Info(ctx, "loading token file for plugin")
		data, readErr := os.ReadFile(filename)
		if readErr != nil {
			logger.WithError(readErr).Error(ctx, "Failed to read token file")
			os.Exit(1)
		}
		plugins = append(plugins, rpc.New(address, string(data)))
	}

	taskWorkers := env.LookupEnvIntOr(ctx, common.EnvAgentTaskWorkers, 16)
	requeueTime := env.LookupEnvDurationOr(ctx, common.EnvAgentPatchRate, 10*time.Second)

	process, err := executor.NewProcess(
		ctx,
		clientSet,
		nil, // agent results go to the task set, not to task results
		restClient,
		// agent tasks run no containers
		func(executor.TaskPaths) executor.ContainerRuntimeExecutor { return nil },
		executor.ProcessConfig{
			Namespace:       namespace,
			ExecutorPlugins: plugins,
		},
	)
	argoexecex.CheckErr(err)

	return executor.NewAgentExecutor(process, versioned.NewForConfigOrDie(config), workflowName, workflowUID, taskWorkers, requeueTime), process
}
