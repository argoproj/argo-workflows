package apiclient

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-workflows/v4/pkg/apiclient/cronworkflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// TestOfflineLintCronWorkflow pins offline argo cron lint: it resolves a
// workflowTemplateRef from the files it was given, returns the CronWorkflow
// when it is valid, and refuses it as a submitted Workflow otherwise.
func TestOfflineLintCronWorkflow(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wftmpl.yaml"), []byte(`
apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata:
  name: tmpl
  namespace: ns
spec:
  entrypoint: main
  templates:
  - name: main
    container:
      image: busybox
`), 0o600))
	ctx, client, err := newOfflineClient(ctx, []string{dir})
	require.NoError(t, err)
	cronClient, err := client.NewCronWorkflowServiceClient()
	require.NoError(t, err)

	cron := func(spec wfv1.WorkflowSpec) *wfv1.CronWorkflow {
		return &wfv1.CronWorkflow{
			ObjectMeta: metav1.ObjectMeta{Name: "cron", Namespace: "ns"},
			Spec:       wfv1.CronWorkflowSpec{Schedules: []string{"* * * * *"}, WorkflowSpec: spec},
		}
	}
	t.Run("TemplateRef", func(t *testing.T) {
		cronWf := cron(wfv1.WorkflowSpec{WorkflowTemplateRef: &wfv1.WorkflowTemplateRef{Name: "tmpl"}})
		got, err := cronClient.LintCronWorkflow(ctx, &cronworkflow.LintCronWorkflowRequest{Namespace: "ns", CronWorkflow: cronWf})
		require.NoError(t, err)
		assert.Same(t, cronWf, got)
	})
	t.Run("MissingTemplateRef", func(t *testing.T) {
		cronWf := cron(wfv1.WorkflowSpec{WorkflowTemplateRef: &wfv1.WorkflowTemplateRef{Name: "tmpl"}})
		_, err := cronClient.LintCronWorkflow(ctx, &cronworkflow.LintCronWorkflowRequest{Namespace: "other", CronWorkflow: cronWf})
		require.Error(t, err)
		assert.Equal(t, `cannot validate Workflow: couldn't find workflow template "tmpl" in namespace "other"`, err.Error())
	})
	t.Run("ArgumentWithoutValue", func(t *testing.T) {
		cronWf := cron(wfv1.WorkflowSpec{
			Entrypoint: "main",
			Arguments:  wfv1.Arguments{Parameters: []wfv1.Parameter{{Name: "x"}}},
			Templates:  []wfv1.Template{{Name: "main", Container: &corev1.Container{Image: "busybox"}}},
		})
		_, err := cronClient.LintCronWorkflow(ctx, &cronworkflow.LintCronWorkflowRequest{Namespace: "ns", CronWorkflow: cronWf})
		require.Error(t, err)
		assert.Equal(t, "cannot validate Workflow: spec.arguments.x.value or spec.arguments.x.valueFrom is required", err.Error())
	})
}
