package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

var allNodeTypes = []wfv1.NodeType{
	wfv1.NodeTypePod, wfv1.NodeTypeContainer, wfv1.NodeTypeSteps, wfv1.NodeTypeStepGroup, wfv1.NodeTypeDAG,
	wfv1.NodeTypeTaskGroup, wfv1.NodeTypeRetry, wfv1.NodeTypeSkipped, wfv1.NodeTypeSuspend, wfv1.NodeTypeHTTP, wfv1.NodeTypePlugin,
	wfv1.NodeTypeActor,
}

// TestNodeKindActivePodsCounter pins that, without an actor, only Pod nodes
// count as active pods for the workflow's parallelism, and a Pod node only
// once its task has somewhere to run (here: enqueued for a pool), in a
// matching boundary, while Pending or Running and not waiting for a lock.
// TestCountersActorNodes covers Actor nodes that have an actor.
func TestNodeKindActivePodsCounter(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wfv1.MustUnmarshalWorkflow(helloWorldWf), controller)
	pooled := &wfv1.PooledTaskStatus{}
	for _, nodeType := range allNodeTypes {
		node := wfv1.NodeStatus{ID: "n", Type: nodeType, Phase: wfv1.NodeRunning, BoundaryID: "b", PooledTask: pooled}
		assert.Equal(t, nodeType == wfv1.NodeTypePod, woc.getActivePodsCounter("b")(node), nodeType)
		assert.Equal(t, nodeType == wfv1.NodeTypePod, woc.getActivePodsCounter("")(node), nodeType)
		assert.False(t, woc.getActivePodsCounter("other")(node), nodeType)
	}
	pod := wfv1.NodeStatus{ID: "n", Type: wfv1.NodeTypePod, Phase: wfv1.NodePending, PooledTask: pooled}
	assert.True(t, woc.getActivePodsCounter("")(pod))
	pod.PooledTask = nil
	assert.False(t, woc.getActivePodsCounter("")(pod), "no pod and not pooled")
	pod.PooledTask = pooled
	pod.SynchronizationStatus = &wfv1.NodeSynchronizationStatus{Waiting: "lock"}
	assert.False(t, woc.getActivePodsCounter("")(pod), "waiting for a lock")
	pod.SynchronizationStatus = nil
	pod.Phase = wfv1.NodeSucceeded
	assert.False(t, woc.getActivePodsCounter("")(pod), "finished")
}

// TestNodeKindOutboundNodes pins that a skipped, suspend, HTTP, plugin or actor node
// is its own outbound node, and a retry node's is its last child.
func TestNodeKindOutboundNodes(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wfv1.MustUnmarshalWorkflow(helloWorldWf), controller)
	for _, nodeType := range []wfv1.NodeType{wfv1.NodeTypeSkipped, wfv1.NodeTypeSuspend, wfv1.NodeTypeHTTP, wfv1.NodeTypePlugin, wfv1.NodeTypeActor} {
		woc.wf.Status.Nodes = wfv1.Nodes{"n": {ID: "n", Name: "n", Type: nodeType, Children: []string{"c"}}}
		assert.Equal(t, []string{"n"}, woc.getOutboundNodes(ctx, "n"), nodeType)
	}
	woc.wf.Status.Nodes = wfv1.Nodes{
		"r":  {ID: "r", Name: "r", Type: wfv1.NodeTypeRetry, Children: []string{"r0", "r1"}},
		"r0": {ID: "r0", Name: "r(0)", Type: wfv1.NodeTypeHTTP},
		"r1": {ID: "r1", Name: "r(1)", Type: wfv1.NodeTypeHTTP},
	}
	assert.Equal(t, []string{"r1"}, woc.getOutboundNodes(ctx, "r"))
}

