package executor

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	argoerrors "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/maindriver"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/osspecific"
)

// This file is an actor's executor's side of each task (ActorRole). The
// executor runs inside an Agent Substrate actor and pulls its tasks from
// the workflow's argo-agent (package actor). Unlike a pod or a hot worker
// pool pod it has no main container to hand the task to: it runs the
// task's command as its own child, and stops it itself, at the task's
// deadline or when argo-agent says the task was interrupted, with SIGTERM
// to its process group and SIGKILL once the task's grace period is over.

// actorInterruptedMessage is the failure of an actor's task interrupted
// by the controller, which has already ended its node and ignores it.
const actorInterruptedMessage = "the task was interrupted"

// actorStopPollInterval is how often a running actor's task checks whether
// it must stop. The deadline is checked against the wall clock, not with a
// timer: a timer doesn't count the time the actor spent suspended, while
// the deadline does.
var actorStopPollInterval = time.Second

// ActorProcessConfig is the process-wide settings of an actor's executor.
type ActorProcessConfig struct {
	// Environ is the actor's own environment. Every task's command inherits
	// it, under the task's own env, and the task's $(VAR) references
	// resolve against it, as in a pool pod's main container.
	Environ []string
	// OwnFiles are the executor's own files in the actor, such as its
	// binary, which no input artifact may replace.
	OwnFiles []string
}

// actorProcess is an actor's executor's process-wide state.
type actorProcess struct {
	cfg ActorProcessConfig
	// driver runs each task's command.
	driver maindriver.MainDriver
}

func newActorProcess(cfg ActorProcessConfig) actorProcess {
	return actorProcess{cfg: cfg, driver: maindriver.Container{}}
}

// actorTask is the state of an actor's task, which only the actor role's
// stages read and write.
type actorTask struct {
	// noMainOutputs is set by the Run phase when the command never ran or
	// its outputs weren't staged, so Collect skips the stages that read
	// them.
	noMainOutputs bool
	// loadedInputs is where each input artifact loaded so far is, by name.
	loadedInputs map[string]string
}

func newActorTask() *actorTask {
	return &actorTask{loadedInputs: map[string]string{}}
}

// ActorChannel is how an actor's task reaches the workflow's argo-agent.
type ActorChannel interface {
	// WriteResult writes the task's final result. An error worth trying
	// again is transient (util/errors.IsTransientErr).
	WriteResult(ctx context.Context, result wfv1.NodeResult) error
	// Progress reports the task's progress.
	Progress(ctx context.Context, progress wfv1.Progress) error
	// Interrupted is closed once the controller has interrupted the task.
	Interrupted() <-chan struct{}
}

// interruptibleSink is a sink that says when the controller interrupted
// its task (ActorSink).
type interruptibleSink interface {
	Interrupted() <-chan struct{}
}

// ActorSink reports an actor's task through argo-agent. Everything
// reported is merged into one final result, which Finalize writes,
// retrying for the process's task result retry timeout: argo-agent may be
// restarting. argo-agent created the task's result when it handed the task
// out, so there is nothing to start.
type ActorSink struct {
	resultRetry
	channel ActorChannel
	failure firstFailure

	// mu guards result: the deadline and progress goroutines report
	// alongside the task's own flow.
	mu     sync.Mutex
	result wfv1.NodeResult
}

var (
	_ ResultSink        = &ActorSink{}
	_ interruptibleSink = &ActorSink{}
)

// NewActorSink returns the sink for an actor's task that reaches
// argo-agent through channel, with the process's retries.
func (p *Process) NewActorSink(channel ActorChannel) *ActorSink {
	return &ActorSink{resultRetry: p.resultRetry(), channel: channel}
}

// Start does nothing: argo-agent created the result at hand-out.
func (s *ActorSink) Start(context.Context) error { return nil }

// Report merges r into what Finalize writes.
func (s *ActorSink) Report(_ context.Context, r wfv1.NodeResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	merged, err := mergeResults(s.result, r)
	if err != nil {
		return err
	}
	s.result = *merged
	return nil
}

