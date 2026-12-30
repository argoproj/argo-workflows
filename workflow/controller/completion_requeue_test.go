package controller

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	syncpkg "github.com/argoproj/pkg/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"github.com/argoproj/argo-workflows/v4/persist/sqldb/mocks"
	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/telemetry"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/hydrator"
)

// TestCompletionRequeueControllerConfiguration checks startup settings and warns
// only when the completion floor exceeds the normal requeue ceiling.
func TestCompletionRequeueControllerConfiguration(t *testing.T) {
	t.Run("invalid floor", func(t *testing.T) {
		t.Setenv("COMPLETED_REQUEUE_TIME_MS", "0")
		t.Setenv("COMPLETED_REQUEUE_DUTY_CYCLE_PERCENT", "")
		controller, err := NewWorkflowController(logging.TestContext(t.Context()), nil, nil, nil, "", "", "", "", "", "", false, false)
		require.ErrorContains(t, err, "COMPLETED_REQUEUE_TIME_MS")
		assert.Nil(t, controller)
	})
	t.Run("invalid target with scheduling disabled", func(t *testing.T) {
		t.Setenv("COMPLETED_REQUEUE_TIME_MS", "")
		t.Setenv("COMPLETED_REQUEUE_DUTY_CYCLE_PERCENT", "101")
		controller, err := NewWorkflowController(logging.TestContext(t.Context()), nil, nil, nil, "", "", "", "", "", "", false, false)
		require.ErrorContains(t, err, "COMPLETED_REQUEUE_DUTY_CYCLE_PERCENT")
		assert.Nil(t, controller)
	})
	for _, tt := range []struct {
		name        string
		floor       string
		percent     string
		wantFloor   *time.Duration
		wantPercent int
		wantWarning bool
	}{
		{"defaults", "", "", nil, 20, false},
		{"configured", "250", "25", new(250 * time.Millisecond), 25, false},
		{"no extra gap", "1", "100", new(time.Millisecond), 100, false},
		{"floor equals ceiling", "10000", "20", new(10 * time.Second), 20, false},
		{"floor exceeds ceiling", "20000", "20", new(20 * time.Second), 20, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("COMPLETED_REQUEUE_TIME_MS", tt.floor)
			t.Setenv("COMPLETED_REQUEUE_DUTY_CYCLE_PERCENT", tt.percent)
			t.Setenv("MEMO_CACHE_GC_PERIOD_SECONDS", "2")
			t.Setenv(common.EnvVarDefaultRequeueTime, "10s")
			hook := logging.NewTestHook()
			ctx, cancel := context.WithCancel(logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Info, logging.Text, hook)))
			defer cancel()
			kube := fake.NewClientset(&apiv1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Name: "workflow-controller-configmap", Namespace: "default",
			}})
			controller, err := NewWorkflowController(ctx, &rest.Config{Host: "https://localhost"}, kube, fakewfclientset.NewClientset(),
				"default", "default", "argoexec:test", "", "text", "workflow-controller-configmap", false, false)
			require.NoError(t, err)
			defer controller.wfQueue.ShutDown()
			defer shutdownController(ctx, t, controller)
			assert.Equal(t, tt.wantFloor, controller.minCompletionRequeueDelay)
			assert.Equal(t, tt.wantPercent, controller.completionDutyCyclePercent)
			assert.Equal(t, 2*time.Second, controller.memoCacheGCPeriod)
			warnings := 0
			for _, entry := range hook.AllEntries() {
				if entry.Msg == "COMPLETED_REQUEUE_TIME_MS exceeds DEFAULT_REQUEUE_TIME; the completion delay is capped at DEFAULT_REQUEUE_TIME" {
					warnings++
					assert.Equal(t, logging.Warn, entry.Level)
				}
			}
			if tt.wantWarning {
				assert.Equal(t, 1, warnings)
			} else {
				assert.Zero(t, warnings)
			}
		})
	}
}