// TestNodeKindReconciliationNeeded pins which workflows the controller's
// informer filter lets through to be reconciled.
func TestNodeKindReconciliationNeeded(t *testing.T) {
	for _, tt := range []struct {
		name       string
		completed  string
		finalizers []string
		want       bool
	}{
		{"Running", "", nil, true},
		{"CompletedFalse", "false", nil, true},
		{"Completed", "true", nil, false},
		{"CompletedWithArtifactGCFinalizer", "true", []string{common.FinalizerArtifactGC}, true},
		{"CompletedWithActorsFinalizer", "true", []string{common.FinalizerActors}, true},
		{"CompletedWithOtherFinalizer", "true", []string{"example.com/other"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wf := &wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{Finalizers: tt.finalizers}}
			if tt.completed != "" {
				wf.Labels = map[string]string{common.LabelKeyCompleted: tt.completed}
			}
			assert.Equal(t, tt.want, reconciliationNeeded(wf))
		})
	}
}

// TestNodeKindDeleteTaskAndNodePatch pins the patches that remove the
// finished HTTP and plugin tasks from the WorkflowTaskSet: exactly their
// spec.tasks and status.nodes entries, and nothing else. A finished actor
// task's spec.actorDispatch entry goes too.
func TestNodeKindDeleteTaskAndNodePatch(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wfv1.MustUnmarshalWorkflow(helloWorldWf), controller)
	nodes := wfv1.Nodes{
		"http-done":      {ID: "http-done", Type: wfv1.NodeTypeHTTP, Phase: wfv1.NodeSucceeded},
		"plugin-failed":  {ID: "plugin-failed", Type: wfv1.NodeTypePlugin, Phase: wfv1.NodeFailed},
		"http-running":   {ID: "http-running", Type: wfv1.NodeTypeHTTP, Phase: wfv1.NodeRunning},
		"pod-done":       {ID: "pod-done", Type: wfv1.NodeTypePod, Phase: wfv1.NodeSucceeded},
		"suspend-done":   {ID: "suspend-done", Type: wfv1.NodeTypeSuspend, Phase: wfv1.NodeSucceeded},
		"plugin-pending": {ID: "plugin-pending", Type: wfv1.NodeTypePlugin, Phase: wfv1.NodePending},
	}
	tasksPatch, nodesPatch := woc.getDeleteTaskAndNodePatch(nodes)
	deleted := map[string]any{"http-done": nil, "plugin-failed": nil}
	assert.Equal(t, map[string]any{"spec": map[string]any{"tasks": deleted}}, tasksPatch)
	assert.Equal(t, map[string]any{"status": map[string]any{"nodes": deleted}}, nodesPatch)

	// A finished actor node's hand-out settings are deleted with its task.
	nodes["actor-done"] = wfv1.NodeStatus{ID: "actor-done", Type: wfv1.NodeTypeActor, Phase: wfv1.NodeSucceeded}
	nodes["actor-running"] = wfv1.NodeStatus{ID: "actor-running", Type: wfv1.NodeTypeActor, Phase: wfv1.NodeRunning}
	tasksPatch, nodesPatch = woc.getDeleteTaskAndNodePatch(nodes)
	deleted["actor-done"] = nil
	assert.Equal(t, map[string]any{"spec": map[string]any{"tasks": deleted, "actorDispatch": map[string]any{"actor-done": nil}}}, tasksPatch)
	assert.Equal(t, map[string]any{"status": map[string]any{"nodes": deleted}}, nodesPatch)
}

