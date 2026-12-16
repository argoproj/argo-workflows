package validate

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// substrateConfig is a valid actors configuration that maps namespace team-a.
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
		Atespaces:     map[string]string{"team-a": "argo-team-a"},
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
		assert.Contains(t, info.Reason, "actors.substrate.executorImage: ", "the reason is what is wrong with it")
	})
	t.Run("present", func(t *testing.T) {
		cfg := substrateConfig()
		cfg.Substrate.Atespaces["team-b"] = "argo-team-b"
		cfg.Limits.Max.CPU = new(resource.MustParse("4"))
		cfg.Limits.Namespaces = map[string]config.ActorNamespaceLimits{"team-b": {Max: config.ActorSize{Memory: new(resource.MustParse("2Gi"))}}}
		info := ActorRuntimeFromConfig(cfg)
		assert.True(t, info.Configured)
		require.Len(t, info.Namespaces, 2)
		assert.Equal(t, "4", info.Namespaces["team-a"].Max.CPU.String())
		assert.Nil(t, info.Namespaces["team-a"].Max.Memory)
		assert.Equal(t, "4", info.Namespaces["team-b"].Max.CPU.String())
		assert.Equal(t, "2Gi", info.Namespaces["team-b"].Max.Memory.String())
	})
}

// TestActorRuntimeFromConfigChecks checks the runtime checks as the configuration
// makes them: without `actors` actor templates are refused, an invalid
// configuration is refused with what is wrong with it, and a valid one
// allows the namespaces it maps.
func TestActorRuntimeFromConfigChecks(t *testing.T) {
	submit := func(cfg *config.ActorsConfig) error {
		return validateActor(t, actorWorkflow(), nil, Opts{Submit: true, ActorRuntime: ActorRuntimeFromConfig(cfg)})
	}
	const where = "templates.main.steps[0].create "
	require.EqualError(t, submit(nil), where+errNoActorRuntime)
	require.EqualError(t, submit(&config.ActorsConfig{}), where+errNoActorRuntime+": actors.substrate is required", "the error carries the reason")
	require.NoError(t, submit(substrateConfig()))
	unmapped := substrateConfig()
	unmapped.Substrate.Atespaces = map[string]string{"team-x": "argo-team-x"}
	require.ErrorContains(t, submit(unmapped), `actor templates are not available in namespace "team-a"`)

	// Unset, every namespace is mapped to the atespace of the same name.
	every := substrateConfig()
	every.Substrate.Atespaces = nil
	require.NoError(t, submit(every))
	wildcard := substrateConfig()
	wildcard.Substrate.Atespaces = map[string]string{"*": "argo-{{namespace}}", "team-x": "argo-team-x"}
	require.NoError(t, submit(wildcard))

	// The caps of a namespace mapped by "*" are its own.
	every.Limits.Max.CPU = new(resource.MustParse("4"))
	every.Limits.Namespaces = map[string]config.ActorNamespaceLimits{"team-a": {Max: config.ActorSize{CPU: new(resource.MustParse("1"))}}}
	wf := actorWorkflow()
	tmplNamed(wf, "create").Actor.Resources.Limits = apiv1.ResourceList{apiv1.ResourceCPU: resource.MustParse("2")}
	require.ErrorContains(t, validateActor(t, wf, nil, Opts{Submit: true, ActorRuntime: ActorRuntimeFromConfig(every)}), `exceeds the maximum actor size for namespace "team-a" (max cpu: 1)`)
}

// TestActorExamples checks that the actor template examples pass validation
// offline, as `argo lint` runs it, and at submit with Agent Substrate
// configured, and are refused without it.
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
				assert.Empty(t, validation.IsValidLabelValue(v), "label %s", k)
			}
			require.NoError(t, validateActor(t, wf.DeepCopy(), nil, Opts{Lint: true}))
			for i := range wf.Spec.Arguments.Parameters {
				// `argo submit -p` gives a value to a parameter without one.
				if p := &wf.Spec.Arguments.Parameters[i]; p.Value == nil && p.ValueFrom == nil {
					p.Value = wfv1.AnyStringPtr("given")
				}
			}
			require.NoError(t, validateActor(t, wf.DeepCopy(), nil, Opts{Submit: true, ActorRuntime: ActorRuntimeFromConfig(substrateConfig())}))
			require.ErrorContains(t, validateActor(t, wf.DeepCopy(), nil, Opts{Submit: true, ActorRuntime: ActorRuntimeFromConfig(nil)}), errNoActorRuntime)
			hasActor := false
			for _, tmpl := range wf.Spec.Templates {
				hasActor = hasActor || tmpl.GetType() == wfv1.TemplateTypeActor
			}
			assert.True(t, hasActor)
		})
	}
}

// An artifact at a literal S3 endpoint no signed URL works with is refused at
// submit; whether an endpoint is one actors may reach is not known yet.
func TestActorStoresAtSubmit(t *testing.T) {
	cfg := substrateConfig()
	cfg.Substrate.Egress = []config.SubstrateEgressRule{
		{Host: "s3.listed.example"},
		{Host: "s3.authorization.example", Credential: &config.SubstrateEgressCredential{SecretKeyRef: config.SubstrateSecretKeyRef{Name: "s3", Key: "token"}}},
	}
	const credential = "the actors.substrate.egress rule for s3.authorization.example puts a credential in the Authorization header, which the store would take for its own"
	for name, tc := range map[string]struct {
		bucket wfv1.S3Bucket
		want   string
	}{
		"listed":                         {wfv1.S3Bucket{Endpoint: "s3.listed.example", Bucket: "b"}, ""},
		"unknown":                        {wfv1.S3Bucket{Endpoint: "s3.other.example", Bucket: "b"}, ""},
		"templated":                      {wfv1.S3Bucket{Endpoint: "{{workflow.name}}.example", Bucket: "b"}, ""},
		"with an Authorization header":   {wfv1.S3Bucket{Endpoint: "s3.authorization.example", Bucket: "b"}, credential},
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
