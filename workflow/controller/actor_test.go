package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	varkeys "github.com/argoproj/argo-workflows/v4/util/variables/keys"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/actorcalls"
	wfutil "github.com/argoproj/argo-workflows/v4/workflow/util"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
)

// The actor tests run workflows whose status says they are already Running,
// which the controller doesn't validate, so a test reaches what the controller
// itself checks as a step starts. unstarted makes one that is validated.

const (
	actorImage      = "my/agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	otherActorImage = "my/other@sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

// actorWorkflow is a workflow named actors running main, with the templates
// given, already Running.
func actorWorkflow(templates string) string {
	return `
metadata:
  name: actors
  namespace: default
  uid: actors-uid
spec:
  entrypoint: main
  templates:
` + templates + `
status:
  phase: Running
  startedAt: "2026-12-09T00:00:00Z"
`
}

// keyedSteps runs create, then join, in the actor of key s.
var keyedSteps = actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: join
        template: join
  - name: create
    actor:
      key: s
      image: ` + actorImage + `
      command: [sh, -c, "echo create"]
  - name: join
    actor:
      key: s
      command: [sh, -c, "echo join"]
`)

// testActorsConfig is a valid actors configuration.
func testActorsConfig() *config.ActorsConfig {
	return &config.ActorsConfig{Substrate: &config.SubstrateConfig{
		Address:   "api.ate-system.svc:443",
		CAFile:    "/var/run/ate/trust-bundle.pem",
		TokenFile: "/var/run/secrets/ate/token",
		Issuer: config.SubstrateIssuer{
			URL:         "https://idp.ate-system.svc",
			TrustBundle: config.SubstrateTrustBundle{SignerName: "servicedns.podcert.ate.dev/identity"},
		},
		ExecutorImage: actorImage,
	}}
}

type actorHarness struct {
	t          *testing.T
	controller *WorkflowController
	rt         *fake.Runtime
	// gate holds the actor pool's calls until reconcile makes them.
	gate *fake.Gated
	// starts records the Start requests the runtime was given.
	starts *startRecorder
	wf     *wfv1.Workflow
	woc    *wfOperationCtx
}

// newActorHarness starts a controller with the fake runtime, which serves the
// namespace default, and stores the workflow.
// Each option is a func(*fake.Runtime) that configures them,
// the *config.ActorsConfig the runtime was built from, actorTimings, an
// actorPollInterval, or another object to store, such as a WorkflowTemplate.
func newActorHarness(t *testing.T, manifest string, options ...any) *actorHarness {
	t.Helper()
	wf := wfv1.MustUnmarshalWorkflow(manifest)
	ctx := logging.TestContext(t.Context())
	objects := []any{wf, defaultServiceAccount}
	cfg := testActorsConfig()
	var configure []func(*fake.Runtime)
	for _, o := range options {
		switch o := o.(type) {
		case func(*fake.Runtime):
			configure = append(configure, o)
		case *config.ActorsConfig:
			cfg = o
		case actorTimings:
			setActorTimings(t, o.grace, o.slack)
		case actorPollInterval:
			old := actorCrashPollInterval
			actorCrashPollInterval = time.Duration(o)
			t.Cleanup(func() { actorCrashPollInterval = old })
		default:
			objects = append(objects, o)
		}
	}
	cancel, controller := newController(ctx, objects...)
	t.Cleanup(cancel)
	controller.requeueTime = 10 * time.Second
	// The API server gives a new pod the phase Pending, which argo-agent's
	// pod has while it starts.
	controller.kubeclientset.(*kubefake.Clientset).PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if pod, ok := action.(k8stesting.CreateAction).GetObject().(*apiv1.Pod); ok && pod.Status.Phase == "" {
			pod.Status.Phase = apiv1.PodPending
		}
		return false, nil, nil
	})
	rt := fake.New()
	rt.AddNamespace("default")
	for _, c := range configure {
		c(rt)
	}
	h := &actorHarness{t: t, controller: controller, rt: rt, wf: wf}
	h.setRuntime(rt, cfg)
	t.Cleanup(controller.actorRuntime.stopPool)
	createAgentService(t, controller, wf.Namespace)
	return h
}

// setRuntime makes the controller call rt, through the harness's gate, or
// have no runtime if rt is nil.
func (h *actorHarness) setRuntime(rt actors.Runtime, cfg *config.ActorsConfig) {
	if rt == nil {
		h.gate = nil
		h.controller.SetActorRuntime(h.ctx(), nil, cfg)
		return
	}
	h.starts = &startRecorder{Runtime: rt}
	h.gate = fake.NewGated(h.starts)
	h.controller.SetActorRuntime(h.ctx(), h.gate, cfg)
}

// startRecorder is a runtime that records the Start requests it is given.
type startRecorder struct {
	actors.Runtime
	mu   sync.Mutex
	reqs []actors.StartRequest
}

func (r *startRecorder) Start(ctx context.Context, req actors.StartRequest) (actors.StartResult, error) {
	r.mu.Lock()
	r.reqs = append(r.reqs, req)
	r.mu.Unlock()
	return r.Runtime.Start(ctx, req)
}

// lastStart is the last Start request for the actor name.
func (h *actorHarness) lastStart(name string) actors.StartRequest {
	h.t.Helper()
	h.starts.mu.Lock()
	defer h.starts.mu.Unlock()
	for _, v := range slices.Backward(h.starts.reqs) {
		if req := v; req.Actor.Name == name {
			return req
		}
	}
	require.FailNow(h.t, "no Start", name)
	return actors.StartRequest{}
}

// createAgentService creates the namespace's headless Service that makes
// argo-agent reachable, as the administrator does.
func createAgentService(t *testing.T, controller *WorkflowController, namespace string) {
	t.Helper()
	_, err := controller.kubeclientset.CoreV1().Services(namespace).Create(t.Context(), &apiv1.Service{ObjectMeta: metav1.ObjectMeta{Name: actors.AgentService, Namespace: namespace}}, metav1.CreateOptions{})
	require.NoError(t, err)
}

func (h *actorHarness) ctx() context.Context {
	return logging.TestContext(h.t.Context())
}

// reconcile makes the calls the actor pool holds, runs an operation, and, if
// it asked the pool for calls, makes them and runs another operation, which
// applies them, as the pool queueing the workflow would. The calls that
// operation asks for are held for the next reconcile.
func (h *actorHarness) reconcile() {
	h.t.Helper()
	h.runCalls()
	h.reconcileOnce()
	if h.callsOut() > 0 {
		h.runCalls()
		h.reconcileOnce()
	}
}

// runCalls makes the calls the actor pool holds, and waits for them to
// return.
func (h *actorHarness) runCalls() {
	h.t.Helper()
	if h.gate == nil {
		return
	}
	// The calls reach the gate before it opens, as many as both lanes take
	// at once, so they are made together, as they would be with the runtime
	// already answering. Those queued behind them pass the open gate.
	if h.controller.actorRuntime.currentPool() != nil {
		require.Eventually(h.t, func() bool {
			return int(h.gate.AtGate.Load()) >= min(h.callsOut(), actorcalls.FastCallWorkers)
		}, 10*time.Second, time.Millisecond)
	}
	h.gate.SetOpen(true)
	defer h.gate.SetOpen(false)
	h.waitActorPool()
}

// reconcileOnce runs one operation on the workflow as stored.
func (h *actorHarness) reconcileOnce() {
	h.t.Helper()
	stored, err := h.controller.wfclientset.ArgoprojV1alpha1().Workflows(h.wf.Namespace).Get(h.ctx(), h.wf.Name, metav1.GetOptions{})
	require.NoError(h.t, err)
	h.woc = newWorkflowOperationCtx(h.ctx(), stored, h.controller)
	h.woc.operate(h.ctx())
}

// stored is the workflow as stored.
func (h *actorHarness) stored() *wfv1.Workflow {
	h.t.Helper()
	stored, err := h.getStored()
	require.NoError(h.t, err)
	return stored
}

// getStored is stored for the condition of a require.Eventually, which must
// not fail the test as it runs in a goroutine of its own.
func (h *actorHarness) getStored() (*wfv1.Workflow, error) {
	return h.controller.wfclientset.ArgoprojV1alpha1().Workflows(h.wf.Namespace).Get(h.ctx(), h.wf.Name, metav1.GetOptions{})
}

// processStored puts the stored workflow in the informer's cache, as the
// test's informer follows no writes, queues it, and processes the queue's next
// item. It returns the workflow as then stored, or nil if any of it fails, for
// the condition of a require.Eventually (getStored).
func (h *actorHarness) processStored() *wfv1.Workflow {
	wf, err := h.getStored()
	if err != nil {
		return nil
	}
	un, err := wfutil.ToUnstructured(wf)
	if err != nil || h.controller.wfInformer.GetIndexer().Update(un) != nil {
		return nil
	}
	h.controller.wfQueue.Add(wf.Namespace + "/" + wf.Name)
	if !h.controller.processNextItem(h.ctx()) {
		return nil
	}
	wf, err = h.getStored()
	if err != nil {
		return nil
	}
	return wf
}

// node is the stored workflow's node of display name name.
func (h *actorHarness) node(name string) *wfv1.NodeStatus {
	h.t.Helper()
	node := h.stored().Status.Nodes.FindByDisplayName(name)
	require.NotNil(h.t, node, "node %s", name)
	return node
}

// readyAgent makes the workflow's argo-agent pod Running and ready.
func (h *actorHarness) readyAgent() {
	h.t.Helper()
	readyAgentPod(h.ctx(), h.t, h.woc)
}

// readyAgentPod makes the argo-agent pod of woc's workflow Running and
// ready.
func readyAgentPod(ctx context.Context, t *testing.T, woc *wfOperationCtx) {
	t.Helper()
	pods := woc.controller.kubeclientset.CoreV1().Pods(woc.wf.Namespace)
	pod, err := pods.Get(ctx, woc.getAgentPodName(), metav1.GetOptions{})
	require.NoError(t, err)
	pod.Status.Phase = apiv1.PodRunning
	pod.Status.Conditions = []apiv1.PodCondition{{Type: apiv1.PodReady, Status: apiv1.ConditionTrue}}
	updated, err := pods.Update(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	waitForInformer(ctx, woc.controller.PodController.TestingPodInformer(), updated, func(obj any) bool {
		return obj.(*apiv1.Pod).Status.Phase == apiv1.PodRunning
	})
}

// dispatch reconciles until the node's task is offered, making argo-agent
// ready when it is waited for.
func (h *actorHarness) dispatch(name string) *wfv1.NodeStatus {
	h.t.Helper()
	for range 6 {
		h.reconcile()
		node := h.stored().Status.Nodes.FindByDisplayName(name)
		if node != nil && (node.ActorTask != nil || node.Fulfilled()) {
			return node
		}
		if node != nil && strings.HasPrefix(node.Message, "waiting for argo-agent to be ready") {
			h.readyAgent()
		}
	}
	require.FailNow(h.t, "node not dispatched", name)
	return nil
}

// writeResult writes the result argo-agent and the executor write for the
// node's task.
func (h *actorHarness) writeResult(nodeID string, completed bool, result wfv1.NodeResult) {
	h.t.Helper()
	results := h.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskResults(h.wf.Namespace)
	r := &wfv1.WorkflowTaskResult{
		ObjectMeta: metav1.ObjectMeta{
			Name:      nodeID,
			Namespace: h.wf.Namespace,
			UID:       types.UID("result-" + nodeID),
			Labels: map[string]string{
				common.LabelKeyWorkflow:               h.wf.Name,
				common.LabelKeyReportOutputsCompleted: "false",
			},
		},
		NodeResult: result,
	}
	if completed {
		r.Labels[common.LabelKeyReportOutputsCompleted] = "true"
	}
	if node, err := h.stored().Status.Nodes.Get(nodeID); err == nil && node.ActorTask != nil {
		// As argo-agent records who it handed the task to.
		r.Annotations = handedTo(node.ActorTask.ActorName)
	}
	existing, err := results.Get(h.ctx(), nodeID, metav1.GetOptions{})
	switch {
	case err == nil:
		r.ResourceVersion = existing.ResourceVersion
		r.Labels = existing.Labels
		r.Annotations = existing.Annotations
		if completed {
			r.Labels[common.LabelKeyReportOutputsCompleted] = "true"
		}
		r, err = results.Update(h.ctx(), r, metav1.UpdateOptions{})
	case apierr.IsNotFound(err):
		r, err = results.Create(h.ctx(), r, metav1.CreateOptions{})
	}
	require.NoError(h.t, err)
	waitForInformer(h.ctx(), h.controller.taskResultInformer, r, func(obj any) bool {
		cached := obj.(*wfv1.WorkflowTaskResult)
		return cached.Labels[common.LabelKeyReportOutputsCompleted] == r.Labels[common.LabelKeyReportOutputsCompleted] && cached.Phase == r.Phase
	})
}

// handOut creates the node's task result, as argo-agent does when it hands
// the task out.
func (h *actorHarness) handOut(nodeID string) {
	h.t.Helper()
	h.writeResult(nodeID, false, wfv1.NodeResult{})
}

// complete completes the node's task result.
func (h *actorHarness) complete(nodeID string, phase wfv1.NodePhase, message string) {
	h.t.Helper()
	h.writeResult(nodeID, true, wfv1.NodeResult{Phase: phase, Message: message, Outputs: &wfv1.Outputs{ExitCode: new("0")}})
}

// runStep dispatches the node's task, hands it out, completes it
// successfully, and reconciles once more.
func (h *actorHarness) runStep(name string) *wfv1.NodeStatus {
	h.t.Helper()
	node := h.dispatch(name)
	require.NotNil(h.t, node.ActorTask, "node %s: %s", name, node.Message)
	h.handOut(node.ID)
	h.complete(node.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	return h.node(name)
}

// endLastStep runs the workflow's last step, join, to its end in one
// operation, which completes the workflow, and makes the call that settles
// its actor, so that the next operation is the first to see the workflow
// completed.
func (h *actorHarness) endLastStep() {
	h.t.Helper()
	node := h.dispatch("join")
	require.NotNil(h.t, node.ActorTask, "node join: %s", node.Message)
	h.handOut(node.ID)
	h.complete(node.ID, wfv1.NodeSucceeded, "")
	h.runCalls()
	h.reconcileOnce()
	h.runCalls()
}

// taskSet is the workflow's WorkflowTaskSet as stored.
func (h *actorHarness) taskSet() *wfv1.WorkflowTaskSet {
	h.t.Helper()
	ts, err := h.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(h.wf.Namespace).Get(h.ctx(), h.wf.Name, metav1.GetOptions{})
	require.NoError(h.t, err)
	return ts
}

// actor is the stored record of the actor named name.
func (h *actorHarness) actor(name string) wfv1.ActorStatus {
	h.t.Helper()
	actors := h.stored().Status.Actors
	i := slices.IndexFunc(actors, func(a wfv1.ActorStatus) bool { return a.Name == name })
	require.GreaterOrEqual(h.t, i, 0, "actor %s", name)
	return actors[i]
}

func (h *actorHarness) ref(name string) actors.ActorRef {
	return actors.ActorRef{Namespace: h.wf.Namespace, Name: name}
}

func TestActorRuntimeNotConfigured(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.setRuntime(nil, nil)
	h.reconcile()
	node := h.node("create")
	assert.Equal(t, wfv1.NodeError, node.Phase)
	assert.Equal(t, actorRuntimeNotConfiguredMessage, node.Message)
	assert.Empty(t, h.stored().Status.Actors)
}

func TestActorKeyedLifecycle(t *testing.T) {
	h := newActorHarness(t, keyedSteps)

	h.reconcile()
	create := h.node("create")
	assert.Equal(t, wfv1.NodePending, create.Phase)
	assert.Equal(t, "recording the actor before starting it", create.Message)
	wf := h.stored()
	require.Len(t, wf.Status.Actors, 1)
	rec := wf.Status.Actors[0]
	assert.Equal(t, "s", rec.Key)
	assert.Equal(t, wfv1.ActorCreating, rec.State)
	assert.Contains(t, wf.Finalizers, common.FinalizerActors)
	assert.Empty(t, h.rt.Actors("default"), "the record is written before the actor is started")

	h.reconcile()
	create = h.node("create")
	assert.Equal(t, wfv1.NodePending, create.Phase)
	assert.Equal(t, "waiting for argo-agent to be ready", create.Message)
	assert.Empty(t, h.rt.Actors("default"), "the actor is created once argo-agent is ready, which its executor calls at once")

	h.readyAgent()
	h.reconcile()
	create = h.node("create")
	assert.Equal(t, wfv1.NodePending, create.Phase, "Pending until argo-agent hands the task out")
	require.NotNil(t, create.ActorTask)
	assert.Equal(t, rec.Name, create.ActorTask.ActorName)
	assert.Equal(t, []string{rec.Name}, h.rt.Actors("default"))
	assert.Equal(t, wfv1.ActorRunning, h.actor(rec.Name).State)
	assert.Equal(t, int32(1), h.actor(rec.Name).StepCount)
	assert.Equal(t, create.ID, h.actor(rec.Name).LastNodeID)
	network := h.lastStart(rec.Name).Network
	assert.Equal(t, actors.Endpoint{Host: actorAgentKey("actors-uid") + ".argo-agents.default.svc.cluster.local", Port: actors.AgentPort}, network.Agent)
	assert.Equal(t, "fake:actors-uid", network.AgentAudience, "the audience argo-agent checks the actor's tokens for")

	ts := h.taskSet()
	require.Contains(t, ts.Spec.Tasks, create.ID)
	task := ts.Spec.Tasks[create.ID]
	assert.Nil(t, task.Actor)
	require.NotNil(t, task.Container)
	assert.Equal(t, []string{"sh", "-c", "echo create"}, task.Container.Command)
	require.Contains(t, ts.Spec.ActorDispatch, create.ID)
	assert.Equal(t, rec.Name, ts.Spec.ActorDispatch[create.ID].ActorName)

	h.handOut(create.ID)
	h.reconcile()
	create = h.node("create")
	assert.Equal(t, wfv1.NodeRunning, create.Phase)
	assert.Equal(t, types.UID("result-"+create.ID), create.ActorTask.TaskResultUID)

	h.complete(create.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	h.reconcile()
	create = h.node("create")
	assert.Equal(t, wfv1.NodeSucceeded, create.Phase)
	assert.Equal(t, "0", *create.Outputs.ExitCode)
	status, err := h.rt.Status(h.ctx(), h.ref(rec.Name))
	require.NoError(t, err)
	assert.Equal(t, actors.StateRunning, status.State, "the next step, join, takes the running actor over")
	ts = h.taskSet()
	assert.NotContains(t, ts.Spec.Tasks, create.ID, "a finished task leaves the task set")
	assert.NotContains(t, ts.Spec.ActorDispatch, create.ID)

	join := h.node("join")
	require.NotNil(t, join.ActorTask, join.Message)
	nextGroup := h.stored().Status.Nodes.FindByDisplayName("[1]")
	require.NotNil(t, nextGroup)
	assert.Contains(t, h.node("create").Children, nextGroup.ID, "an actor node is its own outbound node, so the next steps hang off it")
	assert.Equal(t, rec.Name, join.ActorTask.ActorName, "the join runs in the actor its key's creator made")
	assert.Equal(t, int32(2), h.actor(rec.Name).StepCount)
	h.handOut(join.ID)
	h.complete(join.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	assert.Equal(t, wfv1.NodeSucceeded, h.node("join").Phase)
	assert.Zero(t, countCalls(h.rt, fake.OpSuspend), "the actor is deleted next, so no snapshot is taken")
	assert.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)

	assert.True(t, reconciliationNeeded(h.stored()), "a completed workflow holding the actors finalizer is reconciled")
	h.reconcile()
	wf = h.stored()
	assert.NotContains(t, wf.Finalizers, common.FinalizerActors)
	assert.Equal(t, wfv1.ActorDeleted, wf.Status.Actors[0].State)
	assert.Empty(t, h.rt.Actors("default"), "actorGC OnWorkflowCompletion deletes the actors")
	assert.False(t, reconciliationNeeded(wf))
}

func TestActorOwnActorDeletedAtStepEnd(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: lint
        template: lint
    - - name: after
        template: lint
  - name: lint
    actor:
      image: `+actorImage+`
      source: echo hi
      command: [sh]
`))
	lint := h.dispatch("lint")
	require.NotNil(t, lint.ActorTask)
	name := lint.ActorTask.ActorName
	assert.True(t, strings.HasPrefix(name, actorAgentKey(h.wf.UID)+"-"), name)
	first, second := h.woc.newOwnActorName(), h.woc.newOwnActorName()
	assert.NotEqual(t, first, second, "a name is never used twice, even by runs that start in the same second")
	assert.Empty(t, h.actor(name).Key)
	task := h.taskSet().Spec.Tasks[lint.ID]
	require.NotNil(t, task.Script, "an actor with a source runs as a script")
	assert.Equal(t, "echo hi", task.Script.Source)

	h.handOut(lint.ID)
	h.complete(lint.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	assert.NotContains(t, h.rt.Actors("default"), name, "an own actor is deleted when its step ends")
	assert.False(t, slices.ContainsFunc(h.stored().Status.Actors, func(a wfv1.ActorStatus) bool { return a.Name == name }), "and its record dropped")
	after := h.dispatch("after")
	require.NotNil(t, after.ActorTask, after.Message)
	assert.NotEqual(t, name, after.ActorTask.ActorName, "each step without a key gets its own actor")
}

