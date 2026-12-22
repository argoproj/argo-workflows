package config

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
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
  workerSelector:
    pool: agents
  egress:
  - host: llm-gateway.example
  - host: registry.example.com
signedURLLifetimeSeconds: 7200
limits:
  max:
    cpu: "4"
    memory: 8Gi
`

// parseActors parses yaml as an ActorsConfig, strictly, as the workflow
// controller parses its configuration.
func parseActors(t *testing.T, data string) (*ActorsConfig, error) {
	t.Helper()
	c := &ActorsConfig{}
	err := yaml.UnmarshalStrict([]byte(data), c)
	return c, err
}

func TestActorsConfig(t *testing.T) {
	c, err := parseActors(t, actorsYAML)
	require.NoError(t, err)
	require.NoError(t, c.Validate())
	s := c.Substrate
	assert.Equal(t, "cluster.local", s.GetClusterDomain())
	assert.Equal(t, 2*time.Hour, c.GetSignedURLLifetime())
	assert.Equal(t, map[string]string{"pool": "agents"}, s.WorkerSelector)
	assert.Equal(t, []SubstrateEgressRule{{Host: "llm-gateway.example"}, {Host: "registry.example.com"}}, s.Egress)
	assert.Equal(t, "4", c.Limits.Max.CPU.String())
	assert.Equal(t, "8Gi", c.Limits.Max.Memory.String())

	var nilConfig *ActorsConfig
	require.NoError(t, nilConfig.Validate())
	assert.Equal(t, 6*time.Hour, nilConfig.GetSignedURLLifetime())
}

// TestActorsConfigIsParsedStrictly checks that the settings left out of the
// beta, and duration strings, are refused as unknown.
func TestActorsConfigIsParsedStrictly(t *testing.T) {
	for _, data := range []string{
		"signedURLLifetime: 6h",
		"limits: {default: {cpu: '1'}}",
		"limits: {namespaces: {team-a: {max: {cpu: '1'}}}}",
		"substrate: {callTimeout: 5s}",
		"substrate: {atespaces: {'*': '{{namespace}}'}}",
		"substrate: {workerPools: {gpu: {workerSelector: {gpu: 'true'}}}}",
		"substrate: {namespaces: {team-a: {workerSelector: {pool: a}}}}",
		"substrate: {egress: [{host: a.example.com, credential: {secretKeyRef: {name: a, key: b, namespace: c}}}]}",
		"substrate: {egress: [{host: a.example.com, credential: {secretKeyRef: {name: a, key: b, optional: true}}}]}",
		"substrate: {egress: [{host: a.example.com, port: 8443}]}",
	} {
		_, err := parseActors(t, data)
		require.ErrorContains(t, err, "unknown field", data)
	}
}

func TestSubstrateEgressCredential(t *testing.T) {
	parse := func(credential string) (*SubstrateEgressCredential, error) {
		c, err := parseActors(t, actorsYAML)
		require.NoError(t, err)
		rule := SubstrateEgressRule{}
		require.NoError(t, yaml.UnmarshalStrict([]byte("{host: api.example.com, credential: "+credential+"}"), &rule))
		c.Substrate.Egress = append(c.Substrate.Egress, rule)
		return rule.Credential, c.Validate()
	}
	c, err := parse(`{secretKeyRef: {name: llm-token, key: token}}`)
	require.NoError(t, err)
	assert.Equal(t, "Authorization", c.GetHeader(), "the default header")

	c, err = parse(`{header: x-api-key, prefix: "Key ", secretKeyRef: {name: llm-token, key: api_key.txt}}`)
	require.NoError(t, err)
	assert.Equal(t, "x-api-key", c.GetHeader())
	assert.Equal(t, "Key ", c.Prefix)
	assert.Equal(t, SubstrateSecretKeyRef{Name: "llm-token", Key: "api_key.txt"}, c.SecretKeyRef)

	const path = "actors.substrate.egress[2].credential"
	for credential, want := range map[string]string{
		`{}`:                        path + ".secretKeyRef.name and key are required",
		`{secretKeyRef: {name: a}}`: path + ".secretKeyRef.name and key are required",
		`{secretKeyRef: {key: a}}`:  path + ".secretKeyRef.name and key are required",
		`{header: "bad header", secretKeyRef: {name: a, key: b}}`: path + `.header: "bad header" is not valid`,
		`{header: host, secretKeyRef: {name: a, key: b}}`:         path + ".header: Agent Substrate does not replace the Host header",
		`{prefix: "a\r\nb", secretKeyRef: {name: a, key: b}}`:     path + ".prefix must not contain control characters",
		`{secretKeyRef: {name: ../other/a, key: b}}`:              path + `.secretKeyRef.name: "../other/a" is not valid`,
		`{secretKeyRef: {name: a, key: b/c}}`:                     path + `.secretKeyRef.key: "b/c" is not valid`,
	} {
		_, err := parse(credential)
		require.ErrorContains(t, err, want, credential)
	}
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
		{"address without host", func(c *ActorsConfig) { c.Substrate.Address = ":443" }, `actors.substrate.address must be host:port with a port from 1 to 65535, got ":443"`},
		{"address with empty port", func(c *ActorsConfig) { c.Substrate.Address = "api:" }, `actors.substrate.address must be host:port with a port from 1 to 65535, got "api:"`},
		{"address with named port", func(c *ActorsConfig) { c.Substrate.Address = "api:https" }, `actors.substrate.address must be host:port with a port from 1 to 65535, got "api:https"`},
		{"address with port 0", func(c *ActorsConfig) { c.Substrate.Address = "api:0" }, `actors.substrate.address must be host:port with a port from 1 to 65535, got "api:0"`},
		{"address with port over 65535", func(c *ActorsConfig) { c.Substrate.Address = "api:65536" }, `actors.substrate.address must be host:port with a port from 1 to 65535, got "api:65536"`},
		{"no CA", func(c *ActorsConfig) { c.Substrate.CAFile = "" }, "actors.substrate.caFile is required"},
		{"no token", func(c *ActorsConfig) { c.Substrate.TokenFile = "" }, "actors.substrate.tokenFile is required"},
		{"no issuer", func(c *ActorsConfig) { c.Substrate.Issuer.URL = "" }, "actors.substrate.issuer.url is required"},
		{"http issuer", func(c *ActorsConfig) { c.Substrate.Issuer.URL = "http://x" }, `actors.substrate.issuer.url must be an https URL, got "http://x"`},
		{"no signer", func(c *ActorsConfig) { c.Substrate.Issuer.TrustBundle.SignerName = "" }, "actors.substrate.issuer.trustBundle.signerName is required"},
		{"no executor", func(c *ActorsConfig) { c.Substrate.ExecutorImage = "" }, "actors.substrate.executorImage is required"},
		{"executor by tag", func(c *ActorsConfig) { c.Substrate.ExecutorImage = "quay.io/argoproj/argoexec:v4.2.0" }, `actors.substrate.executorImage, or the workflow controller's executor image it defaults to: image "quay.io/argoproj/argoexec:v4.2.0" must be pinned by digest`},
		{"cluster domain", func(c *ActorsConfig) { c.Substrate.ClusterDomain = "Cluster_Local" }, `actors.substrate.clusterDomain: "Cluster_Local" is not valid`},
		{"egress host in the cluster domain", func(c *ActorsConfig) {
			c.Substrate.Egress = []SubstrateEgressRule{{Host: "minio.argo.svc.cluster.local"}}
		}, `actors.substrate.egress[0].host: "minio.argo.svc.cluster.local" is in the cluster domain svc.cluster.local`},
		{"egress host in a custom cluster domain", func(c *ActorsConfig) {
			c.Substrate.ClusterDomain = "example.internal"
			c.Substrate.Egress = []SubstrateEgressRule{{Host: "x.svc.example.internal"}}
		}, `is in the cluster domain svc.example.internal`},
		{"worker selector key", func(c *ActorsConfig) { c.Substrate.WorkerSelector = map[string]string{"bad key": "x"} }, `actors.substrate.workerSelector: "bad key" is not valid`},
		{"worker selector value", func(c *ActorsConfig) { c.Substrate.WorkerSelector = map[string]string{"pool": "a b"} }, `actors.substrate.workerSelector.pool: "a b" is not valid`},
		{"worker selector too long", func(c *ActorsConfig) {
			c.Substrate.WorkerSelector = map[string]string{}
			for i := range 11 {
				c.Substrate.WorkerSelector[fmt.Sprintf("k%d", i)] = "v"
			}
		}, "actors.substrate.workerSelector: at most 10 labels, got 11"},
		{"egress without host", func(c *ActorsConfig) { c.Substrate.Egress = []SubstrateEgressRule{{}} }, "actors.substrate.egress[0].host is required"},
		{"egress host not lowercase", func(c *ActorsConfig) { c.Substrate.Egress[1].Host = "Registry.example.com" }, `actors.substrate.egress[1].host: "Registry.example.com" is not valid`},
		{"egress host twice", func(c *ActorsConfig) { c.Substrate.Egress[1].Host = c.Substrate.Egress[0].Host }, `actors.substrate.egress[1].host: "llm-gateway.example" is listed twice`},
		{"zero max cpu", func(c *ActorsConfig) { c.Limits.Max.CPU = new(resource.MustParse("0")) }, "actors.limits.max.cpu must be more than 0, got 0"},
		{"negative max memory", func(c *ActorsConfig) { c.Limits.Max.Memory = new(resource.MustParse("-1Gi")) }, "actors.limits.max.memory must be more than 0, got -1Gi"},
		{"max below the default cpu", func(c *ActorsConfig) { c.Limits.Max.CPU = new(resource.MustParse("500m")) }, "actors.limits.max.cpu (500m) must be at least the default actor cpu (1)"},
		{"max below the default memory", func(c *ActorsConfig) { c.Limits.Max.Memory = new(resource.MustParse("512Mi")) }, "actors.limits.max.memory (512Mi) must be at least the default actor memory (1Gi)"},
		{"short URL lifetime", func(c *ActorsConfig) { *c.SignedURLLifetimeSeconds = 1 }, "actors.signedURLLifetimeSeconds must be between 60 and 604800, got 1"},
		{"long URL lifetime", func(c *ActorsConfig) { *c.SignedURLLifetimeSeconds = 8 * 24 * 3600 }, "actors.signedURLLifetimeSeconds must be between 60 and 604800, got 691200"},
		{"URL lifetime that overflows a duration", func(c *ActorsConfig) { *c.SignedURLLifetimeSeconds = 18446744134 }, "actors.signedURLLifetimeSeconds must be between 60 and 604800, got 18446744134"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := valid()
			tc.change(c)
			require.ErrorContains(t, c.Validate(), tc.err)
		})
	}
	for _, seconds := range []int64{60, 604800} {
		c := valid()
		c.SignedURLLifetimeSeconds = &seconds
		require.NoError(t, c.Validate(), "a lifetime of %d seconds", seconds)
	}
	c, err := parseActors(t, "substrate: {clusterDomain: example.internal}")
	require.NoError(t, err)
	assert.Equal(t, "example.internal", c.Substrate.GetClusterDomain())
}