// Send merges r into what Finalize writes, as Report does: an actor's
// executor always finalizes its task.
func (s *ActorSink) Send(ctx context.Context, r wfv1.NodeResult) error {
	return s.Report(ctx, r)
}

func (s *ActorSink) Progress(ctx context.Context, progress wfv1.Progress) error {
	return s.retry(ctx, s.interimRetryTimeout, func(ctx context.Context) error {
		return s.channel.Progress(ctx, progress)
	})
}

// Fail records the task's first failure: Failed for a failure of the
// task's own, such as its command exiting non-zero, and Error for the
// executor's.
func (s *ActorSink) Fail(ctx context.Context, err error) {
	s.failure.record(ctx, s.Report, poolTaskFailurePhase(err), err)
}

// Finalize writes everything reported as the task's final result. A task
// that reported no failure succeeded.
func (s *ActorSink) Finalize(ctx context.Context) error {
	s.mu.Lock()
	result := *s.result.DeepCopy()
	s.mu.Unlock()
	if result.Phase == "" {
		result.Phase = wfv1.NodeSucceeded
	}
	return s.retry(ctx, s.retryTimeout, func(ctx context.Context) error {
		return s.channel.WriteResult(ctx, result)
	})
}

// Interrupted is closed once the controller has interrupted the task.
func (s *ActorSink) Interrupted() <-chan struct{} { return s.channel.Interrupted() }

// runActorTask runs the plan's Run phase, which runs the task's command,
// then its Collect phase on bgCtx, so a stopped task's outputs are still
// collected. The stages that read the command's outputs are skipped if it
// never ran.
func (we *WorkflowExecutor) runActorTask(ctx, bgCtx context.Context) error {
	plan := we.selectedPlan()
	we.runRecording(ctx, plan.Run, true)
	we.runRecording(bgCtx, plan.Collect, !we.actorTask.noMainOutputs)
	return we.HasError()
}

// clearOutputPaths removes what is at each output path the template
// declares, before the command runs. Steps in one actor share its
// filesystem, so the path may hold what an earlier step left, and
// collecting it would report that step's output as this one's. A symbolic
// link is removed, not what it points to. It refuses a path that is not
// absolute, or that holds the actor's task directories.
func (we *WorkflowExecutor) clearOutputPaths() error {
	tasks := filepath.Dir(we.paths.actorTaskRoot())
	for _, out := range maindriver.DeclaredOutputs(&we.Template) {
		p := filepath.Clean(out.Path)
		if !filepath.IsAbs(p) {
			return fmt.Errorf("output %s %q: path %s must be absolute in an actor", out.Kind, out.Name, out.Path)
		}
		if rel, err := filepath.Rel(p, tasks); err == nil && filepath.IsLocal(rel) {
			return fmt.Errorf("output %s %q: path %s holds the actor's task directories, %s, and is cleared before each step", out.Kind, out.Name, out.Path, tasks)
		}
		if err := os.RemoveAll(p); err != nil {
			return fmt.Errorf("output %s %q: failed to clear what an earlier step left at %s: %w", out.Kind, out.Name, out.Path, err)
		}
	}
	return nil
}

// checkActorArtifacts fails for an artifact argo-agent didn't give a
// pre-signed URL, other than a raw input, whose data is in the template:
// an actor holds no credentials, so it can load and save nothing else. An
// input artifact replaces what is at its path, as in a pod (actorInput).
func (we *WorkflowExecutor) checkActorArtifacts() error {
	for _, a := range we.Template.Inputs.Artifacts {
		if !a.HasLocationOrKey() && a.Optional {
			continue
		}
		if a.HTTP == nil && a.Raw == nil {
			return fmt.Errorf("input artifact %q: argo-agent gives an actor's artifacts as pre-signed URLs, and gave this one none", a.Name)
		}
	}
	for _, a := range we.Template.Outputs.Artifacts {
		if a.HTTP == nil {
			return fmt.Errorf("output artifact %q: argo-agent gives an actor's artifacts as pre-signed URLs, and gave this one none", a.Name)
		}
	}
	return nil
}

