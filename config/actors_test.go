package config

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

const actorsDigest = "@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

const actorsYAML = `
substrate:
  address: api.ate-system.svc:443
  caFile: /var/run/ate/trust-bundle.pem
  tokenFile: /var/run/secrets/ate/token
  issuer:
    url: https://idp.ate-system.svc
    trustBundle:
      signerName: servicedns.podcert.ate.dev/identity
  executorImage: quay.io/argoproj/argoexec:v4.2.0` + actorsDigest + `
  callTimeout: 5s
  atespaces:
    team-a: team-a-2026
  egress:
  - host: llm-gateway.example.com
    credential:
      prefix: "Bearer "
      secretKeyRef:
        name: llm-token
        key: token
  - host: registry.example.com
  - host: api.anthropic.com
    credential:
      header: x-api-key
      secretKeyRef:
        name: anthropic
        key: api-key
limits:
  default:
    cpu: "1"
  max:
    cpu: "4"
    memory: 8Gi
  namespaces:
    team-a:
      max:
        memory: 16Gi
signedURLLifetime: 2h
`

func parseActors(t *testing.T, yaml string) (*ActorsConfig, error) {
	t.Helper()
	c := &Config{}
	err := parseConfigMap(&apiv1.ConfigMap{Data: map[string]string{"actors": yaml}}, c)
	return c.Actors, err
}

func TestActorsConfig(t *testing.T) {
	c, err := parseActors(t, actorsYAML)
	require.NoError(t, err)
	require.NoError(t, c.Validate())
	s := c.Substrate
	assert.Equal(t, "cluster.local", s.GetClusterDomain())
	assert.Equal(t, 5*time.Second, s.GetCallTimeout())
	assert.Equal(t, map[string]string{"team-a": "team-a-2026"}, s.Atespaces)
	assert.Equal(t, 2*time.Hour, c.GetSignedURLLifetime())
	assert.Equal(t, []SubstrateEgressRule{
		{Host: "llm-gateway.example.com", Credential: &SubstrateEgressCredential{Prefix: "Bearer ", SecretKeyRef: SubstrateSecretKeyRef{Name: "llm-token", Key: "token"}}},
		{Host: "registry.example.com"},
		{Host: "api.anthropic.com", Credential: &SubstrateEgressCredential{Header: "x-api-key", SecretKeyRef: SubstrateSecretKeyRef{Name: "anthropic", Key: "api-key"}}},
	}, s.Egress)
	assert.Equal(t, "Authorization", s.Egress[0].Credential.GetHeader(), "the default header")
	assert.Equal(t, "x-api-key", s.Egress[2].Credential.GetHeader())

	teamA := c.Limits.For("team-a")
	assert.Equal(t, "1", teamA.Default.CPU.String())
	assert.Equal(t, "1Gi", teamA.Default.Memory.String(), "built-in default")
	assert.Equal(t, "4", teamA.Max.CPU.String())
	assert.Equal(t, "16Gi", teamA.Max.Memory.String(), "the namespace overrides the max")
	other := c.Limits.For("other")
	assert.Equal(t, "8Gi", other.Max.Memory.String())

	var nilConfig *ActorsConfig
	require.NoError(t, nilConfig.Validate())
	assert.Equal(t, 6*time.Hour, nilConfig.GetSignedURLLifetime())
	assert.Equal(t, 10*time.Second, (&SubstrateConfig{}).GetCallTimeout(), "default call timeout")
	empty := ActorLimits{}.For("x")
	assert.Equal(t, "1", empty.Default.CPU.String())
	assert.Nil(t, empty.Max.CPU)
}

