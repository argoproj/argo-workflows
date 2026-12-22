package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/ateapi"
)

func TestMatches(t *testing.T) {
	port := &ateapi.Ports{Numbers: []int32{8080}}
	assert.True(t, matches([]string{"a-agent.argo.svc.cluster.local"}, port, "a-agent.argo.svc.cluster.local", 8080))
	assert.False(t, matches([]string{"a-agent.argo.svc.cluster.local"}, port, "a-agent.argo.svc.cluster.local", 80))
	assert.False(t, matches([]string{"a-agent.argo.svc.cluster.local"}, port, "b-agent.argo.svc.cluster.local", 8080))
	assert.True(t, matches([]string{"*.example.com"}, port, "api.example.com", 8080))
	assert.False(t, matches([]string{"*.example.com"}, port, "a.api.example.com", 8080))
	assert.False(t, matches([]string{"*.example.com"}, port, "example.com", 8080))
	assert.True(t, matches([]string{"*"}, &ateapi.Ports{All: &ateapi.AllPorts{}}, "anything", 1))
}

func TestActorPod(t *testing.T) {
	f := &fake{opts: options{gatewayURL: "http://gw:3128", executorImage: "argoexec:latest"}}
	tmpl := &ateapi.ActorTemplate{
		Containers: []*ateapi.Container{{
			Name:    "main",
			Image:   "alpine@sha256:abc",
			Command: []string{"/argo-actor/exec/bin/argoexec", "actor"},
			Env:     []*ateapi.EnvVar{{Name: "A", Value: "b"}},
			VolumeMounts: []*ateapi.VolumeMount{
				{Name: "argoexec", MountPath: "/argo-actor/exec"},
				{Name: "info", MountPath: "/argo-actor/info"},
				{Name: "tasks", MountPath: "/argo-tasks"},
			},
		}},
		Volumes: []*ateapi.Volume{
			{Name: "argoexec", Image: &ateapi.ImageVolumeSource{Reference: "argoexec@sha256:000"}},
			{Name: "info", SystemInfo: &ateapi.SystemInfoVolumeSource{}},
			{Name: "tasks", DurableDir: &ateapi.DurableDirVolumeSource{}},
		},
	}
	pod, err := f.actorPod("abc-1", tmpl)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{labelActor: "abc-1"}, pod.Labels)
	assert.Equal(t, "abc-1", pod.Annotations[annotationActor])
	assert.Empty(t, pod.Annotations[annotationWorkerSelector], "any worker")
	c := pod.Spec.Containers[0]
	assert.Equal(t, "alpine@sha256:abc", c.Image)
	assert.Equal(t, []string{"/argo-actor/exec/bin/argoexec", "actor"}, c.Command)
	assert.Equal(t, "http://gw:3128", c.Env[0].Value)
	assert.Equal(t, "A", c.Env[2].Name)
	require.Len(t, pod.Spec.Volumes, 3)
	assert.Equal(t, "argoexec:latest", pod.Spec.Volumes[0].Image.Reference, "the executor image override")
	assert.Equal(t, "metadata.annotations['"+annotationActor+"']", pod.Spec.Volumes[1].DownwardAPI.Items[0].FieldRef.FieldPath)
	assert.NotNil(t, pod.Spec.Volumes[2].EmptyDir)

	assert.Equal(t, "metadata.annotations['"+annotationWorkerSelector+"']", pod.Spec.Volumes[1].DownwardAPI.Items[1].FieldRef.FieldPath)

	tmpl.WorkerSelector = &ateapi.Selector{MatchLabels: map[string]string{"zone": "b", "pool": "gpu"}}
	pod, err = f.actorPod("abc-1", tmpl)
	require.NoError(t, err)
	assert.Equal(t, "pool=gpu,zone=b", pod.Annotations[annotationWorkerSelector])

	tmpl.Volumes = append(tmpl.Volumes, &ateapi.Volume{Name: "other"})
	_, err = f.actorPod("abc-1", tmpl)
	require.Error(t, err)
}

// pinnedImage is an image pinned by digest, as the control API requires.
const pinnedImage = "alpine@sha256:0000000000000000000000000000000000000000000000000000000000000000"

// createActor creates a suspended actor in the fake's atespace, as the
// workflow controller does before it resumes one, and a running pod
// labelled as the actor's.
func createActor(t *testing.T, f *fake, name string) {
	t.Helper()
	ctx := t.Context()
	tmpl, err := f.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: &ateapi.ActorTemplate{
		Metadata:   &ateapi.ResourceMetadata{Atespace: f.opts.namespace, Name: "tmpl-" + name},
		Containers: []*ateapi.Container{{Name: "main", Image: pinnedImage}},
		Resources:  &ateapi.ResourceRequirements{Limits: &ateapi.Resources{CpuMillicores: 1000, MemoryBytes: 1 << 30}},
	}})
	require.NoError(t, err)
	_, err = f.Server.CreateActor(ctx, &ateapi.CreateActorRequest{Actor: &ateapi.Actor{
		Metadata:      &ateapi.ResourceMetadata{Atespace: f.opts.namespace, Name: name},
		ActorTemplate: &ateapi.ObjectRef{Atespace: f.opts.namespace, Name: tmpl.GetMetadata().GetName()},
	}})
	require.NoError(t, err)
	_, err = f.kube.CoreV1().Pods(f.opts.namespace).Create(ctx, &apiv1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "actor-" + name, Labels: map[string]string{labelActor: name},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)
}

// control calls one of the fake's test controls, and returns its status
// code and body.
func control(t *testing.T, server *httptest.Server, path string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+path, nil)
	require.NoError(t, err)
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

