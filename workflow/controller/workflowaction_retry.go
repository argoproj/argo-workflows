package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/upper/db/v4"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/pager"
	"k8s.io/client-go/util/workqueue"

	"github.com/argoproj/argo-workflows/v4/persist/sqldb"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/indexes"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
)

// A Retry acts on a completed workflow, which no other action does and which operate() must not
// run on. processNextItem applies it instead, under the same workflow key lock, by writing the
// reset workflow back as incomplete. The informer then admits it like any other workflow that
// becomes incomplete, through the queue and the throttler. Only a Retry that asks for an archived
// workflow differs, see retryArchivedWorkflow.

// minReplacedPodsPollDelay and maxReplacedPodsPollDelay bound replacedPodsPollDelay.
const (
	minReplacedPodsPollDelay = time.Second
	maxReplacedPodsPollDelay = 30 * time.Second
)

// errReplacedPodsRemain means a Retry has to wait for the pods it replaces to be deleted.
var errReplacedPodsRemain = errors.New("waiting for the pods it replaces to be deleted")

// errRecreatedNodesLost means the offloaded nodes of a recreated workflow were garbage collected
// before they were stored under its UID, as they can be after a long outage.
var errRecreatedNodesLost = errors.New("the recreated workflow's nodes are lost")

// replacedPodsPollDelay is how long a Retry waits before it looks for those pods again. A completed
// workflow's pods have mostly left the pod informer, so nothing signals their end. Most are gone
// within seconds, and one that isn't may take for ever, so it looks ever less often: each time, it
// reads the whole workflow and lists its pods.
func replacedPodsPollDelay(a *wfv1.WorkflowAction) time.Duration {
	return min(max(time.Since(a.CreationTimestamp.Time)/10, minReplacedPodsPollDelay), maxReplacedPodsPollDelay)
}

// retryFailure is why a Retry can never be applied. Any other error means it has to wait.
type retryFailure struct {
	reason string
	err    error
}

func (f *retryFailure) Error() string { return f.err.Error() }
func (f *retryFailure) Unwrap() error { return f.err }

// retryError classifies the error of a request a Retry makes: one that may succeed later is
// returned as it is, and any other as an internal failure.
func retryError(ctx context.Context, doing string, err error) error {
	wrapped := fmt.Errorf("failed to %s: %w", doing, err)
	if apierr.IsConflict(err) || errorsutil.IsTransientErr(ctx, err) {
		return wrapped
	}
	return &retryFailure{wfv1.WorkflowActionReasonInternalError, wrapped}
}

// readError classifies the error of reading a workflow or its nodes from the database: what is
// missing, corrupted, or no longer configured won't be there later either. Any other error is not an
// answer, so the Retry waits for one.
func readError(doing string, err error) error {
	wrapped := fmt.Errorf("failed to %s: %w", doing, err)
	_, invalid := errors.AsType[*json.SyntaxError](err)
	_, mistyped := errors.AsType[*json.UnmarshalTypeError](err)
	if invalid || mistyped || errors.Is(err, db.ErrNoMoreRows) || errors.Is(err, sqldb.ErrOffloadNotSupported) {
		return &retryFailure{wfv1.WorkflowActionReasonInternalError, wrapped}
	}
	return wrapped
}

// waitToRetry queues key to be looked at again if a Retry has to wait because of err, and
// otherwise returns the failure that err is.
func (wfc *WorkflowController) waitToRetry(ctx context.Context, a *wfv1.WorkflowAction, err error, queue workqueue.TypedRateLimitingInterface[string], key string) *retryFailure {
	if failure, ok := errors.AsType[*retryFailure](err); ok {
		return failure
	}
	logging.RequireLoggerFromContext(ctx).WithError(err).Info(ctx, "Retry is waiting")
	if errors.Is(err, errReplacedPodsRemain) {
		wfc.recordRetryWaiting(ctx, a, err)
		queue.AddAfter(key, replacedPodsPollDelay(a))
	} else {
		queue.AddRateLimited(key)
	}
	return nil
}

