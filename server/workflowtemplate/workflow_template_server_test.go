package workflowtemplate

import (
	"context"
	"testing"

	"github.com/argoproj/argo-workflows/v4/util/logging"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/argoproj/argo-workflows/v4/pkg/apiclient/k8sproto"
	workflowtemplatepkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflowtemplate"
	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	wftFake "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/server/auth"
	"github.com/argoproj/argo-workflows/v4/server/auth/types"
	"github.com/argoproj/argo-workflows/v4/server/clusterworkflowtemplate"
	"github.com/argoproj/argo-workflows/v4/util/instanceid"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/creator"
)

const userEmailLabel = "my-sub.at.your.org"

func getWorkflowTemplateServer(t *testing.T) (workflowtemplatepkg.WorkflowTemplateServiceServer, context.Context) {
	t.Helper()
	var unlabelledObj, wftObj1, wftObj2 v1alpha1.WorkflowTemplate
	v1alpha1.MustUnmarshal("@testdata/workflow_template_server/unlabelled.json", &unlabelledObj)
	v1alpha1.MustUnmarshal("@testdata/workflow_template_server/workflow-template-2.json", &wftObj1)
	v1alpha1.MustUnmarshal("@testdata/workflow_template_server/workflow-template-3.json", &wftObj2)
	kubeClientSet := fake.NewClientset()
	kubeClientSet.PrependReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authorizationv1.SelfSubjectAccessReview{
			Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true},
		}, nil
	})
	wfClientset := wftFake.NewClientset(&unlabelledObj, &wftObj1, &wftObj2)
	ctx := context.WithValue(context.WithValue(context.WithValue(logging.TestContext(t.Context()), auth.WfKey, wfClientset), auth.KubeKey, kubeClientSet), auth.ClaimsKey, &types.Claims{Claims: jwt.Claims{Subject: "my-sub"}, Email: "my-sub@your.org"})
	wftmplStore := NewClientStore()
	cwftmplStore := clusterworkflowtemplate.NewClientStore()
	return NewServer(instanceid.NewService("my-instanceid"), wftmplStore, cwftmplStore), ctx
}

func TestWorkflowTemplateServer_CreateWorkflowTemplate(t *testing.T) {
	server, ctx := getWorkflowTemplateServer(t)
	t.Run("Without parameter values", func(t *testing.T) {
		var wftReq workflowtemplatepkg.WorkflowTemplateCreateRequest
		v1alpha1.MustUnmarshal("@testdata/workflow_template_server/create-request.json", &wftReq)
		wftReq.Template.Name = "foo-without-param-values"
		wftReq.Template.Spec.Arguments.Parameters[0].Value = nil
		wftRsp, err := server.CreateWorkflowTemplate(ctx, &wftReq)
		require.NoError(t, err)
		assert.NotNil(t, wftRsp)
		assert.Equal(t, "message", wftRsp.Spec.Arguments.Parameters[0].Name)
		assert.Nil(t, wftRsp.Spec.Arguments.Parameters[0].Value)
	})
	t.Run("Labelled", func(t *testing.T) {
		var wftReq workflowtemplatepkg.WorkflowTemplateCreateRequest
		v1alpha1.MustUnmarshal("@testdata/workflow_template_server/create-request.json", &wftReq)
		wftRsp, err := server.CreateWorkflowTemplate(ctx, &wftReq)
		require.NoError(t, err)
		assert.NotNil(t, wftRsp)
	})
	t.Run("Unlabelled", func(t *testing.T) {
		var wftReq workflowtemplatepkg.WorkflowTemplateCreateRequest
		v1alpha1.MustUnmarshal("@testdata/workflow_template_server/unlabelled.json", &wftReq.Template)
		wftReq.Namespace = "default"
		wftReq.Template.Name = "foo"
		wftRsp, err := server.CreateWorkflowTemplate(ctx, &wftReq)
		require.NoError(t, err)
		assert.NotNil(t, wftRsp)
		assert.Contains(t, wftRsp.Labels, common.LabelKeyControllerInstanceID)
		assert.Contains(t, wftRsp.Labels, common.LabelKeyCreator)
		assert.Equal(t, userEmailLabel, wftRsp.Labels[common.LabelKeyCreatorEmail])
	})
}