// TestCompletionRequeueDelay covers duty-cycle bounds, elapsed idle time, overflow
// safety, and the floor used without timing.
func TestCompletionRequeueDelay(t *testing.T) {
	now := time.Now()
	for _, tt := range []struct {
		name     string
		duration time.Duration
		elapsed  time.Duration
		percent  int
		floor    time.Duration
		ceiling  time.Duration
		want     time.Duration
	}{
		{"cheap", time.Millisecond, 0, 20, time.Second, 10 * time.Second, time.Second},
		{"proportional", time.Second, 0, 20, time.Millisecond, 10 * time.Second, 4 * time.Second},
		{"elapsed gap", time.Second, time.Second, 20, time.Millisecond, 10 * time.Second, 3 * time.Second},
		{"elapsed beyond gap", time.Second, 10 * time.Second, 20, time.Millisecond, 10 * time.Second, time.Millisecond},
		{"ceiling", 30 * time.Second, 0, 20, time.Millisecond, 10 * time.Second, 10 * time.Second},
		{"100 percent", 30 * time.Second, 0, 100, time.Millisecond, 10 * time.Second, time.Millisecond},
		{"1 percent", time.Second, 0, 1, time.Millisecond, 100 * time.Second, 99 * time.Second},
		{"floor capped", time.Millisecond, 0, 20, 20 * time.Second, 10 * time.Second, 10 * time.Second},
		{"overflow safe", time.Duration(math.MaxInt64), 0, 1, time.Millisecond, 10 * time.Second, 10 * time.Second},
		{"maximum ceiling", time.Duration(math.MaxInt64), 0, 1, time.Millisecond, time.Duration(math.MaxInt64), time.Duration(math.MaxInt64)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			controller := &WorkflowController{
				minCompletionRequeueDelay:  &tt.floor,
				requeueTime:                tt.ceiling,
				completionDutyCyclePercent: tt.percent,
			}
			timing := workflowReconcileTiming{duration: tt.duration, lastEnd: now.Add(-tt.elapsed)}
			assert.Equal(t, tt.want, controller.completionRequeueDelay(timing, now))
			assert.Equal(t, min(tt.floor, tt.ceiling), controller.completionRequeueDelay(workflowReconcileTiming{}, now), "without timing")
		})
	}
}

// reconcileTimingFor reads a workflow's timing record under its lock.
func (wfc *WorkflowController) reconcileTimingFor(uid types.UID) workflowReconcileTiming {
	wfc.lastWrittenVersions.mutex.RLock()
	defer wfc.lastWrittenVersions.mutex.RUnlock()
	return wfc.reconcileTimings[uid]
}

// shutdownController stops the archive queue and telemetry of a test controller.
func shutdownController(ctx context.Context, t *testing.T, controller *WorkflowController) {
	t.Helper()
	assert.NoError(t, controller.ShutdownTracing(ctx))
	assert.NoError(t, controller.ShutdownMetrics(ctx))
	controller.wfArchiveQueue.ShutDown()
}

// simulateReconcile makes the calls processNextItem makes around a reconcile that
// does what during does.
func simulateReconcile(ctx context.Context, controller *WorkflowController, key string, wf *wfv1.Workflow, during func()) {
	controller.beginWorkflowReconcile(wf.UID)
	start := time.Now()
	during()
	controller.recordWorkflowReconcile(ctx, wf, start, time.Now())
	controller.endWorkflowReconcile(ctx, key, wf.UID)
}

