package substrate

import (
	"context"
	"errors"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/ateapi"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/fakesubstrate"
)

const (
	// namespace is the workflow's namespace, and so the atespace.
	namespace = "team-a"
	digest    = "@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	image     = "python:3.13" + digest
	executor  = "quay.io/argoproj/argoexec:v4.2.0" + digest
)

func testConfig() *config.ActorsConfig {
	return &config.ActorsConfig{Substrate: &config.SubstrateConfig{
		Address:   "api.ate-system.svc:443",
		CAFile:    "/var/run/ate/trust-bundle.pem",
		TokenFile: "/var/run/secrets/ate/token",
		Issuer: config.SubstrateIssuer{
			URL:         "https://idp.ate-system.svc",
			TrustBundle: config.SubstrateTrustBundle{SignerName: "servicedns.podcert.ate.dev/identity"},
		},
		ExecutorImage: executor,
	}}
}

func newTestRuntime(t *testing.T, cfg *config.ActorsConfig, opts ...grpc.DialOption) (*Runtime, *fakesubstrate.Server) {
	t.Helper()
	srv := fakesubstrate.New()
	srv.AddAtespace(namespace)
	conn, stop, err := srv.Dial(opts...)
	require.NoError(t, err)
	t.Cleanup(stop)
	require.NoError(t, cfg.Validate())
	return newRuntime(cfg, conn), srv
}

func ref(name string) actors.ActorRef { return actors.ActorRef{Namespace: namespace, Name: name} }

// network is what a step's actor reaches: argo-agent, and no store.
func network() actors.Network {
	return actors.Network{
		Agent:         actors.Endpoint{Host: "abc.argo-agents.team-a.svc.cluster.local", Port: 8080},
		AgentAudience: "argo-agent:uid",
	}
}

// req is a Start of the actor name from image.
func req(name string) actors.StartRequest {
	return actors.StartRequest{Actor: ref(name), Image: image, Network: network()}
}

// resume is a Start of the existing actor abc-1.
func resume() actors.StartRequest {
	return actors.StartRequest{Actor: ref("abc-1"), Network: network()}
}

// fork is a Start of the actor abc-fork forked from source.
func fork(source string) actors.StartRequest {
	return actors.StartRequest{Actor: ref("abc-fork"), ForkFrom: source, Network: network()}
}

// start calls Start until the actor is ready.
func start(t *testing.T, r actors.Runtime, req actors.StartRequest) actors.StartResult {
	t.Helper()
	for range 5 {
		res, err := r.Start(t.Context(), req)
		require.NoError(t, err)
		if res.Ready {
			return res
		}
	}
	t.Fatalf("actor %s not ready", req.Actor)
	return actors.StartResult{}
}

func count(calls []string, method string) int {
	n := 0
	for _, c := range calls {
		if c == method {
			n++
		}
	}
	return n
}

func TestStartCreatesActorFromImage(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	start(t, r, req("abc-1"))

	a := srv.Actor(namespace, "abc-1")
	require.NotNil(t, a)
	assert.Equal(t, ateapi.ActorState_ACTOR_STATE_RUNNING, a.GetStatus().GetState())
	templates := srv.Templates(namespace)
	require.Len(t, templates, 1)
	tmpl := templates[0]
	assert.Equal(t, tmpl.GetMetadata().GetName(), a.GetActorTemplate().GetName())
	assert.Equal(t, namespace, a.GetActorTemplate().GetAtespace(), "template and actor share the atespace")
	assert.True(t, strings.HasPrefix(tmpl.GetMetadata().GetName(), "argo-"))
	assert.Equal(t, ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY, tmpl.GetSnapshotConfig().GetPreferredFidelity())
	assert.Nil(t, tmpl.GetWorkerSelector(), "any pool")
	assert.Equal(t, int64(1000), tmpl.GetResources().GetLimits().GetCpuMillicores(), "default CPU")
	assert.Equal(t, int64(1<<30), tmpl.GetResources().GetLimits().GetMemoryBytes(), "default memory")
	require.Len(t, tmpl.GetContainers(), 1)
	c := tmpl.GetContainers()[0]
	assert.Equal(t, image, c.GetImage())
	assert.Equal(t, []string{
		"/argo-actor/exec/bin/argoexec", "actor",
		"--agent-url=http://{agentKey}.argo-agents.team-a.svc.cluster.local:8080",
		"--name-file=/argo-actor/info/name",
		"--listen=:80",
		"--tasks-dir=/argo-tasks",
	}, c.GetCommand())
	assert.Equal(t, "/readyz", c.GetWakeupProbe().GetHttpGet().GetPath())
	assert.Equal(t, int32(80), c.GetWakeupProbe().GetHttpGet().GetPort())
	assert.Equal(t, int32(30), c.GetWakeupProbe().GetTimeoutSeconds())
	mounts := map[string]string{}
	for _, m := range c.GetVolumeMounts() {
		mounts[m.GetName()] = m.GetMountPath()
	}
	assert.Equal(t, map[string]string{"argoexec": "/argo-actor/exec", "argo-actor-info": "/argo-actor/info", "argo-tasks": "/argo-tasks"}, mounts)
	volumes := tmpl.GetVolumes()
	require.Len(t, volumes, 3)
	assert.Equal(t, "argoexec", volumes[0].GetName())
	assert.Equal(t, executor, volumes[0].GetImage().GetReference())
	assert.Equal(t, "argo-actor-info", volumes[1].GetName())
	name := volumes[1].GetSystemInfo().GetDataSources()[0].GetActorMetadata().GetItems()[0]
	assert.Equal(t, ateapi.ActorMetadataField_ACTOR_METADATA_FIELD_NAME, name.GetField())
	assert.Equal(t, "name", name.GetPath())
	assert.Equal(t, "argo-tasks", volumes[2].GetName())
	assert.NotNil(t, volumes[2].GetDurableDir(), "in every snapshot")

	policy := srv.EgressPolicy(namespace, "abc-1")
	require.NotNil(t, policy)
	require.Len(t, policy.GetRules(), 1, "argo-agent's rule only")
	http := policy.GetRules()[0].GetHttp()
	assert.Equal(t, []string{"abc.argo-agents.team-a.svc.cluster.local"}, http.GetHostnames())
	assert.Equal(t, []int32{8080}, http.GetPorts().GetNumbers())
	header := http.GetEffects().GetReplaceHeaders()[0]
	assert.Equal(t, "Authorization", header.GetHeader())
	assert.Equal(t, "Bearer ", header.GetPrefix())
	assert.Equal(t, []string{"argo-agent:uid"}, header.GetActorJwt().GetAudiences())

	// Repeating Start changes nothing.
	res := start(t, r, req("abc-1"))
	assert.True(t, res.Ready)
	assert.Equal(t, 1, count(srv.Calls(), "CreateActor"))
	assert.Equal(t, 1, count(srv.Calls(), "ResumeActor"))
}

