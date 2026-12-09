package executor

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/mocks"
)

// newGracePeriodExecutor is a legacy pod's executor whose process has the
// given grace period and artifact plugin sidecars, and whose runtime is rt.
func newGracePeriodExecutor(ctx context.Context, t *testing.T, rt *mocks.ContainerRuntimeExecutor, grace time.Duration, artifactPlugins string) *WorkflowExecutor {
	t.Helper()
	process, err := NewProcess(ctx, nil, nil, nil,
		func(TaskPaths) ContainerRuntimeExecutor { return rt },
		ProcessConfig{
			PodName:                fakePodName,
			Namespace:              fakeNamespace,
			TerminationGracePeriod: grace,
			ArtifactPluginNames:    artifactPlugins,
		})
	require.NoError(t, err)
	return process.NewExecutor(Task{Config: TaskConfig{}, Paths: PodPaths()}, LayoutLegacy, nil)
}

// TestKillUsesProcessGracePeriod pins that killing a task's containers and
// its artifact plugin sidecars gives them the process's termination grace
// period (the pod's terminationGracePeriodSeconds).
func TestKillUsesProcessGracePeriod(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	t.Run("Containers", func(t *testing.T) {
		rt := &mocks.ContainerRuntimeExecutor{}
		rt.On("Kill", mock.Anything, []string{"main"}, 7*time.Second).Return(errors.New("ignored"))
		we := newGracePeriodExecutor(ctx, t, rt, 7*time.Second, "")
		we.killContainers(ctx, []string{"main"})
		rt.AssertExpectations(t)
	})
	t.Run("ArtifactSidecars", func(t *testing.T) {
		rt := &mocks.ContainerRuntimeExecutor{}
		rt.On("Kill", mock.Anything, []string{"a", "b"}, 7*time.Second).Return(nil)
		we := newGracePeriodExecutor(ctx, t, rt, 7*time.Second, "a,b")
		require.NoError(t, we.KillArtifactSidecars(ctx))
		rt.AssertExpectations(t)
	})
	t.Run("ArtifactSidecarsKillFails", func(t *testing.T) {
		rt := &mocks.ContainerRuntimeExecutor{}
		rt.On("Kill", mock.Anything, []string{"a"}, 3*time.Second).Return(errors.New("boom"))
		we := newGracePeriodExecutor(ctx, t, rt, 3*time.Second, "a")
		require.EqualError(t, we.KillArtifactSidecars(ctx), "boom")
	})
	t.Run("NoArtifactSidecars", func(t *testing.T) {
		rt := &mocks.ContainerRuntimeExecutor{}
		we := newGracePeriodExecutor(ctx, t, rt, 7*time.Second, "")
		require.NoError(t, we.KillArtifactSidecars(ctx))
		rt.AssertNotCalled(t, "Kill", mock.Anything, mock.Anything, mock.Anything)
	})
}
