package validate

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	apiv1 "k8s.io/api/core/v1"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/errors"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// ActorRuntimeInfo is what validation needs to know about the workflow
// controller's actor runtime: whether one is configured, which namespaces
// may run actor steps, and how large their actors may be.
type ActorRuntimeInfo struct {
	// Configured says whether the workflow controller has an actor runtime.
	Configured bool
	// Reason says why there is no actor runtime when the `actors` key is
	// set but cannot be used.
	Reason string
	// Namespaces maps namespaces whose workflows may run actor steps to
	// their actor size caps.
	Namespaces map[string]ActorNamespaceLimits
	// AnyNamespace, if set, returns the caps of a namespace not in
	// Namespaces, which may then run actor steps too: actors.substrate.atespaces
	// maps every namespace.
	AnyNamespace func(namespace string) ActorNamespaceLimits
	// Substrate is actors.substrate, whose egress hosts are S3 stores an
	// actor may reach.
	Substrate *config.SubstrateConfig
}

// namespace returns the caps of a namespace whose workflows may run actor
// steps, or false.
func (i *ActorRuntimeInfo) namespace(namespace string) (ActorNamespaceLimits, bool) {
	if limits, ok := i.Namespaces[namespace]; ok {
		return limits, true
	}
	if i.AnyNamespace != nil {
		return i.AnyNamespace(namespace), true
	}
	return ActorNamespaceLimits{}, false
}

// ActorNamespaceLimits are the sizes of a namespace's actors, and the worker
// pools its steps may pick.
type ActorNamespaceLimits struct {
	config.ActorLimit
	// WorkerPools are the names in actors.substrate.workerPools the
	// namespace's workflows may pick with the actor-pool annotation.
	WorkerPools []string
}

// ActorRuntimeFromConfig returns what validation knows of the actor runtime
// that cfg, the `actors` key of workflow-controller-configmap, describes: no
// `actors` key means no runtime, and an invalid one no runtime with the
// error as the reason.
func ActorRuntimeFromConfig(cfg *config.ActorsConfig) *ActorRuntimeInfo {
	if cfg == nil {
		return &ActorRuntimeInfo{}
	}
	if err := cfg.Validate(); err != nil {
		return &ActorRuntimeInfo{Reason: err.Error()}
	}
	info := &ActorRuntimeInfo{Configured: true, Namespaces: map[string]ActorNamespaceLimits{}, Substrate: cfg.Substrate}
	limitsOf := func(namespace string) ActorNamespaceLimits {
		return ActorNamespaceLimits{ActorLimit: cfg.Limits.For(namespace), WorkerPools: cfg.Substrate.WorkerPoolsFor(namespace)}
	}
	if cfg.Substrate.MapsAnyNamespace() {
		info.AnyNamespace = limitsOf
		return info
	}
	for namespace := range cfg.Substrate.Atespaces {
		info.Namespaces[namespace] = limitsOf(namespace)
	}
	return info
}

// ActorRuntimeNotConfiguredMessage refuses an actor template when the
// workflow controller has no actor runtime.
const ActorRuntimeNotConfiguredMessage = "actor templates are not available: the workflow controller has no actor runtime configured (actors.substrate in workflow-controller-configmap)"

// ActorImageNotPinnedMessage refuses the actor image of template, which is
// not pinned by digest.
func ActorImageNotPinnedMessage(template, image string) string {
	name, _, _ := strings.Cut(image, "@")
	return fmt.Sprintf("templates.%s.actor.image %q must be pinned by digest, for example %s@sha256:<digest>", template, image, name)
}

// ActorNamespaceNotMappedMessage refuses actor templates in a namespace
// that the actor runtime does not map to an atespace.
func ActorNamespaceNotMappedMessage(namespace string) string {
	return fmt.Sprintf("actor templates are not available in namespace %q: it is not mapped to an atespace in actors.substrate.atespaces", namespace)
}

// actorRuntimeNotConfigured is ActorRuntimeNotConfiguredMessage, with the
// reason the runtime is missing if one is known.
func actorRuntimeNotConfigured(reason string) error {
	msg := ActorRuntimeNotConfiguredMessage
	if reason != "" {
		msg += ": " + reason
	}
	return errors.New(errors.CodeBadRequest, msg)
}

