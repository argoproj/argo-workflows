package cron

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

var expectedOut = `
Conditions:                    
✖ SubmissionError              Failed to submit Workflow: spec.templates[0].name: 'argosay!3' is invalid: name must consist of alpha-numeric characters or '-', and must start with an alpha-numeric character (e.g. My-name1-2, 123-NAME)`

func TestPrintCronWorkflow(t *testing.T) {
	var cronWf = v1alpha1.MustUnmarshalCronWorkflow("@testdata/util/invalid-cron-workflow.yaml")
	ctx := logging.TestContext(t.Context())
	out := getCronWorkflowGet(ctx, cronWf)
	assert.Contains(t, out, expectedOut)
}

func TestNextRuntime(t *testing.T) {
	var cronWf = v1alpha1.MustUnmarshalCronWorkflow("@testdata/util/invalid-cron-workflow.yaml")
	ctx := logging.TestContext(t.Context())
	next, err := GetNextRuntime(ctx, cronWf)
	require.NoError(t, err)
	assert.LessOrEqual(t, next.Unix(), time.Now().Add(1*time.Minute).Unix())
	assert.Greater(t, next.Unix(), time.Now().Unix())
}

func TestNextRuntimeWithMultipleSchedules(t *testing.T) {
	var cronWf = v1alpha1.MustUnmarshalCronWorkflow("@testdata/util/cron-multiple-schedules.yaml")
	ctx := logging.TestContext(t.Context())
	next, err := GetNextRuntime(ctx, cronWf)
	require.NoError(t, err)
	assert.LessOrEqual(t, next.Unix(), time.Now().Add(1*time.Minute).Unix())
	assert.Greater(t, next.Unix(), time.Now().Unix())
}
