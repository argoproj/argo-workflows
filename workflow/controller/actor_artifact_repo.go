package controller

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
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
// URLs keep, and its artifacts in stores actors may reach. The stores of a
// template still to be substituted are checked before its step starts
// (checkActorTemplateStores). It returns the workflow's error, or nil.
func (woc *wfOperationCtx) checkActorArtifactRepository(ctx context.Context) error {
	if woc.anyTemplate(woc.actorTemplateUsesRepository) {
		if err := woc.actorArtifactRepositoryRefusal(); err != nil {
			return err
		}
	}
	for _, t := range woc.execWf.Spec.Templates {
		if t.Actor == nil {
			continue
		}
		if err := woc.actorStoresRefusal(ctx, &t, true); err != nil {
			return fmt.Errorf("template %s: %w", t.Name, err)
		}
	}
	return nil
}

// checkActorTemplateStores is checkActorArtifactRepository for the resolved
// actor template of one step.
func (woc *wfOperationCtx) checkActorTemplateStores(ctx context.Context, tmpl *wfv1.Template) error {
	if woc.actorTemplateUsesRepository(tmpl) {
		if err := woc.actorArtifactRepositoryRefusal(); err != nil {
			return err
		}
	}
	return woc.actorStoresRefusal(ctx, tmpl, false)
}

// actorStoresRefusal says why a step of the actor template tmpl may not use
// the S3 store of one of its artifacts, or of its archived log, or is nil. An
// actor may reach only the artifact repository and the hosts in
// actors.substrate.egress, so that a workflow cannot open its actors' egress
// to a host of its choice. It leaves locations that still hold template
// variables alone if skipTemplated; otherwise an endpoint that holds one,
// such as {{pod.name}}, which is substituted only as the task is offered, is
// refused like any other that is not admitted.
func (woc *wfOperationCtx) actorStoresRefusal(ctx context.Context, tmpl *wfv1.Template, skipTemplated bool) error {
	t := tmpl.DeepCopy()
	addArchiveLocation(ctx, t, woc.artifactRepository, isArchiveLogs(woc.artifactRepository, &woc.execWf.Spec, t))
	check := func(what string, loc *wfv1.ArtifactLocation) error {
		// As for a pod, an artifact without a location of its own is in the
		// archive location.
		if !loc.HasLocation() {
			loc = t.ArchiveLocation
		}
		if loc == nil || loc.S3 == nil {
			return nil
		}
		if loc.S3.SessionTokenSecret != nil {
			return fmt.Errorf("%s: sessionTokenSecret is not supported for actor steps, as a URL signed with a session token expires with the token", strings.TrimSuffix(what, ","))
		}
		if loc.S3.Endpoint == "" || skipTemplated && strings.Contains(loc.S3.Endpoint+loc.S3.Bucket, "{{") {
			return nil
		}
		return woc.actorStoreRefusal(what, loc.S3.S3Bucket)
	}
	for kind, art := range actors.StoredArtifacts(t) {
		if kind == "inputs" && !art.HasLocationOrKey() {
			continue
		}
		if err := check(fmt.Sprintf("%s artifact %q", strings.TrimSuffix(kind, "s"), art.Name), &art.ArtifactLocation); err != nil {
			return err
		}
	}
	if t.SaveLogsAsArtifact() {
		return check("archiveLocation, for main's log,", t.ArchiveLocation)
	}
	return nil
}

// actorStoreRefusal says why actors may not use the S3 store of bucket, for
// what, or is nil: the store must work with signed URLs, and be the artifact
// repository's or one the runtime's configuration lets every actor reach.
func (woc *wfOperationCtx) actorStoreRefusal(what string, bucket wfv1.S3Bucket) error {
	admin := woc.actorAdminHosts()
	adminAdmits, err := actors.CheckS3Store(bucket, admin)
	switch {
	case err != nil:
		return fmt.Errorf("%s: %w", strings.TrimSuffix(what, ","), err)
	case adminAdmits:
		return nil
	}
	store := actors.S3StoreOf(bucket)
	allowed := "a host in " + admin.Key
	if repo := woc.artifactRepository; repo != nil && repo.S3 != nil && repo.S3.Endpoint != "" {
		repoStore := actors.S3StoreOf(repo.S3.S3Bucket)
		// Host names are not case-sensitive.
		switch sameHost := strings.EqualFold(store.Host, repoStore.Host) && store.Port == repoStore.Port; {
		case sameHost && store.Secure == repoStore.Secure:
			return nil
		case sameHost:
			return fmt.Errorf("%s: its S3 location and the artifact repository's, both at %s, must have the same insecure setting", strings.TrimSuffix(what, ","), hostPort(repoStore))
		}
		allowed = fmt.Sprintf("the artifact repository's, %s, or %s", hostPort(repoStore), allowed)
	}
	return fmt.Errorf("%s is at the S3 endpoint %s, which actors may not reach: it must be %s", what, hostPort(store), allowed)
}

// hostPort is the host and port of store.
func hostPort(store actors.S3Store) string {
	return net.JoinHostPort(store.Host, strconv.Itoa(int(store.Port)))
}

// actorAdminHosts are the hosts the configuration of the operation's runtime
// lets every actor reach.
func (woc *wfOperationCtx) actorAdminHosts() actors.AdminHosts {
	return validate.ActorAdminHosts(woc.actorSettings.Config)
}

// actorArtifactRepositoryRefusal says why actor templates cannot use the
// workflow's artifact repository, or is nil: it must be S3, with an
// endpoint, which signed URLs keep, and access keys, as a URL signed with a
// session token expires with the token, which can be long before the step
// ends.
func (woc *wfOperationCtx) actorArtifactRepositoryRefusal() error {
	repo := woc.artifactRepository
	if woc.actorCalls == nil || repo == nil {
		return nil
	}
	if repo.S3 == nil {
		return fmt.Errorf("artifact repository %q is %s; artifacts and archived logs other than s3 are not supported for actor templates", woc.artifactRepositoryName(), cmp.Or(repo.ToArtifactLocation().Kind(), "not s3"))
	}
	if repo.S3.Endpoint == "" {
		return fmt.Errorf("artifact repository %q has no endpoint: actor steps need an S3 endpoint; set endpoint, e.g. s3.<region>.amazonaws.com", woc.artifactRepositoryName())
	}
	if repo.S3.SessionTokenSecret != nil {
		return fmt.Errorf("artifact repository %q has a sessionTokenSecret: actor steps need access keys without a session token, as a URL signed with one expires with the token", woc.artifactRepositoryName())
	}
	if _, err := actors.CheckS3Store(repo.S3.S3Bucket, woc.actorAdminHosts()); err != nil {
		return fmt.Errorf("artifact repository %q: %w", woc.artifactRepositoryName(), err)
	}
	return nil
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
