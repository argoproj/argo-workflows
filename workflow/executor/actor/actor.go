package actor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/executor"
)

// How the executor polls argo-agent. Variables, so tests can shorten them.
var (
	// pollWait is how long argo-agent may hold a long poll.
	pollWait = 30 * time.Second
	// retryInterval is how long the executor waits before it tries again to
	// write a result, or asks again after argo-agent offered a task it has
	// already run, and the longest it waits after a failed poll. A new actor
	// starts from a snapshot of one that could not reach argo-agent, so it may
	// begin with such a wait.
	retryInterval = time.Second
	// firstRetryInterval is how long the executor waits before it polls again
	// after the first of several failed polls. Suspending an actor breaks the
	// poll it holds, so each resumed actor starts with a failed one, while its
	// next task is already on offer.
	firstRetryInterval = 50 * time.Millisecond
	// rewriteWait is how long a result that still can't be written keeps
	// the actor from asking for a task: well over the moment for which
	// argo-agent may still offer a task the controller has taken back.
	rewriteWait = time.Minute
)

// Config is how an actor's executor finds argo-agent and keeps its
// tasks' files.
type Config struct {
	// Client calls argo-agent.
	Client *Client
	// Listener is where the executor serves actors.ReadyzPath.
	Listener net.Listener
	// TasksDir is where each task gets a directory tree of its own
	// (executor.ActorTaskPaths), removed once the task is over.
	TasksDir string
}

// Run runs the actor's tasks, one at a time, until ctx ends: it serves
// actors.ReadyzPath on Listener, and takes each task argo-agent hands it and
// runs it through executor.ActorRole. A task's failure is reported through its
// result and never ends the loop. An actor whose executor exits is
// crashed, so the caller's ctx must not end on SIGTERM.
func Run(ctx context.Context, process *executor.Process, cfg Config) error {
	logger := logging.RequireLoggerFromContext(ctx)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+actors.ReadyzPath, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := server.Serve(cfg.Listener); !errors.Is(err, http.ErrServerClosed) {
			logger.WithError(err).Error(ctx, "Stopped serving "+actors.ReadyzPath)
		}
	}()
	defer func() { _ = server.Close() }()

	src := &Source{Client: cfg.Client, TasksDir: cfg.TasksDir}
	defer src.endCurrent()
	logger.WithField("readyz", cfg.Listener.Addr().String()).Info(ctx, "Taking the actor's tasks")
	return runTasks(ctx, &executor.Harness{Process: process, Source: src, Sink: src.Sink(process), Role: executor.ActorRole})
}

// runTasks runs the harness's tasks until ctx ends, and then returns
// ctx's error: each task's own failure is in its result, not in what the
// harness returns. The harness stopping before ctx ends, as when its
// source fails, is an error, so the actor crashes rather than idle.
func runTasks(ctx context.Context, h *executor.Harness) error {
	err := h.Run(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("stopped taking tasks: %w", cmp.Or(err, errors.New("the task source is exhausted")))
}

// Source yields the tasks argo-agent hands the actor, each once: a task
// argo-agent offers again, as after its restart, is never run again. If its
// result couldn't be written, it is written again instead.
type Source struct {
	Client   *Client
	TasksDir string

	// seen holds the channel of every task taken, by node ID. Only the
	// task source's caller, the harness, uses it, one task at a time. None
	// is dropped, as dropping one would let its task run twice if argo-agent
	// offered it again from an old view of the task set. An actor belongs to
	// one workflow, so there are at most as many as the workflow's steps.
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
	backoff := pollBackoff()
	for ctx.Err() == nil {
		if !s.writeUnwritten(ctx) {
			sleep(ctx, retryInterval)
			continue
		}
		t, err := s.Client.nextTask(ctx)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				logger.WithError(err).Warn(ctx, "Failed to get the next task from argo-agent")
				sleep(ctx, backoff.Step())
			}
			continue
		case t == nil:
			backoff = pollBackoff()
			continue
		}
		taskLogger := logger.WithField("nodeID", t.NodeID)
		if ch, ok := s.seen[t.NodeID]; ok {
			s.offeredAgain(logging.WithLogger(ctx, taskLogger), ch)
			continue
		}
		// Watched on a context SIGTERM can't end: the actor never stops.
		ch := s.Client.newTaskChannel(context.WithoutCancel(ctx), t.NodeID)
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

// pollBackoff is how long the executor waits after each failed poll in a row.
func pollBackoff() *wait.Backoff {
	return &wait.Backoff{Duration: firstRetryInterval, Factor: 2, Steps: math.MaxInt32, Cap: retryInterval}
}

// writeUnwritten tries once more to write the results that couldn't be, and
// reports whether the actor may ask for a task: not while one may still be
// written by trying again, for up to rewriteWait. argo-agent takes an actor
// that asks for a task to have nothing left to write, so it would complete the
// result of a task the controller has taken back since as one that never
// reached the actor.
func (s *Source) writeUnwritten(ctx context.Context) bool {
	written := true
	for nodeID, ch := range s.seen {
		result, refused := ch.unwrittenResult()
		if result == nil || refused {
			continue
		}
		if ch.rewriteStart.IsZero() {
			ch.rewriteStart = time.Now()
		}
		logger := logging.RequireLoggerFromContext(ctx).WithField("nodeID", nodeID)
		if err := ch.WriteResult(ctx, *result); err != nil {
			logger.WithError(err).Warn(ctx, "Failed to write a task's result again")
			// Not for ever: the same result may fail each time, and the actor
			// must get to its next task.
			if errorsutil.IsTransientErrQuiet(ctx, err) && time.Since(ch.rewriteStart) < rewriteWait {
				written = false
			}
			continue
		}
		logger.Info(ctx, "Wrote a task's result that couldn't be written before")
	}
	return written
}

// offeredAgain handles a task argo-agent offered again after the actor
// took it: its result is written again if it couldn't be, and the task
// never runs twice.
func (s *Source) offeredAgain(ctx context.Context, ch *taskChannel) {
	logger := logging.RequireLoggerFromContext(ctx)
	result, _ := ch.unwrittenResult()
	if result == nil {
		logger.Info(ctx, "argo-agent offered a task this actor has already run: not running it again")
		sleep(ctx, retryInterval)
		return
	}
	logger.Info(ctx, "argo-agent offered again a task whose result wasn't written: writing it again")
	if err := ch.WriteResult(ctx, *result); err != nil {
		logger.WithError(err).Error(ctx, "Failed to write the task's result again")
		sleep(ctx, retryInterval)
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

// config is the task's executor.TaskConfig, for a task whose files are at
// paths.
func (t Task) config(paths executor.TaskPaths) executor.TaskConfig {
	cfg := executor.TaskConfig{
		Namespace:           t.Namespace,
		WorkflowName:        t.WorkflowName,
		WorkflowUID:         t.WorkflowUID,
		NodeID:              t.NodeID,
		Template:            t.Template,
		IncludeScriptOutput: t.IncludeScriptOutput,
		Deadline:            t.DeadlineTime(),
		TraceContext:        t.TraceContext,
	}
	cfg.MonitorProgress(filepath.Join(paths.VarRunArgo, "progress"), t.ProgressPatchTickDuration, t.ProgressFileTickDuration)
	return cfg
}
