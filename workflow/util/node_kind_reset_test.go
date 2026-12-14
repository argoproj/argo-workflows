package util

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// taskSetNodesWorkflow is a failed steps workflow whose single group ran a
// pod, an HTTP and a plugin step. phase is the phase of the HTTP and plugin
// nodes; the pod succeeded.
func taskSetNodesWorkflow(phase wfv1.NodePhase) *wfv1.Workflow {
	return wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: wf
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: pod
        template: pod
      - name: http
        template: http
      - name: plugin
        template: plugin
  - name: pod
    container:
      image: busybox
  - name: http
    http:
      url: http://example.com
  - name: plugin
    plugin:
      hello: {}
status:
  phase: Failed
  nodes:
    wf:
      id: wf
      name: wf
      type: Steps
      phase: Failed
      children: [wf-g]
    wf-g:
      id: wf-g
      name: wf[0]
      type: StepGroup
      boundaryID: wf
      phase: Failed
      children: [wf-pod, wf-http, wf-plugin]
    wf-pod:
      id: wf-pod
      name: wf[0].pod
      type: Pod
      boundaryID: wf
      phase: Succeeded
    wf-http:
      id: wf-http
      name: wf[0].http
      type: HTTP
      boundaryID: wf
      phase: ` + string(phase) + `
      message: http message
    wf-plugin:
      id: wf-plugin
      name: wf[0].plugin
      type: Plugin
      boundaryID: wf
      phase: ` + string(phase) + `
      message: plugin message
`)
}

// TestNodeKindRetryDeletesFailedTaskSetNodes pins that argo retry deletes a
// failed HTTP or plugin node, as it does a failed pod node, but deletes no pod
// for it, and keeps a succeeded pod.
func TestNodeKindRetryDeletesFailedTaskSetNodes(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := taskSetNodesWorkflow(wfv1.NodeFailed)
	newWf, podsToDelete, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
	require.NoError(t, err)
	assert.Empty(t, podsToDelete)
	assert.False(t, newWf.Status.Nodes.Has("wf-http"))
	assert.False(t, newWf.Status.Nodes.Has("wf-plugin"))
	pod, err := newWf.Status.Nodes.Get("wf-pod")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeSucceeded, pod.Phase)
	assert.Equal(t, wfv1.NodeTypePod, pod.Type)
	assert.Equal(t, wfv1.NodeRunning, newWf.Status.Nodes["wf"].Phase)
	assert.Equal(t, wfv1.NodeRunning, newWf.Status.Nodes["wf-g"].Phase)
}

// TestNodeKindMemoizedResubmitKeepsTaskSetNodes pins that a memoized
// resubmit turns a succeeded pod node into a Skipped placeholder pointing at
// the original pod, but carries a succeeded HTTP or plugin node over as it
// was, under the new workflow's name.
func TestNodeKindMemoizedResubmitKeepsTaskSetNodes(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := taskSetNodesWorkflow(wfv1.NodeSucceeded)
	newWf, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
	require.NoError(t, err)
	get := func(name string) *wfv1.NodeStatus {
		node, err := newWf.Status.Nodes.Get(newWf.NodeID(newWf.Name + name))
		require.NoError(t, err, name)
		return node
	}
	pod := get("[0].pod")
	assert.Equal(t, wfv1.NodeTypeSkipped, pod.Type)
	assert.Equal(t, wfv1.NodeSkipped, pod.Phase)
	assert.Equal(t, "original pod: wf-pod", pod.Message)
	for name, message := range map[string]string{"[0].http": "http message", "[0].plugin": "plugin message"} {
		node := get(name)
		assert.Equal(t, wfv1.NodeSucceeded, node.Phase, name)
		assert.Equal(t, message, node.Message, name)
	}
	assert.Equal(t, wfv1.NodeTypeHTTP, get("[0].http").Type)
	assert.Equal(t, wfv1.NodeTypePlugin, get("[0].plugin").Type)
}

// TestNodeKindMemoizedResubmitReRunsUnfinishedTaskSetNodes pins that a
// memoized resubmit deletes an HTTP or plugin node that did not finish, so
// the new workflow runs it again.
func TestNodeKindMemoizedResubmitReRunsUnfinishedTaskSetNodes(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := taskSetNodesWorkflow(wfv1.NodeRunning)
	newWf, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
	require.NoError(t, err)
	assert.False(t, newWf.Status.Nodes.Has(newWf.NodeID(newWf.Name+"[0].http")))
	assert.False(t, newWf.Status.Nodes.Has(newWf.NodeID(newWf.Name+"[0].plugin")))
	assert.True(t, newWf.Status.Nodes.Has(newWf.NodeID(newWf.Name+"[0].pod")))
}

// TestMemoizedResubmitActorPlaceholder pins that a memoized resubmit turns a
// succeeded actor node into a Skipped placeholder that names the original
// actor step, not a pod.
func TestMemoizedResubmitActorPlaceholder(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: wf
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: act
        template: act
      - name: pod
        template: pod
  - name: act
    actor:
      image: busybox@sha256:0000000000000000000000000000000000000000000000000000000000000000
      command: [true]
  - name: pod
    container:
      image: busybox
status:
  phase: Failed
  nodes:
    wf:
      id: wf
      name: wf
      type: Steps
      phase: Failed
      children: [wf-g]
    wf-g:
      id: wf-g
      name: wf[0]
      type: StepGroup
      boundaryID: wf
      phase: Failed
      children: [wf-act, wf-pod]
    wf-act:
      id: wf-act
      name: wf[0].act
      type: Actor
      templateName: act
      boundaryID: wf
      phase: Succeeded
    wf-pod:
      id: wf-pod
      name: wf[0].pod
      type: Pod
      templateName: pod
      boundaryID: wf
      phase: Failed
`)
	newWf, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
	require.NoError(t, err)
	act, err := newWf.Status.Nodes.Get(newWf.NodeID(newWf.Name + "[0].act"))
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeTypeSkipped, act.Type)
	assert.Equal(t, wfv1.NodeSkipped, act.Phase)
	assert.Equal(t, "original actor step: wf-act", act.Message)
}
