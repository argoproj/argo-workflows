package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestNodeRequiresHttpReconciliation(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	woc := &wfOperationCtx{
		wf: &v1alpha1.Workflow{
			ObjectMeta: v1.ObjectMeta{
				Name: "test-wf",
			},
			Status: v1alpha1.WorkflowStatus{
				Nodes: v1alpha1.Nodes{
					"test-wf-1996333140": v1alpha1.NodeStatus{
						Name: "not-needed",
						Type: v1alpha1.NodeTypePod,
					},
					"test-wf-3939368189": v1alpha1.NodeStatus{
						Name:     "parent",
						Type:     v1alpha1.NodeTypeSteps,
						Children: []string{"test-wf-1430055856"},
					},
					"test-wf-1430055856": v1alpha1.NodeStatus{
						Name: "child-http",
						Type: v1alpha1.NodeTypeHTTP,
					},
				},
			},
		},
	}

	assert.False(t, woc.nodeRequiresTaskSetReconciliation(ctx, "not-needed"))
	assert.True(t, woc.nodeRequiresTaskSetReconciliation(ctx, "child-http"))
	assert.True(t, woc.nodeRequiresTaskSetReconciliation(ctx, "parent"))
}

// A parent may reference a child ID whose node has not been created yet (e.g. executeTemplate
// returned ErrDeadlineExceeded after the DAG task was connected). This must not crash the controller.
func TestNodeRequiresTaskSetReconciliationDanglingChild(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := &v1alpha1.Workflow{ObjectMeta: v1.ObjectMeta{Name: "test-wf"}}
	onExitID := wf.NodeID("test-wf.onExit")
	noHTTPID := wf.NodeID("no-http-parent")
	httpID := wf.NodeID("child-http")
	// referenced as a child but never created
	missingID := wf.NodeID("test-wf.onExit.set-end-state")
	wf.Status.Nodes = v1alpha1.Nodes{
		onExitID: v1alpha1.NodeStatus{ID: onExitID, Name: "test-wf.onExit", Type: v1alpha1.NodeTypeDAG, Children: []string{missingID, httpID}},
		noHTTPID: v1alpha1.NodeStatus{ID: noHTTPID, Name: "no-http-parent", Type: v1alpha1.NodeTypeDAG, Children: []string{missingID}},
		httpID:   v1alpha1.NodeStatus{ID: httpID, Name: "child-http", Type: v1alpha1.NodeTypeHTTP},
	}
	woc := &wfOperationCtx{log: logging.RequireLoggerFromContext(ctx), wf: wf}

	assert.NotPanics(t, func() {
		// dangling child is skipped; the existing HTTP sibling is still found
		assert.True(t, woc.nodeRequiresTaskSetReconciliation(ctx, "test-wf.onExit"))
		// only a dangling child: no reconciliation needed
		assert.False(t, woc.nodeRequiresTaskSetReconciliation(ctx, "no-http-parent"))
	})
}