// recordRetryWaiting tells the user that a Retry waits for pods, which may take for ever. It is an
// Event, of which the recorder counts repeats, as the action's status must not be written before the
// outcome is: that would change its resource version, which orders actions of the same second.
func (wfc *WorkflowController) recordRetryWaiting(ctx context.Context, a *wfv1.WorkflowAction, waiting error) {
	wfc.eventRecorderManager.Get(ctx, a.Namespace).Event(a, apiv1.EventTypeNormal, "WorkflowActionWaiting",
		fmt.Sprintf("%s of workflow %s is %s", a.Spec.Action, a.Spec.WorkflowRef.Name, waiting))
}

// completedActionReconciliation settles the pending actions of a completed workflow in order.
// Only a Retry can act on one, so the others fail, up to the first Retry that is applied, or that
// is valid but has to wait: those after it are for the retried run, and are left pending. It
// returns true in that case, and the workflow must not be processed any further now.
func (wfc *WorkflowController) completedActionReconciliation(ctx context.Context, key string, un *unstructured.Unstructured) bool {
	for _, a := range wfc.pendingActionsFor(un.GetNamespace(), un.GetName()) {
		switch {
		case wfc.settleWithoutApplying(ctx, a, un):
		case a.Spec.Action != wfv1.ActionTypeRetry:
			wfc.failActionOutcome(ctx, a, wfv1.WorkflowActionReasonWorkflowCompleted, completedWorkflowMessage(a))
		case un.GetDeletionTimestamp() != nil:
			// held by a finalizer, it would run again only to be deleted once it completed
			wfc.failActionOutcome(ctx, a, wfv1.WorkflowActionReasonWorkflowNotFound, fmt.Sprintf("workflow %q is being deleted", un.GetName()))
		case retriesArchived(a):
			// If this waited here for pods, and the user deleted the workflow meanwhile, it would
			// recreate the workflow and run it again. The server refuses it too.
			live, err := wfc.wfclientset.ArgoprojV1alpha1().Workflows(un.GetNamespace()).Get(ctx, un.GetName(), metav1.GetOptions{})
			if err != nil || live.UID != un.GetUID() {
				// if it is gone, the binder recreates it once the informer has seen that
				logging.RequireLoggerFromContext(ctx).WithField("workflowaction", a.Name).WithError(err).Info(ctx, "Retry is waiting: failed to get the workflow the informer holds")
				wfc.wfQueue.AddRateLimited(key)
				return true
			}
			wfc.failActionOutcome(ctx, a, wfv1.WorkflowActionReasonInvalidAction, fmt.Sprintf("workflow %q is still in the cluster; to retry it, don't set retry.archived", un.GetName()))
		default:
			pending, err := wfc.actionStillPending(ctx, a)
			if err != nil {
				logging.RequireLoggerFromContext(ctx).WithField("workflowaction", a.Name).WithError(err).Info(ctx, "Retry is waiting: failed to get the action")
				wfc.wfQueue.AddRateLimited(key)
				return true
			}
			if !pending {
				continue
			}
			failure := wfc.retryCompletedWorkflow(ctx, key, un, a)
			if failure == nil {
				return true
			}
			wfc.failActionOutcome(ctx, a, failure.reason, failure.Error())
		}
	}
	return false
}

// retryCompletedWorkflow applies a Retry to the completed workflow un. It returns nil if the Retry
// was applied, or has to wait and will be looked at again. The workflow is not written until the
// pods the retry replaces are gone, and a replay after a crash at any point is harmless: their
// deletion is idempotent, and the write that resets the workflow records the action as applied.
func (wfc *WorkflowController) retryCompletedWorkflow(ctx context.Context, key string, un *unstructured.Unstructured, a *wfv1.WorkflowAction) *retryFailure {
	ctx, _ = logging.RequireLoggerFromContext(ctx).WithFields(logging.Fields{"workflow": key, "workflowaction": a.Name}).InContext(ctx)
	wf, err := util.FromUnstructured(un)
	if err != nil {
		return &retryFailure{wfv1.WorkflowActionReasonInvalidAction, fmt.Errorf("cannot unmarshal workflow: %w", err)}
	}
	retried, err := wfc.prepareRetry(ctx, wf, a)
	if err != nil {
		return wfc.waitToRetry(ctx, a, err, wfc.wfQueue, key)
	}
	updated, err := wfc.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Update(ctx, retried, metav1.UpdateOptions{})
	if apierr.IsNotFound(err) {
		return &retryFailure{wfv1.WorkflowActionReasonWorkflowNotFound, errors.New(deletedWorkflowMessage(a))}
	}
	if err != nil {
		return wfc.waitToRetry(ctx, a, retryError(ctx, "write workflow", err), wfc.wfQueue, key)
	}
	wfc.retryWritten(ctx, updated, a)
	return nil
}

