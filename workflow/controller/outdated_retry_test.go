package controller

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	syncpkg "github.com/argoproj/pkg/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/scheme"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/telemetry"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/indexes"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
)

const (
	outdatedRetryKey          = "default/workflow"
	outdatedRetryFloor        = 500 * time.Millisecond
	outdatedRetryRoutineDelay = 10 * time.Second
	// outdatedRetryWritten is the version the controller last wrote; the informer
	// starts two versions behind it.
	outdatedRetryWritten = "10"
	outdatedRetryBehind  = "8"
)

// newOutdatedRetryController builds a controller whose workflow informer (never
// started) holds a copy two versions older than the controller's last write.
// No API clients are installed, so a reconcile that got past the outdated check
// would fail instead of silently running.
func newOutdatedRetryController(t *testing.T, floor *time.Duration) (*WorkflowController, *telemetry.TestMetricsExporter) {
	t.Helper()
	controller, exporter := newCompletionDelayController(t, outdatedRetryRoutineDelay, floor)
	controller.wfInformer = cache.NewSharedIndexInformer(&cache.ListWatch{}, &unstructured.Unstructured{}, 0, cache.Indexers{})
	controller.wfActionInformer = cache.NewSharedIndexInformer(&cache.ListWatch{}, &wfv1.WorkflowAction{}, 0,
		cache.Indexers{indexes.WorkflowActionIndex: indexes.WorkflowActionIndexFunc})
	recordOutdatedRetryWrite(controller)
	require.NoError(t, controller.wfInformer.GetIndexer().Add(outdatedRetryWorkflow(outdatedRetryBehind)))
	return controller, exporter
}

// recordOutdatedRetryWrite sets up the key lock and records outdatedRetryWritten
// as the controller's last write of the workflow.
func recordOutdatedRetryWrite(controller *WorkflowController) {
	controller.workflowKeyLock = syncpkg.NewKeyLock()
	controller.lastWrittenVersions.versions = map[types.UID]lastWrittenVersion{}
	controller.recordWorkflowWrite(outdatedRetryWorkflow(outdatedRetryWritten))
}

func outdatedRetryWorkflow(resourceVersion string) *unstructured.Unstructured {
	wf := &unstructured.Unstructured{}
	wf.SetAPIVersion(workflow.APIVersion)
	wf.SetKind(workflow.WorkflowKind)
	wf.SetNamespace("default")
	wf.SetName("workflow")
	wf.SetUID("uid")
	wf.SetResourceVersion(resourceVersion)
	return wf
}

// informerDelivers stores the new copy in the informer and runs the workflow
// update handler's enqueue for it.
func informerDelivers(t *testing.T, controller *WorkflowController, resourceVersion string) {
	t.Helper()
	wf := outdatedRetryWorkflow(resourceVersion)
	require.NoError(t, controller.wfInformer.GetIndexer().Update(wf))
	controller.enqueueWorkflowUpdate(logging.TestContext(t.Context()), outdatedRetryKey, wf)
}

// processWhenReady waits until the key is ready, checking it took want, then
// runs one worker iteration on it.
func processWhenReady(t *testing.T, controller *WorkflowController, want time.Duration) {
	t.Helper()
	assertReadyAfter(t, controller.wfQueue, want)
	assert.True(t, controller.processNextItem(logging.TestContext(t.Context())))
}

