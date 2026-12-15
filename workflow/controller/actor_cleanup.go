package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apiv1 "k8s.io/api/core/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/actorcalls"
)

// A workflow with actors carries the workflows.argoproj.io/actors finalizer
// until every actor it is responsible for is deleted, or released under
// actorGC Retain: an actor is not a Kubernetes object, so owner references
// cannot collect it. A completed
// workflow is normally not reconciled again, so the workflow informer
// treats one that still carries the finalizer as needing reconciliation
// (controller.go), and operate deletes its actors right after it resolves
// the workflow's execution spec, before anything else that can return early.
// If that spec cannot be resolved, the actors are not deleted, as their
// actorGC strategy is unknown, but the abandon annotation, which needs no
// spec, is honoured before the spec is resolved.
//
// An actor whose step was interrupted is deleted only once the step's grace
// period is over, and argo-agent is kept until then, so the interrupt
// reaches the executor. An actor the controller cannot delete keeps the
// finalizer: the runtime is gone or unreachable, or the actor's namespace
// is mapped to another atespace than the one recorded for it, where the
// controller makes no call. A Warning event on the workflow names the way
// out: the workflows.argoproj.io/actors-abandon annotation, which releases
// the finalizer and leaves the actors in the runtime.

// finishWorkflowActors deletes every actor the finished or deleted workflow
// is responsible for, then removes its actors finalizer and its argo-agent
// pod. Under actorGC Retain it suspends and releases each keyed actor
// instead: the record says Released, and nothing touches the actor again.
// A crashed actor cannot be suspended, and is released as it is, with
// state Crashed. An actor without a key is always deleted. A workflow
// annotated to abandon its actors has them left as they are instead.
func (woc *wfOperationCtx) finishWorkflowActors(ctx context.Context) {
	if !slices.Contains(woc.wf.GetFinalizers(), common.FinalizerActors) || woc.abandonFinishedWorkflowActors(ctx) {
		return
	}
	calls := woc.actorCalls
	if calls == nil {
		woc.actorCleanupBlocked(ctx, "the workflow controller has no actor runtime configured")
		return
	}
	info, err := calls.Agent(ctx, woc.wf.Namespace)
	if err != nil {
		woc.actorCleanupBlocked(ctx, err.Error())
		return
	}
	var blocked []string
	done := true
	for _, name := range woc.undeletedActorNames() {
		rec := &woc.wf.Status.Actors[woc.actorRecordIndex(name)]
		if rec.Scope != info.Scope {
			blocked = append(blocked, woc.actorAtespaceChangedMessage(rec, info.Scope))
			done = false
			continue
		}
		if node, err := woc.wf.Status.Nodes.Get(rec.LastNodeID); err == nil && actorInUse(rec) {
			if wait := woc.actorGraceLeft(node); wait > 0 && !woc.actorSettling(rec, node) {
				woc.requeueAfter(wait)
				done = false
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
		ref := woc.actorRef(rec)
		if rec.Key != "" && woc.execWf.Spec.GetActorGCStrategy() == wfv1.ActorGCRetain {
			if !woc.releaseActor(ctx, rec, ref, &blocked) {
				done = false
			}
			continue
		}
		if err := calls.Delete(actorcalls.CleanupCaller, ref); err != nil {
			if !actorcalls.IsPending(err) {
				woc.log.WithField("actor", rec.Name).WithError(err).Warn(ctx, "Failed to delete an actor of a finished workflow")
			}
			if !actors.IsTransient(err) {
				blocked = append(blocked, fmt.Sprintf("actor %s: %v", rec.Name, err))
			}
			done = false
			continue
		}
		woc.controller.actorRuntime.forget(ref)
		rec.State = wfv1.ActorDeleted
		woc.updated = true
		if rec.Key == "" {
			woc.dropActorRecord(rec.Name)
		}
	}
	woc.clearActorCheckpoints()
	if len(blocked) > 0 {
		woc.actorCleanupBlocked(ctx, strings.Join(blocked, "\n"))
	}
	if !done {
		woc.requeueAfter(actorStartPollInterval)
		return
	}
	woc.log.Info(ctx, "Deleted or released the workflow's actors, removing the actors finalizer")
	woc.removeActorsFinalizer(ctx)
}

// abandonFinishedWorkflowActors abandons the actors of the finished or
// deleted workflow if it is annotated to, and reports whether it did. It
// needs no execution spec, so operate calls it before resolving one.
func (woc *wfOperationCtx) abandonFinishedWorkflowActors(ctx context.Context) bool {
	if !slices.Contains(woc.wf.GetFinalizers(), common.FinalizerActors) ||
		(!woc.wf.Status.Fulfilled() && woc.wf.DeletionTimestamp == nil) ||
		woc.wf.GetAnnotations()[common.AnnotationKeyActorsAbandon] != "true" {
		return false
	}
	woc.abandonWorkflowActors(ctx)
	return true
}

// finishWorkflowActorsWithoutSpec reports that the actors of the finished or
// deleted workflow are not deleted, as its execution spec, which holds their
// actorGC strategy, cannot be resolved: err says why. The finalizer stays,
// and the Warning event names the abandon annotation.
func (woc *wfOperationCtx) finishWorkflowActorsWithoutSpec(ctx context.Context, err error) {
	if !slices.Contains(woc.wf.GetFinalizers(), common.FinalizerActors) || (!woc.wf.Status.Fulfilled() && woc.wf.DeletionTimestamp == nil) {
		return
	}
	woc.actorCleanupBlocked(ctx, fmt.Sprintf("the workflow's spec cannot be resolved, so its actorGC strategy is unknown: %v", err))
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

// actorsAbandonedListed is the most actors an ActorsAbandoned event names,
// to keep it within the size of an event's message; the log names all.
const actorsAbandonedListed = 15

// abandonWorkflowActors removes the actors finalizer of the finished or
// deleted workflow without a runtime call, leaving every actor not yet
// deleted or released as it is in the runtime, and names them, as
// <atespace>/<name>, in a Warning event, so someone can delete them
// through the runtime. Their records are left as they were. It works
// without a runtime, with the runtime unreachable, and with the namespace
// mapped to another atespace.
func (woc *wfOperationCtx) abandonWorkflowActors(ctx context.Context) {
	var left []string
	for _, name := range woc.undeletedActorNames() {
		rec := woc.wf.Status.Actors[woc.actorRecordIndex(name)]
		left = append(left, rec.Scope+"/"+rec.Name)
	}
	woc.log.WithField("actors", left).Warn(ctx, "Abandoning the workflow's actors, as its annotation asks: removing the actors finalizer and leaving them in the actor runtime")
	if len(left) > 0 {
		listed := strings.Join(left[:min(len(left), actorsAbandonedListed)], ", ")
		if more := len(left) - actorsAbandonedListed; more > 0 {
			listed += fmt.Sprintf(" and %d more (see status.actors)", more)
		}
		woc.eventRecorder.Event(woc.wf, apiv1.EventTypeWarning, "ActorsAbandoned", fmt.Sprintf("%s is \"true\": removed the %s finalizer and left %d actors in the actor runtime, to be deleted there: %s", common.AnnotationKeyActorsAbandon, common.FinalizerActors, len(left), listed))
	}
	woc.removeActorsFinalizer(ctx)
}

// releaseActor suspends the keyed actor rec of a finished workflow under
// actorGC Retain and records it as Released, so it uses storage only and
// someone can go on using it through the runtime. A crashed actor cannot be
// suspended, and is released as it is; a missing one is recorded as
// Deleted. It reports whether the actor is done with; an error that is not
// transient is added to blocked.
func (woc *wfOperationCtx) releaseActor(ctx context.Context, rec *wfv1.ActorStatus, ref actors.ActorRef, blocked *[]string) bool {
	log := woc.log.WithField("actor", rec.Name)
	err := woc.actorCalls.Suspend(actorcalls.CleanupCaller, ref)
	switch {
	case err == nil:
		rec.State = wfv1.ActorReleased
	case errors.Is(err, actors.ErrCrashed):
		rec.State = wfv1.ActorCrashed
	case errors.Is(err, actors.ErrNotFound):
		rec.State = wfv1.ActorDeleted
	case actorcalls.IsPending(err):
		return false
	default:
		log.WithError(err).Warn(ctx, "Failed to suspend an actor of a finished workflow to release it")
		if !actors.IsTransient(err) {
			*blocked = append(*blocked, fmt.Sprintf("actor %s: %v", rec.Name, err))
		}
		return false
	}
	woc.controller.actorRuntime.forget(ref)
	woc.updated = true
	log.WithField("state", rec.State).Info(ctx, "Released an actor of a finished workflow (actorGC Retain)")
	return true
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

// actorCleanupBlocked reports that the workflow's actors cannot be deleted
// for reason, with a Warning event naming the way out, and tries again
// later.
func (woc *wfOperationCtx) actorCleanupBlocked(ctx context.Context, reason string) {
	message := fmt.Sprintf("cannot delete the workflow's actors: %s; the %s finalizer stays until they are deleted, or until the workflow is annotated %s=\"true\", which removes it and leaves them in the actor runtime", reason, common.FinalizerActors, common.AnnotationKeyActorsAbandon)
	woc.log.Warn(ctx, message)
	woc.eventRecorder.Event(woc.wf, apiv1.EventTypeWarning, "ActorCleanupBlocked", message)
	woc.requeueAfter(time.Minute)
}
