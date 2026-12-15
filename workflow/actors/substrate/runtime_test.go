package substrate

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/ateapi"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/fakesubstrate"
)

const (
	namespace = "argo"
	atespace  = "team-a"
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
		Atespaces: map[string]string{
			namespace: atespace,
			"unknown": "missing",
		},
	}}
}

func newTestRuntime(t *testing.T, cfg *config.ActorsConfig, opts ...grpc.DialOption) (*Runtime, *fakesubstrate.Server) {
	t.Helper()
	srv := fakesubstrate.New()
	srv.AddAtespace(atespace)
	conn, stop, err := srv.Dial(opts...)
	require.NoError(t, err)
	t.Cleanup(stop)
	r, err := NewForConn(cfg, conn)
	require.NoError(t, err)
	return r, srv
}

func ref(name string) actors.ActorRef { return actors.ActorRef{Namespace: namespace, Name: name} }

func agentRule() actors.EgressRule {
	return actors.EgressRule{Host: "abc.argo-agents.argo.svc.cluster.local", Port: 8080, Mode: actors.EgressHTTP, JWTAudience: "argo-agent:uid"}
}

// start calls Start until the actor is ready.
func start(t *testing.T, r *Runtime, req actors.StartRequest) actors.StartResult {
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
	start(t, r, actors.StartRequest{Actor: ref("abc-1"), Image: image, Egress: []actors.EgressRule{agentRule(), agentRule()}})

	a := srv.Actor(atespace, "abc-1")
	require.NotNil(t, a)
	assert.Equal(t, ateapi.ActorState_ACTOR_STATE_RUNNING, a.GetStatus().GetState())
	templates := srv.Templates(atespace)
	require.Len(t, templates, 1)
	tmpl := templates[0]
	assert.Equal(t, tmpl.GetMetadata().GetName(), a.GetActorTemplate().GetName())
	assert.Equal(t, atespace, a.GetActorTemplate().GetAtespace(), "template and actor share the atespace")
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
		"--agent-url=http://{agentKey}.argo-agents.argo.svc.cluster.local:8080",
		"--name-file=/argo-actor/info/name",
		"--listen=:80",
		"--tasks-dir=/argo-tasks",
	}, c.GetCommand())
	assert.Equal(t, "/readyz", c.GetWakeupProbe().GetHttpGet().GetPath())
	assert.Equal(t, int32(80), c.GetWakeupProbe().GetHttpGet().GetPort())
	assert.Equal(t, executor, tmpl.GetVolumes()[0].GetImage().GetReference())

	policy := srv.EgressPolicy(atespace, "abc-1")
	require.NotNil(t, policy)
	require.Len(t, policy.GetRules(), 1, "repeated rules are written once")
	http := policy.GetRules()[0].GetHttp()
	assert.Equal(t, []string{"abc.argo-agents.argo.svc.cluster.local"}, http.GetHostnames())
	assert.Equal(t, []int32{8080}, http.GetPorts().GetNumbers())
	header := http.GetEffects().GetReplaceHeaders()[0]
	assert.Equal(t, "Authorization", header.GetHeader())
	assert.Equal(t, "Bearer ", header.GetPrefix())
	assert.Equal(t, []string{"argo-agent:uid"}, header.GetActorJwt().GetAudiences())

	// Repeating Start changes nothing.
	res := start(t, r, actors.StartRequest{Actor: ref("abc-1"), Image: image})
	assert.True(t, res.Ready)
	assert.Equal(t, 1, count(srv.Calls(), "CreateActor"))
	assert.Equal(t, 1, count(srv.Calls(), "ResumeActor"))
}

func TestStartSizesActor(t *testing.T) {
	cfg := testConfig()
	cfg.Limits = config.ActorLimits{Default: config.ActorSize{Memory: new(resource.MustParse("2Gi"))}}
	r, srv := newTestRuntime(t, cfg)
	start(t, r, actors.StartRequest{Actor: ref("abc-1"), Image: image})
	start(t, r, actors.StartRequest{Actor: ref("abc-2"), Image: image, Resources: actors.Resources{CPU: resource.MustParse("500m")}})
	start(t, r, actors.StartRequest{Actor: ref("abc-3"), Image: image, Resources: actors.Resources{CPU: resource.MustParse("1"), Memory: resource.MustParse("2Gi")}})
	templates := srv.Templates(atespace)
	require.Len(t, templates, 2, "abc-3 has abc-1's size, and shares its template")
	sizes := map[int64]int64{}
	for _, tmpl := range templates {
		sizes[tmpl.GetResources().GetLimits().GetCpuMillicores()] = tmpl.GetResources().GetLimits().GetMemoryBytes()
	}
	assert.Equal(t, map[int64]int64{1000: 2 << 30, 500: 2 << 30}, sizes)
	assert.Equal(t, srv.Actor(atespace, "abc-1").GetActorTemplate().GetName(), srv.Actor(atespace, "abc-3").GetActorTemplate().GetName())
}

func TestTemplateNameDependsOnSettings(t *testing.T) {
	cfg := testConfig()
	r, err := NewForConn(cfg, nil)
	require.NoError(t, err)
	name := func(r *Runtime) string {
		tmpl, err := r.templateFor(namespace, image, actors.Resources{}, "")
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
		other, err := NewForConn(cfg, nil)
		require.NoError(t, err)
		assert.NotEqual(t, base, name(other), desc)
	}
}

