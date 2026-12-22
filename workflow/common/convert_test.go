package common

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestConvertCronWorkflowToWorkflow(t *testing.T) {
	expectedWf := `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  annotations:
    annotation2: value2
    workflows.argoproj.io/scheduled-time: "2021-02-19T10:29:05-08:00"
  finalizers:
  - finalizer1
  generateName: hello-world-
  labels:
    label1: value1
    workflows.argoproj.io/cron-workflow: hello-world
  ownerReferences:
  - apiVersion: argoproj.io/v1alpha1
    blockOwnerDeletion: true
    controller: true
    kind: CronWorkflow
    name: hello-world
    uid: ""
spec:
  arguments: {}
  entrypoint: whalesay
  templates:
  - container:
      args:
      - hello world
      command:
      - cowsay
      image: docker/whalesay:latest
      name: ""
      resources: {}
    inputs: {}
    metadata: {}
    name: whalesay
    outputs: {}
status:
  finishedAt: null
  startedAt: null
`

	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal("@testdata/convert/cron-workflow.yaml", &cronWf)
	wf := ConvertCronWorkflowToWorkflow(&cronWf)
	wf.GetAnnotations()[AnnotationKeyCronWfScheduledTime] = "2021-02-19T10:29:05-08:00"
	wfString, err := yaml.Marshal(wf)
	require.NoError(t, err)
	assert.Equal(t, expectedWf, string(wfString))

	cronWfInstanceID, err := os.ReadFile("testdata/convert/cron-workflow-instance-id.yaml")
	require.NoError(t, err)
	err = yaml.Unmarshal(cronWfInstanceID, &cronWf)
	require.NoError(t, err)
	wf = ConvertCronWorkflowToWorkflow(&cronWf)
	require.Contains(t, wf.GetLabels(), LabelKeyControllerInstanceID)
	assert.Equal(t, "test-controller", wf.GetLabels()[LabelKeyControllerInstanceID])

	err = yaml.Unmarshal(cronWfInstanceID, &cronWf)
	require.NoError(t, err)
	scheduledTime, err := time.Parse(time.RFC3339, "2006-01-02T15:04:05-07:00")
	require.NoError(t, err)
	ctx := logging.TestContext(t.Context())
	wf = ConvertCronWorkflowToWorkflowWithProperties(ctx, &cronWf, "test-name", scheduledTime)
	assert.Equal(t, "test-name", wf.Name)
	assert.Len(t, wf.GetAnnotations(), 2)
	assert.NotEmpty(t, wf.GetAnnotations()[AnnotationKeyCronWfScheduledTime])
}

func TestConvertWorkflowTemplateToWorkflow(t *testing.T) {
	var wfTmpl v1alpha1.WorkflowTemplate
	v1alpha1.MustUnmarshal("@testdata/convert/workflow-template.yaml", &wfTmpl)
	t.Run("ConvertWorkflowFromWFT", func(t *testing.T) {
		wf := NewWorkflowFromWorkflowTemplate(wfTmpl.Name, false)
		assert.NotNil(t, wf)
		assert.Equal(t, "workflow-template-whalesay-template", wf.Labels["workflows.argoproj.io/workflow-template"])
		assert.NotNil(t, wf.Spec.WorkflowTemplateRef)
		assert.Equal(t, wfTmpl.Name, wf.Spec.WorkflowTemplateRef.Name)
		assert.False(t, wf.Spec.WorkflowTemplateRef.ClusterScope)
	})
	t.Run("ConvertWorkflowFromWFTWithNilWorkflowMetadata", func(t *testing.T) {
		wf := NewWorkflowFromWorkflowTemplate(wfTmpl.Name, false)
		assert.NotNil(t, wf)
		assert.Equal(t, "workflow-template-whalesay-template", wf.Labels["workflows.argoproj.io/workflow-template"])
		assert.NotNil(t, wf.Spec.WorkflowTemplateRef)
		assert.Equal(t, wfTmpl.Name, wf.Spec.WorkflowTemplateRef.Name)
		assert.False(t, wf.Spec.WorkflowTemplateRef.ClusterScope)
	})
	t.Run("ConvertWorkflowFromWFTWithNilWorkflowMetadataLabels", func(t *testing.T) {
		wf := NewWorkflowFromWorkflowTemplate(wfTmpl.Name, false)
		assert.NotNil(t, wf)
		assert.Equal(t, "workflow-template-whalesay-template", wf.Labels["workflows.argoproj.io/workflow-template"])
		assert.NotNil(t, wf.Spec.WorkflowTemplateRef)
		assert.Equal(t, wfTmpl.Name, wf.Spec.WorkflowTemplateRef.Name)
		assert.False(t, wf.Spec.WorkflowTemplateRef.ClusterScope)
	})
}

func TestConvertClusterWorkflowTemplateToWorkflow(t *testing.T) {
	var wfTmpl v1alpha1.WorkflowTemplate
	v1alpha1.MustUnmarshal("@testdata/convert/workflow-template.yaml", &wfTmpl)
	wf := NewWorkflowFromWorkflowTemplate(wfTmpl.Name, true)
	assert.NotNil(t, wf)
	assert.Equal(t, "workflow-template-whalesay-template", wf.Labels["workflows.argoproj.io/cluster-workflow-template"])
	assert.NotNil(t, wf.Spec.WorkflowTemplateRef)
	assert.Equal(t, wfTmpl.Name, wf.Spec.WorkflowTemplateRef.Name)
	assert.True(t, wf.Spec.WorkflowTemplateRef.ClusterScope)
}