func TestActorsConfigAdminHosts(t *testing.T) {
	for name, c := range map[string]*ActorsConfig{"no configuration": nil, "no substrate": {}} {
		t.Run(name, func(t *testing.T) {
			key, admits := c.AdminHosts()
			assert.Equal(t, "actors.substrate.egress", key, "an error can still name the setting")
			assert.Nil(t, admits)
		})
	}
	c, err := parseActors(t, actorsYAML)
	require.NoError(t, err)
	key, admits := c.AdminHosts()
	assert.Equal(t, "actors.substrate.egress", key)
	assert.True(t, admits("llm-gateway.example", AdminEgressPort), "a listed host")
	assert.False(t, admits("llm-gateway.example", 8443), "a listed host on another port")
	assert.False(t, admits("other.example", AdminEgressPort), "a host not listed")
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
		require.ErrorContains(t, err, `actors.substrate.executorImage, or the workflow controller's executor image it defaults to: image "quay.io/argoproj/argoexec:latest" must be pinned by digest`)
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

func TestSubstrateConfigEgressRuleFor(t *testing.T) {
	c := &SubstrateConfig{Egress: []SubstrateEgressRule{{Host: "minio.example.com"}}}
	assert.Same(t, &c.Egress[0], c.EgressRuleFor("minio.example.com", 443))
	assert.Same(t, &c.Egress[0], c.EgressRuleFor("MinIO.Example.com", 443), "hosts compare case-insensitively")
	assert.Nil(t, c.EgressRuleFor("minio.example.com", 9000), "admin rules are for port 443 only")
	assert.Nil(t, c.EgressRuleFor("other.example.com", 443))
	var none *SubstrateConfig
	assert.Nil(t, none.EgressRuleFor("minio.example.com", 443))
}

func TestActorSizeExceeds(t *testing.T) {
	caps := ActorSize{CPU: new(resource.MustParse("2"))}
	limit, over := caps.Exceeds(apiv1.ResourceCPU, resource.MustParse("2"))
	assert.False(t, over, "the max itself is allowed")
	assert.Equal(t, "2", limit.String())
	_, over = caps.Exceeds(apiv1.ResourceCPU, resource.MustParse("2001m"))
	assert.True(t, over)
	limit, over = caps.Exceeds(apiv1.ResourceMemory, resource.MustParse("1Ti"))
	assert.False(t, over, "an unset max is no limit")
	assert.Nil(t, limit)
	assert.Nil(t, caps.Get("nvidia.com/gpu"))

	require.NoError(t, ActorLimits{Max: DefaultActorSize()}.validate(), "a max equal to the default")
}
