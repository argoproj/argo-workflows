package controller

import (
	"context"
	"reflect"
	"time"

	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"

	"k8s.io/apimachinery/pkg/selection"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	wfextvv1alpha1 "github.com/argoproj/argo-workflows/v4/pkg/client/informers/externalversions/workflow/v1alpha1"
	envutil "github.com/argoproj/argo-workflows/v4/util/env"
	informerutil "github.com/argoproj/argo-workflows/v4/util/informer"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/indexes"
	"github.com/argoproj/argo-workflows/v4/workflow/dispatch"
)

var (
	workflowReq, _ = labels.NewRequirement(common.LabelKeyWorkflow, selection.Exists, nil)
)

func (wfc *WorkflowController) newWorkflowTaskResultInformer(ctx context.Context) cache.SharedIndexInformer {
	log := logging.RequireLoggerFromContext(ctx)
	labelSelector := labels.NewSelector().
		Add(*workflowReq).
		Add(wfc.instanceIDReq()).
		String()
	log.WithField("labelSelector", labelSelector).
		Info(ctx, "Watching task results")

	// This is a generated function, so we can't change the context.
	//nolint:contextcheck
	informer := wfextvv1alpha1.NewFilteredWorkflowTaskResultInformer(
		wfc.wfclientset,
		wfc.GetManagedNamespace(),
		20*time.Minute,
		cache.Indexers{
			indexes.WorkflowIndex:     indexes.MetaWorkflowIndexFunc,
			indexes.WorkerPodUIDIndex: indexes.MetaNamespaceLabelIndexFunc(common.LabelKeyWorkerPodUID),
		},
		func(options *metav1.ListOptions) {
			options.LabelSelector = labelSelector
			// `ResourceVersion=0` does not honor the `limit` in API calls, which results in making significant List calls
			// without `limit`. For details, see https://github.com/argoproj/argo-workflows/pull/11343
			// Check if ResourceVersion is "0" and reset it to empty string to avoid missing watch event.
			if options.ResourceVersion == "0" {
				options.ResourceVersion = ""
			}
		},
	)
	//nolint:errcheck // the error only happens if the informer was already started, and it hasn't been
	informer.SetTransform(informerutil.StripManagedFields)
	//nolint:errcheck // the error only happens if the informer was stopped, and it hasn't even started (https://github.com/kubernetes/client-go/blob/46588f2726fa3e25b1704d6418190f424f95a990/tools/cache/shared_informer.go#L580)
	informer.AddEventHandler(wfc.taskResultEventHandlers(ctx))
	return informer
}

// taskResultEventHandlers enqueues the result's workflow for every add and
// update, and for the deletion of a pooled task's claim.
func (wfc *WorkflowController) taskResultEventHandlers(ctx context.Context) cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(newObj any) {
			result := newObj.(*wfv1.WorkflowTaskResult)
			workflow := result.Labels[common.LabelKeyWorkflow]
			wfc.wfQueue.AddRateLimited(result.Namespace + "/" + workflow)
		},
		UpdateFunc: func(old, newObj any) {
			wfc.onWorkflowTaskResultUpdate(ctx, old.(*wfv1.WorkflowTaskResult), newObj.(*wfv1.WorkflowTaskResult))
		},
		DeleteFunc: wfc.enqueueWorkflowOfDeletedClaim,
	}
}

// onWorkflowTaskResultUpdate enqueues the result's workflow. If this update
// finalizes the outputs and the node's pod has already finished, it uses the
// completion delay; otherwise the normal rate-limited delay.
func (wfc *WorkflowController) onWorkflowTaskResultUpdate(ctx context.Context, old, result *wfv1.WorkflowTaskResult) {
	key := result.Namespace + "/" + result.Labels[common.LabelKeyWorkflow]
	if wfc.nodeCompletedByTaskResultUpdate(old, result) {
		wfc.enqueueNodeCompletion(ctx, key, result.OwnerReferences)
		return
	}
	wfc.wfQueue.AddRateLimited(key)
}

// nodeCompletedByPodUpdate reports whether this pod update just finished the pod and
// so completes its node, matching when the operator stops waiting: a Failed pod
// completes the node at once, and a Succeeded pod only once its TaskResult has
// its final outputs. Every pod writes a placeholder TaskResult before main runs, so
// a missing one means the TaskResult informer is behind, and the normal delay keeps
// the operator from completing the node without its outputs.
// Adds and deletes, including the relist after a restart, have no oldPod and never count.
func (wfc *WorkflowController) nodeCompletedByPodUpdate(oldPod, newPod *apiv1.Pod) bool {
	if oldPod == nil || podFinished(oldPod) {
		return false
	}
	switch newPod.Status.Phase {
	case apiv1.PodFailed:
		return true
	case apiv1.PodSucceeded:
		return wfc.podOutputsFinalized(newPod)
	default:
		return false
	}
}