func TestActorsConfigIsParsedStrictly(t *testing.T) {
	for _, key := range []string{"signedURLLifetime: 6h"} {
		_, err := parseActors(t, "substrate:\n  "+key+"\n")
		require.Error(t, err, key)
	}
	// The egress extensions are not implemented yet.
	for _, rule := range []string{
		"{host: a.example.com, port: 8443}",
		"{host: a.example.com, scheme: http}",
		"{host: a.example.com, namespaces: [team-a]}",
		"{host: a.example.com, credential: {credentialUri: ate-secret://k8s.io/default/a/b/c}}",
		"{host: a.example.com, credential: {actorJwt: {audience: a.example.com}}}",
		// The shape before the credential block.
		"{host: a.example.com, header: {name: Authorization, secretKeyRef: {name: a, key: b}}}",
	} {
		_, err := parseActors(t, "substrate:\n  egress:\n  - "+rule+"\n")
		require.ErrorContains(t, err, "unknown field", rule)
	}
	_, err := parseActors(t, "limits:\n  default:\n    maxActorCPU: 4\n")
	require.ErrorContains(t, err, `unknown field "maxActorCPU"`)
}

func TestActorsConfigValidate(t *testing.T) {
	valid := func() *ActorsConfig {
		c, err := parseActors(t, actorsYAML)
		require.NoError(t, err)
		return c
	}
	for _, tc := range []struct {
		name   string
		change func(*ActorsConfig)
		err    string
	}{
		{"no substrate", func(c *ActorsConfig) { c.Substrate = nil }, "actors.substrate is required"},
		{"no address", func(c *ActorsConfig) { c.Substrate.Address = "" }, "actors.substrate.address is required"},
		{"address without port", func(c *ActorsConfig) { c.Substrate.Address = "api" }, "actors.substrate.address must be host:port: address api: missing port in address"},
		{"no CA", func(c *ActorsConfig) { c.Substrate.CAFile = "" }, "actors.substrate.caFile is required"},
		{"no token", func(c *ActorsConfig) { c.Substrate.TokenFile = "" }, "actors.substrate.tokenFile is required"},
		{"no issuer", func(c *ActorsConfig) { c.Substrate.Issuer.URL = "" }, "actors.substrate.issuer.url is required"},
		{"http issuer", func(c *ActorsConfig) { c.Substrate.Issuer.URL = "http://x" }, `actors.substrate.issuer.url must be an https URL, got "http://x"`},
		{"no signer", func(c *ActorsConfig) { c.Substrate.Issuer.TrustBundle.SignerName = "" }, "actors.substrate.issuer.trustBundle.signerName is required"},
		{"no executor", func(c *ActorsConfig) { c.Substrate.ExecutorImage = "" }, "actors.substrate.executorImage is required"},
		{"executor by tag", func(c *ActorsConfig) { c.Substrate.ExecutorImage = "quay.io/argoproj/argoexec:v4.2.0" }, `actors.substrate.executorImage: image "quay.io/argoproj/argoexec:v4.2.0" must be pinned by digest`},
		{"zero call timeout", func(c *ActorsConfig) { c.Substrate.CallTimeout = &metav1.Duration{} }, "actors.substrate.callTimeout must be more than 0s and at most 1m0s, got 0s"},
		{"negative call timeout", func(c *ActorsConfig) { c.Substrate.CallTimeout = &metav1.Duration{Duration: -time.Second} }, "actors.substrate.callTimeout must be more than 0s and at most 1m0s, got -1s"},
		{"long call timeout", func(c *ActorsConfig) { c.Substrate.CallTimeout = &metav1.Duration{Duration: 2 * time.Minute} }, "actors.substrate.callTimeout must be more than 0s and at most 1m0s, got 2m0s"},
		{"cluster domain", func(c *ActorsConfig) { c.Substrate.ClusterDomain = "Cluster_Local" }, "actors.substrate.clusterDomain"},
		{"no atespace", func(c *ActorsConfig) { c.Substrate.Atespaces["team-b"] = "" }, "actors.substrate.atespaces.team-b is required"},
		{"bad atespace", func(c *ActorsConfig) { c.Substrate.Atespaces["team-b"] = "Team_B" }, "actors.substrate.atespaces.team-b: "},
		{"no wildcard atespace", func(c *ActorsConfig) { c.Substrate.Atespaces["*"] = "" }, `actors.substrate.atespaces["*"] is required`},
		{"bad wildcard atespace", func(c *ActorsConfig) { c.Substrate.Atespaces["*"] = "Argo-{{namespace}}" }, `actors.substrate.atespaces["*"]: `},
		{"unknown variable", func(c *ActorsConfig) { c.Substrate.Atespaces["*"] = "{{workflow.name}}" }, `actors.substrate.atespaces["*"]: "{{workflow.name}}": {{namespace}} is the only variable an atespace may use`},
		{"templated atespace too long", func(c *ActorsConfig) { c.Substrate.Atespaces["team-b"] = strings.Repeat("a", 63) + "{{namespace}}" }, "actors.substrate.atespaces.team-b: must be no more than 63 characters"},
		{"egress host in the cluster domain", func(c *ActorsConfig) {
			c.Substrate.Egress = []SubstrateEgressRule{{Host: "minio.argo.svc.cluster.local"}}
		}, `actors.substrate.egress[0].host: "minio.argo.svc.cluster.local" is in the cluster domain svc.cluster.local`},
		{"egress host in a custom cluster domain", func(c *ActorsConfig) {
			c.Substrate.ClusterDomain = "example.internal"
			c.Substrate.Egress = []SubstrateEgressRule{{Host: "x.svc.example.internal"}}
		}, `is in the cluster domain svc.example.internal`},
		{"bad namespace", func(c *ActorsConfig) { c.Substrate.Atespaces["Team"] = "b" }, `actors.substrate.atespaces: "Team" is not a namespace name`},
		{"worker selector key", func(c *ActorsConfig) { c.Substrate.WorkerSelector = map[string]string{"bad key": "x"} }, `actors.substrate.workerSelector: "bad key" is not a label key`},
		{"worker selector value", func(c *ActorsConfig) { c.Substrate.WorkerSelector = map[string]string{"pool": "a b"} }, `actors.substrate.workerSelector.pool: "a b" is not a label value`},
		{"worker selector too long", func(c *ActorsConfig) {
			c.Substrate.WorkerSelector = map[string]string{}
			for i := range 11 {
				c.Substrate.WorkerSelector[fmt.Sprintf("k%d", i)] = "v"
			}
		}, "actors.substrate.workerSelector: at most 10 labels, got 11"},
		{"worker pool name", func(c *ActorsConfig) {
			c.Substrate.WorkerPools = map[string]SubstrateWorkerPool{"GPU": {WorkerSelector: map[string]string{"gpu": "true"}}}
		}, `actors.substrate.workerPools: "GPU" is not a valid worker pool name`},
		{"worker pool without selector", func(c *ActorsConfig) {
			c.Substrate.WorkerPools = map[string]SubstrateWorkerPool{"gpu": {}}
		}, "actors.substrate.workerPools.gpu.workerSelector is required"},
		{"worker pool namespace", func(c *ActorsConfig) {
			c.Substrate.WorkerPools = map[string]SubstrateWorkerPool{"gpu": {WorkerSelector: map[string]string{"gpu": "true"}, Namespaces: []string{"Team"}}}
		}, `actors.substrate.workerPools.gpu.namespaces: "Team" is not a namespace name`},
		{"namespace worker selector", func(c *ActorsConfig) {
			c.Substrate.Namespaces = map[string]SubstrateNamespace{"team-a": {WorkerSelector: map[string]string{"pool": "a b"}}}
		}, `actors.substrate.namespaces.team-a.workerSelector.pool: "a b" is not a label value`},
		{"zero max", func(c *ActorsConfig) { c.Limits.Max.CPU = new(resource.MustParse("0")) }, "actors.limits.max.cpu must be positive, got 0"},
		{"zero default", func(c *ActorsConfig) { c.Limits.Default.Memory = new(resource.MustParse("0")) }, "actors.limits.default.memory must be positive, got 0"},
		{"zero namespace max", func(c *ActorsConfig) {
			c.Limits.Namespaces["team-a"] = ActorNamespaceLimits{Max: ActorSize{CPU: new(resource.MustParse("0"))}}
		}, "actors.limits.namespaces.team-a.max.cpu must be positive, got 0"},
		{"default above max", func(c *ActorsConfig) { c.Limits.Default.CPU = new(resource.MustParse("8")) }, "actors.limits: the default cpu (8) must not exceed the max cpu (4)"},
		{"default above a namespace's max", func(c *ActorsConfig) {
			c.Limits.Namespaces["team-a"] = ActorNamespaceLimits{Max: ActorSize{Memory: new(resource.MustParse("512Mi"))}}
		}, "actors.limits.namespaces.team-a: the default memory (1Gi) must not exceed the max memory (512Mi)"},
		{"built-in default above max", func(c *ActorsConfig) {
			c.Limits = ActorLimits{Max: ActorSize{Memory: new(resource.MustParse("512Mi"))}}
		}, "actors.limits: the default memory (1Gi) must not exceed the max memory (512Mi)"},
		{"egress without host", func(c *ActorsConfig) { c.Substrate.Egress = []SubstrateEgressRule{{}} }, "actors.substrate.egress[0].host is required"},
		{"egress host not lowercase", func(c *ActorsConfig) { c.Substrate.Egress[1].Host = "Registry.example.com" }, `actors.substrate.egress[1].host: "Registry.example.com" must be a lowercase DNS name`},
		{"egress host twice", func(c *ActorsConfig) { c.Substrate.Egress[1].Host = c.Substrate.Egress[0].Host }, `actors.substrate.egress[1].host: "llm-gateway.example.com" is listed twice`},
		{"egress credential without secret", func(c *ActorsConfig) { c.Substrate.Egress[0].Credential.SecretKeyRef = SubstrateSecretKeyRef{} }, "actors.substrate.egress[0].credential.secretKeyRef.name and key are required"},
		{"egress credential optional", func(c *ActorsConfig) { c.Substrate.Egress[2].Credential.SecretKeyRef.Optional = new(true) }, "actors.substrate.egress[2].credential.secretKeyRef.optional: true is not supported"},
		{"short URL lifetime", func(c *ActorsConfig) { c.SignedURLLifetime.Duration = time.Second }, "actors.signedURLLifetime must be between 1m0s and 168h0m0s, got 1s"},
		{"long URL lifetime", func(c *ActorsConfig) { c.SignedURLLifetime.Duration = 8 * 24 * time.Hour }, "actors.signedURLLifetime must be between 1m0s and 168h0m0s, got 192h0m0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := valid()
			tc.change(c)
			require.ErrorContains(t, c.Validate(), tc.err)
		})
	}
}

