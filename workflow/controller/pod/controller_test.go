package pod

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	argoConfig "github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/metrics"
)

func TestPodGCFromPod(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		want        wfv1.PodGC
	}{
		{
			name:        "no annotation",
			annotations: nil,
			want:        wfv1.PodGC{Strategy: wfv1.PodGCOnPodNone},
		},
		{
			name:        "valid annotation",
			annotations: map[string]string{common.AnnotationKeyPodGCStrategy: "OnPodCompletion/5m"},
			want:        wfv1.PodGC{Strategy: "OnPodCompletion", DeleteDelayDuration: "5m"},
		},
		{
			name:        "no slash",
			annotations: map[string]string{common.AnnotationKeyPodGCStrategy: "OnPodCompletion"},
			want:        wfv1.PodGC{Strategy: "OnPodCompletion", DeleteDelayDuration: ""},
		},
		{
			name:        "empty value",
			annotations: map[string]string{common.AnnotationKeyPodGCStrategy: ""},
			want:        wfv1.PodGC{Strategy: "", DeleteDelayDuration: ""},
		},
		{
			name:        "multiple slashes",
			annotations: map[string]string{common.AnnotationKeyPodGCStrategy: "OnPodCompletion/5m/extra"},
			want:        wfv1.PodGC{Strategy: "OnPodCompletion", DeleteDelayDuration: "5m/extra"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &apiv1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: tt.annotations,
				},
			}
			got := podGCFromPod(pod)
			assert.Equal(t, tt.want, got)
		})
	}
}

// newTestController returns a pod controller whose informers hold the workflow, if any, and the pods, and which
// does not run.
func newTestController(t *testing.T, wf *unstructured.Unstructured, pods ...*apiv1.Pod) *Controller {
	t.Helper()
	ctx := logging.TestContext(t.Context())
	wfInformer := cache.NewSharedIndexInformer(&cache.ListWatch{}, &unstructured.Unstructured{}, 0, cache.Indexers{})
	if wf != nil {
		require.NoError(t, wfInformer.GetIndexer().Add(wf))
	}
	m, _, err := metrics.CreateDefaultTestMetrics(ctx)
	require.NoError(t, err)
	c := NewController(ctx, &argoConfig.Config{}, nil, "", fake.NewClientset(), wfInformer, m, nil)
	for _, pod := range pods {
		require.NoError(t, c.kubeclientset.(*fake.Clientset).Tracker().Add(pod))
		require.NoError(t, c.podInformer.GetIndexer().Add(pod))
	}
	t.Cleanup(c.workqueue.ShutDown)
	return c
}

func assertRecheckScheduled(t *testing.T, c *Controller, before time.Time) {
	t.Helper()
	req := c.cleanupRequests["test/my-pod/recheckHeldPod/pod-uid"]
	require.NotNil(t, req)
	assert.False(t, req.readyAt.Before(before.Add(time.Minute)))
	assert.False(t, req.readyAt.After(time.Now().Add(time.Minute)))
}

func completed(wf *unstructured.Unstructured) {
	wf.SetLabels(map[string]string{common.LabelKeyCompleted: "true"})
}

func testWorkflow(mutate func(wf *unstructured.Unstructured)) *unstructured.Unstructured {
	wf := &unstructured.Unstructured{}
	wf.SetNamespace("test")
	wf.SetName("my-wf")
	wf.SetUID("wf-uid")
	if mutate != nil {
		mutate(wf)
	}
	return wf
}

// deletingPod returns a pod of my-wf with the status finalizer and the given deletionTimestamp, whose last
// condition transition is older than any cleanup delay.
func deletingPod(phase apiv1.PodPhase, deleted time.Time) *apiv1.Pod {
	return &apiv1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "test",
			Name:              "my-pod",
			UID:               "pod-uid",
			Labels:            map[string]string{common.LabelKeyWorkflow: "my-wf"},
			Finalizers:        []string{common.FinalizerPodStatus},
			DeletionTimestamp: new(metav1.NewTime(deleted)),
			OwnerReferences:   []metav1.OwnerReference{*metav1.NewControllerRef(testWorkflow(nil), wfv1.WorkflowSchemaGroupVersionKind)},
		},
		Status: apiv1.PodStatus{
			Phase:      phase,
			Conditions: []apiv1.PodCondition{{Type: apiv1.PodReady, LastTransitionTime: metav1.NewTime(time.Now().Add(-10 * time.Minute))}},
		},
	}
}