// TestCompletionRequeueJoins checks, on a real workqueue, that only the first
// completion since a workflow's last reconcile started is paced, that one arriving
// during a reconcile is paced when it ends, and that the others enqueue and record
// nothing. Before the first reconcile there is no record to join, so each completion
// makes its own request.
func TestCompletionRequeueJoins(t *testing.T) {
	const key = "default/wf"
	wf := &wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{UID: "uid"}}
	assertRunsAfter := func(t *testing.T, controller *WorkflowController, want time.Duration) {
		t.Helper()
		assertReadyAfter(t, controller.wfQueue, want)
		controller.wfQueue.Get()
	}
	for _, tt := range []struct {
		name     string
		requests uint64 // paced requests, each recorded once in the delay histogram
		run      func(ctx context.Context, t *testing.T, controller *WorkflowController, complete func())
	}{
		{"between reconciles", 1, func(ctx context.Context, t *testing.T, controller *WorkflowController, complete func()) {
			simulateReconcile(ctx, controller, key, wf, func() { time.Sleep(time.Second) })
			complete()
			time.Sleep(time.Second)
			complete()
			assertRunsAfter(t, controller, 3*time.Second)
		}},
		{"during a long reconcile", 1, func(ctx context.Context, t *testing.T, controller *WorkflowController, complete func()) {
			// The gap is capped at 10s after the end. An entry timed from either
			// completion would be ready sooner.
			simulateReconcile(ctx, controller, key, wf, func() { time.Sleep(8 * time.Second) })
			simulateReconcile(ctx, controller, key, wf, func() {
				complete()
				time.Sleep(4 * time.Second)
				complete()
				time.Sleep(4 * time.Second)
			})
			assertRunsAfter(t, controller, 10*time.Second)
		}},
		{"during the first reconcile", 1, func(ctx context.Context, t *testing.T, controller *WorkflowController, complete func()) {
			simulateReconcile(ctx, controller, key, wf, func() {
				complete()
				time.Sleep(2 * time.Second)
			})
			assertRunsAfter(t, controller, 8*time.Second)
		}},
		{"served by the reconcile that starts next", 1, func(ctx context.Context, t *testing.T, controller *WorkflowController, complete func()) {
			simulateReconcile(ctx, controller, key, wf, func() { time.Sleep(time.Second) })
			complete()
			assertRunsAfter(t, controller, 4*time.Second)
			// Dequeued, but not yet marked running.
			complete()
			simulateReconcile(ctx, controller, key, wf, func() { time.Sleep(time.Second) })
			controller.wfQueue.Done(key)
			time.Sleep(time.Minute)
			synctest.Wait()
			assert.Zero(t, controller.wfQueue.Len(), "both were served")
		}},
		{"during a skipped reconcile", 1, func(ctx context.Context, t *testing.T, controller *WorkflowController, complete func()) {
			simulateReconcile(ctx, controller, key, wf, func() { time.Sleep(time.Second) })
			time.Sleep(2 * time.Second)
			// Returning before operate() records nothing, so the gap still counts
			// from the last reconcile.
			controller.beginWorkflowReconcile(wf.UID)
			complete()
			controller.endWorkflowReconcile(ctx, key, wf.UID)
			assertRunsAfter(t, controller, 2*time.Second)
		}},
		{"during a skipped first reconcile", 1, func(ctx context.Context, t *testing.T, controller *WorkflowController, complete func()) {
			controller.beginWorkflowReconcile(wf.UID)
			complete()
			controller.endWorkflowReconcile(ctx, key, wf.UID)
			assert.Empty(t, controller.reconcileTimings, "a workflow with no measurement leaves no record")
			assertRunsAfter(t, controller, time.Second)
		}},
		{"before the first reconcile", 2, func(_ context.Context, t *testing.T, controller *WorkflowController, complete func()) {
			complete()
			time.Sleep(500 * time.Millisecond)
			complete()
			assert.Empty(t, controller.reconcileTimings, "a completion creates no record")
			assertRunsAfter(t, controller, 500*time.Millisecond)
		}},
		{"due during a reconcile started by another event", 1, func(ctx context.Context, t *testing.T, controller *WorkflowController, complete func()) {
			// The documented limit: the waiting requeue cannot be moved, so the next
			// reconcile follows without a gap, even though this one is shorter than the
			// 4s delay that was requested.
			simulateReconcile(ctx, controller, key, wf, func() { time.Sleep(time.Second) })
			complete()
			time.Sleep(3 * time.Second)
			controller.wfQueue.Add(key) // for example the throttler admitting the workflow
			controller.wfQueue.Get()
			simulateReconcile(ctx, controller, key, wf, func() { time.Sleep(2 * time.Second) })
			synctest.Wait()
			require.Zero(t, controller.wfQueue.Len(), "the key is still being processed")
			controller.wfQueue.Done(key)
			assert.Equal(t, 1, controller.wfQueue.Len(), "ready again as soon as the reconcile ends")
		}},
		{"merged into an earlier event", 2, func(ctx context.Context, t *testing.T, controller *WorkflowController, complete func()) {
			// A reconcile started by any event serves the outstanding request, not only
			// one started by the paced requeue, so the next completion makes its own.
			controller.wfQueue.AddRateLimited(key) // for example a pod start; ready at 10s
			time.Sleep(7 * time.Second)
			simulateReconcile(ctx, controller, key, wf, func() { time.Sleep(time.Second) }) // ends at 8s
			complete()
			assertRunsAfter(t, controller, 2*time.Second)                                   // wanted 12s
			simulateReconcile(ctx, controller, key, wf, func() { time.Sleep(time.Second) }) // ends at 11s
			controller.wfQueue.Done(key)
			time.Sleep(2 * time.Second)
			complete()
			assertRunsAfter(t, controller, 2*time.Second)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := logging.TestContext(t.Context())
				controller, exporter := newCompletionDelayController(t, 10*time.Second, new(time.Second))
				tt.run(ctx, t, controller, func() {
					controller.enqueueAfterCompletionDelay(ctx, key, wf.UID, requeueTriggerCompletion)
				})
				assertCompletionDelaysRecorded(t, exporter, requeueTriggerCompletion, tt.requests)
			})
		})
	}
}

