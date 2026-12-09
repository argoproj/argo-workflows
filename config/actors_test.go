package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
limits:
  default:
    cpu: "1"
  max:
    cpu: "4"
    memory: 8Gi
  namespaces:
    team-a:
      defaultMemory: 2Gi
crashPollInterval: 5s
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
	assert.Equal(t, 5*time.Second, c.GetCrashPollInterval())

	teamA := c.Limits.For("team-a")
	assert.Equal(t, "1", teamA.Default.CPU.String())
	assert.Equal(t, "1Gi", teamA.Default.Memory.String(), "built-in default")
	assert.Equal(t, "4", teamA.Max.CPU.String())
	assert.Equal(t, "16Gi", teamA.Max.Memory.String(), "the namespace overrides the max")
	other := c.Limits.For("other")
	assert.Equal(t, "8Gi", other.Max.Memory.String())

	var nilConfig *ActorsConfig
	require.NoError(t, nilConfig.Validate())
	assert.Equal(t, 10*time.Second, nilConfig.GetCrashPollInterval())
	assert.Equal(t, 10*time.Second, (&SubstrateConfig{}).GetCallTimeout(), "default call timeout")
	empty := ActorLimits{}.For("x")
	assert.Equal(t, "1", empty.Default.CPU.String())
	assert.Nil(t, empty.Max.CPU)
}

func TestActorsConfigIsParsedStrictly(t *testing.T) {
	for _, key := range []string{"egress: []", "signedURLLifetime: 6h"} {
		_, err := parseActors(t, "substrate:\n  "+key+"\n")
		require.Error(t, err, key)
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
		{"wildcard namespace", func(c *ActorsConfig) { c.Substrate.Atespaces["*"] = "shared" }, `actors.substrate.atespaces: "*" is not implemented yet`},
		{"templated atespace", func(c *ActorsConfig) { c.Substrate.Atespaces["team-b"] = "argo-{{namespace}}" }, "actors.substrate.atespaces.team-b: {{namespace}} is not implemented yet"},
		{"bad namespace", func(c *ActorsConfig) { c.Substrate.Atespaces["Team"] = "b" }, `actors.substrate.atespaces: "Team" is not a namespace name`},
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
		{"short crash poll", func(c *ActorsConfig) { c.CrashPollInterval.Duration = 100 * time.Millisecond }, "actors.crashPollInterval must be at least 1s, got 100ms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := valid()
			tc.change(c)
			require.ErrorContains(t, c.Validate(), tc.err)
		})
	}
}

func TestCheckImageDigest(t *testing.T) {
	require.NoError(t, CheckImageDigest("python"+actorsDigest))
	require.NoError(t, CheckImageDigest("ghcr.io/org/app:v1"+actorsDigest))
	require.Error(t, CheckImageDigest("python:3.13"))
	require.Error(t, CheckImageDigest("python@sha256:abc"))
}
