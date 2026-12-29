package controller

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

func (h *actorHarness) agentPod() *apiv1.Pod {
	h.t.Helper()
	pod, err := h.controller.kubeclientset.CoreV1().Pods(h.wf.Namespace).Get(h.ctx(), h.woc.getAgentPodName(), metav1.GetOptions{})
	require.NoError(h.t, err)
	return pod
}

func container(t *testing.T, containers []apiv1.Container, name string) apiv1.Container {
	t.Helper()
	i := slices.IndexFunc(containers, func(c apiv1.Container) bool { return c.Name == name })
	require.GreaterOrEqual(t, i, 0, "container %s", name)
	return containers[i]
}

func actorArgs(args []string) []string {
	return slices.DeleteFunc(slices.Clone(args), func(a string) bool { return !strings.HasPrefix(a, "--actor-") })
}

// A workflow with actor steps gets an argo-agent that serves its actors from
// creation, reachable through the namespace's headless Service argo-agents.
func TestActorAgentPod(t *testing.T) {
	cfg := testActorsConfig()
	cfg.SignedURLLifetimeSeconds = new(int64(2 * 60 * 60))
	h := newActorHarness(t, keyedSteps, cfg,
		func(c *WorkflowController) { c.Config.InstanceID = "my-instance" })
	h.reconcile()
	h.reconcile()
	require.True(t, strings.HasPrefix(h.node("create").Message, "waiting for argo-agent to be ready"), h.node("create").Message)

	pod := h.agentPod()
	main := container(t, pod.Spec.Containers, common.MainContainerName)
	assert.Equal(t, []string{
		"--actor-port=8080",
		"--actor-audience=fake:actors-uid",
		"--actor-signed-url-lifetime=2h0m0s",
	}, actorArgs(main.Args), "the runtime's own arguments, as it set them up")
	assert.Equal(t, []apiv1.ContainerPort{{Name: "actors", ContainerPort: 8080, Protocol: apiv1.ProtocolTCP}}, main.Ports)
	assert.Contains(t, main.Env, apiv1.EnvVar{Name: common.EnvVarInstanceID, Value: "my-instance"})
	assert.Contains(t, main.VolumeMounts, apiv1.VolumeMount{Name: "actor-fake", MountPath: "/var/run/actor-fake", ReadOnly: true})
	assert.True(t, slices.ContainsFunc(pod.Spec.Volumes, func(v apiv1.Volume) bool { return v.Name == "actor-fake" }), "with the runtime's volume")
	assert.Equal(t, apiv1.RestartPolicyOnFailure, pod.Spec.RestartPolicy, "argo-agent restarts when its caches don't sync in time")

	init := container(t, pod.Spec.InitContainers, common.InitContainerName)
	assert.Empty(t, actorArgs(init.Args), "only the main container serves actors")
	assert.Empty(t, init.Ports)
	assert.NotContains(t, init.Env, apiv1.EnvVar{Name: common.EnvVarInstanceID, Value: "my-instance"})

	assert.Equal(t, "true", pod.Labels[common.LabelKeyActorAgent], "the argo-agents Service selects it")
	assert.Equal(t, actorAgentKey("actors-uid"), pod.Spec.Hostname)
	assert.Equal(t, actors.AgentService, pod.Spec.Subdomain)
	assert.True(t, agentServesActors(pod))
}

// Without an instance ID or a signed URL lifetime, argo-agent gets neither,
// and takes its default lifetime.
func TestActorAgentPodWithoutSettings(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.setRuntime(h.rt, testActorsConfig())
	h.reconcile()
	h.reconcile()

	pod := h.agentPod()
	main := container(t, pod.Spec.Containers, common.MainContainerName)
	assert.Equal(t, []string{
		"--actor-port=8080",
		"--actor-audience=fake:actors-uid",
	}, actorArgs(main.Args))
	assert.False(t, slices.ContainsFunc(main.Env, func(e apiv1.EnvVar) bool { return e.Name == common.EnvVarInstanceID }), "no instance ID, no env var")
}

// A workflow without actor steps gets the usual argo-agent: no actor flags,
// port, volume, label, hostname or subdomain.
func TestAgentPodWithoutActorSteps(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(httpwf)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf, defaultServiceAccount)
	defer cancel()
	rt := fake.New()
	rt.AddNamespace(wf.Namespace)
	controller.SetActorRuntime(ctx, rt, testActorsConfig())
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	pod, err := controller.kubeclientset.CoreV1().Pods(wf.Namespace).Get(ctx, woc.getAgentPodName(), metav1.GetOptions{})
	require.NoError(t, err)
	for _, c := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
		assert.Empty(t, actorArgs(c.Args), c.Name)
		assert.Empty(t, c.Ports, c.Name)
	}
	assert.False(t, agentServesActors(pod))
	assert.Empty(t, pod.Spec.Hostname)
	assert.Empty(t, pod.Spec.Subdomain)
	assert.False(t, slices.ContainsFunc(pod.Spec.Volumes, func(v apiv1.Volume) bool { return v.Name == "actor-fake" }), "without the runtime's volume")
}