// TestWorkflowReconcileTiming checks duration smoothing, utilization sampling,
// and immediate timing cleanup when a workflow completes.
func TestWorkflowReconcileTiming(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	controller, exporter := newCompletionDelayController(t, 10*time.Second, new(time.Millisecond))
	wf := &wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{UID: "uid"}}
	start := time.Now()
	controller.beginWorkflowReconcile(wf.UID)
	controller.recordWorkflowReconcile(ctx, wf, start, start.Add(time.Second))
	assert.Equal(t, time.Second, controller.reconcileTimings[wf.UID].duration, "first sample seeds EWMA")
	attrs := attribute.NewSet()
	_, err := exporter.GetFloat64HistogramData(ctx, telemetry.InstrumentWorkflowReconcileUtilization.Name(), &attrs)
	require.Error(t, err, "first reconcile has no utilization interval")

	controller.recordWorkflowReconcile(ctx, wf, start.Add(5*time.Second), start.Add(8*time.Second))
	assert.Equal(t, 1400*time.Millisecond, controller.reconcileTimings[wf.UID].duration, "20%% new sample + 80%% prior EWMA")
	assert.Equal(t, start.Add(8*time.Second), controller.reconcileTimings[wf.UID].lastEnd)
	data, err := exporter.GetFloat64HistogramData(ctx, telemetry.InstrumentWorkflowReconcileUtilization.Name(), &attrs)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), data.Count)
	assert.InDelta(t, 3.0/7, data.Sum, 0.000001)
	assert.Equal(t, 0, data.Attributes.Len(), "do not create a metric series per workflow")

	wf.Labels = map[string]string{common.LabelKeyCompleted: "true"}
	controller.recordWorkflowReconcile(ctx, wf, start.Add(9*time.Second), start.Add(10*time.Second))
	controller.endWorkflowReconcile(ctx, "default/wf", wf.UID)
	assert.Empty(t, controller.reconcileTimings, "completion clears timing immediately")
}

// TestWorkflowReconcileTimingWithoutBegin checks that recording a reconcile works
// before any beginWorkflowReconcile has allocated the timing records.
func TestWorkflowReconcileTimingWithoutBegin(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	controller, _ := newCompletionDelayController(t, 10*time.Second, new(time.Millisecond))
	require.Nil(t, controller.reconcileTimings)
	wf := &wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{UID: "uid"}}
	start := time.Now()
	controller.recordWorkflowReconcile(ctx, wf, start, start.Add(time.Second))
	assert.Equal(t, workflowReconcileTiming{duration: time.Second, lastEnd: start.Add(time.Second)}, controller.reconcileTimings[wf.UID])
}

