package controller

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	armocks "github.com/argoproj/argo-workflows/v4/workflow/artifactrepositories/mocks"
)

// storeSteps is a workflow of one actor step with the template fields given,
// whose endpoint parameter is endpoint.
func storeSteps(endpoint, fields string) string {
	return actorWorkflow(`
  - name: main
    steps:
    - - name: step
        template: step
        arguments: {parameters: [{name: endpoint, value: "` + endpoint + `"}]}
  - name: step
    inputs:
      parameters: [{name: endpoint}]
` + fields + `
    actor:
      image: ` + actorImage + `
      command: [true]
`)
}

const s3OutputFields = `
    outputs:
      artifacts:
      - name: out
        path: /tmp/out
        s3: {endpoint: %s, bucket: data, key: out.tgz}
`

// An S3 store an artifact names is one the actor may reach only if it is at
// the artifact repository's host and port, or at a host in
// actors.substrate.egress. A step with any other fails before its actor is
// created, however its endpoint is written.
func TestActorArtifactStores(t *testing.T) {
	const parameter = `"{{inputs.parameters.endpoint}}"`
	refusal := func(what, at string) string {
		return what + " is at the S3 endpoint " + at + ", which actors may not reach: it must be the artifact repository's, minio.example.com:9000, or a host in actors.substrate.egress"
	}
	virtualHosted := strings.Replace(s3OutputFields, "bucket: data", "addressingStyle: virtual-hosted, bucket: data", 1)
	egress := []config.SubstrateEgressRule{
		{Host: "s3.listed.example"},
		{Host: "data.s3.virtual.example"},
		{Host: "s3.header.example", Credential: &config.SubstrateEgressCredential{Header: "X-Api-Key"}},
		{Host: "s3.authorization.example", Credential: &config.SubstrateEgressCredential{}},
	}
	tests := map[string]struct {
		fields   string
		endpoint string
		want     string // the node's message, or "" if the step starts
	}{
		"the repository's":                      {s3OutputFields, "minio.example.com:9000", ""},
		"the repository's, in capitals":         {s3OutputFields, "MinIO.example.com:9000", ""},
		"the repository's host, another port":   {s3OutputFields, "minio.example.com:9001", refusal(`output artifact "out"`, "minio.example.com:9001")},
		"the repository's host, default port":   {s3OutputFields, "minio.example.com", refusal(`output artifact "out"`, "minio.example.com:443")},
		"another":                               {s3OutputFields, "s3.other.example", refusal(`output artifact "out"`, "s3.other.example:443")},
		"listed":                                {s3OutputFields, "s3.listed.example", ""},
		"listed, another port":                  {s3OutputFields, "s3.listed.example:8443", refusal(`output artifact "out"`, "s3.listed.example:8443")},
		"listed, with a credential header":      {s3OutputFields, "s3.header.example", ""},
		"listed, with an Authorization header":  {s3OutputFields, "s3.authorization.example", `output artifact "out": the actors.substrate.egress rule for s3.authorization.example puts a credential in the Authorization header, which the store would take for its own`},
		"listed, over plain HTTP":               {strings.Replace(s3OutputFields, "bucket: data", "insecure: true, bucket: data", 1), "s3.listed.example:443", `output artifact "out": actors reach s3.listed.example, a host in actors.substrate.egress, only over HTTPS, but the S3 location sets insecure: true`},
		"the repository's, over plain HTTP":     {strings.Replace(s3OutputFields, "bucket: data", "insecure: true, bucket: data", 1), "minio.example.com:9000", `output artifact "out": its S3 location and the artifact repository's, both at minio.example.com:9000, must have the same insecure setting`},
		"virtual-hosted, listed":                {virtualHosted, "s3.virtual.example", ""},
		"virtual-hosted, only the store listed": {virtualHosted, "s3.listed.example", refusal(`output artifact "out"`, "data.s3.listed.example:443")},
		"input": {`
      artifacts:
      - name: in
        path: /tmp/in
        s3: {endpoint: %s, bucket: data, key: in.tgz}
`, "s3.other.example", refusal(`input artifact "in"`, "s3.other.example:443")},
		"archiveLocation": {`
    archiveLocation:
      s3: {endpoint: %s, bucket: data, key: "{{pod.name}}"}
    outputs:
      artifacts:
      - name: out
        path: /tmp/out
`, "s3.other.example", refusal(`output artifact "out"`, "s3.other.example:443")},
		"archiveLocation, with only a key": {`
    archiveLocation:
      s3: {endpoint: %s, bucket: data, key: "{{pod.name}}"}
    outputs:
      artifacts:
      - name: out
        path: /tmp/out
        s3: {key: out.tgz}
`, "s3.other.example", refusal(`output artifact "out"`, "s3.other.example:443")},
		"archiveLocation for logs": {`
    archiveLocation:
      archiveLogs: true
      s3: {endpoint: %s, bucket: data, key: "{{pod.name}}"}
`, "s3.other.example", refusal("archiveLocation, for main's log,", "s3.other.example:443")},
		"archiveLocation nothing uses": {`
    archiveLocation:
      s3: {endpoint: %s, bucket: data, key: "{{pod.name}}"}
`, "s3.other.example", ""},
		"only a key, in the repository": {`
    outputs:
      artifacts:
      - name: out
        path: /tmp/out
        s3: {key: %s}
`, "out.tgz", ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			for _, literal := range []bool{true, false} {
				endpoint := parameter
				if literal {
					endpoint = `"` + tc.endpoint + `"`
				}
				h := newActorHarness(t, storeSteps(tc.endpoint, fmt.Sprintf(tc.fields, endpoint)), func(c *WorkflowController) {
					c.artifactRepositories = armocks.DummyArtifactRepositories(testS3Repository)
					c.Config.Actors = &config.ActorsConfig{Substrate: &config.SubstrateConfig{Egress: egress}}
				})
				h.reconcile()
				wf := h.stored()
				switch {
				case tc.want == "":
					assert.Equal(t, wfv1.WorkflowRunning, wf.Status.Phase, wf.Status.Message)
					h.reconcile()
					require.Len(t, h.rt.Actors("default"), 1, h.node("step").Message)
					rules := h.rt.Egress(h.ref(h.rt.Actors("default")[0]))
					require.Len(t, rules, 2, "argo-agent's rule and the repository's: an egress host needs none")
					assert.Equal(t, actors.S3EgressRule(testS3Repository.S3.S3Bucket), rules[1])
				case literal:
					// Known before any step runs.
					assert.Equal(t, wfv1.WorkflowError, wf.Status.Phase)
					assert.Equal(t, "template step: "+tc.want, wf.Status.Message)
					assert.Empty(t, wf.Status.Nodes)
				default:
					assert.Equal(t, wfv1.NodeError, h.node("step").Phase)
					assert.Equal(t, tc.want, h.node("step").Message)
					assert.Empty(t, wf.Status.Actors, "no actor is created")
				}
			}
		})
	}
}

