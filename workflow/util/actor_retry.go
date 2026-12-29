package util

import (
	"cmp"
	"slices"
	"strings"

	"github.com/argoproj/argo-workflows/v4/errors"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// memoizedActorStep starts the message of the placeholder that a memoized
// resubmit leaves for an actor step it keeps, which tells it from a step that
// its `when` skipped.
const memoizedActorStep = "original actor step"

// isActorStep reports whether node is an actor step, or the placeholder of
// one.
func isActorStep(node wfv1.NodeStatus) bool {
	return node.Type == wfv1.NodeTypeActor ||
		node.Type == wfv1.NodeTypeSkipped && strings.HasPrefix(node.Message, memoizedActorStep+": ")
}

// refuseActorRerun refuses an argo retry or argo resubmit --memoized whose
// plan runs again an actor step with key or forkFrom: such a step needs the
// state of an actor from before it ran, which a re-run does not restore. An
// actor step without them gets a new actor of its own, as a pod step gets a
// new pod, so it is always allowed. What a memoized resubmit keeps is checked
// by refuseLostActorState.
func refuseActorRerun(wf *wfv1.Workflow, plan resetPlan) error {
	return refuseActorNodesRerun(wf, actorSteps(wf, func(node wfv1.NodeStatus) bool {
		return plan.toDelete[node.ID] || plan.toReset[node.ID]
	}))
}

// refuseActorExitHandlerRerun refuses an argo retry of a workflow whose exit
// handler ran an actor step with key or forkFrom, for the same reason: a retry
// always runs the exit handler again, whatever the plan. A memoized resubmit
// needs no such check: its exit handler runs in the new workflow's own actors.
func refuseActorExitHandlerRerun(wf *wfv1.Workflow) error {
	return refuseActorNodesRerun(wf, actorSteps(wf, func(node wfv1.NodeStatus) bool {
		return isExitHandlerNode(wf, node)
	}))
}

// refuseReleasedActorsRetry refuses an argo retry of a workflow that released
// actors when it completed (actorGC Retain). A released actor is final: Argo
// never touches it again, so no step of the workflow may run in it, and which
// steps a retry runs is only known as it runs.
func refuseReleasedActorsRetry(wf *wfv1.Workflow) error {
	for _, actor := range wf.Status.Actors {
		if actor.State == wfv1.ActorReleased {
			return errors.Errorf(errors.CodeBadRequest, "workflow %q released the actor of key %q when it completed (actorGC Retain), and Argo never uses a released actor again. Use argo resubmit to run the workflow again with new actors", wf.Name, actor.Key)
		}
	}
	return nil
}

func refuseActorNodesRerun(wf *wfv1.Workflow, nodes []wfv1.NodeStatus) error {
	for _, node := range nodes {
		if usesSharedActor(wf, node) {
			return errors.Errorf(errors.CodeBadRequest, "re-running actor step %q with actor.key or actor.forkFrom is not supported. Use argo resubmit to run the workflow again", ActorStepName(wf.Status.Nodes, &node))
		}
	}
	return nil
}

// actorSteps returns the nodes of actor steps, and the placeholders of
// memoized ones, that include says, sorted by ID so the refusal is the same on
// every call.
func actorSteps(wf *wfv1.Workflow, include func(wfv1.NodeStatus) bool) []wfv1.NodeStatus {
	var nodes []wfv1.NodeStatus
	for _, node := range wf.Status.Nodes {
		if isActorStep(node) && include(node) {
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

// usesSharedActor reports whether node's actor template has key or forkFrom,
// or can't be found, so may have one.
func usesSharedActor(wf *wfv1.Workflow, node wfv1.NodeStatus) bool {
	tmpl := nodeTemplate(wf, node)
	return tmpl == nil || tmpl.Actor == nil || tmpl.Actor.Key != "" || tmpl.Actor.ForkFrom != ""
}

// nodeTemplate returns the template node ran, or nil if the workflow doesn't
// have it. An inline template has no name to look it up by, so it is taken
// from the step or DAG task of the node's boundary that the node is named after.
func nodeTemplate(wf *wfv1.Workflow, node wfv1.NodeStatus) *wfv1.Template {
	if tmpl := wf.GetTemplateFromSnapshot(wf.GetNodeTemplateKey(&node)); tmpl != nil {
		return tmpl
	}
	boundary, ok := wf.Status.Nodes[node.BoundaryID]
	if !ok {
		return nil
	}
	// A loop's item or a retry's attempt follows the task's name in brackets.
	taskName, _, _ := strings.Cut(strings.TrimPrefix(node.Name, boundary.Name), "(")
	for _, task := range childTasks(nodeTemplate(wf, boundary)) {
		if common.TaskNodeName("", task.Name) == taskName {
			return task.Inline
		}
	}
	return nil
}

// childTasks returns the task names of tmpl's DAG tasks and steps (a step's
// is common.StepTaskName), with their inline templates.
func childTasks(tmpl *wfv1.Template) []wfv1.DAGTask {
	if tmpl == nil {
		return nil
	}
	var tasks []wfv1.DAGTask
	if tmpl.DAG != nil {
		tasks = tmpl.DAG.Tasks
	}
	for i, group := range tmpl.Steps {
		for _, step := range group.Steps {
			tasks = append(tasks, wfv1.DAGTask{Name: common.StepTaskName(i, step.Name), Inline: step.Inline})
		}
	}
	return tasks
}

// HoldsActorTemplate reports whether tmpl is an actor template, or has one
// inline in a step or DAG task, at any depth.
func HoldsActorTemplate(tmpl *wfv1.Template) bool {
	return tmpl != nil && (tmpl.Actor != nil || slices.ContainsFunc(childTasks(tmpl), func(task wfv1.DAGTask) bool { return HoldsActorTemplate(task.Inline) }))
}
