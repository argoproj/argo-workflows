package actor

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"time"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/executor"
)

// Defaults for Config.
const (
	// DefaultPollWait is how long argo-agent may hold a long poll.
	DefaultPollWait = 30 * time.Second
	// DefaultRetryInterval is how long the executor waits before it polls
	// again after a failed poll, or after argo-agent offered a task it has
	// already run.
	DefaultRetryInterval = 5 * time.Second
)

// Config is how an actor's executor finds argo-agent and keeps its
// tasks' files.
type Config struct {
	// Client calls argo-agent.
	Client *Client
	// Listener is where the executor serves ReadyzPath.
	Listener net.Listener
	// TasksDir is where each task gets a directory tree of its own
	// (executor.ActorTaskPaths), removed once the task is over.
	TasksDir string
	// PollWait is how long argo-agent may hold a long poll; zero means
	// DefaultPollWait.
	PollWait time.Duration
	// RetryInterval is how long to wait before polling again after a
	// failure or a task already run; zero means DefaultRetryInterval.
	RetryInterval time.Duration
}

// Run runs the actor's tasks, one at a time, until ctx ends: it serves
// ReadyzPath on Listener, then takes each task argo-agent hands it and runs
// it through executor.ActorRole. A task's failure is reported through its
// result and never ends the loop. An actor whose executor exits is
// crashed, so the caller's ctx must not end on SIGTERM.
func Run(ctx context.Context, process *executor.Process, cfg Config) error {
	logger := logging.RequireLoggerFromContext(ctx)
	var ready atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+ReadyzPath, func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			http.Error(w, "not taking tasks yet", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := server.Serve(cfg.Listener); !errors.Is(err, http.ErrServerClosed) {
			logger.WithError(err).Error(ctx, "Stopped serving "+ReadyzPath)
		}
	}()
	defer func() { _ = server.Close() }()

	src := &Source{
		Client:        cfg.Client,
		TasksDir:      cfg.TasksDir,
		PollWait:      cfg.PollWait,
		RetryInterval: cfg.RetryInterval,
	}
	defer src.endCurrent()
	ready.Store(true)
	logger.WithField("readyz", cfg.Listener.Addr().String()).Info(ctx, "Taking the actor's tasks")
	h := &executor.Harness{Process: process, Source: src, Sink: src.Sink(process), Role: executor.ActorRole}
	// The harness returns only once ctx ends; each task's own failure is in
	// its result.
	_ = h.Run(ctx)
	return ctx.Err()
}

// Source yields the tasks argo-agent hands the actor, each once: a task
// argo-agent offers again, as after its restart, is never run again. If its
// result couldn't be written, it is written again instead.
type Source struct {
	Client        *Client
	TasksDir      string
	PollWait      time.Duration
	RetryInterval time.Duration

	// seen holds the channel of every task taken, by node ID. Only the
	// task source's caller, the harness, uses it, one task at a time.
	seen    map[string]*taskChannel
	current *taskChannel
}

var _ executor.TaskSource = &Source{}

// Next returns the next task argo-agent hands the actor, waiting for one
// until ctx ends, and then returns ok=false.
func (s *Source) Next(ctx context.Context) (executor.Task, bool, error) {
	logger := logging.RequireLoggerFromContext(ctx)
	s.endCurrent()
	if s.seen == nil {
		s.seen = map[string]*taskChannel{}
	}
	for ctx.Err() == nil {
		t, err := s.Client.nextTask(ctx, s.pollWait())
		switch {
		case err != nil:
			if ctx.Err() == nil {
				logger.WithError(err).Warn(ctx, "Failed to get the next task from argo-agent")
				sleep(ctx, s.retryInterval())
			}
			continue
		case t == nil:
			continue
		}
		taskLogger := logger.WithField("nodeID", t.NodeID)
		if ch, ok := s.seen[t.NodeID]; ok {
			s.offeredAgain(logging.WithLogger(ctx, taskLogger), ch)
			continue
		}
		// Watched on a context SIGTERM can't end: the actor never stops.
		ch := s.Client.newTaskChannel(context.WithoutCancel(ctx), t.NodeID, s.pollWait(), s.retryInterval())
		s.seen[t.NodeID] = ch
		paths, err := executor.ActorTaskPaths(s.TasksDir, t.NodeID)
		if err != nil {
			ch.end()
			taskLogger.WithError(err).Error(ctx, "Refusing the task")
			if writeErr := ch.WriteResult(ctx, wfv1.NodeResult{Phase: wfv1.NodeError, Message: err.Error()}); writeErr != nil {
				taskLogger.WithError(writeErr).Error(ctx, "Failed to write the refused task's result")
			}
			continue
		}
		s.current = ch
		taskLogger.WithField("templateName", t.Template.Name).Info(ctx, "Took a task")
		return executor.Task{Config: t.config(paths), Paths: paths}, true, nil
	}
	return executor.Task{}, false, nil
}

// offeredAgain handles a task argo-agent offered again after the actor
// took it: its result is written again if it couldn't be, and the task
// never runs twice.
func (s *Source) offeredAgain(ctx context.Context, ch *taskChannel) {
	logger := logging.RequireLoggerFromContext(ctx)
	result := ch.unwrittenResult()
	if result == nil {
		logger.Info(ctx, "argo-agent offered a task this actor has already run: not running it again")
		sleep(ctx, s.retryInterval())
		return
	}
	logger.Info(ctx, "argo-agent offered again a task whose result wasn't written: writing it again")
	if err := ch.WriteResult(ctx, *result); err != nil {
		logger.WithError(err).Error(ctx, "Failed to write the task's result again")
		sleep(ctx, s.retryInterval())
	}
}

// Sink returns the result sink of each task the source yields, for
// process.
func (s *Source) Sink(process *executor.Process) func(executor.Task) executor.ResultSink {
	return func(task executor.Task) executor.ResultSink {
		return process.NewActorSink(s.seen[task.Config.NodeID])
	}
}

// endCurrent stops watching the last task taken for its interruption: it
// is over.
func (s *Source) endCurrent() {
	if s.current != nil {
		s.current.end()
		s.current = nil
	}
}

func (s *Source) pollWait() time.Duration {
	if s.PollWait > 0 {
		return s.PollWait
	}
	return DefaultPollWait
}

func (s *Source) retryInterval() time.Duration {
	if s.RetryInterval > 0 {
		return s.RetryInterval
	}
	return DefaultRetryInterval
}

// config is the task's executor.TaskConfig, for a task whose files are at
// paths.
func (t Task) config(paths executor.TaskPaths) executor.TaskConfig {
	cfg := executor.TaskConfig{
		WorkflowName:           t.WorkflowName,
		WorkflowUID:            t.WorkflowUID,
		NodeID:                 t.NodeID,
		Template:               t.Template,
		IncludeScriptOutput:    t.IncludeScriptOutput,
		Deadline:               timeOf(t.Deadline),
		TerminationGracePeriod: duration(t.GracePeriod),
		TraceContext:           t.TraceContext,
	}
	patchTick, fileTick := duration(t.ProgressPatchTickDuration), duration(t.ProgressFileTickDuration)
	if common.ProgressMonitored(patchTick, fileTick) {
		cfg.ProgressPatchTickDuration = patchTick
		cfg.ProgressFileTickDuration = fileTick
		cfg.ProgressFile = filepath.Join(paths.VarRunArgo, "progress")
	}
	return cfg
}
