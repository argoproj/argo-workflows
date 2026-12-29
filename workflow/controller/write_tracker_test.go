package controller

import (
	"fmt"
	gosync "sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clientfeatures "k8s.io/client-go/features"
	clientfeaturestesting "k8s.io/client-go/features/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/telemetry"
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
			controller.writeTracker = newConsistencyWriteTracker(&fakeStoreRV{versions: tt.storeRVs}, controller)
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
			require.NotNil(t, tracker.ensureReady(ctx, ownerOf(outdatedRetryWorkflow("")), false), "the informer has not seen the write")
			tt.forget(t, controller)
			assert.Nil(t, tracker.ensureReady(ctx, ownerOf(outdatedRetryWorkflow("")), false), "the record is gone")
			assert.Empty(t, tracker.notReadySince)
		})
	}
}