// retriesArchived reports whether an action is a Retry that asks for its workflow to be recreated
// from the archive. Otherwise a workflow that isn't in the cluster is not to be retried, even if it
// is archived: it may have been deleted while the Retry was pending, and must not come back and run.
func retriesArchived(a *wfv1.WorkflowAction) bool {
	return a.Spec.Action == wfv1.ActionTypeRetry && a.Spec.Retry != nil && a.Spec.Retry.Archived
}

// retryArchivedWorkflow applies a Retry of an archived workflow that the informer does not hold: it
// recreates the workflow, incomplete. It runs on the action's key, as
// there is no workflow to queue, and takes the workflow's key lock, so that the controller does not
// reconcile the new workflow before its offloaded nodes are stored.
func (wfc *WorkflowController) retryArchivedWorkflow(ctx context.Context, actionKey string, a *wfv1.WorkflowAction) {
	wfKey := indexes.WorkflowIndexValue(a.Namespace, a.Spec.WorkflowRef.Name)
	ctx, _ = logging.RequireLoggerFromContext(ctx).WithFields(logging.Fields{"workflow": wfKey, "workflowaction": a.Name}).InContext(ctx)
	wfc.workflowKeyLock.Lock(wfKey)
	defer wfc.workflowKeyLock.Unlock(wfKey)

	pending, err := wfc.actionStillPending(ctx, a)
	if err == nil && !pending {
		wfc.wfActionQueue.Forget(actionKey)
		return
	}
	var created *wfv1.Workflow
	if err == nil {
		created, err = wfc.recreateArchivedWorkflow(ctx, a)
	}
	if err != nil {
		failure := wfc.waitToRetry(ctx, a, err, wfc.wfActionQueue, actionKey)
		if failure == nil {
			return
		}
		wfc.failActionOutcome(ctx, a, failure.reason, failure.Error())
	} else {
		wfc.retryWritten(ctx, created, a)
	}
	wfc.wfActionQueue.Forget(actionKey)
}

