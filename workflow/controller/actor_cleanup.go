package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/actorcalls"
)

// A workflow with actors carries the workflows.argoproj.io/actors finalizer
// until every actor it is responsible for is deleted, or released under
// actorGC Retain: an actor is not a Kubernetes object, so owner references
// cannot collect it. A completed workflow is normally not reconciled again,
// so the workflow informer treats one that still carries the finalizer as
// needing reconciliation (controller.go), and operate deletes its actors
// right after it resolves the workflow's execution spec, before anything
// else that can return early.
//
// An actor whose step was interrupted is deleted only once its executor has
// reported, or the step's grace period is over, and argo-agent is kept until
// then, so the interrupt reaches the executor. An actor the controller cannot
// delete keeps the finalizer: the runtime is gone, unreachable or refuses.
// A Warning event on the workflow says why, once for each new reason, and the
// controller tries again every actorCleanupRetryInterval. argo-agent is not
// kept for that: once no step's grace period is left, it is deleted. Someone
// who gives up on the actors removes the finalizer by hand.

const (
	// actorCleanupUnavailableInterval is how soon the deletion of a finished
	// workflow's actors is tried again while the runtime is unavailable.
	actorCleanupUnavailableInterval = 30 * time.Second
	// actorCleanupRetryInterval is how soon a cleanup the runtime refuses, or
	// that has no runtime, is tried again.
	actorCleanupRetryInterval = time.Minute
	// actorCleanupRemembered is how long a blocked cleanup's reason is
	// remembered, so an identical Warning event is not sent again.
	actorCleanupRemembered = time.Hour
)

// blockedCleanup is a workflow's cleanup the runtime refused, or that has no
// runtime: why, and when it is tried again.
type blockedCleanup struct {
	reason  string
	retryAt time.Time
}

// finishWorkflowActors deletes every actor the finished or deleted workflow
// is responsible for, then removes its actors finalizer and its argo-agent
// pod. Under actorGC Retain it suspends and releases each keyed actor
// instead: the record says Released, and nothing touches the actor again.
// A crashed actor cannot be suspended, and is released as it is, with
// state Crashed. An actor without a key is always deleted.
func (woc *wfOperationCtx) finishWorkflowActors(ctx context.Context) {
	if !hasActorsFinalizer(woc.wf) || woc.finishWithoutActorsLeft(ctx) {
		return
	}
	if woc.actorCleanupWaits() {
		return
	}
	calls := woc.actorCalls
	if calls == nil {
		woc.actorCleanupBlocked(ctx, "the workflow controller has no actor runtime")
		return
	}
	var blocked []string
	var unavailable error
	pending := false
	for _, name := range woc.undeletedActorNames() {
		rec := &woc.wf.Status.Actors[woc.actorRecordIndex(name)]
		if node, err := woc.wf.Status.Nodes.Get(rec.LastNodeID); err == nil && actorInUse(rec) {
			if wait := woc.actorGraceLeft(node); wait > 0 && !woc.actorSettling(rec, node) {
				woc.requeueAfter(wait)
				pending = true
				continue
			}
			if _, answered := calls.Asked(woc.actorRef(rec), node.ID, actorcalls.SettleOps...); answered && node.Fulfilled() {
				// The call settling the ended step's actor has returned:
				// the record takes what it found first.
				woc.endActorStep(ctx, rec, node, true)
				idx := woc.actorRecordIndex(name)
				if idx < 0 {
					continue
				}
				if rec = &woc.wf.Status.Actors[idx]; rec.State == wfv1.ActorDeleted || rec.State == wfv1.ActorReleased {
					continue
				}
			}
		}
		settle := woc.deleteActor
		if rec.Key != "" && woc.execWf.Spec.GetActorGCStrategy() == wfv1.ActorGCRetain {
			settle = woc.releaseActor
		}
		err := settle(actorcalls.CleanupCaller, rec)
		switch {
		case err == nil:
			woc.log.WithField("actor", name).Info(ctx, "Deleted or released an actor of a finished workflow")
		case actorcalls.IsPending(err):
			pending = true
		case actors.IsUnavailable(err):
			// Every actor of the workflow has the same error: it is logged once.
			unavailable = err
		case actors.IsTransient(err):
			woc.log.WithField("actor", name).WithError(err).Warn(ctx, "Failed to delete or release an actor of a finished workflow")
			woc.requeue()
			pending = true
		default:
			blocked = append(blocked, fmt.Sprintf("actor %s: %v", name, err))
		}
	}
	woc.clearActorCheckpoints()
	switch {
	case len(blocked) > 0:
		woc.actorCleanupBlocked(ctx, strings.Join(blocked, "\n"))
	case unavailable != nil:
		woc.log.WithError(unavailable).Warn(ctx, "The actor runtime is unavailable, so the finished workflow's actors stay for now; trying again later")
		woc.requeueAfter(actorCleanupUnavailableInterval)
		woc.deleteAgentPodOnceGraceOver(ctx)
	case pending:
		// The pool queues the workflow once a call returns; a grace period
		// requeued it above.
	default:
		woc.log.Info(ctx, "Deleted or released the workflow's actors, removing the actors finalizer")
		woc.controller.actorRuntime.cleanupDone(woc.wf.UID)
		woc.removeActorsFinalizer(ctx)
	}
}

// finishWorkflowActorsWithoutSpec reports that the actors of the finished or
// deleted workflow are not deleted, as its execution spec, which holds their
// actorGC strategy, cannot be resolved: err says why. The finalizer stays,
// unless no actor is left.
func (woc *wfOperationCtx) finishWorkflowActorsWithoutSpec(ctx context.Context, err error) {
	if !hasActorsFinalizer(woc.wf) || (!woc.wf.Status.Fulfilled() && woc.wf.DeletionTimestamp == nil) || woc.finishWithoutActorsLeft(ctx) {
		return
	}
	woc.actorCleanupBlocked(ctx, fmt.Sprintf("the workflow's spec cannot be resolved, so its actorGC strategy is unknown: %v", err))
}