// isTemplated says whether s holds a template variable, so its value is only
// known at run time.
func isTemplated(s string) bool {
	return strings.Contains(s, "{{")
}

// jsonFieldName is the JSON name of a struct field.
func jsonFieldName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	return name
}

// recordTemplate notes what the workflow-wide actor checks need to know
// about tmpl, a template the workflow runs.
func (tctx *templateValidationCtx) recordTemplate(tmpl *wfv1.Template) {
	if tmpl.Actor != nil {
		tctx.hasActorTemplate = true
	}
}

// validateActorTemplate checks an actor template as written: the choices it
// makes first, then what is not implemented yet, then what depends on the
// controller's configuration.
func (tctx *templateValidationCtx) validateActorTemplate(tmpl *wfv1.Template) error {
	for _, check := range []func(*wfv1.Template) error{
		checkActorCreation,
		checkActorImage,
		checkActorEnv,
		checkActorResources,
		checkActorTemplateFields,
		checkActorNotImplemented,
		tctx.checkActorRuntime,
	} {
		if err := check(tmpl); err != nil {
			return err
		}
	}
	return nil
}

// checkActorCreation checks the command and the fields that say how the
// actor is created.
func checkActorCreation(tmpl *wfv1.Template) error {
	a := tmpl.Actor
	prefix := "templates." + tmpl.Name + ".actor"
	if len(a.Command) == 0 {
		return errors.Errorf(errors.CodeBadRequest, "%s.command is required", prefix)
	}
	if a.Key == "" && a.ForkFrom == "" && a.Image == "" {
		return errors.Errorf(errors.CodeBadRequest, "%s.image is required when the step has neither actor.key nor actor.forkFrom", prefix)
	}
	if a.Image == "" && hasActorResources(a.Resources) {
		return errors.Errorf(errors.CodeBadRequest, "%s.resources can only be set with actor.image: the size is fixed when the actor is created", prefix)
	}
	if a.ForkFrom != "" && a.Image != "" {
		return errors.Errorf(errors.CodeBadRequest, "%s.image cannot be used with actor.forkFrom: a fork copies its source's image", prefix)
	}
	if a.ForkFrom != "" && a.ForkFrom == a.Key {
		return errors.Errorf(errors.CodeBadRequest, "%s.forkFrom must differ from actor.key", prefix)
	}
	return nil
}

func hasActorResources(r apiv1.ResourceRequirements) bool {
	return len(r.Limits) > 0 || len(r.Requests) > 0 || len(r.Claims) > 0
}

// checkActorImage checks that a literal image is pinned by digest. A
// templated one is checked by the controller once substituted.
func checkActorImage(tmpl *wfv1.Template) error {
	image := tmpl.Actor.Image
	if image == "" || isTemplated(image) || config.CheckImageDigest(image) == nil {
		return nil
	}
	return errors.New(errors.CodeBadRequest, ActorImageNotPinnedMessage(tmpl.Name, image))
}

// checkActorEnv refuses env values from a source.
func checkActorEnv(tmpl *wfv1.Template) error {
	for i, e := range tmpl.Actor.Env {
		if e.ValueFrom != nil {
			return errors.Errorf(errors.CodeBadRequest, "templates.%s.actor.env[%d].valueFrom is not supported for actor templates: the sandbox holds no credentials", tmpl.Name, i)
		}
	}
	return nil
}

// checkActorResources refuses resources other than cpu and memory.
func checkActorResources(tmpl *wfv1.Template) error {
	r := tmpl.Actor.Resources
	var found []string
	for _, list := range []apiv1.ResourceList{r.Limits, r.Requests} {
		for name := range list {
			if name != apiv1.ResourceCPU && name != apiv1.ResourceMemory && !slices.Contains(found, string(name)) {
				found = append(found, string(name))
			}
		}
	}
	if len(r.Claims) > 0 {
		found = append(found, "claims")
	}
	if len(found) == 0 {
		return nil
	}
	slices.Sort(found)
	return errors.Errorf(errors.CodeBadRequest, "templates.%s.actor.resources: only cpu and memory are supported for actor templates, found %s", tmpl.Name, strings.Join(found, ", "))
}

