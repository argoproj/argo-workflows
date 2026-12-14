package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

func TestToken(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	f := &fake{opts: options{issuer: "https://issuer.example"}, key: key, kid: "k"}
	raw, err := f.token(actorRef{"argo-e2e", "abc-1"}, "argo-agent:uid", 5*time.Minute)
	require.NoError(t, err)
	tok, err := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.ES256})
	require.NoError(t, err)
	var claims jwt.Claims
	require.NoError(t, tok.Claims(&key.PublicKey, &claims))
	assert.Equal(t, "https://issuer.example", claims.Issuer)
	assert.Equal(t, "actor/argo-e2e/abc-1", claims.Subject)
	assert.Equal(t, jwt.Audience{"argo-agent:uid"}, claims.Audience)
	require.NoError(t, claims.Validate(jwt.Expected{Issuer: "https://issuer.example", AnyAudience: jwt.Audience{"argo-agent:uid"}, Time: time.Now()}))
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
	pod, err := f.actorPod("argo-e2e", "abc-1", tmpl)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{labelAtespace: "argo-e2e", labelActor: "abc-1"}, pod.Labels)
	assert.Equal(t, "abc-1", pod.Annotations[annotationActor])
	assert.Empty(t, pod.Annotations[annotationWorkerSelector], "any worker pool")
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
	pod, err = f.actorPod("argo-e2e", "abc-1", tmpl)
	require.NoError(t, err)
	assert.Equal(t, "pool=gpu,zone=b", pod.Annotations[annotationWorkerSelector])

	tmpl.Volumes = append(tmpl.Volumes, &ateapi.Volume{Name: "other"})
	_, err = f.actorPod("argo-e2e", "abc-1", tmpl)
	require.Error(t, err)
}