// TestActorsConfigSample checks that the documented sample of the actors key
// parses, and is valid once its executor image has a digest.
func TestActorsConfigSample(t *testing.T) {
	data, err := os.ReadFile("../docs/workflow-controller-configmap.yaml")
	require.NoError(t, err)
	var cm apiv1.ConfigMap
	require.NoError(t, yaml.Unmarshal(data, &cm))
	require.NotEmpty(t, cm.Data["actors"])
	c, err := parseActors(t, cm.Data["actors"])
	require.NoError(t, err)
	require.NotNil(t, c.Substrate)
	c.Substrate.ExecutorImage = "quay.io/argoproj/argoexec:v4.2.0" + actorsDigest
	require.NoError(t, c.Validate())
}

func TestActorsConfigOptionalFalse(t *testing.T) {
	c, err := parseActors(t, actorsYAML)
	require.NoError(t, err)
	c.Substrate.Egress[0].Credential.SecretKeyRef.Optional = new(false)
	require.NoError(t, c.Validate())
}

// TestActorsConfigExecutorImage checks that the executor image defaults to
// the workflow controller's, which must then be pinned by digest too.
func TestActorsConfigExecutorImage(t *testing.T) {
	const controllerImage = "quay.io/argoproj/argoexec:v4.2.1" + actorsDigest
	unset := func() *ActorsConfig {
		c, err := parseActors(t, actorsYAML)
		require.NoError(t, err)
		c.Substrate.ExecutorImage = ""
		return c
	}
	t.Run("set", func(t *testing.T) {
		c, err := parseActors(t, actorsYAML)
		require.NoError(t, err)
		got := c.WithExecutorImage(controllerImage)
		assert.Equal(t, "quay.io/argoproj/argoexec:v4.2.0"+actorsDigest, got.Substrate.ExecutorImage, "the configured image wins")
		require.NoError(t, got.Validate())
	})
	t.Run("defaulted", func(t *testing.T) {
		c := unset()
		got := c.WithExecutorImage(controllerImage)
		assert.Equal(t, controllerImage, got.Substrate.ExecutorImage)
		assert.Empty(t, c.Substrate.ExecutorImage, "the configuration itself is not changed")
		require.NoError(t, got.Validate())
	})
	t.Run("defaulted without a digest", func(t *testing.T) {
		err := unset().WithExecutorImage("quay.io/argoproj/argoexec:latest").Validate()
		require.ErrorContains(t, err, `actors.substrate.executorImage is not set, so actors use the workflow controller's executor image, which must then be pinned by digest: image "quay.io/argoproj/argoexec:latest" must be pinned by digest`)
	})
	t.Run("no substrate", func(t *testing.T) {
		var nilConfig *ActorsConfig
		assert.Nil(t, nilConfig.WithExecutorImage(controllerImage))
		c := &ActorsConfig{}
		assert.Same(t, c, c.WithExecutorImage(controllerImage))
	})
}

