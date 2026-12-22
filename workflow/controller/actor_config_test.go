package controller

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
)

// closableRuntime is a fake runtime that records whether it was closed.
type closableRuntime struct {
	*fake.Runtime
	closed atomic.Bool
}

func (r *closableRuntime) Close() error {
	r.closed.Store(true)
	return nil
}

// stubActorRuntime makes the controller build each actor runtime as a
// closableRuntime, and returns those it built.
func stubActorRuntime(t *testing.T) *[]*closableRuntime {
	t.Helper()
	original, delay := newActorRuntime, actorRuntimeCloseDelay
	t.Cleanup(func() { newActorRuntime, actorRuntimeCloseDelay = original, delay })
	var built []*closableRuntime
	newActorRuntime = func(*config.ActorsConfig) (actors.Runtime, error) {
		rt := &closableRuntime{Runtime: fake.New()}
		rt.AddNamespace("default")
		built = append(built, rt)
		return rt, nil
	}
	actorRuntimeCloseDelay = 0
	return &built
}

// currentActorRuntime is the runtime the controller runs actor steps with,
// and its settings.
func currentActorRuntime(controller *WorkflowController) (actors.Runtime, ActorSettings) {
	h := &controller.actorRuntime
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.runtime, h.settings
}

const actorConfigWorkflow = `
metadata:
  name: actor-step
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    actor:
      image: ` + actorImage + `
      command: [sh, -c, "true"]
`

// TestActorsConfigAbsent checks that without `actors` there is no actor
// runtime, and that the refusal says which key sets one.
func TestActorsConfigAbsent(t *testing.T) {
	built := stubActorRuntime(t)
	wf := wfv1.MustUnmarshalWorkflow(actorConfigWorkflow)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	require.NoError(t, controller.updateConfig(ctx))
	rt, _ := currentActorRuntime(controller)
	assert.Nil(t, rt)
	assert.Empty(t, *built)

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
	assert.Equal(t, "invalid spec: actor templates are not available: the workflow controller has no actor runtime (actors.substrate in workflow-controller-configmap)", woc.wf.Status.Message)
}

// TestActorsConfigPresent checks that `actors.substrate` gives the
// controller a runtime, built from the configuration with the executor image
// defaulted, which validation then lets actor templates use.
func TestActorsConfigPresent(t *testing.T) {
	for _, tt := range []struct {
		name, configured, want string
	}{
		{"executor image set", "quay.io/argoproj/argoexec:v4.2.0@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "quay.io/argoproj/argoexec:v4.2.0@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{"executor image defaulted", "", "quay.io/argoproj/argoexec:v4.2.1@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			built := stubActorRuntime(t)
			wf := wfv1.MustUnmarshalWorkflow(actorConfigWorkflow)
			ctx := logging.TestContext(t.Context())
			cancel, controller := newController(ctx, wf)
			defer cancel()
			t.Cleanup(controller.actorRuntime.stopPool)
			createAgentService(t, controller, wf.Namespace)
			controller.cliExecutorImage = "quay.io/argoproj/argoexec:v4.2.1@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			cfg := testActorsConfig()
			cfg.Substrate.ExecutorImage = tt.configured
			controller.Config.Actors = cfg

			require.NoError(t, controller.updateConfig(ctx))
			require.Len(t, *built, 1)
			rt, settings := currentActorRuntime(controller)
			assert.Same(t, (*built)[0], rt)
			require.NotNil(t, settings.Config)
			assert.Equal(t, tt.want, settings.Config.Substrate.ExecutorImage)
			assert.Equal(t, tt.configured, controller.Config.Actors.Substrate.ExecutorImage, "the configuration is not changed")

			woc := newWorkflowOperationCtx(ctx, wf, controller)
			woc.operate(ctx)
			assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase, woc.wf.Status.Message)
			node := woc.wf.Status.Nodes.FindByDisplayName("actor-step")
			require.NotNil(t, node)
			assert.Equal(t, wfv1.NodeTypeActor, node.Type)
		})
	}
}