func TestActorKeyNeverCreated(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    actor:
      key: s
      command: [true]
`))
	h.reconcile()
	node := h.node("actors")
	assert.Equal(t, wfv1.NodeError, node.Phase)
	assert.Equal(t, `actor key "s" does not exist: no step has created it`, node.Message)
}

func TestActorImageMismatch(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: other
        template: other
  - name: create
    actor:
      key: s
      image: `+actorImage+`
      command: [true]
  - name: other
    actor:
      key: s
      image: `+otherActorImage+`
      command: [true]
`))
	h.runStep("create")
	other := h.node("other")
	assert.Equal(t, wfv1.NodeError, other.Phase)
	assert.Equal(t, `actor key "s" was created from image `+actorImage+`, not `+otherActorImage+`: an actor's image never changes`, other.Message)
	assert.Equal(t, actorImage, h.stored().Status.Actors[0].Image, "recorded when the actor is created")
}

func TestActorImageWithoutDigest(t *testing.T) {
	for _, image := range []string{"alpine:3.24", "alpine:3.24@sha256:abc"} {
		t.Run(image, func(t *testing.T) {
			h := newActorHarness(t, actorWorkflow(`
  - name: main
    inputs:
      parameters:
      - name: image
        value: "`+image+`"
    actor:
      image: "{{inputs.parameters.image}}"
      command: [true]
`))
			h.reconcile()
			node := h.node("actors")
			assert.Equal(t, wfv1.NodeError, node.Phase)
			assert.Equal(t, `templates.main.actor.image "`+image+`" must be pinned by digest, for example alpine:3.24@sha256:<digest>`, node.Message, "the example is the image cut at its digest")
		})
	}
}