// TestOutdatedRetry checks that a reconcile skipped because the informer is behind
// runs again after the completion delay once the informer delivers the
// controller's last write, whatever enqueued it, and that nothing else changes
// timing.
func TestOutdatedRetry(t *testing.T) {
	t.Run("duty cycle", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			controller, exporter := newOutdatedRetryController(t, new(outdatedRetryFloor))
			controller.enqueueNodeCompletion(ctx, outdatedRetryKey, podCompletionOwners)
			processWhenReady(t, controller, outdatedRetryFloor)
			// The reconcile that wrote outdatedRetryWritten was expensive: a 1s
			// reconcile at 20% needs a 4s idle gap before the next one.
			controller.reconcileTimings = map[types.UID]workflowReconcileTiming{
				"uid": {duration: time.Second, lastEnd: time.Now()},
			}
			informerDelivers(t, controller, outdatedRetryWritten)
			assertCompletionDelayRecorded(t, exporter, requeueTriggerCompletion, outdatedRetryFloor)
			assertCompletionDelayRecorded(t, exporter, requeueTriggerOutdatedRetry, 4*time.Second)
			assertReadyAfter(t, controller.wfQueue, 4*time.Second)
		})
	})
	t.Run("taskset completion stays behind", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			controller, _ := newOutdatedRetryController(t, new(outdatedRetryFloor))
			controller.onWorkflowTaskSetUpdate(logging.TestContext(t.Context()), completionDelayTaskSet(), completionDelayTaskSet(wfv1.NodeSucceeded))
			processWhenReady(t, controller, outdatedRetryFloor)
			assertReadyAfter(t, controller.wfQueue, outdatedRetryRoutineDelay)
		})
	})
	t.Run("caught up", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			controller, _ := newOutdatedRetryController(t, new(outdatedRetryFloor))
			controller.enqueueNodeCompletion(logging.TestContext(t.Context()), outdatedRetryKey, podCompletionOwners)
			processWhenReady(t, controller, outdatedRetryFloor)
			require.Zero(t, controller.wfQueue.Len(), "outdated reconcile is skipped")
			informerDelivers(t, controller, outdatedRetryWritten)
			assertReadyAfter(t, controller.wfQueue, outdatedRetryFloor)
		})
	})
	t.Run("still behind, then caught up", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			controller, _ := newOutdatedRetryController(t, new(outdatedRetryFloor))
			controller.enqueueNodeCompletion(logging.TestContext(t.Context()), outdatedRetryKey, podCompletionOwners)
			processWhenReady(t, controller, outdatedRetryFloor)
			informerDelivers(t, controller, "9")
			time.Sleep(time.Second)
			synctest.Wait()
			require.Zero(t, controller.wfQueue.Len(), "an update older than the last write keeps waiting")
			informerDelivers(t, controller, outdatedRetryWritten)
			assertReadyAfter(t, controller.wfQueue, outdatedRetryFloor)
		})
	})
	// The update arrives after the worker read the old copy but before it recorded the
	// skip. The handler finds no skip and rate-limits the key, so only the worker can
	// request the retry. These are the calls processNextItem makes around a skip. The
	// retry arrives while it runs, so it is paced when it returns. The skip is not a
	// reconcile: one second of the 4s gap has already passed.
	for _, completes := range []bool{false, true} {
		t.Run(fmt.Sprintf("caught up while skipping, completion=%v", completes), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := logging.TestContext(t.Context())
				controller, exporter := newOutdatedRetryController(t, new(outdatedRetryFloor))
				controller.reconcileTimings = map[types.UID]workflowReconcileTiming{
					"uid": {duration: time.Second, lastEnd: time.Now().Add(-time.Second)},
				}
				controller.beginWorkflowReconcile("uid")
				first, joined := requeueTriggerOutdatedRetry, requeueTriggerCompletion
				if completes {
					// The retry joins the completion's request and records nothing.
					controller.enqueueNodeCompletion(ctx, outdatedRetryKey, podCompletionOwners)
					first, joined = joined, first
				}
				informerDelivers(t, controller, outdatedRetryWritten)
				controller.skipOutdated(ctx, outdatedRetryKey)
				controller.endWorkflowReconcile(ctx, outdatedRetryKey, "uid")
				assertCompletionDelayRecorded(t, exporter, first, 3*time.Second)
				assertNoCompletionDelayRecorded(t, exporter, joined)
				assertReadyAfter(t, controller.wfQueue, 3*time.Second)
			})
		})
	}
	t.Run("skip serves the completion that requested it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			controller, _ := newOutdatedRetryController(t, new(outdatedRetryFloor))
			controller.reconcileTimings = map[types.UID]workflowReconcileTiming{
				"uid": {duration: time.Second, lastEnd: time.Now()},
			}
			controller.enqueueNodeCompletion(logging.TestContext(t.Context()), outdatedRetryKey, podCompletionOwners)
			processWhenReady(t, controller, 4*time.Second)
			// The retry is the first request since that dequeue, so it is paced
			// rather than joining the completion, and the gap has passed.
			informerDelivers(t, controller, outdatedRetryWritten)
			assertReadyAfter(t, controller.wfQueue, outdatedRetryFloor)
		})
	})
	t.Run("routine reconcile while still behind", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			controller, _ := newOutdatedRetryController(t, new(outdatedRetryFloor))
			controller.enqueueNodeCompletion(logging.TestContext(t.Context()), outdatedRetryKey, podCompletionOwners)
			processWhenReady(t, controller, outdatedRetryFloor)
			// A throttler or semaphore enqueue bypasses the rate limit; that
			// reconcile is skipped as outdated too and must keep the retry.
			controller.wfQueue.Add(outdatedRetryKey)
			synctest.Wait()
			require.Equal(t, 1, controller.wfQueue.Len())
			assert.True(t, controller.processNextItem(logging.TestContext(t.Context())))
			informerDelivers(t, controller, outdatedRetryWritten)
			assertReadyAfter(t, controller.wfQueue, outdatedRetryFloor)
		})
	})
	t.Run("routine event", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// A skipped reconcile is owed whatever enqueued it, so a routine event
			// is retried too; the retry replaces the 10s fallback.
			controller, _ := newOutdatedRetryController(t, new(outdatedRetryFloor))
			controller.wfQueue.AddRateLimited(outdatedRetryKey)
			processWhenReady(t, controller, outdatedRetryRoutineDelay)
			informerDelivers(t, controller, outdatedRetryWritten)
			assertReadyAfter(t, controller.wfQueue, outdatedRetryFloor)
			key, _ := controller.wfQueue.Get()
			controller.wfQueue.Done(key)
			time.Sleep(outdatedRetryRoutineDelay)
			synctest.Wait()
			require.Zero(t, controller.wfQueue.Len(), "the fallback does not reconcile again")
		})
	})
	t.Run("disabled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			controller, _ := newOutdatedRetryController(t, nil)
			controller.enqueueNodeCompletion(logging.TestContext(t.Context()), outdatedRetryKey, podCompletionOwners)
			processWhenReady(t, controller, outdatedRetryRoutineDelay)
			informerDelivers(t, controller, outdatedRetryWritten)
			assertReadyAfter(t, controller.wfQueue, outdatedRetryRoutineDelay)
			assert.Nil(t, controller.outdatedRetries.skipped, "disabled records nothing")
		})
	})
	t.Run("routine update with nothing skipped", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// Nothing is queued, so only the update handler's rate-limited
			// enqueue can make the key ready.
			controller, _ := newOutdatedRetryController(t, new(outdatedRetryFloor))
			informerDelivers(t, controller, outdatedRetryWritten)
			assertReadyAfter(t, controller.wfQueue, outdatedRetryRoutineDelay)
		})
	})
}

