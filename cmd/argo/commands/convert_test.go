package commands

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// runConvertOn runs argo convert on the given manifest and returns what it writes to stdout.
func runConvertOn(t *testing.T, manifest string) (string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "manifest.yaml")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0o600))

	r, w, err := os.Pipe()
	require.NoError(t, err)
	stdout := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = stdout }()
	runErr := runConvert(logging.TestContext(t.Context()), []string{path}, "yaml")
	require.NoError(t, w.Close())
	out, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(out), runErr
}

const (
	convertControllerConfigMap = `apiVersion: v1
kind: ConfigMap
metadata:
  name: workflow-controller-configmap
  namespace: argo
data:
  parallelism: "10"
  artifactRepository: |
    s3:
      bucket: my-bucket
`
	convertRepositoriesConfigMap = `apiVersion: v1
kind: ConfigMap
metadata:
  name: artifact-repositories
  namespace: argo
  annotations:
    workflows.argoproj.io/default-artifact-repository: v1
data:
  v1: |
    s3:
      bucket: other-bucket
  v2: |
    gcs:
      bucket: gcs-bucket
`
)

func TestConvertConfigMap(t *testing.T) {
	out, err := runConvertOn(t, convertControllerConfigMap)
	require.NoError(t, err)
	assert.Contains(t, out, "kind: ConfigMap")
	assert.NotContains(t, out, "artifactRepository:")
	assert.Contains(t, out, "kind: WorkflowArtifactRepository")
	assert.Contains(t, out, "name: workflow-controller-configmap")
	assert.Contains(t, out, "artifactRepositoryRef:")
	assert.Contains(t, out, "bucket: my-bucket")
}

func TestConvertList(t *testing.T) {
	list := `apiVersion: v1
kind: List
items:
- apiVersion: v1
  kind: ConfigMap
  metadata:
    name: workflow-controller-configmap
    namespace: argo
  data:
    parallelism: "10"
    artifactRepository: |
      s3:
        bucket: my-bucket
- apiVersion: v1
  kind: ConfigMap
  metadata:
    name: artifact-repositories
    namespace: other
    annotations:
      workflows.argoproj.io/default-artifact-repository: v1
  data:
    v1: |
      s3:
        bucket: other-bucket
`
	out, err := runConvertOn(t, list)
	require.NoError(t, err)
	assert.NotContains(t, out, "kind: List")
	assert.NotContains(t, out, "artifactRepository:")
	assert.Equal(t, 3, strings.Count(out, "kind: WorkflowArtifactRepository"), "the controller default, and v1 with its copy named default")
	assert.Contains(t, out, "bucket: my-bucket")
	assert.Contains(t, out, "bucket: other-bucket")
}

func TestConvertListOfOtherKinds(t *testing.T) {
	list := `apiVersion: v1
kind: List
items:
- apiVersion: argoproj.io/v1alpha1
  kind: Workflow
  metadata:
    name: wf
  spec:
    artifactRepositoryRef:
      key: my-key
`
	out, err := runConvertOn(t, list)
	require.NoError(t, err)
	assert.Contains(t, out, "name: my-key")
	assert.NotContains(t, out, "key: my-key")
}

func TestConvertControllerRepositoryNameClash(t *testing.T) {
	repositories := strings.Replace(convertRepositoriesConfigMap, "v2:", "workflow-controller-configmap:", 1)
	_, err := runConvertOn(t, convertControllerConfigMap+"---\n"+repositories)
	require.ErrorContains(t, err, `WorkflowArtifactRepository "workflow-controller-configmap" in namespace "argo"`)
}

// An error must leave nothing on stdout, or piping into kubectl apply would apply half of the conversion.
func TestConvertPrintsNothingOnError(t *testing.T) {
	controller := strings.Replace(convertControllerConfigMap, "name: workflow-controller-configmap", "name: default", 1)
	out, err := runConvertOn(t, convertRepositoriesConfigMap+"---\n"+controller)
	require.ErrorContains(t, err, `WorkflowArtifactRepository "default" in namespace "argo"`)
	assert.Empty(t, out)
}
