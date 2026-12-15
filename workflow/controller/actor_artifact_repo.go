package controller

import (
	"fmt"
	"net"
	"slices"
	"strconv"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
)

// A workflow whose actor templates use artifacts, or archive their logs,
// gets them by pre-signed URL from an S3 artifact repository: the
// controller checks the repository once it is resolved, as validation
// cannot know it. It checks the workflow's own templates at its first
// reconcile, and each actor step's template, which may come from a
// template reference, before the step starts.

// checkActorArtifactRepository is run once the workflow's artifact
// repository is resolved: a workflow whose actor templates use artifacts or
// archive their logs needs an S3 repository with an endpoint that its signed
// URLs keep, and that is not also an admin egress host. It returns the
// workflow's error, or nil.
func (woc *wfOperationCtx) checkActorArtifactRepository() error {
	if !woc.actorTemplatesUseRepository() {
		return nil
	}
	return woc.actorArtifactRepositoryRefusal()
}

// checkActorTemplateRepository is checkActorArtifactRepository for the
// actor template of one step.
func (woc *wfOperationCtx) checkActorTemplateRepository(tmpl *wfv1.Template) error {
	if !woc.actorTemplateUsesRepository(tmpl) {
		return nil
	}
	return woc.actorArtifactRepositoryRefusal()
}

// actorArtifactRepositoryRefusal says why actor templates cannot use the
// workflow's artifact repository, or is nil.
func (woc *wfOperationCtx) actorArtifactRepositoryRefusal() error {
	cfg := woc.controller.Config.Actors
	if cfg == nil || cfg.Substrate == nil || woc.artifactRepository == nil {
		return nil
	}
	repo := woc.artifactRepository
	if repo.S3 == nil {
		kind := repo.ToArtifactLocation().Kind()
		if kind == "" {
			kind = "not s3"
		}
		return fmt.Errorf("artifact repository %q is %s; artifacts and archived logs other than s3 are not implemented yet for actor templates", woc.artifactRepositoryName(), kind)
	}
	if repo.S3.Endpoint == "" {
		return fmt.Errorf("artifact repository %q has no endpoint: %s", woc.artifactRepositoryName(), actors.NoS3Endpoint)
	}
	if err := actors.S3EndpointRewritten(repo.S3.S3Bucket); err != nil {
		return fmt.Errorf("artifact repository %q: %w", woc.artifactRepositoryName(), err)
	}
	if rule := actors.S3EgressRule(repo.S3.S3Bucket); cfg.Substrate.HasEgressRule(rule.Host, rule.Port) {
		return fmt.Errorf("the artifact repository endpoint %s is also an admin egress host in actors.substrate.egress; Substrate allows one rule per host", net.JoinHostPort(rule.Host, strconv.Itoa(int(rule.Port))))
	}
	return nil
}

// actorTemplatesUseRepository reports whether an actor template of the
// workflow, of its own or stored from a template reference, uses the
// artifact repository.
func (woc *wfOperationCtx) actorTemplatesUseRepository() bool {
	for _, t := range woc.execWf.Spec.Templates {
		if woc.actorTemplateUsesRepository(&t) {
			return true
		}
	}
	for _, t := range woc.wf.Status.StoredTemplates {
		if woc.actorTemplateUsesRepository(&t) {
			return true
		}
	}
	return false
}

// actorTemplateUsesRepository reports whether t is an actor template with
// input artifacts other than raw ones, whose data is in the template, or
// output artifacts, or one that archives its logs, as a pod would
// (isArchiveLogs).
func (woc *wfOperationCtx) actorTemplateUsesRepository(t *wfv1.Template) bool {
	notRaw := func(a wfv1.Artifact) bool { return a.Raw == nil }
	return t.Actor != nil && (slices.ContainsFunc(t.Inputs.Artifacts, notRaw) || len(t.Outputs.Artifacts) > 0 || isArchiveLogs(woc.artifactRepository, &woc.execWf.Spec, t))
}

// artifactRepositoryName names the workflow's artifact repository in a
// message: its key in its ConfigMap, or "default".
func (woc *wfOperationCtx) artifactRepositoryName() string {
	if ref := woc.wf.Status.ArtifactRepositoryRef; ref != nil && ref.Key != "" {
		return ref.Key
	}
	return "default"
}