// actorPodFields are the template fields, by JSON name, that only a pod can
// honour, so an actor template refuses them. The tests' actorFieldPolicies
// has a decision for every field that can reach an actor step.
var actorPodFields = map[string]bool{
	"nodeSelector":       true,
	"affinity":           true,
	"metadata":           true,
	"daemon":             true,
	"volumes":            true,
	"initContainers":     true,
	"sidecars":           true,
	"parallelism":        true,
	"failFast":           true,
	"tolerations":        true,
	"schedulerName":      true,
	"priorityClassName":  true,
	"serviceAccountName": true,
	"executor":           true,
	"hostAliases":        true,
	"securityContext":    true,
	"podSpecPatch":       true,
	"podResources":       true,
	"resourceClaims":     true,
	"pool":               true,
}

// checkActorTemplateFields refuses the template fields an actor step can't
// honour.
func checkActorTemplateFields(tmpl *wfv1.Template) error {
	v := reflect.ValueOf(tmpl).Elem()
	for i := range v.NumField() {
		name := jsonFieldName(v.Type().Field(i))
		if actorPodFields[name] && !v.Field(i).IsZero() {
			return errors.Errorf(errors.CodeBadRequest, "templates.%s.%s is not supported for actor templates", tmpl.Name, name)
		}
	}
	if tmpl.AutomountServiceAccountToken != nil && *tmpl.AutomountServiceAccountToken {
		return errors.Errorf(errors.CodeBadRequest, "templates.%s.automountServiceAccountToken: true is not supported for actor templates: no token enters the sandbox", tmpl.Name)
	}
	if tmpl.RetryStrategy != nil && tmpl.RetryStrategy.Affinity != nil {
		return errors.Errorf(errors.CodeBadRequest, "templates.%s.retryStrategy.affinity is not supported for actor templates", tmpl.Name)
	}
	return nil
}

// checkActorNotImplemented refuses what actor templates don't support:
// literal artifact locations other than s3, other than raw input artifacts,
// and memoize.
func checkActorNotImplemented(tmpl *wfv1.Template) error {
	prefix := "templates." + tmpl.Name
	if tmpl.ArchiveLocation != nil {
		if err := checkActorArtifactKind(prefix+".archiveLocation", tmpl.ArchiveLocation); err != nil {
			return err
		}
	}
	for _, art := range tmpl.Inputs.Artifacts {
		// A raw input artifact's data is in the template, so it needs no
		// store.
		if art.Raw != nil {
			continue
		}
		if err := checkActorArtifactKind(prefix+".inputs.artifacts."+art.Name, &art.ArtifactLocation); err != nil {
			return err
		}
	}
	for _, art := range tmpl.Outputs.Artifacts {
		if err := checkActorArtifactKind(prefix+".outputs.artifacts."+art.Name, &art.ArtifactLocation); err != nil {
			return err
		}
	}
	if tmpl.Memoize != nil {
		return errors.Errorf(errors.CodeBadRequest, "%s.memoize is not implemented yet for actor templates", prefix)
	}
	return nil
}

// checkActorArtifactKind refuses a literal artifact location other than s3.
// An artifact without a location uses the artifact repository, which is
// checked once resolved.
func checkActorArtifactKind(path string, l *wfv1.ArtifactLocation) error {
	kind := l.Kind()
	if kind == "" || kind == "s3" {
		return nil
	}
	return errors.Errorf(errors.CodeBadRequest, "%s: %s artifacts are not implemented yet for actor templates; only s3, and raw for inputs, are supported", path, kind)
}

// checkActorRuntime runs the checks that depend on the controller's actor
// runtime: that one is configured, that its artifacts' S3 stores can be
// reached, that the namespace is mapped to an
// atespace, and that the actor's size and worker pool are allowed. They are
// skipped when the runtime is unknown, as in offline lint, and for
// WorkflowTemplates and ClusterWorkflowTemplates, which may be stored before
// the runtime is set up. The namespace checks are skipped when the namespace
// isn't known yet.
func (tctx *templateValidationCtx) checkActorRuntime(tmpl *wfv1.Template) error {
	rt := tctx.ActorRuntime
	if rt == nil || tctx.WorkflowTemplateValidation {
		return nil
	}
	if !rt.Configured {
		return actorRuntimeNotConfigured(rt.Reason)
	}
	if err := checkActorStores(tmpl, rt.Substrate); err != nil {
		return err
	}
	if tctx.wf == nil || tctx.wf.Namespace == "" {
		return nil
	}
	namespace := tctx.wf.Namespace
	limits, ok := rt.namespace(namespace)
	if !ok {
		return errors.New(errors.CodeBadRequest, ActorNamespaceNotMappedMessage(namespace))
	}
	for _, name := range []apiv1.ResourceName{apiv1.ResourceCPU, apiv1.ResourceMemory} {
		q, field, ok := actors.SizeField(tmpl.Actor.Resources, name)
		if !ok {
			continue
		}
		if limit, over := limits.Exceeds(name, q); over {
			return errors.Errorf(errors.CodeBadRequest, "templates.%s.actor.resources.%s.%s %s exceeds the maximum actor size for namespace %q (max %s: %s)", tmpl.Name, field, name, q.String(), namespace, name, limit.String())
		}
	}
	return tctx.checkActorPool(tmpl, namespace, limits.WorkerPools)
}