func TestCommonPodEventDeletingPod(t *testing.T) {
	tests := []struct {
		name     string
		flagOff  bool
		workflow *unstructured.Unstructured
		pod      func(pod *apiv1.Pod)
		want     podCleanupAction
	}{
		{name: "succeeded pod of a running workflow", workflow: testWorkflow(nil), want: recheckHeldPod},
		{name: "running pod of a running workflow", workflow: testWorkflow(nil), pod: func(pod *apiv1.Pod) { pod.Status.Phase = apiv1.PodRunning }, want: recheckHeldPod},
		{name: "pending pod", workflow: testWorkflow(nil), pod: func(pod *apiv1.Pod) { pod.Status.Phase = apiv1.PodPending }, want: removeFinalizer},
		{name: "no workflow", want: removeFinalizer},
		{name: "not owned by a workflow", workflow: testWorkflow(nil), pod: func(pod *apiv1.Pod) { pod.OwnerReferences = nil }, want: removeFinalizer},
		{name: "workflow replaced by one with the same name", workflow: testWorkflow(func(wf *unstructured.Unstructured) { wf.SetUID("other-uid") }), want: removeFinalizer},
		{name: "workflow being deleted", workflow: testWorkflow(func(wf *unstructured.Unstructured) { wf.SetDeletionTimestamp(new(metav1.Now())) }), want: removeFinalizer},
		// completed workflows stay in the informer, but are not reconciled any more
		{name: "completed workflow", workflow: testWorkflow(completed), want: removeFinalizer},
		{name: "flag off", flagOff: true, workflow: testWorkflow(nil), want: removeFinalizer},
		{name: "no status finalizer", workflow: testWorkflow(nil), pod: func(pod *apiv1.Pod) { pod.Finalizers = nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(common.EnvVarPodStatusCaptureFinalizer, strconv.FormatBool(!tt.flagOff))
			pod := deletingPod(apiv1.PodSucceeded, time.Now())
			if tt.pod != nil {
				tt.pod(pod)
			}
			c := newTestController(t, tt.workflow)
			before := time.Now()
			c.commonPodEvent(logging.TestContext(t.Context()), pod, true)
			if tt.want == noAction {
				assert.Empty(t, c.cleanupRequests)
				return
			}
			require.Len(t, c.cleanupRequests, 1)
			if tt.want == recheckHeldPod {
				assertRecheckScheduled(t, c, before)
			} else {
				assert.True(t, c.TestingCleanupQueued("test/my-pod/removeFinalizer/pod-uid"))
				assert.Equal(t, 1, c.workqueue.Len())
			}
		})
	}
}

func TestRecheckHeldPod(t *testing.T) {
	t.Setenv(common.EnvVarPodStatusCaptureFinalizer, "true")
	tests := []struct {
		name       string
		workflow   *unstructured.Unstructured
		pod        *apiv1.Pod
		startedAgo time.Duration
		released   bool
	}{
		{name: "finished pod deleted 9m ago", workflow: testWorkflow(nil), pod: deletingPod(apiv1.PodSucceeded, time.Now().Add(-9*time.Minute))},
		{name: "finished pod deleted 11m ago", workflow: testWorkflow(nil), pod: deletingPod(apiv1.PodFailed, time.Now().Add(-11*time.Minute)), released: true},
		{name: "finished pod deleted 11m ago, controller started 9m ago", workflow: testWorkflow(nil), pod: deletingPod(apiv1.PodSucceeded, time.Now().Add(-11*time.Minute)), startedAgo: 9 * time.Minute},
		{name: "pod failed by PodGC with wait running, deleted 1m ago", workflow: testWorkflow(nil), pod: withRunningContainer(common.WaitContainerName, deletingPod(apiv1.PodFailed, time.Now().Add(-time.Minute)))},
		{name: "pod failed by PodGC with wait running, deleted 3m ago", workflow: testWorkflow(nil), pod: withRunningContainer(common.WaitContainerName, deletingPod(apiv1.PodFailed, time.Now().Add(-3*time.Minute))), released: true},
		{name: "pod failed by PodGC with only main running, deleted 1m ago", workflow: testWorkflow(nil), pod: withRunningContainer(common.MainContainerName, deletingPod(apiv1.PodFailed, time.Now().Add(-time.Minute)))},
		{name: "pod failed by PodGC with only main running, deleted 3m ago", workflow: testWorkflow(nil), pod: withRunningContainer(common.MainContainerName, deletingPod(apiv1.PodFailed, time.Now().Add(-3*time.Minute))), released: true},
		{name: "pod failed by PodGC with supervisor running, deleted 1m ago", workflow: testWorkflow(nil), pod: withRunningContainer(common.SupervisorContainerName, deletingPod(apiv1.PodFailed, time.Now().Add(-time.Minute)))},
		{name: "pod failed by PodGC with supervisor running, deleted 3m ago", workflow: testWorkflow(nil), pod: withRunningContainer(common.SupervisorContainerName, deletingPod(apiv1.PodFailed, time.Now().Add(-3*time.Minute))), released: true},
		{name: "running pod deleted 1m ago", workflow: testWorkflow(nil), pod: deletingPod(apiv1.PodRunning, time.Now().Add(-time.Minute))},
		{name: "running pod deleted 3m ago", workflow: testWorkflow(nil), pod: deletingPod(apiv1.PodRunning, time.Now().Add(-3*time.Minute)), released: true},
		{name: "completed workflow", workflow: testWorkflow(completed), pod: deletingPod(apiv1.PodSucceeded, time.Now()), released: true},
		{name: "no workflow", pod: deletingPod(apiv1.PodSucceeded, time.Now()), released: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			c := newTestController(t, tt.workflow, tt.pod)
			c.startedAt = time.Now().Add(-time.Hour)
			if tt.startedAgo != 0 {
				c.startedAt = time.Now().Add(-tt.startedAgo)
			}
			c.addPodCleanup("test/my-pod/recheckHeldPod/pod-uid", 0)
			before := time.Now()
			require.True(t, c.processNextPodCleanupItem(ctx))
			pod, err := c.kubeclientset.CoreV1().Pods("test").Get(ctx, "my-pod", metav1.GetOptions{})
			require.NoError(t, err)
			if tt.released {
				assert.NotContains(t, pod.Finalizers, common.FinalizerPodStatus)
				assert.Empty(t, c.cleanupRequests)
			} else {
				assert.Contains(t, pod.Finalizers, common.FinalizerPodStatus)
				assertRecheckScheduled(t, c, before)
			}
		})
	}
}

