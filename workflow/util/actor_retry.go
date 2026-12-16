package util

import (
	"cmp"
	"slices"
	"strings"

	"github.com/argoproj/argo-workflows/v4/errors"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

// refuseActorRerun refuses an argo retry or argo resubmit --memoized whose
// plan runs again an actor step with key or forkFrom: such a step needs the
// state of an actor from before it ran, and re-running it is not
// implemented yet. An actor step without them gets a new actor of its own,
// as a pod step gets a new pod, so it is always allowed.
func refuseActorRerun(wf *wfv1.Workflow, plan resetPlan) error {
	return refuseActorNodesRerun(wf, actorNodesToRerun(wf, func(node wfv1.NodeStatus) bool {
		return plan.toDelete[node.ID] || plan.toReset[node.ID]
	}))
}

// refuseActorExitHandlerRerun refuses an argo retry of a workflow whose exit
// handler ran an actor step with key or forkFrom, for the same reason: the
// exit handler runs again whatever the plan. A resubmitted workflow has
// actors of its own, so its exit handler may.
func refuseActorExitHandlerRerun(wf *wfv1.Workflow) error {
	return refuseActorNodesRerun(wf, actorNodesToRerun(wf, func(node wfv1.NodeStatus) bool {
		return strings.HasPrefix(node.Name, wf.Name+".onExit")
	}))
}

func refuseActorNodesRerun(wf *wfv1.Workflow, nodes []wfv1.NodeStatus) error {
	for _, node := range nodes {
		if usesSharedActor(wf, node) {
			return errors.Errorf(errors.CodeBadRequest, "re-running actor step %q with actor.key or actor.forkFrom is not implemented yet. Use argo resubmit to run the workflow again", ActorStepName(wf.Status.Nodes, &node))
		}
	}
	return nil
}

// actorNodesToRerun returns the Actor nodes that rerun says run again, sorted
// by ID so the refusal is the same on every call.
func actorNodesToRerun(wf *wfv1.Workflow, rerun func(wfv1.NodeStatus) bool) []wfv1.NodeStatus {
	var nodes []wfv1.NodeStatus
	for _, node := range wf.Status.Nodes {
		if node.Type == wfv1.NodeTypeActor && rerun(node) {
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
