package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/actorcalls"
)

// A keyed actor step with a retryStrategy restarts every failed attempt from
// the actor as it was before attempt 1:
//
//   - An actor that existed before attempt 1 is checkpointed then: a
//     synchronous suspend, made by the actor pool, asked again on later
//     operations only if the snapshot is not stored yet. The checkpoint's
//     generation is recorded on its record, and the task is offered only
//     once that record is persisted. After each failed attempt, the final
//     one included, the actor is reverted to that checkpoint, after checking
//     it is still the actor's durable snapshot; if it isn't, something else
//     snapshotted the actor since, and the step fails without further
//     attempts, leaving the actor as the failure left it.
//   - An actor created by attempt 1, from its image or by forking, has no
//     checkpoint (generation 0): after a failed attempt it is deleted, and, if
//     the step is retried, created again under a new name. A fork is
//     created again from its source as the source is then, which may not be
//     what attempt 1 forked: the ordering rule (actor_order.go) does not
//     track readers, so a step that writes the source is not refused for
//     running beside the fork, and may change the source in between. After
//     the final attempt the key is reset, so a later step creates it afresh.
//
// A step's own actor, and a one-off fork, are new for every attempt, so need
// neither. retryStrategy {limit: 0} is a retryStrategy like any other.

// actorRetryParent is the Retry node of the actor node if it has a
// retryStrategy, which restarts it from a checkpoint, or nil.
func (woc *wfOperationCtx) actorRetryParent(ctx context.Context, node *wfv1.NodeStatus) *wfv1.NodeStatus {
	parent := woc.retryParent(node)
	if parent == nil {
		return nil
	}
	if tmpl, err := woc.GetNodeTemplate(ctx, parent); err == nil && tmpl != nil && woc.retryStrategy(tmpl) == nil {
		return nil
	}
	return parent
}

// actorCheckpointFor reports whether rec holds a checkpoint taken for the
// Retry node parent.
func actorCheckpointFor(rec *wfv1.ActorStatus, parent *wfv1.NodeStatus) bool {
	return parent != nil && rec.Checkpoint != nil && rec.Checkpoint.NodeID == parent.ID
}

// checkpointActor records the base the attempts of the node's Retry node
// restart from, before attempt 1 uses rec: a checkpoint of an actor that
// has run steps, or, for one this step creates, none. It returns a message
// to wait with, or the node's failure, or a transient error.
func (woc *wfOperationCtx) checkpointActor(ctx context.Context, rec *wfv1.ActorStatus, node *wfv1.NodeStatus) (wait, failure string, err error) {
	if rec.Key == "" {
		return "", "", nil
	}
	parent := woc.actorRetryParent(ctx, node)
	if parent == nil || actorCheckpointFor(rec, parent) {
		return "", "", nil
	}
	if rec.StepCount == 0 {
		rec.Checkpoint = &wfv1.ActorCheckpoint{NodeID: parent.ID}
		woc.updated = true
		return "", "", nil
	}
	gen, stored, err := woc.actorCalls.Checkpoint(node.ID, woc.actorRef(rec))
	switch {
	case actors.IsTransient(err):
		return "", "", err
	case errors.Is(err, actors.ErrNotFound):
		rec.State = wfv1.ActorDeleted
		woc.updated = true
		return "", actorMissingMessage(rec.Key), nil
	case errors.Is(err, actors.ErrCrashed):
		rec.State = wfv1.ActorCrashed
		woc.updated = true
		return "", "actor crashed: " + err.Error(), nil
	case err != nil:
		//nolint:nilerr // the runtime's refusal fails the node, not the operation
		return "", err.Error(), nil
	case gen < 1:
		// Generation 0 records that the step created the actor, which a
		// failed attempt deletes.
		return "", fmt.Sprintf("cannot checkpoint actor for key %q: the runtime returned snapshot generation %d", rec.Key, gen), nil
	}
	rec.State = wfv1.ActorSuspended
	woc.updated = true
	if !stored {
		return actorcalls.CheckpointMessage, "", nil
	}
	rec.Checkpoint = &wfv1.ActorCheckpoint{NodeID: parent.ID, Generation: gen}
	woc.log.WithFields(logging.Fields{"actor": rec.Name, "generation": gen, "retryNode": parent.ID}).Info(ctx, "Checkpointed actor before the step")
	// The task is offered only once the checkpoint is persisted.
	return actorcalls.CheckpointMessage, "", nil
}