func TestKubeletFinishedFailedPod(t *testing.T) {
	running := apiv1.ContainerState{Running: &apiv1.ContainerStateRunning{}}
	terminated := apiv1.ContainerState{Terminated: &apiv1.ContainerStateTerminated{}}
	for _, tt := range []struct {
		name     string
		statuses []apiv1.ContainerStatus
	}{
		{"main never started", []apiv1.ContainerStatus{
			{Name: common.MainContainerName, State: apiv1.ContainerState{Waiting: &apiv1.ContainerStateWaiting{}}},
		}},
		{"sidecar still running", []apiv1.ContainerStatus{
			{Name: common.MainContainerName, State: terminated},
			{Name: "sidecar", State: running},
		}},
		{"wait finished", []apiv1.ContainerStatus{
			{Name: common.MainContainerName, State: running},
			{Name: common.WaitContainerName, State: terminated},
		}},
		{"supervisor finished", []apiv1.ContainerStatus{
			{Name: common.SupervisorContainerName, State: terminated},
			{Name: common.MainContainerName, State: running},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := deletingPod(apiv1.PodFailed, time.Now())
			pod.Status.ContainerStatuses = tt.statuses
			assert.True(t, kubeletFinished(pod))
		})
	}
}

func TestRecheckHeldPodStopsWhenNoLongerHeld(t *testing.T) {
	t.Setenv(common.EnvVarPodStatusCaptureFinalizer, "true")
	tests := []struct {
		name string
		pod  *apiv1.Pod
	}{
		{name: "pod gone"},
		{name: "replacement pod also being deleted", pod: func() *apiv1.Pod {
			pod := deletingPod(apiv1.PodRunning, time.Now().Add(-3*time.Minute))
			pod.UID = "new-uid"
			return pod
		}()},
		{name: "pod not being deleted", pod: func() *apiv1.Pod {
			pod := deletingPod(apiv1.PodSucceeded, time.Now())
			pod.DeletionTimestamp = nil
			return pod
		}()},
		{name: "finalizer already removed", pod: func() *apiv1.Pod {
			pod := deletingPod(apiv1.PodSucceeded, time.Now())
			pod.Finalizers = nil
			return pod
		}()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var pods []*apiv1.Pod
			if tt.pod != nil {
				pods = append(pods, tt.pod)
			}
			c := newTestController(t, testWorkflow(nil), pods...)
			c.addPodCleanup("test/my-pod/recheckHeldPod/pod-uid", 0)
			require.True(t, c.processNextPodCleanupItem(logging.TestContext(t.Context())))
			assert.Empty(t, c.cleanupRequests, "not rechecked again")
			for _, action := range c.kubeclientset.(*fake.Clientset).Actions() {
				assert.NotEqual(t, "patch", action.GetVerb())
			}
		})
	}
}

func withRunningContainer(name string, pod *apiv1.Pod) *apiv1.Pod {
	pod.Status.ContainerStatuses = []apiv1.ContainerStatus{{Name: name, State: apiv1.ContainerState{Running: &apiv1.ContainerStateRunning{}}}}
	return pod
}
