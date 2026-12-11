package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"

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
	assert.Equal(t, `artifact repository "default" is gcs; artifacts other than s3 are not implemented yet for actor templates`, wf.Status.Message)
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
