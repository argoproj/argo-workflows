package controller

import (
	"context"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/intstr"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// An actor step's task ends on its own when it is out: its executor
// enforces the task's one absolute deadline (the workflow deadline, the
// retryStrategy's maxDuration, the template's timeout and
// activeDeadlineSeconds) and reports the step Failed with
// common.DeadlineExceededMessage.
//
// On stop, terminate or the workflow deadline the controller does what it
// does for pods: it fails the Actor node at once
// (failNodesWithoutCreatedPodsAfterDeadlineOrShutdown), keeping its phase and
// message, but waits for the task's final outputs. Failing the node removes
// its actorDispatch entry from the task set, which is the interrupt:
// argo-agent answers the task's control long-poll with 410, and the executor
// stops the step within its grace period, and reports. Like a pod's node
// until its wait container reports, a node whose task is out has a
// TaskResultSynced of false until then (interruptActorNode), so it isn't
// fulfilled, and the workflow's completion, which deletes the task results,
// waits. On stop its template fails meanwhile, as with pods, so an exit
// handler may start. The wait ends with the task's final result, whose
// outputs the node gets (reconcileActorResult); when its actor has crashed or
// gone, so nothing reports; or when the backstop, the grace period plus
// backstopSlack, passes (actorGraceLeft). It is counted from the node's
// FinishedAt, so a controller restart doesn't change it. A task not handed
// out has nothing to stop or report, so its node is fulfilled at once.
//
// The actor stays busy as long, and only then is it settled as any ended
// step's actor is, reverted to its checkpoint or suspended as the step left
// it, and handed a later step's task, such as an exit handler's under stop.
//
// A task that doesn't end by its deadline plus the grace period and
// backstopSlack is ended by the controller, in the kubelet's role: its node
// fails, and its actor is settled the same way.

// actorTaskHandedOut reports whether argo-agent has handed the actor node's
// task out: it created the task's result.
func actorTaskHandedOut(node *wfv1.NodeStatus) bool {
	return node.Type == wfv1.NodeTypeActor && node.ActorTask != nil && node.ActorTask.TaskResultUID != ""
}

// interruptActorNode fails the unended actor node with message, as stop,
// terminate or the workflow deadline does, and if its task is out leaves the
// node waiting for the task's final result.
func (woc *wfOperationCtx) interruptActorNode(ctx context.Context, node *wfv1.NodeStatus, message string) {
	if node.Phase.Completed() {
		return
	}
	if result := woc.cachedActorResult(node); result != nil {
		// It may have come after this operation read the results: the step
		// may have been handed out, or have ended, first.
		woc.reconcileActorResult(ctx, result)
		current, err := woc.wf.Status.Nodes.Get(node.ID)
		if err != nil || current.Fulfilled() {
			return
		}
		node = current
	}
	if actorTaskHandedOut(node) {
		interrupted := node.DeepCopy()
		interrupted.TaskResultSynced = new(false)
		interrupted.FinishedAt = metav1.Now()
		woc.wf.Status.Nodes.Set(ctx, node.ID, *interrupted)
		woc.requeueAfter(woc.actorGraceLeft(interrupted))
		woc.log.WithFields(logging.Fields{"nodeID": node.ID, "message": message}).Info(ctx, "Interrupted an actor step; waiting for its final result")
	}
	woc.markNodePhase(ctx, node.Name, wfv1.NodeFailed, message)
}

// actorNodeInterrupted reports whether the actor node has failed and waits
// for the final result of its interrupted task.
func actorNodeInterrupted(node *wfv1.NodeStatus) bool {
	return node.Type == wfv1.NodeTypeActor && node.Phase.Completed() && !node.Fulfilled()
}

// checkInterruptedActorNodes finishes the nodes of the interrupted tasks that
// have not reported in time.
func (woc *wfOperationCtx) checkInterruptedActorNodes(ctx context.Context) {
	for _, node := range woc.wf.Status.Nodes {
		if !actorNodeInterrupted(&node) {
			continue
		}
		if wait := woc.actorGraceLeft(&node); wait > 0 {
			woc.requeueAfter(wait)
			continue
		}
		woc.finishInterruptedActorNode(ctx, node.ID, "its grace period passed without a final result")
	}
}

// finishInterruptedActorNode fulfills the interrupted actor node nodeID, for
// the reason why: it waits for its task's result no more.
func (woc *wfOperationCtx) finishInterruptedActorNode(ctx context.Context, nodeID, why string) {
	woc.wf.Status.MarkTaskResultComplete(ctx, nodeID)
	woc.updated = true
	woc.log.WithFields(logging.Fields{"nodeID": nodeID, "reason": why}).Info(ctx, "Interrupted actor step finished")
}

// backstopActorTasks ends the node of each task that is out and has not
// ended by its deadline, plus its grace period and backstopSlack: its
// executor, or argo-agent, is gone or stuck.
func (woc *wfOperationCtx) backstopActorTasks(ctx context.Context) {
	for _, node := range woc.wf.Status.Nodes {
		if node.Phase.Completed() || !actorTaskHandedOut(&node) || node.ActorTask.Deadline == nil {
			continue
		}
		at := node.ActorTask.Deadline.Add(woc.actorSettings.gracePeriod + woc.actorSettings.backstopSlack)
		if wait := time.Until(at); wait > 0 {
			woc.requeueAfter(wait)
			continue
		}
		woc.log.WithField("nodeID", node.ID).Warn(ctx, "Actor task did not end in time; ending its node without it")
		woc.endActorNode(ctx, &node, wfv1.NodeFailed, common.DeadlineExceededMessage)
	}
}

// actorTaskDeadline is the absolute deadline of the actor node's task, as
// the executor enforces it: the earliest of the workflow deadline, which an
// exit handler ignores, the retryStrategy's maxDuration, the template's
// timeout from when the node started, and its activeDeadlineSeconds from
// now, when the task is offered. nil means none.
func actorTaskDeadline(workflowDeadline *time.Time, tmpl *wfv1.Template, node *wfv1.NodeStatus, opts *executeTemplateOpts, now time.Time) *metav1.Time {
	timeoutDeadline, _, err := templateTimeoutDeadlines(tmpl, node, now.UTC())
	if err != nil {
		// checkTemplateTimeouts ends a node pending past its timeout.
		timeoutDeadline = nil
	}
	if seconds, err := intstr.Int64(tmpl.ActiveDeadlineSeconds); err == nil && seconds != nil {
		at := now.Add(time.Duration(*seconds) * time.Second)
		timeoutDeadline = earliest(timeoutDeadline, &at)
	}
	return pooledTaskDeadline(taskDeadline(workflowDeadline, opts.executionDeadline, opts.onExitTemplate), timeoutDeadline)
}