// TestActorNamespaceNotServed checks that a step fails when the runtime
// does not serve its namespace, which can change after the workflow was
// submitted.
func TestActorNamespaceNotServed(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.setRuntime(fake.New(), testActorsConfig())
	create := h.dispatch("create")
	assert.Equal(t, wfv1.NodeError, create.Phase)
	assert.Equal(t, `actor templates are not available in namespace "default": the actor runtime does not serve it`, create.Message)
}

func TestActorTransientStartError(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.reconcile()
	h.reconcile()
	h.readyAgent()
	h.rt.FailNext(fake.OpStart, actors.Transient(errors.New("no worker has room for the actor")))
	h.reconcile()
	create := h.node("create")
	assert.Equal(t, wfv1.NodePending, create.Phase)
	assert.Contains(t, create.Message, "no worker has room for the actor")
	assert.Nil(t, create.ActorTask)

	h.reconcile()
	assert.NotNil(t, h.node("create").ActorTask, "the next reconcile starts the actor")
}

// A cold start, whose actor takes several Starts to run: the step waits
// with the runtime's message, its Start carries the creation on, and the
// actor is created once.
func TestActorStartNotReady(t *testing.T) {
	h := newActorHarness(t, keyedSteps, func(rt *fake.Runtime) { rt.SetStartDelay(3) })
	h.reconcile()
	h.reconcile()
	assert.Equal(t, "waiting for argo-agent to be ready", h.node("create").Message)
	h.readyAgent()
	h.reconcile()
	create := h.node("create")
	assert.Equal(t, wfv1.NodePending, create.Phase)
	assert.Equal(t, "waiting for the actor to resume", create.Message)
	for range 5 {
		if h.node("create").ActorTask != nil {
			break
		}
		h.reconcile()
	}
	create = h.node("create")
	require.NotNil(t, create.ActorTask, create.Message)
	assert.Len(t, h.rt.Actors("default"), 1, "created once")
	h.handOut(create.ID)
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	assert.Equal(t, wfv1.NodeSucceeded, h.node("create").Phase)
}

