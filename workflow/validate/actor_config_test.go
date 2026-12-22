package validate

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/api/validate/content"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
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
	t.Run("without substrate", func(t *testing.T) {
		assert.Equal(t, &ActorRuntimeInfo{Reason: "actors.substrate is required"}, ActorRuntimeFromConfig(&config.ActorsConfig{}))
	})
	t.Run("invalid", func(t *testing.T) {
		cfg := substrateConfig()
		cfg.Substrate.ExecutorImage = "quay.io/argoproj/argoexec:v4.2.0"
		info := ActorRuntimeFromConfig(cfg)
		assert.False(t, info.Configured)
		assert.Contains(t, info.Reason, "actors.substrate.executorImage", "the reason is what is wrong with it")
	})
	t.Run("present", func(t *testing.T) {
		cfg := substrateConfig()
		cfg.Limits.Max.CPU = new(resource.MustParse("4"))
		cfg.Substrate.Egress = []config.SubstrateEgressRule{{Host: "s3.listed.example"}}
		info := ActorRuntimeFromConfig(cfg)
		assert.True(t, info.Configured)
		assert.Empty(t, info.Reason)
		assert.Equal(t, cfg.Limits.Max, info.MaxSize)
		assert.Equal(t, "actors.substrate.egress", info.AdminHosts.Key)
		assert.True(t, info.AdminHosts.Admits("s3.listed.example", 443), "a listed host")
		assert.False(t, info.AdminHosts.Admits("s3.listed.example", 9000), "a listed host on another port")
		assert.False(t, info.AdminHosts.Admits("s3.other.example", 443), "a host not listed")
	})
}

// TestActorRuntimeFromConfigChecks checks the runtime checks as the
// configuration makes them: without `actors` actor templates are refused, an
// invalid configuration is refused with what is wrong with it, and a valid
// one allows them.
func TestActorRuntimeFromConfigChecks(t *testing.T) {
	submit := func(cfg *config.ActorsConfig) error {
		return validateActor(t, actorWorkflow(), nil, Opts{Submit: true, ActorRuntime: ActorRuntimeFromConfig(cfg)})
	}
	const where = "templates.main.steps[0].create "
	require.EqualError(t, submit(nil), where+errNoActorRuntime)
	require.EqualError(t, submit(&config.ActorsConfig{}), where+errNoActorRuntime+": actors.substrate is required", "the error carries the reason")
	require.NoError(t, submit(substrateConfig()))

	capped := substrateConfig()
	capped.Limits.Max.Memory = new(resource.MustParse("2Gi"))
	wf := actorWorkflow()
	tmplNamed(wf, "create").Actor.Resources.Limits = apiv1.ResourceList{apiv1.ResourceMemory: resource.MustParse("4Gi")}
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

// TestActorExamples checks that the actor template examples pass validation
// offline, as `argo lint` runs it, and in the workflow controller with Agent
// Substrate configured, and are refused without it. The examples test of
// package examples checks them against the JSON schema only.
func TestActorExamples(t *testing.T) {
	paths, err := filepath.Glob("../../examples/actor-*.yaml")
	require.NoError(t, err)
	require.NotEmpty(t, paths)
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			wfs, err := common.SplitWorkflowYAMLFile(logging.TestContext(t.Context()), data, true)
			require.NoError(t, err)
			require.Len(t, wfs, 1)
			wf := &wfs[0]
			wf.Namespace = "team-a"
			assert.NotEmpty(t, wf.Labels["workflows.argoproj.io/no-test"], "the e2e examples test cannot run it without Agent Substrate")
			for k, v := range wf.Labels {
				assert.Empty(t, content.IsLabelValue(v), "label %s", k)
			}
			hasActor := false
			for _, tmpl := range wf.Spec.Templates {
				hasActor = hasActor || tmpl.GetType() == wfv1.TemplateTypeActor
			}
			require.True(t, hasActor, "an actor example has an actor template")
			require.NoError(t, validateActor(t, wf.DeepCopy(), nil, Opts{Lint: true}))
			for i := range wf.Spec.Arguments.Parameters {
				// `argo submit -p` gives a value to a parameter without one.
				if p := &wf.Spec.Arguments.Parameters[i]; p.Value == nil && p.ValueFrom == nil {
					p.Value = wfv1.AnyStringPtr("given")
				}
			}
			require.NoError(t, validateActor(t, wf.DeepCopy(), nil, Opts{Submit: true, ActorRuntime: ActorRuntimeFromConfig(substrateConfig())}))
			require.ErrorContains(t, validateActor(t, wf.DeepCopy(), nil, Opts{Submit: true, ActorRuntime: ActorRuntimeFromConfig(nil)}), errNoActorRuntime)
		})
	}
}
