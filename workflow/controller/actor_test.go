package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/actorcalls"
)

// The actor tests run workflows whose status says they are already Running:
// the controller validates a new workflow against its configuration, which
// these tests leave without `actors`, setting the runtime directly instead.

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

type actorHarness struct {
	t          *testing.T
	controller *WorkflowController
	rt         *fake.Runtime
	// gate holds the actor pool's calls until reconcile makes them.
	gate *gatedRuntime
	wf   *wfv1.Workflow
	woc  *wfOperationCtx
}

// newActorHarness starts a controller with the fake runtime, which maps the
// namespace default to the atespace argo-default, and stores the workflow.
// Each option is a func(*fake.Runtime, *ActorSettings) that configures them,
// or another object to store, such as a WorkflowTemplate.
func newActorHarness(t *testing.T, manifest string, options ...any) *actorHarness {
	t.Helper()
	wf := wfv1.MustUnmarshalWorkflow(manifest)
	ctx := logging.TestContext(t.Context())
	objects := []any{wf, defaultServiceAccount}
	var configure []func(*fake.Runtime, *ActorSettings)
	for _, o := range options {
		if c, ok := o.(func(*fake.Runtime, *ActorSettings)); ok {
			configure = append(configure, c)
		} else {
			objects = append(objects, o)
		}
	}
	cancel, controller := newController(ctx, objects...)
	t.Cleanup(cancel)
	// The API server gives a new pod the phase Pending, which argo-agent's
	// pod has while it starts.
	controller.kubeclientset.(*kubefake.Clientset).PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if pod, ok := action.(k8stesting.CreateAction).GetObject().(*apiv1.Pod); ok && pod.Status.Phase == "" {
			pod.Status.Phase = apiv1.PodPending
		}
		return false, nil, nil
	})
	rt := fake.New()
	rt.AddNamespace("default", "argo-default")
	settings := ActorSettings{crashPollInterval: time.Nanosecond}
	for _, c := range configure {
		c(rt, &settings)
	}
	// As configureActors does with a configuration it applies.
	settings.config = controller.Config.Actors
	h := &actorHarness{t: t, controller: controller, rt: rt, wf: wf}
	h.setRuntime(rt, settings)
	t.Cleanup(func() {
		controller.actorRuntime.stopPool()
		for _, c := range rt.Calls() {
			if c.Op != fake.OpAgent {
				assert.Equal(t, "argo-default", c.Actor.Scope, "%s of %s names the atespace the actor is recorded in", c.Op, c.Actor.Name)
			}
		}
	})
	createAgentService(t, controller, wf.Namespace)
	return h
}

// setRuntime makes the controller call rt, through the harness's gate, or
// have no runtime if rt is nil.
func (h *actorHarness) setRuntime(rt actors.Runtime, settings ActorSettings) {
	if rt == nil {
		h.gate = nil
		h.controller.SetActorRuntime(h.ctx(), nil, settings)
		return
	}
	h.gate = newGatedRuntime(rt)
	h.controller.SetActorRuntime(h.ctx(), h.gate, settings)
}

// createAgentService creates the namespace's headless Service that makes
// argo-agent reachable, as the controller would.
func createAgentService(t *testing.T, controller *WorkflowController, namespace string) {
	t.Helper()
	_, err := controller.kubeclientset.CoreV1().Services(namespace).Create(t.Context(), &apiv1.Service{ObjectMeta: metav1.ObjectMeta{Name: actors.AgentService, Namespace: namespace}}, metav1.CreateOptions{})
	require.NoError(t, err)
}

func (h *actorHarness) ctx() context.Context {
	return logging.TestContext(h.t.Context())
}

