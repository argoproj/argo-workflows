package controller

import (
	"fmt"
	gosync "sync"
	"testing"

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
	behind := controller.writeTracker.beginRead(ctx, outdatedRetryKey)
	wf, ok := controller.informerCopy(outdatedRetryKey)
	require.True(t, ok)
	return controller.checkOutdated(ctx, wf, behind)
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
func TestWriteTrackerCatchUp(t *testing.T) { forEachWriteTracker(t, testWriteTrackerCatchUp) }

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
	ctx := logging.TestContext(t.Context())
	attribs := attribute.NewSet(attribute.String(telemetry.AttribGroupResource, "workflows.argoproj.io"))
	notReady, err := exporter.GetInt64CounterValue(ctx, telemetry.InstrumentConsistencyStoreNotReadyTotal.Name(), &attribs)
	require.NoError(t, err)
	assert.Equal(t, int64(2), notReady)
	ready, err := exporter.GetFloat64HistogramData(ctx, telemetry.InstrumentConsistencyStoreTimeToReady.Name(), &attribs)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), ready.Count, "one wait for the informer, measured once")
	_, err = exporter.GetInt64CounterValue(ctx, telemetry.InstrumentConsistencyStoreDisagreementsTotal.Name(), nil)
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
// that a disagreement a fresher view explains away is not counted.
func TestWriteTrackerShadowComparison(t *testing.T) {
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.AtomicFIFO, true)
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
		t.Run(tt.name, func(t *testing.T) {
			controller, exporter := newCompletionDelayController(t, outdatedRetryRoutineDelay, nil)
			controller.wfInformer = cache.NewSharedIndexInformer(&cache.ListWatch{}, &unstructured.Unstructured{}, 0, cache.Indexers{})
			controller.writeTracker = newConsistencyWriteTracker(&fakeStoreRV{versions: tt.storeRVs}, &fakeStoreRV{versions: []string{"1"}}, controller)
			recordOutdatedRetryWrite(controller)
			require.NoError(t, controller.wfInformer.GetIndexer().Add(outdatedRetryWorkflow(tt.copyRV)))

			outdated, completed := checkInformerCopy(t, controller)
			assert.Equal(t, tt.wantBehind, outdated, "the decision follows ConsistencyStore")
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

// TestWriteTrackerHandlerCopy checks that the shadow comparison does not count
// a disagreement when the informer's update handler is given a copy older than
// the informer's store, which the handler can be when the informer has moved on.
func TestWriteTrackerHandlerCopy(t *testing.T) {
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.AtomicFIFO, true)
	controller, exporter := newOutdatedRetryController(t, nil)
	informerHolds(t, controller, outdatedRetryWritten)
	ctx := logging.TestContext(t.Context())
	behind := controller.writeTracker.beginRead(ctx, outdatedRetryKey)
	outdated, _ := controller.checkOutdated(ctx, outdatedRetryWorkflow("9"), behind)
	assert.False(t, outdated, "the store has caught up")
	_, err := exporter.GetInt64CounterValue(ctx, telemetry.InstrumentConsistencyStoreDisagreementsTotal.Name(), nil)
	assert.Error(t, err, "the informer's current copy has caught up too")
}

// TestWriteTrackerForget checks that the ConsistencyStore record of a workflow
// is cleared when it completes or is deleted, including a completed workflow,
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
			tracker, ok := controller.writeTracker.(*consistencyWriteTracker)
			require.True(t, ok)
			ctx := logging.TestContext(t.Context())
			owner := ownerOf(outdatedRetryWorkflow(""))
			tracker.recordPodWrite(outdatedRetryWorkflow(""), outdatedRetryPod("20"))
			storeErr, _ := tracker.ensureReady(ctx, owner)
			require.NotNil(t, storeErr, "the informers have not seen the writes")
			tt.forget(t, controller)
			storeErr, workflowsErr := tracker.ensureReady(ctx, owner)
			assert.Nil(t, storeErr, "the record is gone, pod writes included")
			assert.Nil(t, workflowsErr)
			assert.Empty(t, tracker.notReadySince)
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
func newPodWriteController(t *testing.T) (*WorkflowController, cache.SharedIndexInformer, *telemetry.TestMetricsExporter) {
	t.Helper()
	controller, exporter := newOutdatedRetryController(t, nil)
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

// TestWriteTrackerPodCatchUp checks that with AtomicFIFO on, after the
// controller creates a pod, the workflow is outdated until the pod informer has
// caught up with the create, even though the workflow informer has caught up,
// and that with AtomicFIFO off pod writes change nothing.
func TestWriteTrackerPodCatchUp(t *testing.T) { forEachWriteTracker(t, testWriteTrackerPodCatchUp) }

func testWriteTrackerPodCatchUp(t *testing.T) {
	controller, podInformer, exporter := newPodWriteController(t)
	ctx := logging.TestContext(t.Context())
	woc := &wfOperationCtx{wf: &wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "workflow", UID: "uid"}}, controller: controller}
	created, err := woc.createPod(ctx, outdatedRetryPod(""))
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
	attribs := attribute.NewSet(attribute.String(telemetry.AttribGroupResource, "pods"))
	notReady, err := exporter.GetInt64CounterValue(ctx, telemetry.InstrumentConsistencyStoreNotReadyTotal.Name(), &attribs)
	require.NoError(t, err)
	assert.Equal(t, int64(2), notReady)
	ready, err := exporter.GetFloat64HistogramData(ctx, telemetry.InstrumentConsistencyStoreTimeToReady.Name(), &attribs)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), ready.Count, "one wait for the pod informer, measured once")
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
	controller, _, _ := newPodWriteController(t)
	ctx := logging.TestContext(t.Context())
	woc := &wfOperationCtx{wf: &wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "workflow", UID: "uid"}}, controller: controller}
	unwatched := outdatedRetryPod("")
	unwatched.Labels[common.LabelKeyControllerInstanceID] = "another-instance"
	_, err := woc.createPod(ctx, unwatched)
	require.NoError(t, err)
	outdated, _ := checkInformerCopy(t, controller)
	assert.False(t, outdated)
}

