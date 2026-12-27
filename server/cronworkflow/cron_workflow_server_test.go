package cronworkflow

import (
	"context"
	"testing"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cronworkflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/cronworkflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	wftFake "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/server/auth"
	"github.com/argoproj/argo-workflows/v4/server/auth/types"
	"github.com/argoproj/argo-workflows/v4/server/clusterworkflowtemplate"
	"github.com/argoproj/argo-workflows/v4/server/workflowtemplate"
	"github.com/argoproj/argo-workflows/v4/util/instanceid"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/creator"
)

func Test_cronWorkflowServiceServer(t *testing.T) {
	var unlabelled, cronWf wfv1.CronWorkflow
	wfv1.MustUnmarshal("@testdata/cron_workflow_server/cron-workflow.yaml", &cronWf)

	wfv1.MustUnmarshal("@testdata/cron_workflow_server/unlabelled.yaml", &unlabelled)

	wfClientset := wftFake.NewClientset(&unlabelled)
	wftmplStore := workflowtemplate.NewClientStore()
	cwftmplStore := clusterworkflowtemplate.NewClientStore()
	server := NewCronWorkflowServer(instanceid.NewService("my-instanceid"), wftmplStore, cwftmplStore, nil)
	ctx := context.WithValue(logging.TestContext(t.Context()), auth.WfKey, wfClientset)
	ctx = context.WithValue(ctx, auth.ClaimsKey, &types.Claims{Claims: jwt.Claims{Subject: "my-sub"}, Email: "my-sub@your.org"})
	userEmailLabel := "my-sub.at.your.org"

	t.Run("CreateCronWorkflow", func(t *testing.T) {
		created, err := server.CreateCronWorkflow(ctx, &cronworkflowpkg.CreateCronWorkflowRequest{
			Namespace:    "my-ns",
			CronWorkflow: &cronWf,
		})
		require.NoError(t, err)
		assert.NotNil(t, created)
		assert.Contains(t, created.Labels, common.LabelKeyControllerInstanceID)
		assert.Contains(t, created.Labels, common.LabelKeyCreator)
	})
	t.Run("LintWorkflow", func(t *testing.T) {
		wf, err := server.LintCronWorkflow(ctx, &cronworkflowpkg.LintCronWorkflowRequest{
			Namespace:    "my-ns",
			CronWorkflow: &cronWf,
		})
		require.NoError(t, err)
		assert.NotNil(t, wf)
		assert.Contains(t, wf.Labels, common.LabelKeyControllerInstanceID)
		assert.Contains(t, wf.Labels, common.LabelKeyCreator)
		assert.Equal(t, userEmailLabel, wf.Labels[common.LabelKeyCreatorEmail])
	})
	t.Run("ListCronWorkflows", func(t *testing.T) {
		cronWfs, err := server.ListCronWorkflows(ctx, &cronworkflowpkg.ListCronWorkflowsRequest{Namespace: "my-ns"})
		require.NoError(t, err)
		assert.Len(t, cronWfs.Items, 1)
	})
	t.Run("GetCronWorkflow", func(t *testing.T) {
		t.Run("Labelled", func(t *testing.T) {
			cronWf, err := server.GetCronWorkflow(ctx, &cronworkflowpkg.GetCronWorkflowRequest{Namespace: "my-ns", Name: "my-name"})
			require.NoError(t, err)
			assert.NotNil(t, cronWf)
		})
		t.Run("Unlabelled", func(t *testing.T) {
			_, err := server.GetCronWorkflow(ctx, &cronworkflowpkg.GetCronWorkflowRequest{Namespace: "my-ns", Name: "unlabelled"})
			require.Error(t, err)
		})
	})
	t.Run("UpdateCronWorkflow", func(t *testing.T) {
		t.Run("Invalid", func(t *testing.T) {
			x := cronWf.DeepCopy()
			x.Spec.Schedules = []string{"invalid"}
			_, err := server.UpdateCronWorkflow(ctx, &cronworkflowpkg.UpdateCronWorkflowRequest{Namespace: "my-ns", CronWorkflow: x})
			require.Error(t, err)
		})
		t.Run("Labelled", func(t *testing.T) {
			cronWf, err := server.UpdateCronWorkflow(ctx, &cronworkflowpkg.UpdateCronWorkflowRequest{Namespace: "my-ns", CronWorkflow: &cronWf})
			assert.Contains(t, cronWf.Labels, common.LabelKeyActor)
			assert.Equal(t, string(creator.ActionUpdate), cronWf.Labels[common.LabelKeyAction])
			assert.Equal(t, userEmailLabel, cronWf.Labels[common.LabelKeyActorEmail])
			require.NoError(t, err)
			assert.NotNil(t, cronWf)
		})
		t.Run("Unlabelled", func(t *testing.T) {
			_, err := server.UpdateCronWorkflow(ctx, &cronworkflowpkg.UpdateCronWorkflowRequest{Namespace: "my-ns", CronWorkflow: &unlabelled})
			require.Error(t, err)
		})
	})
	t.Run("DeleteCronWorkflow", func(t *testing.T) {
		t.Run("Labelled", func(t *testing.T) {
			_, err := server.DeleteCronWorkflow(ctx, &cronworkflowpkg.DeleteCronWorkflowRequest{Name: "my-name", Namespace: "my-ns"})
			require.NoError(t, err)
		})
		t.Run("Unlabelled", func(t *testing.T) {
			_, err := server.DeleteCronWorkflow(ctx, &cronworkflowpkg.DeleteCronWorkflowRequest{Name: "unlabelled", Namespace: "my-ns"})
			require.Error(t, err)
		})
	})
}