func TestStartPlacesActor(t *testing.T) {
	cfg := testConfig()
	cfg.Substrate.WorkerSelector = map[string]string{"workload": "argo"}
	cfg.Substrate.WorkerPools = map[string]config.SubstrateWorkerPool{
		"large": {WorkerSelector: map[string]string{"workload": "argo", "size": "large"}},
		"gpu":   {WorkerSelector: map[string]string{"gpu": "true"}, Namespaces: []string{"ml"}},
	}
	r, srv := newTestRuntime(t, cfg)
	selector := func(actor string) map[string]string {
		name := srv.Actor(atespace, actor).GetActorTemplate().GetName()
		for _, tmpl := range srv.Templates(atespace) {
			if tmpl.GetMetadata().GetName() == name {
				return tmpl.GetWorkerSelector().GetMatchLabels()
			}
		}
		t.Fatalf("no template %s", name)
		return nil
	}

	start(t, r, actors.StartRequest{Actor: ref("abc-1"), Image: image})
	assert.Equal(t, map[string]string{"workload": "argo"}, selector("abc-1"), "the default worker selector")
	start(t, r, actors.StartRequest{Actor: ref("abc-2"), Image: image, Pool: "large"})
	assert.Equal(t, map[string]string{"workload": "argo", "size": "large"}, selector("abc-2"))

	_, err := r.Start(t.Context(), actors.StartRequest{Actor: ref("abc-3"), Image: image, Pool: "gpu"})
	require.EqualError(t, err, `namespace "argo" may not use worker pool "gpu"; namespace "argo" may use large`)
	assert.False(t, actors.IsTransient(err))
	_, err = r.Start(t.Context(), actors.StartRequest{Actor: ref("abc-3"), Image: image, Pool: "huge"})
	require.EqualError(t, err, `worker pool "huge" is not in actors.substrate.workerPools; namespace "argo" may use large`)
	assert.Nil(t, srv.Actor(atespace, "abc-3"))

	// A namespace's own worker selector replaces the default.
	cfg = testConfig()
	cfg.Substrate.WorkerSelector = map[string]string{"workload": "argo"}
	cfg.Substrate.Namespaces = map[string]config.SubstrateNamespace{namespace: {WorkerSelector: map[string]string{"team": "a"}}}
	r, srv = newTestRuntime(t, cfg)
	start(t, r, actors.StartRequest{Actor: ref("abc-1"), Image: image})
	assert.Equal(t, map[string]string{"team": "a"}, selector("abc-1"))
}

func TestStartWaitsForGoldenSnapshot(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	srv.SetGoldenDelay(2)
	req := actors.StartRequest{Actor: ref("abc-1"), Image: image}
	for range 2 {
		res, err := r.Start(t.Context(), req)
		require.NoError(t, err)
		assert.False(t, res.Ready)
		assert.Equal(t, "waiting for the actor template's first snapshot", res.Message)
	}
	assert.Empty(t, srv.Actors(atespace), "no actor until the golden snapshot is built")
	start(t, r, req)
	// The template is known to be ready, so another actor does not ask again.
	before := count(srv.Calls(), "GetActorTemplate")
	start(t, r, actors.StartRequest{Actor: ref("abc-2"), Image: image})
	assert.Equal(t, before, count(srv.Calls(), "GetActorTemplate"))
	// An actor created from the golden snapshot starts at generation 1.
	assert.Equal(t, int32(1), latestSnapshot(srv.Actor(atespace, "abc-2")).GetGeneration())
}

// TestStartRecreatesDeletedTemplate checks that an actor template deleted
// outside Argo after the driver cached it as ready is looked up again, and
// created again, instead of failing every later actor.
func TestStartRecreatesDeletedTemplate(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	start(t, r, actors.StartRequest{Actor: ref("abc-1"), Image: image})
	templates := srv.Templates(atespace)
	require.Len(t, templates, 1)
	_, err := srv.DeleteActorTemplate(ctx, &ateapi.DeleteActorTemplateRequest{ActorTemplate: &ateapi.ObjectRef{Atespace: atespace, Name: templates[0].GetMetadata().GetName()}})
	require.NoError(t, err)

	_, err = r.Start(ctx, actors.StartRequest{Actor: ref("abc-2"), Image: image})
	require.ErrorContains(t, err, "actor template not found")
	assert.True(t, actors.IsTransient(err), "the next try creates the template again")
	require.NotErrorIs(t, err, actors.ErrAtespaceNotFound, "the atespace exists")

	start(t, r, actors.StartRequest{Actor: ref("abc-2"), Image: image})
	assert.Len(t, srv.Templates(atespace), 1, "created again")
	assert.Contains(t, srv.Actors(atespace), "abc-2")
}

// TestStartReportsMissingAtespace checks that an atespace that does not
// exist is reported as such, also when Agent Substrate refuses the actor
// itself rather than its template.
func TestStartReportsMissingAtespace(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	unknown := actors.ActorRef{Namespace: "unknown", Name: "abc-1"}
	_, err := r.Start(ctx, actors.StartRequest{Actor: unknown, Image: image})
	require.ErrorIs(t, err, actors.ErrAtespaceNotFound)
	require.ErrorContains(t, err, `atespace "missing" does not exist`)

	// A CreateActor refused NotFound is not taken for a missing atespace.
	start(t, r, actors.StartRequest{Actor: ref("abc-1"), Image: image})
	srv.FailNext("CreateActor", status.Error(codes.NotFound, "boom"))
	_, err = r.Start(ctx, actors.StartRequest{Actor: ref("abc-2"), Image: image})
	require.NotErrorIs(t, err, actors.ErrAtespaceNotFound)
	assert.True(t, actors.IsTransient(err))
	start(t, r, actors.StartRequest{Actor: ref("abc-2"), Image: image})
}

