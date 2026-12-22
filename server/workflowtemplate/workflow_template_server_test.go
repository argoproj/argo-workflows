package workflowtemplate

import (
	"context"
	"testing"

	"github.com/argoproj/argo-workflows/v4/util/logging"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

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

const unlabelled = `{
    "apiVersion": "argoproj.io/v1alpha1",
    "kind": "WorkflowTemplate",
    "metadata": {
      "name": "unlabelled",
      "namespace": "default"
    }
}`

const wftStr1 = `{
  "namespace": "default",
  "template": {
    "apiVersion": "argoproj.io/v1alpha1",
    "kind": "WorkflowTemplate",
    "metadata": {
      "name": "workflow-template-whalesay-template",
      "labels": {
		"workflows.argoproj.io/controller-instanceid": "my-instanceid"
	  }
    },
    "spec": {
      "arguments": {
        "parameters": [
          {
            "name": "message",
            "value": "Hello Argo"
          }
        ]
      },
      "templates": [
        {
          "name": "whalesay-template",
          "inputs": {
            "parameters": [
              {
                "name": "message"
              }
            ]
          },
          "container": {
            "image": "docker/whalesay",
            "command": [
              "cowsay"
            ],
            "args": [
              "{{inputs.parameters.message}}"
            ]
          }
        }
      ]
    }
  }
}`

const wftStr2 = `{
  "apiVersion": "argoproj.io/v1alpha1",
  "kind": "WorkflowTemplate",
  "metadata": {
    "name": "workflow-template-whalesay-template2",
    "namespace": "default",
	"labels": {
		"workflows.argoproj.io/controller-instanceid": "my-instanceid"
  	}
  },
  "spec": {
	"arguments": {
	  "parameters": [
		{
			"name": "message",
			"value": "Hello Argo",
			"description": "message description"
		}
	  ]
	},
    "templates": [
      {
        "name": "whalesay-template",
        "inputs": {
          "parameters": [
            {
              "name": "message",
              "value": "Hello Argo"
            }
          ]
        },
        "container": {
          "image": "docker/whalesay",
          "command": [
            "cowsay"
          ],
          "args": [
            "{{inputs.parameters.message}}"
          ]
        }
      }
    ]
  }
}`

const wftStr3 = `{
  "apiVersion": "argoproj.io/v1alpha1",
  "kind": "WorkflowTemplate",
  "metadata": {
    "name": "workflow-template-whalesay-template3",
	"namespace": "default",
	"labels": {
		"workflows.argoproj.io/controller-instanceid": "my-instanceid"
  	}
  },
  "spec": {
	"arguments": {
	  "parameters": [
		{
			"name": "message",
			"value": "Hello Argo"
		}
	  ]
	},
    "templates": [
      {
        "name": "whalesay-template",
        "inputs": {
          "parameters": [
            {
              "name": "message"
            }
          ]
        },
        "container": {
          "image": "docker/whalesay",
          "command": [
            "cowsay"
          ],
          "args": [
            "{{inputs.parameters.message}}"
          ]
        }
      }
    ]
  }
}`

const userEmailLabel = "my-sub.at.your.org"

func getWorkflowTemplateServer(t *testing.T) (workflowtemplatepkg.WorkflowTemplateServiceServer, context.Context) {
	t.Helper()
	var unlabelledObj, wftObj1, wftObj2 v1alpha1.WorkflowTemplate
	v1alpha1.MustUnmarshal(unlabelled, &unlabelledObj)
	v1alpha1.MustUnmarshal(wftStr2, &wftObj1)
	v1alpha1.MustUnmarshal(wftStr3, &wftObj2)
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

// getWorkflowTemplateServerWithAccess is getWorkflowTemplateServer with each access review answered by allow.
func getWorkflowTemplateServerWithAccess(t *testing.T, allow func(authorizationv1.ResourceAttributes) bool) (workflowtemplatepkg.WorkflowTemplateServiceServer, context.Context) {
	t.Helper()
	server, ctx := getWorkflowTemplateServer(t)
	auth.GetKubeClient(ctx).(*fake.Clientset).PrependReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		return true, &authorizationv1.SelfSubjectAccessReview{
			Status: authorizationv1.SubjectAccessReviewStatus{Allowed: allow(*review.Spec.ResourceAttributes)},
		}, nil
	})
	return server, ctx
}

// testPermissionCheckedFirst calls call for an existing and a missing template.
// A caller without verb gets PermissionDenied for both, after one access review
// for exactly verb. A caller with only verb gets the result, or NotFound for the
// missing one.
func testPermissionCheckedFirst(t *testing.T, verb string, call func(context.Context, workflowtemplatepkg.WorkflowTemplateServiceServer, string) error) {
	t.Helper()
	want := authorizationv1.ResourceAttributes{Namespace: "default", Verb: verb, Group: "argoproj.io", Resource: "workflowtemplates"}
	for _, tt := range []struct {
		name   string
		exists bool
	}{{"workflow-template-whalesay-template2", true}, {"does-not-exist", false}} {
		t.Run(tt.name, func(t *testing.T) {
			var reviews []authorizationv1.ResourceAttributes
			server, ctx := getWorkflowTemplateServerWithAccess(t, func(a authorizationv1.ResourceAttributes) bool {
				reviews = append(reviews, a)
				return false
			})
			err := call(ctx, server, tt.name)
			assert.Equal(t, codes.PermissionDenied, status.Code(err), err)
			assert.Equal(t, []authorizationv1.ResourceAttributes{want}, reviews)

			server, ctx = getWorkflowTemplateServerWithAccess(t, func(a authorizationv1.ResourceAttributes) bool { return a == want })
			err = call(ctx, server, tt.name)
			if tt.exists {
				require.NoError(t, err)
			} else {
				assert.Equal(t, codes.NotFound, status.Code(err), err)
			}
		})
	}
}

func TestWorkflowTemplateServer_CreateWorkflowTemplate(t *testing.T) {
	server, ctx := getWorkflowTemplateServer(t)
	t.Run("Without parameter values", func(t *testing.T) {
		var wftReq workflowtemplatepkg.WorkflowTemplateCreateRequest
		v1alpha1.MustUnmarshal(wftStr1, &wftReq)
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
		v1alpha1.MustUnmarshal(wftStr1, &wftReq)
		wftRsp, err := server.CreateWorkflowTemplate(ctx, &wftReq)
		require.NoError(t, err)
		assert.NotNil(t, wftRsp)
	})
	t.Run("Unlabelled", func(t *testing.T) {
		var wftReq workflowtemplatepkg.WorkflowTemplateCreateRequest
		v1alpha1.MustUnmarshal(unlabelled, &wftReq.Template)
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
		v1alpha1.MustUnmarshal(wftStr2, &wftObj1)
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
	t.Run("Permission", func(t *testing.T) {
		testPermissionCheckedFirst(t, "get", func(ctx context.Context, server workflowtemplatepkg.WorkflowTemplateServiceServer, name string) error {
			_, err := server.GetWorkflowTemplate(ctx, &workflowtemplatepkg.WorkflowTemplateGetRequest{Namespace: "default", Name: name})
			return err
		})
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
	t.Run("Permission", func(t *testing.T) {
		testPermissionCheckedFirst(t, "delete", func(ctx context.Context, server workflowtemplatepkg.WorkflowTemplateServiceServer, name string) error {
			_, err := server.DeleteWorkflowTemplate(ctx, &workflowtemplatepkg.WorkflowTemplateDeleteRequest{Namespace: "default", Name: name})
			return err
		})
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
		v1alpha1.MustUnmarshal(wftStr2, &wftObj1)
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
