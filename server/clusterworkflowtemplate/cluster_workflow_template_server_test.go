package clusterworkflowtemplate

import (
	"context"
	"testing"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	clusterwftmplpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/clusterworkflowtemplate"
	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	wftFake "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/server/auth"
	"github.com/argoproj/argo-workflows/v4/server/auth/types"
	"github.com/argoproj/argo-workflows/v4/util/instanceid"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/creator"
)

var unlabelled, cwftObj2, cwftObj3 v1alpha1.ClusterWorkflowTemplate

func init() {
	v1alpha1.MustUnmarshal(`{
    "apiVersion": "argoproj.io/v1alpha1",
    "kind": "ClusterWorkflowTemplate",
    "metadata": {
      "name": "cluster-workflow-template-whalesay-template"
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
}`, &unlabelled)

	v1alpha1.MustUnmarshal(`{
  "apiVersion": "argoproj.io/v1alpha1",
  "kind": "ClusterWorkflowTemplate",
  "metadata": {
    "name": "cluster-workflow-template-whalesay-template2",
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
}`, &cwftObj2)

	v1alpha1.MustUnmarshal(`{
  "apiVersion": "argoproj.io/v1alpha1",
  "kind": "ClusterWorkflowTemplate",
  "metadata": {
    "name": "cluster-workflow-template-whalesay-template3",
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
}`, &cwftObj3)
}

const userEmailLabel = "my-sub.at.your.org"

func getClusterWorkflowTemplateServer(t *testing.T) (clusterwftmplpkg.ClusterWorkflowTemplateServiceServer, context.Context) {
	t.Helper()
	kubeClientSet := fake.NewClientset()
	kubeClientSet.PrependReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authorizationv1.SelfSubjectAccessReview{
			Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true},
		}, nil
	})
	wfClientset := wftFake.NewClientset(&unlabelled, &cwftObj2, &cwftObj3)
	ctx := context.WithValue(logging.TestContext(t.Context()), auth.WfKey, wfClientset)
	ctx = context.WithValue(ctx, auth.KubeKey, kubeClientSet)
	ctx = context.WithValue(ctx, auth.ClaimsKey, &types.Claims{Claims: jwt.Claims{Subject: "my-sub"}, Email: "my-sub@your.org"})
	return NewClusterWorkflowTemplateServer(instanceid.NewService("my-instanceid"), nil, nil), ctx
}

