package executor

import (
	"context"
	"time"

	"github.com/argoproj/pkg/stats"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/argoproj/argo-workflows/v4/util/env"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	pprofutil "github.com/argoproj/argo-workflows/v4/util/pprof"
	"github.com/argoproj/argo-workflows/v4/workflow/executor"
)

// PodSource yields the one task a classic pod runs, described by the pod's
// environment, then is exhausted.
type PodSource struct {
	// VarRunArgo is the pod's shared directory.
	VarRunArgo string
	done       bool
}

var _ executor.TaskSource = &PodSource{}

func (s *PodSource) Next(ctx context.Context) (executor.Task, bool, error) {
	if s.done {
		return executor.Task{}, false, nil
	}
	s.done = true
	cfg := TaskConfigFromEnv(s.VarRunArgo)
	logging.RequireLoggerFromContext(ctx).
		WithField("templateName", cfg.Template.Name).
		WithField("includeScriptOutput", cfg.IncludeScriptOutput).
		WithField("deadline", cfg.Deadline).
		Info(ctx, "Executor initialized")
	return executor.Task{Config: cfg, Paths: PodPaths(s.VarRunArgo)}, true, nil
}

// podSink returns the result sink for a pod's task: its WorkflowTaskResult,
// with failures reported through the termination log.
func podSink(process *executor.Process) func(executor.Task) executor.ResultSink {
	return func(task executor.Task) executor.ResultSink {
		return process.NewTaskResultSink(task.Config)
	}
}

// RunHarness runs the pod's task through role: the composition root for
// the init, wait, supervisor and resource commands. The task's spans continue the
// trace context the controller gave the pod, which the task carries
// (executor.TaskConfig.TraceContext).
func RunHarness(ctx context.Context, clientConfig clientcmd.ClientConfig, varRunArgo string, role executor.Role) error {
	process := InitProcess(ctx, clientConfig)
	stopProcess := startProcess(ctx, process)
	defer stopProcess()
	// Off unless ARGO_PPROF is set. The aux container outlives the main one,
	// so a leak here shows up as the container being OOMKilled after the step
	// has already succeeded, with no in-process evidence of what grew.
	_ = startPprof(ctx)
	h := &executor.Harness{
		Process: process,
		Source:  &PodSource{VarRunArgo: varRunArgo},
		Sink:    podSink(process),
		Role:    role,
	}
	return h.Run(ctx)
}

// startProcess starts logging process's stats every five minutes, and
// returns what stops it: the stats are logged once more and tracing shut
// down.
func startProcess(ctx context.Context, process *executor.Process) (stop func()) {
	stats.StartStatsTicker(5 * time.Minute)
	return func() {
		stats.LogStats()
		if err := process.Tracing.Shutdown(context.WithoutCancel(ctx)); err != nil {
			logging.RequireLoggerFromContext(ctx).WithError(err).Error(ctx, "Failed to shutdown tracing")
		}
	}
}

// startPprof serves the pprof endpoints when ARGO_PPROF is set, and returns
// the address it bound, or "" when they are off or the port could not be
// taken. Every init, wait and supervisor container calls it, so when they are
// off it does nothing and logs nothing.
func startPprof(ctx context.Context) string {
	if !pprofutil.Enabled() {
		return ""
	}
	pprofutil.Init(ctx)
	return pprofutil.ListenLoopback(ctx, pprofPort())
}

// pprofPort is the port ListenLoopback binds when ARGO_PPROF is set. It is
// configurable because this process shares a network namespace with the user's
// own containers and kubelet starts it first, so binding the default here can
// take it away from one of theirs.
func pprofPort() string {
	return env.LookupEnvStringOr("ARGO_PPROF_PORT", "6060")
}
