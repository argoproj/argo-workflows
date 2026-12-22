package controller

import (
	"context"
	gosync "sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// outdatedRetries remembers the wfQueue keys ("namespace/name") whose reconcile
// was skipped because an informer, for workflows or for pods, had not yet seen
// the controller's own writes, so that once it catches up, on an event of the
// workflow or of one of its pods, they run again after the workflow's
// duty-cycled completion delay instead of after DEFAULT_REQUEUE_TIME. The next
// dequeue of a key clears its record, so a record does not outlive a deleted
// workflow. Keys are only marked with COMPLETED_REQUEUE_TIME_MS set, so with it
// unset the set stays empty.
type outdatedRetries struct {
	mutex   gosync.Mutex
	skipped map[string]bool
}

func (c *outdatedRetries) markSkipped(key string) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.skipped == nil {
		c.skipped = map[string]bool{}
	}
	c.skipped[key] = true
}

// isSkipped reports whether a key is marked, without clearing it.
func (c *outdatedRetries) isSkipped(key string) bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.skipped[key]
}

// clearSkipped unmarks a key and reports whether it was marked, so that only one
// caller re-enqueues it.
func (c *outdatedRetries) clearSkipped(key string) bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	marked := c.skipped[key]
	delete(c.skipped, key)
	return marked
}

// skipOutdated marks a key as skipped as outdated, then retries it in case the
// informer update arrived while the worker was checking. It does nothing with
// COMPLETED_REQUEUE_TIME_MS unset.
func (wfc *WorkflowController) skipOutdated(ctx context.Context, key string) {
	if wfc.minCompletionRequeueDelay == nil {
		return
	}
	wfc.outdatedRetries.markSkipped(key)
	obj, ok := wfc.getWorkflowByKey(ctx, key)
	if !ok {
		return
	}
	if wf, ok := obj.(metav1.Object); ok {
		wfc.retryOutdated(ctx, key, wf)
	}
}

// retryOutdated re-enqueues a key after the workflow's duty-cycled completion
// delay if the key was skipped as outdated and wf is no longer outdated. Returns
// true if it re-enqueued the key. It checks the mark before checking the copy,
// so informer updates for unmarked keys do not compare resource versions. The
// retry replaces the rate-limited one queued at the skip, because the queue
// keeps the earlier of the two times for a key.
//
// wf was read before the check starts here, and from the workflow informer's
// update handler it may be older than the informer's store. With
// ConsistencyStore that does not matter: its answer is about the store now, and
// the retried reconcile reads the workflow again.
func (wfc *WorkflowController) retryOutdated(ctx context.Context, key string, wf metav1.Object) bool {
	if !wfc.outdatedRetries.isSkipped(key) {
		return false
	}
	behind := wfc.writeTracker.beginReconcile(ctx, key)
	if outdated, _ := wfc.checkOutdated(ctx, wf, behind); outdated {
		return false
	}
	if !wfc.outdatedRetries.clearSkipped(key) {
		return false
	}
	wfc.enqueueAfterCompletionDelay(ctx, key, wf.GetUID(), requeueTriggerOutdatedRetry)
	return true
}

// enqueueWorkflowUpdate enqueues a workflow the informer has just updated,
// retrying a skipped reconcile if there is one and rate-limited otherwise.
func (wfc *WorkflowController) enqueueWorkflowUpdate(ctx context.Context, key string, wf metav1.Object) {
	if !wfc.retryOutdated(ctx, key, wf) {
		wfc.wfQueue.AddRateLimited(key)
	}
}