func TestWorkflowTemplateServer_GetWorkflowTemplate(t *testing.T) {
	server, ctx := getWorkflowTemplateServer(t)
	t.Run("Labelled", func(t *testing.T) {
		wftRsp, err := server.GetWorkflowTemplate(ctx, &workflowtemplatepkg.WorkflowTemplateGetRequest{Name: "workflow-template-whalesay-template2", Namespace: "default"})
		require.NoError(t, err)
		assert.NotNil(t, wftRsp)
		assert.Equal(t, "workflow-template-whalesay-template2", wftRsp.Name)
		assert.Equal(t, "message", wftRsp.Spec.Arguments.Parameters[0].Name)
		assert.Equal(t, "message description", wftRsp.Spec.Arguments.Parameters[0].Description.String())
	})
	t.Run("Unlabelled", func(t *testing.T) {
		_, err := server.GetWorkflowTemplate(ctx, &workflowtemplatepkg.WorkflowTemplateGetRequest{Name: "unlabelled", Namespace: "default"})
		require.Error(t, err)
	})
	t.Run("Unauthorized", func(t *testing.T) {
		kubeClientSet := fake.NewClientset()
		kubeClientSet.PrependReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, &authorizationv1.SelfSubjectAccessReview{
				Status: authorizationv1.SubjectAccessReviewStatus{Allowed: false},
			}, nil
		})
		var wftObj1 v1alpha1.WorkflowTemplate
		v1alpha1.MustUnmarshal("@testdata/workflow_template_server/workflow-template-2.json", &wftObj1)
		wfClientset := wftFake.NewClientset(&wftObj1)
		ctx := context.WithValue(context.WithValue(context.WithValue(logging.TestContext(t.Context()),
			auth.WfKey, wfClientset),
			auth.KubeKey, kubeClientSet),
			auth.ClaimsKey, &types.Claims{Claims: jwt.Claims{Subject: "my-sub"}})
		wftmplStore := NewClientStore()
		cwftmplStore := clusterworkflowtemplate.NewClientStore()
		server := NewServer(instanceid.NewService("my-instanceid"), wftmplStore, cwftmplStore)
		_, err := server.GetWorkflowTemplate(ctx, &workflowtemplatepkg.WorkflowTemplateGetRequest{
			Name:      "workflow-template-whalesay-template2",
			Namespace: "default",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "PermissionDenied")
	})
}

