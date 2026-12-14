package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// agentInfoRuntime is the fake runtime with argo-agent's settings changed by
// edit.
type agentInfoRuntime struct {
	*fake.Runtime
	edit func(*actors.AgentInfo)
}

func (r agentInfoRuntime) Agent(ctx context.Context, namespace string) (actors.AgentInfo, error) {
	info, err := r.Runtime.Agent(ctx, namespace)
	r.edit(&info)
	return info, err
}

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
	h := newActorHarness(t, keyedSteps, func(_ *fake.Runtime, s *ActorSettings) {
		s.SignedURLLifetime = 2 * time.Hour
	}, func(c *WorkflowController) { c.Config.InstanceID = "my-instance" })
	h.reconcile()
	h.reconcile()
	require.True(t, strings.HasPrefix(h.node("create").Message, "waiting for argo-agent to be ready"), h.node("create").Message)

	pod := h.agentPod()
	main := container(t, pod.Spec.Containers, common.MainContainerName)
	assert.Equal(t, []string{
		"--actor-port=8080",
		"--actor-issuer-url=https://issuer.fake.invalid",
		"--actor-audience=argo-agent:actors-uid",
		"--actor-signed-url-lifetime=2h0m0s",
		"--actor-trust-bundle=/var/run/argo-actor-issuer/ca.pem",
	}, actorArgs(main.Args))
	assert.Equal(t, []apiv1.ContainerPort{{Name: "actors", ContainerPort: 8080, Protocol: apiv1.ProtocolTCP}}, main.Ports)
	assert.Contains(t, main.Env, apiv1.EnvVar{Name: common.EnvVarInstanceID, Value: "my-instance"})
	assert.Contains(t, main.VolumeMounts, apiv1.VolumeMount{Name: "actor-issuer-ca", MountPath: "/var/run/argo-actor-issuer", ReadOnly: true})
	i := slices.IndexFunc(pod.Spec.Volumes, func(v apiv1.Volume) bool { return v.Name == "actor-issuer-ca" })
	require.GreaterOrEqual(t, i, 0)
	assert.Equal(t, &apiv1.ProjectedVolumeSource{Sources: []apiv1.VolumeProjection{{
		ClusterTrustBundle: &apiv1.ClusterTrustBundleProjection{
			SignerName:    new("fake.invalid/issuer"),
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"podcert.ate.dev/canarying": "live"}},
			Path:          "ca.pem",
		},
	}}}, pod.Spec.Volumes[i].Projected)

	init := container(t, pod.Spec.InitContainers, common.InitContainerName)
	assert.Empty(t, actorArgs(init.Args), "only the main container serves actors")
	assert.Empty(t, init.Ports)
	assert.NotContains(t, init.Env, apiv1.EnvVar{Name: common.EnvVarInstanceID, Value: "my-instance"})

	assert.Equal(t, "true", pod.Labels[common.LabelKeyActorAgent], "the argo-agents Service selects it")
	assert.Equal(t, actorAgentKey("actors-uid"), pod.Spec.Hostname)
	assert.Equal(t, actors.AgentService, pod.Spec.Subdomain)
	assert.True(t, agentServesActors(pod))
}

// Without a trust bundle signer, argo-agent trusts the system's roots, and
// gets no projected volume.
func TestActorAgentPodWithoutTrustBundle(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	h.setRuntime(agentInfoRuntime{Runtime: h.rt, edit: func(info *actors.AgentInfo) {
		info.IssuerTrustBundleSignerName = ""
	}}, ActorSettings{})
	h.reconcile()
	h.reconcile()

	pod := h.agentPod()
	main := container(t, pod.Spec.Containers, common.MainContainerName)
	assert.Equal(t, []string{
		"--actor-port=8080",
		"--actor-issuer-url=https://issuer.fake.invalid",
		"--actor-audience=argo-agent:actors-uid",
	}, actorArgs(main.Args))
	assert.False(t, slices.ContainsFunc(pod.Spec.Volumes, func(v apiv1.Volume) bool { return v.Name == "actor-issuer-ca" }))
	assert.False(t, slices.ContainsFunc(main.Env, func(e apiv1.EnvVar) bool { return e.Name == common.EnvVarInstanceID }), "no instance ID, no env var")
}

