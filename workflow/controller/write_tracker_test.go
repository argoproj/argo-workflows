package controller

import (
	"fmt"
	gosync "sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientfeatures "k8s.io/client-go/features"
	clientfeaturestesting "k8s.io/client-go/features/testing"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/telemetry"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/pod"
	"github.com/argoproj/argo-workflows/v4/workflow/metrics"
)

// forEachWriteTracker runs test with the client-go AtomicFIFO feature gate on
// and off, so once with each writeTracker. The test must build its controller
// after the gate is set.
func forEachWriteTracker(t *testing.T, test func(t *testing.T)) {
	t.Helper()
	for _, atomicFIFO := range []bool{true, false} {
		t.Run(fmt.Sprintf("AtomicFIFO=%t", atomicFIFO), func(t *testing.T) {
			clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.AtomicFIFO, atomicFIFO)
			test(t)
		})
	}
}

// checkInformerCopy runs the outdated check the way processNextItem does: it
// starts the check, then reads the copy from the informer.
func checkInformerCopy(t *testing.T, controller *WorkflowController) (outdated, completed bool) {
	t.Helper()
	ctx := logging.TestContext(t.Context())
	behind := controller.writeTracker.beginReconcile(ctx, outdatedRetryKey)
	wf, ok := controller.informerCopy(outdatedRetryKey)
	require.True(t, ok)
	return controller.checkOutdated(ctx, wf, behind)
}

// assertWaited checks that the checks found the informer of resource behind
// notReady times, then waited for it once, for want.
func assertWaited(t *testing.T, exporter *telemetry.TestMetricsExporter, resource string, notReady int64, want time.Duration) {
	t.Helper()
	ctx := logging.TestContext(t.Context())
	attribs := attribute.NewSet(attribute.String(telemetry.AttribGroupResource, resource))
	count, err := exporter.GetInt64CounterValue(ctx, telemetry.InstrumentConsistencyStoreNotReadyTotal.Name(), &attribs)
	require.NoError(t, err)
	assert.Equal(t, notReady, count, resource)
	ready, err := exporter.GetFloat64HistogramData(ctx, telemetry.InstrumentConsistencyStoreTimeToReady.Name(), &attribs)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), ready.Count, "one wait for %s, measured once", resource)
	assert.InDelta(t, want.Seconds(), ready.Sum, 0.000001, resource)
}

// newFakeStoreController builds a controller with AtomicFIFO on, whose informer
// stores report the given resource versions, and which has written the workflow
// at outdatedRetryWritten and created a pod at 20.
func newFakeStoreController(t *testing.T, workflowRVs, podRVs []string) (*WorkflowController, *telemetry.TestMetricsExporter) {
	t.Helper()
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.AtomicFIFO, true)
	controller, exporter := newOutdatedRetryController(t, nil)
	controller.writeTracker = newConsistencyWriteTracker(&fakeStoreRV{versions: workflowRVs}, &fakeStoreRV{versions: podRVs}, controller)
	recordOutdatedRetryWrite(controller)
	controller.writeTracker.recordPodCreate(outdatedRetryWorkflow(""), outdatedRetryPod("20"))
	return controller, exporter
}

func informerHolds(t *testing.T, controller *WorkflowController, resourceVersion string) {
	t.Helper()
	require.NoError(t, controller.wfInformer.GetIndexer().Update(outdatedRetryWorkflow(resourceVersion)))
}

func TestWriteTrackerChoice(t *testing.T) {
	for _, tt := range []struct {
		atomicFIFO bool
		want       writeTracker
	}{
		{true, &consistencyWriteTracker{}},
		{false, lastWriteTracker{}},
	} {
		t.Run(fmt.Sprintf("AtomicFIFO=%t", tt.atomicFIFO), func(t *testing.T) {
			clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.AtomicFIFO, tt.atomicFIFO)
			controller, _ := newCompletionDelayController(t, outdatedRetryRoutineDelay, nil)
			assert.IsType(t, tt.want, controller.writeTracker)
		})
	}
}