// recreateArchivedWorkflow returns the workflow a Retry recreated from the archive, whether now or
// in an earlier attempt that did not get to record the outcome. The controller can read its nodes.
func (wfc *WorkflowController) recreateArchivedWorkflow(ctx context.Context, a *wfv1.WorkflowAction) (*wfv1.Workflow, error) {
	namespace, ref := a.Namespace, a.Spec.WorkflowRef
	wfIf := wfc.wfclientset.ArgoprojV1alpha1().Workflows(namespace)
	live, err := wfIf.Get(ctx, ref.Name, metav1.GetOptions{})
	switch {
	case err == nil && slices.Contains(live.Status.AppliedActions, string(a.UID)):
		stored, storeErr := wfc.storeRecreatedNodes(ctx, live)
		if errors.Is(storeErr, errRecreatedNodesLost) {
			// the workflow never ran, so start over with it
			err = wfIf.Delete(ctx, live.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &live.UID}})
			if err != nil && !apierr.IsNotFound(err) {
				return nil, fmt.Errorf("failed to delete the recreated workflow, whose nodes are lost: %w", err)
			}
			return nil, fmt.Errorf("%w, starting over", storeErr)
		}
		return stored, storeErr
	case err == nil && live.UID == ref.UID && time.Since(a.CreationTimestamp.Time) < actionBindGracePeriod:
		return nil, errors.New("the workflow informer does not hold the workflow yet")
	case err == nil && live.UID == ref.UID:
		// not lag: the informer holds only workflows with this controller's instance ID
		return nil, &retryFailure{wfv1.WorkflowActionReasonWorkflowNotFound, fmt.Errorf("workflow %q is not managed by this controller", ref.Name)}
	case err == nil:
		return nil, &retryFailure{wfv1.WorkflowActionReasonWorkflowNotFound, errors.New(uidMismatchMessage(a, live.UID))}
	case !apierr.IsNotFound(err):
		return nil, retryError(ctx, "get workflow", err)
	}

	// The archive finds a workflow by UID alone. One of another namespace or name gets the same
	// answer as none at all, so as not to confirm to the action's creator that it exists.
	notFound := &retryFailure{
		wfv1.WorkflowActionReasonWorkflowNotFound,
		fmt.Errorf("workflow %q with uid %q not found", indexes.WorkflowIndexValue(namespace, ref.Name), ref.UID),
	}
	if !wfc.wfArchive.IsEnabled() {
		return nil, notFound
	}
	archived, err := wfc.wfArchive.GetWorkflow(ctx, string(ref.UID), "", "")
	if err != nil {
		return nil, readError("read the workflow from the archive", err)
	}
	if archived == nil || archived.Namespace != namespace || archived.Name != ref.Name {
		return nil, notFound
	}

	retried, err := wfc.prepareRetry(ctx, archived, a)
	if err != nil {
		return nil, err
	}
	retried.UID, retried.ResourceVersion = "", ""
	delete(retried.Annotations, common.AnnotationKeyOffloadedNodesUID)
	if retried.Status.IsOffloadNodeStatus() {
		// Dehydrating it stored its nodes under the archived UID, and it only gets its own now. Until
		// they are stored under that too, it isn't reconciled (see awaitingOffloadedNodes).
		metav1.SetMetaDataAnnotation(&retried.ObjectMeta, common.AnnotationKeyOffloadedNodesUID, string(ref.UID))
	}
	created, err := wfIf.Create(ctx, retried, metav1.CreateOptions{})
	if apierr.IsAlreadyExists(err) {
		return nil, fmt.Errorf("the name was taken since it was looked up: %w", err)
	}
	if err != nil {
		return nil, retryError(ctx, "recreate workflow", err)
	}
	return wfc.storeRecreatedNodes(ctx, created)
}

// storeRecreatedNodes makes sure that the offloaded nodes of wf, which a Retry recreated, are stored
// under its UID, and returns wf, updated to say so. Offloaded nodes are stored by UID, and wf only got
// its own when it was created, so until then its annotation names the UID that they are stored under.
func (wfc *WorkflowController) storeRecreatedNodes(ctx context.Context, wf *wfv1.Workflow) (*wfv1.Workflow, error) {
	archivedUID := wf.Annotations[common.AnnotationKeyOffloadedNodesUID]
	if archivedUID == "" || !wf.Status.IsOffloadNodeStatus() {
		return wf, nil
	}
	version := wf.Status.OffloadNodeStatusVersion
	_, err := wfc.offloadNodeStatusRepo.Get(ctx, string(wf.UID), version)
	if errors.Is(err, db.ErrNoMoreRows) {
		// anyone who can write the workflow can write the annotation, so it must not reach the nodes
		// of another namespace
		var nodes wfv1.Nodes
		nodes, err = wfc.offloadNodeStatusRepo.GetInNamespace(ctx, archivedUID, wf.Namespace, version)
		if errors.Is(err, db.ErrNoMoreRows) {
			return nil, errRecreatedNodesLost
		}
		if err == nil {
			if _, err = wfc.offloadNodeStatusRepo.Save(ctx, string(wf.UID), wf.Namespace, nodes); err != nil {
				return nil, fmt.Errorf("failed to store the recreated workflow's nodes: %w", err)
			}
		}
	}
	if errors.Is(err, sqldb.ErrOffloadNotSupported) {
		// the nodes are still there, for when offloading is configured again
		return nil, fmt.Errorf("failed to read the recreated workflow's nodes: %w", err)
	}
	if err != nil {
		return nil, readError("read the recreated workflow's nodes", err)
	}
	stored := wf.DeepCopy()
	delete(stored.Annotations, common.AnnotationKeyOffloadedNodesUID)
	stored, err = wfc.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Update(ctx, stored, metav1.UpdateOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to record that the recreated workflow's nodes are stored: %w", err)
	}
	return stored, nil
}