// argo cron update sends the CronWorkflow from the user's file, which does not
// carry the instance ID label that CreateCronWorkflow added on the server side.
// The update must keep the label, or the server and the controller stop seeing
// the CronWorkflow.
func TestUpdateCronWorkflowKeepsInstanceIDLabel(t *testing.T) {
	var cronWf wfv1.CronWorkflow
	wfv1.MustUnmarshal("@testdata/cron_workflow_server/cron-workflow.yaml", &cronWf)
	server := NewCronWorkflowServer(instanceid.NewService("my-instanceid"), workflowtemplate.NewClientStore(), clusterworkflowtemplate.NewClientStore(), nil)
	ctx := context.WithValue(logging.TestContext(t.Context()), auth.WfKey, wftFake.NewClientset())

	created, err := server.CreateCronWorkflow(ctx, &cronworkflowpkg.CreateCronWorkflowRequest{Namespace: "my-ns", CronWorkflow: cronWf.DeepCopy()})
	require.NoError(t, err)
	require.Equal(t, "my-instanceid", created.Labels[common.LabelKeyControllerInstanceID])

	fromFile := cronWf.DeepCopy()
	delete(fromFile.Labels, common.LabelKeyControllerInstanceID)
	fromFile.ResourceVersion = created.ResourceVersion
	updated, err := server.UpdateCronWorkflow(ctx, &cronworkflowpkg.UpdateCronWorkflowRequest{Namespace: "my-ns", CronWorkflow: fromFile})
	require.NoError(t, err)
	assert.Equal(t, "my-instanceid", updated.Labels[common.LabelKeyControllerInstanceID])

	_, err = server.GetCronWorkflow(ctx, &cronworkflowpkg.GetCronWorkflowRequest{Namespace: "my-ns", Name: created.Name})
	require.NoError(t, err)
}
func TestUpdateCronWorkflowRemovesOtherInstanceIDLabel(t *testing.T) {
	var cronWf wfv1.CronWorkflow
	wfv1.MustUnmarshal("@testdata/cron_workflow_server/cron-workflow.yaml", &cronWf)
	server := NewCronWorkflowServer(instanceid.NewService(""), workflowtemplate.NewClientStore(), clusterworkflowtemplate.NewClientStore(), nil)
	ctx := context.WithValue(logging.TestContext(t.Context()), auth.WfKey, wftFake.NewClientset())

	created, err := server.CreateCronWorkflow(ctx, &cronworkflowpkg.CreateCronWorkflowRequest{Namespace: "my-ns", CronWorkflow: cronWf.DeepCopy()})
	require.NoError(t, err)
	require.NotContains(t, created.Labels, common.LabelKeyControllerInstanceID)

	fromFile := cronWf.DeepCopy()
	fromFile.Labels[common.LabelKeyControllerInstanceID] = "other"
	fromFile.ResourceVersion = created.ResourceVersion

	updated, err := server.UpdateCronWorkflow(ctx, &cronworkflowpkg.UpdateCronWorkflowRequest{Namespace: "my-ns", CronWorkflow: fromFile})
	require.NoError(t, err)
	assert.NotContains(t, updated.Labels, common.LabelKeyControllerInstanceID)

	_, err = server.GetCronWorkflow(ctx, &cronworkflowpkg.GetCronWorkflowRequest{Namespace: "my-ns", Name: created.Name})
	require.NoError(t, err)
}