// Without the namespace's argo-agents Service, which the administrator
// creates, the step errors at once and says so: the controller doesn't create
// it.
func TestActorAgentServiceMissing(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	services := h.controller.kubeclientset.CoreV1().Services("default")
	require.NoError(t, services.Delete(h.ctx(), actors.AgentService, metav1.DeleteOptions{}))
	h.reconcile()
	create := h.node("create")
	assert.Equal(t, wfv1.NodeError, create.Phase)
	assert.Contains(t, create.Message, `namespace "default" has no Service argo-agents`)
	assert.Contains(t, create.Message, "https://argo-workflows.readthedocs.io/en/latest/configure-actor-templates/#preparing-a-namespace", "the administrator's page")
	assert.Empty(t, h.rt.Actors("default"))
	_, err := services.Get(h.ctx(), actors.AgentService, metav1.GetOptions{})
	assert.True(t, apierr.IsNotFound(err), "the controller creates no Service")
}

// The administrator's Service is used as it is.
func TestActorAgentServiceKept(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	assert.Equal(t, wfv1.NodeSucceeded, h.runStep("create").Phase)
	svc, err := h.controller.kubeclientset.CoreV1().Services("default").Get(h.ctx(), actors.AgentService, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Nil(t, svc.Spec.Selector, "the harness's Service is not changed")
}

// If the controller may not read the Service, the step errors at once and says
// so, though the Service exists.
func TestActorAgentServiceForbidden(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.controller.kubeclientset.(*kubefake.Clientset).PrependReactor("get", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierr.NewForbidden(apiv1.Resource("services"), actors.AgentService, errors.New("no RBAC"))
	})
	h.reconcile()
	create := h.node("create")
	assert.Equal(t, wfv1.NodeError, create.Phase)
	assert.Contains(t, create.Message, `the workflow controller may not read the Service argo-agents in namespace "default"`)
	assert.Contains(t, create.Message, "no RBAC")
	assert.Contains(t, create.Message, actorNamespaceSetupDocs)
	assert.Empty(t, h.rt.Actors("default"))
}

// The Service is looked up once for a step, before the step claims its actor:
// a step that has claimed one goes on without it, and a later step fails.
func TestActorAgentServiceCheckedOnce(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.readyForStarts()
	h.reconcileOnce()
	require.Equal(t, "the actor is starting", h.node("create").Message)
	services := h.controller.kubeclientset.CoreV1().Services("default")
	require.NoError(t, services.Delete(h.ctx(), actors.AgentService, metav1.DeleteOptions{}))
	assert.Equal(t, wfv1.NodeSucceeded, h.runStep("create").Phase)
	join := h.dispatch("join")
	assert.Equal(t, wfv1.NodeError, join.Phase)
	assert.Contains(t, join.Message, "has no Service argo-agents")
}

// An agent pod made while actor templates were not available does not serve
// actors, so it is replaced once an actor step needs it.
func TestActorAgentPodNotServingActors(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	ctx := h.ctx()
	h.woc = newWorkflowOperationCtx(ctx, h.stored(), h.controller)
	pods := h.controller.kubeclientset.CoreV1().Pods("default")
	old, err := pods.Create(ctx, &apiv1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: h.woc.getAgentPodName(), Namespace: "default", UID: "old-agent",
			Labels: map[string]string{common.LabelKeyWorkflow: "actors", common.LabelKeyComponent: "agent"}},
		Spec:   apiv1.PodSpec{Containers: []apiv1.Container{{Name: common.MainContainerName}}},
		Status: apiv1.PodStatus{Phase: apiv1.PodRunning},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	waitForInformer(ctx, h.controller.PodController.TestingPodInformer(), old, func(any) bool { return true })

	h.reconcile() // records the actor
	h.reconcile()
	h.replaceAgentPod("create", old.Name)
	assert.Equal(t, wfv1.NodeSucceeded, h.runStep("create").Phase)
	assert.True(t, agentServesActors(h.agentPod()))
}

// An agent pod that failed while an actor task was out is replaced by one
// that serves actors, though no actor node waits to start.
func TestActorAgentPodRecreatedWhileTaskOut(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	create := h.dispatch("create")
	require.NotNil(t, create.ActorTask)
	h.handOut(create.ID)
	h.reconcile()
	require.Equal(t, wfv1.NodeRunning, h.node("create").Phase)

	ctx := h.ctx()
	old := h.agentPod()
	require.NoError(t, h.controller.kubeclientset.CoreV1().Pods("default").Delete(ctx, old.Name, metav1.DeleteOptions{}))
	waitForPodGone(ctx, t, h.woc, old.Name)
	h.reconcile()

	assert.True(t, agentServesActors(h.agentPod()), "the replacement serves the actor whose task is out")
}

