package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"k8s.io/client-go/tools/cache"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	wfextvv1alpha1 "github.com/argoproj/argo-workflows/v4/pkg/client/informers/externalversions/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/deprecation"
	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/retry"
	waitutil "github.com/argoproj/argo-workflows/v4/util/wait"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/indexes"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
)

// newWorkflowActionInformer returns an informer over WorkflowActions, indexed by target
// workflow. Unlike task results, actions carry no mandatory workflow label (kubectl users
// create them bare), so only the instance ID is filtered and indexing reads the spec ref.
func (wfc *WorkflowController) newWorkflowActionInformer(ctx context.Context) cache.SharedIndexInformer {
	labelSelector := labels.NewSelector().
		Add(wfc.instanceIDReq()).
		String()
	informer := wfc.newFilteredInformer(ctx, "workflow actions", labelSelector,
		// This is a generated function, so we can't change the context.
		//nolint:contextcheck
		func(namespace string, resync time.Duration, tweak func(*metav1.ListOptions)) cache.SharedIndexInformer {
			return wfextvv1alpha1.NewFilteredWorkflowActionInformer(wfc.wfclientset, namespace, resync,
				cache.Indexers{indexes.WorkflowActionIndex: indexes.WorkflowActionIndexFunc}, tweak)
		})
	//nolint:errcheck // the error only happens if the informer was stopped, and it hasn't even started
	informer.AddEventHandler(
		cache.ResourceEventHandlerFuncs{
			AddFunc:    func(obj any) { wfc.enqueueAction(obj) },
			UpdateFunc: func(_, obj any) { wfc.enqueueAction(obj) },
		})
	return informer
}

func (wfc *WorkflowController) enqueueAction(obj any) {
	key, err := cache.MetaNamespaceKeyFunc(obj)
	if err == nil {
		// Add, not AddRateLimited: the queue's requeue count must only count genuine retries
		wfc.wfActionQueue.Add(key)
	}
}

func (wfc *WorkflowController) runActionWorker(ctx context.Context) {
	for wfc.processNextActionItem(ctx) {
	}
}

// actionBindGracePeriod is how long after its creation a WorkflowAction whose target workflow is
// missing from the workflow informer keeps being retried before it is failed as WorkflowNotFound.
// The workflow informer is a separate watch stream from the action informer and can lag it by
// seconds under load, so an action created immediately after its workflow can be processed before
// the workflow appears in the cache.
const actionBindGracePeriod = 10 * time.Second

