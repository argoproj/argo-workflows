package validate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

// substrateConfig is a valid actors configuration.
func substrateConfig() *config.ActorsConfig {
	return &config.ActorsConfig{Substrate: &config.SubstrateConfig{
		Address:   "api.ate-system.svc:443",
		CAFile:    "/var/run/ate/trust-bundle.pem",
		TokenFile: "/var/run/secrets/ate/token",
		Issuer: config.SubstrateIssuer{
			URL:         "https://idp.ate-system.svc",
			TrustBundle: config.SubstrateTrustBundle{SignerName: "servicedns.podcert.ate.dev/identity"},
		},
		ExecutorImage: "quay.io/argoproj/argoexec:v4.2.0@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}}
}

func TestActorRuntimeFromConfig(t *testing.T) {
	t.Run("absent", func(t *testing.T) {
		assert.Equal(t, &ActorRuntimeInfo{}, ActorRuntimeFromConfig(nil))
	})
	t.Run("present", func(t *testing.T) {
		cfg := substrateConfig()
		cfg.Limits.Max.CPU = new(resource.MustParse("4"))
		cfg.Substrate.Egress = []config.SubstrateEgressRule{{Host: "s3.listed.example"}}
		info := ActorRuntimeFromConfig(cfg)
		assert.True(t, info.Configured)
		assert.Equal(t, cfg.Limits.Max, info.MaxSize)
		assert.Equal(t, "actors.substrate.egress", info.AdminHosts.Key)
		assert.True(t, info.AdminHosts.Admits("s3.listed.example", 443), "a listed host")
		assert.False(t, info.AdminHosts.Admits("s3.listed.example", 9000), "a listed host on another port")
		assert.False(t, info.AdminHosts.Admits("s3.other.example", 443), "a host not listed")
	})
}

// TestActorRuntimeFromConfigChecks checks the runtime checks as the
// configuration makes them: without `actors` actor templates are refused, and
// a valid configuration allows them, up to its maximum size.
func TestActorRuntimeFromConfigChecks(t *testing.T) {
	submit := func(cfg *config.ActorsConfig) error {
		return validateActor(t, actorWorkflow(), nil, Opts{Submit: true, ActorRuntime: ActorRuntimeFromConfig(cfg)})
	}
	const where = "templates.main.steps[0].create "
	require.EqualError(t, submit(nil), where+errNoActorRuntime)
	require.NoError(t, submit(substrateConfig()))

	capped := substrateConfig()
	capped.Limits.Max.Memory = new(resource.MustParse("2Gi"))
	wf := actorWorkflow()
	tmplNamed(wf, "create").Actor.Resources = actorLimits("", "4Gi")
	require.ErrorContains(t, validateActor(t, wf, nil, Opts{Submit: true, ActorRuntime: ActorRuntimeFromConfig(capped)}), "exceeds the maximum actor size (actors.limits.max.memory: 2Gi)")
}

// An artifact at a literal S3 endpoint no signed URL works with is refused at
// submit; whether an endpoint is one actors may reach is not known yet.
func TestActorStoresAtSubmit(t *testing.T) {
	cfg := substrateConfig()
	cfg.Substrate.Egress = []config.SubstrateEgressRule{{Host: "s3.listed.example"}}
	for name, tc := range map[string]struct {
		bucket wfv1.S3Bucket
		want   string
	}{
		"listed":                         {wfv1.S3Bucket{Endpoint: "s3.listed.example", Bucket: "b"}, ""},
		"unknown":                        {wfv1.S3Bucket{Endpoint: "s3.other.example", Bucket: "b"}, ""},
		"templated":                      {wfv1.S3Bucket{Endpoint: "{{workflow.name}}.example", Bucket: "b"}, ""},
		"templated bucket":               {wfv1.S3Bucket{Endpoint: "s3.amazonaws.com", Bucket: "{{workflow.name}}"}, ""},
		"templated region":               {wfv1.S3Bucket{Endpoint: "s3.eu-west-1.amazonaws.com", Bucket: "b", Region: "{{workflow.name}}"}, ""},
		"templated AWS endpoint":         {wfv1.S3Bucket{Endpoint: "s3-{{workflow.name}}.amazonaws.com", Bucket: "b"}, ""},
		"listed, over plain HTTP":        {wfv1.S3Bucket{Endpoint: "s3.listed.example:443", Bucket: "b", Insecure: new(true)}, "only over HTTPS"},
		"AWS endpoint of no region":      {wfv1.S3Bucket{Endpoint: "s3.amazonaws.com", Bucket: "b"}, "actor steps need a regional S3 endpoint"},
		"AWS endpoint on a non-TLS port": {wfv1.S3Bucket{Endpoint: "s3.eu-west-1.amazonaws.com:8443", Bucket: "b"}, "8443"},
	} {
		for _, kind := range []string{"inputs", "outputs"} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				wf := actorWorkflow()
				art := wfv1.Artifact{Name: "a", Path: "/tmp/a", ArtifactLocation: wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{S3Bucket: tc.bucket, Key: "k"}}}
				tmpl := tmplNamed(wf, "create")
				if kind == "inputs" {
					tmpl.Inputs.Artifacts = wfv1.Artifacts{art}
				} else {
					tmpl.Outputs.Artifacts = wfv1.Artifacts{art}
				}
				err := validateActor(t, wf, nil, Opts{Submit: true, ActorRuntime: ActorRuntimeFromConfig(cfg)})
				if tc.want == "" {
					require.NoError(t, err)
					return
				}
				require.ErrorContains(t, err, "templates.create."+kind+".artifacts.a: ")
				require.ErrorContains(t, err, tc.want)
			})
		}
	}
}