// TestOutdatedRetryUnmarkedKey checks that an informer update for a key with no
// skipped reconcile does not compare resource versions: with the last-written
// versions locked, comparing them would block the handler.
func TestOutdatedRetryUnmarkedKey(t *testing.T) {
	controller, _ := newOutdatedRetryController(t, new(outdatedRetryFloor))
	controller.lastWrittenVersions.mutex.Lock()
	defer controller.lastWrittenVersions.mutex.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		controller.enqueueWorkflowUpdate(logging.TestContext(t.Context()), outdatedRetryKey, outdatedRetryWorkflow(outdatedRetryWritten))
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the update handler compared resource versions for an unmarked key")
	}
}

// assertNoRecords checks that nothing is left tracked for any key.
func assertNoRecords(t *testing.T, controller *WorkflowController) {
	t.Helper()
	c := &controller.outdatedRetries
	c.mutex.Lock()
	defer c.mutex.Unlock()
	assert.Empty(t, c.skipped)
}

// TestOutdatedRetryNoLeak checks that a record lives only while its
// key is still queued, so the next dequeue of a key that is not skipped again
// drops it, even when the workflow is gone.
func TestOutdatedRetryNoLeak(t *testing.T) {
	t.Run("informer stays behind until the workflow is deleted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			controller, _ := newOutdatedRetryController(t, new(outdatedRetryFloor))
			controller.enqueueNodeCompletion(logging.TestContext(t.Context()), outdatedRetryKey, podCompletionOwners)
			processWhenReady(t, controller, outdatedRetryFloor)
			// The fallback reconcile is skipped again, keeps the skip and requeues.
			processWhenReady(t, controller, outdatedRetryRoutineDelay)
			assert.Contains(t, controller.outdatedRetries.skipped, outdatedRetryKey)
			require.NoError(t, controller.wfInformer.GetIndexer().Delete(outdatedRetryWorkflow(outdatedRetryBehind)))
			processWhenReady(t, controller, outdatedRetryRoutineDelay)
			assertNoRecords(t, controller)
		})
	})
	t.Run("stale copy of a completed workflow", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// No fallback is queued for a completed workflow and the filter drops
			// its later updates, so no dequeue would ever clear a mark here.
			controller, _ := newOutdatedRetryController(t, new(outdatedRetryFloor))
			controller.recordWorkflowCompleted(outdatedRetryWorkflow(outdatedRetryWritten))
			controller.wfQueue.Add(outdatedRetryKey)
			synctest.Wait()
			assert.True(t, controller.processNextItem(logging.TestContext(t.Context())))
			assertNoRecords(t, controller)
			require.Zero(t, controller.wfQueue.Len(), "a stale copy of a completed workflow is not retried")
		})
	})
}