// processNextActionItem binds a pending action to its target workflow. A target missing from the
// cache is looked for again until the grace period since the action's creation has elapsed, and the
// action then failed, unless it is a Retry that asks for an archived workflow. An action on a
// completed workflow fails at once, unless a Retry may run the workflow again first. Otherwise the
// target workflow is enqueued, and its worker applies the action: in operate(), serialized with
// reconciliation, or for a Retry instead of it.
func (wfc *WorkflowController) processNextActionItem(ctx context.Context) bool {
	key, quit := wfc.wfActionQueue.Get()
	if quit {
		return false
	}
	defer wfc.wfActionQueue.Done(key)

	obj, exists, err := wfc.wfActionInformer.GetStore().GetByKey(key)
	if err != nil || !exists {
		wfc.wfActionQueue.Forget(key)
		return true
	}
	a, ok := obj.(*wfv1.WorkflowAction)
	if !ok {
		wfc.wfActionQueue.Forget(key)
		return true
	}
	if a.Status.Fulfilled() {
		wfc.wfActionQueue.Forget(key)
		wfc.enqueueActionGC(a)
		return true
	}
	wfKey := indexes.WorkflowIndexValue(a.Namespace, a.Spec.WorkflowRef.Name)
	wfObj, wfExists, err := wfc.wfInformer.GetStore().GetByKey(wfKey)
	if err != nil {
		wfc.wfActionQueue.AddRateLimited(key)
		return true
	}
	log := logging.RequireLoggerFromContext(ctx).WithFields(logging.Fields{"workflowaction": key, "workflow": wfKey})
	if !wfExists && retriesArchived(a) {
		wfc.retryArchivedWorkflow(ctx, key, a)
		return true
	}
	if !wfExists && wfc.olderRetryPending(a, retriesArchived) {
		// that Retry may be about to recreate the workflow from the archive
		wfc.wfActionQueue.AddRateLimited(key)
		return true
	}
	if !wfExists {
		// the workflow informer may lag the action informer, so keep retrying (with backoff)
		// for a grace period before declaring the target genuinely missing
		if time.Since(a.CreationTimestamp.Time) < actionBindGracePeriod {
			wfc.wfActionQueue.AddRateLimited(key)
			return true
		}
		wfc.wfActionQueue.Forget(key)
		log.Info(ctx, "Failing workflow action: target workflow not found")
		message := fmt.Sprintf("workflow %q not found", wfKey)
		if a.Spec.Action == wfv1.ActionTypeRetry {
			message += "; to retry an archived workflow, set retry.archived"
		}
		wfc.failActionOutcome(ctx, a, wfv1.WorkflowActionReasonWorkflowNotFound, message)
		return true
	}
	un, ok := wfObj.(*unstructured.Unstructured)
	if !ok {
		wfc.wfActionQueue.Forget(key)
		return true
	}
	if actionApplied(a, un) && recreatedBy(a, un) {
		// not settled until the recreated workflow can run
		wfc.retryArchivedWorkflow(ctx, key, a)
		return true
	}
	if wfc.settleWithoutApplying(ctx, a, un) {
		wfc.wfActionQueue.Forget(key)
		return true
	}
	if common.UnstructuredHasCompletedLabel(un) && a.Spec.Action != wfv1.ActionTypeRetry &&
		!wfc.olderRetryPending(a, func(r *wfv1.WorkflowAction) bool { return actionTargets(r, un.GetUID()) }) {
		if outdated, _ := wfc.isOutdated(ctx, un); outdated {
			// a Retry has reset the workflow since, which the informer has yet to see
			wfc.wfActionQueue.AddRateLimited(key)
			return true
		}
		wfc.wfActionQueue.Forget(key)
		log.Info(ctx, "Failing workflow action: target workflow is completed")
		wfc.failActionOutcome(ctx, a, wfv1.WorkflowActionReasonWorkflowCompleted, completedWorkflowMessage(a))
		return true
	}
	// Add, not AddRateLimited: the workflow queue's limiter is a fixed requeue interval, which
	// would delay every action by that interval; the target is validated, reconcile it now.
	wfc.wfActionQueue.Forget(key)
	wfc.wfQueue.Add(wfKey)
	return true
}

// actionApplied reports whether the workflow un records the action as applied, in its write-ahead
// record.
func actionApplied(a *wfv1.WorkflowAction, un *unstructured.Unstructured) bool {
	applied, _, _ := unstructured.NestedStringSlice(un.Object, "status", "appliedActions")
	return slices.Contains(applied, string(a.UID))
}

// settleWithoutApplying settles an action on the workflow un that must not be applied to it, and
// reports whether it did. Recovery from the write-ahead record comes first: an action that was
// applied succeeds even if the workflow since completed, and whatever UID it names, as a Retry that
// recreated an archived workflow is recorded on the new one, and names the old. Otherwise a pinned
// UID that doesn't match means that the workflow was replaced: the intended target is gone, so the
// action fails rather than act on its replacement.
func (wfc *WorkflowController) settleWithoutApplying(ctx context.Context, a *wfv1.WorkflowAction, un *unstructured.Unstructured) bool {
	switch {
	case actionApplied(a, un):
		wfc.settleAppliedAction(ctx, a, un)
	case !actionTargets(a, un.GetUID()):
		wfc.failActionUIDMismatch(ctx, a, un.GetUID())
	default:
		return false
	}
	return true
}

// settlePendingActions records a terminal outcome for every pending action targeting a workflow
// that can no longer be reconciled (it completed, or was deleted, after the binder enqueued it),
// so they do not sit Pending until the next informer resync. An action whose UID is in the
// workflow's write-ahead record already took effect and succeeds; the rest fail with reason.
// Only actions aimed at this incarnation of the workflow are settled: a delete event can arrive
// after a workflow of the same name was created, and actions for that one are left to the binder.
func (wfc *WorkflowController) settlePendingActions(ctx context.Context, un *unstructured.Unstructured, reason string) {
	replaced := wfc.nameReplaced(un)
	for _, a := range wfc.pendingActionsFor(un.GetNamespace(), un.GetName()) {
		if actionApplied(a, un) {
			wfc.settleAppliedAction(ctx, a, un)
			continue
		}
		if !actionTargets(a, un.GetUID()) || (replaced && a.Spec.WorkflowRef.UID == "") {
			continue
		}
		if a.Spec.Action == wfv1.ActionTypeRetry && reason == wfv1.WorkflowActionReasonWorkflowCompleted {
			// what a Retry is for: it, and the actions after it, are settled on the workflow's key
			wfc.wfQueue.Add(indexes.WorkflowIndexValue(un.GetNamespace(), un.GetName()))
			return
		}
		message := completedWorkflowMessage(a)
		if reason == wfv1.WorkflowActionReasonWorkflowNotFound {
			message = deletedWorkflowMessage(a)
		}
		wfc.failActionOutcome(ctx, a, reason, message)
	}
}

