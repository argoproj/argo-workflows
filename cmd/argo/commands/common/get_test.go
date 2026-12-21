package common

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"text/tabwriter"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
)

var workflowName = "testWF"

func init() {
	// these values get used as part of determining node name and would normally be set as part of
	// running the application
	JobStatusIconMap = map[wfv1.NodePhase]string{
		wfv1.NodePending:   ansiFormat("Pending", FgYellow),
		wfv1.NodeRunning:   ansiFormat("Running", FgCyan),
		wfv1.NodeSucceeded: ansiFormat("Succeeded", FgGreen),
		wfv1.NodeSkipped:   ansiFormat("Skipped", FgDefault),
		wfv1.NodeFailed:    ansiFormat("Failed", FgRed),
		wfv1.NodeError:     ansiFormat("Error", FgRed),
	}
	NodeTypeIconMap = map[wfv1.NodeType]string{
		wfv1.NodeTypeSuspend: ansiFormat("Suspend", FgCyan),
	}
}

func testPrintNodeImpl(t *testing.T, expected string, node wfv1.NodeStatus, getArgs GetFlags) {
	var result bytes.Buffer
	w := tabwriter.NewWriter(&result, 0, 8, 1, '\t', 0)
	filtered, _ := filterNode(node, getArgs)
	if !filtered {
		printNode(w, node, workflowName, "", getArgs, util.GetPodNameVersion())
	}
	err := w.Flush()
	require.NoError(t, err)
	assert.Equal(t, expected, result.String())
}

// TestPrintNode
func TestPrintNode(t *testing.T) {
	nodeName := "testNode"
	kubernetesNodeName := "testKnodeName"
	nodeTemplateName := "testTemplate"
	nodeTemplateRefName := "testTemplateRef"
	nodeID := "testID"
	nodeMessage := "test"
	getArgs := GetFlags{}
	timestamp := metav1.Time{
		Time: time.Now(),
	}

	// Node without TemplateRef
	node := wfv1.NodeStatus{
		Name:         nodeName,
		Phase:        wfv1.NodeRunning,
		DisplayName:  nodeName,
		Type:         wfv1.NodeTypePod,
		ID:           nodeID,
		StartedAt:    timestamp,
		FinishedAt:   timestamp,
		Message:      nodeMessage,
		TemplateName: nodeTemplateName,
	}
	node.HostNodeName = kubernetesNodeName
	// derive expected pod name:
	templateName := util.GetTemplateFromNode(node)
	expectedPodName := util.GeneratePodName(workflowName, nodeName, templateName, nodeID, util.GetPodNameVersion())

	t.Log(expectedPodName)
	testPrintNodeImpl(t, fmt.Sprintf("%s %s\t%s\t%s\t%s\t%s\t%s\n", JobStatusIconMap[wfv1.NodeRunning], nodeName, nodeTemplateName, expectedPodName, "0s", nodeMessage, ""), node, getArgs)

	// Compatibility test
	getArgs.Status = "Running"
	testPrintNodeImpl(t, fmt.Sprintf("%s %s\t%s\t%s\t%s\t%s\t%s\n", JobStatusIconMap[wfv1.NodeRunning], nodeName, nodeTemplateName, expectedPodName, "0s", nodeMessage, ""), node, getArgs)

	getArgs.Status = ""
	getArgs.NodeFieldSelectorString = "phase=Running"
	testPrintNodeImpl(t, fmt.Sprintf("%s %s\t%s\t%s\t%s\t%s\t%s\n", JobStatusIconMap[wfv1.NodeRunning], nodeName, nodeTemplateName, expectedPodName, "0s", nodeMessage, ""), node, getArgs)

	getArgs.NodeFieldSelectorString = "phase!=foobar"
	testPrintNodeImpl(t, fmt.Sprintf("%s %s\t%s\t%s\t%s\t%s\t%s\n", JobStatusIconMap[wfv1.NodeRunning], nodeName, nodeTemplateName, expectedPodName, "0s", nodeMessage, ""), node, getArgs)

	getArgs.NodeFieldSelectorString = "phase!=Running"
	testPrintNodeImpl(t, "", node, getArgs)

	// Compatibility test
	getArgs.NodeFieldSelectorString = ""
	getArgs.Status = "foobar"
	testPrintNodeImpl(t, "", node, getArgs)

	getArgs.Status = ""
	getArgs.NodeFieldSelectorString = "phase=foobar"
	testPrintNodeImpl(t, "", node, getArgs)

	getArgs = GetFlags{
		Output: EnumFlagValue{AllowedValues: []string{"short", "wide"}},
	}

	node.TemplateName = nodeTemplateName
	testPrintNodeImpl(t, fmt.Sprintf("%s %s\t%s\t%s\t%s\t%s\t%s\n", JobStatusIconMap[wfv1.NodeRunning], nodeName, nodeTemplateName, expectedPodName, "0s", nodeMessage, ""), node, getArgs)

	node.Type = wfv1.NodeTypeSuspend
	testPrintNodeImpl(t, fmt.Sprintf("%s %s\t%s\t%s\t%s\t%s\t%s\n", NodeTypeIconMap[wfv1.NodeTypeSuspend], nodeName, nodeTemplateName, "", "", nodeMessage, ""), node, getArgs)

	// Node with templateRef
	node.TemplateName = ""
	node.TemplateRef = &wfv1.TemplateRef{
		Name:     nodeTemplateRefName,
		Template: nodeTemplateRefName,
	}
	templateName = util.GetTemplateFromNode(node)
	expectedPodName = util.GeneratePodName(workflowName, nodeName, templateName, nodeID, util.GetPodNameVersion())
	testPrintNodeImpl(t, fmt.Sprintf("%s %s\t%s/%s\t%s\t%s\t%s\t%s\n", NodeTypeIconMap[wfv1.NodeTypeSuspend], nodeName, nodeTemplateRefName, nodeTemplateRefName, "", "", nodeMessage, ""), node, getArgs)

	require.NoError(t, getArgs.Output.Set("wide"))
	testPrintNodeImpl(t, fmt.Sprintf("%s %s\t%s/%s\t%s\t%s\t%s\t%s\t%s\t\n", NodeTypeIconMap[wfv1.NodeTypeSuspend], nodeName, nodeTemplateRefName, nodeTemplateRefName, "", "", getArtifactsString(node), nodeMessage, ""), node, getArgs)

	node.Type = wfv1.NodeTypePod
	testPrintNodeImpl(t, fmt.Sprintf("%s %s\t%s/%s\t%s\t%s\t%s\t%s\t%s\t%s\n", JobStatusIconMap[wfv1.NodeRunning], nodeName, nodeTemplateRefName, nodeTemplateRefName, expectedPodName, "0s", getArtifactsString(node), nodeMessage, "", kubernetesNodeName), node, getArgs)

	require.NoError(t, getArgs.Output.Set("short"))
	testPrintNodeImpl(t, fmt.Sprintf("%s %s\t%s/%s\t%s\t%s\t%s\t%s\n", JobStatusIconMap[wfv1.NodeRunning], nodeName, nodeTemplateRefName, nodeTemplateRefName, expectedPodName, "0s", nodeMessage, kubernetesNodeName), node, getArgs)

	getArgs.Status = "foobar"
	testPrintNodeImpl(t, "", node, getArgs)
}

