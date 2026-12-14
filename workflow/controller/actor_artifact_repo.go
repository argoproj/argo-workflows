package controller

import (
	"fmt"
	"strings"

	"github.com/argoproj/argo-workflows/v4/workflow/actors"
)

// A workflow whose actor templates use artifacts, or archive their logs,
// gets them by pre-signed URL from an S3 artifact repository (E15b): the
// controller checks the repository once it is resolved, at the workflow's
// first reconcile, as validation cannot know it.
//
// Beta. See
// https://github.com/argoproj/argo-workflows/issues/00000

// checkActorArtifactRepository is check E15b, run once the workflow's
// artifact repository is resolved: a workflow whose actor templates use
// artifacts or archive their logs needs an S3 repository, whose endpoint is
// not also an admin egress host. It returns the workflow's error, or nil.
func (woc *wfOperationCtx) checkActorArtifactRepository() error {
	cfg := woc.controller.Config.Actors
	if cfg == nil || cfg.Substrate == nil || woc.artifactRepository == nil || !woc.actorTemplatesUseRepository() {
		return nil
	}
	repo := woc.artifactRepository
	if repo.S3 == nil {
		kind := "not s3"
		if loc := repo.ToArtifactLocation(); loc != nil {
			if v, err := loc.Get(); err == nil {
				kind = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(fmt.Sprintf("%T", v), "*v1alpha1."), "Artifact"))
			}
		}
		return fmt.Errorf("artifact repository %q is %s; artifacts and archived logs other than s3 are not implemented yet for actor templates", woc.artifactRepositoryName(), kind)
	}
	host := actors.S3EgressRule(repo.S3.S3Bucket).Host
	for _, rule := range cfg.Substrate.Egress {
		if rule.Host == host {
			return fmt.Errorf("the artifact repository endpoint %s is also an admin egress host in actors.substrate.egress; Substrate allows one rule per host", host)
		}
	}
	return nil
}

// actorTemplatesUseRepository reports whether an actor template of the
// workflow has input or output artifacts, or archives its logs, as a pod
// would (isArchiveLogs).
func (woc *wfOperationCtx) actorTemplatesUseRepository() bool {
	for _, t := range woc.execWf.Spec.Templates {
		if t.Actor == nil {
			continue
		}
		if len(t.Inputs.Artifacts) > 0 || len(t.Outputs.Artifacts) > 0 || isArchiveLogs(woc.artifactRepository, &woc.execWf.Spec, &t) {
			return true
		}
	}
	return false
}

// artifactRepositoryName names the workflow's artifact repository in a
// message: its key in its ConfigMap, or "default".
func (woc *wfOperationCtx) artifactRepositoryName() string {
	if ref := woc.wf.Status.ArtifactRepositoryRef; ref != nil && ref.Key != "" {
		return ref.Key
	}
	return "default"
}
