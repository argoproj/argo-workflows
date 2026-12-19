package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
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
	require.NoError(t, controller.wftmplInformer.Informer().GetStore().Update(stale))

	woc := newWorkflowOperationCtx(ctx, wfv1.MustUnmarshalWorkflow(staleCacheWF), controller)
	woc.operate(ctx)

	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase, woc.wf.Status.Message)
	require.Len(t, woc.wf.Status.StoredTemplates, 1)
	for _, tmpl := range woc.wf.Status.StoredTemplates {
		assert.Equal(t, "new-entry", tmpl.Name)
	}
}