// settleDroppedWorkflowActions settles the pending actions of a workflow the workflow informer's
// handler dropped. The handler drops a workflow both when it is deleted and when it completes:
// FilteringResourceEventHandler calls OnDelete with the old, pre-completion object as the
// completed label flips its filter. A workflow the informer still holds under the same UID
// therefore completed rather than went away, so settle against that current object: its
// status.appliedActions includes any action applied in the completing write, and the rest fail
// as WorkflowCompleted, not WorkflowNotFound.
func (wfc *WorkflowController) settleDroppedWorkflowActions(ctx context.Context, un *unstructured.Unstructured) {
	obj, exists, err := wfc.wfInformer.GetStore().GetByKey(indexes.WorkflowIndexValue(un.GetNamespace(), un.GetName()))
	if err == nil && exists {
		if current, ok := obj.(*unstructured.Unstructured); ok && current.GetUID() == un.GetUID() {
			if reconciliationNeeded(current) {
				// back in play since (argo retry): operate() drains its actions
				return
			}
			if outdated, _ := wfc.isOutdated(ctx, current); outdated {
				// retried since, which the informer has yet to see: the binder waits for it
				for _, a := range wfc.pendingActionsFor(un.GetNamespace(), un.GetName()) {
					wfc.enqueueAction(a)
				}
				return
			}
			wfc.settlePendingActions(ctx, current, wfv1.WorkflowActionReasonWorkflowCompleted)
			return
		}
	}
	wfc.settlePendingActions(ctx, un, wfv1.WorkflowActionReasonWorkflowNotFound)
}

// nameReplaced reports whether the informer now holds a different workflow under un's name.
func (wfc *WorkflowController) nameReplaced(un *unstructured.Unstructured) bool {
	obj, exists, err := wfc.wfInformer.GetStore().GetByKey(indexes.WorkflowIndexValue(un.GetNamespace(), un.GetName()))
	if err != nil || !exists {
		return false
	}
	current, ok := obj.(*unstructured.Unstructured)
	return ok && current.GetUID() != un.GetUID()
}

// actionTargets reports whether an action is aimed at the workflow with the given UID: an
// unpinned action targets whichever workflow holds the name.
func actionTargets(a *wfv1.WorkflowAction, uid types.UID) bool {
	return a.Spec.WorkflowRef.UID == "" || a.Spec.WorkflowRef.UID == uid
}

// failActionUIDMismatch fails an action pinned to a workflow that has since been replaced under
// the same name: the intended target is gone, so it must not act on the replacement.
func (wfc *WorkflowController) failActionUIDMismatch(ctx context.Context, a *wfv1.WorkflowAction, currentUID types.UID) {
	wfc.failActionOutcome(ctx, a, wfv1.WorkflowActionReasonWorkflowNotFound, uidMismatchMessage(a, currentUID))
}

func uidMismatchMessage(a *wfv1.WorkflowAction, currentUID types.UID) string {
	wfKey := indexes.WorkflowIndexValue(a.Namespace, a.Spec.WorkflowRef.Name)
	return fmt.Sprintf("workflow %q with uid %q not found (current uid %q)", wfKey, a.Spec.WorkflowRef.UID, currentUID)
}

func deletedWorkflowMessage(a *wfv1.WorkflowAction) string {
	return fmt.Sprintf("workflow %q was deleted", a.Spec.WorkflowRef.Name)
}

func completedWorkflowMessage(a *wfv1.WorkflowAction) string {
	return fmt.Sprintf("cannot perform %s on completed workflow %q", a.Spec.Action, a.Spec.WorkflowRef.Name)
}

func (wfc *WorkflowController) failActionOutcome(ctx context.Context, a *wfv1.WorkflowAction, reason, message string) {
	wfc.recordActionOutcome(ctx, a, wfv1.WorkflowActionFailed, reason, message, nil)
}