// TestOutdatedRetryOneCaller checks that when two callers find the same skipped
// key caught up at once (the informer handler and the worker re-checking after
// its skip), only the one that clears the mark re-enqueues it.
func TestOutdatedRetryOneCaller(t *testing.T) {
	controller, exporter := newOutdatedRetryController(t, new(outdatedRetryFloor))
	ctx := logging.TestContext(t.Context())
	controller.outdatedRetries.markSkipped(outdatedRetryKey)
	caughtUp := outdatedRetryWorkflow(outdatedRetryWritten)
	// Both callers pass the mark check, then wait in isOutdated for this lock.
	controller.lastWrittenVersions.mutex.Lock()
	retried := make(chan bool, 2)
	for range 2 {
		go func() { retried <- controller.retryOutdated(ctx, outdatedRetryKey, caughtUp) }()
	}
	time.Sleep(100 * time.Millisecond)
	controller.lastWrittenVersions.mutex.Unlock()
	retries := 0
	for range 2 {
		if <-retried {
			retries++
		}
	}
	assert.Equal(t, 1, retries, "exactly one caller retries")
	assertCompletionDelayRecorded(t, exporter, requeueTriggerOutdatedRetry, outdatedRetryFloor)
	assertNoRecords(t, controller)
}

// TestOutdatedRetryInformer runs the real workflow informer and its
// handlers: the update that brings the informer up to the controller's last
// write retries the skipped reconcile.
func TestOutdatedRetryInformer(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// The routine delay is far longer than the test, so only the retry can enqueue in time.
	controller, _ := newCompletionDelayController(t, time.Hour, new(10*time.Millisecond))
	recordOutdatedRetryWrite(controller)
	controller.throttler = controller.newThrottler()
	controller.kubeclientset = fake.NewClientset()
	dynamicClient := dynamicfake.NewSimpleDynamicClient(scheme.Scheme, outdatedRetryWorkflow(outdatedRetryBehind))
	workflows := dynamicClient.Resource(wfv1.WorkflowSchemaGroupVersionKind.GroupVersion().WithResource(workflow.WorkflowPlural)).Namespace("default")
	controller.wfInformer = util.NewWorkflowInformer(ctx, dynamicClient, "", 0, controller.tweakListRequestListOptions, controller.tweakWatchRequestListOptions, cache.Indexers{})
	queueHandler, err := controller.addWorkflowInformerHandlers(ctx)
	require.NoError(t, err)
	go controller.wfInformer.Run(ctx.Done())
	// The handler registration syncs only once the handler has returned for the
	// initial add, which enqueues the key twice (AddAfter, then the throttler).
	require.True(t, cache.WaitForCacheSync(ctx.Done(), controller.wfInformer.HasSynced, queueHandler.HasSynced))

	// Drop the enqueue from the informer's initial add, so no copy of it is left
	// for processNextItem.
	require.Equal(t, 1, controller.wfQueue.Len())
	key, _ := controller.wfQueue.Get()
	controller.wfQueue.Done(key)

	controller.enqueueNodeCompletion(ctx, outdatedRetryKey, podCompletionOwners)
	require.True(t, controller.processNextItem(ctx))
	require.Zero(t, controller.wfQueue.Len(), "outdated reconcile is skipped")

	_, err = workflows.Update(ctx, outdatedRetryWorkflow(outdatedRetryWritten), metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return controller.wfQueue.Len() == 1 }, 5*time.Second, time.Millisecond, "the informer update retries the skipped reconcile")
}
