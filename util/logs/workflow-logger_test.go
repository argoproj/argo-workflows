package logs

import (
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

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

// A line over 1 MiB is sent in pieces, none of which cuts a character in two.
func TestWorkflowLogsLongLineKeepsCharactersWhole(t *testing.T) {
	const prefix = "2026-01-01T00:00:01Z "
	for _, char := range []string{"é", "█", "😄"} {
		// The padding moves the 1 MiB limit to each position inside the character in turn.
		for padding := range len(char) {
			line := strings.Repeat("a", padding) + strings.Repeat(char, maxTokenLength/len(char)+10)
			wfClient := wffake.NewSimpleClientset(&wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{Name: "wf", Namespace: "ns"}})
			kubeClient := kubefake.NewClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "ns", Labels: map[string]string{common.LabelKeyWorkflow: "wf"}}})
			kubeClient.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, &runtime.Unknown{Raw: []byte(prefix + line + "\n")}, nil
			})
			sender := &recordingSender{}

			err := WorkflowLogs(logging.TestContext(t.Context()), wfClient, kubeClient, &workflowpkg.WorkflowLogRequest{Name: "wf", Namespace: "ns"}, sender)

			require.NoError(t, err)
			require.Len(t, sender.entries, 2)
			assert.True(t, sender.entries[0].Content+sender.entries[1].Content == line, "%s with padding %d was not kept whole", char, padding) //nolint:testifylint // a failed Equal would print 2 MiB
		}
	}
}