// TestPrintPooledNode checks that a pooled node shows its task name, marked
// as queued, until a worker claims it, then its claimant worker pod, and once
// it has ended with no claimant, its task name marked unclaimed or released.
func TestPrintPooledNode(t *testing.T) {
	tests := []struct {
		name    string
		phase   wfv1.NodePhase
		steps   []string
		podName string
	}{
		{name: "queued", phase: wfv1.NodeRunning, podName: "testWF-work-123 (queued)"},
		{name: "released", phase: wfv1.NodeRunning, steps: []string{"claim", "release"}, podName: "testWF-work-123 (queued)"},
		{name: "claimed", phase: wfv1.NodeRunning, steps: []string{"claim"}, podName: "work-0123456789-abcde"},
		{name: "interrupted", phase: wfv1.NodeRunning, steps: []string{"claim", "interrupt"}, podName: "work-0123456789-abcde"},
		{name: "ended unclaimed", phase: wfv1.NodeFailed, podName: "testWF-work-123 (unclaimed)"},
		{name: "ended after a release", phase: wfv1.NodeFailed, steps: []string{"claim", "release"}, podName: "testWF-work-123 (released)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := wfv1.NodeStatus{
				ID:           "testWF-123",
				Name:         "testWF[0].a",
				DisplayName:  "a",
				Type:         wfv1.NodeTypePod,
				TemplateName: "work",
				Phase:        tt.phase,
				PooledTask:   pooledTask("testWF-work-123", "work-0123456789-abcde", tt.steps...),
			}
			testPrintNodeImpl(t, fmt.Sprintf("%s a\twork\t%s\t0s\t\t\n", JobStatusIconMap[tt.phase], tt.podName), node, GetFlags{})
		})
	}
}