func TestActorCrash(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	h.handOut(create.ID)
	require.NoError(t, h.rt.Crash(h.ref(create.ActorTask.ActorName), "OOMKilled"))
	h.reconcile()
	create = h.node("create")
	assert.Equal(t, wfv1.NodeError, create.Phase)
	assert.Equal(t, "actor crashed: OOMKilled", create.Message)
	// The suspend that settles the ended step's actor finds it crashed. The
	// workflow has completed, so the operation that reads it then asks for
	// the actor's deletion.
	h.runCalls()
	h.reconcileOnce()
	assert.Equal(t, wfv1.ActorCrashed, h.actor(create.ActorTask.ActorName).State)
}

// A poll that fails for a transient reason is only logged, and made again:
// the running step goes on, and completes as usual.
func TestActorCrashPollTransientError(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	h.handOut(create.ID)
	h.reconcile()
	require.Equal(t, wfv1.NodeRunning, h.node("create").Phase)

	before := countCalls(h.rt, fake.OpStatus)
	refused := actors.Transient(errors.New("connection refused"))
	h.rt.FailNext(fake.OpStatus, refused, refused, refused)
	for range 3 {
		h.reconcile()
		assert.Equal(t, wfv1.NodeRunning, h.node("create").Phase, "a transient poll error does not fail the step")
	}
	assert.GreaterOrEqual(t, countCalls(h.rt, fake.OpStatus)-before, 3, "polled again")

	h.complete(create.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	assert.Equal(t, wfv1.NodeSucceeded, h.node("create").Phase)
}

// A step's pendingTimeout fails it while the runtime keeps answering with
// transient errors.
func TestActorPendingTimeout(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    pendingTimeout: 30s
    actor:
      image: `+actorImage+`
      command: [true]
`))
	h.readyForStarts()
	h.rt.FailNext(fake.OpStart, slices.Repeat([]error{actors.Transient(errors.New("connection refused"))}, 20)...)
	h.reconcile()
	node := h.node("actors")
	assert.Equal(t, wfv1.NodePending, node.Phase)
	assert.Contains(t, node.Message, "connection refused")

	r4BackdateNodes(t, h.ctx(), h.controller, h.stored(), time.Minute)
	h.reconcile()
	node = h.node("actors")
	assert.Equal(t, wfv1.NodeFailed, node.Phase)
	assert.Equal(t, "timeout", node.Message)
	assert.Nil(t, node.ActorTask, "never offered")
	assert.Empty(t, h.rt.Actors("default"), "no actor was started")
}

func TestActorMissingAfterItRan(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	h.handOut(create.ID)
	h.rt.Remove(h.ref(create.ActorTask.ActorName))
	h.reconcile()
	create = h.node("create")
	assert.Equal(t, wfv1.NodeError, create.Phase)
	assert.Equal(t, `actor key "s" has run and is now missing; it is not created again`, create.Message)
}

func TestActorFork(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: explore
        template: explore
  - name: create
    actor:
      key: s
      image: `+actorImage+`
      command: [true]
  - name: explore
    actor:
      forkFrom: s
      command: [true]
`))
	create := h.runStep("create")
	source := create.ActorTask.ActorName
	explore := h.dispatch("explore")
	require.NotNil(t, explore.ActorTask, explore.Message)
	fork := explore.ActorTask.ActorName
	assert.NotEqual(t, source, fork)
	_, err := h.rt.Status(h.ctx(), h.ref(fork))
	require.NoError(t, err)
	assert.Equal(t, source, h.lastStart(fork).ForkFrom, "the fork is a copy of the source")
	h.handOut(explore.ID)
	h.complete(explore.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	assert.Equal(t, []string{source}, h.rt.Actors("default"), "a fork without a key is deleted when its step ends")
}

func TestActorStepFailsOnShutdownBeforeStart(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.reconcile()
	wf := h.stored()
	wf.Spec.Shutdown = wfv1.ShutdownStrategyStop
	_, err := h.controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Update(h.ctx(), wf, metav1.UpdateOptions{})
	require.NoError(t, err)
	h.reconcile()
	assert.Equal(t, wfv1.NodeFailed, h.node("create").Phase)
	assert.Empty(t, h.rt.Actors("default"))
	assert.Equal(t, wfv1.ActorDeleted, h.stored().Status.Actors[0].State, "an actor recorded for a step that never ran is deleted")
}

func TestActorFinalizerWithoutRuntime(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.runStep("create")
	h.runStep("join")
	require.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
	h.setRuntime(nil, nil)
	h.reconcile()
	assert.Contains(t, h.stored().Finalizers, common.FinalizerActors, "the finalizer stays while the actors can't be deleted")
	assert.Len(t, h.rt.Actors("default"), 1)
}

func TestActorStepFails(t *testing.T) {
	h := newActorHarness(t, withActorGC(keyedSteps, wfv1.ActorGCRetain))
	create := h.dispatch("create")
	h.handOut(create.ID)
	h.complete(create.ID, wfv1.NodeFailed, "main: Error (exit code 1)")
	h.reconcile()
	create = h.node("create")
	assert.Equal(t, wfv1.NodeFailed, create.Phase)
	assert.Equal(t, "main: Error (exit code 1)", create.Message)
	assert.Equal(t, wfv1.ActorSuspended, h.actor(create.ActorTask.ActorName).State, "the actor of a failed step is suspended like any other")
	assert.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
}

// Only the result whose UID the node's task recorded when it was handed out
// applies: one created in its place, for example by an earlier argo-agent
// that lost the task, is ignored, though it names the same actor.
func TestActorTaskResultUIDFence(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	h.handOut(create.ID)
	h.reconcile()
	require.Equal(t, types.UID("result-"+create.ID), h.node("create").ActorTask.TaskResultUID)

	results := h.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskResults(h.wf.Namespace)
	require.NoError(t, results.Delete(h.ctx(), create.ID, metav1.DeleteOptions{}))
	other := &wfv1.WorkflowTaskResult{
		ObjectMeta: metav1.ObjectMeta{
			Name:      create.ID,
			Namespace: h.wf.Namespace,
			UID:       "other",
			Labels: map[string]string{
				common.LabelKeyWorkflow:               h.wf.Name,
				common.LabelKeyReportOutputsCompleted: "true",
			},
			Annotations: handedTo(create.ActorTask.ActorName),
		},
		NodeResult: wfv1.NodeResult{Phase: wfv1.NodeSucceeded, Outputs: &wfv1.Outputs{ExitCode: new("0")}},
	}
	other, err := results.Create(h.ctx(), other, metav1.CreateOptions{})
	require.NoError(t, err)
	waitForInformer(h.ctx(), h.controller.taskResultInformer, other, func(obj any) bool {
		return obj.(*wfv1.WorkflowTaskResult).UID == "other"
	})
	h.reconcile()
	create = h.node("create")
	assert.Equal(t, wfv1.NodeRunning, create.Phase, "a result with another UID does not end the node")
	assert.Equal(t, types.UID("result-"+create.ID), create.ActorTask.TaskResultUID)
	assert.Nil(t, h.woc.cachedActorResult(create), "nor does it say that the task has stopped")
}

