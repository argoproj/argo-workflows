//go:build !windows

package v1alpha1

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// TestWorkflowActionCRDValidation checks the Set and Retry actions' validation rules in the generated CRD,
// which the API server applies when a WorkflowAction is created.
func TestWorkflowActionCRDValidation(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	crds, err := loadCRDs(ctx, filepath.Join(repoRoot, "manifests", "base", "crds", "full"))
	require.NoError(t, err)

	for name, tt := range map[string]struct {
		spec    string
		wantErr string
	}{
		"Valid":                      {spec: "{action: Set, set: {nodeFieldSelector: displayName=approve, phase: Error}}"},
		"ValidMessageOnly":           {spec: "{action: Set, set: {nodeFieldSelector: displayName=approve, message: m}}"},
		"ValidOutputsOnly":           {spec: "{action: Set, set: {nodeFieldSelector: displayName=approve, outputParameters: {a: b}}}"},
		"SetWithoutParameters":       {spec: "{action: Set}", wantErr: "action: Set requires set parameters"},
		"ParametersOnResume":         {spec: "{action: Resume, set: {nodeFieldSelector: displayName=approve, phase: Error}}", wantErr: "set parameters require action: Set"},
		"NoSelector":                 {spec: "{action: Set, set: {phase: Error}}", wantErr: "nodeFieldSelector: Required value"},
		"EmptySelector":              {spec: "{action: Set, set: {nodeFieldSelector: '', phase: Error}}", wantErr: "nodeFieldSelector"},
		"RunningPhase":               {spec: "{action: Set, set: {nodeFieldSelector: displayName=approve, phase: Running}}", wantErr: "phase: Unsupported value"},
		"NothingToSet":               {spec: "{action: Set, set: {nodeFieldSelector: displayName=approve}}", wantErr: "set requires at least one of phase, message or outputParameters"},
		"EmptyMessage":               {spec: "{action: Set, set: {nodeFieldSelector: displayName=approve, message: ''}}", wantErr: "set requires at least one of phase, message or outputParameters"},
		"EmptyOutputParameters":      {spec: "{action: Set, set: {nodeFieldSelector: displayName=approve, outputParameters: {}}}", wantErr: "set requires at least one of phase, message or outputParameters"},
		"ValidRetry":                 {spec: "{action: Retry}"},
		"ValidRetryParameters":       {spec: "{action: Retry, retry: {restartSuccessful: true, nodeFieldSelector: id=1, parameters: {a: b}}}"},
		"ValidArchivedRetry":         {spec: "{action: Retry, workflowRef: {name: my-wf, uid: abc}, retry: {archived: true}}"},
		"ArchivedRetryWithoutUID":    {spec: "{action: Retry, retry: {archived: true}}", wantErr: "retry.archived requires workflowRef.uid"},
		"RetrySelectorOnly":          {spec: "{action: Retry, retry: {nodeFieldSelector: id=1}}", wantErr: "restartSuccessful and nodeFieldSelector must be set together"},
		"RetryRestartSuccessfulOnly": {spec: "{action: Retry, retry: {restartSuccessful: true}}", wantErr: "restartSuccessful and nodeFieldSelector must be set together"},
		"RetryParametersOnStop":      {spec: "{action: Stop, retry: {parameters: {a: b}}}", wantErr: "retry parameters require action: Retry"},
	} {
		t.Run(name, func(t *testing.T) {
			var spec map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(tt.spec), &spec))
			if spec["workflowRef"] == nil {
				spec["workflowRef"] = map[string]any{"name": "my-wf"}
			}
			a := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1",
				"kind":       "WorkflowAction",
				"metadata":   map[string]any{"generateName": "my-wf-set-"},
				"spec":       spec,
			}}
			crd := findMatchingCRD(crds, a.GroupVersionKind())
			require.NotNil(t, crd)

			err := validateResourceAgainstCRD(ctx, a, crd)
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			}
		})
	}
}