// TestAtespaceOfNamespace checks that, unset, actors.substrate.atespaces
// maps each namespace to the atespace of the same name, and that "*" with
// {{namespace}} maps the namespaces not listed.
func TestAtespaceOfNamespace(t *testing.T) {
	cfg := testConfig()
	cfg.Substrate.Atespaces = nil
	r, srv := newTestRuntime(t, cfg)
	srv.AddAtespace(namespace)
	start(t, r, actors.StartRequest{Actor: ref("abc-1"), Image: image})
	assert.NotNil(t, srv.Actor(namespace, "abc-1"), "in the atespace named after the namespace")

	cfg = testConfig()
	cfg.Substrate.Atespaces = map[string]string{"*": "argo-{{namespace}}", "team-b": atespace}
	r, srv = newTestRuntime(t, cfg)
	srv.AddAtespace("argo-" + namespace)
	start(t, r, actors.StartRequest{Actor: ref("abc-1"), Image: image})
	assert.NotNil(t, srv.Actor("argo-"+namespace, "abc-1"))
	start(t, r, actors.StartRequest{Actor: actors.ActorRef{Namespace: "team-b", Name: "abc-2"}, Image: image})
	assert.NotNil(t, srv.Actor(atespace, "abc-2"), "an explicit entry wins over *")

	// A namespace whose atespace name would be invalid fails, without
	// being taken for an unmapped namespace.
	long := strings.Repeat("n", 60)
	_, err := r.Start(t.Context(), actors.StartRequest{Actor: actors.ActorRef{Namespace: long, Name: "abc-3"}, Image: image})
	require.ErrorContains(t, err, "which is not a valid atespace name")
	require.NotErrorIs(t, err, actors.ErrAtespaceNotFound)
}

func TestStartFailsWhenGoldenSnapshotFails(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	srv.SetGoldenError("ProbeFailed: wake-up probe timed out")
	_, err := r.Start(t.Context(), actors.StartRequest{Actor: ref("abc-1"), Image: image})
	require.ErrorContains(t, err, "its first snapshot failed: ProbeFailed: wake-up probe timed out")
	assert.False(t, actors.IsTransient(err), "only this step fails")

	// The template was deleted, so the next step creates it again.
	srv.SetGoldenError("")
	res, err := r.Start(t.Context(), actors.StartRequest{Actor: ref("abc-2"), Image: image})
	require.NoError(t, err)
	if res.Message != "" {
		_, err = r.Start(t.Context(), actors.StartRequest{Actor: ref("abc-2"), Image: image})
		require.NoError(t, err)
	}
	assert.NotEmpty(t, srv.Actors(atespace), "created from the new template")
}

func TestStartRefusals(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	_, err := r.Start(ctx, actors.StartRequest{Actor: ref("abc-1"), Image: "python:3.13"})
	require.ErrorContains(t, err, "must be pinned by digest")

	_, err = r.Start(ctx, actors.StartRequest{Actor: ref("abc-1"), Image: image, ForkFrom: "x"})
	require.EqualError(t, err, "at most one of Image and ForkFrom may be set")

	_, err = r.Start(ctx, actors.StartRequest{Actor: ref("abc-1")})
	require.ErrorIs(t, err, actors.ErrNotFound)
	_, err = r.Start(ctx, actors.StartRequest{Actor: ref("abc-1"), Image: image, RequireExisting: true})
	require.ErrorIs(t, err, actors.ErrNotFound)
	assert.Empty(t, srv.Actors(atespace))

	start(t, r, actors.StartRequest{Actor: ref("abc-1"), Image: image})

	_, err = r.Start(ctx, actors.StartRequest{Actor: actors.ActorRef{Namespace: "other", Name: "abc-1"}, Image: image})
	require.ErrorIs(t, err, actors.ErrAtespaceNotFound)
	_, err = r.Start(ctx, actors.StartRequest{Actor: actors.ActorRef{Namespace: "unknown", Name: "abc-1"}, Image: image})
	require.ErrorIs(t, err, actors.ErrAtespaceNotFound)
}

func TestTransientErrors(t *testing.T) {
	for _, code := range []codes.Code{codes.ResourceExhausted, codes.Unavailable, codes.Aborted, codes.DeadlineExceeded} {
		t.Run(code.String(), func(t *testing.T) {
			r, srv := newTestRuntime(t, testConfig())
			srv.FailNext("ResumeActor", status.Error(code, "boom"))
			_, err := r.Start(t.Context(), actors.StartRequest{Actor: ref("abc-1"), Image: image})
			require.Error(t, err)
			assert.True(t, actors.IsTransient(err))
			start(t, r, actors.StartRequest{Actor: ref("abc-1"), Image: image})
		})
	}
	t.Run("not transient", func(t *testing.T) {
		r, srv := newTestRuntime(t, testConfig())
		srv.FailNext("CreateActor", status.Error(codes.Internal, "boom"))
		_, err := r.Start(t.Context(), actors.StartRequest{Actor: ref("abc-1"), Image: image})
		require.Error(t, err)
		assert.False(t, actors.IsTransient(err))
	})
	t.Run("no worker has room", func(t *testing.T) {
		r, srv := newTestRuntime(t, testConfig())
		srv.SetNoCapacity(true)
		_, err := r.Start(t.Context(), actors.StartRequest{Actor: ref("abc-1"), Image: image})
		require.ErrorContains(t, err, "no worker has room for the actor")
		assert.True(t, actors.IsTransient(err))
		srv.SetNoCapacity(false)
		start(t, r, actors.StartRequest{Actor: ref("abc-1"), Image: image})
	})
}

