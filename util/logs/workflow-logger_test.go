package logs

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"

	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	wffake "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

type recordingSender struct {
	mu      sync.Mutex
	entries []*workflowpkg.LogEntry
}

func (s *recordingSender) Send(entry *workflowpkg.LogEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, entry)
	return nil
}

// A request without logOptions streams logs with the default options, rather
// than dereferencing the nil options for every log line.
func TestWorkflowLogsWithoutLogOptions(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wfClient := wffake.NewSimpleClientset(&wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{Name: "wf", Namespace: "ns"}})
	now := metav1.Now()
	kubeClient := kubefake.NewClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "ns", Labels: map[string]string{common.LabelKeyWorkflow: "wf"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, StartTime: &now},
	})
	sender := &recordingSender{}

	err := WorkflowLogs(ctx, wfClient, kubeClient, &workflowpkg.WorkflowLogRequest{Name: "wf", Namespace: "ns"}, sender)

	require.NoError(t, err)
	require.Len(t, sender.entries, 1)
	assert.Equal(t, "pod", sender.entries[0].PodName)
	// The fake clientset returns "fake logs" for every pod.
	assert.Equal(t, "fake logs", sender.entries[0].Content)
}

// actorLogsWorkflow has a pod step and an actor step, build, whose pod name
// would be wf-make-123.
func actorLogsWorkflow() *wfv1.Workflow {
	return &wfv1.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "wf", Namespace: "ns"},
		Status: wfv1.WorkflowStatus{Nodes: wfv1.Nodes{
			"wf-123": {ID: "wf-123", Name: "wf.build", DisplayName: "build", TemplateName: "make", Type: wfv1.NodeTypeActor, Phase: wfv1.NodeSucceeded},
			"wf-456": {ID: "wf-456", Name: "wf.test", DisplayName: "test", TemplateName: "test", Type: wfv1.NodeTypePod, Phase: wfv1.NodeSucceeded},
		}},
	}
}

const actorLogsNotice = `logs of actor step "build" are not available: actor steps run in no pod and their logs are not archived`

// Actor steps run in no pod, so the log API says their logs are not
// available instead of showing an empty stream.
func TestWorkflowLogsActorNotice(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "wf-test-456", Namespace: "ns", Labels: map[string]string{common.LabelKeyWorkflow: "wf"}},
		Status:     corev1.PodStatus{Phase: corev1.PodSucceeded},
	}
	for _, tt := range []struct {
		name     string
		podName  string
		selector string
		want     []*workflowpkg.LogEntry
	}{
		{name: "whole workflow", want: []*workflowpkg.LogEntry{
			{PodName: "wf-make-123", Content: actorLogsNotice},
			{PodName: "wf-test-456", Content: "fake logs"},
		}},
		{name: "actor step by pod name", podName: "wf-make-123", want: []*workflowpkg.LogEntry{{PodName: "wf-make-123", Content: actorLogsNotice}}},
		{name: "actor step by node ID", podName: "wf-123", want: []*workflowpkg.LogEntry{{PodName: "wf-make-123", Content: actorLogsNotice}}},
		{name: "pod step", podName: "wf-test-456", want: []*workflowpkg.LogEntry{{PodName: "wf-test-456", Content: "fake logs"}}},
		{name: "selector", selector: "x=y"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			wfClient := wffake.NewSimpleClientset(actorLogsWorkflow())
			kubeClient := kubefake.NewClientset(pod)
			sender := &recordingSender{}
			req := &workflowpkg.WorkflowLogRequest{Name: "wf", Namespace: "ns", PodName: tt.podName, Selector: tt.selector}
			require.NoError(t, WorkflowLogs(ctx, wfClient, kubeClient, req, sender))
			assert.Equal(t, tt.want, sender.entries)
		})
	}
}