// TestWorkflowReconcileTimingDisabled ensures the opt-out path neither allocates
// timing state nor emits utilization metrics or triggers lifecycle cleanup.
func TestWorkflowReconcileTimingDisabled(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	controller, exporter := newCompletionDelayController(t, 10*time.Second, nil)
	wf := &wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{UID: "uid"}}
	start := time.Now()
	controller.recordWorkflowReconcile(ctx, wf, start, start.Add(time.Second))
	controller.recordWorkflowReconcile(ctx, wf, start.Add(5*time.Second), start.Add(6*time.Second))
	controller.beginWorkflowReconcile(wf.UID)
	controller.endWorkflowReconcile(ctx, "default/wf", wf.UID)
	assert.Nil(t, controller.reconcileTimings, "disabled fast path must not allocate timing state")
	assert.True(t, controller.lastWrittenVersions.nextCleanup.IsZero(), "disabled timing must not trigger lifecycle bookkeeping")
	attrs := attribute.NewSet()
	_, err := exporter.GetFloat64HistogramData(ctx, telemetry.InstrumentWorkflowReconcileUtilization.Name(), &attrs)
	require.Error(t, err, "disabled fast path must not emit utilization samples")
}

// TestWorkflowReconcileTimingCleanup verifies writes preserve timing, completion
// prevents its resurrection, and periodic cleanup removes idle records but keeps
// a running workflow's.
func TestWorkflowReconcileTimingCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		controller, _ := newCompletionDelayController(t, 10*time.Second, new(time.Millisecond))
		controller.lastWrittenVersions.versions = make(map[types.UID]lastWrittenVersion)
		wf := &wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{UID: "uid", ResourceVersion: "1"}}
		ctx := logging.TestContext(t.Context())
		record := func() { simulateReconcile(ctx, controller, "default/wf", wf, func() { time.Sleep(time.Second) }) }
		record()
		controller.recordWorkflowWrite(wf)
		assert.Equal(t, time.Second, controller.reconcileTimings[wf.UID].duration, "persisting a workflow must preserve timing")
		controller.recordWorkflowCompleted(wf)
		assert.Empty(t, controller.reconcileTimings)
		record()
		assert.Empty(t, controller.reconcileTimings, "a reconcile finishing after deletion must not resurrect timing")

		wf.UID = "replacement-uid"
		record()
		assert.Len(t, controller.reconcileTimings, 1)
		time.Sleep(2*workflowResyncPeriod + time.Nanosecond)
		wf.UID = "active-uid"
		record()
		assert.NotContains(t, controller.reconcileTimings, types.UID("replacement-uid"), "sweep idle stragglers")
		assert.Contains(t, controller.reconcileTimings, wf.UID)

		// The sweep runs inside a reconcile that starts long after the last one, and
		// must not drop the completion that arrived during it.
		time.Sleep(2*workflowResyncPeriod + time.Nanosecond)
		simulateReconcile(ctx, controller, "default/wf", wf, func() {
			controller.enqueueAfterCompletionDelay(ctx, "default/wf", wf.UID, requeueTriggerCompletion)
			time.Sleep(time.Second)
		})
		assertReadyAfter(t, controller.wfQueue, 4*time.Second)
	})
}

// TestWorkflowReconcileTimingConcurrent exercises every timing writer and
// completion cleanup concurrently, for a workflow that completes during its
// reconcile and one that keeps running, to expose races and resurrected records.
func TestWorkflowReconcileTimingConcurrent(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	controller, _ := newCompletionDelayController(t, 10*time.Second, new(time.Millisecond))
	controller.lastWrittenVersions.versions = make(map[types.UID]lastWrittenVersion)
	completed := &wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{UID: "completed-uid", ResourceVersion: "1"}}
	active := &wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{UID: "active-uid", ResourceVersion: "1"}}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			for range 100 {
				for _, wf := range []*wfv1.Workflow{completed, active} {
					now := time.Now()
					controller.beginWorkflowReconcile(wf.UID)
					controller.enqueueAfterCompletionDelay(ctx, "default/wf", wf.UID, requeueTriggerCompletion)
					controller.recordWorkflowReconcile(ctx, wf, now.Add(-time.Millisecond), now)
					if wf == completed {
						controller.recordWorkflowCompleted(wf)
					}
					controller.endWorkflowReconcile(ctx, "default/wf", wf.UID)
				}
			}
		})
	}
	wg.Wait()
	assert.NotContains(t, controller.reconcileTimings, completed.UID)
	assert.Contains(t, controller.reconcileTimings, active.UID)
	assert.False(t, controller.reconcileTimings[active.UID].running)
}

