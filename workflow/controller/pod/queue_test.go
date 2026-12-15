package pod

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

func TestParsePodCleanupKey(t *testing.T) {
	tests := []struct {
		name          string
		key           podCleanupKey
		wantNamespace string
		wantPodName   string
		wantAction    podCleanupAction
		wantUID       string
	}{
		{
			name:          "standard key without UID",
			key:           "default/my-pod/deletePod",
			wantNamespace: "default",
			wantPodName:   "my-pod",
			wantAction:    deletePod,
			wantUID:       "",
		},
		{
			name:          "key with UID",
			key:           "default/my-pod/deletePodByUID/abc-123-def",
			wantNamespace: "default",
			wantPodName:   "my-pod",
			wantAction:    deletePodByUID,
			wantUID:       "abc-123-def",
		},
		{
			name:          "invalid key - too few parts",
			key:           "default/my-pod",
			wantNamespace: "",
			wantPodName:   "",
			wantAction:    "",
			wantUID:       "",
		},
		{
			name:          "invalid key - too many parts",
			key:           "default/my-pod/deletePod/uid/extra",
			wantNamespace: "",
			wantPodName:   "",
			wantAction:    "",
			wantUID:       "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			namespace, podName, action, uid := parsePodCleanupKey(tt.key)
			assert.Equal(t, tt.wantNamespace, namespace)
			assert.Equal(t, tt.wantPodName, podName)
			assert.Equal(t, tt.wantAction, action)
			assert.Equal(t, tt.wantUID, uid)
		})
	}
}

func TestNewPodCleanupKeyWithUID(t *testing.T) {
	key := newPodCleanupKeyWithUID("my-namespace", "my-pod", deletePodByUID, "pod-uid-123")
	assert.Equal(t, "my-namespace/my-pod/deletePodByUID/pod-uid-123", key)

	// Verify round-trip
	namespace, podName, action, uid := parsePodCleanupKey(key)
	assert.Equal(t, "my-namespace", namespace)
	assert.Equal(t, "my-pod", podName)
	assert.Equal(t, deletePodByUID, action)
	assert.Equal(t, "pod-uid-123", uid)
}

func TestPodCleanupPatch(t *testing.T) {
	c := &Controller{}

	pod := &apiv1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Labels:          map[string]string{common.LabelKeyCompleted: "false"},
			Finalizers:      []string{common.FinalizerPodStatus},
			ResourceVersion: "123456",
		},
	}

	t.Setenv(common.EnvVarPodStatusCaptureFinalizer, "true")

	// pod finalizer enabled, patch label
	patch, err := c.getPodCleanupPatch(pod, true)
	require.NoError(t, err)
	expected := `{"metadata":{"resourceVersion":"123456","finalizers":[],"labels":{"workflows.argoproj.io/completed":"true"}}}`
	assert.JSONEq(t, expected, string(patch))

	// pod finalizer enabled, do not patch label
	patch, err = c.getPodCleanupPatch(pod, false)
	require.NoError(t, err)
	expected = `{"metadata":{"resourceVersion":"123456","finalizers":[]}}`
	assert.JSONEq(t, expected, string(patch))

	// pod finalizer enabled, do not patch label, nil/empty finalizers
	podWithNilFinalizers := &apiv1.Pod{}
	patch, err = c.getPodCleanupPatch(podWithNilFinalizers, false)
	require.NoError(t, err)
	assert.Nil(t, patch)

	t.Setenv(common.EnvVarPodStatusCaptureFinalizer, "false")

	// pod finalizer disabled, patch both
	patch, err = c.getPodCleanupPatch(pod, true)
	require.NoError(t, err)
	expected = `{"metadata":{"labels":{"workflows.argoproj.io/completed":"true"}}}`
	assert.JSONEq(t, expected, string(patch))

	// pod finalizer disabled, do not patch label
	patch, err = c.getPodCleanupPatch(pod, false)
	require.NoError(t, err)
	assert.Nil(t, patch)
}

func TestDelayedPodGCProtectsReplacementPod(t *testing.T) {
	for _, replace := range []bool{false, true} {
		name := "completed pod"
		if replace {
			name = "same-name replacement"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(common.EnvVarPodStatusCaptureFinalizer, "true")
			synctest.Test(t, func(t *testing.T) {
				ctx := logging.TestContext(t.Context())
				pod := &apiv1.Pod{
					ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "step", UID: "original", ResourceVersion: "1"},
					Status:     apiv1.PodStatus{Phase: apiv1.PodFailed},
				}
				client := fake.NewClientset(pod)
				pods := client.CoreV1().Pods(pod.Namespace)
				queue := workqueue.NewTypedRateLimitingQueue(workqueue.NewTypedItemExponentialFailureRateLimiter[string](time.Second, time.Minute))
				defer queue.ShutDown()
				informer := newInformer(ctx, client, new(""), &pod.Namespace)
				require.NoError(t, informer.GetStore().Add(pod))
				c := &Controller{config: &config.Config{}, kubeclientset: client, podInformer: informer, workqueue: queue, log: logging.RequireLoggerFromContext(ctx)}

				const delay = time.Minute
				c.EnactAnyPodCleanup(ctx, labels.Everything(), pod, wfv1.PodGCOnWorkflowCompletion, wfv1.WorkflowFailed, delay)
				synctest.Wait()
				require.Zero(t, queue.Len())

				if replace {
					require.NoError(t, pods.Delete(ctx, pod.Name, metav1.DeleteOptions{}))
					replacement := pod.DeepCopy()
					replacement.UID, replacement.ResourceVersion = "replacement", "2"
					replacement.Finalizers = []string{common.FinalizerPodStatus}
					replacement.Status.Phase = apiv1.PodRunning
					_, err := pods.Create(ctx, replacement, metav1.CreateOptions{})
					require.NoError(t, err)
					require.NoError(t, informer.GetStore().Update(replacement))
				}

				// The fake client does not enforce Kubernetes delete preconditions.
				attempts := 0
				client.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
					attempts++
					opts := action.(k8stesting.DeleteAction).GetDeleteOptions()
					require.NotNil(t, opts.Preconditions)
					require.Equal(t, &pod.UID, opts.Preconditions.UID)
					if replace {
						return true, nil, apierr.NewConflict(apiv1.Resource("pods"), pod.Name, assert.AnError)
					}
					return false, nil, nil
				})

				time.Sleep(delay)
				synctest.Wait()
				require.Equal(t, 1, queue.Len())
				require.True(t, c.processNextPodCleanupItem(ctx))
				time.Sleep(time.Second)
				synctest.Wait()
				require.Zero(t, queue.Len(), "UID mismatch must not requeue cleanup")
				require.Equal(t, 1, attempts)
				live, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
				if replace {
					require.NoError(t, err)
					require.Equal(t, types.UID("replacement"), live.UID)
					require.Equal(t, []string{common.FinalizerPodStatus}, live.Finalizers)
				} else {
					require.True(t, apierr.IsNotFound(err), "completed pod should be deleted: %v", err)
				}
			})
		})
	}
}
