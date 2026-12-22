package validate

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/errors"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/template"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/fieldtable"
	"github.com/argoproj/argo-workflows/v4/workflow/templateresolution"
)

// ActorRuntimeInfo is what validation needs to know about the workflow
// controller's actor runtime.
type ActorRuntimeInfo struct {
	// Configured says whether the workflow controller has an actor runtime.
	Configured bool
	// AdminHosts are the hosts the runtime's configuration lets every actor
	// reach, which an S3 store may be on.
	AdminHosts actors.AdminHosts
	// MaxSize is actors.limits.max, the largest size an actor template may
	// ask for.
	MaxSize config.ActorSize
}

// ActorRuntimeFromConfig returns what validation knows of the actor runtime
// that cfg, a valid actors configuration, describes: a nil cfg means no
// runtime.
func ActorRuntimeFromConfig(cfg *config.ActorsConfig) *ActorRuntimeInfo {
	if cfg == nil {
		return &ActorRuntimeInfo{}
	}
	return &ActorRuntimeInfo{Configured: true, AdminHosts: ActorAdminHosts(cfg), MaxSize: cfg.Limits.Max}
}

// ActorAdminHosts are the hosts cfg lets every actor reach.
func ActorAdminHosts(cfg *config.ActorsConfig) actors.AdminHosts {
	key, admits := cfg.AdminHosts()
	return actors.AdminHosts{Key: key, Admits: admits}
}

// ActorRuntimeNotConfiguredMessage refuses an actor template when the
// workflow controller has no actor runtime.
const ActorRuntimeNotConfiguredMessage = "actor templates are not available: the workflow controller has no actor runtime (actors.substrate in workflow-controller-configmap)"

// ActorMemoizeMessage refuses memoize on the actor template template.
func ActorMemoizeMessage(template string) string {
	return fmt.Sprintf("templates.%s.memoize is not supported for actor templates", template)
}

// ActorImageNotPinnedMessage refuses the actor image of template, which is
// not pinned by digest.
func ActorImageNotPinnedMessage(template, image string) string {
	repo, _, _ := strings.Cut(image, "@")
	return fmt.Sprintf("templates.%s.actor.image %q must be pinned by digest, for example %s@sha256:<digest>", template, image, repo)
}

// isTemplated says whether s holds a template variable, so its value is only
// known at run time. In an inline template, its parent's variables are already
// placeholders.
func isTemplated(s string) bool {
	return strings.Contains(s, "{{") || strings.Contains(s, template.PlaceholderPrefix)
}