func TestActorResourcesDuration(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: join
        template: join
    - - name: explore
        template: explore
    - - name: own
        template: own
  - name: create
    actor:
      key: s
      image: `+actorImage+`
      command: [true]
      resources:
        limits:
          cpu: "2"
          memory: 4Gi
  - name: join
    actor:
      key: s
      command: [true]
  - name: explore
    actor:
      forkFrom: s
      command: [true]
  - name: own
    actor:
      image: `+actorImage+`
      command: [true]
      resources:
        limits:
          cpu: 500m
`))
	// The size is recorded when the actor is: a key's actor keeps it, and a
	// fork takes its source's. A one-off actor's record is dropped once its
	// step ends, so each is read while its step runs.
	recorded := map[string][2]string{}
	for _, name := range []string{"create", "join", "explore", "own"} {
		node := h.dispatch(name)
		require.NotNil(t, node.ActorTask, "%s: %s", name, node.Message)
		r := h.actor(node.ActorTask.ActorName).Resources
		require.NotNil(t, r, name)
		recorded[name] = [2]string{r.CPU.String(), r.Memory.String()}
		h.handOut(node.ID)
		h.complete(node.ID, wfv1.NodeSucceeded, "")
		h.reconcile()
		node = h.node(name)
		require.Equal(t, wfv1.NodeSucceeded, node.Phase, "%s: %s", name, node.Message)
		assert.Contains(t, node.ResourcesDuration, apiv1.ResourceCPU, "%s: an actor step has its own resources duration", name)
	}
	assert.Equal(t, map[string][2]string{
		"create":  {"2", "4Gi"},
		"join":    {"2", "4Gi"},    // the size of the step that created the key's actor
		"explore": {"2", "4Gi"},    // a fork is the size of its source
		"own":     {"500m", "1Gi"}, // the default size for what is not set
	}, recorded)

	// The duration is the size times the time from hand-out to the step's end.
	create := h.node("create")
	create.ActorTask.DispatchedAt = metav1.NewTime(create.FinishedAt.Add(-100 * time.Second))
	h.woc.setActorResourcesDuration(create)
	assert.Equal(t, wfv1.NewResourceDuration(200*time.Second), create.ResourcesDuration[apiv1.ResourceCPU], "2 CPUs for 100s")
	assert.Equal(t, wfv1.NewResourceDuration(4096*time.Second), create.ResourcesDuration[apiv1.ResourceMemory], "4Gi for 100s, in units of 100Mi")
}

// For a later joiner, an actor that ran a step and is gone is not
// created again, though no step is running in it and the joiner could create
// one from its image.
func TestActorMissingForLaterJoiner(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: between
        template: own
    - - name: join
        template: create
  - name: create
    actor:
      key: s
      image: `+actorImage+`
      command: [true]
  - name: own
    actor:
      image: `+actorImage+`
      command: [true]
`))
	create := h.runStep("create")
	require.Equal(t, wfv1.NodeSucceeded, create.Phase)
	between := h.dispatch("between")
	h.rt.Remove(h.ref(create.ActorTask.ActorName))
	h.handOut(between.ID)
	h.complete(between.ID, wfv1.NodeSucceeded, "")
	join := h.dispatch("join")
	assert.Equal(t, wfv1.NodeError, join.Phase)
	assert.Equal(t, `actor key "s" has run and is now missing; it is not created again`, join.Message)
	assert.NotContains(t, h.rt.Actors("default"), create.ActorTask.ActorName, "not created again")
}

// A workflow with more actor steps ready than the actor pool has goroutines
// asks the pool to start them all in one operation, which waits for none of
// the calls, and offers every task once the calls have returned.
func TestActorManyStarts(t *testing.T) {
	const steps = actorcalls.SlowCallWorkers*3 + 5
	var tasks strings.Builder
	for i := range steps {
		fmt.Fprintf(&tasks, "      - {name: a%d, template: own}\n", i)
	}
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    dag:
      tasks:
`+tasks.String()+`
  - name: own
    actor:
      image: `+actorImage+`
      command: [true]
`), pollHourly)
	h.readyForStarts()
	h.reconcileOnce()
	for i := range steps {
		node := h.node(fmt.Sprintf("a%d", i))
		assert.Equal(t, wfv1.NodePending, node.Phase)
		assert.Equal(t, "the actor is starting", node.Message, "a%d waits for its call", i)
	}
	h.runCalls()
	assert.Equal(t, steps, countStarts(h.rt), "one start for each actor")
	h.reconcileOnce()
	for i := range steps {
		assert.NotNil(t, h.node(fmt.Sprintf("a%d", i)).ActorTask, "a%d is offered once its start has returned", i)
	}
}

// With disableAgentPodCreation, no argo-agent pod is ever created, so an
// actor step fails at once rather than wait for one.
func TestActorAgentPodCreationDisabled(t *testing.T) {
	h := newActorHarness(t, keyedSteps, func(c *WorkflowController) { c.Config.DisableAgentPodCreation = true })
	h.reconcile()
	create := h.node("create")
	assert.Equal(t, wfv1.NodeError, create.Phase)
	assert.Equal(t, actorAgentDisabledMessage, create.Message)
	assert.Empty(t, h.stored().Status.Actors, "no actor is recorded")
	assert.Empty(t, h.rt.Calls())
}

// readyAgentIfCreated makes argo-agent ready if the last operation created
// it.
func (h *actorHarness) readyAgentIfCreated() {
	h.t.Helper()
	if _, err := h.controller.kubeclientset.CoreV1().Pods(h.wf.Namespace).Get(h.ctx(), h.woc.getAgentPodName(), metav1.GetOptions{}); err == nil {
		h.readyAgent()
	}
}

// suspendsOf lists the actors suspended by calls.
func suspendsOf(calls []fake.Call) []string {
	var names []string
	for _, c := range calls {
		if c.Op == fake.OpSuspend {
			names = append(names, c.Actor.Name)
		}
	}
	return names
}

// A step that runs next on a key takes the actor over running, in the
// operation that ends the step before it: the actor is not suspended, so
// not snapshotted, in between. It is suspended once no step uses it.
func TestActorBackToBackStepsKeepActorRunning(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: join
        template: join
    - - name: pod
        template: pod
  - name: pod
    container:
      image: argoproj/argosay:v2
`+actorTemplates))
	create := h.dispatch("create")
	h.handOut(create.ID)
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	before := len(h.rt.Calls())
	h.reconcile()
	join := h.node("join")
	require.NotNil(t, join.ActorTask, join.Message)
	assert.Equal(t, create.ActorTask.ActorName, join.ActorTask.ActorName)
	assert.Empty(t, suspendsOf(h.rt.Calls()[before:]), "not suspended between create and join")
	rec := h.sRecord()
	assert.Equal(t, join.ID, rec.LastNodeID)
	assert.Equal(t, wfv1.ActorRunning, rec.State)
	assert.Equal(t, int32(2), rec.StepCount)

	h.handOut(join.ID)
	h.complete(join.ID, wfv1.NodeSucceeded, "")
	before = len(h.rt.Calls())
	h.reconcile()
	assert.Equal(t, wfv1.NodeSucceeded, h.node("join").Phase)
	assert.Equal(t, []string{rec.Name}, suspendsOf(h.rt.Calls()[before:]), "suspended once no step runs next in it")
	assert.Equal(t, wfv1.ActorSuspended, h.sRecord().State)
}