// finishWithoutActorsLeft removes the actors finalizer of the finished or
// deleted workflow if none of its actors is left to delete or release, and
// reports whether it did. It needs no runtime, so such a workflow never waits
// for one.
func (woc *wfOperationCtx) finishWithoutActorsLeft(ctx context.Context) bool {
	if len(woc.undeletedActorNames()) > 0 {
		return false
	}
	woc.clearActorCheckpoints()
	woc.log.Info(ctx, "No actor of the workflow is left, removing the actors finalizer")
	woc.controller.actorRuntime.cleanupDone(woc.wf.UID)
	woc.removeActorsFinalizer(ctx)
	return true
}

// removeActorsFinalizer removes the actors finalizer, and argo-agent, which
// a finished workflow kept for the interrupts of its actor steps.
func (woc *wfOperationCtx) removeActorsFinalizer(ctx context.Context) {
	woc.wf.SetFinalizers(slices.DeleteFunc(woc.wf.GetFinalizers(), func(f string) bool { return f == common.FinalizerActors }))
	woc.updated = true
	if woc.wf.Status.Fulfilled() && woc.hasTaskSetNodes() {
		woc.controller.PodController.DeletePod(ctx, woc.wf.Namespace, woc.getAgentPodName())
	}
}

// deleteAgentPodOnceGraceOver deletes the finished workflow's argo-agent pod,
// kept while its actors are cleaned up, once no actor step's grace period is
// left: no interrupt is left for it to deliver, and a cleanup that is blocked
// for good would keep it forever.
func (woc *wfOperationCtx) deleteAgentPodOnceGraceOver(ctx context.Context) {
	if !woc.wf.Status.Fulfilled() || !woc.hasTaskSetNodes() {
		return
	}
	for _, node := range woc.wf.Status.Nodes {
		if isActorNode(&node) && woc.actorGraceLeft(&node) > 0 {
			return
		}
	}
	woc.controller.PodController.DeletePod(ctx, woc.wf.Namespace, woc.getAgentPodName())
}

// releaseActor suspends the keyed actor rec of a finished workflow under
// actorGC Retain, with a call made for caller, and records it as Released, so
// it uses storage only and someone can go on using it through the runtime. A
// crashed actor cannot be suspended, and is released as it is; a missing one
// is recorded as Deleted.
func (woc *wfOperationCtx) releaseActor(caller string, rec *wfv1.ActorStatus) error {
	if err := woc.suspendActor(caller, rec, wfv1.ActorReleased); err != nil {
		return err
	}
	woc.controller.actorRuntime.forget(woc.actorRef(rec))
	return nil
}

// undeletedActorNames are the names of the workflow's actors not yet
// deleted or released, which finishWorkflowActors may drop from
// status.actors as it goes.
func (woc *wfOperationCtx) undeletedActorNames() []string {
	var names []string
	for _, rec := range woc.wf.Status.Actors {
		if rec.State != wfv1.ActorDeleted && rec.State != wfv1.ActorReleased {
			names = append(names, rec.Name)
		}
	}
	return names
}

// actorCleanupWaits reports whether the workflow's cleanup was blocked less
// than actorCleanupRetryInterval ago, so is not tried yet, and requeues the
// workflow for when it is.
func (woc *wfOperationCtx) actorCleanupWaits() bool {
	blocked, ok := woc.controller.actorRuntime.blockedCleanup(woc.wf.UID)
	return ok && woc.requeueUntil(blocked.retryAt)
}

// actorCleanupBlocked reports that the workflow's actors cannot be deleted
// for reason: a Warning event, unless the last one said the same, and a
// try again after actorCleanupRetryInterval. argo-agent goes once no step's
// grace period is left.
func (woc *wfOperationCtx) actorCleanupBlocked(ctx context.Context, reason string) {
	message := fmt.Sprintf("cannot delete the workflow's actors: %s; the %s finalizer stays until they are deleted, or until it is removed by hand, which leaves them in the actor runtime", reason, common.FinalizerActors)
	woc.log.Warn(ctx, message)
	if woc.controller.actorRuntime.setCleanupBlocked(woc.wf.UID, reason) {
		woc.eventRecorder.Event(woc.wf, apiv1.EventTypeWarning, "ActorCleanupBlocked", message)
	}
	woc.requeueAfter(actorCleanupRetryInterval)
	woc.deleteAgentPodOnceGraceOver(ctx)
}

// blockedCleanup returns the blocked cleanup of the workflow uid, if any.
func (h *actorRuntimeHolder) blockedCleanup(uid types.UID) (blockedCleanup, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	v, ok := h.remembered(&h.cleanups).Get(uid)
	if !ok {
		return blockedCleanup{}, false
	}
	return v.(blockedCleanup), true
}

// setCleanupBlocked records that the cleanup of the workflow uid is blocked
// for reason, to be tried again after actorCleanupRetryInterval, and reports
// whether reason is new.
func (h *actorRuntimeHolder) setCleanupBlocked(uid types.UID, reason string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	cleanups := h.remembered(&h.cleanups)
	last, ok := cleanups.Get(uid)
	cleanups.Set(uid, blockedCleanup{reason: reason, retryAt: time.Now().Add(actorCleanupRetryInterval)}, actorCleanupRemembered)
	return !ok || last.(blockedCleanup).reason != reason
}

// cleanupDone forgets the blocked cleanup of the workflow uid.
func (h *actorRuntimeHolder) cleanupDone(uid types.UID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.remembered(&h.cleanups).Delete(uid)
}
