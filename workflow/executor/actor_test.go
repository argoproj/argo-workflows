package executor

import (
	"math"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	tracesdk "go.opentelemetry.io/otel/sdk/trace"
	apiv1 "k8s.io/api/core/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestActorTaskPaths(t *testing.T) {
	paths, err := ActorTaskPaths("/argo-tasks", "wf-123")
	require.NoError(t, err)
	root := filepath.Join("/argo-tasks", "wf-123")
	assert.Equal(t, TaskPaths{
		VarRunArgo: filepath.Join(root, "argo"),
		Staging:    filepath.Join(root, "staging"),
		Scratch:    filepath.Join(root, "scratch"),
	}, paths)
	assert.Equal(t, root, paths.actorTaskRoot())
	for _, bad := range []string{"", ".", "..", "a/b"} {
		_, err := ActorTaskPaths("/argo-tasks", bad)
		assert.Error(t, err, bad)
	}
}

// blockedChannel is an ActorChannel of an interrupted task whose
// Interrupted, once blocked is set, waits for release before it answers.
type blockedChannel struct {
	ActorChannel
	interrupted chan struct{}
	blocked     atomic.Bool
	release     chan struct{}
}

func (c *blockedChannel) Interrupted() <-chan struct{} {
	if c.blocked.Load() {
		<-c.release
	}
	return c.interrupted
}

// A task whose command has exited is not failed for a reason to stop found
// at the same time, and nothing is signalled: its pid may be another
// process's by then.
func TestWatchActorTask_CommandAlreadyExited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hook := logging.NewTestHook()
		logger := logging.NewTestLogger(logging.Info, logging.JSON, hook)
		ctx := logging.WithLogger(t.Context(), logger)
		ch := &blockedChannel{interrupted: make(chan struct{}), release: make(chan struct{})}
		sink := (&Process{}).NewActorSink(ch)
		we := &WorkflowExecutor{sink: sink}
		// No process has this pid.
		stop := we.watchActorTask(ctx, math.MaxInt32)
		synctest.Wait()

		// The task is interrupted, and the command exits while the watch is
		// finding that out.
		ch.blocked.Store(true)
		close(ch.interrupted)
		synctest.Wait()
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			stop()
		}()
		synctest.Wait()
		close(ch.release)
		<-stopped

		assert.Empty(t, sink.result.Phase, sink.result.Message)
		for _, e := range hook.AllEntries() {
			assert.NotContains(t, e.Msg, "SIGTERM")
		}
	})
}

// An interrupt stops the task at once, not at the watch's next poll.
func TestWatchActorTask_InterruptWakesWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := actorStopPollInterval
		actorStopPollInterval = time.Hour
		defer func() { actorStopPollInterval = old }()
		ctx := logging.TestContext(t.Context())
		ch := &blockedChannel{interrupted: make(chan struct{})}
		sink := (&Process{}).NewActorSink(ch)
		we := &WorkflowExecutor{Process: &Process{terminationGracePeriod: time.Hour}, sink: sink}
		// No process has this pid.
		stop := we.watchActorTask(ctx, math.MaxInt32)
		synctest.Wait()

		interrupted := time.Now()
		close(ch.interrupted)
		synctest.Wait()
		elapsed := time.Since(interrupted)
		stop()

		assert.Zero(t, elapsed)
		assert.Equal(t, wfv1.NodeFailed, sink.result.Phase)
		assert.Equal(t, errTaskInterrupted.Error(), sink.result.Message)
	})
}

func TestPlanFor_ActorLayout(t *testing.T) {
	plan := planFor(&wfv1.Template{Container: &apiv1.Container{}}, LayoutActor, nil)
	assert.Equal(t, []string{"clear-output-paths", "check-actor-artifacts", "create-actor-task", "stage-files", "load-actor-artifacts"}, stageNames(plan.Prepare))
	assert.Equal(t, []string{"run-in-actor"}, stageNames(plan.Run))
	assert.Equal(t, []string{"capture-script-result", "save-parameters", "save-artifacts", "save-logs", "report-outputs"}, stageNames(plan.Collect))
}

func TestCheckSignedURL(t *testing.T) {
	signedAt := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	u := "https://s3.example.com/b/k?X-Amz-Date=20261209T120000Z&X-Amz-Expires=3600&X-Amz-Signature=abc"
	require.NoError(t, checkSignedURL(u, signedAt.Add(59*time.Minute)))
	err := checkSignedURL(u, signedAt.Add(time.Hour))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the signed URL expired after 1h0m0s")
	// Not a signed URL: nothing to check.
	require.NoError(t, checkSignedURL("https://example.com/k", signedAt))
}

// TestActorTaskSpan checks that an actor's task's span names the workflow and
// its namespace, which the actor's process doesn't have.
func TestActorTaskSpan(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	process, err := NewProcess(ctx, nil, nil, nil, func(TaskPaths) ContainerRuntimeExecutor { return nil }, ProcessConfig{})
	require.NoError(t, err)
	we := process.NewExecutor(Task{Config: TaskConfig{Namespace: "my-ns", WorkflowName: "wf"}}, LayoutActor, process.NewActorSink(nil))
	_, span := ActorRole.StartSpan(we, ctx)
	defer span.End()
	attributes := span.(tracesdk.ReadOnlySpan).Attributes()
	assert.Contains(t, attributes, attribute.String("name", "wf"))
	assert.Contains(t, attributes, attribute.String("namespace", "my-ns"))
}