// The artifact repository may be at a host in actors.substrate.egress, whose
// rule then admits the actors: they get no rule of their own for it.
func TestActorArtifactRepositoryIsEgressHost(t *testing.T) {
	repo := &wfv1.ArtifactRepository{S3: &wfv1.S3ArtifactRepository{S3Bucket: wfv1.S3Bucket{Bucket: "my-bucket", Endpoint: "S3.Example.com"}}}
	h := newArtifactRepoHarness(t, artifactSteps, repo, "s3.example.com")
	h.reconcile()
	h.reconcile()
	names := h.rt.Actors("default")
	require.Len(t, names, 1, h.stored().Status.Message)
	egress := h.rt.Egress(h.ref(names[0]))
	require.Len(t, egress, 1, "only argo-agent's rule")
	assert.Equal(t, actors.AgentPort, egress[0].Port)
}

func TestActorArtifactRepositoryIsEgressHostWithCredential(t *testing.T) {
	repo := &wfv1.ArtifactRepository{S3: &wfv1.S3ArtifactRepository{S3Bucket: wfv1.S3Bucket{Bucket: "my-bucket", Endpoint: "s3.example.com"}}}
	withCredential := func(c *WorkflowController) {
		c.artifactRepositories = armocks.DummyArtifactRepositories(repo)
		c.Config.Actors = &config.ActorsConfig{Substrate: &config.SubstrateConfig{Egress: []config.SubstrateEgressRule{{Host: "s3.example.com", Credential: &config.SubstrateEgressCredential{}}}}}
	}
	h := newActorHarness(t, artifactSteps, withCredential)
	h.reconcile()
	wf := h.stored()
	assert.Equal(t, wfv1.WorkflowError, wf.Status.Phase)
	assert.Equal(t, `artifact repository "default": the actors.substrate.egress rule for s3.example.com puts a credential in the Authorization header, which the store would take for its own`, wf.Status.Message)

	// A workflow that doesn't use the repository runs.
	h = newActorHarness(t, keyedSteps, withCredential)
	assert.NotNil(t, h.dispatch("create").ActorTask)
}