func TestStartWaitsWhileActorIsBusy(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	start(t, r, actors.StartRequest{Actor: ref("abc-1"), Image: image})
	require.NoError(t, srv.SetState(atespace, "abc-1", ateapi.ActorState_ACTOR_STATE_SUSPENDING))
	res, err := r.Start(t.Context(), actors.StartRequest{Actor: ref("abc-1")})
	require.NoError(t, err)
	assert.False(t, res.Ready)
	assert.Equal(t, "waiting for the actor to finish suspending", res.Message)
}

func TestEgressPolicyIsWrittenOnce(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	start(t, r, actors.StartRequest{Actor: ref("abc-1"), Image: image, Egress: []actors.EgressRule{agentRule()}})
	require.NoError(t, r.Suspend(t.Context(), ref("abc-1")))
	other := actors.EgressRule{Host: "s3.us-east-1.amazonaws.com", Port: 443, Mode: actors.EgressTLSPassthrough}
	start(t, r, actors.StartRequest{Actor: ref("abc-1"), Egress: []actors.EgressRule{other}})
	rules := srv.EgressPolicy(atespace, "abc-1").GetRules()
	require.Len(t, rules, 1)
	assert.NotNil(t, rules[0].GetHttp(), "the first policy stays")
}

func TestEgressRules(t *testing.T) {
	rules, err := egressRules([]actors.EgressRule{
		{Host: "MinIO.argo.svc", Port: 9000, Mode: actors.EgressHTTP},
		{Host: "s3.us-east-1.amazonaws.com", Port: 443, Mode: actors.EgressTLSPassthrough},
	}, nil, namespace)
	require.NoError(t, err)
	require.Len(t, rules, 2)
	assert.Equal(t, []string{"minio.argo.svc"}, rules[0].GetHttp().GetHostnames())
	assert.Nil(t, rules[0].GetHttp().GetEffects())
	assert.Equal(t, []int32{443}, rules[1].GetTlsPassthrough().GetPorts().GetNumbers())

	for _, rule := range []actors.EgressRule{
		{Port: 443, Mode: actors.EgressHTTP},
		{Host: "a.example.com", Mode: actors.EgressHTTP},
		{Host: "a.example.com", Port: 443, Mode: actors.EgressTLSPassthrough, JWTAudience: "x"},
		{Host: "a.example.com", Port: 443, Mode: "Other"},
	} {
		_, err := egressRules([]actors.EgressRule{rule}, nil, namespace)
		require.Error(t, err, "%+v", rule)
	}
}

func TestAdminEgress(t *testing.T) {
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
	start(t, r, actors.StartRequest{Actor: ref("abc-1"), Image: image, Egress: []actors.EgressRule{agentRule()}})

	rules := srv.EgressPolicy(atespace, "abc-1").GetRules()
	require.Len(t, rules, 4)
	assert.NotNil(t, rules[0].GetHttp(), "argo-agent's rule")
	llm := rules[1].GetHttps()
	assert.Equal(t, []string{"llm.example.com"}, llm.GetHostnames())
	assert.Equal(t, []int32{443}, llm.GetPorts().GetNumbers())
	header := llm.GetEffects().GetReplaceHeaders()[0]
	assert.Equal(t, "Authorization", header.GetHeader(), "the default header")
	assert.Equal(t, "Bearer ", header.GetPrefix())
	assert.Equal(t, "ate-secret://k8s.io/default/argo/llm-token/token", header.GetCredentialUri(), "the Secret is in the workflow's namespace")
	assert.Nil(t, rules[2].GetHttps().GetEffects())
	api := rules[3].GetHttps().GetEffects().GetReplaceHeaders()[0]
	assert.Equal(t, "x-api-key", api.GetHeader())
	assert.Empty(t, api.GetPrefix())
	assert.Equal(t, "ate-secret://k8s.io/default/argo/api/key", api.GetCredentialUri())

	// Actors trust the gateway that intercepts https.
	tmpl := srv.Templates(atespace)[0]
	c := tmpl.GetContainers()[0]
	require.Len(t, c.GetEnv(), 1)
	assert.Equal(t, "SSL_CERT_FILE", c.GetEnv()[0].GetName())
	assert.Equal(t, "/argo-actor/info/ca-bundle.pem", c.GetEnv()[0].GetValue())
	sources := tmpl.GetVolumes()[1].GetSystemInfo().GetDataSources()
	require.Len(t, sources, 2)
	assert.Equal(t, []string{"egress-mitm.ate.dev", "system-roots.ate.dev"}, sources[1].GetTrustBundle().GetNames())
	assert.Equal(t, "ca-bundle.pem", sources[1].GetTrustBundle().GetPath())

	// A requested rule for an admin host and port cannot also decide it.
	_, err := r.Start(t.Context(), actors.StartRequest{Actor: ref("abc-2"), Image: image, Egress: []actors.EgressRule{
		{Host: "LLM.example.com", Port: 443, Mode: actors.EgressTLSPassthrough},
	}})
	require.EqualError(t, err, "egress policy of actor team-a/abc-2: egress rule for LLM.example.com:443 conflicts with actors.substrate.egress")
}

func TestNoAdminEgressNoTrustBundle(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	start(t, r, actors.StartRequest{Actor: ref("abc-1"), Image: image})
	tmpl := srv.Templates(atespace)[0]
	assert.Empty(t, tmpl.GetContainers()[0].GetEnv())
	assert.Len(t, tmpl.GetVolumes()[1].GetSystemInfo().GetDataSources(), 1)
}

