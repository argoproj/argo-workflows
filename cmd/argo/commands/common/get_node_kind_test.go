package common

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

// TestNodeKindIsExecutionNode pins which node types argo get prints as
// leaves of the tree.
func TestNodeKindIsExecutionNode(t *testing.T) {
	execution := map[wfv1.NodeType]bool{
		wfv1.NodeTypePod:     true,
		wfv1.NodeTypeSkipped: true,
		wfv1.NodeTypeSuspend: true,
		wfv1.NodeTypeHTTP:    true,
		wfv1.NodeTypePlugin:  true,
	}
	for _, nodeType := range []wfv1.NodeType{
		wfv1.NodeTypePod, wfv1.NodeTypeContainer, wfv1.NodeTypeSteps, wfv1.NodeTypeStepGroup, wfv1.NodeTypeDAG,
		wfv1.NodeTypeTaskGroup, wfv1.NodeTypeRetry, wfv1.NodeTypeSkipped, wfv1.NodeTypeSuspend, wfv1.NodeTypeHTTP, wfv1.NodeTypePlugin,
	} {
		assert.Equal(t, execution[nodeType], isExecutionNode(nodeType), nodeType)
	}
}

// TestNodeKindRenderTree pins that HTTP, plugin, suspend and skipped nodes
// print under their step group in start order, and that a node of a type
// argo get does not render (here a Container node) is left out.
func TestNodeKindRenderTree(t *testing.T) {
	base := metav1.NewTime(time.Now())
	sec := func(n int) metav1.Time { return metav1.NewTime(base.Add(time.Duration(n) * time.Second)) }
	wf := &wfv1.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "root"},
		Status: wfv1.WorkflowStatus{
			Nodes: wfv1.Nodes{
				"root":    {ID: "root", Name: "root", Type: wfv1.NodeTypeSteps, StartedAt: base, Children: []string{"sg0"}},
				"sg0":     {ID: "sg0", Name: "root[0]", BoundaryID: "root", Type: wfv1.NodeTypeStepGroup, StartedAt: sec(0), Children: []string{"http", "plugin", "suspend", "skipped", "ctr"}},
				"http":    {ID: "http", Name: "root[0].http", BoundaryID: "root", Type: wfv1.NodeTypeHTTP, StartedAt: sec(1)},
				"plugin":  {ID: "plugin", Name: "root[0].plugin", BoundaryID: "root", Type: wfv1.NodeTypePlugin, StartedAt: sec(2)},
				"suspend": {ID: "suspend", Name: "root[0].suspend", BoundaryID: "root", Type: wfv1.NodeTypeSuspend, StartedAt: sec(3)},
				"skipped": {ID: "skipped", Name: "root[0].skipped", BoundaryID: "root", Type: wfv1.NodeTypeSkipped, StartedAt: sec(4)},
				"ctr":     {ID: "ctr", Name: "root[0].ctr", BoundaryID: "root", Type: wfv1.NodeTypeContainer, StartedAt: sec(5)},
			},
		},
	}
	roots := convertToRenderTrees(wf)
	require.Len(t, roots, 1)
	root, ok := roots["root"].(*boundaryNode)
	require.True(t, ok)
	require.Len(t, root.boundaryContained, 1)
	sg0, ok := root.boundaryContained[0].(*nonBoundaryParentNode)
	require.True(t, ok)
	var ids []string
	for _, child := range sg0.children {
		_, isExecution := child.(*executionNode)
		assert.True(t, isExecution, child.getID())
		ids = append(ids, child.getID())
	}
	assert.Equal(t, []string{"http", "plugin", "suspend", "skipped"}, ids)
}