// actorRestorable reports whether the ended node's actor, rec, is restored
// to its checkpoint instead of being suspended: the node failed, and its
// Retry node holds the checkpoint.
func (woc *wfOperationCtx) actorRestorable(rec *wfv1.ActorStatus, node *wfv1.NodeStatus) bool {
	return rec.Key != "" && node.FailedOrError() && actorCheckpointFor(rec, woc.retryParent(node))
}

// actorRestorePending reports whether the actor of the ended actor node is
// still to be restored to its checkpoint.
func (woc *wfOperationCtx) actorRestorePending(node *wfv1.NodeStatus) bool {
	if node.Type != wfv1.NodeTypeActor {
		return false
	}
	for i := range woc.wf.Status.Actors {
		if rec := &woc.wf.Status.Actors[i]; rec.LastNodeID == node.ID && actorInUse(rec) && woc.actorRestorable(rec, node) {
			return true
		}
	}
	return false
}

// restoreActor restores rec, the actor of the failed attempt node, to the
// base its Retry node restarts from. If the runtime fails to, rec stays in
// use and is restored at a later reconcile.
func (woc *wfOperationCtx) restoreActor(ctx context.Context, rec *wfv1.ActorStatus, node *wfv1.NodeStatus) {
	calls := woc.actorCalls
	ref := woc.actorRef(rec)
	parent := woc.retryParent(node)
	log := woc.log.WithFields(logging.Fields{"nodeID": node.ID, "actor": rec.Name, "key": rec.Key})
	if rec.Checkpoint.Generation == 0 {
		if err := calls.Delete(node.ID, ref); err != nil {
			woc.actorCallFailed(ctx, log, err, "Failed to delete an actor to restore it; trying again later")
			return
		}
		woc.controller.actorRuntime.forget(ref)
		rec.State = wfv1.ActorDeleted
		checkpoint := *rec.Checkpoint
		rec.Checkpoint = nil
		woc.updated = true
		// The actor the step created is gone, and the key reads as never
		// created, whether or not the step is retried.
		woc.resetActorKey(rec.Key)
		if parent.Fulfilled() {
			log.Info(ctx, "Deleted the actor the failed step created")
			return
		}
		woc.addActorRecord(wfv1.ActorStatus{Name: woc.newKeyedActorName(rec.Key), Key: rec.Key, Scope: rec.Scope, State: wfv1.ActorCreating, Checkpoint: &checkpoint, Image: rec.Image, Resources: rec.Resources.DeepCopy()})
		log.Info(ctx, "Deleted the actor the failed attempt created; the next attempt creates it again")
		return
	}
	gen := rec.Checkpoint.Generation
	err := calls.Revert(node.ID, actors.RevertRequest{Actor: ref, Generation: gen})
	var mismatch *actors.GenerationMismatchError
	switch {
	case err == nil:
		rec.State = wfv1.ActorSuspended
		woc.updated = true
		log.WithField("generation", gen).Info(ctx, "Reverted the actor to its checkpoint")
	case errors.As(err, &mismatch):
		// Something else snapshotted the actor since the checkpoint: leave
		// it as the failure left it.
		message := fmt.Sprintf("cannot revert actor for key %q: its snapshot moved past the checkpoint taken before this step (expected generation %d, found %d)", rec.Key, gen, mismatch.Found)
		log.Warn(ctx, message)
		if parent != nil && !parent.Fulfilled() {
			woc.markNodePhase(ctx, parent.Name, wfv1.NodeFailed, message)
		}
		rec.Checkpoint = nil
		woc.updated = true
	case errors.Is(err, actors.ErrNotFound):
		rec.State = wfv1.ActorDeleted
		woc.updated = true
	default:
		woc.actorCallFailed(ctx, log, err, "Failed to revert an actor; trying again later")
	}
}

