package controller

import (
	"testing"

	apiv1 "k8s.io/api/core/v1"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	armocks "github.com/argoproj/argo-workflows/v4/workflow/artifactrepositories/mocks"
)

// artifactSteps has an actor step with an output artifact.
var artifactSteps = actorWorkflow(`
  - name: main
    actor:
      image: ` + actorImage + `
      command: [true]
    outputs:
      artifacts:
      - name: out
        path: /tmp/out
`)

// rawInputSteps has an actor step whose only artifact is a raw input.
var rawInputSteps = actorWorkflow(`
  - name: main
    actor:
      image: ` + actorImage + `
      command: [true]
    inputs:
      artifacts:
      - name: prompt
        path: /tmp/prompt
        raw:
          data: hello
`)

var testS3Repository = &wfv1.ArtifactRepository{S3: &wfv1.S3ArtifactRepository{S3Bucket: wfv1.S3Bucket{
	Bucket:   "my-bucket",
	Endpoint: "minio.example.com:9000",
}}}

// newArtifactRepoHarness is an actor harness whose controller resolves
// repo as the default artifact repository, with admin egress hosts.
func newArtifactRepoHarness(t *testing.T, manifest string, repo *wfv1.ArtifactRepository, egress ...string) *actorHarness {
	t.Helper()
	cfg := testActorsConfig()
	for _, host := range egress {
		cfg.Substrate.Egress = append(cfg.Substrate.Egress, config.SubstrateEgressRule{Host: host})
	}
	return newActorHarness(t, manifest, func(c *WorkflowController) {
		c.artifactRepositories = armocks.DummyArtifactRepositories(repo)
	}, cfg)
}

func TestActorArtifactRepositoryNotS3(t *testing.T) {
	h := newArtifactRepoHarness(t, artifactSteps, &wfv1.ArtifactRepository{GCS: &wfv1.GCSArtifactRepository{GCSBucket: wfv1.GCSBucket{Bucket: "my-bucket"}}})
	h.reconcile()
	wf := h.stored()
	assert.Equal(t, wfv1.WorkflowError, wf.Status.Phase)
	assert.Equal(t, `artifact repository "default" is gcs; artifacts and archived logs other than s3 are not supported for actor templates`, wf.Status.Message)
	assert.Empty(t, wf.Status.Actors, "no actor is created")
}

func TestActorArtifactRepositoryNoEndpoint(t *testing.T) {
	repo := &wfv1.ArtifactRepository{S3: &wfv1.S3ArtifactRepository{S3Bucket: wfv1.S3Bucket{Bucket: "my-bucket", Region: "eu-west-1"}}}
	h := newArtifactRepoHarness(t, artifactSteps, repo)
	h.reconcile()
	wf := h.stored()
	assert.Equal(t, wfv1.WorkflowError, wf.Status.Phase)
	assert.Equal(t, `artifact repository "default" has no endpoint: actor steps need an S3 endpoint; set endpoint, e.g. s3.<region>.amazonaws.com`, wf.Status.Message)
	assert.Empty(t, wf.Status.Actors, "no actor is created")
}

func TestActorArtifactRepositoryGlobalEndpoint(t *testing.T) {
	repo := &wfv1.ArtifactRepository{S3: &wfv1.S3ArtifactRepository{S3Bucket: wfv1.S3Bucket{Endpoint: "s3.amazonaws.com", Bucket: "my-bucket"}}}
	h := newArtifactRepoHarness(t, artifactSteps, repo)
	h.reconcile()
	wf := h.stored()
	assert.Equal(t, wfv1.WorkflowError, wf.Status.Phase)
	assert.Equal(t, `artifact repository "default": actor steps need a regional S3 endpoint, s3.<region>.amazonaws.com, not s3.amazonaws.com`, wf.Status.Message)
	assert.Empty(t, wf.Status.Actors, "no actor is created")
}