// recordActionOutcome writes a terminal phase to the action's status, retrying conflicts, and
// schedules the action for TTL deletion. It is a no-op for actions that are already terminal.
// resulting is the workflow the action created, if any.
func (wfc *WorkflowController) recordActionOutcome(ctx context.Context, a *wfv1.WorkflowAction, phase wfv1.WorkflowActionPhase, reason, message string, resulting *wfv1.WorkflowActionRef) {
	key, _ := cache.MetaNamespaceKeyFunc(a)
	log := logging.RequireLoggerFromContext(ctx).WithFields(logging.Fields{"workflowaction": key, "phase": phase, "reason": reason})
	actionIf := wfc.wfclientset.ArgoprojV1alpha1().WorkflowActions(a.Namespace)
	err := waitutil.Backoff(retry.DefaultRetry(ctx), func() (bool, error) {
		latest, getErr := actionIf.Get(ctx, a.Name, metav1.GetOptions{})
		if getErr != nil {
			if apierr.IsNotFound(getErr) {
				return true, nil
			}
			return !errorsutil.IsTransientErr(ctx, getErr), getErr
		}
		if latest.UID != a.UID {
			// the action was deleted and recreated under the same name: this outcome is not its
			return true, nil
		}
		if latest.Status.Fulfilled() {
			wfc.enqueueActionGC(latest)
			return true, nil
		}
		latest.Status = wfv1.WorkflowActionStatus{
			Phase:             phase,
			Reason:            reason,
			Message:           message,
			CompletionTime:    &metav1.Time{Time: time.Now().UTC()},
			ResultingWorkflow: resulting,
		}
		updated, updateErr := actionIf.UpdateStatus(ctx, latest, metav1.UpdateOptions{})
		if updateErr != nil {
			if apierr.IsConflict(updateErr) {
				return false, nil
			}
			return !errorsutil.IsTransientErr(ctx, updateErr), updateErr
		}
		wfc.metrics.WorkflowActionProcessed(ctx, string(a.Spec.Action), string(phase), a.Namespace)
		wfc.recordActionEvent(ctx, updated)
		wfc.enqueueActionGC(updated)
		return true, nil
	})
	if err != nil {
		log.WithError(err).Error(ctx, "Failed to record workflow action outcome")
	}
}

// recordActionEvent emits a Kubernetes Event on the action itself, so `kubectl describe wfa`
// shows why it failed without needing access to the controller logs or the target workflow.
func (wfc *WorkflowController) recordActionEvent(ctx context.Context, a *wfv1.WorkflowAction) {
	recorder := wfc.eventRecorderManager.Get(ctx, a.Namespace)
	// the typed client leaves TypeMeta empty and the event recorder's scheme has no Argo types,
	// so without this the recorder can't build the object reference and drops the event. The
	// Workflow path relies on the same invariant (its TypeMeta is kept populated on woc.wf).
	a.TypeMeta = metav1.TypeMeta{Kind: workflow.WorkflowActionKind, APIVersion: workflow.APIVersion}
	if a.Status.Phase == wfv1.WorkflowActionFailed {
		recorder.Event(a, apiv1.EventTypeWarning, "WorkflowActionFailed",
			fmt.Sprintf("%s of workflow %s failed: %s", a.Spec.Action, a.Spec.WorkflowRef.Name, a.Status.Message))
		return
	}
	recorder.Event(a, apiv1.EventTypeNormal, "WorkflowActionSucceeded",
		fmt.Sprintf("%s of workflow %s applied", a.Spec.Action, a.Spec.WorkflowRef.Name))
}

// pendingActionsFor returns the pending actions targeting a workflow, oldest first. Creation
// timestamps have a resolution of one second, so actions created in the same second are ordered
// by resource version, which the API server assigns in the order it stores objects. Names can't
// order them: a server-created Resume would always sort before a Suspend.
func (wfc *WorkflowController) pendingActionsFor(namespace, name string) []*wfv1.WorkflowAction {
	objs, err := wfc.wfActionInformer.GetIndexer().ByIndex(indexes.WorkflowActionIndex, indexes.WorkflowIndexValue(namespace, name))
	if err != nil {
		return nil
	}
	var actions []*wfv1.WorkflowAction
	for _, obj := range objs {
		if a, ok := obj.(*wfv1.WorkflowAction); ok && !a.Status.Fulfilled() {
			actions = append(actions, a)
		}
	}
	slices.SortFunc(actions, func(a, b *wfv1.WorkflowAction) int {
		if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
			return c
		}
		// an error means a resource version the API server didn't write as a number
		if c, err := resourceversion.CompareResourceVersion(a.ResourceVersion, b.ResourceVersion); err == nil && c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return actions
}

// pendingActionsForKey is pendingActionsFor keyed by "namespace/name".
func (wfc *WorkflowController) pendingActionsForKey(key string) []*wfv1.WorkflowAction {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return nil
	}
	return wfc.pendingActionsFor(namespace, name)
}

