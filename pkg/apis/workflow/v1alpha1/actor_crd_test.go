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

// TestActorCRDValidation checks the generated Workflow CRD's rules for actor
// templates and actorGC, which the API server applies.
func TestActorCRDValidation(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	crds, err := loadCRDs(ctx, filepath.Join(repoRoot, "manifests", "base", "crds", "full"))
	require.NoError(t, err)

	const actor = "actor: {key: repo, command: [make]}"
	for name, tt := range map[string]struct {
		template, strategy, wantErr string
	}{
		"Actor":             {template: actor, strategy: "Retain"},
		"ActorAndContainer": {template: actor + ", container: {image: alpine}", strategy: "Retain", wantErr: "template must have at most one template type"},
		"UnknownStrategy":   {template: actor, strategy: "Never", wantErr: "strategy: Unsupported value"},
	} {
		t.Run(name, func(t *testing.T) {
			wf := &unstructured.Unstructured{}
			require.NoError(t, yaml.Unmarshal([]byte(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata: {generateName: actor-}
spec:
  entrypoint: main
  actorGC: {strategy: `+tt.strategy+`}
  templates:
  - {name: main, `+tt.template+`}
`), &wf.Object))
			crd := findMatchingCRD(crds, wf.GroupVersionKind())
			require.NotNil(t, crd)

			err := validateResourceAgainstCRD(ctx, wf, crd)
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}