// TestActorEgressSkipsRepositoryWithoutEndpoint checks that an actor that
// uses no artifacts runs with an S3 repository without an endpoint, and
// gets no store for it.
func TestActorEgressSkipsRepositoryWithoutEndpoint(t *testing.T) {
	repo := &wfv1.ArtifactRepository{S3: &wfv1.S3ArtifactRepository{S3Bucket: wfv1.S3Bucket{Bucket: "my-bucket"}}}
	h := newArtifactRepoHarness(t, keyedSteps, repo)
	create := h.dispatch("create")
	require.NotNil(t, create.ActorTask, create.Message)
	assert.Empty(t, h.lastStart(create.ActorTask.ActorName).Network.Stores)
}

func TestActorArtifactRepositoryAccepted(t *testing.T) {
	for _, tc := range []struct {
		name     string
		manifest string
		repo     *wfv1.ArtifactRepository
		egress   string
	}{
		{"S3, another egress host", artifactSteps, testS3Repository, "llm.example.com"},
		// Admin egress rules are for port 443 only.
		{"S3, an egress host on another port", artifactSteps, testS3Repository, actors.S3StoreOf(testS3Repository.S3.S3Bucket).Host},
		{"only raw input artifacts", rawInputSteps, &wfv1.ArtifactRepository{GCS: &wfv1.GCSArtifactRepository{GCSBucket: wfv1.GCSBucket{Bucket: "my-bucket"}}}, "llm.example.com"},
		{"no actor artifacts", keyedSteps, &wfv1.ArtifactRepository{GCS: &wfv1.GCSArtifactRepository{GCSBucket: wfv1.GCSBucket{Bucket: "my-bucket"}}}, "llm.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newArtifactRepoHarness(t, tc.manifest, tc.repo, tc.egress)
			h.reconcile()
			assert.Equal(t, wfv1.WorkflowRunning, h.stored().Status.Phase, h.stored().Status.Message)
		})
	}
}

// TestActorArchiveLogsNeedsS3Repository checks that a workflow whose actor
// steps archive their logs, here by the repository's default, needs an S3
// repository, as one whose actor steps use artifacts does.
func TestActorArchiveLogsNeedsS3Repository(t *testing.T) {
	gcs := &wfv1.ArtifactRepository{ArchiveLogs: new(true), GCS: &wfv1.GCSArtifactRepository{GCSBucket: wfv1.GCSBucket{Bucket: "my-bucket"}}}
	h := newArtifactRepoHarness(t, keyedSteps, gcs)
	h.reconcile()
	wf := h.stored()
	assert.Equal(t, wfv1.WorkflowError, wf.Status.Phase)
	assert.Equal(t, `artifact repository "default" is gcs; artifacts and archived logs other than s3 are not supported for actor templates`, wf.Status.Message)
}

// TestActorArchiveLogs checks that an actor step archives its logs as a pod
// step would (isArchiveLogs): the repository's archiveLogs wins when on,
// else the template's over the workflow's. The task's template carries the
// archive location with the decision, for argo-agent to sign main's log.
func TestActorArchiveLogs(t *testing.T) {
	for _, tc := range []struct {
		name           string
		repo, wf, tmpl *bool
		want           bool
	}{
		{name: "unset"},
		{name: "repository", repo: new(true), want: true},
		{name: "repository on wins over the template", repo: new(true), tmpl: new(false), want: true},
		{name: "workflow", wf: new(true), want: true},
		{name: "template", tmpl: new(true), want: true},
		{name: "template off wins over the workflow", wf: new(true), tmpl: new(false)},
		{name: "repository off, template on", repo: new(false), tmpl: new(true), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := wfv1.MustUnmarshalWorkflow(actorWorkflow(`
  - name: main
    actor:
      image: ` + actorImage + `
      command: [true]
`))
			wf.Spec.ArchiveLogs = tc.wf
			if tc.tmpl != nil {
				wf.Spec.Templates[0].ArchiveLocation = &wfv1.ArtifactLocation{ArchiveLogs: tc.tmpl}
			}
			repo := testS3Repository.DeepCopy()
			repo.ArchiveLogs = tc.repo
			manifest, err := yaml.Marshal(wf)
			require.NoError(t, err)
			h := newArtifactRepoHarness(t, string(manifest), repo)
			node := h.dispatch("actors")
			require.NotNil(t, node.ActorTask, node.Message)
			task := h.taskSet().Spec.Tasks[node.ID]
			if !tc.want {
				assert.False(t, task.SaveLogsAsArtifact())
				return
			}
			require.True(t, task.SaveLogsAsArtifact())
			require.NotNil(t, task.ArchiveLocation.S3, "the repository's location")
			assert.Equal(t, "my-bucket", task.ArchiveLocation.S3.Bucket)
			assert.Equal(t, "actors/actors", task.ArchiveLocation.S3.Key, "the key as a pod's")
		})
	}
}

