package controller

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/fakesubstrate"
	armocks "github.com/argoproj/argo-workflows/v4/workflow/artifactrepositories/mocks"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
)

// testActorsConfig is a valid actors configuration that maps the namespace
// default, whose Agent Substrate is at address, with a CA file and a token
// file that exist.
func testActorsConfig(t *testing.T, address string) *config.ActorsConfig {
	t.Helper()
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(token, []byte("token"), 0o600))
	return &config.ActorsConfig{Substrate: &config.SubstrateConfig{
		Address:   address,
		CAFile:    fakesubstrate.WriteCA(t),
		TokenFile: token,
		Issuer: config.SubstrateIssuer{
			URL:         "https://idp.ate-system.svc",
			TrustBundle: config.SubstrateTrustBundle{SignerName: "servicedns.podcert.ate.dev/identity"},
		},
		ExecutorImage: "quay.io/argoproj/argoexec:v4.2.0@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Atespaces:     map[string]string{"default": "argo-default"},
	}}
}

// unusedAddress is a local address nothing listens on.
func unusedAddress(t *testing.T) string {
	t.Helper()
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := lis.Addr().String()
	require.NoError(t, lis.Close())
	return address
}

// closableRuntime is a fake runtime that records whether it was closed.
type closableRuntime struct {
	*fake.Runtime
	closed atomic.Bool
}

func (r *closableRuntime) Close() error {
	r.closed.Store(true)
	return nil
}

// stubActorRuntime makes the controller build each actor runtime with
// build, and returns how many it built.
func stubActorRuntime(t *testing.T, build func(*config.ActorsConfig) (actors.Runtime, error)) *atomic.Int32 {
	t.Helper()
	original, delay := newActorRuntime, actorRuntimeCloseDelay
	t.Cleanup(func() { newActorRuntime, actorRuntimeCloseDelay = original, delay })
	var built atomic.Int32
	newActorRuntime = func(cfg *config.ActorsConfig) (actors.Runtime, error) {
		built.Add(1)
		return build(cfg)
	}
	actorRuntimeCloseDelay = 0
	return &built
}

