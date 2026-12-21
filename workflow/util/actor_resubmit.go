package util

import (
	"strconv"

	"github.com/argoproj/argo-workflows/v4/errors"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

// refuseLostActorState refuses an argo resubmit --memoized whose plan keeps
// a step that left its state in the actor of a key. The new workflow has none
// of the old one's actors, so a later step on that key would find no actor,
// or a new empty one. argo resubmit without --memoized always works.
//
// An argo retry needs no such check: the workflow keeps the records of its
// keyed actors, so no step gets an empty actor in place of one that ran.
func refuseLostActorState(wf *wfv1.Workflow, plan resetPlan) error {
	for _, node := range actorSteps(wf, func(node wfv1.NodeStatus) bool {
		// The exit handler is never kept.
		return !plan.toDelete[node.ID] && !isExitHandlerNode(wf, node)
	}) {
		key, ok := usedActorKey(wf, node)
		if !ok {
			continue
		}
		state := "the state of its actor, whose template is not known"
		if key != "" {
			state = "the state of its actor key " + strconv.Quote(key)
		}
		return errors.Errorf(errors.CodeBadRequest, "re-using actor step %q would lose %s. Use argo resubmit without --memoized to run the whole workflow again", ActorStepName(wf.Status.Nodes, &node), state)
	}
	return nil
}

// usedActorKey is the key of the actor that the actor step of node left its
// state in, and true, or false if it left none.
func usedActorKey(wf *wfv1.Workflow, node wfv1.NodeStatus) (string, bool) {
	if node.Type != wfv1.NodeTypeActor {
		// A placeholder's workflow has no record of the actor.
		tmpl := nodeTemplate(wf, node)
		if tmpl == nil || tmpl.Actor == nil {
			return "", true
		}
		return tmpl.Actor.Key, tmpl.Actor.Key != ""
	}
	for _, actor := range wf.Status.Actors {
		// An actor without steps was deleted because the step that created
		// it failed: its key reads as never created.
		if node.ActorTask != nil && actor.Name == node.ActorTask.ActorName && actor.Key != "" && actor.StepCount > 0 {
			return actor.Key, true
		}
	}
	return "", false
}