// checkActorStores refuses an artifact whose literal S3 endpoint no signed URL
// works with, given the admin's egress rules. Whether an endpoint is one
// actors may reach at all depends on the artifact repository, so the
// controller checks that at the workflow's first reconcile, with the archive
// location, and before a step starts for what is substituted.
func checkActorStores(tmpl *wfv1.Template, substrate *config.SubstrateConfig) error {
	check := func(kind string, artifacts wfv1.Artifacts) error {
		for _, art := range artifacts {
			if art.S3 == nil || art.S3.Endpoint == "" || isTemplated(art.S3.Endpoint+art.S3.Bucket) {
				continue
			}
			if _, err := actors.S3StoreEgress(art.S3.S3Bucket, substrate); err != nil {
				return errors.Errorf(errors.CodeBadRequest, "templates.%s.%s.artifacts.%s: %v", tmpl.Name, kind, art.Name, err)
			}
		}
		return nil
	}
	if err := check("inputs", tmpl.Inputs.Artifacts); err != nil {
		return err
	}
	return check("outputs", tmpl.Outputs.Artifacts)
}

// checkActorPool refuses a literal actor-pool annotation, on the template or
// the workflow, that names a worker pool the namespace may not pick. A
// templated one is checked when the actor is created.
func (tctx *templateValidationCtx) checkActorPool(tmpl *wfv1.Template, namespace string, allowed []string) error {
	pool := actors.PoolOf(tctx.wf.GetAnnotations(), tmpl.Annotations)
	if pool == "" || isTemplated(pool) || slices.Contains(allowed, pool) {
		return nil
	}
	may := "no named worker pool"
	if len(allowed) > 0 {
		may = strings.Join(allowed, ", ")
	}
	return errors.Errorf(errors.CodeBadRequest, "templates.%s: worker pool %q (%s) is not one that namespace %q may use: it may use %s, in actors.substrate.workerPools", tmpl.Name, pool, common.AnnotationKeyActorPool, namespace, may)
}

// validateActorSteps runs the checks that need every template the workflow
// runs, once they have all been validated. spec.templateDefaults.actor is
// refused only on a workflow with an actor template, so pod-only workflows
// are never refused for it. submitted are the workflow specs the user
// wrote: the workflow's own and its workflowTemplateRef's.
// workflowDefaults.spec.templateDefaults.actor is dropped at config load
// instead.
func (tctx *templateValidationCtx) validateActorSteps(submitted []*wfv1.WorkflowSpec) error {
	for _, spec := range submitted {
		if err := checkActorGC(spec.ActorGC); err != nil {
			return err
		}
	}
	if !tctx.hasActorTemplate {
		return nil
	}
	for _, spec := range submitted {
		if spec.TemplateDefaults != nil && spec.TemplateDefaults.Actor != nil {
			return errors.New(errors.CodeBadRequest, "spec.templateDefaults.actor is not supported: set actor fields on each template")
		}
	}
	return nil
}

// checkActorGC refuses an actorGC strategy other than OnWorkflowCompletion
// and Retain.
func checkActorGC(gc *wfv1.ActorGC) error {
	if gc == nil {
		return nil
	}
	switch gc.Strategy {
	case "", wfv1.ActorGCOnWorkflowCompletion, wfv1.ActorGCRetain:
		return nil
	}
	return errors.Errorf(errors.CodeBadRequest, "spec.actorGC.strategy %q is not supported: use %s or %s", gc.Strategy, wfv1.ActorGCOnWorkflowCompletion, wfv1.ActorGCRetain)
}