// getClusterWorkflowTemplateServerWithAccess is getClusterWorkflowTemplateServer with each access review answered by allow.
func getClusterWorkflowTemplateServerWithAccess(t *testing.T, allow func(authorizationv1.ResourceAttributes) bool) (clusterwftmplpkg.ClusterWorkflowTemplateServiceServer, context.Context) {
	t.Helper()
	server, ctx := getClusterWorkflowTemplateServer(t)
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
func testPermissionCheckedFirst(t *testing.T, verb string, call func(context.Context, clusterwftmplpkg.ClusterWorkflowTemplateServiceServer, string) error) {
	t.Helper()
	want := authorizationv1.ResourceAttributes{Namespace: "", Verb: verb, Group: "argoproj.io", Resource: "clusterworkflowtemplates"}
	for _, tt := range []struct {
		name   string
		exists bool
	}{{"cluster-workflow-template-whalesay-template2", true}, {"does-not-exist", false}} {
		t.Run(tt.name, func(t *testing.T) {
			var reviews []authorizationv1.ResourceAttributes
			server, ctx := getClusterWorkflowTemplateServerWithAccess(t, func(a authorizationv1.ResourceAttributes) bool {
				reviews = append(reviews, a)
				return false
			})
			err := call(ctx, server, tt.name)
			assert.Equal(t, codes.PermissionDenied, status.Code(err), err)
			assert.Equal(t, []authorizationv1.ResourceAttributes{want}, reviews)

			server, ctx = getClusterWorkflowTemplateServerWithAccess(t, func(a authorizationv1.ResourceAttributes) bool { return a == want })
			err = call(ctx, server, tt.name)
			if tt.exists {
				require.NoError(t, err)
			} else {
				assert.Equal(t, codes.NotFound, status.Code(err), err)
			}
		})
	}
}

func TestWorkflowTemplateServer_CreateClusterWorkflowTemplate(t *testing.T) {
	server, ctx := getClusterWorkflowTemplateServer(t)
	t.Run("Without parameter values", func(t *testing.T) {
		tmpl := unlabelled.DeepCopy()
		tmpl.Name = "foo-without-param-values"
		tmpl.Spec.Arguments.Parameters[0].Value = nil
		req := clusterwftmplpkg.ClusterWorkflowTemplateCreateRequest{
			Template: tmpl,
		}
		resp, err := server.CreateClusterWorkflowTemplate(ctx, &req)
		require.NoError(t, err)
		assert.Equal(t, "message", resp.Spec.Arguments.Parameters[0].Name)
		assert.Nil(t, resp.Spec.Arguments.Parameters[0].Value)
	})
	t.Run("With parameter values", func(t *testing.T) {
		cwftReq := clusterwftmplpkg.ClusterWorkflowTemplateCreateRequest{
			Template: unlabelled.DeepCopy(),
		}
		cwftReq.Template.Name = "foo-with-param-values"
		assert.NotContains(t, cwftReq.Template.Labels, common.LabelKeyControllerInstanceID)
		cwftRsp, err := server.CreateClusterWorkflowTemplate(ctx, &cwftReq)
		require.NoError(t, err)
		assert.NotNil(t, cwftRsp)
		// ensure the label is added
		assert.Contains(t, cwftRsp.Labels, common.LabelKeyControllerInstanceID)
		assert.Contains(t, cwftRsp.Labels, common.LabelKeyCreator)
		assert.Equal(t, userEmailLabel, cwftRsp.Labels[common.LabelKeyCreatorEmail])
	})
}

func TestWorkflowTemplateServer_GetClusterWorkflowTemplate(t *testing.T) {
	server, ctx := getClusterWorkflowTemplateServer(t)
	t.Run("Labelled", func(t *testing.T) {
		cwftRsp, err := server.GetClusterWorkflowTemplate(ctx, &clusterwftmplpkg.ClusterWorkflowTemplateGetRequest{
			Name: "cluster-workflow-template-whalesay-template2",
		})
		require.NoError(t, err)
		assert.NotNil(t, cwftRsp)
		assert.Equal(t, "cluster-workflow-template-whalesay-template2", cwftRsp.Name)
		assert.Contains(t, cwftRsp.Labels, common.LabelKeyControllerInstanceID)
	})
	t.Run("Unlabelled", func(t *testing.T) {
		_, err := server.GetClusterWorkflowTemplate(ctx, &clusterwftmplpkg.ClusterWorkflowTemplateGetRequest{
			Name: "cluster-workflow-template-whalesay-template",
		})
		require.Error(t, err)
	})
	t.Run("Unauthorized", func(t *testing.T) {
		kubeClientSet := fake.NewClientset()
		kubeClientSet.PrependReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, &authorizationv1.SelfSubjectAccessReview{
				Status: authorizationv1.SubjectAccessReviewStatus{Allowed: false},
			}, nil
		})
		wfClientset := wftFake.NewClientset(&cwftObj2)
		ctx := context.WithValue(context.WithValue(context.WithValue(logging.TestContext(t.Context()),
			auth.WfKey, wfClientset),
			auth.KubeKey, kubeClientSet),
			auth.ClaimsKey, &types.Claims{Claims: jwt.Claims{Subject: "my-sub"}})
		server := NewClusterWorkflowTemplateServer(instanceid.NewService("my-instanceid"), nil, nil)
		_, err := server.GetClusterWorkflowTemplate(ctx, &clusterwftmplpkg.ClusterWorkflowTemplateGetRequest{
			Name: "cluster-workflow-template-whalesay-template2",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "PermissionDenied")
	})
	t.Run("Permission", func(t *testing.T) {
		testPermissionCheckedFirst(t, "get", func(ctx context.Context, server clusterwftmplpkg.ClusterWorkflowTemplateServiceServer, name string) error {
			_, err := server.GetClusterWorkflowTemplate(ctx, &clusterwftmplpkg.ClusterWorkflowTemplateGetRequest{Name: name})
			return err
		})
	})
}