// TestNodeKindShutdownAndDeadline pins which unfinished nodes
// failNodesWithoutCreatedPodsAfterDeadlineOrShutdown fails: on Stop, every
// HTTP, plugin or actor node and every running suspend node, but not a pod
// node, which its pod's reconciliation ends; past the workflow deadline,
// Pending nodes, running suspend nodes and actor nodes, so a running HTTP or
// plugin node is left to its agent, but a running actor node is not.
func TestNodeKindShutdownAndDeadline(t *testing.T) {
	newWoc := func(t *testing.T, shutdown wfv1.ShutdownStrategy) *wfOperationCtx {
		ctx := logging.TestContext(t.Context())
		wf := wfv1.MustUnmarshalWorkflow(helloWorldWf)
		wf.Spec.Shutdown = shutdown
		wf.Status.Phase = wfv1.WorkflowRunning
		wf.Status.Nodes = wfv1.Nodes{}
		for name, node := range map[string]wfv1.NodeStatus{
			"http-running":    {Type: wfv1.NodeTypeHTTP, Phase: wfv1.NodeRunning},
			"plugin-pending":  {Type: wfv1.NodeTypePlugin, Phase: wfv1.NodePending},
			"http-done":       {Type: wfv1.NodeTypeHTTP, Phase: wfv1.NodeSucceeded},
			"suspend-running": {Type: wfv1.NodeTypeSuspend, Phase: wfv1.NodeRunning},
			"pod-running":     {Type: wfv1.NodeTypePod, Phase: wfv1.NodeRunning},
			"pod-pending":     {Type: wfv1.NodeTypePod, Phase: wfv1.NodePending},
			"actor-running":   {Type: wfv1.NodeTypeActor, Phase: wfv1.NodeRunning},
		} {
			node.Name = name
			node.ID = wf.NodeID(name)
			wf.Status.Nodes[node.ID] = node
		}
		cancel, controller := newController(ctx)
		t.Cleanup(cancel)
		return newWorkflowOperationCtx(ctx, wf, controller)
	}
	phases := func(woc *wfOperationCtx) map[string]wfv1.NodePhase {
		out := map[string]wfv1.NodePhase{}
		for _, node := range woc.wf.Status.Nodes {
			out[node.Name] = node.Phase
		}
		return out
	}
	t.Run("Stop", func(t *testing.T) {
		woc := newWoc(t, wfv1.ShutdownStrategyStop)
		woc.failNodesWithoutCreatedPodsAfterDeadlineOrShutdown(logging.TestContext(t.Context()))
		assert.Equal(t, map[string]wfv1.NodePhase{
			"http-running":    wfv1.NodeFailed,
			"plugin-pending":  wfv1.NodeFailed,
			"http-done":       wfv1.NodeSucceeded,
			"suspend-running": wfv1.NodeFailed,
			"pod-running":     wfv1.NodeRunning,
			"pod-pending":     wfv1.NodePending,
			"actor-running":   wfv1.NodeFailed,
		}, phases(woc))
		assert.Equal(t, "Stopped with strategy 'Stop'", woc.wf.Status.Nodes[woc.wf.NodeID("http-running")].Message)
	})
	t.Run("Deadline", func(t *testing.T) {
		woc := newWoc(t, "")
		past := time.Now().UTC().Add(-time.Minute)
		woc.workflowDeadline = &past
		woc.failNodesWithoutCreatedPodsAfterDeadlineOrShutdown(logging.TestContext(t.Context()))
		assert.Equal(t, map[string]wfv1.NodePhase{
			"http-running":    wfv1.NodeRunning,
			"plugin-pending":  wfv1.NodeFailed,
			"http-done":       wfv1.NodeSucceeded,
			"suspend-running": wfv1.NodeFailed,
			"pod-running":     wfv1.NodeRunning,
			"pod-pending":     wfv1.NodeFailed,
			"actor-running":   wfv1.NodeFailed,
		}, phases(woc))
		assert.Equal(t, common.DeadlineExceededMessage, woc.wf.Status.Nodes[woc.wf.NodeID("pod-pending")].Message)
	})
}

// TestNodeKindNoAgentPodWithoutTasks pins that no argo-agent pod is created
// while the operation offers no HTTP or plugin task.
func TestNodeKindNoAgentPodWithoutTasks(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wfv1.MustUnmarshalWorkflow(helloWorldWf), controller)
	require.NoError(t, woc.reconcileAgentPod(ctx))
	pods, err := listPods(ctx, woc)
	require.NoError(t, err)
	assert.Empty(t, pods.Items)
}