// hasPendingTerminate reports whether one of the pending actions is a Terminate aimed at the
// workflow with the given UID. It backs the throttler admission check: a Terminate must never be
// postponed by the parallelism limit, but one pinned to a predecessor of the same name will be
// failed by the drain and must not let its replacement bypass admission.
func hasPendingTerminate(actions []*wfv1.WorkflowAction, uid types.UID) bool {
	return slices.ContainsFunc(actions, func(a *wfv1.WorkflowAction) bool {
		return a.Spec.Action == wfv1.ActionTypeTerminate && actionTargets(a, uid)
	})
}

// actionResult is a drained action outcome awaiting persistence of its workflow effect.
type actionResult struct {
	action  *wfv1.WorkflowAction
	phase   wfv1.WorkflowActionPhase
	reason  string
	message string
}

// actionReconciliation drains the pending WorkflowActions targeting this workflow, applying each
// in creationTimestamp order to the in-memory workflow. Effects are persisted through the normal
// persistUpdates path, with the applied action UIDs recorded in status.appliedActions in the same
// write (a write-ahead record); the actions' own statuses are written afterwards by
// reportActionOutcomes. Validation failures touch nothing and are reported immediately.
func (woc *wfOperationCtx) actionReconciliation(ctx context.Context) {
	actions := woc.controller.pendingActionsFor(woc.wf.Namespace, woc.wf.Name)
	if len(actions) == 0 && len(woc.wf.Status.AppliedActions) == 0 {
		return
	}
	woc.pruneAppliedActions(actions)
	for _, a := range actions {
		if slices.Contains(woc.wf.Status.AppliedActions, string(a.UID)) {
			// crash recovery: the effect is already persisted, only the action status is missing
			woc.pendingActionResults = append(woc.pendingActionResults, actionResult{action: a, phase: wfv1.WorkflowActionSucceeded})
			continue
		}
		if !actionTargets(a, woc.wf.UID) {
			// the binder normally fails these first, but this workflow may reconcile before it does
			woc.controller.failActionUIDMismatch(ctx, a, woc.wf.UID)
			continue
		}
		if woc.wf.Status.Fulfilled() {
			if a.Spec.Action == wfv1.ActionTypeRetry {
				// it, and the actions after it, are settled before operate() on the next pass
				woc.controller.wfQueue.Add(indexes.WorkflowIndexValue(woc.wf.Namespace, woc.wf.Name))
				return
			}
			// the binder normally fails these before we get here; defense for races
			woc.controller.failActionOutcome(ctx, a, wfv1.WorkflowActionReasonWorkflowCompleted, completedWorkflowMessage(a))
			continue
		}
		changed, err := woc.applyAction(ctx, a)
		if err != nil {
			woc.controller.failActionOutcome(ctx, a, wfv1.WorkflowActionReasonInvalidAction, err.Error())
			continue
		}
		// Record no-ops too: if the controller stops after the write but before reporting the
		// outcomes, the replay must skip every action this drain evaluated, as a no-op here
		// (Suspend of a suspended workflow) may not be one against the state a later action left.
		// A no-op alone does not force a write: with nothing persisted, the replay sees this state.
		woc.wf.Status.AppliedActions = append(woc.wf.Status.AppliedActions, string(a.UID))
		if changed {
			woc.updated = true
		}
		woc.pendingActionResults = append(woc.pendingActionResults, actionResult{action: a, phase: wfv1.WorkflowActionSucceeded})
	}
}