// A step whose argo-agent pod fails for good, or can't be created again,
// errors at once. Its command may still run in the actor, so the actor is left
// alone, and the workflow waits, until the step reports or its grace period is
// over.
func TestActorAgentPodLostWhileTaskOut(t *testing.T) {
	for name, lose := range agentPodLosses {
		t.Run(name, func(t *testing.T) {
			h := newActorHarness(t, keyedSteps)
			create := h.dispatch("create")
			require.NotNil(t, create.ActorTask)
			h.handOut(create.ID)
			h.reconcile()
			require.Equal(t, wfv1.NodeRunning, h.node("create").Phase)

			lose(h)
			for range 3 {
				h.reconcile()
			}
			node := h.node("create")
			assert.Equal(t, wfv1.NodeError, node.Phase)
			assert.Contains(t, node.Message, "agent pod")
			assert.False(t, h.offered(create.ID), "its task is interrupted")
			assert.False(t, node.Fulfilled(), "it waits for the task's final result")
			assert.Equal(t, wfv1.WorkflowRunning, h.stored().Status.Phase)
			status, err := h.rt.Status(h.ctx(), h.ref(create.ActorTask.ActorName))
			require.NoError(t, err)
			assert.Equal(t, actors.StateRunning, status.State, "the actor is left alone while its command runs")

			h.complete(create.ID, wfv1.NodeFailed, "interrupted")
			for range 3 {
				h.reconcile()
			}
			assert.Equal(t, wfv1.NodeError, h.node("create").Phase, "the step keeps its phase")
			assert.True(t, h.stored().Status.Phase.Completed())
			assert.Empty(t, h.rt.Actors("default"), "then the actor is deleted")
		})
	}
}

// A step whose task is on offer when argo-agent's pod is lost has its task
// withdrawn, and waits for nothing.
func TestActorAgentPodLostWhileTaskOffered(t *testing.T) {
	for name, lose := range agentPodLosses {
		t.Run(name, func(t *testing.T) {
			h := newActorHarness(t, keyedSteps)
			create := h.dispatch("create")
			require.NotNil(t, create.ActorTask)
			require.True(t, h.offered(create.ID))

			lose(h)
			h.controller.wfclientset.(*fakewfclientset.Clientset).ClearActions()
			h.reconcileOnce()
			removed, read := h.withdrawals()
			require.NotEqual(t, -1, removed)
			assert.Less(t, removed, read, "it makes certain that argo-agent can't hand the task out")
			node := h.node("create")
			assert.Equal(t, wfv1.NodeError, node.Phase)
			assert.Contains(t, node.Message, "agent pod")
			assert.True(t, node.Fulfilled(), "its task was never handed out")
			assert.False(t, h.offered(create.ID))
		})
	}
}

// agentPodLosses are the ways argo-agent's pod is lost for good.
var agentPodLosses = map[string]func(h *actorHarness){
	"not created again": func(h *actorHarness) {
		ctx := h.ctx()
		client := h.controller.kubeclientset.(*kubefake.Clientset)
		client.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierr.NewForbidden(schema.GroupResource{Resource: "pods"}, "agent", errors.New("denied by policy"))
		})
		name := h.agentPod().Name
		require.NoError(h.t, client.CoreV1().Pods("default").Delete(ctx, name, metav1.DeleteOptions{}))
		waitForPodGone(ctx, h.t, h.woc, name)
	},
	"unexpected phase": func(h *actorHarness) {
		h.setAgentPodPhase(unexpectedPodPhase)
	},
}

// unexpectedPodPhase is a pod phase the controller does not know.
const unexpectedPodPhase = apiv1.PodPhase("Unexpected")

// setAgentPodPhase gives argo-agent's pod the phase.
func (h *actorHarness) setAgentPodPhase(phase apiv1.PodPhase) {
	h.t.Helper()
	ctx := h.ctx()
	pod := h.agentPod().DeepCopy()
	pod.Status.Phase = phase
	updated, err := h.controller.kubeclientset.CoreV1().Pods("default").Update(ctx, pod, metav1.UpdateOptions{})
	require.NoError(h.t, err)
	waitForInformer(ctx, h.controller.PodController.TestingPodInformer(), updated, func(obj any) bool {
		return obj.(*apiv1.Pod).Status.Phase == phase
	})
}

// The steps an operation starts share one lookup of the argo-agents Service.
func TestActorAgentServiceLookedUpOncePerOperation(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: step
        template: step
        withSequence: {count: "5"}
  - name: step
    actor:
      image: `+actorImage+`
      command: [true]
`))
	client := h.controller.kubeclientset.(*kubefake.Clientset)
	client.ClearActions()
	h.reconcileOnce()
	require.Len(t, h.stored().Status.Actors, 5)
	gets := 0
	for _, a := range client.Actions() {
		if a.Matches("get", "services") {
			gets++
		}
	}
	assert.Equal(t, 1, gets)
}