func TestStartSizesActor(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	sized := func(name string, res actors.Resources) actors.StartRequest {
		sized := req(name)
		sized.Resources = res
		return sized
	}
	start(t, r, req("abc-1"))
	start(t, r, sized("abc-2", actors.Resources{CPU: resource.MustParse("500m")}))
	start(t, r, sized("abc-3", actors.Resources{CPU: resource.MustParse("1"), Memory: resource.MustParse("1Gi")}))
	templates := srv.Templates(namespace)
	require.Len(t, templates, 2, "abc-3 has abc-1's size, and shares its template")
	sizes := map[int64]int64{}
	for _, tmpl := range templates {
		sizes[tmpl.GetResources().GetLimits().GetCpuMillicores()] = tmpl.GetResources().GetLimits().GetMemoryBytes()
	}
	assert.Equal(t, map[int64]int64{1000: 1 << 30, 500: 1 << 30}, sizes, "an unset size is the default")
	assert.Equal(t, srv.Actor(namespace, "abc-1").GetActorTemplate().GetName(), srv.Actor(namespace, "abc-3").GetActorTemplate().GetName())
}

func TestTemplateNameDependsOnSettings(t *testing.T) {
	r := newRuntime(testConfig(), nil)
	name := func(r *Runtime) string {
		tmpl, err := r.templateFor(namespace, image, actors.Resources{})
		require.NoError(t, err)
		return tmpl.GetMetadata().GetName()
	}
	base := name(r)
	assert.Equal(t, base, name(r), "stable")
	assert.Len(t, base, len("argo-")+40)

	for desc, change := range map[string]func(*config.SubstrateConfig){
		"executor image":  func(c *config.SubstrateConfig) { c.ExecutorImage = "quay.io/argoproj/argoexec:v4.2.1" + digest },
		"cluster domain":  func(c *config.SubstrateConfig) { c.ClusterDomain = "example.internal" },
		"admin egress":    func(c *config.SubstrateConfig) { c.Egress = []config.SubstrateEgressRule{{Host: "llm.example.com"}} },
		"worker selector": func(c *config.SubstrateConfig) { c.WorkerSelector = map[string]string{"workload": "argo"} },
	} {
		cfg := testConfig()
		change(cfg.Substrate)
		require.NoError(t, cfg.Validate())
		assert.NotEqual(t, base, name(newRuntime(cfg, nil)), desc)
	}

	for _, tc := range []struct {
		desc  string
		image string
		res   actors.Resources
	}{
		{"step image", "python:3.14" + digest, actors.Resources{}},
		{"memory only", image, actors.Resources{CPU: resource.MustParse("1"), Memory: resource.MustParse("2Gi")}},
		{"cpu only", image, actors.Resources{CPU: resource.MustParse("2"), Memory: resource.MustParse("1Gi")}},
	} {
		tmpl, err := r.templateFor(namespace, tc.image, tc.res)
		require.NoError(t, err)
		assert.NotEqual(t, base, tmpl.GetMetadata().GetName(), tc.desc)
	}
}

// A template another caller created between the driver's lookup and its
// create is used, not reported as an error.
func TestStartTakesTemplateCreatedMeanwhile(t *testing.T) {
	h := &hooks{}
	r, srv := newTestRuntime(t, testConfig(), h.option())
	tmpl, err := r.templateFor(namespace, image, actors.Resources{})
	require.NoError(t, err)
	h.set("CreateActorTemplate", func() {
		_, createErr := srv.CreateActorTemplate(t.Context(), &ateapi.CreateActorTemplateRequest{ActorTemplate: tmpl})
		require.NoError(t, createErr)
	})
	start(t, r, req("abc-1"))
	require.Len(t, srv.Templates(namespace), 1)
	assert.Equal(t, tmpl.GetMetadata().GetName(), srv.Actor(namespace, "abc-1").GetActorTemplate().GetName())
}

func TestStartPlacesActor(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	start(t, r, req("abc-1"))
	assert.Nil(t, srv.Templates(namespace)[0].GetWorkerSelector(), "any worker")

	cfg := testConfig()
	cfg.Substrate.WorkerSelector = map[string]string{"workload": "argo"}
	r, srv = newTestRuntime(t, cfg)
	start(t, r, req("abc-1"))
	assert.Equal(t, map[string]string{"workload": "argo"}, srv.Templates(namespace)[0].GetWorkerSelector().GetMatchLabels())
}

func TestStartWaitsForGoldenSnapshot(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	srv.SetGoldenDelay(2)
	first := req("abc-1")
	for range 2 {
		res, err := r.Start(t.Context(), first)
		require.NoError(t, err)
		assert.False(t, res.Ready)
		assert.Equal(t, "waiting for the actor template's first snapshot", res.Message)
	}
	assert.Empty(t, srv.Actors(namespace), "no actor until the golden snapshot is built")
	start(t, r, first)
	// The template is known to be ready, so another actor does not ask again.
	before := count(srv.Calls(), "GetActorTemplate")
	start(t, r, req("abc-2"))
	assert.Equal(t, before, count(srv.Calls(), "GetActorTemplate"))
	// An actor created from the golden snapshot starts at generation 1.
	assert.Equal(t, int32(1), latestSnapshot(srv.Actor(namespace, "abc-2")).GetGeneration())
}

// TestStartRecreatesDeletedTemplate checks that an actor template deleted
// outside Argo after the driver cached it as ready is looked up again, and
// created again, instead of failing every later actor.
func TestStartRecreatesDeletedTemplate(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	start(t, r, req("abc-1"))
	templates := srv.Templates(namespace)
	require.Len(t, templates, 1)
	_, err := srv.DeleteActorTemplate(ctx, &ateapi.DeleteActorTemplateRequest{ActorTemplate: &ateapi.ObjectRef{Atespace: namespace, Name: templates[0].GetMetadata().GetName()}})
	require.NoError(t, err)

	_, err = r.Start(ctx, req("abc-2"))
	require.ErrorContains(t, err, "actor template not found")
	assert.True(t, actors.IsTransient(err), "the next try creates the template again")
	require.NotErrorIs(t, err, actors.ErrNamespaceNotServed, "the atespace exists")

	start(t, r, req("abc-2"))
	assert.Len(t, srv.Templates(namespace), 1, "created again")
	assert.Contains(t, srv.Actors(namespace), "abc-2")
}

