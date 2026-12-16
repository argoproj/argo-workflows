package logs

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"

	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	wffake "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	hydratorfake "github.com/argoproj/argo-workflows/v4/workflow/hydrator/fake"
)

// podlessNodesWorkflow has an HTTP, a plugin and a suspend node, none of
// which runs in a pod, beside a pod node.
func podlessNodesWorkflow() *wfv1.Workflow {
	return &wfv1.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "wf", Namespace: "ns"},
		Status: wfv1.WorkflowStatus{
			Phase: wfv1.WorkflowRunning,
			Nodes: wfv1.Nodes{
				"wf":         {ID: "wf", Name: "wf", Type: wfv1.NodeTypeSteps, Phase: wfv1.NodeRunning},
				"wf-http":    {ID: "wf-http", Name: "wf.http", Type: wfv1.NodeTypeHTTP, Phase: wfv1.NodeSucceeded},
				"wf-plugin":  {ID: "wf-plugin", Name: "wf.plugin", Type: wfv1.NodeTypePlugin, Phase: wfv1.NodeRunning},
				"wf-suspend": {ID: "wf-suspend", Name: "wf.suspend", Type: wfv1.NodeTypeSuspend, Phase: wfv1.NodeRunning},
				"wf-pod":     {ID: "wf-pod", Name: "wf.pod", Type: wfv1.NodeTypePod, Phase: wfv1.NodeRunning},
			},
		},
	}
}

func workflowPod(name string, labels map[string]string) *corev1.Pod {
	now := metav1.Now()
	l := map[string]string{common.LabelKeyWorkflow: "wf"}
	maps.Copy(l, labels)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: l},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, StartTime: &now},
	}
}

func podNames(entries []*workflowpkg.LogEntry) []string {
	var names []string
	for _, e := range entries {
		names = append(names, e.PodName)
	}
	return names
}

// TestWorkflowLogsPodlessNodes pins that a workflow whose nodes run in no pod
// streams nothing for them: argo logs sends only the logs of pods labelled
// with the workflow.
func TestWorkflowLogsPodlessNodes(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	t.Run("NoPods", func(t *testing.T) {
		sender := &recordingSender{}
		err := WorkflowLogs(ctx, wffake.NewSimpleClientset(podlessNodesWorkflow()), kubefake.NewClientset(), hydratorfake.Noop, &workflowpkg.WorkflowLogRequest{Name: "wf", Namespace: "ns"}, sender)
		require.NoError(t, err)
		assert.Empty(t, sender.entries)
	})
	t.Run("Selector", func(t *testing.T) {
		sender := &recordingSender{}
		err := WorkflowLogs(ctx, wffake.NewSimpleClientset(podlessNodesWorkflow()),
			kubefake.NewClientset(workflowPod("wf-pod", map[string]string{"app": "x"}), workflowPod("wf-other", nil)),
			hydratorfake.Noop, &workflowpkg.WorkflowLogRequest{Name: "wf", Namespace: "ns", Selector: "app=x"}, sender)
		require.NoError(t, err)
		assert.Equal(t, []string{"wf-pod"}, podNames(sender.entries))
	})
	t.Run("Grep", func(t *testing.T) {
		sender := &recordingSender{}
		err := WorkflowLogs(ctx, wffake.NewSimpleClientset(podlessNodesWorkflow()), kubefake.NewClientset(workflowPod("wf-pod", nil)),
			hydratorfake.Noop, &workflowpkg.WorkflowLogRequest{Name: "wf", Namespace: "ns", Grep: "no such line"}, sender)
		require.NoError(t, err)
		assert.Empty(t, sender.entries)
	})
}

// TestWorkflowLogsErrors pins the errors argo logs returns before it looks
// at any pod.
func TestWorkflowLogsErrors(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	t.Run("WorkflowNotFound", func(t *testing.T) {
		err := WorkflowLogs(ctx, wffake.NewSimpleClientset(), kubefake.NewClientset(), hydratorfake.Noop, &workflowpkg.WorkflowLogRequest{Name: "wf", Namespace: "ns"}, &recordingSender{})
		require.Error(t, err)
		assert.True(t, apierr.IsNotFound(err))
	})
	t.Run("BadGrep", func(t *testing.T) {
		err := WorkflowLogs(ctx, wffake.NewSimpleClientset(podlessNodesWorkflow()), kubefake.NewClientset(), hydratorfake.Noop, &workflowpkg.WorkflowLogRequest{Name: "wf", Namespace: "ns", Grep: "("}, &recordingSender{})
		require.ErrorContains(t, err, `failed to compile "("`)
	})
}