// TestActorsConfigInvalid checks that an actors configuration that cannot
// be used is an error, which stops the controller, and sets no runtime.
func TestActorsConfigInvalid(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*config.ActorsConfig)
		want string
	}{
		{"no substrate", func(c *config.ActorsConfig) { c.Substrate = nil }, "invalid actors configuration: actors.substrate is required"},
		{"missing key", func(c *config.ActorsConfig) { c.Substrate.CAFile = "" }, "invalid actors configuration: actors.substrate.caFile is required"},
		{"executor image defaulted without a digest", func(c *config.ActorsConfig) { c.Substrate.ExecutorImage = "" }, "invalid actors configuration: actors.substrate.executorImage, or the workflow controller's executor image it defaults to"},
		// Only the runtime reads the CA file.
		{"missing CA file", func(c *config.ActorsConfig) { c.Substrate.CAFile = "/no/such/ca.pem" }, "invalid actors configuration: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			cancel, controller := newController(ctx)
			defer cancel()
			controller.cliExecutorImage = "quay.io/argoproj/argoexec:latest"
			cfg := testActorsConfig()
			tt.edit(cfg)
			controller.Config.Actors = cfg

			// The real runtime, which reads the CA file.
			require.ErrorContains(t, controller.updateConfig(ctx), tt.want)
			rt, _ := currentActorRuntime(controller)
			assert.Nil(t, rt)
		})
	}
}

// TestActorsConfigReload checks that a reload keeps the runtime while the
// actors configuration is unchanged, replaces it, closing the old one, when
// it changes, refuses an invalid one, and clears it when it is removed.
func TestActorsConfigReload(t *testing.T) {
	built := stubActorRuntime(t)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	t.Cleanup(controller.actorRuntime.stopPool)
	cfg := testActorsConfig()
	controller.Config.Actors = cfg
	require.NoError(t, controller.updateConfig(ctx))
	require.Len(t, *built, 1)

	// Another key changes: the runtime stays.
	controller.Config.Parallelism = 7
	require.NoError(t, controller.updateConfig(ctx))
	require.Len(t, *built, 1)
	rt, _ := currentActorRuntime(controller)
	assert.Same(t, (*built)[0], rt)
	assert.False(t, (*built)[0].closed.Load())

	// The actors key changes: the runtime is replaced and the old one closed.
	changed := *cfg
	changed.SignedURLLifetimeSeconds = new(int64(3600))
	controller.Config.Actors = &changed
	require.NoError(t, controller.updateConfig(ctx))
	require.Len(t, *built, 2)
	rt, settings := currentActorRuntime(controller)
	assert.Same(t, (*built)[1], rt)
	assert.Equal(t, time.Hour, settings.Config.GetSignedURLLifetime())
	assert.Eventually(t, (*built)[0].closed.Load, 10*time.Second, 10*time.Millisecond, "the replaced runtime is closed")

	// It changes to an invalid one: an error, and nothing built.
	invalid := changed
	invalid.Substrate = nil
	controller.Config.Actors = &invalid
	require.Error(t, controller.updateConfig(ctx))
	require.Len(t, *built, 2)

	// The actors key goes: actor templates are unavailable.
	controller.Config.Actors = nil
	require.NoError(t, controller.updateConfig(ctx))
	rt, _ = currentActorRuntime(controller)
	assert.Nil(t, rt)
	assert.Equal(t, ActorSettings{}, controller.actorRuntime.settings)
	assert.Eventually(t, (*built)[1].closed.Load, 10*time.Second, 10*time.Millisecond, "the removed runtime is closed")
	assert.False(t, controller.validateOpts().ActorRuntime.Configured)
}

// TestActorTemplateDefaultsDropped checks that templateDefaults.actor in
// workflowDefaults is dropped at config load with a Warning event, and the
// rest of workflowDefaults kept.
func TestActorTemplateDefaultsDropped(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	controller.configController = config.NewController("argo", "workflow-controller-configmap", controller.kubeclientset)
	controller.Config.WorkflowDefaults = &wfv1.Workflow{Spec: wfv1.WorkflowSpec{
		ServiceAccountName: "kept",
		TemplateDefaults: &wfv1.Template{
			ActiveDeadlineSeconds: new(intstr.FromInt32(30)),
			Actor:                 &wfv1.ActorTemplate{Key: "dropped"},
		},
	}}

	require.NoError(t, controller.updateConfig(ctx))
	spec := controller.Config.WorkflowDefaults.Spec
	assert.Nil(t, spec.TemplateDefaults.Actor)
	assert.Equal(t, "kept", spec.ServiceAccountName)
	assert.NotNil(t, spec.TemplateDefaults.ActiveDeadlineSeconds)

	recorder := controller.eventRecorderManager.(*testEventRecorderManager).eventRecorder
	require.Len(t, recorder.Events, 1)
	assert.Equal(t, "Warning InvalidWorkflowDefaults workflowDefaults.spec.templateDefaults.actor is not supported and is ignored: an actor template's fields are set on the template", <-recorder.Events)
}