// checkSignedURL fails if rawURL is an S3 pre-signed URL that has expired:
// an output saved after its URL's lifetime would be refused by the store
// with a message that doesn't say why.
func checkSignedURL(rawURL string, now time.Time) error {
	signedAt, lifetime, ok := signedURLLifetime(rawURL)
	if !ok || now.Before(signedAt.Add(lifetime)) {
		return nil
	}
	return fmt.Errorf("cannot save outputs: the signed URL expired after %s (actors.signedURLLifetime, or the step's deadline); steps with artifacts must finish within it", lifetime)
}

// signedURLLifetime is when rawURL was signed and for how long, if it is
// an S3 pre-signed URL.
func signedURLLifetime(rawURL string) (signedAt time.Time, lifetime time.Duration, ok bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return time.Time{}, 0, false
	}
	q := u.Query()
	signedAt, err = time.Parse("20060102T150405Z", q.Get("X-Amz-Date"))
	if err != nil {
		return time.Time{}, 0, false
	}
	seconds, err := strconv.Atoi(q.Get("X-Amz-Expires"))
	if err != nil {
		return time.Time{}, 0, false
	}
	return signedAt, time.Duration(seconds) * time.Second, true
}

// createActorTask creates the task's own directories, replacing what a
// run of the same task left in them, as when the actor was reverted.
func (we *WorkflowExecutor) createActorTask() error {
	if err := we.removeActorTask(); err != nil {
		return err
	}
	for _, dir := range append(we.paths.actorDirs(), we.paths.ContainerDir(common.MainContainerName)) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("failed to create %s: %w", dir, err)
		}
	}
	return nil
}

// removeActorTask removes the task's own directories.
func (we *WorkflowExecutor) removeActorTask() error {
	if err := os.RemoveAll(we.paths.actorTaskRoot()); err != nil {
		return fmt.Errorf("failed to remove the task's directories: %w", err)
	}
	return nil
}

// runActorMain runs the task's command as the executor's child, as a pod's
// main container would run it, and stages its outputs where Collect reads
// a pod's. While it runs, its progress is reported and it is stopped at its
// deadline or when it is interrupted (watchActorTask). A task that must
// stop before its command starts never starts it.
func (we *WorkflowExecutor) runActorMain(ctx context.Context) error {
	// Reported on a context the task's end can't cancel.
	reportCtx := context.WithoutCancel(ctx)
	if reason := we.actorStopReason(); reason != nil {
		we.actorTask.noMainOutputs = true
		we.sink.Fail(reportCtx, reason)
		return nil
	}
	command, env, err := we.actorCommand(ctx)
	if err != nil {
		we.actorTask.noMainOutputs = true
		return err
	}
	// Without a workingDir the command inherits the executor's, the actor's
	// own.
	var dir string
	if c := mainContainer(&we.Template); c != nil {
		dir = c.WorkingDir
	}
	stopWatch := func() {}
	task := maindriver.Task{
		NodeID:              we.nodeID,
		Template:            &we.Template,
		Command:             command,
		Env:                 env,
		IncludeScriptOutput: we.IncludeScriptOutput,
		Dir:                 dir,
		WorkDir:             we.paths.ContainerDir(common.MainContainerName),
		OnStart:             func(pid int) { stopWatch = we.watchActorTask(ctx, pid) },
		// Before the pid can be reused by another process.
		OnExit: func() { stopWatch() },
	}
	stager := maindriver.PodStager{VarRunArgo: we.paths.VarRunArgo, ContainerName: common.MainContainerName, Template: &we.Template}
	stopProgress := we.startProgressMonitor(ctx)
	code, err := we.actor.driver.Run(ctx, task, stager)
	stopProgress()
	if !errors.As(err, new(argoerrors.Exited)) && err != nil {
		// Not the command's own exit: it couldn't start, or its outputs
		// couldn't be staged.
		we.actorTask.noMainOutputs = true
		return err
	}
	exitCode := strconv.Itoa(code)
	we.capturedOutputs().ExitCode = &exitCode
	if code != 0 {
		we.sink.Fail(reportCtx, taskFailure{errors.New(common.ContainerFailureMessage(common.MainContainerName, "Error", code, ""))})
	}
	return nil
}