func TestForkFromActor(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	start(t, r, actors.StartRequest{Actor: ref("abc-src"), Image: image})

	res, err := r.Start(ctx, actors.StartRequest{Actor: ref("abc-fork"), ForkFrom: "abc-src"})
	require.NoError(t, err)
	assert.False(t, res.Ready)
	assert.Equal(t, `waiting for actor "abc-src" to be suspended before forking`, res.Message)

	require.NoError(t, r.Suspend(ctx, ref("abc-src")))
	start(t, r, actors.StartRequest{Actor: ref("abc-fork"), ForkFrom: "abc-src"})
	fork := srv.Actor(atespace, "abc-fork")
	assert.Equal(t, srv.Actor(atespace, "abc-src").GetActorTemplate().GetName(), fork.GetActorTemplate().GetName())
	assert.Equal(t, "abc-fork-fork", fork.GetSourceTag().GetName())

	// Deleting the fork deletes its tag, after the actor.
	require.NoError(t, r.Delete(ctx, ref("abc-fork")))
	assert.NotContains(t, srv.Tags(atespace), "abc-fork-fork")
	calls := srv.Calls()
	assert.Equal(t, []string{"DeleteActor", "DeleteTag"}, calls[len(calls)-2:])
}

func TestForkFromUnusableSource(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	_, err := r.Start(ctx, actors.StartRequest{Actor: ref("abc-fork"), ForkFrom: "abc-missing"})
	require.ErrorIs(t, err, actors.ErrSourceUnusable)

	start(t, r, actors.StartRequest{Actor: ref("abc-src"), Image: image})
	require.NoError(t, srv.Crash(atespace, "abc-src", "worker lost"))
	_, err = r.Start(ctx, actors.StartRequest{Actor: ref("abc-fork"), ForkFrom: "abc-src"})
	require.ErrorIs(t, err, actors.ErrSourceUnusable)
}

func TestForkFromRetriesIncompleteTag(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	start(t, r, actors.StartRequest{Actor: ref("abc-src"), Image: image})
	require.NoError(t, r.Suspend(ctx, ref("abc-src")))
	srv.CompleteUploads()
	// A CreateTag that timed out leaves a tag that is not stored.
	srv.FailNext("CreateActor", status.Error(codes.Unavailable, "boom"))
	_, err := r.Start(ctx, actors.StartRequest{Actor: ref("abc-fork"), ForkFrom: "abc-src"})
	require.True(t, actors.IsTransient(err))
	require.NoError(t, srv.SetTagIncomplete(atespace, "abc-fork-fork"))

	res, err := r.Start(ctx, actors.StartRequest{Actor: ref("abc-fork"), ForkFrom: "abc-src"})
	require.NoError(t, err)
	assert.False(t, res.Ready)
	assert.NotContains(t, srv.Tags(atespace), "abc-fork-fork", "deleted, to be created again")
	start(t, r, actors.StartRequest{Actor: ref("abc-fork"), ForkFrom: "abc-src"})
}

func TestDeleteIsRepeatable(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	require.NoError(t, r.Delete(ctx, ref("abc-missing")))

	start(t, r, actors.StartRequest{Actor: ref("abc-src"), Image: image})
	require.NoError(t, r.Suspend(ctx, ref("abc-src")))
	srv.CompleteUploads()
	start(t, r, actors.StartRequest{Actor: ref("abc-fork"), ForkFrom: "abc-src"})
	srv.FailNext("DeleteTag", status.Error(codes.Unavailable, "boom"))
	err := r.Delete(ctx, ref("abc-fork"))
	require.True(t, actors.IsTransient(err))
	assert.NotContains(t, srv.Actors(atespace), "abc-fork")
	assert.Contains(t, srv.Tags(atespace), "abc-fork-fork")

	// The repeat finds the tag by name.
	require.NoError(t, r.Delete(ctx, ref("abc-fork")))
	assert.NotContains(t, srv.Tags(atespace), "abc-fork-fork")
}

func TestSuspendCheckpointRevert(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	a := ref("abc-1")
	start(t, r, actors.StartRequest{Actor: a, Image: image})

	require.NoError(t, r.Suspend(ctx, a))
	require.NoError(t, r.Suspend(ctx, a), "suspending a suspended actor does nothing")
	st, err := r.Status(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, actors.Status{State: actors.StateSuspended}, st)
	assert.Equal(t, int32(2), latestSnapshot(srv.Actor(atespace, "abc-1")).GetGeneration())

	// Suspend stored the snapshot: the checkpoint is free.
	gen, stored, err := r.Checkpoint(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, int64(2), gen)
	assert.True(t, stored)

	// Suspended at the checkpoint: nothing to revert.
	require.NoError(t, r.Revert(ctx, actors.RevertRequest{Actor: a, Generation: gen}))
	assert.Equal(t, 0, count(srv.Calls(), "RevertActor"))

	// Running from the checkpoint: revert stops it.
	start(t, r, actors.StartRequest{Actor: a})
	require.NoError(t, r.Revert(ctx, actors.RevertRequest{Actor: a, Generation: gen}))
	st, err = r.Status(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, actors.StateSuspended, st.State)
	assert.Equal(t, int32(2), latestSnapshot(srv.Actor(atespace, "abc-1")).GetGeneration())

	// A later suspend moved the snapshot on: the checkpoint is gone.
	start(t, r, actors.StartRequest{Actor: a})
	require.NoError(t, r.Suspend(ctx, a))
	err = r.Revert(ctx, actors.RevertRequest{Actor: a, Generation: gen})
	require.ErrorIs(t, err, actors.ErrGenerationMismatch)

	// A checkpoint of a running actor suspends it and stores the snapshot.
	start(t, r, actors.StartRequest{Actor: a})
	gen, stored, err = r.Checkpoint(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, int64(4), gen)
	assert.True(t, stored)

	// An actor suspended asynchronously outside Argo holds an unstored
	// snapshot: the checkpoint is polled until it is stored.
	start(t, r, actors.StartRequest{Actor: a})
	_, err = srv.SuspendActor(ctx, &ateapi.SuspendActorRequest{
		Actor:   &ateapi.ObjectRef{Atespace: atespace, Name: "abc-1"},
		Options: &ateapi.SuspendOptions{Mode: ateapi.DurabilityMode_DURABILITY_MODE_ASYNCHRONOUS},
	})
	require.NoError(t, err)
	gen, stored, err = r.Checkpoint(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, int64(5), gen)
	assert.False(t, stored)
	srv.CompleteUploads()
	_, stored, err = r.Checkpoint(ctx, a)
	require.NoError(t, err)
	assert.True(t, stored)
}