// actorDefaultsNamespaceDefaults is a namespace's workflow defaults with
// templateDefaults.actor, which is dropped, and a service account, which
// applies.
const actorDefaultsNamespaceDefaults = "spec:\n  serviceAccountName: from-namespace\n  templateDefaults:\n    actor:\n      key: dropped\n"

// newActorDefaultsController is a controller with an actor runtime, and the
// namespace defaults actorDefaultsNamespaceDefaults in namespace default.
func newActorDefaultsController(t *testing.T, objects ...any) (*WorkflowController, func()) {
	t.Helper()
	stubActorRuntime(t)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, objects...)
	t.Cleanup(controller.actorRuntime.stopPool)
	createAgentService(t, controller, "default")
	controller.cliExecutorImage = "quay.io/argoproj/argoexec:v4.2.1@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	controller.Config.Actors = testActorsConfig()
	require.NoError(t, controller.updateConfig(ctx))
	addNamespaceDefaults(t, controller, "default", "my-defaults", actorDefaultsNamespaceDefaults)
	return controller, cancel
}

// TestNamespaceActorTemplateDefaultsDropped checks that templateDefaults.actor
// in a namespace's workflow defaults is dropped, as the controller's is: a
// workflow with an actor template is not refused for it, and the rest of the
// namespace defaults applies.
func TestNamespaceActorTemplateDefaultsDropped(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(actorConfigWorkflow)
	controller, cancel := newActorDefaultsController(t, wf)
	defer cancel()
	ctx := logging.TestContext(t.Context())

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase, woc.wf.Status.Message)
	assert.Equal(t, "from-namespace", woc.wf.Spec.ServiceAccountName)
	if td := woc.wf.Spec.TemplateDefaults; td != nil {
		assert.Nil(t, td.Actor)
	}
}

const actorWorkflowTemplate = `
metadata:
  name: actor-template
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    actor:
      image: ` + actorImage + `
      command: [sh, -c, "true"]
`

const actorWorkflowTemplateRef = `
metadata:
  name: actor-template-ref
  namespace: default
spec:
  workflowTemplateRef:
    name: actor-template
`

// TestNamespaceActorTemplateDefaultsDroppedWithWorkflowTemplateRef checks
// that templateDefaults.actor in a namespace's workflow defaults does not
// reach the stored spec of a workflowTemplateRef workflow, which the
// defaults reach through setStoredWfSpec, after validation.
func TestNamespaceActorTemplateDefaultsDroppedWithWorkflowTemplateRef(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(actorWorkflowTemplateRef)
	controller, cancel := newActorDefaultsController(t, wf, wfv1.MustUnmarshalWorkflowTemplate(actorWorkflowTemplate))
	defer cancel()
	ctx := logging.TestContext(t.Context())

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase, woc.wf.Status.Message)
	stored := woc.wf.Status.StoredWorkflowSpec
	require.NotNil(t, stored)
	assert.Equal(t, "from-namespace", stored.ServiceAccountName)
	if stored.TemplateDefaults != nil {
		assert.Nil(t, stored.TemplateDefaults.Actor)
	}
}

// TestWithoutActorTemplateDefaults checks that the defaults it is given are
// left as they are, as they may be the configuration or a cached object.
func TestWithoutActorTemplateDefaults(t *testing.T) {
	assert.Nil(t, withoutActorTemplateDefaults(nil))
	defaults := &wfv1.Workflow{Spec: wfv1.WorkflowSpec{TemplateDefaults: &wfv1.Template{
		Actor:                 &wfv1.ActorTemplate{Key: "dropped"},
		ActiveDeadlineSeconds: new(intstr.FromInt32(30)),
	}}}
	got := withoutActorTemplateDefaults(defaults)
	assert.Nil(t, got.Spec.TemplateDefaults.Actor)
	assert.NotNil(t, got.Spec.TemplateDefaults.ActiveDeadlineSeconds)
	assert.NotNil(t, defaults.Spec.TemplateDefaults.Actor, "the defaults given are not changed")
}
