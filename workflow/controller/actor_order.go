package controller

import (
	"context"
	"fmt"
	"slices"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// Steps that share an actor run one after another, never side by side
// (design.md section 3.3):
//
//   - A writer of key k is a step that reuses or creates k. A reader forks
//     from k. Every user of k, writer or reader, must happen after the last
//     writer of k, the node its actor last ran; readers are not tracked. A
//     node that breaks this fails (X3), and is not retried.
//   - "Happens before": the earlier node has ended, and it is an ancestor of
//     the later one in the node graph, or an earlier attempt of the same
//     Retry node, or the later one runs in the workflow's onExit handler and
//     the earlier one does not.
//
// A step that runs after a failed step on its key, through continueOn,
// depends on its failure or an exit handler, finds the actor as the failure
// left it.
//
// EXPERIMENTAL and not yet functional. See
// https://github.com/argoproj/argo-workflows/issues/00000

// refuseActorNode fails the unended node with message, and its Retry parent
// with it, so that retryStrategy doesn't spin through its limit on a step
// that can never run.
func (woc *wfOperationCtx) refuseActorNode(ctx context.Context, node *wfv1.NodeStatus, message string) *wfv1.NodeStatus {
	if parent := woc.retryParent(node); parent != nil && !parent.Fulfilled() {
		woc.markNodePhase(ctx, parent.Name, wfv1.NodeFailed, message)
	}
	woc.log.WithField("nodeID", node.ID).WithField("message", message).Info(ctx, "Actor step refused")
	return woc.markNodePhase(ctx, node.Name, wfv1.NodeFailed, message)
}

// lastActorWriter is the node that last used one of key's actors, or nil.
func (woc *wfOperationCtx) lastActorWriter(key string) *wfv1.NodeStatus {
	for _, rec := range slices.Backward(woc.wf.Status.Actors) {
		if rec.Key != key || rec.LastNodeID == "" {
			continue
		}
		if n, err := woc.wf.Status.Nodes.Get(rec.LastNodeID); err == nil {
			return n
		}
	}
	return nil
}

// checkActorOrder returns X3's message when the last writer of key does not
// happen before node, which is about to use key.
func (woc *wfOperationCtx) checkActorOrder(node *wfv1.NodeStatus, key string) string {
	u := woc.lastActorWriter(key)
	if u == nil || u.ID == node.ID || woc.actorNodeHappensBefore(u, node) {
		return ""
	}
	return fmt.Sprintf("actor key %q: step %q already used this actor and is not an ancestor of this step. Steps that share an actor must be ordered by depends or by steps order; use forkFrom for a step that only reads the actor", key, woc.actorStepName(u))
}

// actorStepName is the name the user gave the node's step: the display name
// of its Retry node for an attempt, otherwise its own.
func (woc *wfOperationCtx) actorStepName(node *wfv1.NodeStatus) string {
	if parent := woc.retryParent(node); parent != nil {
		node = parent
	}
	if node.DisplayName != "" {
		return node.DisplayName
	}
	return node.Name
}

// actorNodeHappensBefore reports whether u, a node that used an actor, ended
// before n started, as the node graph orders them.
func (woc *wfOperationCtx) actorNodeHappensBefore(u, n *wfv1.NodeStatus) bool {
	if !u.Fulfilled() {
		return false
	}
	if woc.inWorkflowOnExit(n) && !woc.inWorkflowOnExit(u) {
		return true
	}
	// The node graph links a step's next steps to the step or, for an
	// attempt, to its Retry node; a Retry node's children are its attempts,
	// which orders them too.
	targets := map[string]bool{n.ID: true}
	if p := woc.retryParent(n); p != nil {
		targets[p.ID] = true
	}
	queue := []string{u.ID}
	if p := woc.retryParent(u); p != nil {
		queue = append(queue, p.ID)
	}
	seen := map[string]bool{}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		node, err := woc.wf.Status.Nodes.Get(id)
		if err != nil {
			continue
		}
		for _, c := range node.Children {
			if targets[c] {
				return true
			}
			queue = append(queue, c)
		}
	}
	return false
}

// inWorkflowOnExit reports whether node runs in the workflow's onExit
// handler.
func (woc *wfOperationCtx) inWorkflowOnExit(node *wfv1.NodeStatus) bool {
	onExit := common.GenerateOnExitNodeName(woc.wf.Name)
	for n := node; n != nil; {
		if n.Name == onExit {
			return true
		}
		if n.BoundaryID == "" {
			return false
		}
		next, err := woc.wf.Status.Nodes.Get(n.BoundaryID)
		if err != nil {
			return false
		}
		n = next
	}
	return false
}

// checkActorUse returns why node, about to use the actor of its template a,
// is refused: it is not ordered after the last writer of a key it writes or
// forks (X3), or the actor it forks crashed.
func (woc *wfOperationCtx) checkActorUse(node *wfv1.NodeStatus, a *wfv1.ActorTemplate) string {
	reading := a.ForkFrom != ""
	if a.Key != "" {
		if refusal := woc.checkActorOrder(node, a.Key); refusal != "" {
			return refusal
		}
		if idx := woc.currentKeyedActorIndex(a.Key); idx >= 0 {
			// A key's actor that exists is reused, not forked again.
			reading = reading && woc.wf.Status.Actors[idx].StepCount == 0
		}
	}
	if !reading {
		return ""
	}
	if refusal := woc.checkActorOrder(node, a.ForkFrom); refusal != "" {
		return refusal
	}
	if src := woc.lastKeyedActorIndex(a.ForkFrom); src >= 0 && woc.wf.Status.Actors[src].State == wfv1.ActorCrashed {
		return fmt.Sprintf("cannot fork actor key %q: its actor crashed", a.ForkFrom)
	}
	return ""
}

// lastKeyedActorIndex is the index of the last record of key, whatever its
// state, or -1.
func (woc *wfOperationCtx) lastKeyedActorIndex(key string) int {
	for i, a := range slices.Backward(woc.wf.Status.Actors) {
		if a.Key == key {
			return i
		}
	}
	return -1
}