// TestTaskSetCompletionDutyCycle checks queue deadlines and metric sampling for
// completion and routine events, including disabled timing and owner lookup.
func TestTaskSetCompletionDutyCycle(t *testing.T) {
	for _, tt := range []struct {
		name       string
		floor      *time.Duration
		owner      types.UID
		kind       string
		apiVersion string
		phase      wfv1.NodePhase
		want       time.Duration
	}{
		{"completion", new(time.Millisecond), "uid", workflow.WorkflowKind, workflow.APIVersion, wfv1.NodeSucceeded, 3 * time.Second},
		{"routine", new(time.Millisecond), "uid", workflow.WorkflowKind, workflow.APIVersion, wfv1.NodeRunning, 10 * time.Second},
		{"disabled", nil, "uid", workflow.WorkflowKind, workflow.APIVersion, wfv1.NodeSucceeded, 10 * time.Second},
		{"unknown owner", new(time.Millisecond), "new-uid", workflow.WorkflowKind, workflow.APIVersion, wfv1.NodeSucceeded, time.Millisecond},
		{"missing owner API version", new(time.Millisecond), "uid", workflow.WorkflowKind, "", wfv1.NodeSucceeded, 3 * time.Second},
		{"different owner API version", new(time.Millisecond), "uid", workflow.WorkflowKind, "argoproj.io/v1", wfv1.NodeSucceeded, 3 * time.Second},
		{"different owner kind", new(time.Millisecond), "uid", "WorkflowTemplate", workflow.APIVersion, wfv1.NodeSucceeded, time.Millisecond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := logging.TestContext(t.Context())
				controller, exporter := newCompletionDelayController(t, 10*time.Second, tt.floor)
				controller.reconcileTimings = map[types.UID]workflowReconcileTiming{
					"uid": {duration: time.Second, lastEnd: time.Now().Add(-time.Second)},
				}
				current := completionDelayTaskSet(tt.phase)
				current.OwnerReferences = []metav1.OwnerReference{{APIVersion: tt.apiVersion, Kind: tt.kind, Name: current.Name, UID: tt.owner}}
				controller.onWorkflowTaskSetUpdate(ctx, completionDelayTaskSet(), current)
				assertEnqueuedAfter(t, controller, exporter, tt.want, tt.floor != nil && tt.phase == wfv1.NodeSucceeded)
			})
		})
	}
}

// A timed lock avoids synctest's non-durable sync.Mutex waits while exercising
// the same lock acquisition boundary in processNextItem.
type delayedWorkflowKeyLock struct {
	syncpkg.KeyLock
}

// Lock simulates contention with a synctest-compatible delay before acquisition.
func (l delayedWorkflowKeyLock) Lock(key string) {
	time.Sleep(5 * time.Second)
	l.KeyLock.Lock(key)
}