// TestWriteTrackerCatchUp checks that after the controller writes a workflow,
// a copy from an informer that has not seen the write is outdated, and the
// copy the informer gets with the write is not.
func TestWriteTrackerCatchUp(t *testing.T) {
	forEachWriteTracker(t, func(t *testing.T) { synctest.Test(t, testWriteTrackerCatchUp) })
}

func testWriteTrackerCatchUp(t *testing.T) {
	controller, exporter := newOutdatedRetryController(t, nil)
	outdated, completed := checkInformerCopy(t, controller)
	assert.True(t, outdated, "the informer has not seen the write")
	assert.False(t, completed)
	informerHolds(t, controller, "9")
	outdated, _ = checkInformerCopy(t, controller)
	assert.True(t, outdated, "the informer is still behind the write")
	informerHolds(t, controller, outdatedRetryWritten)
	outdated, completed = checkInformerCopy(t, controller)
	assert.False(t, outdated, "the informer has caught up")
	assert.False(t, completed)

	if _, ok := controller.writeTracker.(*consistencyWriteTracker); !ok {
		return
	}
	assertWaited(t, exporter, "workflows.argoproj.io", 2, 0)
	_, err := exporter.GetInt64CounterValue(logging.TestContext(t.Context()), telemetry.InstrumentConsistencyStoreDisagreementsTotal.Name(), nil)
	assert.Error(t, err, "the two checks agreed throughout")
}

// TestWriteTrackerCompletedStaleCopy checks that the completed-workflow
// retention rejects a stale copy of a completed workflow in both modes, even
// though ConsistencyStore says the informer has caught up (#16357).
func TestWriteTrackerCompletedStaleCopy(t *testing.T) {
	forEachWriteTracker(t, testWriteTrackerCompletedStaleCopy)
}

func testWriteTrackerCompletedStaleCopy(t *testing.T) {
	controller, _ := newOutdatedRetryController(t, nil)
	// The informer saw the workflow complete at 20, which moved the store to 20.
	informerHolds(t, controller, "20")
	controller.recordWorkflowCompleted(outdatedRetryWorkflow("20"))
	// Then a stale copy came back into the informer, behind the store's version.
	require.NoError(t, controller.wfInformer.GetIndexer().Update(outdatedRetryWorkflow("15")))
	controller.wfInformer.GetIndexer().Bookmark("20")
	outdated, completed := checkInformerCopy(t, controller)
	assert.True(t, outdated, "a stale copy of a completed workflow is rejected")
	assert.True(t, completed)

	// A retried workflow keeps its UID and gets a newer version.
	informerHolds(t, controller, "30")
	outdated, completed = checkInformerCopy(t, controller)
	assert.False(t, outdated)
	assert.True(t, completed)

	// The controller's first write of the retried workflow ends the retention.
	controller.recordWorkflowWrite(outdatedRetryWorkflow("40"))
	outdated, completed = checkInformerCopy(t, controller)
	assert.True(t, outdated, "the informer has not seen the write")
	assert.False(t, completed)
}

// fakeStoreRV is an informer store's resource version, as ConsistencyStore
// sees it. Each call returns the next version, then the last one forever.
type fakeStoreRV struct {
	mutex    gosync.Mutex
	versions []string
}

func (f *fakeStoreRV) LastStoreSyncResourceVersion() string {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	rv := f.versions[0]
	if len(f.versions) > 1 {
		f.versions = f.versions[1:]
	}
	return rv
}

