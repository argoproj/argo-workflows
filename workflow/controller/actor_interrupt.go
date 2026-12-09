package controller

import (
	"context"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/intstr"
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
// (failNodesWithoutCreatedPodsAfterDeadlineOrShutdown), and the workflow
// completes without waiting for the task. Failing the node removes its
// actorDispatch entry from the task set, which is the interrupt: argo-agent
// answers the task's control long-poll with 410, and the executor stops the
// step within its grace period. The actor stays busy until the executor
// reports, or the backstop, the grace period plus backstopSlack, passes
// (actorGraceLeft). Only then is it settled as any ended step's actor is,
// reverted to its checkpoint or suspended as the step left it, and handed
// a later step's task, such as an exit handler's under stop. After
// completion it is deleted at the same point, and argo-agent is kept until
// then so the interrupt reaches the executor.
//
// A task that doesn't end by its deadline plus the grace period and
// backstopSlack is ended by the controller, in the kubelet's role: its node
// fails, and its actor is settled the same way.
//
// EXPERIMENTAL and not yet functional. See
// https://github.com/argoproj/argo-workflows/issues/00000

// actorTaskHandedOut reports whether argo-agent has handed the actor node's
// task out: it created the task's result.
func actorTaskHandedOut(node *wfv1.NodeStatus) bool {
	return node.Type == wfv1.NodeTypeActor && node.ActorTask != nil && node.ActorTask.TaskResultUID != ""
}

// backstopActorTasks ends the node of each task that is out and has not
// ended by its deadline, plus its grace period and backstopSlack: its
// executor, or argo-agent, is gone or stuck.
func (woc *wfOperationCtx) backstopActorTasks(ctx context.Context) {
	for _, node := range woc.wf.Status.Nodes {
		if node.Fulfilled() || !actorTaskHandedOut(&node) || node.ActorTask.Deadline == nil {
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
