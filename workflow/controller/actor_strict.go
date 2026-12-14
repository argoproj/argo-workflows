package controller

import (
	"context"
	"maps"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-workflows/v4/errors"
	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/templateresolution"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
)

// The actor templates of a workflow are decoded strictly at its first
// reconcile (validate.StrictActorTemplates), from the workflow as the API
// server stored it, and so are those of the WorkflowTemplates and
// ClusterWorkflowTemplates its validation reads that hold an actor template.
// The typed clients drop an unknown field, so each of those is read again
// through the dynamic client.
//
// Beta. See
// https://github.com/argoproj/argo-workflows/issues/17931

// actorTemplateRefs records the WorkflowTemplates and
// ClusterWorkflowTemplates with an actor template that validation reads.
type actorTemplateRefs struct {
	workflowTemplates        map[string]bool
	clusterWorkflowTemplates map[string]bool
}

func newActorTemplateRefs() *actorTemplateRefs {
	return &actorTemplateRefs{workflowTemplates: map[string]bool{}, clusterWorkflowTemplates: map[string]bool{}}
}

func hasActorTemplate(templates []wfv1.Template) bool {
	return slices.ContainsFunc(templates, func(t wfv1.Template) bool { return t.Actor != nil })
}

// wrapWorkflowTemplates wraps getter to record what it returns.
func (r *actorTemplateRefs) wrapWorkflowTemplates(getter templateresolution.WorkflowTemplateNamespacedGetter) templateresolution.WorkflowTemplateNamespacedGetter {
	return recordingWorkflowTemplateGetter{getter, r}
}

// wrapClusterWorkflowTemplates wraps getter to record what it returns.
func (r *actorTemplateRefs) wrapClusterWorkflowTemplates(getter templateresolution.ClusterWorkflowTemplateGetter) templateresolution.ClusterWorkflowTemplateGetter {
	return recordingClusterWorkflowTemplateGetter{getter, r}
}

type recordingWorkflowTemplateGetter struct {
	templateresolution.WorkflowTemplateNamespacedGetter
	refs *actorTemplateRefs
}

func (g recordingWorkflowTemplateGetter) Get(ctx context.Context, name string) (*wfv1.WorkflowTemplate, error) {
	tmpl, err := g.WorkflowTemplateNamespacedGetter.Get(ctx, name)
	if err == nil && tmpl != nil && hasActorTemplate(tmpl.Spec.Templates) {
		g.refs.workflowTemplates[name] = true
	}
	return tmpl, err
}

type recordingClusterWorkflowTemplateGetter struct {
	templateresolution.ClusterWorkflowTemplateGetter
	refs *actorTemplateRefs
}

func (g recordingClusterWorkflowTemplateGetter) Get(ctx context.Context, name string) (*wfv1.ClusterWorkflowTemplate, error) {
	tmpl, err := g.ClusterWorkflowTemplateGetter.Get(ctx, name)
	if err == nil && tmpl != nil && hasActorTemplate(tmpl.Spec.Templates) {
		g.refs.clusterWorkflowTemplates[name] = true
	}
	return tmpl, err
}

// strictActorTemplates decodes strictly the actor templates of the recorded
// WorkflowTemplates and ClusterWorkflowTemplates, as the API server stored
// them. A refusal is a CodeBadRequest error.
func (woc *wfOperationCtx) strictActorTemplates(ctx context.Context, refs *actorTemplateRefs) error {
	for _, ref := range []struct {
		kind, plural, namespace string
		names                   map[string]bool
	}{
		{workflow.WorkflowTemplateKind, workflow.WorkflowTemplatePlural, woc.wf.Namespace, refs.workflowTemplates},
		{workflow.ClusterWorkflowTemplateKind, workflow.ClusterWorkflowTemplatePlural, "", refs.clusterWorkflowTemplates},
	} {
		resource := woc.controller.dynamicInterface.Resource(wfv1.SchemeGroupVersion.WithResource(ref.plural))
		for _, name := range slices.Sorted(maps.Keys(ref.names)) {
			un, err := resource.Namespace(ref.namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			if err := validate.StrictActorTemplates(un.Object); err != nil {
				return errors.Errorf(errors.CodeBadRequest, "%s %s: %v", ref.kind, name, err)
			}
		}
	}
	return nil
}