// recreatedBy reports whether wf, whose appliedActions name a, is a workflow that the Retry a
// recreated from the archive. That it was recreated does not yet mean that it can run.
func recreatedBy(a *wfv1.WorkflowAction, wf metav1.Object) bool {
	return a.Spec.Action == wfv1.ActionTypeRetry && !actionTargets(a, wf.GetUID())
}

// settleAppliedAction settles a pending action that the workflow un records as applied. It
// succeeded, unless it is a Retry that recreated un, which is for retryArchivedWorkflow to finish.
func (wfc *WorkflowController) settleAppliedAction(ctx context.Context, a *wfv1.WorkflowAction, un *unstructured.Unstructured) {
	if recreatedBy(a, un) {
		wfc.enqueueAction(a)
		return
	}
	wfc.recordActionOutcome(ctx, a, wfv1.WorkflowActionSucceeded, "", "", nil)
}

// awaitingOffloadedNodes reports whether the workflow un was recreated by a Retry, and its offloaded
// nodes were yet to be stored, and if so sees to it that they are. Reconciling the workflow would fail
// it, as the controller could not read them. The Retry does it while it is pending, and otherwise, as
// when the user has deleted it, this does.
func (wfc *WorkflowController) awaitingOffloadedNodes(ctx context.Context, key string, un *unstructured.Unstructured) bool {
	version, _, _ := unstructured.NestedString(un.Object, "status", "offloadNodeStatusVersion")
	if version == "" || un.GetAnnotations()[common.AnnotationKeyOffloadedNodesUID] == "" || common.UnstructuredHasCompletedLabel(un) {
		return false
	}
	for _, a := range wfc.pendingActionsFor(un.GetNamespace(), un.GetName()) {
		if actionApplied(a, un) && recreatedBy(a, un) {
			wfc.enqueueAction(a)
			wfc.wfQueue.AddAfter(key, time.Second)
			return true
		}
	}
	log := logging.RequireLoggerFromContext(ctx).WithField("workflow", key)
	wf, err := util.FromUnstructured(un)
	if err != nil {
		return false // reconciling it reports why
	}
	stored, err := wfc.storeRecreatedNodes(ctx, wf)
	if _, failed := errors.AsType[*retryFailure](err); failed || errors.Is(err, errRecreatedNodesLost) {
		log.WithError(err).Error(ctx, "Cannot store the recreated workflow's nodes")
		return false // and reconciling it fails it, as its nodes can't be read
	}
	if err != nil {
		log.WithError(err).Info(ctx, "Recreated workflow is waiting for its nodes to be stored")
		wfc.wfQueue.AddRateLimited(key)
		return true
	}
	// the informer queues the workflow once it sees this write
	wfc.recordWorkflowWrite(stored)
	return true
}

// actionStillPending reports whether a, which the informer holds as pending, is. The informer may
// lag behind an outcome the controller recorded, and a Retry can't be undone.
func (wfc *WorkflowController) actionStillPending(ctx context.Context, a *wfv1.WorkflowAction) (bool, error) {
	latest, err := wfc.wfclientset.ArgoprojV1alpha1().WorkflowActions(a.Namespace).Get(ctx, a.Name, metav1.GetOptions{})
	if apierr.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to get the action: %w", err)
	}
	return latest.UID == a.UID && !latest.Status.Fulfilled(), nil
}