// applyAction applies one action to the in-memory workflow, returning whether it changed anything.
// An error means the action was invalid and nothing was changed.
func (woc *wfOperationCtx) applyAction(ctx context.Context, a *wfv1.WorkflowAction) (bool, error) {
	switch a.Spec.Action {
	case wfv1.ActionTypeTerminate:
		return woc.applyShutdown(a, wfv1.ShutdownStrategyTerminate), nil
	case wfv1.ActionTypeStop:
		if a.Spec.Stop != nil && a.Spec.Stop.NodeFieldSelector != "" {
			return woc.applyNodeSet(ctx, a, a.Spec.Stop.NodeFieldSelector, util.SetOperationValues{Phase: wfv1.NodeFailed, Message: a.Spec.Stop.Message})
		}
		return woc.applyShutdown(a, wfv1.ShutdownStrategyStop), nil
	case wfv1.ActionTypeSuspend:
		if woc.ShouldSuspend() {
			return false, nil
		}
		woc.setSuspended()
		woc.copyActorLabels(a)
		return true, nil
	case wfv1.ActionTypeResume:
		if a.Spec.Resume != nil && a.Spec.Resume.NodeFieldSelector != "" {
			return woc.applyNodeSet(ctx, a, a.Spec.Resume.NodeFieldSelector, util.SetOperationValues{Phase: wfv1.NodeSucceeded, Message: resumeMessage(a), OutputParameters: a.Spec.Resume.OutputParameters})
		}
		// ApplyResume mutates the workflow incrementally and can error partway, so apply it to a
		// copy and commit only on success — a failed action must leave no partial effect.
		wfCopy := woc.wf.DeepCopy()
		changed, err := util.ApplyResume(ctx, wfCopy, resumeMessage(a))
		if err != nil {
			return false, err
		}
		before := woc.wf.Status.Nodes
		woc.commitWorkflowCopy(wfCopy)
		woc.exportNodesCompletedByAction(ctx, before)
		woc.execWf.Spec.Suspend = nil
		if changed {
			woc.disarmStartSuspended()
			woc.copyActorLabels(a)
		}
		return changed, nil
	case wfv1.ActionTypeSet:
		if a.Spec.Set == nil {
			return false, fmt.Errorf("action: Set requires set parameters")
		}
		// spec.set comes from whoever created the action and admission is not the only way in, so
		// check it again: an empty selector would otherwise match every suspend node.
		if err := util.ValidateSetAction(a.Spec.Set); err != nil {
			return false, err
		}
		return woc.applyNodeSet(ctx, a, a.Spec.Set.NodeFieldSelector, util.SetActionValues(a.Spec.Set))
	case wfv1.ActionTypeRetry:
		// a completed workflow is retried by completedActionReconciliation, before operate()
		return false, errors.New("cannot retry a workflow that has not completed")
	default:
		return false, fmt.Errorf("unsupported action %q", a.Spec.Action)
	}
}

func (woc *wfOperationCtx) applyShutdown(a *wfv1.WorkflowAction, strategy wfv1.ShutdownStrategy) bool {
	if woc.wf.EffectiveShutdown() == strategy {
		return false
	}
	woc.wf.Status.Shutdown = strategy
	woc.copyActorLabels(a)
	return true
}

func (woc *wfOperationCtx) applyNodeSet(ctx context.Context, a *wfv1.WorkflowAction, nodeFieldSelector string, values util.SetOperationValues) (bool, error) {
	// ApplySuspendedNodeSetOperation writes node phase, message and global parameters and can then
	// fail on an unknown output parameter, so apply it to a copy and commit only on success.
	wfCopy := woc.wf.DeepCopy()
	changed, err := util.ApplySuspendedNodeSetOperation(ctx, wfCopy, nodeFieldSelector, values)
	if err != nil {
		return false, err
	}
	before := woc.wf.Status.Nodes
	woc.commitWorkflowCopy(wfCopy)
	if changed {
		// output parameters with a globalName were written to status.outputs after
		// setExecWorkflow built the global scope; refresh it so pods created later in this
		// reconcile see them as workflow.outputs.parameters.*
		woc.setGlobalOutputParameters()
		woc.exportNodesCompletedByAction(ctx, before)
		woc.copyActorLabels(a)
	}
	return changed, nil
}

// exportNodesCompletedByAction exports the globalName outputs of the nodes an action completed, given
// the nodes as they were before it. Left to exportCompletedNodes, which runs after every action is
// applied, they would replace what a later action exported under the same name.
func (woc *wfOperationCtx) exportNodesCompletedByAction(ctx context.Context, before wfv1.Nodes) {
	for _, id := range slices.Sorted(maps.Keys(before)) {
		prev := before[id]
		node, ok := woc.wf.Status.Nodes[id]
		if ok && !prev.Phase.Fulfilled(prev.TaskResultSynced) && node.Phase.Fulfilled(node.TaskResultSynced) {
			woc.exportNodeOutputs(ctx, &node)
		}
	}
}

// commitWorkflowCopy replaces the in-memory workflow with a successfully mutated copy. Unless a
// stored spec is in use (workflowTemplateRef), execWf aliases wf, so the alias must follow the
// swap or the rest of the reconcile would read a stale spec through execWf.
func (woc *wfOperationCtx) commitWorkflowCopy(wfCopy *wfv1.Workflow) {
	if woc.execWf == woc.wf {
		woc.execWf = wfCopy
	}
	woc.wf = wfCopy
}