// actorStepWorkflow is a new workflow, not yet validated, with one actor step.
const actorStepWorkflow = `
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

// operateStored runs one operation on the workflow as stored.
func operateStored(t *testing.T, controller *WorkflowController, wf *wfv1.Workflow) *wfOperationCtx {
	t.Helper()
	ctx := logging.TestContext(t.Context())
	stored, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	woc := newWorkflowOperationCtx(ctx, stored, controller)
	woc.operate(ctx)
	return woc
}

// TestActorsConfigAbsent checks that without `actors` there is no actor
// runtime, so validation refuses actor templates.
func TestActorsConfigAbsent(t *testing.T) {
	built := stubActorRuntime(t, func(*config.ActorsConfig) (actors.Runtime, error) { return fake.New(), nil })
	wf := wfv1.MustUnmarshalWorkflow(actorStepWorkflow)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	require.NoError(t, controller.updateConfig(ctx))
	assert.Equal(t, &validate.ActorRuntimeInfo{}, controller.validateOpts.ActorRuntime)
	rt := controller.actorRuntime.get()
	assert.Nil(t, rt)
	assert.Zero(t, built.Load(), "no runtime is built")

	woc := operateStored(t, controller, wf)
	assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
	assert.Equal(t, "invalid spec: actor templates are not available: the workflow controller has no actor runtime configured (actors.substrate in workflow-controller-configmap)", woc.wf.Status.Message)
}

// TestActorsConfigPresent checks that `actors.substrate` gives the
// controller a runtime, the settings the configuration sets, and validation
// the namespaces and sizes it allows.
func TestActorsConfigPresent(t *testing.T) {
	var made *closableRuntime
	built := stubActorRuntime(t, func(*config.ActorsConfig) (actors.Runtime, error) {
		made = &closableRuntime{Runtime: fake.New()}
		made.AddNamespace("default", "argo-default")
		return made, nil
	})
	wf := wfv1.MustUnmarshalWorkflow(actorStepWorkflow)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()
	createAgentService(t, controller, wf.Namespace)

	cfg := testActorsConfig(t, "api.ate-system.svc:443")
	cfg.Substrate.ClusterDomain = "example.internal"
	cfg.SignedURLLifetime = &metav1.Duration{Duration: 2 * time.Hour}
	cfg.Limits.Max.CPU = new(resource.MustParse("2"))
	cfg.Limits.Namespaces = map[string]config.ActorNamespaceLimits{"default": {Max: config.ActorSize{Memory: new(resource.MustParse("4Gi"))}}}
	controller.Config.Actors = cfg
	require.NoError(t, controller.updateConfig(ctx))

	assert.Equal(t, int32(1), built.Load())
	rt, settings := controller.actorRuntime.get(), controller.actorRuntime.settings
	assert.Same(t, made, rt)
	assert.Equal(t, ActorSettings{SignedURLLifetime: 2 * time.Hour, config: cfg}.withDefaults(), settings)
	info := controller.validateOpts.ActorRuntime
	require.NotNil(t, info)
	assert.True(t, info.Configured)
	assert.Empty(t, info.Reason)
	require.Contains(t, info.Namespaces, "default")
	assert.Equal(t, "2", info.Namespaces["default"].Max.CPU.String())
	assert.Equal(t, "4Gi", info.Namespaces["default"].Max.Memory.String())

	// Validation accepts the actor workflow, which goes on to start its step.
	woc := operateStored(t, controller, wf)
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase, woc.wf.Status.Message)
	node := woc.wf.Status.Nodes.FindByDisplayName("actor-step")
	require.NotNil(t, node)
	assert.Equal(t, wfv1.NodeTypeActor, node.Type)
	assert.Equal(t, wfv1.NodePending, node.Phase)
}

// TestActorsExecutorImageDefault checks that actors use the controller's
// executor image when actors.substrate.executorImage is not set, and the
// configured one when it is.
func TestActorsExecutorImageDefault(t *testing.T) {
	const controllerImage = "quay.io/argoproj/argoexec:v4.2.1@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, tt := range []struct {
		name       string
		configured string
		want       string
	}{
		{"defaulted", "", controllerImage},
		{"configured", "quay.io/argoproj/argoexec:v4.2.0@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "quay.io/argoproj/argoexec:v4.2.0@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			stubActorRuntime(t, func(cfg *config.ActorsConfig) (actors.Runtime, error) {
				got = cfg.Substrate.ExecutorImage
				return fake.New(), nil
			})
			ctx := logging.TestContext(t.Context())
			cancel, controller := newController(ctx)
			defer cancel()
			controller.cliExecutorImage = controllerImage
			cfg := testActorsConfig(t, "api.ate-system.svc:443")
			cfg.Substrate.ExecutorImage = tt.configured
			controller.Config.Actors = cfg

			require.NoError(t, controller.updateConfig(ctx))
			assert.True(t, controller.validateOpts.ActorRuntime.Configured, controller.validateOpts.ActorRuntime.Reason)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.configured, controller.Config.Actors.Substrate.ExecutorImage, "the configuration is not changed")
		})
	}
}

// TestActorsConfigDefaults checks the settings of a configuration that sets
// none of them.
func TestActorsConfigDefaults(t *testing.T) {
	assert.Equal(t, ActorSettings{
		SignedURLLifetime: 6 * time.Hour,
		callTimeout:       10 * time.Second,
		crashPollInterval: 10 * time.Second,
		gracePeriod:       30 * time.Second,
		backstopSlack:     30 * time.Second,
	}, actorSettingsFromConfig(nil).withDefaults())
	assert.Equal(t, actorSettingsFromConfig(nil), actorSettingsFromConfig(testActorsConfig(t, "a:1")))

	cfg := testActorsConfig(t, "a:1")
	cfg.Substrate.CallTimeout = &metav1.Duration{Duration: 3 * time.Second}
	assert.Equal(t, 3*time.Second, actorSettingsFromConfig(cfg).callTimeout, "the breaker follows actors.substrate.callTimeout")
}

// TestActorsConfigInvalid checks that an actors configuration that cannot be
// used leaves actor templates unavailable instead of stopping the
// controller, and that validation names what is wrong.
func TestActorsConfigInvalid(t *testing.T) {
	for _, tt := range []struct {
		name   string
		edit   func(*config.ActorsConfig)
		reason string
	}{
		{"no substrate", func(c *config.ActorsConfig) { c.Substrate = nil }, "actors.substrate is required"},
		{"invalid key", func(c *config.ActorsConfig) { c.Substrate.CAFile = "" }, "actors.substrate.caFile is required"},
		{"bad atespace", func(c *config.ActorsConfig) {
			c.Substrate.Atespaces["default"] = "Argo_Default"
		}, `actors.substrate.atespaces.default: `},
		{"egress host in the cluster domain", func(c *config.ActorsConfig) {
			c.Substrate.Egress = []config.SubstrateEgressRule{{Host: "minio.argo.svc.cluster.local"}}
		}, `actors.substrate.egress[0].host: "minio.argo.svc.cluster.local" is in the cluster domain svc.cluster.local`},
		{"executor image defaulted without a digest", func(c *config.ActorsConfig) { c.Substrate.ExecutorImage = "" }, "actors.substrate.executorImage is not set, so actors use the workflow controller's executor image, which must then be pinned by digest"},
		// substrate.New reads the CA file, which validation doesn't.
		{"missing CA file", func(c *config.ActorsConfig) { c.Substrate.CAFile = "/no/such/ca.pem" }, "read actors.substrate.caFile"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// The real runtime, which reads the CA file.
			built := stubActorRuntime(t, newActorRuntime)
			wf := wfv1.MustUnmarshalWorkflow(actorStepWorkflow)
			ctx := logging.TestContext(t.Context())
			cancel, controller := newController(ctx, wf)
			defer cancel()
			cfg := testActorsConfig(t, "api.ate-system.svc:443")
			tt.edit(cfg)
			controller.Config.Actors = cfg

			require.NoError(t, controller.updateConfig(ctx), "the controller keeps running")
			rt := controller.actorRuntime.get()
			assert.Nil(t, rt)
			info := controller.validateOpts.ActorRuntime
			assert.False(t, info.Configured)
			assert.Contains(t, info.Reason, tt.reason)
			if tt.name != "missing CA file" {
				assert.Zero(t, built.Load(), "an invalid configuration builds no runtime")
			}

			woc := operateStored(t, controller, wf)
			assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
			assert.Contains(t, woc.wf.Status.Message, "invalid spec: actor templates are not available: the workflow controller has no actor runtime configured (actors.substrate in workflow-controller-configmap): ")
			assert.Contains(t, woc.wf.Status.Message, tt.reason)
		})
	}
}

// TestActorsConfigReload checks that a reload keeps the runtime while the
// actors configuration is unchanged, replaces it, closing the old one, when
// it changes, and clears it when it is removed.
func TestActorsConfigReload(t *testing.T) {
	var made []*closableRuntime
	built := stubActorRuntime(t, func(*config.ActorsConfig) (actors.Runtime, error) {
		r := &closableRuntime{Runtime: fake.New()}
		made = append(made, r)
		return r, nil
	})
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	cfg := testActorsConfig(t, "api.ate-system.svc:443")
	controller.Config.Actors = cfg
	require.NoError(t, controller.updateConfig(ctx))
	require.Len(t, made, 1)

	// Another key changes: the runtime stays.
	controller.Config.Parallelism = 7
	require.NoError(t, controller.updateConfig(ctx))
	assert.Equal(t, int32(1), built.Load())
	rt := controller.actorRuntime.get()
	assert.Same(t, made[0], rt)
	assert.False(t, made[0].closed.Load())

	// The actors key changes: the runtime is replaced and the old one closed.
	changed := *cfg
	changed.SignedURLLifetime = &metav1.Duration{Duration: 3 * time.Hour}
	controller.Config.Actors = &changed
	require.NoError(t, controller.updateConfig(ctx))
	require.Len(t, made, 2)
	rt, settings := controller.actorRuntime.get(), controller.actorRuntime.settings
	assert.Same(t, made[1], rt)
	assert.Equal(t, 3*time.Hour, settings.SignedURLLifetime)
	assert.Eventually(t, made[0].closed.Load, 10*time.Second, 10*time.Millisecond, "the replaced runtime is closed")
	assert.True(t, controller.validateOpts.ActorRuntime.Configured)

	// It changes to an invalid one: the last good runtime stays, so running
	// actor steps continue, and each reload reports it.
	invalid := changed
	invalid.Substrate = nil
	controller.Config.Actors = &invalid
	for range 2 {
		require.NoError(t, controller.updateConfig(ctx))
		rt = controller.actorRuntime.get()
		assert.Same(t, made[1], rt, "the last good runtime is kept")
		assert.True(t, controller.validateOpts.ActorRuntime.Configured)
	}
	assert.False(t, made[1].closed.Load())
	assert.Equal(t, int32(2), built.Load())
	controller.Config.Actors = &changed
	require.NoError(t, controller.updateConfig(ctx))
	rt = controller.actorRuntime.get()
	assert.Same(t, made[1], rt, "back to the configuration in use: nothing changes")

	// The actors key goes: actor templates are unavailable.
	controller.Config.Actors = nil
	require.NoError(t, controller.updateConfig(ctx))
	rt = controller.actorRuntime.get()
	assert.Nil(t, rt)
	assert.Equal(t, &validate.ActorRuntimeInfo{}, controller.validateOpts.ActorRuntime)
	assert.Eventually(t, made[1].closed.Load, 10*time.Second, 10*time.Millisecond, "the removed runtime is closed")

	// It comes back invalid: still none, with the reason.
	broken := *cfg
	broken.Substrate = nil
	controller.Config.Actors = &broken
	require.NoError(t, controller.updateConfig(ctx))
	rt = controller.actorRuntime.get()
	assert.Nil(t, rt)
	assert.Equal(t, "actors.substrate is required", controller.validateOpts.ActorRuntime.Reason)
	assert.Equal(t, int32(2), built.Load())

	// Once it is valid, actor templates are available.
	controller.Config.Actors = cfg
	require.NoError(t, controller.updateConfig(ctx))
	assert.True(t, controller.validateOpts.ActorRuntime.Configured)
	require.Len(t, made, 3)
	assert.Same(t, made[2], controller.actorRuntime.get())
}

// mixedWorkflow runs a pod step and an actor step side by side.
const mixedWorkflow = `
metadata:
  name: mixed
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - {name: pod, template: pod}
      - {name: actor, template: actor}
  - name: pod
    container:
      image: argoproj/argosay:v2
  - name: actor
    pendingTimeout: 1m
    actor:
      image: ` + actorImage + `
      command: [sh, -c, "true"]