// TestWorkflowReconcileTimingIncludesHydration verifies duty-cycle timing includes
// hydration but not lock contention, without changing the operation-duration metric.
func TestWorkflowReconcileTimingIncludesHydration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		wf := wfv1.MustUnmarshalWorkflow(`
metadata:
  name: timing
  namespace: default
  uid: timing-uid
spec:
  entrypoint: main
  templates:
    - name: main
      suspend: {}
status:
  offloadNodeStatusVersion: offloaded-version
`)
		repo := &mocks.OffloadNodeStatusRepo{}
		repo.On("Get", string(wf.UID), "offloaded-version").Run(func(mock.Arguments) {
			time.Sleep(2 * time.Second)
		}).Return(wfv1.Nodes{}, nil).Once()
		cancel, controller := newController(ctx, wf, func(controller *WorkflowController) {
			controller.minCompletionRequeueDelay = new(time.Millisecond)
			controller.hydrator = hydrator.New(repo)
		})
		defer cancel()
		defer shutdownController(ctx, t, controller)
		controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
			time.Sleep(time.Second)
			return false, nil, nil
		})
		controller.workflowKeyLock = delayedWorkflowKeyLock{controller.workflowKeyLock}
		require.True(t, controller.processNextItem(ctx))
		timing := controller.reconcileTimingFor(wf.UID)
		assert.Equal(t, 3*time.Second, timing.duration, "two-second hydration plus one-second operate(), excluding the five-second lock wait")
		assert.Equal(t, time.Now(), timing.lastEnd)
		assert.Equal(t, 10*time.Second, controller.completionRequeueDelay(timing, time.Now()), "hydration increases the gap to the requeue ceiling")
		attrs := attribute.NewSet()
		operation, err := testExporter.GetFloat64HistogramData(ctx, telemetry.InstrumentOperationDurationSeconds.Name(), &attrs)
		require.NoError(t, err)
		assert.Equal(t, uint64(1), operation.Count)
		assert.InDelta(t, 1.0, operation.Sum, 0.000001, "operation_duration_seconds still measures only operate()")
		repo.AssertExpectations(t)
	})
}

// TestProcessNextItemMarksReconcile checks that processNextItem consumes a due
// completion requeue on dequeue and marks the workflow running until it returns,
// including when it returns before operate() because the workflow is postponed. A completion that arrives while it runs is
// requeued from the end of the reconcile, or, if postponed, of the previous one.
func TestProcessNextItemMarksReconcile(t *testing.T) {
	for _, postponed := range []bool{false, true} {
		t.Run(fmt.Sprintf("postponed=%v", postponed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := logging.TestContext(t.Context())
				wf := wfv1.MustUnmarshalWorkflow(`
metadata:
  name: marks
  namespace: default
  uid: marks-uid
spec:
  entrypoint: main
  templates:
    - name: main
      suspend: {}
`)
				cancel, controller := newController(ctx, wf, func(controller *WorkflowController) {
					controller.minCompletionRequeueDelay = new(time.Millisecond)
					controller.reconcileTimings = map[types.UID]workflowReconcileTiming{
						wf.UID: {duration: time.Second, lastEnd: time.Now().Add(-time.Minute), requeueTrigger: requeueTriggerCompletion},
					}
				})
				defer cancel()
				defer shutdownController(ctx, t, controller)
				if postponed {
					// Another workflow holds the only slot, so this one is postponed
					// and processNextItem returns without reaching operate().
					controller.Config.Parallelism = 1
					controller.throttler = controller.newThrottler()
					controller.throttler.Add("default/other", 0, time.Now())
					require.True(t, controller.throttler.Admit("default/other"))
				}
				var during workflowReconcileTiming
				controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
					during = controller.reconcileTimingFor(wf.UID)
					controller.enqueueNodeCompletion(ctx, "default/marks", []metav1.OwnerReference{{Kind: workflow.WorkflowKind, Name: wf.Name, UID: wf.UID}})
					time.Sleep(2 * time.Second)
					return false, nil, nil
				})
				require.True(t, controller.processNextItem(ctx))
				assert.True(t, during.running, "the reconcile runs with the workflow marked running")
				assert.Empty(t, during.requeueTrigger, "the dequeue served the requested requeue")
				assert.False(t, controller.reconcileTimingFor(wf.UID).running, "not marked running after the reconcile")
				want := 4800 * time.Millisecond // four times the smoothed duration, 1s + (2s-1s)/5
				if postponed {
					want = time.Millisecond
					// Drop the enqueue from admitting the other workflow.
					other, _ := controller.wfQueue.Get()
					require.Equal(t, "default/other", other)
					controller.wfQueue.Done(other)
				}
				assertCompletionDelayRecorded(t, testExporter, requeueTriggerCompletion, want)
				assertReadyAfter(t, controller.wfQueue, want)
				key, _ := controller.wfQueue.Get()
				assert.Equal(t, "default/marks", key)
			})
		})
	}
}