// suspendReconciliation keeps status.suspended, the controller-owned suspension state, mirrored
// from the client-owned spec.suspend. The controller always writes the two together (Suspend
// action, startSuspended), so a mismatch means a client changed spec.suspend: a toggle into
// suspension on a started workflow is counted on the deprecated_feature metric (setting
// spec.suspend at creation time, "start suspended", is still supported), and a cleared
// spec.suspend (an old client's resume) unsuspends the workflow, preserving compatibility.
// spec.startSuspended is honoured exactly once, on the reconcile that first moves the workflow
// out of the Unknown phase: every path that leaves Unknown (operate, or the parallelism
// postponement in processNextItem) runs this first, after setExecWorkflow, as the field may come
// from a workflowTemplateRef or the controller's workflowDefaults. StartedAt cannot serve as the
// marker because a workflow parked Pending on a synchronization lock has none, and a Resume in
// that state must not be undone on the next reconcile. Retry turns startSuspended off, as it
// returns the workflow to Unknown, and so does a resume accepted while still Unknown.
func (woc *wfOperationCtx) suspendReconciliation(ctx context.Context) {
	firstReconcile := woc.wf.Status.Phase == wfv1.WorkflowUnknown
	if firstReconcile && woc.execWf.Spec.StartSuspendedRequested() && !woc.ShouldSuspend() {
		woc.setSuspended()
		return
	}
	specSuspended := woc.execWf.Spec.SuspendRequested()
	if specSuspended == woc.wf.Status.Suspended {
		return
	}
	if specSuspended && !firstReconcile {
		// a client suspended a started workflow by setting the deprecated spec.suspend
		deprecation.Record(ctx, deprecation.WorkflowSpecSuspend)
	}
	woc.wf.Status.Suspended = specSuspended
	woc.updated = true
	if !specSuspended {
		woc.disarmStartSuspended()
	}
}

// disarmStartSuspended turns spec.startSuspended off when a resume is accepted before the workflow
// has left the Unknown phase, as Retry does. The one-time startSuspended check keys on that phase,
// and a reconcile can persist the resume yet stay Unknown (PDB creation failed): without this, the
// next reconcile would suspend the workflow again, and the recorded Resume is not replayed.
func (woc *wfOperationCtx) disarmStartSuspended() {
	if woc.wf.Status.Phase != wfv1.WorkflowUnknown || !woc.execWf.Spec.StartSuspendedRequested() {
		return
	}
	woc.wf.Spec.StartSuspended = new(false) //nolint:forbidigo // not-woc-misuse
	woc.execWf.Spec.StartSuspended = new(false)
	if woc.wf.Status.StoredWorkflowSpec != nil {
		woc.wf.Status.StoredWorkflowSpec.StartSuspended = new(false)
	}
	woc.updated = true
}

// setSuspended marks the workflow suspended. status.suspended is the controller-owned state;
// it is mirrored into spec.suspend so that older clients can still resume the workflow.
func (woc *wfOperationCtx) setSuspended() {
	woc.wf.Spec.Suspend = new(true) //nolint:forbidigo // not-woc-misuse
	woc.execWf.Spec.Suspend = new(true)
	woc.wf.Status.Suspended = true
	woc.updated = true
}

// copyActorLabels carries the requester's identity from the action onto the workflow, preserving
// the audit labels the server used to patch directly (#14102), and reports whether it changed any.
// As with creator.LabelActor, the labels describe the latest action: any actor labels from an
// earlier action are removed first, so an action without identity (created with kubectl) does not
// keep the previous requester's.
func copyActorLabels(wf *wfv1.Workflow, a *wfv1.WorkflowAction) bool {
	changed := false
	for _, k := range []string{common.LabelKeyAction, common.LabelKeyActor, common.LabelKeyActorEmail, common.LabelKeyActorPreferredUsername} {
		if _, had := wf.Labels[k]; had {
			delete(wf.Labels, k)
			changed = true
		}
		if v, ok := a.Labels[k]; ok {
			if wf.Labels == nil {
				wf.Labels = map[string]string{}
			}
			wf.Labels[k] = v
			changed = true
		}
	}
	return changed
}

func (woc *wfOperationCtx) copyActorLabels(a *wfv1.WorkflowAction) {
	if copyActorLabels(woc.wf, a) {
		woc.updated = true
	}
}

// resumeMessage is recorded on resumed nodes for auditing (#11763): it names the action and, when
// the action carries them, the requester's subject, preferred username and email.
func resumeMessage(a *wfv1.WorkflowAction) string {
	msg := "Resumed by WorkflowAction " + a.Name
	var who []string
	for _, k := range []string{common.LabelKeyActor, common.LabelKeyActorPreferredUsername, common.LabelKeyActorEmail} {
		if v := a.Labels[k]; v != "" {
			who = append(who, v)
		}
	}
	if len(who) > 0 {
		msg += " (" + strings.Join(who, ", ") + ")"
	}
	return msg
}