func TestCheckImageDigest(t *testing.T) {
	require.NoError(t, CheckImageDigest("python"+actorsDigest))
	require.NoError(t, CheckImageDigest("ghcr.io/org/app:v1"+actorsDigest))
	require.Error(t, CheckImageDigest("python:3.13"))
	require.Error(t, CheckImageDigest("python@sha256:abc"))
}

func TestSubstrateConfigHasEgressRule(t *testing.T) {
	c := &SubstrateConfig{Egress: []SubstrateEgressRule{{Host: "minio.example.com"}}}
	assert.True(t, c.HasEgressRule("minio.example.com", 443))
	assert.True(t, c.HasEgressRule("MinIO.Example.com", 443), "hosts compare case-insensitively")
	assert.False(t, c.HasEgressRule("minio.example.com", 9000), "admin rules are for port 443 only")
	assert.False(t, c.HasEgressRule("other.example.com", 443))
	var none *SubstrateConfig
	assert.False(t, none.HasEgressRule("minio.example.com", 443))
}

func TestActorLimitsSize(t *testing.T) {
	limits := ActorLimits{Default: ActorSize{Memory: new(resource.MustParse("2Gi"))}}
	cpu, memory := limits.Size("argo", resource.Quantity{}, resource.Quantity{})
	assert.Equal(t, "1", cpu.String(), "the built-in default")
	assert.Equal(t, "2Gi", memory.String(), "the configured default")
	cpu, memory = limits.Size("argo", resource.MustParse("500m"), resource.MustParse("4Gi"))
	assert.Equal(t, "500m", cpu.String())
	assert.Equal(t, "4Gi", memory.String())
}

