package executor

import (
	"math"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/mocks"
)

// A task's own grace period is the one its containers are killed with; a
// task without one gets the process's, the pod's, and a hot worker still
// releases its task by the end of the pod's.
func TestTaskConfig_TerminationGracePeriod(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	for _, tc := range []struct {
		name string
		task time.Duration
		want time.Duration
	}{
		{name: "own", task: 5 * time.Second, want: 5 * time.Second},
		{name: "process's", want: 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &mocks.ContainerRuntimeExecutor{}
			rt.On("Kill", mock.Anything, []string{"s3"}, tc.want).Return(nil).Once()
			p := &Process{
				terminationGracePeriod: 30 * time.Second,
				artifactPluginNames:    "s3",
				newRuntime:             func(TaskPaths) ContainerRuntimeExecutor { return rt },
			}
			we := p.NewExecutor(Task{Config: TaskConfig{TerminationGracePeriod: tc.task}}, LayoutLegacy, nil)
			require.NoError(t, we.KillArtifactSidecars(ctx))
			rt.AssertExpectations(t)
		})
	}

	t.Run("pool release", func(t *testing.T) {
		p := &Process{
			terminationGracePeriod: 30 * time.Second,
			pool:                   poolProcess{releaseReserve: 10 * time.Second, terminatedCh: make(chan struct{})},
			newRuntime:             func(TaskPaths) ContainerRuntimeExecutor { return &mocks.ContainerRuntimeExecutor{} },
		}
		p.NewExecutor(Task{Config: TaskConfig{TerminationGracePeriod: time.Hour}}, LayoutLegacy, nil)
		p.Terminate()
		assert.Equal(t, p.pool.terminatedAt.Add(20*time.Second), p.releaseAt())
	})
}

func TestActorTaskPaths(t *testing.T) {
	paths, err := ActorTaskPaths("/argo-tasks", "wf-123")
	require.NoError(t, err)
	root := filepath.Join("/argo-tasks", "wf-123")
	assert.Equal(t, TaskPaths{
		VarRunArgo:     filepath.Join(root, "argo"),
		InputArtifacts: filepath.Join(root, "inputs"),
		Staging:        filepath.Join(root, "staging"),
		Scratch:        filepath.Join(root, "scratch"),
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

func TestPlanFor_ActorLayout(t *testing.T) {
	plan := planFor(&wfv1.Template{Container: &apiv1.Container{}}, LayoutActor, nil)
	assert.Equal(t, []string{"clear-output-paths", "check-actor-artifacts", "create-actor-task", "stage-files", "load-artifacts"}, stageNames(plan.Prepare))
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
