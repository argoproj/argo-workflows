package controller

import (
	"context"
	gosync "sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// outdatedRetries remembers the wfQueue keys ("namespace/name") whose reconcile
// was skipped because the workflow informer had not yet seen the controller's
// last write, so that once it catches up they request a reconcile through
// enqueueAfterCompletionDelay instead of waiting for DEFAULT_REQUEUE_TIME. The next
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
// caller requests its retry.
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

// retryOutdated requests a reconcile through enqueueAfterCompletionDelay if the
// key was skipped as outdated and wf is no longer outdated. Returns true if it
// requested one. It checks the mark before isOutdated, so informer updates for
// unmarked keys do not compare resource versions. The rate-limited retry queued at
// the skip still runs the key if it comes first, because the queue keeps the
// earlier of the two times for a key.
func (wfc *WorkflowController) retryOutdated(ctx context.Context, key string, wf metav1.Object) bool {
	if !wfc.outdatedRetries.isSkipped(key) {
		return false
	}
	if outdated, _ := wfc.isOutdated(ctx, wf); outdated {
		return false
	}
	if !wfc.outdatedRetries.clearSkipped(key) {
		return false
	}
	wfc.enqueueAfterCompletionDelay(ctx, key, wf.GetUID(), requeueTriggerOutdatedRetry)
	return true
}

// enqueueWorkflowUpdate handles a workflow the informer has just updated: it
// requests the retry of a skipped reconcile if there is one, and otherwise enqueues
// the key rate-limited.
func (wfc *WorkflowController) enqueueWorkflowUpdate(ctx context.Context, key string, wf metav1.Object) {
	if !wfc.retryOutdated(ctx, key, wf) {
		wfc.wfQueue.AddRateLimited(key)
	}
}