// A step that runs next with a retryStrategy checkpoints the running actor
// it takes over, which suspends it, and a failed attempt is reverted to
// that checkpoint: the last snapshot taken.
func TestActorBackToBackStepWithRetryStrategyCheckpoints(t *testing.T) {
	h := newActorHarness(t, retriedJoin("      limit: 1"))
	create := h.dispatch("create")
	h.handOut(create.ID)
	name := create.ActorTask.ActorName
	require.NoError(t, h.rt.Write(h.ref(name), "state", "base"))
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	before := len(h.rt.Calls())
	h.reconcileOnce()
	assert.Equal(t, actorcalls.CheckpointMessage, h.node("fix(0)").Message)
	assert.Equal(t, h.node("fix(0)").ID, h.sRecord().LastNodeID, "fix owns the actor while the checkpoint is out, so it is not suspended")
	h.runCalls()
	h.reconcile()
	calls := h.rt.Calls()[before:]
	assert.Empty(t, suspendsOf(calls), "no suspend besides the checkpoint")
	assert.True(t, slices.ContainsFunc(calls, func(c fake.Call) bool { return c.Op == fake.OpCheckpoint && c.Actor.Name == name }))
	rec := h.sRecord()
	require.NotNil(t, rec.Checkpoint)
	assert.Equal(t, h.rt.SnapshotGeneration(h.ref(name)), rec.Checkpoint.Generation, "the checkpoint is the actor's last snapshot")

	h.failAttempt("fix(0)", "broken")
	retry := h.dispatch("fix(1)")
	require.NotNil(t, retry.ActorTask, retry.Message)
	value, _ := h.rt.Read(h.ref(name), "state")
	assert.Equal(t, "base", value, "reverted to the checkpoint")
}

// A step that ends with no step running next in its actor suspends it in
// the same operation.
func TestActorSuspendedWithoutNextStep(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: pod
        template: pod
    - - name: join
        template: join
  - name: pod
    container:
      image: argoproj/argosay:v2
`+actorTemplates))
	create := h.dispatch("create")
	h.handOut(create.ID)
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	before := len(h.rt.Calls())
	h.reconcile()
	assert.Equal(t, []string{create.ActorTask.ActorName}, suspendsOf(h.rt.Calls()[before:]))
	rec := h.sRecord()
	assert.Equal(t, wfv1.ActorSuspended, rec.State)
	assert.Equal(t, create.ID, rec.LastNodeID)
}

// An operation that returns before running the workflow's steps, here as the
// workflow is suspended, still suspends the actor of a step that ended.
func TestActorSuspendedWhenOperationReturnsEarly(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	h.handOut(create.ID)
	h.updateStored(func(wf *wfv1.Workflow) { wf.Spec.Suspend = new(true) })
	h.complete(create.ID, wfv1.NodeSucceeded, "")
	before := len(h.rt.Calls())
	h.reconcile()
	assert.Equal(t, wfv1.NodeSucceeded, h.node("create").Phase)
	assert.Nil(t, h.stored().Status.Nodes.FindByDisplayName("join"), "the suspended workflow runs no step")
	assert.Equal(t, []string{create.ActorTask.ActorName}, suspendsOf(h.rt.Calls()[before:]))
	assert.Equal(t, wfv1.ActorSuspended, h.sRecord().State)
}

// The task carries the settings a pod's executor has in its environment:
// whether stdout is the step's result, the trace it continues, and how often
// progress is read and reported, if both are set.
func TestActorTaskExecutorSettings(t *testing.T) {
	manifest := actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: join
        template: join
        arguments: {parameters: [{name: r, value: "{{steps.create.outputs.result}}"}]}
  - name: create
    actor:
      key: s
      image: ` + actorImage + `
      command: [true]
  - name: join
    inputs: {parameters: [{name: r}]}
    actor:
      key: s
      command: [true]
`)
	for _, ticks := range []bool{true, false} {
		h := newActorHarness(t, manifest, func(c *WorkflowController) {
			c.progressPatchTickDuration = time.Minute
			c.progressFileTickDuration = 0
			if ticks {
				c.progressFileTickDuration = 3 * time.Second
			}
		})
		create := h.dispatch("create")
		require.NotNil(t, create.ActorTask, create.Message)
		task := h.taskSet().Spec.ActorDispatch[create.ID]
		assert.True(t, task.IncludeScriptOutput, "a later step uses its result")
		assert.NotEmpty(t, task.TraceContext["traceparent"])
		if ticks {
			assert.Equal(t, &metav1.Duration{Duration: time.Minute}, task.ProgressPatchTickDuration)
			assert.Equal(t, &metav1.Duration{Duration: 3 * time.Second}, task.ProgressFileTickDuration)
		} else {
			assert.Nil(t, task.ProgressPatchTickDuration)
			assert.Nil(t, task.ProgressFileTickDuration)
		}
		h.handOut(create.ID)
		h.writeResult(create.ID, true, wfv1.NodeResult{Phase: wfv1.NodeSucceeded, Outputs: &wfv1.Outputs{ExitCode: new("0"), Result: new("ok")}})
		h.reconcile()
		join := h.dispatch("join")
		require.NotNil(t, join.ActorTask, join.Message)
		assert.False(t, h.taskSet().Spec.ActorDispatch[join.ID].IncludeScriptOutput, "nothing uses its result")
	}
}

// No actor is started for a workflow that is being deleted: nothing would be
// left to delete it.
func TestActorNotStartedWhileWorkflowIsDeleted(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.updateStored(func(wf *wfv1.Workflow) {
		now := metav1.Now()
		wf.DeletionTimestamp = &now
	})
	h.reconcile()
	create := h.node("create")
	assert.Equal(t, wfv1.NodeError, create.Phase)
	assert.Equal(t, "the workflow is being deleted, so no actor is started", create.Message)
	assert.Empty(t, h.rt.Actors("default"))
}

// A crash is an Error, which only some retry policies retry: the message
// says so when the step's doesn't.
func TestActorCrashMessageWithRetryPolicy(t *testing.T) {
	for policy, message := range map[wfv1.RetryPolicy]string{
		wfv1.RetryPolicyOnFailure: "actor crashed: OOMKilled; not retried because retryPolicy is OnFailure",
		wfv1.RetryPolicyAlways:    "actor crashed: OOMKilled",
	} {
		h := newActorHarness(t, retriedJoin("      limit: 1\n      retryPolicy: "+string(policy)))
		h.runStep("create")
		fix := h.dispatch("fix(0)")
		require.NotNil(t, fix.ActorTask, fix.Message)
		h.handOut(fix.ID)
		require.NoError(t, h.rt.Crash(h.ref(fix.ActorTask.ActorName), "OOMKilled"))
		h.reconcile()
		fix = h.node("fix(0)")
		assert.Equal(t, wfv1.NodeError, fix.Phase)
		assert.Equal(t, message, fix.Message)
	}
}

// While argo-agent's init container can't start, the waiting step says why.
func TestActorWaitsForAgentInitContainer(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.reconcile()
	h.reconcile()
	pod := h.agentPod()
	pod.Status.InitContainerStatuses = []apiv1.ContainerStatus{{
		Name:  common.InitContainerName,
		State: apiv1.ContainerState{Waiting: &apiv1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "can't pull"}},
	}}
	updated, err := h.controller.kubeclientset.CoreV1().Pods("default").Update(h.ctx(), pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	waitForInformer(h.ctx(), h.controller.PodController.TestingPodInformer(), updated, func(obj any) bool {
		return len(obj.(*apiv1.Pod).Status.InitContainerStatuses) == 1
	})
	h.reconcile()
	create := h.node("create")
	assert.Equal(t, wfv1.NodePending, create.Phase)
	assert.Contains(t, create.Message, "waiting for argo-agent to be ready")
	assert.Contains(t, create.Message, "ImagePullBackOff")
}

// A runtime call that panics fails its step, and is counted as a panic of the
// operation itself is.
func TestActorRuntimePanicCounted(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.setRuntime(fake.Panicking{Runtime: h.rt}, testActorsConfig())
	for range 5 {
		h.reconcile()
		h.readyAgentIfCreated()
	}
	assert.Equal(t, "the actor runtime call panicked: a bug in the runtime", h.node("create").Message)
	attribs := attribute.NewSet(attribute.String("cause", "OperationPanic"))
	count, err := testExporter.GetInt64CounterValue(h.ctx(), "error_count", &attribs)
	require.NoError(t, err)
	assert.Equal(t, int64(1), count)
}