func TestCrashedActor(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	a := ref("abc-1")
	start(t, r, actors.StartRequest{Actor: a, Image: image})
	_, _, err := r.Checkpoint(ctx, a)
	require.NoError(t, err)
	srv.CompleteUploads()
	gen, stored, err := r.Checkpoint(ctx, a)
	require.NoError(t, err)
	require.True(t, stored)
	start(t, r, actors.StartRequest{Actor: a})
	require.NoError(t, srv.Crash(atespace, "abc-1", "OOMKilled"))

	st, err := r.Status(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, actors.StateCrashed, st.State)
	assert.Equal(t, "OOMKilled", st.Reason)
	_, err = r.Start(ctx, actors.StartRequest{Actor: a})
	require.ErrorIs(t, err, actors.ErrCrashed)
	require.ErrorIs(t, r.Suspend(ctx, a), actors.ErrCrashed)
	_, _, err = r.Checkpoint(ctx, a)
	require.ErrorIs(t, err, actors.ErrCrashed)

	require.NoError(t, r.Revert(ctx, actors.RevertRequest{Actor: a, Generation: gen}))
	st, err = r.Status(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, actors.StateSuspended, st.State)
	assert.Empty(t, st.Reason)
}

func TestRevertFinishesInterruptedRevert(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	a := ref("abc-1")
	start(t, r, actors.StartRequest{Actor: a, Image: image})
	require.NoError(t, srv.SetState(atespace, "abc-1", ateapi.ActorState_ACTOR_STATE_REVERTING))
	require.NoError(t, r.Revert(ctx, actors.RevertRequest{Actor: a, Generation: 99}))
	assert.Equal(t, ateapi.ActorState_ACTOR_STATE_SUSPENDED, srv.Actor(atespace, "abc-1").GetStatus().GetState())
}

func TestStatusAndCallsOnMissingActor(t *testing.T) {
	r, _ := newTestRuntime(t, testConfig())
	ctx := t.Context()
	a := ref("abc-missing")
	_, err := r.Status(ctx, a)
	require.ErrorIs(t, err, actors.ErrNotFound)
	require.ErrorIs(t, r.Suspend(ctx, a), actors.ErrNotFound)
	_, _, err = r.Checkpoint(ctx, a)
	require.ErrorIs(t, err, actors.ErrNotFound)
	require.ErrorIs(t, r.Revert(ctx, actors.RevertRequest{Actor: a, Generation: 1}), actors.ErrNotFound)
}

// TestRecordedAtespace checks that a call naming the atespace recorded for
// an actor is refused once the namespace is mapped elsewhere, and makes no
// Substrate call.
func TestRecordedAtespace(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	start(t, r, actors.StartRequest{Actor: ref("abc-1"), Image: image})
	before := len(srv.Calls())
	moved := actors.ActorRef{Namespace: namespace, Scope: "old-team-a", Name: "abc-1"}
	require.ErrorIs(t, r.Delete(ctx, moved), actors.ErrAtespaceChanged)
	_, err := r.Status(ctx, moved)
	require.ErrorIs(t, err, actors.ErrAtespaceChanged)
	assert.Len(t, srv.Calls(), before)
	assert.Contains(t, srv.Actors(atespace), "abc-1")

	same := actors.ActorRef{Namespace: namespace, Scope: atespace, Name: "abc-1"}
	require.NoError(t, r.Delete(ctx, same))
	assert.NotContains(t, srv.Actors(atespace), "abc-1")
}

func TestAgent(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	info, err := r.Agent(ctx, namespace)
	require.NoError(t, err)
	assert.Equal(t, actors.AgentInfo{
		Scope:                       atespace,
		IssuerURL:                   "https://idp.ate-system.svc",
		IssuerTrustBundleSignerName: "servicedns.podcert.ate.dev/identity",
		AudiencePrefix:              "argo-agent:",
		ClusterDomain:               "cluster.local",
	}, info)
	assert.Empty(t, srv.Calls(), "the configuration alone answers")

	_, err = r.Agent(ctx, "other")
	require.ErrorIs(t, err, actors.ErrAtespaceNotFound)
}

func TestToken(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("one\n"), 0o600))
	r, srv := newTestRuntime(t, testConfig(), grpc.WithPerRPCCredentials(tokenCredentials{file: tokenFile, insecure: true}))
	ctx := t.Context()
	srv.RequireToken("one")
	_, err := r.Status(ctx, ref("abc-1"))
	require.ErrorIs(t, err, actors.ErrNotFound)

	// The file is read for every call, so a rotated token is used.
	srv.RequireToken("two")
	require.NoError(t, os.WriteFile(tokenFile, []byte("two"), 0o600))
	_, err = r.Status(ctx, ref("abc-1"))
	require.ErrorIs(t, err, actors.ErrNotFound)

	srv.RequireToken("three")
	_, err = r.Status(ctx, ref("abc-1"))
	assert.Equal(t, codes.Unauthenticated, status.Code(err))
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

	cfg.Substrate.CAFile = writeCA(t)
	r, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, r.Close())
}

func writeCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test CA"},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	file := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	return file
}

func TestForkTagName(t *testing.T) {
	assert.Equal(t, "abc-1-fork", forkTagName("abc-1"))
	long := strings.Repeat("a", 60)
	name := forkTagName(long)
	assert.LessOrEqual(t, len(name), maxNameLength)
	assert.NotEqual(t, name, forkTagName(strings.Repeat("a", 61)))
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

// A source whose snapshot is still being uploaded, after an asynchronous
// suspend outside Argo, is forked at once: CreateTag uploads the snapshot.
func TestForkFromSourceWithUnstoredSnapshot(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	ctx := t.Context()
	start(t, r, actors.StartRequest{Actor: ref("abc-src"), Image: image})
	_, err := srv.SuspendActor(ctx, &ateapi.SuspendActorRequest{
		Actor:   &ateapi.ObjectRef{Atespace: atespace, Name: "abc-src"},
		Options: &ateapi.SuspendOptions{Mode: ateapi.DurabilityMode_DURABILITY_MODE_ASYNCHRONOUS},
	})
	require.NoError(t, err)
	start(t, r, actors.StartRequest{Actor: ref("abc-fork"), ForkFrom: "abc-src"})
	assert.Equal(t, 1, count(srv.Calls(), "CreateTag"))
}

// A prepared actor is created, from its image or by forking, and left
// suspended: only a Start without Prepare resumes it.
func TestStartPrepare(t *testing.T) {
	r, srv := newTestRuntime(t, testConfig())
	srv.SetGoldenDelay(1)
	req := actors.StartRequest{Actor: ref("abc-1"), Image: image, Egress: []actors.EgressRule{agentRule()}, Prepare: true}
	res, err := r.Start(t.Context(), req)
	require.NoError(t, err)
	assert.False(t, res.Ready, "the template's first snapshot is being built")
	res = start(t, r, req)
	assert.True(t, res.Ready)
	a := srv.Actor(atespace, "abc-1")
	require.NotNil(t, a)
	assert.Equal(t, ateapi.ActorState_ACTOR_STATE_SUSPENDED, a.GetStatus().GetState())
	assert.Zero(t, count(srv.Calls(), "ResumeActor"))
	assert.Nil(t, srv.EgressPolicy(atespace, "abc-1"), "written before the first resume")
	start(t, r, req)
	assert.Equal(t, 1, count(srv.Calls(), "CreateActor"), "preparing again creates nothing")

	req.Prepare = false
	start(t, r, req)
	assert.Equal(t, ateapi.ActorState_ACTOR_STATE_RUNNING, srv.Actor(atespace, "abc-1").GetStatus().GetState())
	assert.Equal(t, 1, count(srv.Calls(), "ResumeActor"))
	assert.NotNil(t, srv.EgressPolicy(atespace, "abc-1"))

	require.NoError(t, r.Suspend(t.Context(), ref("abc-1")))
	start(t, r, actors.StartRequest{Actor: ref("abc-fork"), ForkFrom: "abc-1", Prepare: true})
	fork := srv.Actor(atespace, "abc-fork")
	require.NotNil(t, fork)
	assert.Equal(t, ateapi.ActorState_ACTOR_STATE_SUSPENDED, fork.GetStatus().GetState())
	assert.Equal(t, "abc-fork-fork", fork.GetSourceTag().GetName())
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
		name := method[strings.LastIndex(method, "/")+1:]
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
	actorRef := &ateapi.ObjectRef{Atespace: atespace, Name: "abc-1"}
	a := ref("abc-1")

	t.Run("suspend", func(t *testing.T) {
		h := &hooks{}
		r, srv := newTestRuntime(t, testConfig(), h.option())
		start(t, r, actors.StartRequest{Actor: a, Image: image})
		h.set("SuspendActor", func() { require.NoError(t, srv.SetState(atespace, "abc-1", ateapi.ActorState_ACTOR_STATE_RUNNING)) })
		err := r.Suspend(t.Context(), a)
		require.ErrorContains(t, err, "is not at version")
		assert.True(t, actors.IsTransient(err))
		assert.Equal(t, ateapi.ActorState_ACTOR_STATE_RUNNING, srv.Actor(atespace, "abc-1").GetStatus().GetState())
		require.NoError(t, r.Suspend(t.Context(), a))
		assert.Equal(t, ateapi.ActorState_ACTOR_STATE_SUSPENDED, srv.Actor(atespace, "abc-1").GetStatus().GetState())
	})

	t.Run("resume", func(t *testing.T) {
		h := &hooks{}
		r, srv := newTestRuntime(t, testConfig(), h.option())
		h.set("ResumeActor", func() { require.NoError(t, srv.SetState(atespace, "abc-1", ateapi.ActorState_ACTOR_STATE_SUSPENDED)) })
		_, err := r.Start(t.Context(), actors.StartRequest{Actor: a, Image: image})
		require.ErrorContains(t, err, "is not at version")
		assert.True(t, actors.IsTransient(err))
		assert.Equal(t, ateapi.ActorState_ACTOR_STATE_SUSPENDED, srv.Actor(atespace, "abc-1").GetStatus().GetState())
		start(t, r, actors.StartRequest{Actor: a, Image: image})
	})

	t.Run("resume of an actor created again", func(t *testing.T) {
		h := &hooks{}
		r, srv := newTestRuntime(t, testConfig(), h.option())
		start(t, r, actors.StartRequest{Actor: a, Image: image})
		require.NoError(t, r.Suspend(t.Context(), a))
		old := srv.Actor(atespace, "abc-1")
		h.set("ResumeActor", func() {
			_, err := srv.DeleteActor(t.Context(), &ateapi.DeleteActorRequest{Actor: actorRef})
			require.NoError(t, err)
			_, err = srv.CreateActor(t.Context(), &ateapi.CreateActorRequest{Actor: &ateapi.Actor{
				Metadata:      &ateapi.ResourceMetadata{Atespace: atespace, Name: "abc-1"},
				ActorTemplate: old.GetActorTemplate(),
			}})
			require.NoError(t, err)
		})
		_, err := r.Start(t.Context(), actors.StartRequest{Actor: a})
		require.ErrorContains(t, err, "does not have uid "+old.GetMetadata().GetUid())
		assert.True(t, actors.IsTransient(err))
		assert.Equal(t, ateapi.ActorState_ACTOR_STATE_SUSPENDED, srv.Actor(atespace, "abc-1").GetStatus().GetState(), "the new actor is not resumed")
	})

	t.Run("revert", func(t *testing.T) {
		h := &hooks{}
		r, srv := newTestRuntime(t, testConfig(), h.option())
		ctx := t.Context()
		start(t, r, actors.StartRequest{Actor: a, Image: image})
		gen, stored, err := r.Checkpoint(ctx, a)
		require.NoError(t, err)
		require.True(t, stored)
		start(t, r, actors.StartRequest{Actor: a})
		// A suspend lands between Revert's check of the checkpoint and its
		// call: unguarded, the call would revert to that suspend's snapshot.
		h.set("RevertActor", func() {
			_, suspendErr := srv.SuspendActor(ctx, &ateapi.SuspendActorRequest{Actor: actorRef, Options: syncSuspend})
			require.NoError(t, suspendErr)
		})
		err = r.Revert(ctx, actors.RevertRequest{Actor: a, Generation: gen})
		require.ErrorContains(t, err, "is not at version")
		assert.True(t, actors.IsTransient(err))
		assert.Equal(t, int32(gen+1), latestSnapshot(srv.Actor(atespace, "abc-1")).GetGeneration(), "not reverted")
		err = r.Revert(ctx, actors.RevertRequest{Actor: a, Generation: gen})
		require.ErrorIs(t, err, actors.ErrGenerationMismatch)
	})
}

func TestStartActorLargerThanWorkers(t *testing.T) {
	cfg := testConfig()
	cfg.Substrate.WorkerSelector = map[string]string{"workload": "argo"}
	r, srv := newTestRuntime(t, cfg)
	a := ref("abc-1")
	req := actors.StartRequest{Actor: a, Image: image, Resources: actors.Resources{CPU: resource.MustParse("2"), Memory: resource.MustParse("4Gi")}}
	srv.SetActorTooLarge(true)
	_, err := r.Start(t.Context(), req)
	require.EqualError(t, err, "actor team-a/abc-1, of 2 CPU and 4Gi memory, cannot be resumed on workers labelled workload=argo: the actor is larger than every eligible worker")
	assert.False(t, actors.IsTransient(err), "the step fails at once")
	assert.Equal(t, ateapi.ActorState_ACTOR_STATE_SUSPENDED, srv.Actor(atespace, "abc-1").GetStatus().GetState())

	srv.SetActorTooLarge(false)
	start(t, r, req)

	// A refusal because another call is changing the actor is retried.
	h := &hooks{}
	r, srv = newTestRuntime(t, cfg, h.option())
	h.set("ResumeActor", func() { require.NoError(t, srv.SetState(atespace, "abc-1", ateapi.ActorState_ACTOR_STATE_REVERTING)) })
	srv.FailNext("ResumeActor", status.Error(codes.FailedPrecondition, "AssignWorker prerequisite not met"))
	_, err = r.Start(t.Context(), req)
	require.Error(t, err)
	assert.True(t, actors.IsTransient(err))
	assert.NotContains(t, err.Error(), "cannot be resumed")
}

// TestAdminEgressCredentialURIOfLongestNames checks that the credential URI
// of the longest namespace, Secret name and key that Kubernetes allows,
// with dots in the key, is one Agent Substrate accepts.
func TestAdminEgressCredentialURIOfLongestNames(t *testing.T) {
	ns := strings.Repeat("n", 63)
	label := strings.Repeat("s", 63)
	name := label + "." + label + "." + label + "." + strings.Repeat("s", 61)
	key := ".dockerconfigjson" + strings.Repeat("a..b", 59)
	require.Len(t, name, 253)
	require.Len(t, key, 253)
	cfg := testConfig()
	cfg.Substrate.Atespaces[ns] = atespace
	cfg.Substrate.Egress = []config.SubstrateEgressRule{{Host: "llm.example.com", Credential: &config.SubstrateEgressCredential{
		SecretKeyRef: config.SubstrateSecretKeyRef{Name: name, Key: key},
	}}}
	r, srv := newTestRuntime(t, cfg)
	start(t, r, actors.StartRequest{Actor: actors.ActorRef{Namespace: ns, Name: "abc-1"}, Image: image})
	rules := srv.EgressPolicy(atespace, "abc-1").GetRules()
	require.Len(t, rules, 1)
	assert.Equal(t, "ate-secret://k8s.io/default/"+ns+"/"+name+"/"+key, rules[0].GetHttps().GetEffects().GetReplaceHeaders()[0].GetCredentialUri())
}
