package controller

import (
	"context"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

// workflowReconcileTiming tracks a workflow's reconciliation cost and last finish
// time so completion events can leave enough idle time between reconciliations,
// and whether one is running or already requested, so that completions share one
// paced requeue.
type workflowReconcileTiming struct {
	duration time.Duration // Smoothed reconciliation duration, excluding workflow lock wait.
	lastEnd  time.Time     // End of the most recent reconciliation; zero if there is no measurement.
	// running is set from beginWorkflowReconcile until endWorkflowReconcile.
	running bool
	// requeueTrigger is what first requested a requeue since beginWorkflowReconcile,
	// or empty if nothing has. The paced requeue has been handed to the workqueue,
	// or, if requested while running, waits for endWorkflowReconcile.
	requeueTrigger requeueTrigger
}

// beginWorkflowReconcile marks a workflow as running, once processNextItem holds
// its lock and has read it. It clears the requeue requested so far, which this
// dequeue takes over: the reconcile serves it or, if it is skipped as outdated, the
// retry does (see skipOutdated). With COMPLETED_REQUEUE_TIME_MS unset it does
// nothing. Pair it with endWorkflowReconcile.
func (wfc *WorkflowController) beginWorkflowReconcile(uid types.UID) {
	if wfc.minCompletionRequeueDelay == nil {
		return
	}
	wfc.lastWrittenVersions.mutex.Lock()
	defer wfc.lastWrittenVersions.mutex.Unlock()
	if wfc.reconcileTimings == nil {
		wfc.reconcileTimings = make(map[types.UID]workflowReconcileTiming)
	}
	timing := wfc.reconcileTimings[uid]
	timing.running, timing.requeueTrigger = true, ""
	wfc.reconcileTimings[uid] = timing
}

// endWorkflowReconcile clears the running mark however processNextItem returned.
// If a completion or outdated retry arrived meanwhile, it requeues the key after
// the completion delay, which counts from the end of this reconciliation, or from
// the previous one if processNextItem returned before operate(). It drops a record
// that has no measurement, so none is left for a completed or deleted workflow.
func (wfc *WorkflowController) endWorkflowReconcile(ctx context.Context, key string, uid types.UID) {
	if wfc.minCompletionRequeueDelay == nil {
		return
	}
	wfc.lastWrittenVersions.mutex.Lock()
	timing := wfc.reconcileTimings[uid]
	timing.running = false
	if timing.lastEnd.IsZero() {
		delete(wfc.reconcileTimings, uid)
	} else {
		wfc.reconcileTimings[uid] = timing
	}
	wfc.lastWrittenVersions.mutex.Unlock()
	if timing.requeueTrigger != "" {
		wfc.addAfterCompletionDelay(ctx, key, timing, timing.requeueTrigger)
	}
}

// recordWorkflowReconcile records utilization and updates the workflow's smoothed
// reconciliation duration when completion-triggered scheduling is enabled. The
// caller must measure start after acquiring the workflow lock and reading the
// cached workflow, before conversion, copying, hydration and operate(), and call it
// between beginWorkflowReconcile and endWorkflowReconcile. Sharing the lifecycle
// lock prevents finished or deleted workflows from regaining a measurement.
func (wfc *WorkflowController) recordWorkflowReconcile(ctx context.Context, wf *wfv1.Workflow, start, end time.Time) {
	if wfc.minCompletionRequeueDelay == nil {
		return
	}
	wfc.lastWrittenVersions.mutex.Lock()
	defer wfc.lastWrittenVersions.mutex.Unlock()
	wfc.expireCompletedVersions()

	if wfc.reconcileTimings == nil {
		wfc.reconcileTimings = make(map[types.UID]workflowReconcileTiming)
	}
	last := wfc.reconcileTimings[wf.UID]
	duration := end.Sub(start)
	if !last.lastEnd.IsZero() && end.After(last.lastEnd) {
		// The first reconcile has no preceding interval to measure utilisation over.
		wfc.metrics.RecordWorkflowReconcileUtilization(ctx, float64(duration)/float64(end.Sub(last.lastEnd)))
	}
	if !reconciliationNeeded(wf) || !wfc.lastWrittenVersions.versions[wf.UID].completedAt.IsZero() {
		// Drop only the measurement, and leave the record to endWorkflowReconcile. If
		// the write failed, wf is completed in memory but not in the API, and a requeue
		// that arrived meanwhile retries it.
		last.lastEnd = time.Time{}
		wfc.reconcileTimings[wf.UID] = last
		return
	}
	if !last.lastEnd.IsZero() {
		// EWMA with alpha=0.2 dampens single-reconcile cost spikes.
		duration = last.duration + (duration-last.duration)/5
	}
	last.duration, last.lastEnd = duration, end
	wfc.reconcileTimings[wf.UID] = last
}

// completionRequeueDelay returns the remaining wait needed to meet the workflow's
// duty-cycle target, bounded by the completion floor and normal requeue ceiling.
// Missing timing uses the floor; the ceiling wins if it is lower than the floor.
// The caller must have enabled the floor. This is not a hard quota: an earlier
// queued event can still reconcile sooner.
func (wfc *WorkflowController) completionRequeueDelay(last workflowReconcileTiming, now time.Time) time.Duration {
	floor := min(*wfc.minCompletionRequeueDelay, wfc.requeueTime)
	if last.lastEnd.IsZero() {
		return floor
	}
	// Work in floating-point nanoseconds until clamping to avoid overflowing a
	// duration when a costly reconcile is combined with a low duty cycle.
	gap := float64(last.duration) * float64(100-wfc.completionDutyCyclePercent) / float64(wfc.completionDutyCyclePercent)
	delay := gap - float64(now.Sub(last.lastEnd))
	if delay >= float64(wfc.requeueTime) {
		return wfc.requeueTime
	}
	if delay <= float64(floor) {
		return floor
	}
	return time.Duration(delay)
}

// workflowOwnerUID returns the UID of the owning Workflow if key ("namespace/name")
// names it. Argo always sets this owner reference; objects without one (tests, or
// created outside Argo) return "", which has no reconcile timing, so
// enqueueAfterCompletionDelay uses the floor. So does an owner with another name:
// key comes from the workflow label, which template metadata can overwrite, and a
// request recorded for a workflow whose key is not enqueued would never be served.
func workflowOwnerUID(key string, refs []metav1.OwnerReference) types.UID {
	for _, owner := range refs {
		if owner.Kind == workflow.WorkflowKind && strings.HasSuffix(key, "/"+owner.Name) {
			return owner.UID
		}
	}
	return ""
}

// enqueueNodeCompletion enqueues a workflow whose node has just completed. With
// COMPLETED_REQUEUE_TIME_MS unset it behaves like any other event (AddRateLimited);
// otherwise it requests a reconcile after the owning workflow's duty-cycled
// completion delay, or joins one already requested (see enqueueAfterCompletionDelay).
// The workqueue coalesces pending keys and serializes work per key. If the
// informer is still behind the controller's last write, processNextItem skips the
// reconcile and retries it once the informer catches up (see skipOutdated), with
// a rate-limited retry as the fallback.
func (wfc *WorkflowController) enqueueNodeCompletion(ctx context.Context, key string, owners []metav1.OwnerReference) {
	if wfc.minCompletionRequeueDelay == nil {
		wfc.wfQueue.AddRateLimited(key)
		return
	}
	wfc.enqueueAfterCompletionDelay(ctx, key, workflowOwnerUID(key, owners), requeueTriggerCompletion)
}

// requeueTrigger is what requested a paced requeue, and the value of the trigger
// attribute of workflow_completion_requeue_delay.
type requeueTrigger string

const (
	requeueTriggerCompletion    requeueTrigger = "completion"
	requeueTriggerOutdatedRetry requeueTrigger = "outdated_retry"
)

// enqueueAfterCompletionDelay requests a reconcile of a workflow after its
// duty-cycled completion delay. The caller must have enabled the floor. While the
// workflow is running, the request waits for endWorkflowReconcile, which enqueues
// the key. A request made while an earlier one is outstanding joins it: that
// reconcile has yet to start, so it serves both. Neither enqueues the key here: an
// entry timed from now could outlast the reconcile that serves it, and the
// workqueue would keep it over a later one paced from the end of that reconcile. A
// workflow with no measurement that is not running has no record to join, so each
// request enqueues the key after the floor.
func (wfc *WorkflowController) enqueueAfterCompletionDelay(ctx context.Context, key string, uid types.UID, trigger requeueTrigger) {
	wfc.lastWrittenVersions.mutex.Lock()
	last, ok := wfc.reconcileTimings[uid]
	waits := last.running || last.requeueTrigger != ""
	if ok && last.requeueTrigger == "" {
		last.requeueTrigger = trigger
		wfc.reconcileTimings[uid] = last
	}
	wfc.lastWrittenVersions.mutex.Unlock()
	if !waits {
		wfc.addAfterCompletionDelay(ctx, key, last, trigger)
	}
}

// addAfterCompletionDelay enqueues a key after the completion delay for timing and
// records that delay with what triggered it.
func (wfc *WorkflowController) addAfterCompletionDelay(ctx context.Context, key string, timing workflowReconcileTiming, trigger requeueTrigger) {
	delay := wfc.completionRequeueDelay(timing, time.Now())
	wfc.metrics.RecordWorkflowCompletionRequeueDelay(ctx, delay.Seconds(), string(trigger))
	wfc.wfQueue.AddAfter(key, delay)
}
