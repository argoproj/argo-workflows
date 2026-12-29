package controller

import (
	"context"
	"errors"
	"slices"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

// An actor step counts towards spec.parallelism from when it claims its actor
// (claimActor), before the actor is created or started, until it ends. Its
// template's parallelism holds new steps back by every Pending or Running
// child, so there it counts from when its node is created, as a pod step
// does. Unlike a pod, which runs on its own once created, a step that has
// claimed its actor needs the operations that follow: to start its
// actor, to offer its task, again if the write that offered it failed, and
// to keep argo-agent's pod. So a limit that is reached holds back every node
// but those steps and the nodes above them (checkParallelism).

// nodeUsesActor reports whether the actor node has claimed an actor: one
// created, or to be created, for it, or running for it.
func (woc *wfOperationCtx) nodeUsesActor(nodeID string) bool {
	return slices.ContainsFunc(woc.wf.Status.Actors, func(rec wfv1.ActorStatus) bool {
		return rec.LastNodeID == nodeID && actorInUse(&rec)
	})
}

// claimActor makes the node use rec from now on, before the actor is created
// or started, so the actor is settled if the node ends before its task is
// out. A node counts towards spec.parallelism within this operation once it
// has claimed its actor, as a created pod does.
func (woc *wfOperationCtx) claimActor(rec *wfv1.ActorStatus, node *wfv1.NodeStatus) {
	if rec.LastNodeID == node.ID && actorInUse(rec) {
		return
	}
	// A workflow released under actorGC Retain with a crashed actor, whose
	// record stays Crashed, may use it again once argo retry runs it.
	woc.addActorsFinalizer()
	rec.LastNodeID = node.ID
	if rec.State != wfv1.ActorCreating {
		rec.State = wfv1.ActorRunning
	}
	woc.activePods++
	woc.updated = true
}

// checkParallelism returns ErrParallelismReached if a limit holds the
// template back (checkParallelismLimits). An unended node that uses an
// actor, or that is above one that does, is not held back: it goes on, but
// every other node beneath it, at any depth, is.
func (woc *wfOperationCtx) checkParallelism(ctx context.Context, tmpl *wfv1.Template, node *wfv1.NodeStatus, boundaryID string) error {
	if woc.beneathActorsOnly(boundaryID) && !woc.leadsToActorInUse(node) {
		return ErrParallelismReached
	}
	err := woc.checkParallelismLimits(ctx, tmpl, node, boundaryID)
	if errors.Is(err, ErrParallelismReached) && woc.leadsToActorInUse(node) {
		if woc.actorsOnly == nil {
			woc.actorsOnly = map[string]bool{}
		}
		woc.actorsOnly[node.ID] = true
		return nil
	}
	return err
}

// beneathActorsOnly reports whether the DAG or steps node boundaryID, or a
// node above it, was let through a limit for its actor steps only. A node
// between the two has no limit of its own to hold its other steps back.
func (woc *wfOperationCtx) beneathActorsOnly(boundaryID string) bool {
	if len(woc.actorsOnly) == 0 {
		return false
	}
	node, err := woc.wf.Status.Nodes.Get(boundaryID)
	if err != nil {
		return false
	}
	for ; node != nil; node = woc.nodeAbove(node) {
		if woc.actorsOnly[node.ID] {
			return true
		}
	}
	return false
}

// leadsToActorInUse reports whether the node has not ended, and is an actor
// node using an actor or is above one: its Retry node, or a DAG or steps node
// it runs in. The workflow's root node is above every one, as workflow hooks
// run only once it has been visited.
func (woc *wfOperationCtx) leadsToActorInUse(node *wfv1.NodeStatus) bool {
	if node == nil {
		return false
	}
	// failFast may have ended it since the caller read it.
	if current, err := woc.wf.Status.Nodes.Get(node.ID); err != nil || current.Fulfilled() {
		return false
	}
	root := woc.wf.ResolveNodeID(woc.wf.Name)
	for i := range woc.wf.Status.Actors {
		rec := &woc.wf.Status.Actors[i]
		if !actorInUse(rec) || rec.LastNodeID == "" {
			continue
		}
		user, err := woc.wf.Status.Nodes.Get(rec.LastNodeID)
		if err != nil || user.Fulfilled() {
			continue
		}
		if node.ID == root {
			return true
		}
		for n := user; n != nil; n = woc.nodeAbove(n) {
			if n.ID == node.ID {
				return true
			}
		}
	}
	return false
}

// nodeAbove is the node whose execution runs the node: the Retry node it is
// an attempt of, or else the DAG or steps node it runs in, or nil.
func (woc *wfOperationCtx) nodeAbove(node *wfv1.NodeStatus) *wfv1.NodeStatus {
	if parent := woc.retryParent(node); parent != nil {
		return parent
	}
	if above, err := woc.wf.Status.Nodes.Get(node.BoundaryID); err == nil {
		return above
	}
	return nil
}
