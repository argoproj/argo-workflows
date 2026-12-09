package validate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// TestTemplateKindValidateTemplateType pins that a template must set
// exactly one template type, and the errors for none and for two.
func TestTemplateKindValidateTemplateType(t *testing.T) {
	for _, tmpl := range []wfv1.Template{
		{Container: &corev1.Container{}},
		{ContainerSet: &wfv1.ContainerSetTemplate{}},
		{Steps: []wfv1.ParallelSteps{}},
		{Script: &wfv1.ScriptTemplate{}},
		{Resource: &wfv1.ResourceTemplate{}},
		{DAG: &wfv1.DAGTemplate{}},
		{Suspend: &wfv1.SuspendTemplate{}},
		{Data: &wfv1.Data{}},
		{HTTP: &wfv1.HTTP{}},
		{Plugin: &wfv1.Plugin{}},
	} {
		require.NoError(t, validateTemplateType(&tmpl), tmpl.GetType())
	}
	require.EqualError(t, validateTemplateType(&wfv1.Template{Name: "t"}),
		"templates.t template type unspecified. choose one of: container, containerSet, steps, script, resource, dag, suspend, template, template ref")
	require.EqualError(t, validateTemplateType(&wfv1.Template{Name: "t", HTTP: &wfv1.HTTP{}, Plugin: &wfv1.Plugin{}}),
		"templates.t multiple template types specified. choose one of: container, containerSet, steps, script, resource, dag, suspend, template, template ref")
	require.EqualError(t, validateTemplateType(&wfv1.Template{Name: "t", Container: &corev1.Container{}, Suspend: &wfv1.SuspendTemplate{}}),
		"templates.t multiple template types specified. choose one of: container, containerSet, steps, script, resource, dag, suspend, template, template ref")
}

// TestTemplateKindOutputParameterValueFrom pins which template types require
// a particular valueFrom source on an output parameter: a container, script
// or container set needs a path; an HTTP template needs none of them.
func TestTemplateKindOutputParameterValueFrom(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := func(tmpl string) string {
		return `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: kinds
spec:
  entrypoint: main
  templates:
  - name: main
` + tmpl
	}
	require.NoError(t, validate(ctx, wf(`
    http:
      url: http://example.com
    outputs:
      parameters:
      - name: p
        valueFrom:
          expression: response.body
`)))
	require.ErrorContains(t, validate(ctx, wf(`
    container:
      image: busybox
    outputs:
      parameters:
      - name: p
        valueFrom:
          expression: "1"
`)), "templates.main.outputs.parameters.p.path must be specified for Container templates")
	require.ErrorContains(t, validate(ctx, wf(`
    script:
      image: busybox
      source: echo
    outputs:
      parameters:
      - name: p
        valueFrom:
          expression: "1"
`)), "templates.main.outputs.parameters.p.path must be specified for Script templates")
}

// TestTemplateKindCronWorkflowRequiresArgumentValues pins that a
// CronWorkflow's workflow is validated as a submitted Workflow, not as a
// template: a spec argument without a value is refused, and the error is
// wrapped.
func TestTemplateKindCronWorkflowRequiresArgumentValues(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cronWf := &wfv1.CronWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "kinds-cron", Namespace: metav1.NamespaceDefault},
		Spec: wfv1.CronWorkflowSpec{
			Schedules: []string{"* * * * *"},
			WorkflowSpec: wfv1.WorkflowSpec{
				Entrypoint: "main",
				Arguments:  wfv1.Arguments{Parameters: []wfv1.Parameter{{Name: "x"}}},
				Templates:  []wfv1.Template{{Name: "main", Container: &corev1.Container{Image: "busybox"}}},
			},
		},
	}
	err := CronWorkflow(ctx, wftmplGetter, cwftmplGetter, cronWf, nil)
	require.EqualError(t, err, "cannot validate Workflow: spec.arguments.x.value or spec.arguments.x.valueFrom is required")

	cronWf.Spec.WorkflowSpec.Arguments.Parameters[0].Value = wfv1.AnyStringPtr("v")
	require.NoError(t, CronWorkflow(ctx, wftmplGetter, cwftmplGetter, cronWf, nil))

	cronWf.Spec.WorkflowSpec.Templates[0] = wfv1.Template{Name: "main", HTTP: &wfv1.HTTP{}, Plugin: &wfv1.Plugin{}}
	err = CronWorkflow(ctx, wftmplGetter, cwftmplGetter, cronWf, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot validate Workflow: templates.main multiple template types specified")
}