// TestStartReportsMissingAtespace checks that a namespace without an atespace
// of its name is reported as not served when its actor template cannot be
// created.
func TestStartReportsMissingAtespace(t *testing.T) {
	r, _ := newTestRuntime(t, testConfig())
	ctx := t.Context()
	unknown := req("abc-1")
	unknown.Actor.Namespace = "unknown"
	_, err := r.Start(ctx, unknown)
	require.ErrorIs(t, err, actors.ErrNamespaceNotServed)
	require.ErrorContains(t, err, `atespace "unknown" does not exist`)
}

func TestStartFailsWhenGoldenSnapshotFails(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	srv.SetGoldenError("ProbeFailed: wake-up probe timed out")
	_, err := r.Start(t.Context(), req("abc-1"))
	require.ErrorContains(t, err, "its first snapshot failed: ProbeFailed: wake-up probe timed out")
	assert.False(t, actors.IsTransient(err), "only this step fails")

	// The template was deleted, so the next step creates it again.
	srv.SetGoldenError("")
	start(t, r, req("abc-2"))
	assert.Equal(t, []string{"abc-2"}, srv.Actors(namespace), "created from the new template")
}

// The delete of a template whose golden snapshot failed must not reach the
// template another caller created again meanwhile under the same name.
func TestStartKeepsTemplateCreatedAgainMeanwhile(t *testing.T) {
	h := &hooks{}
	r, srv := newTestRuntime(t, testConfig(), h.option())
	srv.SetGoldenError("boom")
	h.set("DeleteActorTemplate", func() {
		failed := srv.Templates(namespace)[0]
		_, err := srv.DeleteActorTemplate(t.Context(), &ateapi.DeleteActorTemplateRequest{ActorTemplate: objectRef{namespace, failed.GetMetadata().GetName()}.proto()})
		require.NoError(t, err)
		srv.SetGoldenError("")
		_, err = srv.CreateActorTemplate(t.Context(), &ateapi.CreateActorTemplateRequest{ActorTemplate: failed})
		require.NoError(t, err)
	})
	_, err := r.Start(t.Context(), req("abc-1"))
	require.ErrorContains(t, err, "does not have uid")
	assert.True(t, actors.IsTransient(err))
	require.Len(t, srv.Templates(namespace), 1, "the new template stays")
	start(t, r, req("abc-1"))
}

func TestStartRefusesActorWithoutAgent(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	noAgent := req("abc-1")
	noAgent.Network = actors.Network{}
	_, err := r.Start(t.Context(), noAgent)
	require.ErrorContains(t, err, "argo-agent: no host")
	assert.Nil(t, srv.EgressPolicy(namespace, "abc-1"))
	assert.Equal(t, ateapi.ActorState_ACTOR_STATE_SUSPENDED, srv.Actor(namespace, "abc-1").GetStatus().GetState(), "never run without a policy")
}

func TestTransientErrors(t *testing.T) {
	for _, code := range []codes.Code{codes.ResourceExhausted, codes.Unavailable, codes.Aborted, codes.DeadlineExceeded} {
		t.Run(code.String(), func(t *testing.T) {
			r, srv := newTestRuntime(t, testConfig())
			srv.FailNext("ResumeActor", status.Error(code, "boom"))
			_, err := r.Start(t.Context(), req("abc-1"))
			require.Error(t, err)
			assert.True(t, actors.IsTransient(err))
			start(t, r, req("abc-1"))
		})
	}
	t.Run("not transient", func(t *testing.T) {
		r, srv := newTestRuntime(t, testConfig())
		srv.FailNext("CreateActor", status.Error(codes.Internal, "boom"))
		_, err := r.Start(t.Context(), req("abc-1"))
		require.Error(t, err)
		assert.False(t, actors.IsTransient(err))
	})
}

func TestStartWaitsWhileActorIsBusy(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	start(t, r, req("abc-1"))
	require.NoError(t, srv.SetState(namespace, "abc-1", ateapi.ActorState_ACTOR_STATE_SUSPENDING))
	res, err := r.Start(t.Context(), resume())
	require.NoError(t, err)
	assert.False(t, res.Ready)
	assert.Equal(t, "waiting for the actor to finish suspending", res.Message)
}

func TestStartFinishesInterruptedResume(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	start(t, r, req("abc-1"))
	require.NoError(t, srv.SetState(namespace, "abc-1", ateapi.ActorState_ACTOR_STATE_RESUMING))
	res, err := r.Start(t.Context(), resume())
	require.NoError(t, err)
	assert.True(t, res.Ready)
	assert.Equal(t, ateapi.ActorState_ACTOR_STATE_RUNNING, srv.Actor(namespace, "abc-1").GetStatus().GetState())
}

// An actor deleted between the driver's lookup and its call is not found.
func TestCallOnActorDeletedMeanwhile(t *testing.T) {
	h := &hooks{}
	r, srv := newTestRuntime(t, testConfig(), h.option())
	start(t, r, req("abc-1"))
	h.set("SuspendActor", func() {
		_, err := srv.DeleteActor(t.Context(), &ateapi.DeleteActorRequest{Actor: &ateapi.ObjectRef{Atespace: namespace, Name: "abc-1"}})
		require.NoError(t, err)
	})
	require.ErrorIs(t, r.Suspend(t.Context(), ref("abc-1")), actors.ErrNotFound)
}

func TestEgressPolicyIsWrittenOnce(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	start(t, r, req("abc-1"))
	require.NoError(t, r.Suspend(t.Context(), ref("abc-1")))
	other := resume()
	other.Network.Stores = []actors.Endpoint{{Host: "s3.us-east-1.amazonaws.com", Port: 443, TLS: true}}
	start(t, r, other)
	rules := srv.EgressPolicy(namespace, "abc-1").GetRules()
	require.Len(t, rules, 1)
	assert.NotNil(t, rules[0].GetHttp(), "the first policy stays")
	assert.Equal(t, 1, count(srv.Calls(), "CreateActorEgressPolicy"), "the second start finds the policy and writes none")
}

// A policy another caller wrote between the driver's lookup and its create
// is kept, and the actor resumes.
func TestStartTakesEgressPolicyWrittenMeanwhile(t *testing.T) {
	h := &hooks{}
	r, srv := newTestRuntime(t, testConfig(), h.option())
	h.set("CreateActorEgressPolicy", func() {
		_, err := srv.CreateActorEgressPolicy(t.Context(), &ateapi.CreateActorEgressPolicyRequest{
			Actor:        &ateapi.ObjectRef{Atespace: namespace, Name: "abc-1"},
			EgressPolicy: &ateapi.EgressPolicy{Metadata: &ateapi.ResourceMetadata{Atespace: namespace, Name: egressPolicyName}},
		})
		require.NoError(t, err)
	})
	start(t, r, req("abc-1"))
	assert.Empty(t, srv.EgressPolicy(namespace, "abc-1").GetRules(), "the other caller's policy stays")
	assert.Equal(t, ateapi.ActorState_ACTOR_STATE_RUNNING, srv.Actor(namespace, "abc-1").GetStatus().GetState())
}

