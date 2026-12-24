package pod

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

type advancingPodInformer struct {
	cache.SharedIndexInformer
	store cache.Store
}

func (i advancingPodInformer) GetStore() cache.Store { return i.store }

type advancingPodStore struct {
	cache.Store
	first *apiv1.Pod
}

func (s *advancingPodStore) GetByKey(key string) (any, bool, error) {
	if s.first != nil {
		pod := s.first
		s.first = nil
		return pod, true, nil
	}
	return s.Store.GetByKey(key)
}

func TestRecheckHeldPodUsesCheckedVersion(t *testing.T) {
	t.Setenv(common.EnvVarPodStatusCaptureFinalizer, "true")
	t.Setenv("TASK_RESULT_TIMEOUT_DURATION", "10m")
	ctx := logging.TestContext(t.Context())
	finished := deletingPod(apiv1.PodSucceeded, time.Now().Add(-3*time.Minute))
	finished.ResourceVersion = "11"
	c := newTestController(t, testWorkflow(nil), finished)
	c.startedAt = time.Now().Add(-time.Hour)

	// The unfinished pod can be released, but it finishes after the first
	// cache read. The new version must wait for its result to be recorded.
	running := finished.DeepCopy()
	running.Status.Phase = apiv1.PodRunning
	running.ResourceVersion = "10"
	c.podInformer = advancingPodInformer{c.podInformer, &advancingPodStore{c.podInformer.GetStore(), running}}
	patches := 0
	c.kubeclientset.(*fake.Clientset).PrependReactor("patch", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		patches++
		patch := a.(k8stesting.PatchAction).GetPatch()
		assert.JSONEq(t, `{"metadata":{"finalizers":[],"resourceVersion":"10"}}`, string(patch))
		return true, nil, apierr.NewConflict(apiv1.Resource("pods"), finished.Name, assert.AnError)
	})

	const key = "test/my-pod/recheckHeldPod/pod-uid"
	c.addPodCleanup(key, 0)
	require.True(t, c.processNextPodCleanupItem(ctx))
	require.Equal(t, 1, patches)
	require.True(t, c.TestingCleanupQueued(key))

	before := time.Now()
	require.True(t, c.processNextPodCleanupItem(ctx))
	assert.Equal(t, 1, patches)
	assertRecheckScheduled(t, c, before)
}

func TestPodCleanupQueueNormalEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		// A fresh event for each pod would fit in the burst. Repeated events for
		// the first pod must leave the other pods' cleanup immediately runnable.
		const burst = 5
		bucket := rate.NewLimiter(rate.Every(time.Minute), burst)
		queue := workqueue.NewTypedRateLimitingQueue(&workqueue.TypedBucketRateLimiter[string]{Limiter: bucket})
		defer queue.ShutDown()
		c := &Controller{workqueue: queue, log: logging.RequireLoggerFromContext(ctx)}

		for range burst + 1 {
			c.queuePodForCleanup(ctx, "ns", "completed", labelPodCompleted)
		}
		c.queuePodForCleanup(ctx, "ns", "running", terminateContainers)
		c.queuePodForCleanupByUIDAfter(ctx, "ns", "zero", deletePodByUID, "uid", 0)
		c.queuePodForCleanupByUIDAfter(ctx, "ns", "expired", deletePodByUID, "uid", -time.Second)
		c.queuePodForCleanupByUID(ctx, "ns", "replacement", "pod-uid")
		c.queuePodForCleanupByUIDAfter(ctx, "ns", "delayed", deletePodByUID, "uid", time.Minute)
		synctest.Wait()
		assert.True(t, bucket.AllowN(time.Now(), burst), "normal events must leave all retry tokens available")

		ready := []string{
			"ns/completed/labelPodCompleted",
			"ns/running/terminateContainers",
			"ns/zero/deletePodByUID/uid",
			"ns/expired/deletePodByUID/uid",
			"ns/replacement/deletePodByUID/pod-uid",
		}
		require.Equal(t, len(ready), queue.Len())
		for _, want := range ready {
			key, shutdown := queue.Get()
			require.False(t, shutdown)
			_, cleanupKey, _ := strings.Cut(key, ":")
			assert.Equal(t, want, cleanupKey)
			queue.Done(key)
		}

		time.Sleep(time.Minute - time.Second)
		synctest.Wait()
		require.Zero(t, queue.Len())
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, 1, queue.Len())
		key, _ := queue.Get()
		_, cleanupKey, _ := strings.Cut(key, ":")
		assert.Equal(t, "ns/delayed/deletePodByUID/uid", cleanupKey)
		queue.Done(key)
	})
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
				informer := newInformer(client, new(""), &pod.Namespace)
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

