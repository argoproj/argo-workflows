package commands

import (
	"context"
	"encoding/json"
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
// workflow's actors (package actoragent).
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
			return runAgentServingActors(ctx, ae.Agent, func(ctx context.Context) (<-chan error, error) {
				return serveActors(ctx, ae, process, actorOpts)
			})
		},
	}
	command.Flags().IntVar(&actorOpts.port, "actor-port", 0, "port to serve the workflow's actors on; 0 serves none")
	command.Flags().StringVar(&actorOpts.issuerURL, "actor-issuer-url", "", "URL of the issuer of actor tokens, whose keys are found through its OpenID discovery document")
	command.Flags().StringVar(&actorOpts.trustBundle, "actor-trust-bundle", "", "PEM bundle that verifies the actor token issuer's TLS certificate; empty for the system's roots")
	command.Flags().StringVar(&actorOpts.audience, "actor-audience", "", "audience every actor token must have; the controller sets it")
	command.Flags().DurationVar(&actorOpts.urlLifetime, "actor-signed-url-lifetime", config.DefaultActorsSignedURLLifetime, "longest an actor step's artifact URL stays valid; a step's URLs expire soon after its deadline plus grace period if sooner")
	return command
}

// runAgentServingActors runs agent, the HTTP and plugin task agent, while
// serve serves the workflow's actors.
//
// When either fails, for example because the task set watch or the actor
// listener did, the other stops and the error is returned, so the container
// exits and is restarted. When agent returns because the workflow
// completed, the listener keeps serving until ctx ends, at SIGTERM: the
// workflow controller deletes argo-agent only once it has removed the
// workflow's actors finalizer. A workflow completes once its interrupted
// actor steps have reported or their grace period is over. The executor of
// one that still hasn't stopped can reach argo-agent until it is deleted,
// and is answered 410 Gone on its control long poll: that is its interrupt.
func runAgentServingActors(ctx context.Context, agent func(context.Context) error, serve func(context.Context) (<-chan error, error)) error {
	listenCtx, stopListening := context.WithCancel(ctx)
	defer stopListening()
	stopped, err := serve(listenCtx)
	if err != nil {
		return err
	}
	agentCtx, stopAgent := context.WithCancel(ctx)
	defer stopAgent()
	agentDone := make(chan error, 1)
	go func() { agentDone <- agent(agentCtx) }()
	select {
	case err := <-agentDone:
		if err != nil {
			stopListening()
			// The agent's failure is the one to report: the listener only
			// stopped because of it.
			if listenErr := <-stopped; listenErr != nil {
				logging.RequireLoggerFromContext(ctx).WithError(listenErr).Warn(ctx, "Stopped serving actors")
			}
			return err
		}
		logging.RequireLoggerFromContext(ctx).Info(ctx, "Serving actors until argo-agent is deleted, once the workflow's actors finalizer is removed")
		// Until ctx ends, when it stops with no error, or it fails.
		if listenErr := <-stopped; listenErr != nil {
			return fmt.Errorf("stopped serving actors: %w", listenErr)
		}
		return nil
	case listenErr := <-stopped:
		stopAgent()
		agentErr := <-agentDone
		if listenErr == nil {
			// ctx ended.
			return agentErr
		}
		return fmt.Errorf("stopped serving actors: %w", listenErr)
	}
}

// serveActors starts serving the workflow's actors until ctx ends. The
// channel receives the error the listener stops with: nil once ctx ended.
func serveActors(ctx context.Context, ae *executor.AgentExecutor, process *executor.Process, opts agentActorOptions) (<-chan error, error) {
	workflowUID := os.Getenv(common.EnvVarWorkflowUID)
	namespace, _, err := clientConfig.Namespace()
	if err != nil {
		return nil, err
	}
	// Its informers are generated and take no context: Serve runs them
	// with ctx.
	//nolint:contextcheck
	server, err := actoragent.New(actoragent.Config{
		Namespace:    namespace,
		WorkflowName: ae.WorkflowName,
		WorkflowUID:  types.UID(workflowUID),
		InstanceID:   os.Getenv(common.EnvVarInstanceID),
		IssuerURL:    opts.issuerURL,
		TrustBundle:  opts.trustBundle,
		Audience:     opts.audience,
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
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(ctx, listener) }()
	return stopped, nil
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