// An actor template reached through templateRef is not known at the first
// reconcile, so its step checks the repository before it starts.
func TestActorArtifactRepositoryNotS3ThroughTemplateRef(t *testing.T) {
	shared := wfv1.MustUnmarshalWorkflowTemplate(`
metadata:
  name: shared-artifacts
  namespace: default
spec:
  templates:
  - name: main
    actor:
      image: ` + actorImage + `
      command: [true]
    outputs:
      artifacts:
      - name: out
        path: /tmp/out
`)
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: out
        templateRef: {name: shared-artifacts, template: main}
`), shared, func(c *WorkflowController) {
		c.artifactRepositories = armocks.DummyArtifactRepositories(&wfv1.ArtifactRepository{GCS: &wfv1.GCSArtifactRepository{GCSBucket: wfv1.GCSBucket{Bucket: "my-bucket"}}})
	}, testActorsConfig())
	h.reconcile()
	node := h.node("out")
	assert.Equal(t, wfv1.NodeError, node.Phase)
	assert.Equal(t, `artifact repository "default" is gcs; artifacts and archived logs other than s3 are not supported for actor templates`, node.Message)
	assert.Empty(t, h.stored().Status.Actors, "no actor is created")
}

// actorGCWorkflow is a completed workflow whose actor step wrote an output
// artifact that artifact GC collects when the workflow completes.
const actorGCWorkflow = `
metadata:
  name: actor-gc
  namespace: default
  uid: actor-gc-uid
  labels:
    workflows.argoproj.io/completed: "true"
spec:
  entrypoint: main
  artifactGC:
    strategy: OnWorkflowCompletion
  templates:
  - name: main
    actor:
      image: ` + actorImage + `
      command: [true]
    outputs:
      artifacts:
      - name: out
        path: /tmp/out
status:
  phase: Succeeded
  startedAt: "2026-12-09T00:00:00Z"
  finishedAt: "2026-12-09T00:01:00Z"
  artifactRepositoryRef:
    default: true
  nodes:
    actor-gc:
      id: actor-gc
      name: actor-gc
      displayName: actor-gc
      type: Actor
      templateName: main
      phase: Succeeded
      outputs:
        artifacts:
        - name: out
          path: /tmp/out
          s3:
            key: actor-gc/out.tgz
`

// An actor step's output artifacts are collected as a pod step's are.
func TestArtifactGCCollectsActorOutputs(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(actorGCWorkflow)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.artifactRepository = testS3Repository
	woc.wf.Status.ArtifactGCStatus = &wfv1.ArtGCStatus{}

	assert.False(t, woc.allArtifactsDeleted(), "the actor's artifact is not deleted yet")
	require.NoError(t, woc.garbageCollectArtifacts(ctx))
	tasks, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowArtifactGCTasks(wf.Namespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, tasks.Items, 1)
	spec, ok := tasks.Items[0].Spec.ArtifactsByNode["actor-gc"]
	require.True(t, ok, "the actor node's artifacts have a GC task")
	assert.Equal(t, "actor-gc/out.tgz", spec.Artifacts["out"].S3.Key)
	require.NotNil(t, spec.ArchiveLocation.S3, "the template's archive location, here the repository's")

	node := woc.wf.Status.Nodes["actor-gc"]
	node.Outputs.Artifacts[0].Deleted = true
	woc.wf.Status.Nodes["actor-gc"] = node
	assert.True(t, woc.allArtifactsDeleted())
}

// An S3 repository with a session token is refused at the workflow's first
// reconcile: a URL signed with a session token expires with the token, which
// can be before the step ends.
func TestActorArtifactRepositorySessionToken(t *testing.T) {
	repo := testS3Repository.DeepCopy()
	repo.S3.SessionTokenSecret = &apiv1.SecretKeySelector{LocalObjectReference: apiv1.LocalObjectReference{Name: "s3"}, Key: "token"}
	h := newArtifactRepoHarness(t, artifactSteps, repo)
	h.reconcile()
	wf := h.stored()
	assert.Equal(t, wfv1.WorkflowError, wf.Status.Phase)
	assert.Equal(t, `artifact repository "default" has a sessionTokenSecret: actor steps need access keys without a session token, as a URL signed with one expires with the token`, wf.Status.Message)
	assert.Empty(t, wf.Status.Actors, "no actor is created")
}

// An archive location whose key keeps a variable that substitution did not
// resolve, from the repository's key format, fails the step before its actor
// is created, as a pooled task's fails before it is enqueued.
func TestActorArchiveKeyUnresolved(t *testing.T) {
	repo := testS3Repository.DeepCopy()
	repo.ArchiveLogs = new(true)
	repo.S3.KeyFormat = "logs/{{workflow.parameters.missing}}"
	h := newArtifactRepoHarness(t, keyedSteps, repo)
	create := h.dispatch("create")
	assert.Equal(t, wfv1.NodeError, create.Phase)
	assert.Contains(t, create.Message, "failed to resolve {{workflow.parameters.missing}}")
	assert.Nil(t, create.ActorTask, "never offered")
	assert.Empty(t, h.rt.Calls(), "no actor is created")
}

// A location whose region is still a template variable is checked once it is
// resolved, before its step starts.
func TestActorArtifactTemplatedRegion(t *testing.T) {
	for region, want := range map[string]string{"us-east-1": "", "eu-west-1": "eu-west-1"} {
		t.Run(region, func(t *testing.T) {
			h := newArtifactRepoHarness(t, storeSteps(region, `
    outputs:
      artifacts:
      - name: out
        path: /tmp/out
        s3: {endpoint: s3.us-east-1.amazonaws.com, region: "{{inputs.parameters.endpoint}}", bucket: data, key: out.tgz}
`), testS3Repository, "s3.us-east-1.amazonaws.com")
			step := h.dispatch("step")
			if want == "" {
				assert.NotNil(t, step.ActorTask, step.Message)
				return
			}
			assert.Equal(t, wfv1.NodeError, step.Phase)
			assert.Contains(t, step.Message, want)
		})
	}
}

// An artifact's own location may no more use a session token than the
// repository.
func TestActorArtifactSessionToken(t *testing.T) {
	h := newArtifactRepoHarness(t, storeSteps("minio.example.com:9000", `
    outputs:
      artifacts:
      - name: out
        path: /tmp/out
        s3: {endpoint: "minio.example.com:9000", bucket: data, key: out.tgz, sessionTokenSecret: {name: s3, key: token}}
`), testS3Repository)
	h.reconcile()
	assert.Equal(t, wfv1.WorkflowError, h.stored().Status.Phase)
	assert.Contains(t, h.stored().Status.Message, `output artifact "out": sessionTokenSecret is not supported for actor steps`)
}