func TestSubstrateConfigWorkerSelectorFor(t *testing.T) {
	c := &SubstrateConfig{
		WorkerSelector: map[string]string{"workload": "argo"},
		Namespaces:     map[string]SubstrateNamespace{"team-a": {WorkerSelector: map[string]string{"team": "a"}}, "team-c": {}},
		WorkerPools: map[string]SubstrateWorkerPool{
			"large": {WorkerSelector: map[string]string{"size": "large"}},
			"gpu":   {WorkerSelector: map[string]string{"gpu": "true"}, Namespaces: []string{"team-a"}},
		},
	}
	for _, tc := range []struct {
		namespace, pool string
		want            map[string]string
		err             string
	}{
		{"team-b", "", map[string]string{"workload": "argo"}, ""},
		{"team-a", "", map[string]string{"team": "a"}, ""},
		{"team-c", "", map[string]string{"workload": "argo"}, ""},
		{"team-b", "large", map[string]string{"size": "large"}, ""},
		{"team-a", "gpu", map[string]string{"gpu": "true"}, ""},
		{"team-b", "gpu", nil, `namespace "team-b" may not use worker pool "gpu"; namespace "team-b" may use large`},
		{"team-a", "huge", nil, `worker pool "huge" is not in actors.substrate.workerPools; namespace "team-a" may use gpu, large`},
	} {
		got, err := c.WorkerSelectorFor(tc.namespace, tc.pool)
		if tc.err != "" {
			require.EqualError(t, err, tc.err)
			continue
		}
		require.NoError(t, err)
		assert.Equal(t, tc.want, got, "%s %s", tc.namespace, tc.pool)
	}
	assert.Equal(t, []string{"gpu", "large"}, c.WorkerPoolsFor("team-a"))
	assert.Equal(t, []string{"large"}, c.WorkerPoolsFor("team-b"))

	none := &SubstrateConfig{}
	got, err := none.WorkerSelectorFor("team-a", "")
	require.NoError(t, err)
	assert.Nil(t, got, "any worker pool")
	_, err = none.WorkerSelectorFor("team-a", "gpu")
	require.EqualError(t, err, `worker pool "gpu" is not in actors.substrate.workerPools; namespace "team-a" may use no named worker pool`)
}

