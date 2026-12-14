package util

import (
	"cmp"
	"slices"

	"github.com/argoproj/argo-workflows/v4/errors"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

// refuseActorRerun refuses an argo retry or argo resubmit --memoized whose
// plan runs again an actor step with key or forkFrom: such a step needs the
// state of an actor from before it ran, and re-running it is not
// implemented yet. An actor step without them gets a new actor of its own,
// as a pod step gets a new pod, so it is always allowed.
// Beta. See
// https://github.com/argoproj/argo-workflows/issues/17931
func refuseActorRerun(wf *wfv1.Workflow, plan resetPlan) error {
	for _, node := range actorNodesToRerun(wf, plan) {
		if usesSharedActor(wf, node) {
			return errors.Errorf(errors.CodeBadRequest, "re-running actor step %q with actor.key or actor.forkFrom is not implemented yet. Use argo resubmit to run the workflow again", ActorStepName(wf.Status.Nodes, &node))
		}
	}
	return nil
}

// actorNodesToRerun returns the Actor nodes plan deletes or resets, so that
// they run again, sorted by ID so the refusal is the same on every call.
func actorNodesToRerun(wf *wfv1.Workflow, plan resetPlan) []wfv1.NodeStatus {
	var nodes []wfv1.NodeStatus
	for id, node := range wf.Status.Nodes {
		if node.Type == wfv1.NodeTypeActor && (plan.toDelete[id] || plan.toReset[id]) {
			nodes = append(nodes, node)
		}
	}
	slices.SortFunc(nodes, func(a, b wfv1.NodeStatus) int { return cmp.Compare(a.ID, b.ID) })
	return nodes
}

// ActorStepName returns the name the user gave the step of node, an actor
// node in nodes: the display name of its Retry node for an attempt,
// otherwise the node's own.
func ActorStepName(nodes wfv1.Nodes, node *wfv1.NodeStatus) string {
	if retry := nodes.FindRetryNodeByChild(node.ID); retry != nil {
		node = retry
	}
	if node.DisplayName != "" {
		return node.DisplayName
	}
	return node.Name
}

// usesSharedActor reports whether node's actor template has key or forkFrom.
// When the template is not in the workflow's snapshot, it falls back to
// whether the node's actor is recorded with a key.
func usesSharedActor(wf *wfv1.Workflow, node wfv1.NodeStatus) bool {
	if tmpl := wf.GetTemplateFromSnapshot(wf.GetNodeTemplateKey(&node)); tmpl != nil && tmpl.Actor != nil {
		return tmpl.Actor.Key != "" || tmpl.Actor.ForkFrom != ""
	}
	if node.ActorTask == nil {
		return false
	}
	return slices.ContainsFunc(wf.Status.Actors, func(actor wfv1.ActorStatus) bool {
		return actor.Name == node.ActorTask.ActorName && actor.Key != ""
	})
}