// TestCompletionDuringFailedFinalWrite checks that a completion arriving during the
// reconcile that completes a workflow still requeues it if the write fails, since
// the workflow is then completed in memory only.
func TestCompletionDuringFailedFinalWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		wf := wfv1.MustUnmarshalWorkflow(`
metadata:
  name: final
  namespace: default
  uid: final-uid
spec:
  entrypoint: main
  templates:
    - name: main
      steps:
        - - name: skipped
            template: pause
            when: "false"
    - name: pause
      suspend: {}
`)
		cancel, controller := newController(ctx, wf, func(controller *WorkflowController) {
			controller.minCompletionRequeueDelay = new(time.Second)
		})
		defer cancel()
		defer shutdownController(ctx, t, controller)
		var completed bool
		controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(action k8stesting.Action) (bool, runtime.Object, error) {
			completed = !reconciliationNeeded(action.(k8stesting.UpdateAction).GetObject().(*wfv1.Workflow))
			controller.enqueueNodeCompletion(ctx, "default/final", []metav1.OwnerReference{{Kind: workflow.WorkflowKind, Name: wf.Name, UID: wf.UID}})
			return true, nil, errors.New("connection reset")
		})
		require.True(t, controller.processNextItem(ctx))
		require.True(t, completed, "the failed write completes the workflow")
		assert.Empty(t, controller.reconcileTimings, "a completed workflow leaves no record")
		assertReadyAfter(t, controller.wfQueue, time.Second)
	})
}

// TestCompletionRequeueDutyCycleUnderSteadyCompletions drives a real workqueue
// with a completion every 10ms, the way a large fan-out does. At a 20% duty cycle
// the workflow should hold one worker about 20% of the time, or more when the gap
// needed for that exceeds the 10s requeue time. Reconciles longer than the requeue
// time and duty cycles above 50% are left out: there, one requeue that becomes due
// during a reconcile can keep the workflow's reconciles running back to back. With a
// busy worker another workflow is always queued, so this one's requeues wait for the
// worker while completions keep arriving.
func TestCompletionRequeueDutyCycleUnderSteadyCompletions(t *testing.T) {
	for _, tt := range []struct {
		name      string
		reconcile time.Duration
		other     time.Duration // reconcile time of a workflow that is always queued, or zero
		want      float64
	}{
		{"dedicated worker", time.Second, 0, 0.2},
		{"busy worker", time.Second, 700 * time.Millisecond, 0.2},
		{"gap capped", 4 * time.Second, 0, 4. / 14},
		{"gap capped, busy worker", 4 * time.Second, 700 * time.Millisecond, 4. / 14},
		{"reconcile close to the requeue time", 8 * time.Second, 0, 8. / 18},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := logging.TestContext(t.Context())
				controller, _ := newCompletionDelayController(t, 10*time.Second, new(time.Second))
				wf := &wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{Name: "fan-out", Namespace: "default", UID: "fan-out-uid"}}
				const (
					key      = "default/fan-out"
					otherKey = "default/other"
					window   = 600 * time.Second
				)
				var busy time.Duration
				var worker sync.WaitGroup
				worker.Go(func() {
					for {
						k, quit := controller.wfQueue.Get()
						if quit {
							return
						}
						if k == otherKey {
							time.Sleep(tt.other)
						} else {
							simulateReconcile(ctx, controller, key, wf, func() { time.Sleep(tt.reconcile) })
							busy += tt.reconcile
						}
						controller.wfQueue.Done(k)
					}
				})
				for stop := time.Now().Add(window); time.Now().Before(stop); time.Sleep(10 * time.Millisecond) {
					controller.enqueueAfterCompletionDelay(ctx, key, wf.UID, requeueTriggerCompletion)
					if tt.other > 0 {
						controller.wfQueue.Add(otherKey)
					}
				}
				controller.wfQueue.ShutDown()
				worker.Wait()
				// Events and the worker share instants, and their order varies (more
				// under -race), which can add a few reconciles.
				assert.InDelta(t, tt.want, float64(busy)/float64(window), 0.04, "worker share")
			})
		})
	}
}