func TestSubstrateConfigAtespaceFor(t *testing.T) {
	for _, tc := range []struct {
		name      string
		atespaces map[string]string
		namespace string
		want      string
		err       string
	}{
		{"unset maps each namespace to its own name", nil, "team-a", "team-a", ""},
		{"explicit", map[string]string{"team-a": "argo-a"}, "team-a", "argo-a", ""},
		{"not mapped", map[string]string{"team-a": "argo-a"}, "team-b", "", `namespace "team-b" is not in actors.substrate.atespaces: namespace not mapped to an atespace`},
		{"wildcard", map[string]string{"*": "shared"}, "team-b", "shared", ""},
		{"templated wildcard", map[string]string{"*": "argo-{{namespace}}"}, "team-b", "argo-team-b", ""},
		{"explicit wins over the wildcard", map[string]string{"*": "argo-{{namespace}}", "team-a": "team-a-2026"}, "team-a", "team-a-2026", ""},
		{"templated explicit", map[string]string{"team-a": "{{namespace}}-2026"}, "team-a", "team-a-2026", ""},
		{"too long once templated", map[string]string{"*": "argo-actors-{{namespace}}"}, strings.Repeat("n", 60), "", `actors.substrate.atespaces maps namespace "` + strings.Repeat("n", 60) + `" to "argo-actors-` + strings.Repeat("n", 60) + `", which is not a valid atespace name: must be no more than 63 characters`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &SubstrateConfig{Atespaces: tc.atespaces}
			got, err := c.AtespaceFor(tc.namespace)
			if tc.err != "" {
				require.EqualError(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
	assert.True(t, (&SubstrateConfig{}).MapsAnyNamespace())
	assert.True(t, (&SubstrateConfig{Atespaces: map[string]string{"*": "x"}}).MapsAnyNamespace())
	assert.False(t, (&SubstrateConfig{Atespaces: map[string]string{"team-a": "x"}}).MapsAnyNamespace())
	_, err := (&SubstrateConfig{Atespaces: map[string]string{"team-a": "x"}}).AtespaceFor("team-b")
	assert.ErrorIs(t, err, ErrNamespaceNotMapped)
}
