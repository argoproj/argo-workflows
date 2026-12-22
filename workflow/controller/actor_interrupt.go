package controller

import (
	"context"
	"time"

	apierr "k8s.io/apimachinery/pkg/api/errors"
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
// On stop, terminate or the workflow deadline, when a Pending step times out
// just as its task is handed out, and when argo-agent's pod fails for good or
// can't be created, the controller does what it does for pods: it ends the
// Actor node at once (endNode, from
// failNodesWithoutCreatedPodsAfterDeadlineOrShutdown, markTimeoutError and
// markTaskSetNodesError), keeping its phase and message, but
// waits for the task's final outputs. Ending the node removes its
// actorDispatch entry from the task set, which is the interrupt: argo-agent
// answers the task's control long-poll with 410, and the executor stops the
// step within its grace period, and reports. With no argo-agent left, neither
// happens, and the wait ends with the backstop below. Like a pod's node
// until its wait container reports, a node whose task is out has a
// TaskResultSynced of false until then (interruptActorNode), so it isn't
// fulfilled, and the workflow's completion, which deletes the task results,
// waits. On stop its template fails meanwhile, as with pods, so an exit
// handler may start. The wait ends with the task's final result, whose
// outputs the node gets (reconcileActorResult); when argo-agent completes the
// result without a phase, as it never handed the task out
// (actorTaskTakenBack); when its actor has crashed or gone, so nothing reports;
// or when the backstop, the grace period plus actorBackstopSlack, passes
// (actorGraceLeft). It is counted from the node's FinishedAt, so a controller
// restart doesn't change it. A task not handed out, and now never to be
// (withdrawActorTask), has nothing to stop or report, so its node is fulfilled
// at once.
//
// The actor stays busy as long, and only then is it settled as any ended
// step's actor is, reverted to its checkpoint or suspended as the step left
// it, and handed a later step's task, such as an exit handler's under stop.
//
// A task that doesn't end by its deadline plus the grace period and
// actorBackstopSlack is ended by the controller, in the kubelet's role: its node
// fails, and its actor is settled the same way.

// actorTaskHandedOut reports whether the actor node's task is out, as far as
// the node records: argo-agent created the task's result, which it does just
// before it hands the task out.
func actorTaskHandedOut(node *wfv1.NodeStatus) bool {
	return isActorNode(node) && node.ActorTask != nil && node.ActorTask.TaskResultUID != ""
}

// withdrawActorTask takes the offered task of the unended actor node, about to
// end, out of the task set, and makes certain whether argo-agent has handed it
// out. It removes the task first and then looks for the task's result, while
// argo-agent creates the result first and then looks for the task, and hands
// it out only if it is still there. So whichever comes first, a task with no
// result here is never handed out, however late argo-agent learns that it left
// the task set. It returns the task's result, if it has one, and whether that
// could not be made certain, so the task may be out.
func (woc *wfOperationCtx) withdrawActorTask(ctx context.Context, node *wfv1.NodeStatus) (*wfv1.WorkflowTaskResult, bool) {
	if result := woc.cachedActorResult(node); result != nil || node.ActorTask == nil || actorTaskHandedOut(node) {
		return result, false
	}
	// A later write of the task set in this operation must not offer it again.
	delete(woc.taskSet, node.ID)
	delete(woc.actorDispatch, node.ID)
	gone := map[string]any{node.ID: nil}
	err := woc.mergePatchTaskSet(ctx, map[string]any{"spec": map[string]any{"tasks": gone, "actorDispatch": gone}})
	if err == nil || apierr.IsNotFound(err) {
		var result *wfv1.WorkflowTaskResult
		result, err = woc.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskResults(woc.wf.Namespace).Get(ctx, node.ID, metav1.GetOptions{})
		switch {
		case err == nil:
			return result, false
		case apierr.IsNotFound(err):
			return nil, false
		}
	}
	woc.log.WithField("nodeID", node.ID).WithError(err).Warn(ctx, "Failed to withdraw the task of an actor step that ends; waiting for its result as if it were out")
	return nil, true
}

// interruptActorNode ends the unended actor node with phase and message, as
// stop, terminate, the workflow deadline, a timeout while Pending or the loss
// of argo-agent's pod does, and if its task is out leaves the node waiting for
// the task's final result. It reports whether the task was out, or may be.
func (woc *wfOperationCtx) interruptActorNode(ctx context.Context, node *wfv1.NodeStatus, phase wfv1.NodePhase, message string) bool {
	if node.Phase.Completed() {
		return true
	}
	result, inDoubt := woc.withdrawActorTask(ctx, node)
	if result != nil {
		// It may have come after this operation read the results: the step
		// may have been handed out, or have ended, first, or argo-agent may
		// already have completed the result as taken back.
		woc.reconcileActorResult(ctx, result)
		current, err := woc.wf.Status.Nodes.Get(node.ID)
		if err != nil || current.Fulfilled() {
			return true
		}
		node = current
	}
	out := inDoubt || actorTaskHandedOut(node)
	if out {
		interrupted := node.DeepCopy()
		// A task that is out runs; markNodePhase lets only a Running node
		// wait for a result.
		interrupted.Phase = wfv1.NodeRunning
		interrupted.TaskResultSynced = new(false)
		interrupted.FinishedAt = metav1.Now()
		woc.wf.Status.Nodes.Set(ctx, node.ID, *interrupted)
		woc.requeueAfter(woc.actorGraceLeft(interrupted))
		woc.log.WithFields(logging.Fields{"nodeID": node.ID, "message": message}).Info(ctx, "Interrupted an actor step; waiting for its final result")
	}
	woc.markNodePhase(ctx, node.Name, phase, message)
	return out
}

// endNode ends the unended node with phase and message, for a reason of the
// workflow's rather than its task's own: a stop, a deadline, a timeout, or the
// loss of argo-agent's pod. The task of an actor node is interrupted
// (interruptActorNode). It reports whether that task was out, or may be, so
// the node waits for its final result, or has it.
func (woc *wfOperationCtx) endNode(ctx context.Context, node *wfv1.NodeStatus, phase wfv1.NodePhase, message string) bool {
	if isActorNode(node) {
		return woc.interruptActorNode(ctx, node, phase, message)
	}
	woc.markNodePhase(ctx, node.Name, phase, message)
	return false
}

// actorNodeInterrupted reports whether the actor node has failed and waits
// for the final result of its interrupted task.
func actorNodeInterrupted(node *wfv1.NodeStatus) bool {
	return isActorNode(node) && node.Phase.Completed() && !node.Fulfilled()
}

// checkInterruptedActorNodes finishes the nodes of the interrupted tasks that
// have not reported in time, or were never handed out.
func (woc *wfOperationCtx) checkInterruptedActorNodes(ctx context.Context) {
	for _, node := range woc.wf.Status.Nodes {
		if !actorNodeInterrupted(&node) {
			continue
		}
		if wait := woc.actorGraceLeft(&node); wait > 0 {
			woc.requeueAfter(wait)
			continue
		}
		woc.finishInterruptedActorNode(ctx, node.ID, "its grace period passed without a final result, or its actor never received its task")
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
// ended by its deadline, plus its grace period and actorBackstopSlack: its
// executor, or argo-agent, is gone or stuck.
func (woc *wfOperationCtx) backstopActorTasks(ctx context.Context) {
	for _, node := range woc.wf.Status.Nodes {
		if node.Phase.Completed() || !actorTaskHandedOut(&node) || node.ActorTask.Deadline == nil {
			continue
		}
		if woc.requeueUntil(node.ActorTask.Deadline.Add(actorGracePeriod + actorBackstopSlack)) {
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
