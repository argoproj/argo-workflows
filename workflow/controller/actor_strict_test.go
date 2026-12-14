package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
)

// withUnknownActorField returns obj, as the API server stores it, with an
// unknown field in the actor template of its first template, which the
// minimal CRDs keep.
func withUnknownActorField(t *testing.T, obj runtime.Object) *unstructured.Unstructured {
	t.Helper()
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	require.NoError(t, err)
	un := &unstructured.Unstructured{Object: m}
	templates, _, err := unstructured.NestedSlice(un.Object, "spec", "templates")
	require.NoError(t, err)
	templates[0].(map[string]any)["actor"].(map[string]any)["order"] = "strict"
	require.NoError(t, unstructured.SetNestedSlice(un.Object, templates, "spec", "templates"))
	return un
}

// A workflow whose own actor template has an unknown field fails at its
// first reconcile, before the checks against the actors configuration.
func TestActorStrictDecodeWorkflow(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: strict
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    actor:
      image: ` + actorImage + `
      command: [true]
`)
	_, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	gvr := wfv1.SchemeGroupVersion.WithResource(workflow.WorkflowPlural)
	_, err = controller.dynamicInterface.Resource(gvr).Namespace(wf.Namespace).Create(ctx, withUnknownActorField(t, wf), metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return controller.wfQueue.Len() > 0 }, 10*time.Second, 10*time.Millisecond)

	require.True(t, controller.processNextItem(ctx))
	stored, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, wfv1.WorkflowFailed, stored.Status.Phase)
	assert.Contains(t, stored.Status.Message, "invalid spec: templates.main: ")
	assert.Contains(t, stored.Status.Message, `unknown field "order"`)
}

// An actor template with an unknown field fails the workflow at its first
// reconcile also when it comes from a WorkflowTemplate or a
// ClusterWorkflowTemplate.
func TestActorStrictDecodeReferencedTemplates(t *testing.T) {
	actorTemplate := `
  templates:
  - name: main
    actor:
      image: ` + actorImage + `
      command: [true]
`
	wft := wfv1.MustUnmarshalWorkflowTemplate(`
apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata:
  name: shared
  namespace: default
spec:` + actorTemplate)
	cwft := wfv1.MustUnmarshalClusterWorkflowTemplate(`
apiVersion: argoproj.io/v1alpha1
kind: ClusterWorkflowTemplate
metadata:
  name: cluster-shared
spec:` + actorTemplate)
	for _, tc := range []struct {
		name, ref, message string
		obj                runtime.Object
		plural, namespace  string
	}{
		{"WorkflowTemplate", "templateRef: {name: shared, template: main}", "WorkflowTemplate shared: templates.main: ", wft, workflow.WorkflowTemplatePlural, "default"},
		{"ClusterWorkflowTemplate", "templateRef: {name: cluster-shared, template: main, clusterScope: true}", "ClusterWorkflowTemplate cluster-shared: templates.main: ", cwft, workflow.ClusterWorkflowTemplatePlural, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newActorHarness(t, `
metadata:
  name: actors
  namespace: default
  uid: actors-uid
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: shared
        `+tc.ref+`
`, wft, cwft, func(c *WorkflowController) {
				c.validateOpts.ActorRuntime = &validate.ActorRuntimeInfo{Configured: true, AnyNamespace: func(string) validate.ActorNamespaceLimits { return validate.ActorNamespaceLimits{} }}
			})
			resource := h.controller.dynamicInterface.Resource(wfv1.SchemeGroupVersion.WithResource(tc.plural)).Namespace(tc.namespace)
			_, err := resource.Update(h.ctx(), withUnknownActorField(t, tc.obj), metav1.UpdateOptions{})
			require.NoError(t, err)

			h.reconcileOnce()
			stored := h.stored()
			assert.Equal(t, wfv1.WorkflowFailed, stored.Status.Phase, stored.Status.Message)
			assert.Contains(t, stored.Status.Message, "invalid spec: "+tc.message)
			assert.Contains(t, stored.Status.Message, `unknown field "order"`)
		})
	}

	t.Run("KnownFields", func(t *testing.T) {
		h := newActorHarness(t, `
metadata:
  name: actors
  namespace: default
  uid: actors-uid
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: shared
        templateRef: {name: shared, template: main}
`, wft, func(c *WorkflowController) {
			c.validateOpts.ActorRuntime = &validate.ActorRuntimeInfo{Configured: true, AnyNamespace: func(string) validate.ActorNamespaceLimits { return validate.ActorNamespaceLimits{} }}
		})
		h.reconcileOnce()
		assert.Equal(t, wfv1.WorkflowRunning, h.stored().Status.Phase, h.stored().Status.Message)
	})
}