// podOutputsFinalized reports whether the pod's TaskResult, named after its node ID,
// is in the informer cache with its final outputs.
func (wfc *WorkflowController) podOutputsFinalized(pod *apiv1.Pod) bool {
	nodeID := pod.Annotations[common.AnnotationKeyNodeID]
	if nodeID == "" || wfc.taskResultInformer == nil {
		return false
	}
	obj, exists, err := wfc.taskResultInformer.GetIndexer().GetByKey(pod.Namespace + "/" + nodeID)
	if err != nil || !exists {
		return false
	}
	return outputsFinalized(obj.(*wfv1.WorkflowTaskResult))
}

// nodeCompletedByTaskResultUpdate reports whether this TaskResult update just
// finalized the outputs while the node's pod has already finished. If the pod is
// gone (evicted, or deleted outside Argo) it returns false.
func (wfc *WorkflowController) nodeCompletedByTaskResultUpdate(old, result *wfv1.WorkflowTaskResult) bool {
	if wfc.PodController == nil {
		return false
	}
	justFinalized := !outputsFinalized(old) && outputsFinalized(result)
	if !justFinalized {
		return false
	}
	// The TaskResult is named after the node ID.
	objs, err := wfc.PodController.GetPodsByIndex(indexes.NodeIDIndex, result.Namespace+"/"+result.Name)
	if err != nil {
		return false
	}
	for _, obj := range objs {
		if pod, ok := obj.(*apiv1.Pod); ok && podFinished(pod) {
			return true
		}
	}
	return false
}

// podFinished reports whether a pod reached Succeeded or Failed. A pod deleted
// before finishing does not count.
func podFinished(pod *apiv1.Pod) bool {
	return pod.Status.Phase == apiv1.PodSucceeded || pod.Status.Phase == apiv1.PodFailed
}

// outputsFinalized reports whether the executor has written the TaskResult's final
// outputs, after main exits, by setting report-outputs-completed to "true".
func outputsFinalized(result *wfv1.WorkflowTaskResult) bool {
	return result.Labels[common.LabelKeyReportOutputsCompleted] == "true"
}

// enqueueWorkflowOfDeletedClaim requeues the workflow of a deleted result if
// it was a pooled task's claim: its worker released it, or it was discarded
// or interrupted. Deleting a pod's result is ignored, since the workflow
// doesn't need to react to it.
func (wfc *WorkflowController) enqueueWorkflowOfDeletedClaim(obj any) {
	result, ok := informerutil.Untombstone(obj).(*wfv1.WorkflowTaskResult)
	if !ok {
		return
	}
	if _, isClaim := dispatch.ClaimFromResult(result); isClaim {
		wfc.enqueueWorkflowFromLabel(result)
	}
}

func recentlyDeletedDuration(ctx context.Context) time.Duration {
	return envutil.LookupEnvDurationOr(ctx, "RECENTLY_DELETED_POD_DURATION", 2*time.Minute)
}

func recentlyDeleted(ctx context.Context, node *wfv1.NodeStatus) bool {
	return time.Since(node.FinishedAt.Time) <= recentlyDeletedDuration(ctx)
}

func taskResultTimeout(ctx context.Context) time.Duration {
	return envutil.LookupEnvDurationOr(ctx, "TASK_RESULT_TIMEOUT_DURATION", 10*time.Minute)
}

// recentlyCompleted reports whether the node is still inside its task-result
// timeout, measured from its finish time. A completed node with no finish
// time — one marked Failed by a workflow shutdown or deadline while its pod
// was still running — counts as inside it: pod assessment stamps the pod's
// finish time when the pod actually ends, and the timer starts then.
func recentlyCompleted(ctx context.Context, node *wfv1.NodeStatus) bool {
	return node.FinishedAt.IsZero() || time.Since(node.FinishedAt.Time) <= taskResultTimeout(ctx)
}