// reconcile is what one operation did when it called the actor runtime
// itself: the calls the actor pool holds are made, an operation runs, and
// if it asked the pool for calls, they are made and another operation
// applies them, as the pool queueing the workflow would. The calls that
// operation asks for are held for the next reconcile.
func (h *actorHarness) reconcile() {
	h.t.Helper()
	h.runCalls()
	h.reconcileOnce()
	if actorPoolOutstanding(h.controller) > 0 {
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
	// Every goroutine that can take a call has, so the calls are made
	// together, as they would be with the runtime already answering.
	if pool := h.controller.actorRuntime.currentPool(); pool != nil {
		require.Eventually(h.t, func() bool {
			return int(h.gate.atGate.Load()) == min(pool.Outstanding(), actorcalls.PoolSize)
		}, 10*time.Second, time.Millisecond)
	}
	h.gate.setOpen(true)
	defer h.gate.setOpen(false)
	waitActorPool(h.t, h.controller)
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
	stored, err := h.controller.wfclientset.ArgoprojV1alpha1().Workflows(h.wf.Namespace).Get(h.ctx(), h.wf.Name, metav1.GetOptions{})
	require.NoError(h.t, err)
	return stored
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
	existing, err := results.Get(h.ctx(), nodeID, metav1.GetOptions{})
	switch {
	case err == nil:
		r.ResourceVersion = existing.ResourceVersion
		r.Labels = existing.Labels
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

// endLastStep runs the workflow's last step, name, to its end in one
// operation, which completes the workflow, and makes the call that settles
// its actor, so that the next operation is the first to see the workflow
// completed.
func (h *actorHarness) endLastStep(name string) {
	h.t.Helper()
	node := h.dispatch(name)
	require.NotNil(h.t, node.ActorTask, "node %s: %s", name, node.Message)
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
	return actors.ActorRef{Namespace: h.wf.Namespace, Scope: "argo-default", Name: name}
}

func TestActorRuntimeNotConfigured(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.setRuntime(nil, ActorSettings{})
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
	assert.Equal(t, "argo-default", rec.Scope)
	assert.Equal(t, wfv1.ActorCreating, rec.State)
	assert.Contains(t, wf.Finalizers, common.FinalizerActors)
	assert.Empty(t, h.rt.Actors("default"), "the record is written before the actor is started")

	h.reconcile()
	create = h.node("create")
	assert.Equal(t, wfv1.NodePending, create.Phase)
	assert.Equal(t, "waiting for argo-agent to be ready", create.Message)
	assert.Len(t, h.rt.Actors("default"), 1, "the actor is created while argo-agent starts")
	assert.Zero(t, countStarts(h.rt), "but resumed only once argo-agent is ready")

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
	egress := h.rt.Egress(h.ref(rec.Name))
	require.NotEmpty(t, egress)
	assert.Equal(t, actorAgentKey("actors-uid")+".argo-agents.default.svc.cluster.local", egress[0].Host)
	assert.Equal(t, "argo-agent:actors-uid", egress[0].JWTAudience)

	ts := h.taskSet()
	require.Contains(t, ts.Spec.Tasks, create.ID)
	task := ts.Spec.Tasks[create.ID]
	assert.Nil(t, task.Actor)
	require.NotNil(t, task.Container)
	assert.Equal(t, []string{"sh", "-c", "echo create"}, task.Container.Command)
	require.Contains(t, ts.Spec.ActorDispatch, create.ID)
	assert.Equal(t, rec.Name, ts.Spec.ActorDispatch[create.ID].ActorName)
	assert.Equal(t, "argo-default", ts.Spec.ActorDispatch[create.ID].Scope, "argo-agent accepts the task only from this atespace")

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
	assert.Equal(t, h.woc.ownActorName(lint.ID), name)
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

// TestActorNamespaceNotMapped checks that a step fails when its namespace
// is no longer mapped to an atespace: the namespace map changed since the
// workflow was submitted.
func TestActorNamespaceNotMapped(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.setRuntime(fake.New(), ActorSettings{})
	h.reconcile()
	node := h.node("create")
	assert.Equal(t, wfv1.NodeError, node.Phase)
	assert.Equal(t, `actor templates are not available in namespace "default": it is not mapped to an atespace in actors.substrate.atespaces`, node.Message)
}

// TestActorAtespaceMissing checks a step fails when the namespace is mapped to an
// atespace that does not exist.
func TestActorAtespaceMissing(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.reconcile()
	h.reconcile()
	h.readyAgent()
	h.rt.FailNext(fake.OpStart, fmt.Errorf("atespace %q does not exist: %w", "argo-default", actors.ErrScopeNotFound))
	h.reconcile()
	create := h.node("create")
	assert.Equal(t, wfv1.NodeError, create.Phase)
	assert.Equal(t, `atespace "argo-default" for namespace "default" does not exist`, create.Message)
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

func TestActorStartNotReady(t *testing.T) {
	h := newActorHarness(t, keyedSteps, func(rt *fake.Runtime, _ *ActorSettings) { rt.SetStartDelay(1) })
	h.reconcile()
	h.reconcile()
	create := h.node("create")
	assert.Equal(t, wfv1.NodePending, create.Phase)
	assert.Equal(t, "waiting for the actor to be created", create.Message, "created while argo-agent starts")
	h.reconcile()
	assert.Equal(t, "waiting for argo-agent to be ready", h.node("create").Message)
	h.readyAgent()
	h.reconcile()
	assert.NotNil(t, h.node("create").ActorTask)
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
	assert.NotEmpty(t, h.rt.Tags("default"), "the fork is a copy of the source, through a fork tag")
	h.handOut(explore.ID)
	h.complete(explore.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	assert.Equal(t, []string{source}, h.rt.Actors("default"), "a fork without a key is deleted when its step ends")
	assert.Empty(t, h.rt.Tags("default"), "and its fork tag with it")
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
	h.setRuntime(nil, ActorSettings{})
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
// that lost the task, is ignored.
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
        requests:
          cpu: 500m
`), func(c *WorkflowController) {
		defaultMemory := apiresource.MustParse("2Gi")
		c.Config.Actors = &config.ActorsConfig{Limits: config.ActorLimits{Default: config.ActorSize{Memory: &defaultMemory}}}
	})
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
		"own":     {"500m", "2Gi"}, // the namespace's default size for what is not set
	}, recorded)

	// The duration is the size times the time from hand-out to the step's end.
	create := h.node("create")
	create.ActorTask.DispatchedAt = metav1.NewTime(create.FinishedAt.Add(-100 * time.Second))
	h.woc.setActorResourcesDuration(create)
	assert.Equal(t, wfv1.NewResourceDuration(200*time.Second), create.ResourcesDuration[apiv1.ResourceCPU], "2 CPUs for 100s")
	assert.Equal(t, wfv1.NewResourceDuration(4096*time.Second), create.ResourcesDuration[apiv1.ResourceMemory], "4Gi for 100s, in units of 100Mi")
}

// For a later joiner, an actor that ran a step and is gone is not
// created again, though no step is running in it.
func TestActorMissingForLaterJoiner(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.runStep("create")
	require.Equal(t, wfv1.NodeSucceeded, create.Phase)
	h.rt.Remove(h.ref(create.ActorTask.ActorName))
	join := h.dispatch("join")
	assert.Equal(t, wfv1.NodeError, join.Phase)
	assert.Equal(t, `actor key "s" has run and is now missing; it is not created again`, join.Message)
	assert.Empty(t, h.rt.Actors("default"), "not created again")
}

// While Agent Substrate is unreachable, the actor pool stops calling it
// after the calls out when the first finds it unavailable, which are at most
// its size, so a workflow with many actor steps makes no more calls, and its
// pod steps run as usual.
func TestActorUnreachableSubstrateAtScale(t *testing.T) {
	const steps = 25
	var tasks strings.Builder
	for i := range steps {
		fmt.Fprintf(&tasks, "      - {name: a%d, template: own}\n", i)
	}
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    dag:
      tasks:
      - {name: pod, template: pod}
`+tasks.String()+`
  - name: pod
    container:
      image: argoproj/argosay:v2
  - name: own
    actor:
      image: `+actorImage+`
      command: [true]
`))
	unavailable := make([]error, 10*steps)
	for i := range unavailable {
		unavailable[i] = actors.Unavailable(errors.New("rpc error: code = Unavailable desc = connection refused"))
	}
	h.rt.FailNext(fake.OpStart, unavailable...)
	h.reconcile() // records the actors
	h.reconcile() // creates argo-agent, which the steps wait for
	h.readyAgent()
	h.reconcile()
	starts := countCalls(h.rt, fake.OpStart)
	assert.Positive(t, starts, "the steps start their actors")
	assert.LessOrEqual(t, starts, actorcalls.PoolSize, "the calls out when the first failed, and none after")
	h.reconcile()
	assert.Equal(t, starts, countCalls(h.rt, fake.OpStart), "no call while the runtime is unavailable")
	for i := range steps {
		assert.Equal(t, wfv1.NodePending, h.node(fmt.Sprintf("a%d", i)).Phase)
	}
	makePodsPhase(h.ctx(), h.woc, apiv1.PodSucceeded)
	h.reconcile()
	assert.Equal(t, wfv1.NodeSucceeded, h.node("pod").Phase, "the pod step runs as usual")
	assert.Equal(t, wfv1.WorkflowRunning, h.stored().Status.Phase)
}

// A workflow with more actor steps ready than the actor pool has goroutines
// asks the pool to start them all in one operation, which waits for none of
// the calls, and offers every task once the calls have returned.
func TestActorManyStarts(t *testing.T) {
	const steps = actorcalls.PoolSize*3 + 5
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
	assert.Equal(t, steps, countPrepares(h.rt), "each created once, while argo-agent started")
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

// startCalls lists the Start calls made on rt, in order: "prepare" for one
// that only creates the actor, "start" for one that resumes it.
func startCalls(rt *fake.Runtime) []string {
	var calls []string
	for _, c := range rt.Calls() {
		switch {
		case c.Op == fake.OpStart && c.Prepare:
			calls = append(calls, "prepare")
		case c.Op == fake.OpStart:
			calls = append(calls, "start")
		}
	}
	return calls
}

// An actor no step has run in is created while argo-agent starts, once its
// record is persisted, and resumed only once argo-agent is ready; it is
// created once, however many operations wait for argo-agent.
func TestActorCreatedWhileAgentStarts(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.reconcile()
	assert.Empty(t, startCalls(h.rt), "the record is persisted first")

	h.reconcile()
	assert.Equal(t, []string{"prepare"}, startCalls(h.rt))
	agentReady, _ := h.woc.agentReady()
	assert.False(t, agentReady)
	rec := h.stored().Status.Actors[0]
	assert.Equal(t, wfv1.ActorCreating, rec.State)
	assert.Equal(t, h.node("create").ID, rec.LastNodeID, "the step that creates the actor owns it")
	ref := h.woc.actorRef(&rec)
	assert.True(t, h.controller.actorRuntime.prepared(ref))

	for range 2 {
		h.reconcile()
		assert.Equal(t, "waiting for argo-agent to be ready", h.node("create").Message)
	}
	assert.Equal(t, []string{"prepare"}, startCalls(h.rt), "created once")

	h.readyAgent()
	h.reconcile()
	assert.NotNil(t, h.node("create").ActorTask)
	assert.Equal(t, []string{"prepare", "start"}, startCalls(h.rt), "resumed once argo-agent is ready")
	assert.False(t, h.controller.actorRuntime.prepared(ref), "forgotten once started")
}

// A cold start, whose actor takes longer to create than argo-agent to
// start: the step's Start carries the creation on once argo-agent is ready,
// and the actor is created once.
func TestActorColdStart(t *testing.T) {
	h := newActorHarness(t, keyedSteps, func(rt *fake.Runtime, _ *ActorSettings) { rt.SetStartDelay(4) })
	h.reconcile()
	h.reconcile()
	assert.Equal(t, "waiting for the actor to be created", h.node("create").Message)
	h.readyAgent()
	for range 5 {
		if h.node("create").ActorTask != nil {
			break
		}
		h.reconcile()
	}
	require.NotNil(t, h.node("create").ActorTask)
	calls := startCalls(h.rt)
	require.NotEmpty(t, calls)
	assert.Equal(t, "prepare", calls[0], "creation began while argo-agent started")
	assert.Equal(t, "start", calls[len(calls)-1])
	assert.Len(t, h.rt.Actors("default"), 1)
	h.handOut(h.node("create").ID)
	h.complete(h.node("create").ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	assert.Equal(t, wfv1.NodeSucceeded, h.node("create").Phase)
}

// A step that ends while argo-agent starts deletes the actor created for it.
func TestActorCreatedWhileAgentStartsIsDeleted(t *testing.T) {
	h := newActorHarness(t, ownSteps(1), pollHourly)
	h.reconcile()
	h.reconcile()
	require.Equal(t, []string{"prepare"}, startCalls(h.rt))
	require.Len(t, h.rt.Actors("default"), 1)
	h.shutdown(wfv1.ShutdownStrategyStop)
	h.reconcile()
	h.reconcile()
	assert.Equal(t, wfv1.NodeFailed, h.node("a0").Phase)
	assert.Empty(t, h.rt.Actors("default"))
	assert.Equal(t, []string{"prepare"}, startCalls(h.rt), "never resumed")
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

// Once the namespace is mapped to another atespace, no step uses an actor
// created in the old one, and the controller does not delete it: a call
// would be for another actor. The finalizer stays, and an event says why.
func TestActorNamespaceMappedElsewhere(t *testing.T) {
	for step, created := range map[string]bool{"create": false, "join": true} {
		t.Run(step, func(t *testing.T) {
			h := newActorHarness(t, keyedSteps)
			create := h.dispatch("create")
			require.NotNil(t, create.ActorTask, create.Message)
			name := create.ActorTask.ActorName
			h.handOut(create.ID)
			h.reconcile()
			if created {
				h.complete(create.ID, wfv1.NodeSucceeded, "")
			}
			h.runCalls()
			h.events()
			runtimeCalls := func() int { return len(h.rt.Calls()) - countCalls(h.rt, fake.OpAgent) }
			h.rt.AddNamespace("default", "other")
			calls := runtimeCalls()
			for range 4 {
				h.reconcile()
			}
			node := h.node(step)
			message := fmt.Sprintf(`actor %s was created in atespace "argo-default", but namespace "default" is now mapped to "other"; restore the mapping, or annotate the workflow workflows.argoproj.io/actors-abandon="true" to leave its actors once it has completed`, name)
			assert.Equal(t, wfv1.NodeError, node.Phase)
			assert.Equal(t, message, node.Message)
			events := h.events()
			if created {
				assert.Contains(t, eventWithReason(events, "ActorAtespaceChanged"), message)
			}
			assert.Contains(t, eventWithReason(events, "ActorCleanupBlocked"), message)
			assert.True(t, h.stored().Status.Fulfilled())
			assert.Contains(t, h.stored().Finalizers, common.FinalizerActors)
			assert.Equal(t, calls, runtimeCalls(), "no call is made for the actor")
			assert.NotEqual(t, wfv1.ActorDeleted, h.actor(name).State)
		})
	}
}