`

// TestActorsWithUnreachableSubstrate checks that with Agent Substrate
// configured at an address that refuses connections, or one that drops
// traffic, the controller starts, without calling Agent Substrate, and runs
// pod steps as usual, while an actor step stays Pending, retried with
// backoff, until its pendingTimeout fails it. No reconcile waits for a call:
// the actor pool makes it, and the next reconcile reads its error.
func TestActorsWithUnreachableSubstrate(t *testing.T) {
	const callTimeout = 500 * time.Millisecond
	for _, tc := range []struct {
		name    string
		address func(*testing.T) string
		message string
	}{
		{"refused", unusedAddress, "Unavailable"},
		{"black-holed", fakesubstrate.BlackHole, "within 500ms (actors.substrate.callTimeout)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := wfv1.MustUnmarshalWorkflow(mixedWorkflow)
			ctx := logging.TestContext(t.Context())
			cancel, controller := newController(ctx, wf, defaultServiceAccount)
			defer cancel()
			defer controller.actorRuntime.stopPool()
			createAgentService(t, controller, wf.Namespace)
			controller.Config.Actors = testActorsConfig(t, tc.address(t))
			controller.Config.Actors.Substrate.CallTimeout = &metav1.Duration{Duration: callTimeout}
			require.NoError(t, controller.updateConfig(ctx), "the controller starts")
			rt := controller.actorRuntime.get()
			require.NotNil(t, rt, "the Agent Substrate runtime is configured")
			assert.True(t, controller.validateOpts.ActorRuntime.Configured)

			operate := func() *wfOperationCtx {
				t.Helper()
				began := time.Now()
				woc := operateStored(t, controller, wf)
				assert.Less(t, time.Since(began), callTimeout, "a reconcile does not wait for Agent Substrate")
				return woc
			}
			woc := operate()
			require.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase, woc.wf.Status.Message)
			assert.Equal(t, "recording the actor before starting it", woc.wf.Status.Nodes.FindByDisplayName("actor").Message)
			woc = operate()
			actor := woc.wf.Status.Nodes.FindByDisplayName("actor")
			require.NotNil(t, actor)
			assert.Equal(t, "creating the actor while argo-agent starts", actor.Message, "the actor pool makes the call")
			readyAgentPod(ctx, t, woc)
			waitActorPool(t, controller)
			woc = operate()
			actor = woc.wf.Status.Nodes.FindByDisplayName("actor")
			assert.Equal(t, wfv1.NodePending, actor.Phase)
			assert.Contains(t, actor.Message, tc.message, "a transient error")
			assert.Positive(t, controller.wfQueue.NumRequeues("default/mixed"), "retried with backoff")

			setPodPhases(ctx, woc, func(node *wfv1.NodeStatus) apiv1.PodPhase {
				if node.Type == wfv1.NodeTypePod {
					return apiv1.PodSucceeded
				}
				return "" // argo-agent keeps running
			})
			woc = operate()
			assert.Equal(t, wfv1.NodeSucceeded, woc.wf.Status.Nodes.FindByDisplayName("pod").Phase, "the pod step runs as usual")
			actor = woc.wf.Status.Nodes.FindByDisplayName("actor")
			assert.Equal(t, wfv1.NodePending, actor.Phase, "the actor step waits")
			assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)

			r4BackdateNodes(t, ctx, controller, woc.wf, 2*time.Minute) // past the actor step's pendingTimeout
			woc = operate()
			actor = woc.wf.Status.Nodes.FindByDisplayName("actor")
			assert.Equal(t, wfv1.NodeFailed, actor.Phase)
			assert.Equal(t, "timeout", actor.Message)
			for range 2 {
				woc = operate()
			}
			assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
		})
	}
}

// TestActorPendingTimeout checks that an actor step's pendingTimeout fails it
// while the runtime keeps answering with transient errors.
func TestActorPendingTimeout(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
  - name: create
    pendingTimeout: 30s
    actor:
      image: `+actorImage+`
      command: [sh, -c, "true"]
`))
	unavailable := make([]error, 20)
	for i := range unavailable {
		unavailable[i] = actors.Transient(errors.New("rpc error: code = Unavailable desc = connection refused"))
	}
	h.rt.FailNext(fake.OpAgent, unavailable...)
	h.reconcile()
	create := h.node("create")
	assert.Equal(t, wfv1.NodePending, create.Phase)
	assert.Contains(t, create.Message, "connection refused")

	r4BackdateNodes(t, h.ctx(), h.controller, h.stored(), time.Minute)
	h.reconcile()
	create = h.node("create")
	assert.Equal(t, wfv1.NodeFailed, create.Phase)
	assert.Equal(t, "timeout", create.Message)
	assert.Empty(t, h.stored().Status.Actors, "no actor was started")
}