// A store that reaches the step otherwise than from its own template is
// checked too.
func TestActorArtifactStoresFromElsewhere(t *testing.T) {
	const want = `output artifact "out" is at the S3 endpoint s3.other.example:443, which actors may not reach: it must be the artifact repository's, minio.example.com:9000, or a host in actors.substrate.egress`
	withConfig := func(defaults *wfv1.Workflow) func(*WorkflowController) {
		return func(c *WorkflowController) {
			c.artifactRepositories = armocks.DummyArtifactRepositories(testS3Repository)
			c.Config.Actors = &config.ActorsConfig{Substrate: &config.SubstrateConfig{}}
			c.Config.WorkflowDefaults = defaults
		}
	}
	const template = `
  - name: step
    actor:
      image: ` + actorImage + `
      command: [true]
    outputs:
      artifacts:
      - name: out
        path: /tmp/out
`
	const other = "        s3: {endpoint: s3.other.example, bucket: data, key: out.tgz}\n"

	t.Run("templateRef", func(t *testing.T) {
		shared := wfv1.MustUnmarshalWorkflowTemplate("metadata: {name: shared, namespace: default}\nspec:\n  templates:" + template + other)
		h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: step
        templateRef: {name: shared, template: step}
`), shared, withConfig(nil))
		h.reconcile()
		assert.Equal(t, wfv1.NodeError, h.node("step").Phase)
		assert.Equal(t, want, h.node("step").Message)
		assert.Empty(t, h.stored().Status.Actors)
	})
	const main = `
  - name: main
    steps:
    - - name: step
        template: step
`
	t.Run("workflowDefaults", func(t *testing.T) {
		defaults := &wfv1.Workflow{Spec: wfv1.WorkflowSpec{TemplateDefaults: &wfv1.Template{ArchiveLocation: &wfv1.ArtifactLocation{
			S3: &wfv1.S3Artifact{S3Bucket: wfv1.S3Bucket{Endpoint: "s3.other.example", Bucket: "data"}, Key: "{{pod.name}}"},
		}}}}
		h := newActorHarness(t, actorWorkflow(main+template), withConfig(defaults))
		h.reconcile()
		wf := h.stored()
		assert.Empty(t, wf.Status.Actors, "no actor is created")
		step := wf.Status.Nodes.FindByDisplayName("step")
		if step == nil {
			assert.Contains(t, wf.Status.Message, want)
			return
		}
		assert.Equal(t, wfv1.NodeError, step.Phase)
		assert.Equal(t, want, step.Message)
	})
	t.Run("an endpoint with the pod name", func(t *testing.T) {
		h := newActorHarness(t, actorWorkflow(main+template+strings.Replace(other, "s3.other.example", `"{{pod.name}}.example"`, 1)), withConfig(nil))
		h.reconcile()
		assert.Equal(t, wfv1.NodeError, h.node("step").Phase)
		assert.Contains(t, h.node("step").Message, "which actors may not reach")
		assert.Empty(t, h.stored().Status.Actors)
	})
}