func TestEgressRules(t *testing.T) {
	net := network()
	net.Stores = []actors.Endpoint{
		{Host: "MinIO.argo.svc", Port: 9000},
		{Host: "s3.us-east-1.amazonaws.com", Port: 443, TLS: true},
		{Host: "minio.argo.svc", Port: 9000},
	}
	rules, err := egressRules(net, &config.SubstrateConfig{}, namespace)
	require.NoError(t, err)
	require.Len(t, rules, 3, "a repeated store is written once")
	agent := rules[0].GetHttp()
	assert.Equal(t, []string{"abc.argo-agents.team-a.svc.cluster.local"}, agent.GetHostnames())
	assert.Equal(t, []int32{8080}, agent.GetPorts().GetNumbers())
	header := agent.GetEffects().GetReplaceHeaders()[0]
	assert.Equal(t, "Authorization", header.GetHeader())
	assert.Equal(t, "Bearer ", header.GetPrefix())
	assert.Equal(t, []string{"argo-agent:uid"}, header.GetActorJwt().GetAudiences())
	assert.Equal(t, []string{"minio.argo.svc"}, rules[1].GetHttp().GetHostnames())
	assert.Nil(t, rules[1].GetHttp().GetEffects())
	assert.Equal(t, []string{"s3.us-east-1.amazonaws.com"}, rules[2].GetTlsPassthrough().GetHostnames())
	assert.Equal(t, []int32{443}, rules[2].GetTlsPassthrough().GetPorts().GetNumbers())

	for desc, change := range map[string]func(*actors.Network){
		"store without host":  func(n *actors.Network) { n.Stores = []actors.Endpoint{{Port: 443}} },
		"store without port":  func(n *actors.Network) { n.Stores = []actors.Endpoint{{Host: "a.example.com"}} },
		"agent without port":  func(n *actors.Network) { n.Agent.Port = 0 },
		"agent over TLS":      func(n *actors.Network) { n.Agent.TLS = true },
		"agent with no token": func(n *actors.Network) { n.AgentAudience = "" },
	} {
		net := network()
		change(&net)
		_, err := egressRules(net, &config.SubstrateConfig{}, namespace)
		require.Error(t, err, desc)
	}
}

func TestAdminEgress(t *testing.T) {
	cfg := testConfig()
	cfg.Substrate.Egress = []config.SubstrateEgressRule{{Host: "llm.example.com"}, {Host: "s3.example.com"}}
	r, srv := newTestRuntime(t, cfg)
	withStore := req("abc-1")
	withStore.Network.Stores = []actors.Endpoint{{Host: "S3.example.com", Port: 443, TLS: true}}
	start(t, r, withStore)

	rules := srv.EgressPolicy(namespace, "abc-1").GetRules()
	require.Len(t, rules, 3, "the store is reached through its actors.substrate.egress rule")
	assert.NotNil(t, rules[0].GetHttp(), "argo-agent's rule")
	for i, host := range []string{"llm.example.com", "s3.example.com"} {
		https := rules[i+1].GetHttps()
		assert.Equal(t, []string{host}, https.GetHostnames())
		assert.Equal(t, []int32{443}, https.GetPorts().GetNumbers())
		assert.Nil(t, https.GetEffects(), "no credential is added")
	}

	// Actors trust the gateway that intercepts https.
	tmpl := srv.Templates(namespace)[0]
	c := tmpl.GetContainers()[0]
	require.Len(t, c.GetEnv(), 1)
	assert.Equal(t, "SSL_CERT_FILE", c.GetEnv()[0].GetName())
	assert.Equal(t, "/argo-actor/info/ca-bundle.pem", c.GetEnv()[0].GetValue())
	assert.Contains(t, c.GetCommand(), "--ca-bundle=/argo-actor/info/ca-bundle.pem", "the executor protects the bundle it trusts from input artifacts")
	sources := tmpl.GetVolumes()[1].GetSystemInfo().GetDataSources()
	require.Len(t, sources, 2)
	assert.Equal(t, []string{"egress-mitm.ate.dev", "system-roots.ate.dev"}, sources[1].GetTrustBundle().GetNames())
	assert.Equal(t, "ca-bundle.pem", sources[1].GetTrustBundle().GetPath())

	// A plain HTTP store on an actors.substrate.egress host and port cannot
	// also be decided by a rule of its own.
	plain := req("abc-2")
	plain.Network.Stores = []actors.Endpoint{{Host: "LLM.example.com", Port: 443}}
	_, err := r.Start(t.Context(), plain)
	require.EqualError(t, err, "egress policy of actor team-a/abc-2: artifact store: llm.example.com:443 conflicts with actors.substrate.egress")
}

func TestAdminEgressCredential(t *testing.T) {
	cfg := testConfig()
	cfg.Substrate.Egress = []config.SubstrateEgressRule{
		{Host: "llm.example.com", Credential: &config.SubstrateEgressCredential{
			Prefix: "Bearer ", SecretKeyRef: config.SubstrateSecretKeyRef{Name: "llm-token", Key: "token"},
		}},
		{Host: "registry.example.com"},
		{Host: "api.example.com", Credential: &config.SubstrateEgressCredential{
			Header: "x-api-key", SecretKeyRef: config.SubstrateSecretKeyRef{Name: "api", Key: "key"},
		}},
	}
	r, srv := newTestRuntime(t, cfg)
	withStore := req("abc-1")
	withStore.Network.Stores = []actors.Endpoint{{Host: "llm.example.com", Port: 80}}
	start(t, r, withStore)

	rules := srv.EgressPolicy(namespace, "abc-1").GetRules()
	require.Len(t, rules, 5)
	assert.NotNil(t, rules[0].GetHttp().GetEffects().GetReplaceHeaders()[0].GetActorJwt(), "argo-agent's rule keeps the actor JWT")
	assert.Nil(t, rules[1].GetHttp().GetEffects(), "a plain HTTP store on the same host gets no credential")

	llm := rules[2].GetHttps()
	assert.Equal(t, []string{"llm.example.com"}, llm.GetHostnames())
	assert.Equal(t, []int32{443}, llm.GetPorts().GetNumbers())
	require.Len(t, llm.GetEffects().GetReplaceHeaders(), 1)
	header := llm.GetEffects().GetReplaceHeaders()[0]
	assert.Equal(t, "Authorization", header.GetHeader(), "the default header")
	assert.Equal(t, "Bearer ", header.GetPrefix())
	assert.Equal(t, "ate-secret://k8s.io/default/team-a/llm-token/token", header.GetCredentialUri(), "the Secret is in the workflow's namespace")

	assert.Nil(t, rules[3].GetHttps().GetEffects(), "no credential is added")

	require.Len(t, rules[4].GetHttps().GetEffects().GetReplaceHeaders(), 1)
	api := rules[4].GetHttps().GetEffects().GetReplaceHeaders()[0]
	assert.Equal(t, "x-api-key", api.GetHeader())
	assert.Empty(t, api.GetPrefix())
	assert.Equal(t, "ate-secret://k8s.io/default/team-a/api/key", api.GetCredentialUri())
}