// actorPods returns the names of the actor's pods.
func actorPods(t *testing.T, f *fake, name string) []string {
	t.Helper()
	pods, err := f.kube.CoreV1().Pods(f.opts.namespace).List(t.Context(), metav1.ListOptions{LabelSelector: actorSelector(name)})
	require.NoError(t, err)
	var out []string
	for _, p := range pods.Items {
		out = append(out, p.Name)
	}
	return out
}

// newKube returns a fake clientset whose DeleteCollection of pods deletes
// the pods it selects, which the fake clientset's own does not.
func newKube() *kubefake.Clientset {
	kube := kubefake.NewClientset()
	kube.PrependReactor("delete-collection", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		selector := action.(k8stesting.DeleteCollectionAction).GetListRestrictions().Labels
		obj, err := kube.Tracker().List(apiv1.SchemeGroupVersion.WithResource("pods"), apiv1.SchemeGroupVersion.WithKind("Pod"), action.GetNamespace())
		if err != nil {
			return true, nil, err
		}
		for _, p := range obj.(*apiv1.PodList).Items {
			if selector.Matches(labels.Set(p.Labels)) {
				if err := kube.Tracker().Delete(action.GetResource(), p.Namespace, p.Name); err != nil {
					return true, nil, err
				}
			}
		}
		return true, nil, nil
	})
	return kube
}

// TestExecWithoutLogger checks that a command in an actor's pod can be run with
// the context of a gRPC request, which has no logger.
func TestExecWithoutLogger(t *testing.T) {
	log := logging.RequireLoggerFromContext(logging.TestContext(t.Context()))
	f := newFake(newKube(), options{namespace: "argo"}, nil, log)
	f.restConfig = &rest.Config{Host: "http://127.0.0.1:1"} // nothing listens
	pod := &apiv1.Pod{Spec: apiv1.PodSpec{Containers: []apiv1.Container{{Name: "main"}}}}
	_, err := f.exec(t.Context(), pod, "true")
	require.Error(t, err)
}

// TestControls checks the test controls the e2e tests drive the fake with.
func TestControls(t *testing.T) {
	log := logging.RequireLoggerFromContext(logging.TestContext(t.Context()))
	f := newFake(newKube(), options{namespace: "argo"}, nil, log)
	server := httptest.NewServer(f.controlHandler())
	t.Cleanup(server.Close)

	code, body := control(t, server, "/healthz")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "ok", body)

	t.Run("actor-state", func(t *testing.T) {
		createActor(t, f, "kept")
		code, body := control(t, server, "/actor-state?name=kept")
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, "ACTOR_STATE_SUSPENDED", body)
		code, _ = control(t, server, "/actor-state?name=missing")
		assert.Equal(t, http.StatusNotFound, code)
		code, _ = control(t, server, "/actor-state")
		assert.Equal(t, http.StatusBadRequest, code, "the actor must be named")
	})

	t.Run("crash", func(t *testing.T) {
		createActor(t, f, "crashing")
		code, body := control(t, server, "/crash?name=crashing&reason=out+of+memory")
		require.Equal(t, http.StatusOK, code, body)
		a := f.Actor("argo", "crashing")
		require.NotNil(t, a)
		assert.Equal(t, ateapi.ActorState_ACTOR_STATE_CRASHED, a.GetStatus().GetState())
		assert.Equal(t, "out of memory", a.GetStatus().GetCrash().GetMessage())
		assert.Empty(t, actorPods(t, f, "crashing"), "the crashed actor's pod is deleted")
		code, _ = control(t, server, "/crash?name=missing")
		assert.Equal(t, http.StatusConflict, code)
	})

	t.Run("delete-actor", func(t *testing.T) {
		createActor(t, f, "vanishing")
		createActor(t, f, "staying")
		code, body := control(t, server, "/delete-actor?name=vanishing")
		require.Equal(t, http.StatusOK, code, body)
		assert.Nil(t, f.Actor("argo", "vanishing"))
		assert.Empty(t, actorPods(t, f, "vanishing"), "the deleted actor's pod is deleted")
		assert.NotNil(t, f.Actor("argo", "staying"))
		assert.Equal(t, []string{"actor-staying"}, actorPods(t, f, "staying"), "other actors' pods stay")
		code, _ = control(t, server, "/delete-actor?name=vanishing")
		assert.Equal(t, http.StatusNotFound, code)
	})

	t.Run("unavailable", func(t *testing.T) {
		ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs("authorization", "Bearer token"))
		info := &grpc.UnaryServerInfo{FullMethod: "/ateapi.Control/GetActor"}
		handler := func(context.Context, any) (any, error) { return "answered", nil }

		got, err := f.intercept(ctx, nil, info, handler)
		require.NoError(t, err)
		assert.Equal(t, "answered", got)

		code, _ := control(t, server, "/unavailable?value=true")
		require.Equal(t, http.StatusOK, code)
		_, err = f.intercept(ctx, nil, info, handler)
		assert.Equal(t, codes.Unavailable, status.Code(err))

		code, _ = control(t, server, "/unavailable?value=maybe")
		assert.Equal(t, http.StatusBadRequest, code)
		_, err = f.intercept(ctx, nil, info, handler)
		assert.Equal(t, codes.Unavailable, status.Code(err), "a bad value changes nothing")

		code, _ = control(t, server, "/unavailable?value=false")
		require.Equal(t, http.StatusOK, code)
		_, err = f.intercept(ctx, nil, info, handler)
		require.NoError(t, err)

		_, err = f.intercept(t.Context(), nil, info, handler)
		assert.Equal(t, codes.Unauthenticated, status.Code(err), "a call without a bearer token is refused")
	})
}