// validateActorTemplate checks an actor template as written: the choices it
// makes first, then what is not supported, then what depends on the
// controller's configuration.
func (tctx *templateValidationCtx) validateActorTemplate(tmpl *wfv1.Template) error {
	for _, check := range []func(*wfv1.Template) error{
		checkActorCreation,
		checkActorImage,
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

func hasActorResources(r *wfv1.ActorResourceRequirements) bool {
	return r != nil && (r.Limits.CPU != nil || r.Limits.Memory != nil)
}

// checkActorImage checks that a literal image is pinned by digest. A
// templated one is only known once substituted, so it is not checked here.
func checkActorImage(tmpl *wfv1.Template) error {
	image := tmpl.Actor.Image
	if image == "" || isTemplated(image) || config.CheckImageDigest(image) == nil {
		return nil
	}
	return errors.New(errors.CodeBadRequest, ActorImageNotPinnedMessage(tmpl.Name, image))
}

// checkActorResources refuses a cpu or memory that isn't more than 0.
func checkActorResources(tmpl *wfv1.Template) error {
	r := tmpl.Actor.Resources
	if r == nil {
		return nil
	}
	for _, limit := range []struct {
		name  string
		value *resource.Quantity
	}{{"cpu", r.Limits.CPU}, {"memory", r.Limits.Memory}} {
		if limit.value != nil && limit.value.Sign() <= 0 {
			return errors.Errorf(errors.CodeBadRequest, "templates.%s.actor.resources.limits.%s must be more than 0, got %s", tmpl.Name, limit.name, limit.value.String())
		}
	}
	return nil
}

// actorFieldClass is what an actor template does with a template field.
type actorFieldClass int

const (
	// actorAllowed fields work for an actor step, as for a pod step or with
	// their documented actor meaning.
	actorAllowed actorFieldClass = iota + 1
	// actorPodOnly fields only a pod can honour: an actor template refuses
	// them when set.
	actorPodOnly
	// actorOtherType fields are another template type's, refused by
	// validateTemplateType.
	actorOtherType
	// actorOwnCheck fields are refused, in part or whole, by a check of their
	// own.
	actorOwnCheck
)

// actorField classifies one field for actor templates.
type actorField struct {
	class actorFieldClass
	// fields classifies a struct field's fields one by one. It replaces
	// class.
	fields map[string]actorField
}

func (f actorField) Nested() map[string]actorField { return f.fields }

var (
	actorAllowedField   = actorField{class: actorAllowed}
	actorPodOnlyField   = actorField{class: actorPodOnly}
	actorOtherTypeField = actorField{class: actorOtherType}
	actorOwnCheckField  = actorField{class: actorOwnCheck}
)

// actorTemplateFields classifies every Template field for actor templates.
// TestActorTemplateFieldsCoverTemplate fails when a field has no entry, so no
// new field reaches an actor step without a decision.
var actorTemplateFields = map[string]actorField{
	"Name":                         actorAllowedField,
	"Inputs":                       actorAllowedField, // artifacts: s3, and raw, only (checkActorNotImplemented)
	"Outputs":                      actorAllowedField, // artifacts: s3 only (checkActorNotImplemented)
	"NodeSelector":                 actorPodOnlyField,
	"Affinity":                     actorPodOnlyField,
	"Metadata":                     actorPodOnlyField,
	"Daemon":                       actorPodOnlyField,
	"Steps":                        actorOtherTypeField,
	"Container":                    actorOtherTypeField,
	"ContainerSet":                 actorOtherTypeField,
	"Script":                       actorOtherTypeField,
	"Resource":                     actorOtherTypeField,
	"DAG":                          actorOtherTypeField,
	"Suspend":                      actorOtherTypeField,
	"Data":                         actorOtherTypeField,
	"HTTP":                         actorOtherTypeField,
	"Plugin":                       actorOtherTypeField,
	"Actor":                        actorAllowedField,
	"Volumes":                      actorPodOnlyField,
	"InitContainers":               actorPodOnlyField,
	"Sidecars":                     actorPodOnlyField,
	"ArchiveLocation":              actorAllowedField, // s3 only (checkActorNotImplemented)
	"ActiveDeadlineSeconds":        actorAllowedField,
	"RetryStrategy":                {fields: actorRetryStrategyFields},
	"Parallelism":                  actorPodOnlyField,
	"FailFast":                     actorPodOnlyField,
	"Tolerations":                  actorPodOnlyField,
	"SchedulerName":                actorPodOnlyField,
	"PriorityClassName":            actorPodOnlyField,
	"ServiceAccountName":           actorPodOnlyField,
	"AutomountServiceAccountToken": actorOwnCheckField, // true is refused (checkActorTemplateFields)
	"Executor":                     actorPodOnlyField,
	"HostAliases":                  actorPodOnlyField,
	"SecurityContext":              actorPodOnlyField,
	"PodSpecPatch":                 actorPodOnlyField,
	"Metrics":                      actorAllowedField,
	"Synchronization":              actorAllowedField,
	"Memoize":                      actorOwnCheckField, // refused (checkActorNotImplemented)
	"Timeout":                      actorAllowedField,
	"Annotations":                  actorAllowedField,
	"PendingTimeout":               actorAllowedField,
	"PodResources":                 actorPodOnlyField,
	"ResourceClaims":               actorPodOnlyField,
	"Pool":                         actorPodOnlyField,
}

var actorRetryStrategyFields = map[string]actorField{
	"Limit":       actorAllowedField,
	"RetryPolicy": actorAllowedField,
	"Backoff":     actorAllowedField,
	"Affinity":    actorPodOnlyField,
	"Expression":  actorAllowedField,
}

// checkActorTemplateFields refuses the template fields an actor step can't
// honour.
func checkActorTemplateFields(tmpl *wfv1.Template) error {
	w := fieldtable.Walker[actorField]{
		Unclassified: func(typ reflect.Type, name string) error {
			return fmt.Errorf("%s.%s has no actor classification: say in workflow/validate/actor.go what an actor template does with it", typ, name)
		},
		Visit: func(path string, f actorField, src, _ reflect.Value) error {
			if f.class == actorPodOnly && !fieldtable.IsUnset(src) {
				return errors.Errorf(errors.CodeBadRequest, "%s is not supported for actor templates", path)
			}
			return nil
		},
	}
	if err := w.Walk("templates."+tmpl.Name, actorTemplateFields, reflect.ValueOf(tmpl).Elem(), reflect.Value{}); err != nil {
		return err
	}
	if ptr.Deref(tmpl.AutomountServiceAccountToken, false) {
		return errors.Errorf(errors.CodeBadRequest, "templates.%s.automountServiceAccountToken: true is not supported for actor templates: no token enters the sandbox", tmpl.Name)
	}
	return nil
}

// checkActorNotImplemented refuses what actor templates don't support:
// literal artifact locations other than s3, other than raw input artifacts,
// and memoize. validateActorSteps refuses memoize from templateDefaults.
func checkActorNotImplemented(tmpl *wfv1.Template) error {
	prefix := "templates." + tmpl.Name
	if tmpl.ArchiveLocation != nil {
		if err := checkActorArtifactKind(prefix+".archiveLocation", tmpl.ArchiveLocation); err != nil {
			return err
		}
	}
	for kind, art := range actors.StoredArtifacts(tmpl) {
		if err := checkActorArtifactKind(prefix+"."+kind+".artifacts."+art.Name, &art.ArtifactLocation); err != nil {
			return err
		}
	}
	if tmpl.Memoize != nil {
		return errors.New(errors.CodeBadRequest, ActorMemoizeMessage(tmpl.Name))
	}
	return nil
}

// checkActorArtifactKind refuses a literal artifact location other than s3.
// An artifact without a location uses the artifact repository, which validation
// doesn't know.
func checkActorArtifactKind(path string, l *wfv1.ArtifactLocation) error {
	kind := l.Kind()
	if kind == "" || kind == "s3" {
		return nil
	}
	return errors.Errorf(errors.CodeBadRequest, "%s: %s artifacts are not supported for actor templates; only s3, and raw for inputs, are supported", path, kind)
}

// checkActorRuntime runs the checks that depend on the controller's actor
// runtime: that one is configured, that the literal S3 endpoints of its
// artifacts work with signed URLs (checkActorStores), and that its size is
// within actors.limits.max. They are skipped when the runtime is unknown, as
// in lint and the Argo Server.
func (tctx *templateValidationCtx) checkActorRuntime(tmpl *wfv1.Template) error {
	rt := tctx.ActorRuntime
	if rt == nil {
		return nil
	}
	if !rt.Configured {
		return errors.New(errors.CodeBadRequest, ActorRuntimeNotConfiguredMessage)
	}
	if err := checkActorStores(tmpl, rt.AdminHosts); err != nil {
		return err
	}
	return CheckActorSize(tmpl, rt.MaxSize)
}

// CheckActorSize refuses an actor template whose cpu or memory is more than
// maxSize allows. A template that sets none gets the default size, which the
// configuration keeps within it. The controller checks it again as each step
// starts, for a template whose size it knows only then.
func CheckActorSize(tmpl *wfv1.Template, maxSize config.ActorSize) error {
	r := tmpl.Actor.Resources
	if r == nil {
		return nil
	}
	for _, size := range []struct {
		name  apiv1.ResourceName
		value *resource.Quantity
	}{{apiv1.ResourceCPU, r.Limits.CPU}, {apiv1.ResourceMemory, r.Limits.Memory}} {
		if size.value == nil {
			continue
		}
		if limit, over := maxSize.Exceeds(size.name, *size.value); over {
			return errors.Errorf(errors.CodeBadRequest, "templates.%s.actor.resources.limits.%s %s exceeds the maximum actor size (actors.limits.max.%s: %s)", tmpl.Name, size.name, size.value.String(), size.name, limit.String())
		}
	}
	return nil
}

// checkActorStores refuses an artifact whose literal S3 endpoint no signed URL
// works with, given admin, the hosts the configuration lists. Whether an
// endpoint is one actors may reach at all depends on the artifact repository,
// and a templated one is only known once substituted, so neither is checked
// here.
func checkActorStores(tmpl *wfv1.Template, admin actors.AdminHosts) error {
	for kind, art := range actors.StoredArtifacts(tmpl) {
		if art.S3 == nil || art.S3.Endpoint == "" || isTemplated(art.S3.Endpoint+art.S3.Bucket+art.S3.Region) {
			continue
		}
		if _, err := actors.CheckS3Store(art.S3.S3Bucket, admin); err != nil {
			return errors.Errorf(errors.CodeBadRequest, "templates.%s.%s.artifacts.%s: %v", tmpl.Name, kind, art.Name, err)
		}
	}
	return nil
}

// Two steps that write the actor of one key must be ordered, or whichever
// starts second fails. checkStepActorKeys and checkDAGActorKeys refuse two
// direct steps of a template that break this in every run of the template,
// which the controller would otherwise find only once the first has run.
// What may work is left to the controller: a key with a parameter, a step
// with a condition or a loop, one whose failure is tolerated, and steps of
// nested templates.

// certainActorKey is the literal key of the actor a step of tmpl writes, or ""
// if it has none, or if the step may not run once or may fail harmlessly.
func certainActorKey(tmpl *wfv1.Template, when string, loops bool, continueOn *wfv1.ContinueOn) string {
	if tmpl == nil || tmpl.Actor == nil || isTemplated(tmpl.Actor.Key) || when != "" || loops || continueOn != nil {
		return ""
	}
	return tmpl.Actor.Key
}

func unorderedActorKeyError(tmplName, a, b, key string) error {
	return errors.Errorf(errors.CodeBadRequest, "templates.%s: %q and %q use the same actor.key %q, and neither runs after the other: order them by depends or by steps order, or use actor.forkFrom for a step that only reads the actor", tmplName, a, b, key)
}

// checkStepActorKeys refuses two steps of one step group that write one key.
func checkStepActorKeys(tmplName string, group []wfv1.WorkflowStep, resolved map[string]*wfv1.Template) error {
	writers := map[string]string{}
	for _, step := range group {
		key := certainActorKey(resolved[step.Name], step.When, step.ShouldExpand(), step.ContinueOn)
		if key == "" {
			continue
		}
		if other, ok := writers[key]; ok {
			return unorderedActorKeyError(tmplName, other, step.Name, key)
		}
		writers[key] = step.Name
	}
	return nil
}

// checkDAGActorKeys refuses two tasks that write one key when neither depends
// on the other. It checks only a DAG that runs all its tasks or fails: with a
// target, continueOn, or a depends on more than tasks having succeeded, two
// tasks may exclude each other, or one's failure be handled.
func checkDAGActorKeys(ctx context.Context, tmpl *wfv1.Template, dctx *dagValidationContext, resolved map[string]*wfv1.Template) error {
	if tmpl.DAG.Target != "" || slices.ContainsFunc(tmpl.DAG.Tasks, func(t wfv1.DAGTask) bool {
		return t.ContinueOn != nil || strings.ContainsAny(t.Depends, ".|!")
	}) {
		return nil
	}
	// The tasks are sorted, each after those it depends on. So a writer that
	// depends on the one before it runs after all the earlier ones.
	writers := map[string]string{}
	for _, task := range tmpl.DAG.Tasks {
		key := certainActorKey(resolved[task.Name], task.When, task.ShouldExpand(), nil)
		if key == "" {
			continue
		}
		if other, ok := writers[key]; ok && !slices.Contains(common.GetTaskAncestry(ctx, dctx, task.Name), other) {
			return unorderedActorKeyError(tmpl.Name, other, task.Name, key)
		}
		writers[key] = task.Name
	}
	return nil
}

// validateHookActors checks the actor templates that hooks run, which no
// other check reaches when a hook names a template of another
// WorkflowTemplate. It checks only actor templates, at any depth, so no hook
// that runs only pods is refused for it. A template that can't be found, as
// when its templateRef holds a variable, is left to the controller, which finds
// out when the hook runs. exit is the exit hook, which may come from the
// deprecated onExit instead of hooks, or nil.
func (tctx *templateValidationCtx) validateHookActors(ctx context.Context, tmplCtx *templateresolution.TemplateContext, hooks wfv1.LifecycleHooks, exit *wfv1.LifecycleHook) error {
	for _, name := range slices.Sorted(maps.Keys(hooks)) {
		hook := hooks[name]
		if err := tctx.validateReachedActors(ctx, tmplCtx, common.HookTemplateHolder(&hook)); err != nil {
			return errors.Errorf(errors.CodeBadRequest, "hooks.%s %s", name, err)
		}
	}
	if exit != nil {
		if err := tctx.validateReachedActors(ctx, tmplCtx, common.HookTemplateHolder(exit)); err != nil {
			return errors.Errorf(errors.CodeBadRequest, "onExit %s", err)
		}
	}
	return nil
}

// validateReachedActors runs validateActorTemplate on every actor template
// that holder's template is or runs, through steps, DAG tasks and their hooks.
func (tctx *templateValidationCtx) validateReachedActors(ctx context.Context, tmplCtx *templateresolution.TemplateContext, holder wfv1.TemplateReferenceHolder) error {
	tmpl := holder.GetTemplate()
	if tmpl == nil {
		// A named template is checked once, which also ends a recursion.
		name, id := holder.GetTemplateName(), tmplCtx.GetTemplateScope()+"/"+holder.GetTemplateName()
		if ref := holder.GetTemplateRef(); ref != nil {
			name, id = ref.Template, fmt.Sprintf("templateRef/%t/%s/%s", ref.ClusterScope, ref.Name, ref.Template)
		}
		if tctx.reachedByHooks[id] {
			return nil
		}
		tctx.reachedByHooks[id] = true
		// Not ResolveTemplate, which stores the template in the workflow.
		holderCtx, err := tmplCtx.WithTemplateHolder(ctx, holder)
		if err == nil {
			tmplCtx = holderCtx
			tmpl, err = tmplCtx.GetTemplateByName(ctx, name)
		}
		if err != nil {
			logging.RequireLoggerFromContext(ctx).WithField("template", id).WithError(err).Warn(ctx, "not checking a hook's template for actor templates: it can't be looked up")
			return nil
		}
	}
	if tmpl.Actor != nil {
		tctx.hasActorTemplate = true
		return tctx.validateActorTemplate(tmpl)
	}
	check := func(holder wfv1.TemplateReferenceHolder, hooks wfv1.LifecycleHooks, exit *wfv1.LifecycleHook) error {
		if err := tctx.validateReachedActors(ctx, tmplCtx, holder); err != nil {
			return err
		}
		return tctx.validateHookActors(ctx, tmplCtx, hooks, exit)
	}
	for _, group := range tmpl.Steps {
		for _, step := range group.Steps {
			if err := check(&step, step.Hooks, step.GetExitHook(step.Arguments)); err != nil {
				return err
			}
		}
	}
	if tmpl.DAG != nil {
		for _, task := range tmpl.DAG.Tasks {
			if err := check(&task, task.Hooks, task.GetExitHook(task.Arguments)); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateActorSteps runs the checks that need every template the workflow
// runs, once they have all been validated. submitted are the workflow's own
// spec and its workflowTemplateRef's. In the controller, the spec of a workflow
// without a workflowTemplateRef already has the workflow defaults merged in. So
// all of these checks are only for a workflow with an actor template: a bad
// default never refuses a pod-only one.
// memoize is refused from the workflow defaults too: it would be merged into
// the actor templates, and a cache hit would skip a step whose actor later
// steps need.
func (tctx *templateValidationCtx) validateActorSteps(submitted []*wfv1.WorkflowSpec) error {
	if !tctx.hasActorTemplate {
		return nil
	}
	for _, spec := range submitted {
		if err := checkActorGC(spec.ActorGC); err != nil {
			return err
		}
		if spec.TemplateDefaults != nil && spec.TemplateDefaults.Actor != nil {
			return errors.New(errors.CodeBadRequest, "spec.templateDefaults.actor is not supported: set actor fields on each template")
		}
	}
	for _, spec := range tctx.workflowSpecLayers {
		if spec.TemplateDefaults != nil && spec.TemplateDefaults.Memoize != nil {
			return errors.New(errors.CodeBadRequest, "spec.templateDefaults.memoize is not supported for actor templates: set memoize on each template that is not an actor template")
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