// TestConvertToRenderTrees_ExpandedItemsUnderStepGroup checks, on hand-built
// status, how `argo get` renders an expanded step's items.
//
// In the Engine an expanded step's items hang off a TaskGroup node between
// its StepGroup and the items. convertToRenderTrees only treats StepGroup
// and Retry as non-boundary parents (isNonBoundaryParentNode), so a
// TaskGroup's items were not recognized as belonging to their StepGroup and
// fell back to the Steps boundary instead: they rendered outside their
// group, after every later step.
func TestConvertToRenderTrees_ExpandedItemsUnderStepGroup(t *testing.T) {
	base := metav1.NewTime(time.Now())
	sec := func(n int) metav1.Time { return metav1.NewTime(base.Add(time.Duration(n) * time.Second)) }
	wf := &wfv1.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "root"},
		Status: wfv1.WorkflowStatus{
			Nodes: wfv1.Nodes{
				"root": {ID: "root", Name: "root", Type: wfv1.NodeTypeSteps, StartedAt: base, Children: []string{"sg0", "sg1", "sg2"}},
				"sg0":  {ID: "sg0", Name: "root[0]", BoundaryID: "root", Type: wfv1.NodeTypeStepGroup, StartedAt: sec(0), Children: []string{"gen"}},
				"gen":  {ID: "gen", Name: "root[0].gen", DisplayName: "gen", BoundaryID: "root", Type: wfv1.NodeTypePod, StartedAt: sec(0)},
				"sg1":  {ID: "sg1", Name: "root[1]", BoundaryID: "root", Type: wfv1.NodeTypeStepGroup, StartedAt: sec(1), Children: []string{"tg"}},
				"tg":   {ID: "tg", Name: "root[1].fan", BoundaryID: "root", Type: wfv1.NodeTypeTaskGroup, StartedAt: sec(1), Children: []string{"itemA", "itemB"}},
				"itemA": {
					ID: "itemA", Name: "root[1].fan(0:a)", DisplayName: "fan(0:a)", BoundaryID: "root", Type: wfv1.NodeTypePod, StartedAt: sec(1),
				},
				"itemB": {
					ID: "itemB", Name: "root[1].fan(1:b)", DisplayName: "fan(1:b)", BoundaryID: "root", Type: wfv1.NodeTypePod, StartedAt: sec(1),
				},
				"sg2":  {ID: "sg2", Name: "root[2]", BoundaryID: "root", Type: wfv1.NodeTypeStepGroup, StartedAt: sec(2), Children: []string{"last"}},
				"last": {ID: "last", Name: "root[2].last", DisplayName: "last", BoundaryID: "root", Type: wfv1.NodeTypePod, StartedAt: sec(2)},
			},
		},
	}

	roots := convertToRenderTrees(wf)
	root, ok := roots["root"].(*boundaryNode)
	require.True(t, ok, "root is a boundary node")
	require.Len(t, root.boundaryContained, 3, "root's direct children are its 3 StepGroups, not the fan items")

	sg1, ok := root.boundaryContained[1].(*nonBoundaryParentNode)
	require.True(t, ok, "root.boundaryContained[1] is a StepGroup")
	assert.Equal(t, "sg1", sg1.getID())
	require.Len(t, sg1.children, 2, "the TaskGroup's items print under their StepGroup, in order")
	assert.Equal(t, "itemA", sg1.children[0].getID())
	assert.Equal(t, "itemB", sg1.children[1].getID())
}

func TestPrintWorkflowHelper_ContainerSet(t *testing.T) {
	// Only the first container is a direct child of the pod. The last
	// container depends on both branches and should appear just once.
	wf := &wfv1.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "graph"},
		Status: wfv1.WorkflowStatus{
			Nodes: wfv1.Nodes{
				"graph": {ID: "graph", Name: "graph", DisplayName: "graph", Type: wfv1.NodeTypePod, Phase: wfv1.NodeRunning, Children: []string{"a"}},
				"a":     {ID: "a", Name: "graph.a", DisplayName: "a", Type: wfv1.NodeTypeContainer, BoundaryID: "graph", Phase: wfv1.NodeSucceeded, Children: []string{"b", "c"}},
				"b":     {ID: "b", Name: "graph.b", DisplayName: "b", Type: wfv1.NodeTypeContainer, BoundaryID: "graph", Phase: wfv1.NodeRunning, Children: []string{"d"}},
				"c":     {ID: "c", Name: "graph.c", DisplayName: "c", Type: wfv1.NodeTypeContainer, BoundaryID: "graph", Phase: wfv1.NodeRunning, Children: []string{"d"}},
				"d":     {ID: "d", Name: "graph.d", DisplayName: "d", Type: wfv1.NodeTypeContainer, BoundaryID: "graph", Phase: wfv1.NodePending},
			},
		},
	}

	output := PrintWorkflowHelper(wf, GetFlags{})
	for _, id := range []string{"a", "b", "c", "d"} {
		row := JobStatusIconMap[wf.Status.Nodes[id].Phase] + " " + id
		assert.Equal(t, 1, strings.Count(output, row), "container %s in output:\n%s", id, output)
	}

	filtered := PrintWorkflowHelper(wf, GetFlags{NodeFieldSelectorString: "phase=Pending"})
	assert.Contains(t, filtered, JobStatusIconMap[wfv1.NodePending]+" d")
	assert.NotContains(t, filtered, JobStatusIconMap[wfv1.NodeSucceeded]+" a")
}