// prepareRetry returns the workflow that a Retry of wf has to store, dehydrated. An error that isn't
// a retryFailure means the Retry has to wait. The workflow isn't written, but the pods that are in
// the way are deleted, once nothing about the workflow can fail the Retry.
func (wfc *WorkflowController) prepareRetry(ctx context.Context, wf *wfv1.Workflow, a *wfv1.WorkflowAction) (*wfv1.Workflow, error) {
	offloaded := wf.Status.IsOffloadNodeStatus()
	if err := wfc.hydrator.Hydrate(ctx, wf); err != nil {
		err = readError("hydrate workflow", err)
		if !offloaded {
			// the nodes can't be unpacked, however long the Retry waits
			err = &retryFailure{wfv1.WorkflowActionReasonInternalError, err}
		}
		return nil, err
	}
	retried, podNames, err := formulateRetry(ctx, wf, a.Spec.Retry)
	if err != nil {
		return nil, err
	}
	retried.Status.AppliedActions = append(stillPending(retried.Status.AppliedActions, wfc.pendingActionsFor(wf.Namespace, wf.Name)), string(a.UID))
	copyActorLabels(retried, a)
	canOffload := wfc.offloadNodeStatusRepo != nil && wfc.offloadNodeStatusRepo.IsEnabled()
	if !canOffload {
		if err = wfc.hydrator.Dehydrate(ctx, retried); err != nil {
			// too large, with nowhere to offload to
			return nil, &retryFailure{wfv1.WorkflowActionReasonInternalError, fmt.Errorf("failed to dehydrate workflow: %w", err)}
		}
	}
	remaining, err := wfc.remainingPod(ctx, wf, podNames)
	if err != nil {
		return nil, retryError(ctx, "list the workflow's pods", err)
	}
	if remaining != "" {
		return nil, fmt.Errorf("%w, such as %s", errReplacedPodsRemain, remaining)
	}
	if canOffload {
		// only now, as each look at the pods would store the nodes again
		if err = wfc.hydrator.Dehydrate(ctx, retried); err != nil {
			return nil, fmt.Errorf("failed to dehydrate workflow: %w", err)
		}
	}
	return retried, nil
}

// formulateRetry works out the retry of a hydrated workflow, and the names of the pods it replaces.
// This walks a status that anyone who can write the workflow may have written, outside of
// operate() and its recovery, so a panic must not take the controller down, now and after every
// restart.
func formulateRetry(ctx context.Context, wf *wfv1.Workflow, retry *wfv1.RetryAction) (retried *wfv1.Workflow, podNames []string, err error) {
	defer func() {
		if r := recover(); r != nil {
			logging.RequireLoggerFromContext(ctx).WithFields(logging.Fields{"stack": string(debug.Stack()), "r": r}).Error(ctx, "Recovered from panic")
			err = &retryFailure{wfv1.WorkflowActionReasonInternalError, fmt.Errorf("cannot work out what to retry: %v", r)}
		}
	}()
	if retry == nil {
		retry = &wfv1.RetryAction{}
	}
	parameters, err := retryParameters(retry)
	if err == nil {
		retried, podNames, err = util.FormulateRetryWorkflow(ctx, wf, retry.RestartSuccessful, retry.NodeFieldSelector, parameters)
	}
	if err != nil {
		return nil, nil, &retryFailure{wfv1.WorkflowActionReasonInvalidAction, err}
	}
	return retried, podNames, nil
}

// retryWritten records a Retry whose effect, the workflow wf, has been written.
func (wfc *WorkflowController) retryWritten(ctx context.Context, wf *wfv1.Workflow, a *wfv1.WorkflowAction) {
	logging.RequireLoggerFromContext(ctx).Info(ctx, "Retried workflow")
	wfc.recordWorkflowWrite(wf)
	wfc.recordActionOutcome(ctx, a, wfv1.WorkflowActionSucceeded, "", "", resultingWorkflow(a, wf))
	wfc.eventRecorderManager.Get(ctx, wf.Namespace).Event(wf, apiv1.EventTypeNormal, "WorkflowActionApplied", appliedActionMessage(a))
}