// TestActorCrashPollTransientError checks that crash polling only logs a
// transient error and polls again: the running step is not failed.
func TestActorCrashPollTransientError(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	h.handOut(create.ID)
	h.reconcile()
	require.Equal(t, wfv1.NodeRunning, h.node("create").Phase)

	before := len(h.rt.Calls())
	h.rt.FailNext(fake.OpStatus,
		actors.Transient(errors.New("rpc error: code = Unavailable desc = connection refused")),
		actors.Transient(errors.New("rpc error: code = Unavailable desc = connection refused")),
		actors.Transient(errors.New("rpc error: code = Unavailable desc = connection refused")))
	for range 3 {
		h.reconcile()
		create = h.node("create")
		assert.Equal(t, wfv1.NodeRunning, create.Phase, "a transient poll error does not fail the step")
	}
	statuses := 0
	for _, call := range h.rt.Calls()[before:] {
		if call.Op == fake.OpStatus {
			statuses++
		}
	}
	assert.GreaterOrEqual(t, statuses, 3, "polled again on each reconcile")

	// Once Agent Substrate answers again, the step completes as usual.
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	assert.Equal(t, wfv1.NodeSucceeded, h.node("create").Phase)
}

// TestActorTemplateDefaultsDropped checks that templateDefaults.actor in the
// controller's workflowDefaults is dropped at config load, with a Warning
// event on the ConfigMap, while the rest of workflowDefaults applies and
// actor templates stay available.
func TestActorTemplateDefaultsDropped(t *testing.T) {
	stubActorRuntime(t, func(*config.ActorsConfig) (actors.Runtime, error) { return fake.New(), nil })
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	controller.configController = &recordingConfigController{namespace: "argo", name: "workflow-controller-configmap"}
	recorder := controller.eventRecorderManager.(*testEventRecorderManager).eventRecorder
	controller.Config.Actors = testActorsConfig(t, "api.ate-system.svc:443")
	controller.Config.WorkflowDefaults = &wfv1.Workflow{Spec: wfv1.WorkflowSpec{
		ServiceAccountName: "kept",
		TemplateDefaults:   &wfv1.Template{Actor: &wfv1.ActorTemplate{Key: "dropped"}},
	}}
	require.NoError(t, controller.updateConfig(ctx))

	assert.Nil(t, controller.Config.WorkflowDefaults.Spec.TemplateDefaults.Actor)
	assert.Equal(t, "kept", controller.Config.WorkflowDefaults.Spec.ServiceAccountName, "the rest applies")
	assert.True(t, controller.validateOpts.ActorRuntime.Configured, "actor templates stay available")
	select {
	case e := <-recorder.Events:
		assert.Contains(t, e, "Warning InvalidWorkflowDefaults workflowDefaults.spec.templateDefaults.actor is not supported and is ignored")
	default:
		t.Fatal("no Warning event")
	}
}