func TestNoAdminEgressNoTrustBundle(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	start(t, r, req("abc-1"))
	tmpl := srv.Templates(namespace)[0]
	assert.Empty(t, tmpl.GetContainers()[0].GetEnv())
	assert.Len(t, tmpl.GetVolumes()[1].GetSystemInfo().GetDataSources(), 1)
}

func TestForkFromActor(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	start(t, r, req("abc-src"))

	res, err := r.Start(ctx, fork("abc-src"))
	require.NoError(t, err)
	assert.False(t, res.Ready)
	assert.Equal(t, `waiting for actor "abc-src" to be suspended before forking`, res.Message)

	require.NoError(t, r.Suspend(ctx, ref("abc-src")))
	start(t, r, fork("abc-src"))
	fork := srv.Actor(namespace, "abc-fork")
	assert.Equal(t, srv.Actor(namespace, "abc-src").GetActorTemplate().GetName(), fork.GetActorTemplate().GetName())
	assert.Equal(t, "abc-fork-fork", fork.GetSourceTag().GetName())

	// Deleting the fork deletes its tag, after the actor.
	require.NoError(t, r.Delete(ctx, ref("abc-fork")))
	assert.NotContains(t, srv.Tags(namespace), "abc-fork-fork")
	calls := srv.Calls()
	assert.Equal(t, []string{"DeleteActor", "DeleteTag"}, calls[len(calls)-2:])
}

// Agent Substrate refusing the fork's tag or its actor makes the source
// unusable, not a transient error.
func TestForkRefusedBySubstrate(t *testing.T) {
	for _, tc := range []struct {
		method string
		code   codes.Code
	}{
		{"CreateTag", codes.FailedPrecondition},
		{"CreateActor", codes.FailedPrecondition},
	} {
		t.Run(tc.method+" "+tc.code.String(), func(t *testing.T) {
			r, srv := newTestRuntime(t, testConfig())
			start(t, r, req("abc-src"))
			require.NoError(t, r.Suspend(t.Context(), ref("abc-src")))
			srv.FailNext(tc.method, status.Error(tc.code, "boom"))
			_, err := r.Start(t.Context(), fork("abc-src"))
			require.ErrorIs(t, err, actors.ErrSourceUnusable)
			assert.False(t, actors.IsTransient(err))
		})
	}
}

// A tag under the fork's tag name that holds another actor's state must not
// be forked from: the fork would start as a copy of the wrong actor.
func TestForkRefusesTagOfAnotherActor(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	for _, name := range []string{"abc-src", "abc-other"} {
		start(t, r, req(name))
		require.NoError(t, r.Suspend(ctx, ref(name)))
	}
	_, err := srv.CreateTag(ctx, &ateapi.CreateTagRequest{Tag: &ateapi.Tag{
		Metadata:    &ateapi.ResourceMetadata{Atespace: namespace, Name: "abc-fork-fork"},
		Scope:       ateapi.TagScope_TAG_SCOPE_ATESPACE,
		SourceActor: &ateapi.ObjectRef{Atespace: namespace, Name: "abc-other"},
	}})
	require.NoError(t, err)

	_, err = r.Start(ctx, fork("abc-src"))
	require.ErrorContains(t, err, `fork tag team-a/abc-fork-fork was taken from actor "abc-other", not "abc-src"`)
	assert.NotContains(t, srv.Actors(namespace), "abc-fork")
}

func TestForkFromRetriesIncompleteTag(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	start(t, r, req("abc-src"))
	require.NoError(t, r.Suspend(ctx, ref("abc-src")))
	// The fork's tag is created but its actor is not; the tag is then made
	// one whose CreateTag timed out, which is left not stored.
	srv.FailNext("CreateActor", status.Error(codes.Unavailable, "boom"))
	_, err := r.Start(ctx, fork("abc-src"))
	require.True(t, actors.IsTransient(err))
	require.NoError(t, srv.SetTagIncomplete(namespace, "abc-fork-fork"))

	res, err := r.Start(ctx, fork("abc-src"))
	require.NoError(t, err)
	assert.False(t, res.Ready)
	assert.Equal(t, `retrying the snapshot of actor "abc-src" for the fork`, res.Message)
	assert.NotContains(t, srv.Tags(namespace), "abc-fork-fork", "deleted, to be created again")
	start(t, r, fork("abc-src"))
}

// A fork's tag that another call creates between the driver's lookup and its
// create is waited for, not read while it may still be incomplete.
func TestForkWaitsForTagCreatedMeanwhile(t *testing.T) {
	h := &hooks{}
	r, srv := newTestRuntime(t, testConfig(), h.option())
	ctx := t.Context()
	start(t, r, req("abc-src"))
	require.NoError(t, r.Suspend(ctx, ref("abc-src")))
	h.set("CreateTag", func() {
		_, err := srv.CreateTag(ctx, &ateapi.CreateTagRequest{Tag: &ateapi.Tag{
			Metadata:    &ateapi.ResourceMetadata{Atespace: namespace, Name: "abc-fork-fork"},
			Scope:       ateapi.TagScope_TAG_SCOPE_ATESPACE,
			SourceActor: &ateapi.ObjectRef{Atespace: namespace, Name: "abc-src"},
		}})
		require.NoError(t, err)
	})
	_, err := r.Start(ctx, fork("abc-src"))
	require.ErrorContains(t, err, "already exists")
	assert.True(t, actors.IsTransient(err))
	start(t, r, fork("abc-src"))
}

// Agent Substrate leaves an actor whose delete failed being deleted, holding
// its worker and snapshots until DeleteActor is repeated: Delete must not
// report it deleted before that succeeds.
func TestDeleteFinishesInterruptedDelete(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	start(t, r, req("abc-1"))
	require.NoError(t, srv.SetState(namespace, "abc-1", ateapi.ActorState_ACTOR_STATE_DELETING))

	srv.FailNext("DeleteActor", status.Error(codes.Unavailable, "boom"))
	require.ErrorContains(t, r.Delete(ctx, ref("abc-1")), "boom")
	assert.Contains(t, srv.Actors(namespace), "abc-1")

	require.NoError(t, r.Delete(ctx, ref("abc-1")))
	assert.Empty(t, srv.Actors(namespace))
}