// A workflow without actor steps gets argo-agent as before: no actor flags,
// port, volume, label, hostname or subdomain.
func TestAgentPodWithoutActorSteps(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(httpwf)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf, defaultServiceAccount)
	defer cancel()
	controller.SetActorRuntime(ctx, fake.New(), ActorSettings{})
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
	assert.False(t, slices.ContainsFunc(pod.Spec.Volumes, func(v apiv1.Volume) bool { return v.Name == "actor-issuer-ca" }))
}

// Without the namespace's argo-agents Service, the controller creates it.
func TestActorAgentServiceCreated(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	services := h.controller.kubeclientset.CoreV1().Services("default")
	require.NoError(t, services.Delete(h.ctx(), actors.AgentService, metav1.DeleteOptions{}))
	assert.Equal(t, wfv1.NodeSucceeded, h.runStep("create").Phase)
	svc, err := services.Get(h.ctx(), actors.AgentService, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, apiv1.ClusterIPNone, svc.Spec.ClusterIP)
	assert.Equal(t, map[string]string{common.LabelKeyActorAgent: "true"}, svc.Spec.Selector, "it selects the argo-agent pods that serve actors")
	require.Len(t, svc.Spec.Ports, 1)
	assert.Equal(t, actors.AgentPort, svc.Spec.Ports[0].Port)
}

// An existing Service, for example one an administrator made, is used as it
// is.
func TestActorAgentServiceKept(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	assert.Equal(t, wfv1.NodeSucceeded, h.runStep("create").Phase)
	svc, err := h.controller.kubeclientset.CoreV1().Services("default").Get(h.ctx(), actors.AgentService, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Nil(t, svc.Spec.Selector, "the harness's Service is not changed")
}

// If the controller may not create the Service, the step errors and says so.
func TestActorAgentServiceForbidden(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	services := h.controller.kubeclientset.CoreV1().Services("default")
	require.NoError(t, services.Delete(h.ctx(), actors.AgentService, metav1.DeleteOptions{}))
	h.controller.kubeclientset.(*kubefake.Clientset).PrependReactor("create", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierr.NewForbidden(apiv1.Resource("services"), actors.AgentService, errors.New("no RBAC"))
	})
	h.reconcile()
	create := h.node("create")
	assert.Equal(t, wfv1.NodeError, create.Phase)
	assert.Contains(t, create.Message, `actor steps in namespace "default" need the headless Service argo-agents, which the workflow controller may not create`)
	assert.Empty(t, h.rt.Actors("default"))
}

// A Service found is remembered for a while, so not every actor step reads
// it.
func TestActorAgentServiceCached(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	assert.Equal(t, wfv1.NodeSucceeded, h.runStep("create").Phase)
	services := h.controller.kubeclientset.CoreV1().Services("default")
	require.NoError(t, services.Delete(h.ctx(), actors.AgentService, metav1.DeleteOptions{}))
	assert.Equal(t, wfv1.NodeSucceeded, h.runStep("join").Phase)
	_, err := services.Get(h.ctx(), actors.AgentService, metav1.GetOptions{})
	assert.True(t, apierr.IsNotFound(err), "the Service was found a moment ago, so it is not looked up or created again")
}

// An agent pod made while actor templates were not available does not serve
// actors. It is not replaced, as that would run its HTTP and plugin tasks
// again, so the actor step errors.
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
	create := h.node("create")
	assert.Equal(t, wfv1.NodeError, create.Phase)
	assert.Contains(t, create.Message, "does not serve actors")
	assert.Equal(t, types.UID("old-agent"), h.agentPod().UID, "the agent pod is kept")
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