func TestPodCleanupQueueRetriesTransientError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		queue := workqueue.NewTypedRateLimitingQueue(workqueue.NewTypedItemExponentialFailureRateLimiter[string](time.Minute, time.Hour))
		defer queue.ShutDown()
		client := fake.NewClientset()
		c := &Controller{
			config:        &config.Config{},
			kubeclientset: client,
			podInformer:   newInformer(client, new(""), new("ns")),
			workqueue:     queue,
			log:           logging.RequireLoggerFromContext(ctx),
		}
		attempts := 0
		client.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			opts := action.(k8stesting.DeleteAction).GetDeleteOptions()
			require.NotNil(t, opts.Preconditions)
			require.Equal(t, new(types.UID("pod-uid")), opts.Preconditions.UID)
			attempts++
			if attempts == 1 {
				return true, nil, apierr.NewTimeoutError("try again", 1)
			}
			return false, nil, nil // the fake client returns NotFound on retry
		})

		c.queuePodForCleanupByUID(ctx, "ns", "pod", "pod-uid")
		require.True(t, c.processNextPodCleanupItem(ctx))
		synctest.Wait()
		require.Zero(t, queue.Len())
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Equal(t, 1, queue.Len())
		require.True(t, c.processNextPodCleanupItem(ctx))
		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Zero(t, queue.Len())
		assert.Equal(t, 2, attempts)
	})
}

func TestPodCleanupQueueCoalescesRetries(t *testing.T) {
	for _, duringRequest := range []bool{true, false} {
		name := "during backoff"
		if duringRequest {
			name = "during first attempt"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := logging.TestContext(t.Context())
				const retryDelay = time.Second
				bucket := rate.NewLimiter(rate.Every(retryDelay), 1)
				require.True(t, bucket.Allow(), "deplete the shared retry bucket")
				queue := workqueue.NewTypedRateLimitingQueue(&workqueue.TypedBucketRateLimiter[string]{Limiter: bucket})
				defer queue.ShutDown()
				client := fake.NewClientset()
				informer := newInformer(client, new(""), new("ns"))
				for _, name := range []string{"a", "b"} {
					pod := &apiv1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name}}
					require.NoError(t, informer.GetStore().Add(pod))
				}
				c := &Controller{workqueue: queue, kubeclientset: client, podInformer: informer, log: logging.RequireLoggerFromContext(ctx)}
				queueDuplicate := func() { c.queuePodForCleanup(ctx, "ns", "a", labelPodCompleted) }
				var attempts []string
				client.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
					attempts = append(attempts, action.(k8stesting.PatchAction).GetName())
					if len(attempts) == 1 {
						if duringRequest {
							queueDuplicate()
						}
						return true, nil, apierr.NewTimeoutError("try again", 1)
					}
					return true, nil, nil
				})

				queueDuplicate()
				require.True(t, c.processNextPodCleanupItem(ctx))
				if !duringRequest {
					queueDuplicate()
				}
				c.queuePodForCleanup(ctx, "ns", "b", labelPodCompleted)
				synctest.Wait()
				require.Equal(t, 1, queue.Len())
				require.True(t, c.processNextPodCleanupItem(ctx))
				require.Equal(t, []string{"a", "b"}, attempts)

				time.Sleep(retryDelay - time.Millisecond)
				synctest.Wait()
				require.Zero(t, queue.Len())
				time.Sleep(time.Millisecond)
				synctest.Wait()
				require.Equal(t, 1, queue.Len())
				require.True(t, c.processNextPodCleanupItem(ctx))
				time.Sleep(retryDelay)
				synctest.Wait()
				require.Zero(t, queue.Len())
				require.Equal(t, []string{"a", "b", "a"}, attempts)
			})
		})
	}
}

func TestPodCleanupQueueSupersedesDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		queue := workqueue.NewTypedRateLimitingQueue(workqueue.NewTypedItemExponentialFailureRateLimiter[string](time.Minute, time.Hour))
		defer queue.ShutDown()
		client := fake.NewClientset()
		c := &Controller{
			config: &config.Config{}, kubeclientset: client, workqueue: queue,
			podInformer: newInformer(client, new(""), new("ns")), log: logging.RequireLoggerFromContext(ctx),
		}

		attempts := 0
		client.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			attempts++
			return true, nil, nil
		})
		c.queuePodForCleanupByUIDAfter(ctx, "ns", "pod", deletePodByUID, "uid", time.Second)
		synctest.Wait()
		c.queuePodForCleanupByUID(ctx, "ns", "pod", "uid")
		require.True(t, c.processNextPodCleanupItem(ctx))
		require.Equal(t, 1, attempts)

		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, 1, queue.Len())
		require.True(t, c.processNextPodCleanupItem(ctx))
		require.Equal(t, 1, attempts)
	})
}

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