func (woc *wfOperationCtx) taskResultReconciliation(ctx context.Context) {
	objs, _ := woc.controller.taskResultInformer.GetIndexer().ByIndex(indexes.WorkflowIndex, woc.wf.Namespace+"/"+woc.wf.Name)
	woc.log.WithField("numObjs", len(objs)).Info(ctx, "Task-result reconciliation")

	ctx, span := woc.controller.tracing.StartReconcileTaskResults(ctx)
	defer span.End()
	for _, obj := range objs {
		result := obj.(*wfv1.WorkflowTaskResult)
		resultName := result.GetName()

		woc.log.WithField("result", result).Debug(ctx, "task result")
		woc.log.WithField("resultName", resultName).Debug(ctx, "task result name")

		label := result.Labels[common.LabelKeyReportOutputsCompleted]
		_, span := woc.controller.tracing.StartReconcileTaskResult(ctx, resultName, label == "true")
		// A pooled node's result is fenced by the node's ledger before its
		// completed label is read.
		if woc.reconcilePooledResult(ctx, result) {
			span.End()
			continue
		}
		nodeID := result.Name
		old, err := woc.wf.Status.Nodes.Get(nodeID)
		if err != nil {
			span.End()
			continue
		}
		// If the task result is completed, set the state to true.
		switch label {
		case "true":
			woc.log.WithField("resultName", resultName).Debug(ctx, "Marking task result complete")
			woc.wf.Status.MarkTaskResultComplete(ctx, resultName)
		case "false":
			// A result whose final write never arrives keeps the "false"
			// label until the workflow ends. The mark is skipped only for a
			// node the rescue below has already completed — its phase
			// completed and its task-result timeout elapsed: the stale
			// label must not un-sync it again, or it would un-fulfill a
			// finished task and let pod reconciliation's missing-pod path
			// turn a rescued Failed node into "pod deleted" Error once its
			// pod is gone. Every other node is still marked — a completed
			// node that was never marked (the pod informer ran ahead of the
			// task-result informer) is un-synced here rather than letting
			// the workflow end while the executor's write is still pending.
			if !old.Phase.Completed() || recentlyCompleted(ctx, old) {
				woc.log.WithField("resultName", resultName).Debug(ctx, "Marking task result incomplete")
				woc.wf.Status.MarkTaskResultIncomplete(ctx, resultName)
			}
		}
		// old is re-read after the marks: the merge below stores a copy of
		// it over the node, and a pre-mark snapshot would undo the flag the
		// switch just set or cleared.
		old, err = woc.wf.Status.Nodes.Get(nodeID)
		if err != nil {
			span.End()
			continue
		}

		// Decide whether the node is rescued — its result marked completed
		// because it has no chance to be completed — once it has waited out
		// its timeout. The phase is used here to avoid caring about the
		// sync status. The wait does not skip the outputs merge below: a
		// result carrying outputs or progress still merges while waiting.
		rescue := false
		if label == "false" && old.Phase.Completed() {
			podExist := woc.nodePodExist(*old)
			switch {
			case !podExist && recentlyDeleted(ctx, old):
				woc.log.WithField("nodeID", nodeID).Debug(ctx, "Wait for marking task result as completed because pod is recently deleted.")
				// If the pod was deleted, then it is possible that the controller never get another informer message about it.
				// In this case, the workflow will only be requeued after the resync period (20m). This means
				// workflow will not update for 20m. Requeuing here prevents that happening.
				if !woc.requeueUntil(old.FinishedAt.Add(recentlyDeletedDuration(ctx))) {
					woc.requeue()
				}
			case recentlyCompleted(ctx, old):
				// The node completed inside the task-result timeout: the
				// executor's final write may still land, so wait out the
				// rest of it. A completed node with no finish time — failed
				// by a shutdown or deadline while its pod still ran — waits
				// for pod assessment to stamp one, which the pod's own
				// informer event delivers.
				woc.log.WithField("nodeID", nodeID).Debug(ctx, "Wait for marking task result as completed because the node is within the task-result timeout.")
				if old.FinishedAt.IsZero() || !woc.requeueUntil(old.FinishedAt.Add(taskResultTimeout(ctx))) {
					woc.requeue()
				}
			case podExist || old.Completed():
				// Pod reconciliation's missing-pod path ("pod deleted") owns
				// a pod node whose pod is gone, so the rescue only covers a
				// pod node while its pod still exists. A node carrying a
				// legacy completion-map entry has its sync flag unset, so it
				// counts as fulfilled and the missing-pod path skips it; it
				// reaches the mark through old.Completed() once its pod is
				// deleted. A daemoned node without that map is not marked
				// here: the mark below only fires while the node's sync
				// state is incomplete.
				rescue = true
			}
		}
		newNode := old.DeepCopy()
		if result.Outputs.HasOutputs() {
			if newNode.Outputs == nil {
				newNode.Outputs = &wfv1.Outputs{}
			}
			result.Outputs.DeepCopyInto(newNode.Outputs)               // preserve any existing values
			if old.Outputs != nil && newNode.Outputs.ExitCode == nil { // prevent overwriting of ExitCode
				newNode.Outputs.ExitCode = old.Outputs.ExitCode
			}
		}
		if result.Progress.IsValid() {
			newNode.Progress = result.Progress
		}
		if !reflect.DeepEqual(old, newNode) {
			woc.log.
				WithField("nodeID", nodeID).
				Debug(ctx, "task-result changed")
			woc.wf.Status.Nodes.Set(ctx, nodeID, *newNode)
			woc.updated = true
		}
		if rescue && woc.wf.Status.IsTaskResultIncomplete(nodeID) {
			// Mark after the merge: newNode is rebuilt from the pre-mark
			// snapshot, so a result carrying outputs or progress would store
			// TaskResultSynced=false again and undo the rescue. The mark
			// covers either store of the sync state — the node's flag or a
			// legacy completion-map entry, in which a false value keeps
			// TaskResultsInProgress() true and markWorkflowPhase refuses to
			// complete the workflow — and it must persist even when it is
			// the pass's only change.
			woc.log.WithField("nodeID", nodeID).Info(ctx, "Marking task result as completed because it has no chance to be completed.")
			woc.wf.Status.MarkTaskResultComplete(ctx, nodeID)
			woc.updated = true
		}
		span.End()
	}
	woc.releasePooledTasks(ctx)
	// operate does no more processing on a completed workflow, as it could
	// corrupt it, but this runs first; its pooled nodes are left alone too.
	if woc.wf.Labels[common.LabelKeyCompleted] != "true" {
		woc.checkPooledTasks(ctx)
		woc.checkEndedPooledTasks(ctx)
	}
}