func init() {
	// Every operation polls the actors of running steps, so a test sees a
	// crash at its next reconcile.
	actorCrashPollInterval = time.Nanosecond
}

// ownStep is a workflow of a step a0 in its own actor, beside a pod step
// named pod.
var ownStep = actorWorkflow(`
  - name: main
    dag:
      tasks:
      - {name: pod, template: pod}
      - {name: a0, template: own}
  - name: pod
    container:
      image: argoproj/argosay:v2
  - name: own
    actor:
      image: ` + actorImage + `
      command: [true]
`)

// actorPollInterval is how often actors are polled for a crash, as a harness
// option. Tests that use it do not run in parallel.
type actorPollInterval time.Duration

// pollHourly keeps crash polls out of the counts: an actor polled once is not
// due again.
const pollHourly = actorPollInterval(time.Hour)

// readyForStarts reconciles until argo-agent is created, and makes it ready,
// so the next operation starts the actors.
func (h *actorHarness) readyForStarts() {
	h.t.Helper()
	for range 3 {
		h.reconcile()
		if _, err := h.controller.kubeclientset.CoreV1().Pods(h.wf.Namespace).Get(h.ctx(), h.woc.getAgentPodName(), metav1.GetOptions{}); err == nil {
			h.readyAgent()
			return
		}
	}
	require.FailNow(h.t, "argo-agent not created")
}

// events drains the events recorded so far.
func (h *actorHarness) events() []string {
	recorder := h.controller.eventRecorderManager.(*testEventRecorderManager).eventRecorder
	var events []string
	for {
		select {
		case e := <-recorder.Events:
			events = append(events, e)
		default:
			return events
		}
	}
}

// cleanupBlockedEvent is the first ActorCleanupBlocked warning of events, or
// "".
func cleanupBlockedEvent(events []string) string {
	for _, e := range events {
		if strings.HasPrefix(e, "Warning ActorCleanupBlocked ") {
			return e
		}
	}
	return ""
}

// actorTimings are the grace period and backstop slack of interrupted actor
// steps, as a harness option.
type actorTimings struct{ grace, slack time.Duration }

// setActorTimings sets the grace period and backstop slack of interrupted
// actor steps until the test ends. Tests that call it do not run in parallel.
func setActorTimings(t *testing.T, grace, slack time.Duration) {
	t.Helper()
	oldGrace, oldSlack := actorGracePeriod, actorBackstopSlack
	actorGracePeriod, actorBackstopSlack = grace, slack
	t.Cleanup(func() { actorGracePeriod, actorBackstopSlack = oldGrace, oldSlack })
}

// handedTo are the annotations argo-agent puts on the task result of a task
// it hands to the actor name.
func handedTo(name string) map[string]string {
	return map[string]string{common.AnnotationKeyActorTask: fmt.Sprintf(`{"actorName":%q}`, name)}
}