// TestWriteTrackerShadowComparison checks that a disagreement between
// ConsistencyStore and the controller's own check is counted, in the direction
// of the side that was behind, that the decision follows ConsistencyStore, and
// that a disagreement a fresher view explains away is not counted. It compares
// the workflow informer alone: a pod informer that is behind is not a
// disagreement, and does not hide one.
func TestWriteTrackerShadowComparison(t *testing.T) {
	for _, tt := range []struct {
		name       string
		storeRVs   []string
		copyRV     string
		wantBehind bool
		want       string // the direction counted, if any
	}{
		{name: "both behind", storeRVs: []string{"8"}, copyRV: "8", wantBehind: true},
		{name: "both caught up", storeRVs: []string{"10"}, copyRV: "10"},
		{name: "store behind", storeRVs: []string{"8"}, copyRV: "10", wantBehind: true, want: metrics.ConsistencyStoreBehind},
		{name: "copy behind", storeRVs: []string{"10"}, copyRV: "8", want: metrics.LegacyBehind},
		{
			// The write reached the informer between the store check and the
			// read: both were right when they answered.
			name: "store caught up while reading", storeRVs: []string{"8", "10"}, copyRV: "10", wantBehind: true,
		},
	} {
		for _, podsBehind := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/podsBehind=%t", tt.name, podsBehind), func(t *testing.T) {
				podRV := "20"
				if podsBehind {
					podRV = "5"
				}
				controller, exporter := newFakeStoreController(t, tt.storeRVs, []string{podRV})
				informerHolds(t, controller, tt.copyRV)

				outdated, completed := checkInformerCopy(t, controller)
				assert.Equal(t, tt.wantBehind || podsBehind, outdated, "the decision follows ConsistencyStore")
				assert.False(t, completed)

				ctx := logging.TestContext(t.Context())
				for _, direction := range []string{metrics.ConsistencyStoreBehind, metrics.LegacyBehind} {
					attribs := attribute.NewSet(attribute.String(telemetry.AttribConsistencyDisagreement, direction))
					got, err := exporter.GetInt64CounterValue(ctx, telemetry.InstrumentConsistencyStoreDisagreementsTotal.Name(), &attribs)
					if direction == tt.want {
						require.NoError(t, err)
						assert.Equal(t, int64(1), got, direction)
					} else {
						assert.Error(t, err, "no %s disagreement is counted", direction)
					}
				}
			})
		}
	}
}

// TestWriteTrackerMetricsPerResource checks that with both informers behind,
// each is counted, and each wait is measured from when that informer was first
// found behind to when it caught up, whichever catches up last.
func TestWriteTrackerMetricsPerResource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The first check asks the workflow store twice: the copy read is current,
		// so the shadow comparison asks again.
		controller, exporter := newFakeStoreController(t, []string{"8", "8", "10"}, []string{"5", "5", "20"})
		informerHolds(t, controller, outdatedRetryWritten)
		for _, step := range []struct {
			outdated bool
			wait     time.Duration
		}{{true, time.Second}, {true, 2 * time.Second}, {false, 0}} {
			outdated, _ := checkInformerCopy(t, controller)
			assert.Equal(t, step.outdated, outdated)
			time.Sleep(step.wait)
		}
		assertWaited(t, exporter, "workflows.argoproj.io", 1, time.Second)
		assertWaited(t, exporter, "pods", 2, 3*time.Second)
	})
}

// TestWriteTrackerRecheckEndsWait checks that a workflow informer first seen to
// have caught up by the shadow comparison's re-check ends the wait then, not at
// the next check.
func TestWriteTrackerRecheckEndsWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		controller, exporter := newFakeStoreController(t, []string{"8", "10"}, []string{"20"})
		informerHolds(t, controller, outdatedRetryWritten)
		ctx := logging.TestContext(t.Context())
		behind := controller.writeTracker.beginReconcile(ctx, outdatedRetryKey)
		time.Sleep(time.Second)
		wf, ok := controller.informerCopy(outdatedRetryKey)
		require.True(t, ok)
		outdated, _ := controller.checkOutdated(ctx, wf, behind)
		assert.True(t, outdated, "the store was behind when the check started")

		time.Sleep(2 * time.Second)
		outdated, _ = checkInformerCopy(t, controller)
		assert.False(t, outdated)
		assertWaited(t, exporter, "workflows.argoproj.io", 1, time.Second)
	})
}

