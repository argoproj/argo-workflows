package controller

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/templateresolution"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
)

// A DAG task name can be built from a parameter, so validate.Workflow only sees
// a placeholder for it. When the DAG is reachable only through a dynamic
// templateRef, validation never looks inside it at all, so a resolved name such
// as "us_east_1" first appears while the controller runs. The depends parser
// splits a name at its underscores, so the dependent task would wait for a task
// that never exists and the DAG would hang instead of failing.
const dagRuntimeTaskNameWFT = `
apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata:
  name: dag-runtime-task-name-wft
  namespace: default
spec:
  templates:
  - name: inner
    inputs:
      parameters:
      - name: region
    dag:
      tasks:
      - name: "deploy-per-app-{{inputs.parameters.region}}"
        template: echo
      - name: check
        template: echo
        depends: "deploy-per-app-{{inputs.parameters.region}}"
  - name: echo
    container:
      image: busybox
      command: [echo, hi]
`

const dagRuntimeTaskNameManifestFmt = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: dag-runtime-task-name
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: pick
        template: gen
      - name: run
        depends: pick
        templateRef:
          name: "{{tasks.pick.outputs.parameters.wft}}"
          template: inner
        arguments:
          parameters:
          - name: region
            value: %s
  - name: gen
    container:
      image: busybox
      command: [echo]
    outputs:
      parameters:
      - name: wft
        valueFrom:
          path: /tmp/wft
`

// dagRuntimeTaskNameRun validates the workflow as it would be on submit,
// completes the "gen" pod so that the dynamic templateRef resolves to wft, then
// reconciles a few more times.
func dagRuntimeTaskNameRun(t *testing.T, region, wftManifest string) *wfOperationCtx {
	t.Helper()
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(fmt.Sprintf(dagRuntimeTaskNameManifestFmt, region))
	wft := wfv1.MustUnmarshalWorkflowTemplate(wftManifest)
	cancel, controller := newController(ctx, wf, wft)
	t.Cleanup(cancel)

	wftmplGetter := templateresolution.WrapWorkflowTemplateInterface(controller.wfclientset.ArgoprojV1alpha1().WorkflowTemplates(wf.Namespace))
	cwftmplGetter := templateresolution.WrapClusterWorkflowTemplateInterface(controller.wfclientset.ArgoprojV1alpha1().ClusterWorkflowTemplates())
	require.NoError(t, validate.Workflow(ctx, wftmplGetter, cwftmplGetter, wf.DeepCopy(), nil, validate.Opts{}))

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	setPodPhases(ctx, woc, func(n *wfv1.NodeStatus) apiv1.PodPhase {
		if n.TemplateName == "gen" {
			return apiv1.PodSucceeded
		}
		return ""
	}, withOutputs(ctx, wfv1.Outputs{Parameters: []wfv1.Parameter{{Name: "wft", Value: wfv1.AnyStringPtr(wft.Name)}}}))
	for range 5 {
		// the fake clientset leaves the phase of a new pod empty, which the
		// controller treats as an error
		setPodPhases(ctx, woc, func(n *wfv1.NodeStatus) apiv1.PodPhase {
			if n.TemplateName == "echo" {
				return apiv1.PodPending
			}
			return ""
		})
		woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
		woc.operate(ctx)
	}
	return woc
}

func TestDAGRejectsInvalidRuntimeTaskName(t *testing.T) {
	woc := dagRuntimeTaskNameRun(t, "us_east_1", dagRuntimeTaskNameWFT)

	assert.Equal(t, wfv1.WorkflowError, woc.wf.Status.Phase, "workflow must Error, not hang Running")

	run := woc.wf.Status.Nodes.FindByDisplayName("run")
	require.NotNil(t, run, "the dynamic DAG node should exist")
	assert.Equal(t, wfv1.NodeError, run.Phase, "the DAG node must Error when a resolved task name is invalid")
	assert.Contains(t, run.Message, "us_east_1")
}

func TestDAGRunsValidRuntimeTaskName(t *testing.T) {
	woc := dagRuntimeTaskNameRun(t, "us-east-1", dagRuntimeTaskNameWFT)

	run := woc.wf.Status.Nodes.FindByDisplayName("run")
	require.NotNil(t, run, "the dynamic DAG node should exist")
	assert.NotEqual(t, wfv1.NodeError, run.Phase, "a valid resolved task name must not be rejected")
	assert.NotNil(t, woc.wf.Status.Nodes.FindByDisplayName("deploy-per-app-us-east-1"), "the task must be dispatched under its resolved name")
}

// Two names that resolve to the same string are as bad as an invalid one: the
// controller creates a single node for them, so one of the tasks silently
// never runs. Validation cannot see it, because the placeholder keeps the two
// names distinct until the parameter is substituted.
const dagDuplicateTaskNameWFT = `
apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata:
  name: dag-duplicate-task-name-wft
  namespace: default
spec:
  templates:
  - name: inner
    inputs:
      parameters:
      - name: region
    dag:
      tasks:
      - name: "t-{{inputs.parameters.region}}"
        template: echo
      - name: t-x
        template: echo
  - name: echo
    container:
      image: busybox
      command: [echo, hi]
`

func TestDAGRejectsDuplicateResolvedTaskName(t *testing.T) {
	woc := dagRuntimeTaskNameRun(t, "x", dagDuplicateTaskNameWFT)

	assert.Equal(t, wfv1.WorkflowError, woc.wf.Status.Phase, "workflow must Error, not leave a task silently unrun")

	run := woc.wf.Status.Nodes.FindByDisplayName("run")
	require.NotNil(t, run, "the dynamic DAG node should exist")
	assert.Equal(t, wfv1.NodeError, run.Phase, "the DAG node must Error when two resolved task names match")
	assert.Contains(t, run.Message, "t-x")
	assert.Contains(t, run.Message, "not unique")
}