// actorCommand is the command line and environment the task's command runs
// with: the template's command, or the image's, and its args, with the
// template's env and the task's ARGO_* variables over the actor's own
// environment, resolved as the kubelet resolves a container's.
func (we *WorkflowExecutor) actorCommand(ctx context.Context) (command, env []string, err error) {
	// Validation requires an actor template to have a command: an actor's
	// image has no entrypoint the executor could read.
	spec := we.mainTaskSpec(nil)
	if len(spec.Command) == 0 {
		return nil, nil, errors.New("the task has no command to run")
	}
	command, env = spec.Resolve(we.actor.cfg.Environ)
	// In the task's directory, which is removed after the task, rather than
	// /tmp, where they would outlive it.
	command, err = maindriver.OffloadLargeArgs(ctx, command, we.paths.VarRunArgo)
	return command, env, err
}

// actorStopReason is why the task must stop now, if it must: the
// controller interrupted it, or its deadline passed.
func (we *WorkflowExecutor) actorStopReason() error {
	if s, ok := we.sink.(interruptibleSink); ok {
		select {
		case <-s.Interrupted():
			return taskFailure{errors.New(actorInterruptedMessage)}
		default:
		}
	}
	if !we.Deadline.IsZero() && !time.Now().Round(0).Before(we.Deadline) {
		return taskFailure{errors.New(we.deadlineMessage())}
	}
	return nil
}

// watchActorTask stops the task once it must stop (actorStopReason): it
// records why as the task's failure, sends SIGTERM to the command's
// process group, then SIGKILL if the command is still running once the
// task's grace period is over. The returned function ends the watch, and
// any stopping in progress, and waits for it: call it once the command
// has exited, before its pid can be reused.
func (we *WorkflowExecutor) watchActorTask(ctx context.Context, pid int) (stop func()) {
	logger := logging.RequireLoggerFromContext(ctx)
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	var interrupted <-chan struct{}
	if s, ok := we.sink.(interruptibleSink); ok {
		interrupted = s.Interrupted()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(actorStopPollInterval)
		defer ticker.Stop()
		reason := we.actorStopReason()
		for reason == nil {
			select {
			case <-ctx.Done():
				return
			case <-interrupted:
				interrupted = nil
			case <-ticker.C:
			}
			reason = we.actorStopReason()
		}
		// A select picks at random among the cases ready, and the command may
		// have exited since: a task whose command finished is reported as it
		// ended, not stopped.
		if ctx.Err() != nil {
			return
		}
		we.sink.Fail(ctx, reason)
		logger.WithError(reason).WithField("gracePeriod", we.taskGracePeriod).Info(ctx, "Stopping the task: SIGTERM, then SIGKILL after its grace period")
		if err := osspecific.Kill(pid, syscall.SIGTERM); err != nil {
			logger.WithError(err).Warn(ctx, "Failed to send SIGTERM to the task")
		}
		grace := time.NewTimer(we.taskGracePeriod)
		defer grace.Stop()
		select {
		case <-ctx.Done():
			return
		case <-grace.C:
		}
		if ctx.Err() != nil {
			return
		}
		logger.Info(ctx, "The task's grace period is over: SIGKILL")
		if err := osspecific.Kill(pid, syscall.SIGKILL); err != nil {
			logger.WithError(err).Warn(ctx, "Failed to send SIGKILL to the task")
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