// TestWriteTrackerConcurrentCreate checks that a pod create recorded while an
// informer's event handler is checking the same workflow is never dropped.
func TestWriteTrackerConcurrentCreate(t *testing.T) {
	podStore := &fakeStoreRV{versions: []string{"0"}}
	controller, _ := newFakeStoreController(t, []string{outdatedRetryWritten}, []string{"20"})
	tracker := newConsistencyWriteTracker(&fakeStoreRV{versions: []string{outdatedRetryWritten}}, podStore, controller)
	ctx := logging.TestContext(t.Context())
	owner := ownerOf(outdatedRetryWorkflow(""))
	for i := 1; i <= 20000; i++ {
		// The informer has seen the create before last, so the check is ready
		// and clears the record while the next create is recorded.
		seen, created := fmt.Sprint(2*i), fmt.Sprint(2*i+1)
		podStore.versions = []string{seen}
		tracker.recordPodCreate(outdatedRetryWorkflow(""), outdatedRetryPod(seen))
		var wg gosync.WaitGroup
		wg.Go(func() { _ = tracker.check(ctx, &tracker.pods, owner) })
		wg.Go(func() { tracker.recordPodCreate(outdatedRetryWorkflow(""), outdatedRetryPod(created)) })
		wg.Wait()
		require.NotNil(t, tracker.check(ctx, &tracker.pods, owner), "the create at %s was dropped", created)
	}
}

// TestWriteTrackerHandlerCopy checks that the shadow comparison does not count
// a disagreement when the informer's update handler is given a copy older than
// the informer's store, which the handler can be when the informer has moved on.
func TestWriteTrackerHandlerCopy(t *testing.T) {
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.AtomicFIFO, true)
	controller, exporter := newOutdatedRetryController(t, nil)
	informerHolds(t, controller, outdatedRetryWritten)
	ctx := logging.TestContext(t.Context())
	behind := controller.writeTracker.beginReconcile(ctx, outdatedRetryKey)
	outdated, _ := controller.checkOutdated(ctx, outdatedRetryWorkflow("9"), behind)
	assert.False(t, outdated, "the store has caught up")
	_, err := exporter.GetInt64CounterValue(ctx, telemetry.InstrumentConsistencyStoreDisagreementsTotal.Name(), nil)
	assert.Error(t, err, "the informer's current copy has caught up too")
}

// TestWriteTrackerForget checks that the ConsistencyStore records of a workflow
// are cleared when it completes or is deleted, including a completed workflow,
// whose deletion the queue handler filters out after its FilterFunc runs.
func TestWriteTrackerForget(t *testing.T) {
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.AtomicFIFO, true)
	completedWorkflow := func(t *testing.T) *unstructured.Unstructured {
		t.Helper()
		un := unstructuredWorkflow(t, &wfv1.Workflow{Status: wfv1.WorkflowStatus{Phase: wfv1.WorkflowSucceeded}})
		un.SetAPIVersion(workflow.APIVersion)
		un.SetKind(workflow.WorkflowKind)
		un.SetNamespace("default")
		un.SetName("workflow")
		un.SetUID("uid")
		un.SetResourceVersion(outdatedRetryWritten)
		un.SetLabels(map[string]string{"workflows.argoproj.io/completed": "true"})
		return un
	}
	for _, tt := range []struct {
		name   string
		forget func(t *testing.T, controller *WorkflowController)
	}{
		{"completed", func(t *testing.T, controller *WorkflowController) {
			controller.recordWorkflowCompleted(completedWorkflow(t))
		}},
		{"completed workflow deleted", func(t *testing.T, controller *WorkflowController) {
			recorder := &recordingInformer{SharedIndexInformer: controller.wfInformer}
			controller.wfInformer = recorder
			_, err := controller.addWorkflowInformerHandlers(logging.TestContext(t.Context()))
			require.NoError(t, err)
			controller.wfInformer = recorder.SharedIndexInformer
			recorder.handlers[0].OnDelete(completedWorkflow(t))
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			controller, _ := newOutdatedRetryController(t, nil)
			controller.PodController = pod.TestingNewController(cache.NewSharedIndexInformer(&cache.ListWatch{}, &apiv1.Pod{}, 0, cache.Indexers{}))
			tracker, ok := controller.writeTracker.(*consistencyWriteTracker)
			require.True(t, ok)
			ctx := logging.TestContext(t.Context())
			owner := ownerOf(outdatedRetryWorkflow(""))
			tracker.recordPodCreate(outdatedRetryWorkflow(""), outdatedRetryPod("20"))
			resources := []*trackedResource{&tracker.workflows, &tracker.pods}
			for _, resource := range resources {
				require.NotNil(t, tracker.check(ctx, resource, owner), "the %s informer has not seen the write", resource.groupResource)
			}
			tt.forget(t, controller)
			for _, resource := range resources {
				assert.Empty(t, resource.notReadySince, resource.groupResource)
				assert.Nil(t, tracker.check(ctx, resource, owner), "the %s record is gone", resource.groupResource)
			}
		})
	}
}