// A task result handed to another actor than the node's, left from an
// earlier run of the step under the same node ID, does not end the node:
// only the result of the task the node handed out does.
func TestActorResultOfAnotherActorIgnored(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	require.NotNil(t, create.ActorTask, create.Message)
	results := h.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskResults(h.wf.Namespace)
	stale, err := results.Create(h.ctx(), &wfv1.WorkflowTaskResult{
		ObjectMeta: metav1.ObjectMeta{
			Name: create.ID, Namespace: h.wf.Namespace, UID: "stale",
			Labels:      map[string]string{common.LabelKeyWorkflow: h.wf.Name, common.LabelKeyReportOutputsCompleted: "true"},
			Annotations: handedTo("earlier-actor"),
		},
		NodeResult: wfv1.NodeResult{Phase: wfv1.NodeSucceeded, Outputs: &wfv1.Outputs{ExitCode: new("0")}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	waitForInformer(h.ctx(), h.controller.taskResultInformer, stale, func(obj any) bool { return obj.(*wfv1.WorkflowTaskResult).UID == "stale" })
	h.reconcile()
	create = h.node("create")
	assert.Equal(t, wfv1.NodePending, create.Phase, "the earlier run's result does not end the node")
	assert.Empty(t, create.ActorTask.TaskResultUID)
}

// A step created after the workflow's deadline, in the operation that sees
// the step before it complete, is failed before its actor is resumed, and
// its task is never offered, as a pod is not created past the deadline.
func TestActorStepAfterDeadlineNotStarted(t *testing.T) {
	for name, tc := range map[string]struct {
		manifest string
		// before are the steps before join, the last of which ends past the
		// deadline.
		before []string
	}{
		"actor still running": {keyedSteps, []string{"create"}},
		"actor suspended": {actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: lint
        template: lint
    - - name: join
        template: join
  - name: lint
    actor:
      image: ` + actorImage + `
      command: [sh, -c, "echo lint"]
` + actorTemplates), []string{"create", "lint"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newActorHarness(t, tc.manifest)
			last := len(tc.before) - 1
			for _, step := range tc.before[:last] {
				h.runStep(step)
			}
			node := h.dispatch(tc.before[last])
			require.NotNil(t, node.ActorTask, node.Message)
			if last > 0 {
				h.reconcile()
				require.Equal(t, wfv1.ActorSuspended, h.sRecord().State)
			}
			h.handOut(node.ID)
			h.complete(node.ID, wfv1.NodeSucceeded, "")
			h.updateStored(func(wf *wfv1.Workflow) {
				wf.Spec.ActiveDeadlineSeconds = new(int64(1))
				wf.Status.StartedAt = metav1.NewTime(time.Now().Add(-time.Hour))
			})
			h.reconcile()
			require.Equal(t, wfv1.NodeSucceeded, h.node(node.DisplayName).Phase)
			join := h.node("join")
			assert.Equal(t, wfv1.NodeFailed, join.Phase)
			assert.Equal(t, common.DeadlineExceededMessage, join.Message)
			assert.Nil(t, join.ActorTask, "never offered")
			assert.Equal(t, 1, actorCalls(h.rt, fake.OpStart, h.sRecord().Name), "the actor is not resumed for the step")
		})
	}
}

// A workflow's actor steps use at most wfv1.MaxActorKeys keys: a step that
// would create one more fails, and one that reaches the cap does not. An
// actor without a key does not count, and a key whose actor was deleted before
// it ran a step has its place already.
func TestActorKeysCapped(t *testing.T) {
	for name, tt := range map[string]struct {
		existing int
		others   []wfv1.ActorStatus
		fails    bool
	}{
		"below the cap":     {existing: wfv1.MaxActorKeys - 1},
		"at the cap":        {existing: wfv1.MaxActorKeys, fails: true},
		"actor without key": {existing: wfv1.MaxActorKeys - 1, others: []wfv1.ActorStatus{{Name: "own", State: wfv1.ActorRunning, StepCount: 1, LastNodeID: "elsewhere"}}},
		"deleted key":       {existing: wfv1.MaxActorKeys - 1, others: []wfv1.ActorStatus{{Name: "deleted", Key: "s", State: wfv1.ActorDeleted}}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newActorHarness(t, keyedSteps)
			h.updateStored(func(wf *wfv1.Workflow) {
				for i := range tt.existing {
					wf.Status.Actors = append(wf.Status.Actors, wfv1.ActorStatus{Name: fmt.Sprintf("other-%d", i), Key: fmt.Sprintf("k%d", i), State: wfv1.ActorSuspended, StepCount: 1})
				}
				wf.Status.Actors = append(wf.Status.Actors, tt.others...)
			})
			create := h.dispatch("create")
			if !tt.fails {
				assert.NotNil(t, create.ActorTask, create.Message)
				return
			}
			assert.Equal(t, wfv1.NodeError, create.Phase)
			assert.Equal(t, actorKeysExceededMessage("s"), create.Message)
			assert.Zero(t, countStarts(h.rt))
		})
	}
}

// While argo-agent's container crash-loops, its pod Running, the step whose
// task is out keeps it, and a step waiting for argo-agent says why: the pod
// restarts argo-agent, and only a pod that has failed ends the steps.
func TestActorAgentCrashLoopKeepsSteps(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	require.NotNil(t, create.ActorTask, create.Message)
	h.handOut(create.ID)
	pods := h.controller.kubeclientset.CoreV1().Pods(h.wf.Namespace)
	pod, err := pods.Get(h.ctx(), h.woc.getAgentPodName(), metav1.GetOptions{})
	require.NoError(t, err)
	pod.Status.Conditions = nil
	pod.Status.ContainerStatuses = []apiv1.ContainerStatus{{Name: common.MainContainerName, RestartCount: 3, State: apiv1.ContainerState{Waiting: &apiv1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}
	updated, err := pods.Update(h.ctx(), pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	waitForInformer(h.ctx(), h.controller.PodController.TestingPodInformer(), updated, func(obj any) bool {
		return len(obj.(*apiv1.Pod).Status.ContainerStatuses) > 0
	})
	for range 3 {
		h.reconcileOnce()
	}
	create = h.node("create")
	assert.False(t, create.Fulfilled(), create.Message)
	require.NotNil(t, create.ActorTask, "the task stays out")

	h.complete(create.ID, wfv1.NodeSucceeded, "")
	for range 3 {
		h.reconcile()
	}
	require.Equal(t, wfv1.NodeSucceeded, h.node("create").Phase)
	join := h.node("join")
	assert.Equal(t, wfv1.NodePending, join.Phase)
	assert.Contains(t, join.Message, "CrashLoopBackOff")
	assert.Nil(t, join.ActorTask)
}

// A size over actors.limits.max is refused when the step runs, before its
// actor is created: the workflow may have been submitted without the
// controller's limits to check it against.
func TestActorSizeOverMax(t *testing.T) {
	cfg := testActorsConfig()
	cfg.Limits.Max.CPU = new(resource.MustParse("2"))
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    actor:
      image: `+actorImage+`
      command: [true]
      resources:
        limits:
          cpu: "8"
`), cfg)
	node := h.dispatch("actors")
	assert.Equal(t, wfv1.NodeError, node.Phase)
	assert.Equal(t, "templates.main.actor.resources.limits.cpu 8 exceeds the maximum actor size (actors.limits.max.cpu: 2)", node.Message)
	assert.Zero(t, countStarts(h.rt))
}

// The controller validates workflows with what the runtime's configuration
// says: its size limit and the hosts it lets actors reach.
func TestActorValidationFromConfig(t *testing.T) {
	cfg := testActorsConfig()
	cfg.Limits.Max.CPU = new(resource.MustParse("2"))
	cfg.Substrate.Egress = []config.SubstrateEgressRule{{Host: "s3.listed.example"}}
	h := newActorHarness(t, keyedSteps, cfg)
	info := h.controller.validateOpts().ActorRuntime
	assert.True(t, info.Configured)
	assert.Equal(t, cfg.Limits.Max, info.MaxSize)
	require.NotNil(t, info.AdminHosts.Admits)
	assert.True(t, info.AdminHosts.Admits("s3.listed.example", 443))

	h.setRuntime(nil, cfg)
	assert.Equal(t, &validate.ActorRuntimeInfo{}, h.controller.validateOpts().ActorRuntime, "no runtime")
}

// An actor step's metrics may use {{node.taskName}}.
func TestActorMetricsTaskName(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps: [[{name: step, template: step}]]
  - name: step
    actor:
      image: `+actorImage+`
      command: [true]
    metrics:
      prometheus:
      - name: actor_task_total
        help: Actor steps by task.
        labels: [{key: task, value: "{{node.taskName}}"}]
        counter: {value: "1"}
`))
	node := h.runStep("step")
	attribs := attribute.NewSet(attribute.String("task", h.woc.actorTaskName(node, &wfv1.Template{Name: "step"})))
	count, err := testExporter.GetFloat64CounterValue(h.ctx(), "actor_task_total", &attribs)
	require.NoError(t, err)
	assert.InDelta(t, 1, count, 0)
}

// {{workflow.failures}} gives a failed actor step its task name, and no pod.
func TestActorWorkflowFailures(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps: [[{name: step, template: step}]]
  - name: step
    actor:
      image: `+actorImage+`
      command: [true]
`))
	node := h.dispatch("step")
	h.handOut(node.ID)
	h.complete(node.ID, wfv1.NodeFailed, "boom")
	h.runCalls()
	h.reconcileOnce()
	require.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
	taskName := h.woc.actorTaskName(node, &wfv1.Template{Name: "step"})
	assert.Contains(t, h.woc.globalParams()[varkeys.WorkflowFailures.Template()], `\"podName\":\"\",\"taskName\":\"`+taskName+`\"`)
}

// The task offered is the actor template as a container or script, with every
// field of it, and the actor is started with the template's size.
func TestActorTemplateFieldsReachTaskAndRuntime(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: container
        template: container
      - name: script
        template: script
  - name: container
    actor:
      image: `+actorImage+`
      command: [sh]
      args: [-c, make]
      workingDir: /src
      env: [{name: A, value: b}]
      resources: {limits: {cpu: "2", memory: 3Gi}}
  - name: script
    actor:
      image: `+actorImage+`
      command: [sh]
      workingDir: /src
      env: [{name: A, value: b}]
      source: make
`))
	container, script := h.dispatch("container"), h.dispatch("script")
	require.NotNil(t, container.ActorTask, container.Message)
	require.NotNil(t, script.ActorTask, script.Message)
	want := apiv1.Container{
		Name:       common.MainContainerName,
		Image:      actorImage,
		Command:    []string{"sh"},
		WorkingDir: "/src",
		Env:        []apiv1.EnvVar{{Name: "A", Value: "b"}},
	}
	tasks := h.taskSet().Spec.Tasks
	assert.Equal(t, wfv1.ScriptTemplate{Container: want, Source: "make"}, *tasks[script.ID].Script)
	want.Args = []string{"-c", "make"}
	assert.Equal(t, want, *tasks[container.ID].Container)

	size := h.lastStart(container.ActorTask.ActorName).Resources
	assert.Equal(t, "2", size.CPU.String())
	assert.Equal(t, "3Gi", size.Memory.String())
	assert.Equal(t, actors.Resources{}, h.lastStart(script.ActorTask.ActorName).Resources, "the runtime's default")
}

// The progress an actor step reports while it runs is its node's.
func TestActorProgress(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	h.writeResult(create.ID, false, wfv1.NodeResult{Progress: "3/7"})
	h.reconcile()
	create = h.node("create")
	assert.Equal(t, wfv1.NodeRunning, create.Phase)
	assert.Equal(t, wfv1.Progress("3/7"), create.Progress)
}

// A fork whose source the runtime cannot use fails with the source's key.
func TestActorForkSourceUnusable(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: explore
        template: explore
`+actorTemplates))
	h.runStep("create")
	h.rt.FailNext(fake.OpStart, actors.ErrSourceUnusable)
	explore := h.dispatch("explore")
	assert.Equal(t, wfv1.NodeError, explore.Phase)
	assert.Contains(t, explore.Message, `cannot fork actor key "s": `)
}

// An actor step holds its template's mutex until it ends.
func TestActorSynchronization(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: a
        template: locked
      - name: b
        template: locked
  - name: locked
    synchronization: {mutexes: [{name: m}]}
    actor:
      image: `+actorImage+`
      command: [true]
`))
	a := h.dispatch("a")
	require.NotNil(t, a.ActorTask, a.Message)
	b := h.node("b")
	assert.Nil(t, b.ActorTask)
	assert.Contains(t, b.Message, "Waiting for")
	h.handOut(a.ID)
	h.complete(a.ID, wfv1.NodeSucceeded, "")
	b = h.dispatch("b")
	assert.NotNil(t, b.ActorTask, b.Message)
}
