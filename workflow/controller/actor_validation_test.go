package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
)

// TestActorTemplateRefusedWithoutRuntime checks that the controller, which
// has no actor runtime, fails a workflow with an actor template at
// validation, before it creates any node or pod.
func TestActorTemplateRefusedWithoutRuntime(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(`
metadata:
  name: actor
spec:
  entrypoint: main
  templates:
  - name: main
    actor:
      image: my/agent@sha256:0000000000000000000000000000000000000000000000000000000000000000
      command: [sh, -c, "true"]
`)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
	assert.Equal(t, "invalid spec: "+validate.ActorRuntimeNotConfiguredMessage, woc.wf.Status.Message)
	assert.Empty(t, woc.wf.Status.Nodes)
	pods, err := listPods(ctx, woc)
	require.NoError(t, err)
	assert.Empty(t, pods.Items)
}

// TestActorTemplateBehindVariable checks an actor template that validation
// can't see, behind a templateRef with a variable: its step errors with the
// message validation gives, and runs no pod.
func TestActorTemplateBehindVariable(t *testing.T) {
	wftmpl := wfv1.MustUnmarshalWorkflowTemplate(`
metadata: {name: shared, namespace: default}
spec:
  templates:
  - name: agent
    actor:
      image: my/agent@sha256:0000000000000000000000000000000000000000000000000000000000000000
      command: [sh, -c, "true"]
`)
	for name, main := range map[string]string{
		"step":     `steps: [[{name: a, templateRef: {name: shared, template: "{{item}}"}, withItems: [agent]}]]`,
		"DAG task": `dag: {tasks: [{name: a, templateRef: {name: shared, template: "{{item}}"}, withItems: [agent]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			wf := wfv1.MustUnmarshalWorkflow(`
metadata: {name: actor, namespace: default}
spec:
  entrypoint: main
  templates:
  - name: main
    ` + main + `
`)
			ctx := logging.TestContext(t.Context())
			cancel, controller := newController(ctx, wf, wftmpl)
			defer cancel()

			woc := newWorkflowOperationCtx(ctx, wf, controller)
			woc.operate(ctx)

			assert.Contains(t, []wfv1.WorkflowPhase{wfv1.WorkflowError, wfv1.WorkflowFailed}, woc.wf.Status.Phase, woc.wf.Status.Message)
			node := woc.wf.Status.Nodes.FindByDisplayName("a(0:agent)")
			require.NotNil(t, node)
			assert.Equal(t, wfv1.NodeError, node.Phase)
			assert.Equal(t, validate.ActorRuntimeNotConfiguredMessage, node.Message)
			pods, err := listPods(ctx, woc)
			require.NoError(t, err)
			assert.Empty(t, pods.Items)
		})
	}
}