// outdatedRetryPod is a pod of outdatedRetryWorkflow that the pod informer
// watches.
func outdatedRetryPod(resourceVersion string) *apiv1.Pod {
	return &apiv1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace:       "default",
		Name:            "workflow-pod",
		ResourceVersion: resourceVersion,
		Labels:          map[string]string{common.LabelKeyWorkflow: "workflow", common.LabelKeyCompleted: "false"},
		OwnerReferences: []metav1.OwnerReference{{Kind: workflow.WorkflowKind, Name: "workflow", UID: "uid", Controller: new(true)}},
	}}
}

// newPodWriteController builds a controller like newOutdatedRetryController
// whose workflow informer has caught up with the controller's last write, with
// an unstarted pod informer, and a fake API server that gives each created pod
// resourceVersion 20.
func newPodCreateController(t *testing.T, floor *time.Duration) (*WorkflowController, cache.SharedIndexInformer, *telemetry.TestMetricsExporter) {
	t.Helper()
	controller, exporter := newOutdatedRetryController(t, floor)
	informerHolds(t, controller, outdatedRetryWritten)
	podInformer := cache.NewSharedIndexInformer(&cache.ListWatch{}, &apiv1.Pod{}, 0, cache.Indexers{})
	controller.PodController = pod.TestingNewController(podInformer)
	kube := fake.NewClientset()
	kube.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		action.(k8stesting.CreateAction).GetObject().(*apiv1.Pod).ResourceVersion = "20"
		return false, nil, nil
	})
	controller.kubeclientset = kube
	return controller, podInformer, exporter
}

// podCreateWoc is an operation on outdatedRetryWorkflow, enough to create pods.
func podCreateWoc(t *testing.T, controller *WorkflowController) *wfOperationCtx {
	t.Helper()
	return &wfOperationCtx{
		wf:         &wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "workflow", UID: "uid"}},
		controller: controller,
		log:        logging.RequireLoggerFromContext(logging.TestContext(t.Context())),
	}
}

// TestWriteTrackerPodCatchUp checks that with AtomicFIFO on, after the
// controller creates a pod, the workflow is outdated until the pod informer has
// caught up with the create, even though the workflow informer has caught up,
// and that with AtomicFIFO off pod writes change nothing.
func TestWriteTrackerPodCatchUp(t *testing.T) {
	forEachWriteTracker(t, func(t *testing.T) { synctest.Test(t, testWriteTrackerPodCatchUp) })
}

