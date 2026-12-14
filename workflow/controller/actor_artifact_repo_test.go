package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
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

var testS3Repository = &wfv1.ArtifactRepository{S3: &wfv1.S3ArtifactRepository{S3Bucket: wfv1.S3Bucket{
	Bucket:   "my-bucket",
	Endpoint: "minio.example.com:9000",
}}}

// newArtifactRepoHarness is an actor harness whose controller resolves
// repo as the default artifact repository, with admin egress hosts.
func newArtifactRepoHarness(t *testing.T, manifest string, repo *wfv1.ArtifactRepository, egress ...string) *actorHarness {
	t.Helper()
	h := newActorHarness(t, manifest)
	h.controller.artifactRepositories = armocks.DummyArtifactRepositories(repo)
	cfg := &config.ActorsConfig{Substrate: &config.SubstrateConfig{}}
	for _, host := range egress {
		cfg.Substrate.Egress = append(cfg.Substrate.Egress, config.SubstrateEgressRule{Host: host})
	}
	h.controller.Config.Actors = cfg
	return h
}

func TestActorArtifactRepositoryNotS3(t *testing.T) {
	h := newArtifactRepoHarness(t, artifactSteps, &wfv1.ArtifactRepository{GCS: &wfv1.GCSArtifactRepository{GCSBucket: wfv1.GCSBucket{Bucket: "my-bucket"}}})
	h.reconcile()
	wf := h.stored()
	assert.Equal(t, wfv1.WorkflowError, wf.Status.Phase)
	assert.Equal(t, `artifact repository "default" is gcs; artifacts and archived logs other than s3 are not implemented yet for actor templates`, wf.Status.Message)
	assert.Empty(t, wf.Status.Actors, "no actor is created")
}

func TestActorArtifactRepositoryIsEgressHost(t *testing.T) {
	host := actors.S3EgressRule(testS3Repository.S3.S3Bucket).Host
	h := newArtifactRepoHarness(t, artifactSteps, testS3Repository, host)
	h.reconcile()
	wf := h.stored()
	assert.Equal(t, wfv1.WorkflowError, wf.Status.Phase)
	assert.Equal(t, "the artifact repository endpoint "+host+" is also an admin egress host in actors.substrate.egress; Substrate allows one rule per host", wf.Status.Message)
}

func TestActorArtifactRepositoryAccepted(t *testing.T) {
	for _, tc := range []struct {
		name     string
		manifest string
		repo     *wfv1.ArtifactRepository
	}{
		{"S3, another egress host", artifactSteps, testS3Repository},
		{"no actor artifacts", keyedSteps, &wfv1.ArtifactRepository{GCS: &wfv1.GCSArtifactRepository{GCSBucket: wfv1.GCSBucket{Bucket: "my-bucket"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newArtifactRepoHarness(t, tc.manifest, tc.repo, "llm.example.com")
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
	assert.Equal(t, `artifact repository "default" is gcs; artifacts and archived logs other than s3 are not implemented yet for actor templates`, wf.Status.Message)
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