// Pod names are deterministic, so `argo retry` soon after `argo stop` gives a new pod the name of one
// whose SIGKILL is still to come.
func TestKillContainersSparesReplacement(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	execs := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/exec") {
			execs++
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	podWithUID := func(uid types.UID) *apiv1.Pod {
		return &apiv1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "step", UID: uid},
			Spec:       apiv1.PodSpec{TerminationGracePeriodSeconds: new(int64(0)), Containers: []apiv1.Container{{Name: "main"}}},
			Status: apiv1.PodStatus{Phase: apiv1.PodRunning, ContainerStatuses: []apiv1.ContainerStatus{{
				Name: "main", State: apiv1.ContainerState{Running: &apiv1.ContainerStateRunning{}},
			}}},
		}
	}
	for name, tt := range map[string]struct {
		uid  types.UID // of the pod that exists when the kill is due
		want bool
	}{
		"SamePod":     {uid: "old", want: true},
		"Replacement": {uid: "new", want: false},
	} {
		t.Run(name, func(t *testing.T) {
			informer := cache.NewSharedIndexInformer(&cache.ListWatch{}, &apiv1.Pod{}, 0, cache.Indexers{})
			queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
			defer queue.ShutDown()
			c := &Controller{workqueue: queue, log: logging.RequireLoggerFromContext(ctx), podInformer: informer, restConfig: &rest.Config{Host: server.URL}}
			old := podWithUID("old")
			old.Spec.TerminationGracePeriodSeconds = new(int64(1))
			require.NoError(t, informer.GetStore().Add(old))
			c.TerminateContainers(ctx, "ns", "step")
			require.True(t, c.processNextPodCleanupItem(ctx))

			require.NoError(t, informer.GetStore().Update(podWithUID(tt.uid)))
			execs = 0
			require.True(t, c.processNextPodCleanupItem(ctx), "the kill, once the grace period is over")
			assert.Equal(t, tt.want, execs > 0)
		})
	}
}

// Cleaning up after a deleted pod is delayed, and by then a retried step's new pod may have its name.
func TestDelayedFinalizerRemovalSparesReplacement(t *testing.T) {
	t.Setenv(common.EnvVarPodStatusCaptureFinalizer, "true")
	synctest.Test(t, func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		old := &apiv1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "step", UID: "old", Finalizers: []string{common.FinalizerPodStatus}}}
		old.Status.Conditions = []apiv1.PodCondition{{LastTransitionTime: metav1.Now()}}
		replacement := old.DeepCopy()
		replacement.UID = "new"
		client := fake.NewClientset(replacement)
		queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
		defer queue.ShutDown()
		informer := newInformer(client, new(""), new("ns"))
		require.NoError(t, informer.GetStore().Add(replacement))
		c := &Controller{config: &config.Config{}, kubeclientset: client, podInformer: informer, workqueue: queue, log: logging.RequireLoggerFromContext(ctx)}

		c.commonPodEvent(ctx, old, true)
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		require.Equal(t, 1, queue.Len())
		require.True(t, c.processNextPodCleanupItem(ctx))

		live, err := client.CoreV1().Pods("ns").Get(ctx, "step", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, []string{common.FinalizerPodStatus}, live.Finalizers)
	})
}

func TestTerminatePendingPodByUID(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	informer := cache.NewSharedIndexInformer(&cache.ListWatch{}, &apiv1.Pod{}, 0, cache.Indexers{})
	require.NoError(t, informer.GetStore().Add(&apiv1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "step", UID: "uid"}, Status: apiv1.PodStatus{Phase: apiv1.PodPending}}))
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	defer queue.ShutDown()
	c := &Controller{workqueue: queue, log: logging.RequireLoggerFromContext(ctx), podInformer: informer}

	c.TerminateContainers(ctx, "ns", "step")
	require.True(t, c.processNextPodCleanupItem(ctx))

	assert.True(t, c.TestingCleanupQueued("ns/step/deletePodByUID/uid"))
}

func TestRemoveFinalizerByUIDIgnoresReplacementPod(t *testing.T) {
	t.Setenv(common.EnvVarPodStatusCaptureFinalizer, "true")
	replacement := deletingPod(apiv1.PodPending, time.Now())
	replacement.DeletionTimestamp = nil
	replacement.UID = "new-uid"
	c := newTestController(t, nil, replacement)
	c.RemoveFinalizerByUID("test", "my-pod", "pod-uid")
	require.True(t, c.processNextPodCleanupItem(logging.TestContext(t.Context())))
	assert.Empty(t, c.kubeclientset.(*fake.Clientset).Actions())
}