func TestWorkflowTemplateServer_ListWorkflowTemplates(t *testing.T) {
	server, ctx := getWorkflowTemplateServer(t)
	wftRsp, err := server.ListWorkflowTemplates(ctx, &workflowtemplatepkg.WorkflowTemplateListRequest{Namespace: "default"})
	require.NoError(t, err)
	assert.Len(t, wftRsp.Items, 2)
	wftRsp, err = server.ListWorkflowTemplates(ctx, &workflowtemplatepkg.WorkflowTemplateListRequest{Namespace: "test"})
	require.NoError(t, err)
	assert.Empty(t, wftRsp.Items)
	_, err = server.ListWorkflowTemplates(ctx, &workflowtemplatepkg.WorkflowTemplateListRequest{
		Namespace:   "default",
		NamePattern: "workflow-template",
		ListOptions: &k8sproto.ListOptions{Limit: -1},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "limit must not be negative")
	// A name-pattern page holding every match sets no continuation, even
	// when the page is exactly full; a partial page still does.
	wftRsp, err = server.ListWorkflowTemplates(ctx, &workflowtemplatepkg.WorkflowTemplateListRequest{
		Namespace:   "default",
		NamePattern: "workflow-template",
		ListOptions: &k8sproto.ListOptions{Limit: 2},
	})
	require.NoError(t, err)
	assert.Len(t, wftRsp.Items, 2)
	assert.Empty(t, wftRsp.Continue)
}

func TestCursorPaginationByResourceVersion(t *testing.T) {
	items := []v1alpha1.WorkflowTemplate{
		{ObjectMeta: metav1.ObjectMeta{Name: "a", ResourceVersion: "3"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "b", ResourceVersion: "2"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "c", ResourceVersion: "1"}},
	}
	// Matches remain beyond the page: continuation is the last item's RV.
	var page v1alpha1.WorkflowTemplateList
	cursorPaginationByResourceVersion(items, "", 2, &page)
	assert.Len(t, page.Items, 2)
	assert.Equal(t, "2", page.Continue)
	// A page holding every match sets no continuation, even when exactly
	// full, so the client is not sent to an empty next page.
	page = v1alpha1.WorkflowTemplateList{}
	cursorPaginationByResourceVersion(items, "", 3, &page)
	assert.Len(t, page.Items, 3)
	assert.Empty(t, page.Continue)
}

func TestWorkflowTemplateServer_DeleteWorkflowTemplate(t *testing.T) {
	server, ctx := getWorkflowTemplateServer(t)
	t.Run("Labelled", func(t *testing.T) {
		_, err := server.DeleteWorkflowTemplate(ctx, &workflowtemplatepkg.WorkflowTemplateDeleteRequest{Namespace: "default", Name: "workflow-template-whalesay-template2"})
		require.NoError(t, err)
	})
	t.Run("Unlabelled", func(t *testing.T) {
		_, err := server.DeleteWorkflowTemplate(ctx, &workflowtemplatepkg.WorkflowTemplateDeleteRequest{Namespace: "default", Name: "unlabelled"})
		require.Error(t, err)
	})
}

func TestWorkflowTemplateServer_LintWorkflowTemplate(t *testing.T) {
	server, ctx := getWorkflowTemplateServer(t)
	tmpl, err := server.LintWorkflowTemplate(ctx, &workflowtemplatepkg.WorkflowTemplateLintRequest{
		Template: &v1alpha1.WorkflowTemplate{},
	})
	require.NoError(t, err)
	assert.Contains(t, tmpl.Labels, common.LabelKeyControllerInstanceID)
}

func TestWorkflowTemplateServer_UpdateWorkflowTemplate(t *testing.T) {
	server, ctx := getWorkflowTemplateServer(t)
	t.Run("Labelled", func(t *testing.T) {
		var wftObj1 v1alpha1.WorkflowTemplate
		v1alpha1.MustUnmarshal("@testdata/workflow_template_server/workflow-template-2.json", &wftObj1)
		wftObj1.Spec.Templates[0].Container.Image = "alpine:3.23"
		wftRsp, err := server.UpdateWorkflowTemplate(ctx, &workflowtemplatepkg.WorkflowTemplateUpdateRequest{
			Namespace: "default",
			Template:  &wftObj1,
		})
		require.NoError(t, err)
		assert.Contains(t, wftRsp.Labels, common.LabelKeyActor)
		assert.Equal(t, string(creator.ActionUpdate), wftRsp.Labels[common.LabelKeyAction])
		assert.Equal(t, userEmailLabel, wftRsp.Labels[common.LabelKeyActorEmail])
		assert.Equal(t, "alpine:3.23", wftRsp.Spec.Templates[0].Container.Image)
	})
	t.Run("Unlabelled", func(t *testing.T) {
		_, err := server.UpdateWorkflowTemplate(ctx, &workflowtemplatepkg.WorkflowTemplateUpdateRequest{
			Template: &v1alpha1.WorkflowTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "unlabelled"},
			},
		})
		require.Error(t, err)
	})
}
