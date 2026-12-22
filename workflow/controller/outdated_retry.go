package controller

import (
	"context"
	"fmt"
	gosync "sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/resourceversion"
)

// outdatedRetries remembers the wfQueue keys ("namespace/name") whose reconcile
// was skipped because the workflow informer had not yet seen the controller's
// last write, so that once it catches up they run again after the workflow's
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

// actorsCopyOutdated reports whether wf, the informer's copy of a workflow
// with actors, is outdated when isOutdated cannot tell: this controller knows no
// version of the workflow, as after it started to lead, or the versions cannot
// be compared. It then reads the latest version from the API server, and
// records it, so that this is done once per workflow where versions can be
// compared. The actors an outdated copy records may since have been deleted, or
// be in use by a later step, and operating on it would create them again or
// suspend them. An outdated copy from before the workflow's first actor has no
// actors finalizer, so is not found here: it starts no actor, and what its
// operation writes is refused (mergeLosesActors).
func (wfc *WorkflowController) actorsCopyOutdated(ctx context.Context, wf metav1.Object) (bool, error) {
	if !hasActorsFinalizer(wf) {
		return false, nil
	}
	wfc.lastWrittenVersions.mutex.RLock()
	last, known := wfc.lastWrittenVersions.versions[wf.GetUID()]
	wfc.lastWrittenVersions.mutex.RUnlock()
	if known {
		if _, err := resourceversion.CompareResourceVersion(wf.GetResourceVersion(), last.resourceVersion); err == nil {
			return false, nil
		}
	}
	latest, err := wfc.wfclientset.ArgoprojV1alpha1().Workflows(wf.GetNamespace()).Get(ctx, wf.GetName(), metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	if latest.UID != wf.GetUID() {
		return false, fmt.Errorf("workflow has been recreated (%s -> %s)", wf.GetUID(), latest.UID)
	}
	wfc.lastWrittenVersions.mutex.Lock()
	defer wfc.lastWrittenVersions.mutex.Unlock()
	// The informer may have reported the workflow completed or deleted
	// meanwhile.
	if _, known := wfc.lastWrittenVersions.versions[latest.UID]; !known {
		wfc.lastWrittenVersions.versions[latest.UID] = lastWrittenVersion{resourceVersion: latest.ResourceVersion, actors: hasActorsFinalizer(latest)}
	}
	return latest.ResourceVersion != wf.GetResourceVersion(), nil
}

// retryOutdatedActors queues a key skipped as outdated again soon if the
// version the controller last wrote has actors: an actor step takes several
// reconciles, each of which needs what the one before it wrote. It does not
// depend on COMPLETED_REQUEUE_TIME_MS.
func (wfc *WorkflowController) retryOutdatedActors(key string, uid types.UID) {
	wfc.lastWrittenVersions.mutex.RLock()
	hasActors := wfc.lastWrittenVersions.versions[uid].actors
	wfc.lastWrittenVersions.mutex.RUnlock()
	if hasActors {
		wfc.wfQueue.AddAfter(key, wfc.shortActorRequeueDelay())
	}
}

// retryOutdated re-enqueues a key after the workflow's duty-cycled completion
// delay if the key was skipped as outdated and wf is no longer outdated. Returns
// true if it re-enqueued the key. It checks the mark before isOutdated, so
// informer updates for unmarked keys do not compare resource versions. The retry
// replaces the rate-limited one queued at the skip, because the queue keeps the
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

// enqueueWorkflowUpdate enqueues a workflow the informer has just updated,
// retrying a skipped reconcile if there is one and rate-limited otherwise.
func (wfc *WorkflowController) enqueueWorkflowUpdate(ctx context.Context, key string, wf metav1.Object) {
	if !wfc.retryOutdated(ctx, key, wf) {
		wfc.wfQueue.AddRateLimited(key)
	}
}
