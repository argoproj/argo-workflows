package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

const staleCacheWFT = `
apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata:
  name: stale-cache-wft
  namespace: default
spec:
  templates:
  - name: old-entry
    container:
      image: busybox
      args: [api]
  - name: new-entry
    container:
      image: busybox
`

const staleCacheWF = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: stale-cache-wf
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: cached
        templateRef:
          name: stale-cache-wft
          template: old-entry
    - - name: call
        templateRef:
          name: stale-cache-wft
          template: new-entry
`

func TestValidationConfirmsCacheFailureAgainstAPI(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wftmpl := wfv1.MustUnmarshalWorkflowTemplate(staleCacheWFT)
	cancel, controller := newController(ctx, wftmpl)
	defer cancel()

	stale := wftmpl.DeepCopy()
	stale.Spec.Templates = stale.Spec.Templates[:1]
	stale.Spec.Templates[0].Container.Args = []string{"cache"}
	require.NoError(t, controller.wftmplInformer.Informer().GetStore().Update(stale))

	woc := newWorkflowOperationCtx(ctx, wfv1.MustUnmarshalWorkflow(staleCacheWF), controller)
	woc.operate(ctx)

	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase, woc.wf.Status.Message)
	args := map[string][]string{}
	for _, tmpl := range woc.wf.Status.StoredTemplates {
		args[tmpl.Name] = tmpl.Container.Args
	}
	assert.Equal(t, map[string][]string{"old-entry": {"api"}, "new-entry": nil}, args)
}

const cachedCWFT = `
apiVersion: argoproj.io/v1alpha1
kind: ClusterWorkflowTemplate
metadata:
  name: cached-cwft
spec:
  templates:
  - name: entry
    container:
      image: busybox
`

const cachedTemplatesWF = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: cached-templates-wf
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: namespaced
        templateRef:
          name: stale-cache-wft
          template: old-entry
      - name: cluster
        templateRef:
          name: cached-cwft
          template: entry
          clusterScope: true
`

func TestValidationReadsCachedTemplatesWithoutAPICalls(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wfv1.MustUnmarshalWorkflowTemplate(staleCacheWFT), wfv1.MustUnmarshalClusterWorkflowTemplate(cachedCWFT))
	defer cancel()
	wfclient := controller.wfclientset.(*fakewfclientset.Clientset)
	wfclient.ClearActions()

	woc := newWorkflowOperationCtx(ctx, wfv1.MustUnmarshalWorkflow(cachedTemplatesWF), controller)
	woc.operate(ctx)

	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase, woc.wf.Status.Message)
	for _, action := range wfclient.Actions() {
		assert.False(t, action.Matches("get", "workflowtemplates"), "cached WorkflowTemplate must not be read from the API")
		assert.False(t, action.Matches("get", "clusterworkflowtemplates"), "cached ClusterWorkflowTemplate must not be read from the API")
	}
}