// resetActorKey makes every record of key read as never having run a step,
// so a later step creates the key's actor afresh.
func (woc *wfOperationCtx) resetActorKey(key string) {
	for i := range woc.wf.Status.Actors {
		if rec := &woc.wf.Status.Actors[i]; rec.Key == key && rec.StepCount != 0 {
			rec.StepCount = 0
			woc.updated = true
		}
	}
}

// actorRetryNotice is the message of node, an attempt after the first that
// runs in rec, restored to its checkpoint, saying so, or "".
func (woc *wfOperationCtx) actorRetryNotice(ctx context.Context, rec *wfv1.ActorStatus, node *wfv1.NodeStatus) string {
	parent := woc.actorRetryParent(ctx, node)
	if rec.Key == "" || !actorCheckpointFor(rec, parent) || len(parent.Children) < 2 {
		return ""
	}
	return fmt.Sprintf("retrying in actor for key %q, reverted to its checkpoint from before attempt 1", rec.Key)
}

// clearActorCheckpoints drops the checkpoints of the Retry nodes that have
// ended: no attempt restarts from them, and a Retry node that argo retry
// runs again takes a new one. An actor still in use by one of the Retry
// node's attempts keeps it until it is settled, as the final failed
// attempt's actor is restored to it.
func (woc *wfOperationCtx) clearActorCheckpoints() {
	for i := range woc.wf.Status.Actors {
		rec := &woc.wf.Status.Actors[i]
		if rec.Checkpoint == nil {
			continue
		}
		parent, err := woc.wf.Status.Nodes.Get(rec.Checkpoint.NodeID)
		if err == nil && (!parent.Fulfilled() || actorInUse(rec) && slices.Contains(parent.Children, rec.LastNodeID)) {
			continue
		}
		rec.Checkpoint = nil
		woc.updated = true
	}
}

// actorTaskOfferedMessage is the message of a retry that waits for its
// previous attempt's task to leave the task set.
const actorTaskOfferedMessage = "waiting for the previous attempt's task to leave the task set"

// offeredActorTasks returns the earlier, ended attempts of node's Retry node
// whose tasks the workflow's task set, as cached, still offers to the actor
// actorName: a reverted actor resumes only once a lost attempt's task has left
// the task set, so argo-agent doesn't hand it out again.
func (woc *wfOperationCtx) offeredActorTasks(actorName string, node *wfv1.NodeStatus) wfv1.Nodes {
	parent := woc.retryParent(node)
	if parent == nil || woc.controller.wfTaskSetInformer == nil {
		return nil
	}
	ts, err := woc.getWorkflowTaskSet()
	if err != nil || ts == nil {
		return nil
	}
	offered := wfv1.Nodes{}
	for id, task := range ts.Spec.ActorDispatch {
		if id != node.ID && task.ActorName == actorName && slices.Contains(parent.Children, id) {
			if n, err := woc.wf.Status.Nodes.Get(id); err == nil && n.Fulfilled() {
				offered[id] = *n
			}
		}
	}
	return offered
}

// removeOfferedActorTasks removes the tasks of offered, the earlier attempts
// node waits for, from the task set, and returns the message node waits with.
//
// persistUpdates removes ended tasks too, but only when the operation changed
// the workflow, which a waiting node does not: if that patch failed, nothing
// else would try it again. So this patches only once node already waits. By
// then the attempts' results are persisted, as the wait was persisted with or
// after them, and a lagging cache has had an operation to catch up.
func (woc *wfOperationCtx) removeOfferedActorTasks(ctx context.Context, node *wfv1.NodeStatus, offered wfv1.Nodes) string {
	if !strings.HasPrefix(node.Message, actorTaskOfferedMessage) {
		return actorTaskOfferedMessage
	}
	err := woc.removeCompletedTaskSetStatus(ctx, offered)
	if err == nil {
		return actorTaskOfferedMessage
	}
	woc.log.WithField("nodeID", node.ID).WithError(err).Warn(ctx, "Failed to remove the previous attempt's task from the task set; trying again later")
	if errorsutil.IsTransientErrQuiet(ctx, err) {
		return actorTaskOfferedMessage
	}
	// Only someone can fix this one, such as a missing permission.
	return actorTaskOfferedMessage + ": " + err.Error()
}