func TestDeleteIsRepeatable(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	require.NoError(t, r.Delete(ctx, ref("abc-missing")))

	start(t, r, req("abc-src"))
	require.NoError(t, r.Suspend(ctx, ref("abc-src")))
	start(t, r, fork("abc-src"))
	srv.FailNext("DeleteTag", status.Error(codes.Unavailable, "boom"))
	err := r.Delete(ctx, ref("abc-fork"))
	require.True(t, actors.IsTransient(err))
	assert.NotContains(t, srv.Actors(namespace), "abc-fork")
	assert.Contains(t, srv.Tags(namespace), "abc-fork-fork")

	// The repeat finds the tag by name.
	require.NoError(t, r.Delete(ctx, ref("abc-fork")))
	assert.NotContains(t, srv.Tags(namespace), "abc-fork-fork")
}

func TestSuspendCheckpointRevert(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	a := ref("abc-1")
	start(t, r, req("abc-1"))

	require.NoError(t, r.Suspend(ctx, a))
	require.NoError(t, r.Suspend(ctx, a), "suspending a suspended actor does nothing")
	st, err := r.Status(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, actors.Status{State: actors.StateSuspended}, st)
	assert.Equal(t, int32(2), latestSnapshot(srv.Actor(namespace, "abc-1")).GetGeneration())

	// Suspend stored the snapshot: the checkpoint is free.
	gen, stored, err := r.Checkpoint(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, int64(2), gen)
	assert.True(t, stored)

	// Suspended at the checkpoint: nothing to revert.
	require.NoError(t, r.Revert(ctx, actors.RevertRequest{Actor: a, Generation: gen}))
	assert.Equal(t, 0, count(srv.Calls(), "RevertActor"))

	// Running from the checkpoint: revert stops it.
	start(t, r, resume())
	require.NoError(t, r.Revert(ctx, actors.RevertRequest{Actor: a, Generation: gen}))
	st, err = r.Status(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, actors.StateSuspended, st.State)
	assert.Equal(t, int32(2), latestSnapshot(srv.Actor(namespace, "abc-1")).GetGeneration())

	// A later suspend moved the snapshot on: the checkpoint is gone.
	start(t, r, resume())
	require.NoError(t, r.Suspend(ctx, a))
	err = r.Revert(ctx, actors.RevertRequest{Actor: a, Generation: gen})
	var mismatch *actors.GenerationMismatchError
	require.ErrorAs(t, err, &mismatch)
	assert.Equal(t, actors.GenerationMismatchError{Actor: a, Found: 3, Stored: true, Want: 2}, *mismatch)

	// A checkpoint of a running actor suspends it and stores the snapshot.
	start(t, r, resume())
	gen, stored, err = r.Checkpoint(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, int64(4), gen)
	assert.True(t, stored)
}

// An actor suspended asynchronously outside Argo holds a snapshot that is
// not stored yet: Checkpoint reports it unstored, and Revert refuses it
// without reverting.
func TestUnstoredSnapshot(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	a := ref("abc-1")
	start(t, r, req("abc-1"))
	_, err := srv.SuspendActor(ctx, &ateapi.SuspendActorRequest{
		Actor:   &ateapi.ObjectRef{Atespace: namespace, Name: "abc-1"},
		Options: &ateapi.SuspendOptions{Mode: ateapi.DurabilityMode_DURABILITY_MODE_ASYNCHRONOUS},
	})
	require.NoError(t, err)

	gen, stored, err := r.Checkpoint(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, int64(2), gen)
	assert.False(t, stored)

	err = r.Revert(ctx, actors.RevertRequest{Actor: a, Generation: gen})
	var mismatch *actors.GenerationMismatchError
	require.ErrorAs(t, err, &mismatch)
	assert.Equal(t, actors.GenerationMismatchError{Actor: a, Found: 2, Stored: false, Want: 2}, *mismatch)
	assert.Equal(t, 0, count(srv.Calls(), "RevertActor"))
}

func TestStatusOfEachState(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	start(t, r, req("abc-1"))
	for state, want := range map[ateapi.ActorState]actors.State{
		ateapi.ActorState_ACTOR_STATE_RESUMING:   actors.StateResuming,
		ateapi.ActorState_ACTOR_STATE_RUNNING:    actors.StateRunning,
		ateapi.ActorState_ACTOR_STATE_SUSPENDING: actors.StateSuspending,
		ateapi.ActorState_ACTOR_STATE_SUSPENDED:  actors.StateSuspended,
		ateapi.ActorState_ACTOR_STATE_CRASHED:    actors.StateCrashed,
		ateapi.ActorState_ACTOR_STATE_REVERTING:  actors.StateReverting,
	} {
		require.NoError(t, srv.SetState(namespace, "abc-1", state))
		st, err := r.Status(t.Context(), ref("abc-1"))
		require.NoError(t, err, state.String())
		assert.Equal(t, want, st.State, state.String())
	}
	require.NoError(t, srv.SetState(namespace, "abc-1", ateapi.ActorState_ACTOR_STATE_UNSPECIFIED))
	_, err := r.Status(t.Context(), ref("abc-1"))
	require.ErrorContains(t, err, "unknown state ACTOR_STATE_UNSPECIFIED")
}

func TestRevertFinishesInterruptedRevert(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	a := ref("abc-1")
	start(t, r, req("abc-1"))
	require.NoError(t, srv.SetState(namespace, "abc-1", ateapi.ActorState_ACTOR_STATE_REVERTING))
	require.NoError(t, r.Revert(ctx, actors.RevertRequest{Actor: a, Generation: 99}))
	assert.Equal(t, ateapi.ActorState_ACTOR_STATE_SUSPENDED, srv.Actor(namespace, "abc-1").GetStatus().GetState())
}

// An actor being deleted still has a name, but can no longer be used.
func TestActorBeingDeletedIsNotFound(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	a := ref("abc-1")
	start(t, r, req("abc-1"))
	require.NoError(t, srv.SetState(namespace, "abc-1", ateapi.ActorState_ACTOR_STATE_DELETING))

	_, err := r.Status(ctx, a)
	require.ErrorIs(t, err, actors.ErrNotFound)
	require.ErrorIs(t, r.Suspend(ctx, a), actors.ErrNotFound)
	_, err = r.Start(ctx, resume())
	require.ErrorIs(t, err, actors.ErrNotFound)
}

