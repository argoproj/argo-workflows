//go:build !windows

package v1alpha1

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// The API server validates the full Workflow CRD before the controller substitutes parameters.
func TestStepAndTaskNameCRDValidation(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	crds, err := loadCRDs(ctx, filepath.Join(repoRoot, "manifests", "base", "crds", "full"))
	require.NoError(t, err)
	crd := findMatchingCRD(crds, WorkflowSchemaGroupVersionKind)
	require.NotNil(t, crd)

	for name, tt := range map[string]struct {
		template string
		wantErr  string
	}{
		"Step":              {template: `{name: main, steps: [[{name: 'run-{{inputs.parameters.region}}', template: worker}]]}`},
		"DAGTask":           {template: `{name: main, dag: {tasks: [{name: 'deploy-{{inputs.parameters.region}}', template: worker}]}}`},
		"LeadingParameter":  {template: `{name: main, steps: [[{name: '{{inputs.parameters.region}}-run', template: worker}]]}`},
		"DAGTaskExpression": {template: `{name: main, dag: {tasks: [{name: 'deploy-{{=inputs.parameters.region}}', template: worker}]}}`},
		"BlankStepTag": {
			template: `{name: main, steps: [[{name: 'run-{{  }}', template: worker}]]}`,
			wantErr:  "steps[0][0].name",
		},
		"IncompleteDAGTaskTag": {
			template: `{name: main, dag: {tasks: [{name: 'deploy-{{inputs.parameters.region}', template: worker}]}}`,
			wantErr:  "dag.tasks[0].name",
		},
		"InvalidStepPrefix": {
			template: `{name: main, steps: [[{name: 'run_{{inputs.parameters.region}}', template: worker}]]}`,
			wantErr:  "steps[0][0].name",
		},
		"InvalidDAGTaskPrefix": {
			template: `{name: main, dag: {tasks: [{name: '-{{inputs.parameters.region}}', template: worker}]}}`,
			wantErr:  "dag.tasks[0].name",
		},
		"TemplateName": {
			template: `{name: 'run-{{inputs.parameters.region}}', suspend: {}}`,
			wantErr:  "templates[0].name",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var tmpl map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(tt.template), &tmpl))
			wf := &unstructured.Unstructured{Object: map[string]any{
				"spec": map[string]any{"templates": []any{tmpl}},
			}}
			wf.SetGroupVersionKind(WorkflowSchemaGroupVersionKind)
			wf.SetGenerateName("names-")

			err := validateResourceAgainstCRD(ctx, wf, crd)
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}
