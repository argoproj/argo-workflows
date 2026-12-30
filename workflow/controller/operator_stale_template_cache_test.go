package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestValidationConfirmsCacheFailureAgainstAPI(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wftmpl := wfv1.MustUnmarshalWorkflowTemplate("@testdata/operator_stale_template_cache/stale-cache-wftmpl.yaml")
	cancel, controller := newController(ctx, wftmpl)
	defer cancel()

	stale := wftmpl.DeepCopy()
	stale.Spec.Templates = stale.Spec.Templates[:1]
	stale.Spec.Templates[0].Container.Args = []string{"cache"}
	require.NoError(t, controller.wftmplInformer.Informer().GetStore().Update(stale))

	woc := newWorkflowOperationCtx(ctx, wfv1.MustUnmarshalWorkflow("@testdata/operator_stale_template_cache/stale-cache-wf.yaml"), controller)
	woc.operate(ctx)

	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase, woc.wf.Status.Message)
	args := map[string][]string{}
	for _, tmpl := range woc.wf.Status.StoredTemplates {
		args[tmpl.Name] = tmpl.Container.Args
	}
	assert.Equal(t, map[string][]string{"old-entry": {"api"}, "new-entry": nil}, args)
}

func TestValidationReadsCachedTemplatesWithoutAPICalls(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wfv1.MustUnmarshalWorkflowTemplate("@testdata/operator_stale_template_cache/stale-cache-wftmpl.yaml"), wfv1.MustUnmarshalClusterWorkflowTemplate("@testdata/operator_stale_template_cache/cached-cwftmpl.yaml"))
	defer cancel()
	wfclient := controller.wfclientset.(*fakewfclientset.Clientset)
	wfclient.ClearActions()

	woc := newWorkflowOperationCtx(ctx, wfv1.MustUnmarshalWorkflow("@testdata/operator_stale_template_cache/cached-templates-wf.yaml"), controller)
	woc.operate(ctx)

	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase, woc.wf.Status.Message)
	for _, action := range wfclient.Actions() {
		assert.False(t, action.Matches("get", "workflowtemplates"), "cached WorkflowTemplate must not be read from the API")
		assert.False(t, action.Matches("get", "clusterworkflowtemplates"), "cached ClusterWorkflowTemplate must not be read from the API")
	}
}
