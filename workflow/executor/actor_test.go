package executor

import (
	"path/filepath"
	"testing"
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