// remainingPod returns the name of the first of podNames, pods of wf, that still exists, or "" if none
// does, and queues the deletion of all that do. Pod names are deterministic, so a retried step's new
// pod takes the name of the one it replaces: while that still exists, the controller would take it
// for the new pod, and the step would fail again without running.
func (wfc *WorkflowController) remainingPod(ctx context.Context, wf *wfv1.Workflow, podNames []string) (string, error) {
	if len(podNames) == 0 {
		return "", nil
	}
	podNames = slices.Sorted(slices.Values(podNames))
	// List, unlike the pager's other methods, starts again if the pages expire while it reads them
	pods, _, err := pager.New(pager.SimplePageFunc(func(options metav1.ListOptions) (runtime.Object, error) {
		return wfc.kubeclientset.CoreV1().Pods(wf.Namespace).List(ctx, options)
	})).List(ctx, metav1.ListOptions{LabelSelector: common.LabelKeyWorkflow + "=" + wf.Name})
	if err != nil {
		return "", err
	}
	remaining := ""
	err = meta.EachListItem(pods, func(obj runtime.Object) error {
		pod, ok := obj.(*apiv1.Pod)
		if !ok {
			return fmt.Errorf("listed a %T instead of a pod", obj)
		}
		if _, replaced := slices.BinarySearch(podNames, pod.Name); !replaced {
			return nil
		}
		if remaining == "" || pod.Name < remaining {
			remaining = pod.Name
		}
		// the cleanup also removes our finalizer, which a terminating pod may be waiting on
		if pod.DeletionTimestamp == nil || slices.Contains(pod.Finalizers, common.FinalizerPodStatus) {
			wfc.PodController.DeletePodByUID(ctx, pod.Namespace, pod.Name, string(pod.UID))
		}
		return nil
	})
	if err != nil || remaining != "" {
		return remaining, err
	}
	// the informer, which the controller looks for existing pods in, may lag the API server
	for _, name := range podNames {
		pod, err := wfc.PodController.GetPod(wf.Namespace, name)
		if err != nil {
			return "", err
		}
		if pod != nil {
			return name, nil
		}
	}
	return "", nil
}

// retryParameters returns the parameter overrides in the NAME=VALUE form that
// FormulateRetryWorkflow takes, sorted by name, or nil if there are none.
func retryParameters(retry *wfv1.RetryAction) ([]string, error) {
	var parameters []string
	for _, name := range slices.Sorted(maps.Keys(retry.Parameters)) {
		if strings.Contains(name, "=") {
			// it would be read back as another name, and the rest of it as part of the value
			return nil, fmt.Errorf("%q is not a parameter name", name)
		}
		parameters = append(parameters, name+"="+retry.Parameters[name])
	}
	return parameters, nil
}

// resultingWorkflow returns what an applied action reports as its status.resultingWorkflow: wf, if
// a Retry recreated it from the archive.
func resultingWorkflow(a *wfv1.WorkflowAction, wf metav1.Object) *wfv1.WorkflowActionRef {
	if !recreatedBy(a, wf) {
		return nil
	}
	return &wfv1.WorkflowActionRef{Name: wf.GetName(), UID: wf.GetUID()}
}

// olderRetryPending reports whether a Retry that matches is pending for the same workflow name as
// a, and is older. If so a must wait for it, as the workflow may be running by a's turn.
func (wfc *WorkflowController) olderRetryPending(a *wfv1.WorkflowAction, matches func(*wfv1.WorkflowAction) bool) bool {
	for _, p := range wfc.pendingActionsFor(a.Namespace, a.Spec.WorkflowRef.Name) {
		if p.UID == a.UID {
			return false
		}
		if p.Spec.Action == wfv1.ActionTypeRetry && matches(p) {
			return true
		}
	}
	return false
}

// retryPending reports whether a Retry is pending for the workflow with the given namespace/name.
func (wfc *WorkflowController) retryPending(key string) bool {
	return slices.ContainsFunc(wfc.pendingActionsForKey(key), func(a *wfv1.WorkflowAction) bool {
		return a.Spec.Action == wfv1.ActionTypeRetry
	})
}