// TestActorsConfigInvalidWarns checks that an actors configuration that
// cannot be used records a Warning event on the ConfigMap.
func TestActorsConfigInvalidWarns(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	controller.configController = &recordingConfigController{namespace: "argo", name: "workflow-controller-configmap"}
	recorder := controller.eventRecorderManager.(*testEventRecorderManager).eventRecorder
	controller.Config.Actors = &config.ActorsConfig{}
	require.NoError(t, controller.updateConfig(ctx))
	select {
	case e := <-recorder.Events:
		assert.Equal(t, "Warning InvalidActorsConfig Actor templates are not available: the actors configuration cannot be used: actors.substrate is required", e)
	default:
		t.Fatal("no Warning event")
	}
}

// After a reload that cannot be applied, everything the controller decides
// about actors, their egress, sizes and the artifact repository they may
// use, comes from the configuration the kept runtime was built from.
func TestActorsConfigInvalidReloadKeepsDecisions(t *testing.T) {
	const store = "s3.example.com"
	s3 := &wfv1.ArtifactRepository{S3: &wfv1.S3ArtifactRepository{S3Bucket: wfv1.S3Bucket{Bucket: "my-bucket", Endpoint: store}}}
	storeRule := actors.S3EgressRule(s3.S3.S3Bucket)
	gcs := &wfv1.ArtifactRepository{GCS: &wfv1.GCSArtifactRepository{GCSBucket: wfv1.GCSBucket{Bucket: "my-bucket"}}}
	admitStore := func(c *config.ActorsConfig) {
		c.Substrate.Egress = []config.SubstrateEgressRule{{Host: store}}
	}
	tests := map[string]struct {
		repo    *wfv1.ArtifactRepository
		applied func(*config.ActorsConfig)
		// rejected is an edit of the applied configuration; breaking it is
		// the test's.
		rejected func(*config.ActorsConfig)
		check    func(t *testing.T, h *actorHarness)
	}{
		"egress adds the store": {s3, func(*config.ActorsConfig) {}, admitStore, func(t *testing.T, h *actorHarness) {
			rules := h.rt.Egress(h.ref(h.dispatch("actors").ActorTask.ActorName))
			require.Len(t, rules, 2, "the runtime in use has no rule for the store")
			assert.Equal(t, storeRule, rules[1])
		}},
		"egress removes the store": {s3, admitStore, func(c *config.ActorsConfig) { c.Substrate.Egress = nil }, func(t *testing.T, h *actorHarness) {
			assert.Len(t, h.rt.Egress(h.ref(h.dispatch("actors").ActorTask.ActorName)), 1, "the runtime in use has a rule for the store, and would refuse another")
		}},
		"limits": {s3,
			func(c *config.ActorsConfig) { c.Limits.Default.Memory = new(resource.MustParse("2Gi")) },
			func(c *config.ActorsConfig) { c.Limits.Default.Memory = new(resource.MustParse("3Gi")) },
			func(t *testing.T, h *actorHarness) {
				assert.Equal(t, "2Gi", h.actor(h.dispatch("actors").ActorTask.ActorName).Resources.Memory.String())
			},
		},
		"substrate removed": {gcs, func(*config.ActorsConfig) {}, func(c *config.ActorsConfig) { c.Substrate = nil }, func(t *testing.T, h *actorHarness) {
			h.reconcile()
			assert.Equal(t, wfv1.WorkflowError, h.stored().Status.Phase)
			assert.Contains(t, h.stored().Status.Message, `artifact repository "default" is gcs`)
		}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			h := newActorHarness(t, artifactSteps)
			built := stubActorRuntime(t, func(*config.ActorsConfig) (actors.Runtime, error) {
				h.gate = newGatedRuntime(h.rt)
				return h.gate, nil
			})
			applied := testActorsConfig(t, "api.ate-system.svc:443")
			tt.applied(applied)
			h.controller.Config.Actors = applied
			require.NoError(t, h.controller.updateConfig(h.ctx()))
			require.Equal(t, int32(1), built.Load(), h.controller.validateOpts.ActorRuntime.Reason)

			rejected := *applied
			substrate := *applied.Substrate
			substrate.CAFile = ""
			rejected.Substrate = &substrate
			tt.rejected(&rejected)
			h.controller.Config.Actors = &rejected
			require.NoError(t, h.controller.updateConfig(h.ctx()))
			require.Equal(t, int32(1), built.Load(), "the last good runtime is kept")
			h.controller.artifactRepositories = armocks.DummyArtifactRepositories(tt.repo)

			tt.check(t, h)
		})
	}
}