func TestWorkflowTemplateServer_ListClusterWorkflowTemplates(t *testing.T) {
	server, ctx := getClusterWorkflowTemplateServer(t)
	cwftReq := clusterwftmplpkg.ClusterWorkflowTemplateListRequest{}
	cwftRsp, err := server.ListClusterWorkflowTemplates(ctx, &cwftReq)
	require.NoError(t, err)
	assert.Len(t, cwftRsp.Items, 2)
	for _, item := range cwftRsp.Items {
		assert.Contains(t, item.Labels, common.LabelKeyControllerInstanceID)
	}
}

func TestWorkflowTemplateServer_DeleteClusterWorkflowTemplate(t *testing.T) {
	server, ctx := getClusterWorkflowTemplateServer(t)
	t.Run("Labelled", func(t *testing.T) {
		_, err := server.DeleteClusterWorkflowTemplate(ctx, &clusterwftmplpkg.ClusterWorkflowTemplateDeleteRequest{
			Name: "cluster-workflow-template-whalesay-template2",
		})
		require.NoError(t, err)
	})
	t.Run("Unlabelled", func(t *testing.T) {
		_, err := server.DeleteClusterWorkflowTemplate(ctx, &clusterwftmplpkg.ClusterWorkflowTemplateDeleteRequest{
			Name: "cluster-workflow-template-whalesay-template",
		})
		require.Error(t, err)
	})
	t.Run("Permission", func(t *testing.T) {
		testPermissionCheckedFirst(t, "delete", func(ctx context.Context, server clusterwftmplpkg.ClusterWorkflowTemplateServiceServer, name string) error {
			_, err := server.DeleteClusterWorkflowTemplate(ctx, &clusterwftmplpkg.ClusterWorkflowTemplateDeleteRequest{Name: name})
			return err
		})
	})
}

func TestWorkflowTemplateServer_LintClusterWorkflowTemplate(t *testing.T) {
	server, ctx := getClusterWorkflowTemplateServer(t)
	t.Run("Labelled", func(t *testing.T) {
		var cwftObj1 v1alpha1.ClusterWorkflowTemplate
		resp, err := server.LintClusterWorkflowTemplate(ctx, &clusterwftmplpkg.ClusterWorkflowTemplateLintRequest{
			Template: &cwftObj1,
		})
		require.NoError(t, err)
		assert.Contains(t, resp.Labels, common.LabelKeyControllerInstanceID)
		assert.Contains(t, resp.Labels, common.LabelKeyCreator)
		assert.Equal(t, userEmailLabel, resp.Labels[common.LabelKeyCreatorEmail])
	})

	t.Run("Without param values", func(t *testing.T) {
		tmpl := unlabelled.DeepCopy()
		tmpl.Name = "foo-without-param-values"
		tmpl.Spec.Arguments.Parameters[0].Value = nil
		req := clusterwftmplpkg.ClusterWorkflowTemplateLintRequest{
			Template: tmpl,
		}
		resp, err := server.LintClusterWorkflowTemplate(ctx, &req)
		require.NoError(t, err)
		assert.Equal(t, "message", resp.Spec.Arguments.Parameters[0].Name)
		assert.Nil(t, resp.Spec.Arguments.Parameters[0].Value)
	})
}

func TestWorkflowTemplateServer_UpdateClusterWorkflowTemplate(t *testing.T) {
	server, ctx := getClusterWorkflowTemplateServer(t)
	t.Run("Labelled", func(t *testing.T) {
		req := &clusterwftmplpkg.ClusterWorkflowTemplateUpdateRequest{
			Template: cwftObj2.DeepCopy(),
		}
		req.Template.Spec.Templates[0].Container.Image = "alpine:3.23"
		cwftRsp, err := server.UpdateClusterWorkflowTemplate(ctx, req)
		require.NoError(t, err)
		assert.Contains(t, cwftRsp.Labels, common.LabelKeyActor)
		assert.Equal(t, string(creator.ActionUpdate), cwftRsp.Labels[common.LabelKeyAction])
		assert.Equal(t, userEmailLabel, cwftRsp.Labels[common.LabelKeyActorEmail])
		assert.Equal(t, "alpine:3.23", cwftRsp.Spec.Templates[0].Container.Image)
	})
	t.Run("Unlabelled", func(t *testing.T) {
		_, err := server.UpdateClusterWorkflowTemplate(ctx, &clusterwftmplpkg.ClusterWorkflowTemplateUpdateRequest{
			Template: &unlabelled,
		})
		require.Error(t, err)
	})
}