func testWriteTrackerPodCatchUp(t *testing.T) {
	controller, podInformer, exporter := newPodCreateController(t, nil)
	ctx := logging.TestContext(t.Context())
	created, err := podCreateWoc(t, controller).createPod(ctx, outdatedRetryPod(""))
	require.NoError(t, err)
	require.Equal(t, "20", created.ResourceVersion)

	_, tracksPods := controller.writeTracker.(*consistencyWriteTracker)
	outdated, completed := checkInformerCopy(t, controller)
	assert.Equal(t, tracksPods, outdated, "outdated only with AtomicFIFO on: the pod informer has not seen the create")
	assert.False(t, completed)
	require.NoError(t, podInformer.GetIndexer().Add(outdatedRetryPod("19")))
	outdated, _ = checkInformerCopy(t, controller)
	assert.Equal(t, tracksPods, outdated, "the pod informer is still behind the create")
	require.NoError(t, podInformer.GetIndexer().Update(created))
	outdated, _ = checkInformerCopy(t, controller)
	assert.False(t, outdated, "the pod informer has caught up")

	if !tracksPods {
		return
	}
	assertWaited(t, exporter, "pods", 2, 0)
	workflows := attribute.NewSet(attribute.String(telemetry.AttribGroupResource, "workflows.argoproj.io"))
	_, err = exporter.GetInt64CounterValue(ctx, telemetry.InstrumentConsistencyStoreNotReadyTotal.Name(), &workflows)
	require.Error(t, err, "the workflow informer was never behind")
	_, err = exporter.GetInt64CounterValue(ctx, telemetry.InstrumentConsistencyStoreDisagreementsTotal.Name(), nil)
	assert.Error(t, err, "a pod informer behind is not a disagreement")
}

// TestWriteTrackerUnwatchedPod checks that a created pod the pod informer does
// not watch is not recorded, since the informer would never see it.
func TestWriteTrackerUnwatchedPod(t *testing.T) {
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.AtomicFIFO, true)
	controller, _, _ := newPodCreateController(t, nil)
	ctx := logging.TestContext(t.Context())
	unwatched := outdatedRetryPod("")
	unwatched.Labels[common.LabelKeyControllerInstanceID] = "another-instance"
	_, err := podCreateWoc(t, controller).createPod(ctx, unwatched)
	require.NoError(t, err)
	outdated, _ := checkInformerCopy(t, controller)
	assert.False(t, outdated)
}

// TestWriteTrackerArtifactGCPod checks that the create of an artifact GC pod is
// recorded, like that of any other pod of the workflow.
func TestWriteTrackerArtifactGCPod(t *testing.T) {
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.AtomicFIFO, true)
	controller, _, _ := newPodCreateController(t, nil)
	created, err := podCreateWoc(t, controller).createArtifactGCPod(logging.TestContext(t.Context()), wfv1.ArtifactGCOnWorkflowCompletion, nil, podInfo{}, "gc", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "gc", created.Name)
	outdated, _ := checkInformerCopy(t, controller)
	assert.True(t, outdated, "the pod informer has not seen the create")
}

// TestArchiveIgnoresPodInformer checks that archiving, which reads no pods, does
// not wait for the pod informer.
func TestArchiveIgnoresPodInformer(t *testing.T) {
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.AtomicFIFO, true)
	controller, _, _ := newPodCreateController(t, nil)
	controller.wfArchiveQueue = workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	defer controller.wfArchiveQueue.ShutDown()
	ctx := logging.TestContext(t.Context())
	_, err := podCreateWoc(t, controller).createPod(ctx, outdatedRetryPod(""))
	require.NoError(t, err)
	outdated, _ := checkInformerCopy(t, controller)
	require.True(t, outdated, "a reconcile waits for the pod informer")

	controller.wfArchiveQueue.Add(outdatedRetryKey)
	require.True(t, controller.processNextArchiveItem(ctx))
	assert.Zero(t, controller.wfArchiveQueue.NumRequeues(outdatedRetryKey), "the archive worker does not requeue to wait")
}