// TestWriteTrackerPodsShadowComparison checks that the shadow comparison
// compares the workflow informer alone, whatever the pod informer's state: a
// pod informer that is behind is not a disagreement, and does not hide one.
func TestWriteTrackerPodsShadowComparison(t *testing.T) {
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.AtomicFIFO, true)
	for _, tt := range []struct {
		name    string
		storeRV string
		copyRV  string
		want    string // the direction counted, if any
	}{
		{name: "workflows caught up", storeRV: "10", copyRV: "10"},
		{name: "both workflow checks behind", storeRV: "8", copyRV: "8"},
		{name: "store behind for workflows", storeRV: "8", copyRV: "10", want: metrics.ConsistencyStoreBehind},
		{name: "copy behind", storeRV: "10", copyRV: "8", want: metrics.LegacyBehind},
	} {
		t.Run(tt.name, func(t *testing.T) {
			controller, exporter := newCompletionDelayController(t, outdatedRetryRoutineDelay, nil)
			controller.wfInformer = cache.NewSharedIndexInformer(&cache.ListWatch{}, &unstructured.Unstructured{}, 0, cache.Indexers{})
			controller.writeTracker = newConsistencyWriteTracker(&fakeStoreRV{versions: []string{tt.storeRV}}, &fakeStoreRV{versions: []string{"5"}}, controller)
			recordOutdatedRetryWrite(controller)
			controller.writeTracker.recordPodWrite(outdatedRetryWorkflow(""), outdatedRetryPod("20"))
			require.NoError(t, controller.wfInformer.GetIndexer().Add(outdatedRetryWorkflow(tt.copyRV)))

			// ConsistencyStore reports one resource behind, in map order, so
			// check more than once.
			for range 10 {
				outdated, completed := checkInformerCopy(t, controller)
				assert.True(t, outdated, "the pod informer is behind")
				assert.False(t, completed)
			}

			ctx := logging.TestContext(t.Context())
			for _, direction := range []string{metrics.ConsistencyStoreBehind, metrics.LegacyBehind} {
				attribs := attribute.NewSet(attribute.String(telemetry.AttribConsistencyDisagreement, direction))
				got, err := exporter.GetInt64CounterValue(ctx, telemetry.InstrumentConsistencyStoreDisagreementsTotal.Name(), &attribs)
				if direction == tt.want {
					require.NoError(t, err)
					assert.Equal(t, int64(10), got, direction)
				} else {
					assert.Error(t, err, "no %s disagreement is counted", direction)
				}
			}
		})
	}
}

// TestRecordCleanupPodWrite checks that a cleanup worker's pod write is
// recorded only against a workflow that is still reconciled and owns the pod.
func TestRecordCleanupPodWrite(t *testing.T) {
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.AtomicFIFO, true)
	for _, tt := range []struct {
		name     string
		workflow *unstructured.Unstructured
		pod      func(*apiv1.Pod)
		recorded bool
	}{
		{name: "running workflow", workflow: outdatedRetryWorkflow(outdatedRetryWritten), recorded: true},
		{name: "artifact GC pod", workflow: outdatedRetryWorkflow(outdatedRetryWritten), recorded: true, pod: func(p *apiv1.Pod) {
			p.OwnerReferences = []metav1.OwnerReference{{Kind: workflow.WorkflowArtifactGCTaskKind, Name: "task", UID: "task-uid"}}
		}},
		{name: "completed workflow", workflow: func() *unstructured.Unstructured {
			wf := outdatedRetryWorkflow(outdatedRetryWritten)
			wf.SetLabels(map[string]string{common.LabelKeyCompleted: "true"})
			return wf
		}()},
		{name: "workflow gone"},
		{name: "pod of an earlier workflow", workflow: outdatedRetryWorkflow(outdatedRetryWritten), pod: func(p *apiv1.Pod) {
			p.OwnerReferences[0].UID = "earlier-uid"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			controller, _ := newCompletionDelayController(t, outdatedRetryRoutineDelay, nil)
			controller.wfInformer = cache.NewSharedIndexInformer(&cache.ListWatch{}, &unstructured.Unstructured{}, 0, cache.Indexers{})
			controller.writeTracker = newConsistencyWriteTracker(&fakeStoreRV{versions: []string{"10"}}, &fakeStoreRV{versions: []string{"5"}}, controller)
			if tt.workflow != nil {
				require.NoError(t, controller.wfInformer.GetIndexer().Add(tt.workflow))
			}
			p := outdatedRetryPod("20")
			if tt.pod != nil {
				tt.pod(p)
			}
			controller.recordCleanupPodWrite(p)
			storeErr, _ := controller.writeTracker.(*consistencyWriteTracker).ensureReady(logging.TestContext(t.Context()), ownerOf(outdatedRetryWorkflow("")))
			assert.Equal(t, tt.recorded, storeErr != nil)
		})
	}
}
