package validate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

const actorNotImplemented = "templates.agent.actor: actor templates are not implemented yet"

// actorWorkflow returns a workflow whose entrypoint runs the actor template
// "agent" as a step.
func actorWorkflow() *wfv1.Workflow {
	return &wfv1.Workflow{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "actor-"},
		Spec: wfv1.WorkflowSpec{
			Entrypoint: "main",
			Templates: []wfv1.Template{
				{Name: "main", Steps: []wfv1.ParallelSteps{{Steps: []wfv1.WorkflowStep{{Name: "run", Template: "agent"}}}}},
				{Name: "agent", Actor: &wfv1.ActorTemplate{Key: "repo", Image: "my/agent@sha256:0000000000000000000000000000000000000000000000000000000000000000", Command: []string{"sh", "-c", "true"}}},
			},
		},
	}
}

// TestActorTemplateRefused checks every validation path refuses an actor
// template: lint, submit and the controller, for each kind that holds one.
func TestActorTemplateRefused(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	for name, opts := range map[string]Opts{
		"lint":       {Lint: true},
		"submit":     {Submit: true},
		"controller": {},
	} {
		t.Run("Workflow "+name, func(t *testing.T) {
			wf := actorWorkflow()
			assert.ErrorContains(t, Workflow(ctx, wftmplGetter, cwftmplGetter, wf, &wfv1.Workflow{}, opts), actorNotImplemented)
		})
	}

	t.Run("not reachable from the entrypoint", func(t *testing.T) {
		wf := actorWorkflow()
		wf.Spec.Templates[0].Steps = nil
		wf.Spec.Templates[0].Container = &apiv1.Container{Image: "alpine"}
		assert.ErrorContains(t, Workflow(ctx, wftmplGetter, cwftmplGetter, wf, nil, Opts{Submit: true}), actorNotImplemented)
	})

	t.Run("inline", func(t *testing.T) {
		wf := actorWorkflow()
		agent := wf.Spec.Templates[1]
		wf.Spec.Templates = wf.Spec.Templates[:1]
		wf.Spec.Templates[0].Steps[0].Steps[0] = wfv1.WorkflowStep{Name: "run", Inline: &agent}
		assert.ErrorContains(t, Workflow(ctx, wftmplGetter, cwftmplGetter, wf, nil, Opts{Submit: true}), actorNotImplemented)
	})

	t.Run("templateRef", func(t *testing.T) {
		wftmpl := &wfv1.WorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: "actor-library"}, Spec: actorWorkflow().Spec}
		wftmpl.Spec.Entrypoint = ""
		require.NoError(t, createWorkflowTemplate(ctx, wftmpl))
		defer func() { _ = deleteWorkflowTemplate(ctx, wftmpl.Name) }()
		wf := actorWorkflow()
		wf.Spec.Templates = wf.Spec.Templates[:1]
		wf.Spec.Templates[0].Steps[0].Steps[0] = wfv1.WorkflowStep{Name: "run", TemplateRef: &wfv1.TemplateRef{Name: wftmpl.Name, Template: "agent"}}
		require.ErrorContains(t, Workflow(ctx, wftmplGetter, cwftmplGetter, wf, nil, Opts{Submit: true}), actorNotImplemented)

		// And through workflowTemplateRef.
		wf = &wfv1.Workflow{Spec: wfv1.WorkflowSpec{Entrypoint: "main", WorkflowTemplateRef: &wfv1.WorkflowTemplateRef{Name: wftmpl.Name}}}
		assert.ErrorContains(t, Workflow(ctx, wftmplGetter, cwftmplGetter, wf, nil, Opts{Submit: true}), actorNotImplemented)
	})

	t.Run("WorkflowTemplate lint", func(t *testing.T) {
		wftmpl := &wfv1.WorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: "actor-lint"}, Spec: actorWorkflow().Spec}
		require.ErrorContains(t, WorkflowTemplate(ctx, wftmplGetter, cwftmplGetter, wftmpl, nil, Opts{Lint: true}), actorNotImplemented)
		wftmpl.Spec.Entrypoint = ""
		assert.ErrorContains(t, WorkflowTemplate(ctx, wftmplGetter, cwftmplGetter, wftmpl, nil, Opts{Lint: true}), actorNotImplemented)
	})

	t.Run("ClusterWorkflowTemplate lint", func(t *testing.T) {
		cwftmpl := &wfv1.ClusterWorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: "actor-lint"}, Spec: actorWorkflow().Spec}
		assert.ErrorContains(t, ClusterWorkflowTemplate(ctx, wftmplGetter, cwftmplGetter, cwftmpl, nil, Opts{Lint: true}), actorNotImplemented)
	})

	t.Run("CronWorkflow lint", func(t *testing.T) {
		cronWf := &wfv1.CronWorkflow{
			ObjectMeta: metav1.ObjectMeta{Name: "actor-cron"},
			Spec:       wfv1.CronWorkflowSpec{Schedules: []string{"* * * * *"}, WorkflowSpec: actorWorkflow().Spec},
		}
		assert.ErrorContains(t, CronWorkflow(ctx, wftmplGetter, cwftmplGetter, cronWf, nil), actorNotImplemented)
	})

	t.Run("with another template type", func(t *testing.T) {
		wf := actorWorkflow()
		wf.Spec.Templates[1].Container = &apiv1.Container{Image: "alpine"}
		assert.ErrorContains(t, Workflow(ctx, wftmplGetter, cwftmplGetter, wf, nil, Opts{Submit: true}), "multiple template types specified")
	})

	t.Run("without an actor", func(t *testing.T) {
		wf := actorWorkflow()
		wf.Spec.Templates[1].Actor = nil
		wf.Spec.Templates[1].Container = &apiv1.Container{Image: "alpine"}
		assert.NoError(t, Workflow(ctx, wftmplGetter, cwftmplGetter, wf, nil, Opts{Submit: true}))
	})
}