// A Start that finds no actor, and whose create another call overtakes,
// carries on with the actor that call created.
func TestStartTakesActorCreatedMeanwhile(t *testing.T) {
	h := &hooks{}
	r, srv := newTestRuntime(t, testConfig(), h.option())
	ctx := t.Context()
	var uid string
	h.set("CreateActor", func() {
		other, err := srv.CreateActor(ctx, &ateapi.CreateActorRequest{Actor: &ateapi.Actor{
			Metadata:      &ateapi.ResourceMetadata{Atespace: namespace, Name: "abc-1"},
			ActorTemplate: &ateapi.ObjectRef{Atespace: namespace, Name: srv.Templates(namespace)[0].GetMetadata().GetName()},
		}})
		require.NoError(t, err)
		uid = other.GetMetadata().GetUid()
	})
	start(t, r, req("abc-1"))
	a := srv.Actor(namespace, "abc-1")
	assert.Equal(t, ateapi.ActorState_ACTOR_STATE_RUNNING, a.GetStatus().GetState())
	require.NotEmpty(t, uid)
	assert.Equal(t, uid, a.GetMetadata().GetUid())
}

// An actor created before its template's first snapshot is built holds no
// snapshot, so there is nothing a later Revert could restore.
func TestCheckpointRefusesActorWithoutSnapshot(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	srv.SetGoldenDelay(1)
	tmpl, err := r.templateFor(namespace, image, actors.Resources{})
	require.NoError(t, err)
	_, err = srv.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: tmpl})
	require.NoError(t, err)
	_, err = srv.CreateActor(ctx, &ateapi.CreateActorRequest{Actor: &ateapi.Actor{
		Metadata:      &ateapi.ResourceMetadata{Atespace: namespace, Name: "abc-1"},
		ActorTemplate: &ateapi.ObjectRef{Atespace: namespace, Name: tmpl.GetMetadata().GetName()},
	}})
	require.NoError(t, err)

	_, _, err = r.Checkpoint(ctx, ref("abc-1"))
	require.ErrorContains(t, err, "holds no snapshot to checkpoint")
}

func TestAgent(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	setup := r.Agent("uid-1")
	assert.Equal(t, "argo-agent:uid-1", setup.Audience)
	assert.Equal(t, "cluster.local", setup.ClusterDomain)
	assert.Equal(t, []string{
		"--actor-issuer-url=https://idp.ate-system.svc",
		"--actor-trust-bundle=/var/run/argo/actor-token-issuer/ca.pem",
		"--actor-audience=argo-agent:uid-1",
	}, setup.Args)
	assert.Equal(t, []corev1.VolumeMount{{Name: "actor-token-issuer", MountPath: "/var/run/argo/actor-token-issuer", ReadOnly: true}}, setup.VolumeMounts)
	require.Len(t, setup.Volumes, 1)
	assert.Equal(t, "actor-token-issuer", setup.Volumes[0].Name)
	assert.Equal(t, []corev1.VolumeProjection{{ClusterTrustBundle: &corev1.ClusterTrustBundleProjection{
		SignerName:    new("servicedns.podcert.ate.dev/identity"),
		LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"podcert.ate.dev/canarying": "live"}},
		Path:          "ca.pem",
	}}}, setup.Volumes[0].Projected.Sources)
	assert.Equal(t, "argo-agent:uid-2", r.Agent("uid-2").Audience, "each workflow has its own audience")
	assert.Empty(t, srv.Calls(), "the configuration alone answers")
}

func TestNew(t *testing.T) {
	_, err := New(nil)
	require.EqualError(t, err, "actors is not configured")

	cfg := testConfig()
	cfg.Substrate.ExecutorImage = "quay.io/argoproj/argoexec:v4.2.0"
	_, err = New(cfg)
	require.ErrorContains(t, err, "actors.substrate.executorImage")

	cfg = testConfig()
	cfg.Substrate.CAFile = filepath.Join(t.TempDir(), "missing.pem")
	_, err = New(cfg)
	require.ErrorContains(t, err, "read actors.substrate.caFile: failed to read certificate authority")

	cfg.Substrate.CAFile, _ = fakesubstrate.WriteCert(t, "localhost")
	r, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, r.Close())
}

func TestClassify(t *testing.T) {
	require.NoError(t, classify(nil))
	plain := errors.New("plain")
	assert.Same(t, plain, classify(plain))
	assert.True(t, actors.IsTransient(classify(status.Error(codes.Unavailable, "x"))))
	assert.False(t, actors.IsTransient(classify(status.Error(codes.PermissionDenied, "x"))))
	for _, code := range []codes.Code{codes.Unavailable, codes.DeadlineExceeded} {
		err := classify(status.Error(code, "x"))
		assert.True(t, actors.IsUnavailable(err), code.String())
		assert.True(t, actors.IsTransient(err), code.String())
		assert.Equal(t, code, status.Code(err), "the gRPC status survives")
	}
	for _, code := range []codes.Code{codes.ResourceExhausted, codes.Aborted} {
		err := classify(status.Error(code, "x"))
		assert.True(t, actors.IsTransient(err), code.String())
		assert.False(t, actors.IsUnavailable(err), "%s: Agent Substrate answered", code)
	}
}

// hooks runs a function before the next call of a method, as if another
// caller changed the actor between the driver's read and its call.
type hooks struct {
	mu     sync.Mutex
	before map[string]func()
}

func (h *hooks) set(method string, fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.before == nil {
		h.before = map[string]func(){}
	}
	h.before[method] = fn
}

func (h *hooks) option() grpc.DialOption {
	return grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		name := path.Base(method)
		h.mu.Lock()
		fn := h.before[name]
		delete(h.before, name)
		h.mu.Unlock()
		if fn != nil {
			fn()
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	})
}