// pruneAppliedActions drops write-ahead entries whose action is no longer pending (it has a
// recorded terminal status, or no longer exists), keeping status.appliedActions bounded.
func (woc *wfOperationCtx) pruneAppliedActions(pending []*wfv1.WorkflowAction) {
	if len(woc.wf.Status.AppliedActions) == 0 {
		return
	}
	kept := stillPending(woc.wf.Status.AppliedActions, pending)
	if len(kept) != len(woc.wf.Status.AppliedActions) {
		woc.wf.Status.AppliedActions = kept
		woc.updated = true
	}
}

// stillPending returns the applied action UIDs whose action is among pending.
func stillPending(applied []string, pending []*wfv1.WorkflowAction) []string {
	return slices.DeleteFunc(slices.Clone(applied), func(uid string) bool {
		return !slices.ContainsFunc(pending, func(a *wfv1.WorkflowAction) bool { return string(a.UID) == uid })
	})
}

// reportActionOutcomes records the status of actions whose effects have been persisted. It is
// called from persistUpdates after a successful write (and on the no-op path, for actions that
// changed nothing).
func (woc *wfOperationCtx) reportActionOutcomes(ctx context.Context) {
	for _, r := range woc.pendingActionResults {
		woc.controller.recordActionOutcome(ctx, r.action, r.phase, r.reason, r.message, resultingWorkflow(r.action, woc.wf))
		woc.eventRecorder.Event(woc.wf, apiv1.EventTypeNormal, "WorkflowActionApplied", appliedActionMessage(r.action))
	}
	woc.pendingActionResults = nil
}

func appliedActionMessage(a *wfv1.WorkflowAction) string {
	return fmt.Sprintf("%s requested by WorkflowAction %s", a.Spec.Action, a.Name)
}

// enqueueActionGC schedules a terminal action for deletion once its TTL expires.
func (wfc *WorkflowController) enqueueActionGC(a *wfv1.WorkflowAction) {
	if !a.Status.Fulfilled() {
		return
	}
	key, err := cache.MetaNamespaceKeyFunc(a)
	if err != nil {
		return
	}
	wfc.wfActionGCQueue.AddAfter(key, wfc.actionTTLRemaining(a))
}

// actionTTLRemaining is how long until a terminal action's TTL expires (zero if it already has).
func (wfc *WorkflowController) actionTTLRemaining(a *wfv1.WorkflowAction) time.Duration {
	remaining := wfc.Config.GetWorkflowActionTTL()
	if a.Status.CompletionTime != nil {
		remaining -= time.Since(a.Status.CompletionTime.Time)
	}
	return max(remaining, 0)
}

func (wfc *WorkflowController) runActionGCWorker(ctx context.Context) {
	for wfc.processNextActionGCItem(ctx) {
	}
}

func (wfc *WorkflowController) processNextActionGCItem(ctx context.Context) bool {
	key, quit := wfc.wfActionGCQueue.Get()
	if quit {
		return false
	}
	defer wfc.wfActionGCQueue.Done(key)

	obj, exists, err := wfc.wfActionInformer.GetStore().GetByKey(key)
	if err != nil || !exists {
		wfc.wfActionGCQueue.Forget(key)
		return true
	}
	a, ok := obj.(*wfv1.WorkflowAction)
	if !ok || !a.Status.Fulfilled() {
		return true
	}
	if remaining := wfc.actionTTLRemaining(a); remaining > 0 {
		wfc.wfActionGCQueue.AddAfter(key, remaining)
		return true
	}
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return true
	}
	log := logging.RequireLoggerFromContext(ctx).WithField("workflowaction", key)
	log.Info(ctx, "Deleting workflow action due to TTL")
	// the UID precondition stops a replacement created under the same name being deleted in its place
	err = wfc.wfclientset.ArgoprojV1alpha1().WorkflowActions(namespace).Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &a.UID}})
	switch {
	case err == nil, apierr.IsNotFound(err), apierr.IsConflict(err):
		wfc.wfActionGCQueue.Forget(key)
	case errorsutil.IsTransientErr(ctx, err):
		wfc.wfActionGCQueue.AddRateLimited(key)
	default:
		wfc.wfActionGCQueue.Forget(key)
		log.WithError(err).Error(ctx, "Failed to delete workflow action")
	}
	return true
}