func TestStatusToNodeFieldSelector(t *testing.T) {
	one := statusToNodeFieldSelector("Running")
	assert.Equal(t, "phase=Running", one)
}

func Test_printWorkflowHelper(t *testing.T) {
	t.Run("Progress", func(t *testing.T) {
		var wf wfv1.Workflow
		wfv1.MustUnmarshal(`
status:
  phase: Running
  progress: 1/2
`, &wf)
		output := PrintWorkflowHelper(&wf, GetFlags{})
		assert.Regexp(t, `Progress: *1/2`, output)
	})
	t.Run("EstimatedDuration", func(t *testing.T) {
		var wf wfv1.Workflow
		wfv1.MustUnmarshal(`
status:
  estimatedDuration: 1
  phase: Running
`, &wf)
		output := PrintWorkflowHelper(&wf, GetFlags{})
		assert.Regexp(t, `EstimatedDuration: *1 second`, output)
	})
	t.Run("IndexOrdering", func(t *testing.T) {
		var wf wfv1.Workflow
		wfv1.MustUnmarshal("@testdata/get/many-items.yaml", &wf)

		output := PrintWorkflowHelper(&wf, GetFlags{})

		// derive expected pod name:
		expectedPodName := util.GeneratePodName(wf.GetObjectMeta().GetName(), "many-items-z26lj[0].sleep(9:nine)", "sleep", "many-items-z26lj-2619926859", util.GetPodNameVersion())
		assert.Contains(t, output, fmt.Sprintf("sleep(9:nine)     sleep           %s  19s", expectedPodName))

		expectedPodName = util.GeneratePodName(wf.GetObjectMeta().GetName(), "many-items-z26lj[0].sleep(10:ten)", "sleep", "many-items-z26lj-1052882686", util.GetPodNameVersion())
		assert.Contains(t, output, fmt.Sprintf("sleep(10:ten)     sleep           %s  23s", expectedPodName))

		expectedPodName = util.GeneratePodName(wf.GetObjectMeta().GetName(), "many-items-z26lj[0].sleep(11:eleven)", "sleep", "many-items-z26lj-3011405271", util.GetPodNameVersion())
		assert.Contains(t, output, fmt.Sprintf("sleep(11:eleven)  sleep           %s  22s", expectedPodName))
	})
}

func Test_printWorkflowHelperNudges(t *testing.T) {
	securedWf := wfv1.Workflow{
		ObjectMeta: metav1.ObjectMeta{},
		Spec: wfv1.WorkflowSpec{
			SecurityContext: &corev1.PodSecurityContext{},
		},
	}

	insecureWf := securedWf
	insecureWf.Spec.SecurityContext = nil

	securityNudges := "This workflow does not have security context set. " +
		"You can run your workflow pods more securely by setting it.\n" +
		"Learn more at https://argo-workflows.readthedocs.io/en/latest/workflow-pod-security-context/\n"

	t.Run("SecuredWorkflow", func(t *testing.T) {
		output := PrintWorkflowHelper(&securedWf, GetFlags{})
		assert.NotContains(t, output, securityNudges)
	})
}

// TestConvertToRenderTrees_ActorNode checks that `argo get` lists an actor
// step under its step group, as it does a pod.
func TestConvertToRenderTrees_ActorNode(t *testing.T) {
	base := metav1.NewTime(time.Now())
	wf := &wfv1.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "root"},
		Status: wfv1.WorkflowStatus{
			Nodes: wfv1.Nodes{
				"root":  {ID: "root", Name: "root", Type: wfv1.NodeTypeSteps, StartedAt: base, Children: []string{"sg0"}},
				"sg0":   {ID: "sg0", Name: "root[0]", BoundaryID: "root", Type: wfv1.NodeTypeStepGroup, StartedAt: base, Children: []string{"build"}},
				"build": {ID: "build", Name: "root[0].build", DisplayName: "build", BoundaryID: "root", Type: wfv1.NodeTypeActor, StartedAt: base},
			},
		},
	}

	roots := convertToRenderTrees(wf)
	root, ok := roots["root"].(*boundaryNode)
	require.True(t, ok, "root is a boundary node")
	require.Len(t, root.boundaryContained, 1)
	sg0, ok := root.boundaryContained[0].(*nonBoundaryParentNode)
	require.True(t, ok, "root.boundaryContained[0] is a StepGroup")
	require.Len(t, sg0.children, 1, "the actor step is listed")
	build, ok := sg0.children[0].(*executionNode)
	require.True(t, ok, "the actor step is an execution node")
	assert.Equal(t, "build", build.getID())
}