// TestGuardMismatchIsRetried checks that Suspend, Start and Revert guard
// their call with the uid and version of the actor they read, and that a
// call refused because another call changed the actor in between is
// transient, and goes through when retried.
func TestGuardMismatchIsRetried(t *testing.T) {
	syncSuspend := &ateapi.SuspendOptions{Mode: ateapi.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS}
	actorRef := &ateapi.ObjectRef{Atespace: namespace, Name: "abc-1"}
	a := ref("abc-1")

	t.Run("suspend", func(t *testing.T) {
		h := &hooks{}
		r, srv := newTestRuntime(t, testConfig(), h.option())
		start(t, r, req("abc-1"))
		h.set("SuspendActor", func() { require.NoError(t, srv.SetState(namespace, "abc-1", ateapi.ActorState_ACTOR_STATE_RUNNING)) })
		err := r.Suspend(t.Context(), a)
		require.ErrorContains(t, err, "is not at version")
		assert.True(t, actors.IsTransient(err))
		assert.Equal(t, ateapi.ActorState_ACTOR_STATE_RUNNING, srv.Actor(namespace, "abc-1").GetStatus().GetState())
		require.NoError(t, r.Suspend(t.Context(), a))
		assert.Equal(t, ateapi.ActorState_ACTOR_STATE_SUSPENDED, srv.Actor(namespace, "abc-1").GetStatus().GetState())
	})

	// Each call, on an actor deleted and created again after the driver read
	// it, is refused and leaves the new actor as it is.
	recreate := func(t *testing.T, srv *fakesubstrate.Server) func() {
		old := srv.Actor(namespace, "abc-1")
		return func() {
			_, err := srv.DeleteActor(t.Context(), &ateapi.DeleteActorRequest{Actor: actorRef})
			require.NoError(t, err)
			_, err = srv.CreateActor(t.Context(), &ateapi.CreateActorRequest{Actor: &ateapi.Actor{
				Metadata:      &ateapi.ResourceMetadata{Atespace: namespace, Name: "abc-1"},
				ActorTemplate: old.GetActorTemplate(),
			}})
			require.NoError(t, err)
			// At the version the driver read, so that only the uid differs.
			for srv.Actor(namespace, "abc-1").GetMetadata().GetVersion() < old.GetMetadata().GetVersion() {
				require.NoError(t, srv.SetState(namespace, "abc-1", ateapi.ActorState_ACTOR_STATE_RUNNING))
			}
		}
	}
	for method, call := range map[string]func(r *Runtime) error{
		"SuspendActor": func(r *Runtime) error { return r.Suspend(t.Context(), a) },
		"RevertActor": func(r *Runtime) error {
			return r.Revert(t.Context(), actors.RevertRequest{Actor: a, Generation: 1})
		},
	} {
		t.Run(method+" of an actor created again", func(t *testing.T) {
			h := &hooks{}
			r, srv := newTestRuntime(t, testConfig(), h.option())
			start(t, r, req("abc-1"))
			uid := srv.Actor(namespace, "abc-1").GetMetadata().GetUid()
			h.set(method, recreate(t, srv))
			err := call(r)
			require.ErrorContains(t, err, "does not have uid "+uid)
			assert.True(t, actors.IsTransient(err))
			assert.Equal(t, ateapi.ActorState_ACTOR_STATE_RUNNING, srv.Actor(namespace, "abc-1").GetStatus().GetState())
		})
	}

	t.Run("resume", func(t *testing.T) {
		h := &hooks{}
		r, srv := newTestRuntime(t, testConfig(), h.option())
		h.set("ResumeActor", func() { require.NoError(t, srv.SetState(namespace, "abc-1", ateapi.ActorState_ACTOR_STATE_SUSPENDED)) })
		_, err := r.Start(t.Context(), req("abc-1"))
		require.ErrorContains(t, err, "is not at version")
		assert.True(t, actors.IsTransient(err))
		assert.Equal(t, ateapi.ActorState_ACTOR_STATE_SUSPENDED, srv.Actor(namespace, "abc-1").GetStatus().GetState())
		start(t, r, req("abc-1"))
	})

	t.Run("resume of an actor created again", func(t *testing.T) {
		h := &hooks{}
		r, srv := newTestRuntime(t, testConfig(), h.option())
		start(t, r, req("abc-1"))
		require.NoError(t, r.Suspend(t.Context(), a))
		old := srv.Actor(namespace, "abc-1")
		h.set("ResumeActor", func() {
			_, err := srv.DeleteActor(t.Context(), &ateapi.DeleteActorRequest{Actor: actorRef})
			require.NoError(t, err)
			_, err = srv.CreateActor(t.Context(), &ateapi.CreateActorRequest{Actor: &ateapi.Actor{
				Metadata:      &ateapi.ResourceMetadata{Atespace: namespace, Name: "abc-1"},
				ActorTemplate: old.GetActorTemplate(),
			}})
			require.NoError(t, err)
		})
		_, err := r.Start(t.Context(), resume())
		require.ErrorContains(t, err, "does not have uid "+old.GetMetadata().GetUid())
		assert.True(t, actors.IsTransient(err))
		assert.Equal(t, ateapi.ActorState_ACTOR_STATE_SUSPENDED, srv.Actor(namespace, "abc-1").GetStatus().GetState(), "the new actor is not resumed")
	})

	t.Run("revert", func(t *testing.T) {
		h := &hooks{}
		r, srv := newTestRuntime(t, testConfig(), h.option())
		ctx := t.Context()
		start(t, r, req("abc-1"))
		gen, stored, err := r.Checkpoint(ctx, a)
		require.NoError(t, err)
		require.True(t, stored)
		start(t, r, resume())
		// A suspend lands between Revert's check of the checkpoint and its
		// call: unguarded, the call would revert to that suspend's snapshot.
		h.set("RevertActor", func() {
			_, suspendErr := srv.SuspendActor(ctx, &ateapi.SuspendActorRequest{Actor: actorRef, Options: syncSuspend})
			require.NoError(t, suspendErr)
		})
		err = r.Revert(ctx, actors.RevertRequest{Actor: a, Generation: gen})
		require.ErrorContains(t, err, "is not at version")
		assert.True(t, actors.IsTransient(err))
		assert.Equal(t, int32(gen+1), latestSnapshot(srv.Actor(namespace, "abc-1")).GetGeneration(), "not reverted")
		err = r.Revert(ctx, actors.RevertRequest{Actor: a, Generation: gen})
		var mismatch *actors.GenerationMismatchError
		require.ErrorAs(t, err, &mismatch)
		assert.Equal(t, gen+1, mismatch.Found)
	})
}

func TestStartActorLargerThanWorkers(t *testing.T) {
	cfg := testConfig()
	cfg.Substrate.WorkerSelector = map[string]string{"workload": "argo"}
	r, srv := newTestRuntime(t, cfg)
	large := req("abc-1")
	large.Resources = actors.Resources{CPU: resource.MustParse("2"), Memory: resource.MustParse("4Gi")}
	srv.FailNext("ResumeActor", status.Error(codes.FailedPrecondition, "the actor is larger than every eligible worker"))
	_, err := r.Start(t.Context(), large)
	require.EqualError(t, err, "actor team-a/abc-1, of 2 CPU and 4Gi memory, cannot be resumed on workers labelled workload=argo: the actor is larger than every eligible worker")
	assert.False(t, actors.IsTransient(err), "the step fails at once")
	assert.Equal(t, ateapi.ActorState_ACTOR_STATE_SUSPENDED, srv.Actor(namespace, "abc-1").GetStatus().GetState())

	// A refusal because another call is changing the actor is retried.
	h := &hooks{}
	r, srv = newTestRuntime(t, cfg, h.option())
	h.set("ResumeActor", func() { require.NoError(t, srv.SetState(namespace, "abc-1", ateapi.ActorState_ACTOR_STATE_REVERTING)) })
	srv.FailNext("ResumeActor", status.Error(codes.FailedPrecondition, "AssignWorker prerequisite not met"))
	_, err = r.Start(t.Context(), large)
	require.Error(t, err)
	assert.True(t, actors.IsTransient(err))
	assert.NotContains(t, err.Error(), "cannot be resumed")
}
