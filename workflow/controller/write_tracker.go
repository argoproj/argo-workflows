package controller

import (
	"context"
	"errors"
	gosync "sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientfeatures "k8s.io/client-go/features"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/consistency"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/metrics"
)

// workflowsResource and podsResource are the GroupResources the controller
// records its workflow and pod writes under in the ConsistencyStore.
var (
	workflowsResource = schema.GroupResource{Group: workflow.Group, Resource: workflow.WorkflowPlural}
	podsResource      = schema.GroupResource{Resource: "pods"}
)

// writeTracker records the controller's own writes of workflows and says
// whether the workflow informer has caught up with them, so that a worker does
// not reconcile a copy older than what the controller last wrote (#15090).
// With AtomicFIFO on, it also records the controller's writes of each
// workflow's pods, and says whether the pod informer has caught up with those.
//
// There are two implementations, chosen once in newWriteTracker from the
// client-go AtomicFIFO feature gate. Both sit on top of lastWrittenVersions,
// which recordWorkflowWrite and recordWorkflowCompleted keep in both modes:
//   - lastWriteTracker, with the gate off, is the controller's own check: the
//     resourceVersion of the copy against the last version the controller wrote.
//   - consistencyWriteTracker, with the gate on, asks client-go's
//     ConsistencyStore instead, about workflows and pods, and compares its
//     answer for workflows with the controller's own check (a shadow
//     comparison, for one release).
//
// Neither replaces the completed-workflow retention in lastWrittenVersions:
// ConsistencyStore forgets an owner once the informer has caught up, so it
// cannot reject a stale copy of a finished workflow that turns up later
// (#16357). checkOutdated applies that retention first.
//
// When AtomicFIFO is GA and locked on, delete lastWriteTracker, the shadow
// comparison, and the write half of lastWrittenVersions; keep the retention,
// and keep a write clearing a retained completed record.
type writeTracker interface {
	// name describes the implementation, for the startup log.
	name() string
	// recordWrite records a write of wf the controller has just made, at wf's
	// resourceVersion.
	recordWrite(wf metav1.Object)
	// recordPodWrite records a write of pod, one of wf's pods, the controller
	// has just made, at pod's resourceVersion. Only record writes the pod
	// informer will see (pod.Controller.Watches), or the check waits for a
	// bookmark.
	recordPodWrite(wf metav1.Object, pod metav1.Object)
	// forget drops what was recorded for a workflow that has completed or been
	// deleted, its pods included.
	forget(wf metav1.Object)
	// beginRead starts checking whether the informer has caught up with the
	// controller's writes of the workflow with key ("namespace/name"). Call it
	// before reading the workflow from the informer, and pass the copy read
	// afterwards to the returned check. ConsistencyStore answers for the whole
	// informer store at the time of the call, so only a copy read after it is
	// covered by its answer.
	beginRead(ctx context.Context, key string) behindCheck
}

// behindCheck reports whether wf, a copy of a workflow read from the informer,
// is older than the controller's last write of it. lastWriteBehind is the
// controller's own answer for wf, from isOutdated.
type behindCheck func(ctx context.Context, wf metav1.Object, lastWriteBehind bool) bool

// newWriteTracker chooses the writeTracker from the client-go AtomicFIFO
// feature gate. client-go reads the gate from KUBE_FEATURE_AtomicFIFO; without
// it, informer stores report no resource version, which ConsistencyStore needs.
func newWriteTracker(ctx context.Context, wfc *WorkflowController) writeTracker {
	var tracker writeTracker = lastWriteTracker{}
	if clientfeatures.FeatureGates().Enabled(clientfeatures.AtomicFIFO) {
		tracker = newConsistencyWriteTracker(informerStoreRV{wfc}, podInformerStoreRV{wfc}, wfc)
	}
	logging.RequireLoggerFromContext(ctx).WithFields(logging.Fields{
		"atomicFIFO": clientfeatures.FeatureGates().Enabled(clientfeatures.AtomicFIFO),
		"tracker":    tracker.name(),
	}).Info(ctx, "Checking that the workflow informer has caught up with the controller's writes")
	return tracker
}

// lastWriteTracker is the controller's own check, used with AtomicFIFO off. It
// keeps nothing of its own: recordWorkflowWrite has already recorded the write
// in lastWrittenVersions, and isOutdated has already compared the copy with it.
// It does not track pod writes, as the controller did not before
// ConsistencyStore.
type lastWriteTracker struct{}

func (lastWriteTracker) name() string { return "resourceVersion check" }

func (lastWriteTracker) recordWrite(metav1.Object) {}

func (lastWriteTracker) recordPodWrite(metav1.Object, metav1.Object) {}

func (lastWriteTracker) forget(metav1.Object) {}

func (lastWriteTracker) beginRead(context.Context, string) behindCheck {
	return lastWriteCheck
}

func lastWriteCheck(_ context.Context, _ metav1.Object, lastWriteBehind bool) bool {
	return lastWriteBehind
}

// informerStoreRV is the workflow informer's store as a LastSyncRVGetter. It
// looks the informer up on every call because the informer is created in Run,
// after the controller, and tests replace it.
type informerStoreRV struct{ wfc *WorkflowController }

func (s informerStoreRV) LastStoreSyncResourceVersion() string {
	if s.wfc.wfInformer == nil {
		return ""
	}
	return s.wfc.wfInformer.GetStore().LastStoreSyncResourceVersion()
}

// podInformerStoreRV is the pod informer's store as a LastSyncRVGetter. Like
// informerStoreRV, it looks the pod controller up on every call.
type podInformerStoreRV struct{ wfc *WorkflowController }

func (s podInformerStoreRV) LastStoreSyncResourceVersion() string {
	if s.wfc.PodController == nil {
		return ""
	}
	return s.wfc.PodController.LastStoreSyncResourceVersion()
}

// disagreementWarnings is how many shadow-comparison disagreements are logged
// at Warn, with details. Later ones are logged at Debug.
const disagreementWarnings = 5

// consistencyWriteTracker is the writeTracker used with AtomicFIFO on. Its
// answer comes from client-go's ConsistencyStore, which compares what the
// controller wrote with the resource version each informer store has reached.
// Writes are recorded against the workflow, for workflows and its pods alike,
// so a workflow is ready once both informers have caught up.
type consistencyWriteTracker struct {
	wfc *WorkflowController

	// mutex serializes every call into store and workflowStore, and guards
	// notReadySince and disagreements. ConsistencyStore.EnsureReady must not run
	// concurrently with WroteAt for the same owner: a ready EnsureReady clears
	// the owner's record, which would drop a write recorded in between. Writes
	// and checks come from goroutines that do not share a lock:
	//   - workers write a workflow and create its pods while holding its
	//     workflowKeyLock (persistUpdates and createPod run from
	//     processNextItem), and processNextItem and processNextArchiveItem check
	//     while holding it too;
	//   - the workflow informer's update handler checks without it
	//     (enqueueWorkflowUpdate, then retryOutdated);
	//   - the pod cleanup workers patch pods without it.
	// With every call under mutex, a pod write from a cleanup worker is either
	// recorded before a check, which then waits for it, or after, and the next
	// check waits for it; it is never dropped. A check that has already
	// returned ready does not cover a write recorded after it, which is the same
	// as for a write made just after the check. The calls are a few map
	// operations and reads of the stores' resource versions, so one mutex for
	// all workflows is enough.
	mutex gosync.Mutex
	// store decides: it tracks workflow and pod writes.
	store consistency.ConsistencyStore
	// workflowStore tracks the workflow writes only, for the shadow comparison.
	// store answers with the first resource it finds behind, in map order, so
	// when the pod informer is behind it says nothing about the workflow
	// informer, which is what the controller's own check answers for. Delete it
	// with the shadow comparison.
	workflowStore consistency.ConsistencyStore
	// notReadySince is when a check first found each owner behind, and the
	// resource the last check found behind, for consistency_store_time_to_ready.
	notReadySince map[types.NamespacedName]notReady
	disagreements int
}

type notReady struct {
	since    time.Time
	resource schema.GroupResource
}

func newConsistencyWriteTracker(workflows, pods consistency.LastSyncRVGetter, wfc *WorkflowController) *consistencyWriteTracker {
	return &consistencyWriteTracker{
		wfc: wfc,
		store: consistency.NewConsistencyStore(map[schema.GroupResource]consistency.LastSyncRVGetter{
			workflowsResource: workflows,
			podsResource:      pods,
		}),
		workflowStore: consistency.NewConsistencyStore(map[schema.GroupResource]consistency.LastSyncRVGetter{workflowsResource: workflows}),
		notReadySince: map[types.NamespacedName]notReady{},
	}
}

func (t *consistencyWriteTracker) name() string { return "client-go ConsistencyStore" }

func ownerOf(wf metav1.Object) types.NamespacedName {
	return types.NamespacedName{Namespace: wf.GetNamespace(), Name: wf.GetName()}
}

func (t *consistencyWriteTracker) recordWrite(wf metav1.Object) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.store.WroteAt(ownerOf(wf), wf.GetUID(), workflowsResource, wf.GetResourceVersion())
	t.workflowStore.WroteAt(ownerOf(wf), wf.GetUID(), workflowsResource, wf.GetResourceVersion())
}

// recordPodWrite records the pod write against the workflow, with the
// workflow's UID: ConsistencyStore keeps one record per owner, and replaces it
// when a write comes with a different UID.
func (t *consistencyWriteTracker) recordPodWrite(wf metav1.Object, pod metav1.Object) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.store.WroteAt(ownerOf(wf), wf.GetUID(), podsResource, pod.GetResourceVersion())
}

// forget clears the owner's record, its pod writes included, so records of
// completed and deleted workflows do not build up. recordWorkflowCompleted
// calls it, from the queue handler's FilterFunc for every event of a completed
// workflow, its deletion included, and from its DeleteFunc for the deletion of
// any other workflow. If the event of the write that completed a workflow is
// handled before the worker records that write, the record stays until the
// next event, at the latest the workflow's deletion.
func (t *consistencyWriteTracker) forget(wf metav1.Object) {
	owner := ownerOf(wf)
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.store.Clear(owner, wf.GetUID())
	t.workflowStore.Clear(owner, wf.GetUID())
	delete(t.notReadySince, owner)
}

func (t *consistencyWriteTracker) beginRead(ctx context.Context, key string) behindCheck {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		// Keys come from cache.MetaNamespaceKeyFunc, so this does not happen.
		return lastWriteCheck
	}
	owner := types.NamespacedName{Namespace: namespace, Name: name}
	storeErr, workflowsErr := t.ensureReady(ctx, owner)
	return func(ctx context.Context, wf metav1.Object, lastWriteBehind bool) bool {
		t.compare(ctx, key, owner, wf, workflowsErr, lastWriteBehind)
		return storeErr != nil
	}
}

// ensureReady asks the ConsistencyStore whether the informers have caught up
// with the controller's writes of owner, and records the metrics. storeErr is
// nil if they have; it names one resource that is behind otherwise. Separately,
// workflowsErr is nil if the workflow informer has caught up, for the shadow
// comparison.
func (t *consistencyWriteTracker) ensureReady(ctx context.Context, owner types.NamespacedName) (storeErr, workflowsErr *consistency.ConsistencyError) {
	t.mutex.Lock()
	err := t.store.EnsureReady(owner)
	workflowsErr = t.consistencyError(ctx, owner, t.workflowStore.EnsureReady(owner))
	storeErr = t.consistencyError(ctx, owner, err)
	first, wasBehind := t.notReadySince[owner]
	switch {
	case storeErr == nil:
		delete(t.notReadySince, owner)
	case wasBehind:
		// Keep when it was first behind, and name the resource still behind:
		// the one the owner is waiting on.
		t.notReadySince[owner] = notReady{since: first.since, resource: storeErr.GroupResource}
	default:
		t.notReadySince[owner] = notReady{since: time.Now(), resource: storeErr.GroupResource}
	}
	t.mutex.Unlock()

	switch storeErr {
	case nil:
		if wasBehind {
			t.wfc.metrics.ConsistencyStoreReady(ctx, time.Since(first.since).Seconds(), first.resource.String())
		}
	default:
		t.wfc.metrics.ConsistencyStoreNotReady(ctx, storeErr.GroupResource.String())
	}
	return storeErr, workflowsErr
}

// workflowsReady re-checks whether the workflow informer has caught up with
// the controller's writes of owner, for the shadow comparison. It records no
// metrics.
func (t *consistencyWriteTracker) workflowsReady(ctx context.Context, owner types.NamespacedName) bool {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	return t.consistencyError(ctx, owner, t.workflowStore.EnsureReady(owner)) == nil
}

// consistencyError returns err from EnsureReady as a ConsistencyError, or nil
// if it is nil or another error. Only a missing store gives any other error,
// and the stores are always registered. Should one turn up, fail open, as the
// controller's own check does when resource versions cannot be compared,
// rather than never reconciling.
func (t *consistencyWriteTracker) consistencyError(ctx context.Context, owner types.NamespacedName, err error) *consistency.ConsistencyError {
	var storeErr *consistency.ConsistencyError
	if err == nil || errors.As(err, &storeErr) {
		return storeErr
	}
	logging.RequireLoggerFromContext(ctx).WithError(err).WithField("owner", owner.String()).
		Error(ctx, "Unexpected error from the ConsistencyStore, treating the informers as caught up")
	return nil
}

// compare is the shadow comparison: it counts and logs a disagreement between
// the ConsistencyStore and the controller's own check. Before counting, it
// re-checks the side that said behind with a fresher view, because the two
// can disagree without either being wrong:
//   - the informer can deliver the controller's write between the store check
//     and the read of wf, so the store said behind but wf is current;
//   - the informer's update handler is given a copy that can be older than the
//     store by the time the handler runs, so the store says caught up but wf
//     is behind.
//
// Only workflow writes are compared, because the controller's own check knows
// nothing about other resources: storeErr is workflowStore's answer, so a pod
// informer that is behind is not a disagreement, whichever way the decision
// went.
func (t *consistencyWriteTracker) compare(ctx context.Context, key string, owner types.NamespacedName, wf metav1.Object, storeErr *consistency.ConsistencyError, lastWriteBehind bool) {
	storeBehind := storeErr != nil
	if storeBehind == lastWriteBehind {
		return
	}
	var direction string
	if storeBehind {
		if t.workflowsReady(ctx, owner) {
			return
		}
		direction = metrics.ConsistencyStoreBehind
	} else {
		if current, ok := t.wfc.informerCopy(key); ok {
			wf = current
			if outdated, completed := t.wfc.isOutdated(ctx, wf); !outdated || completed {
				return
			}
		}
		direction = metrics.LegacyBehind
	}
	t.wfc.metrics.ConsistencyStoreDisagreement(ctx, direction)

	t.mutex.Lock()
	t.disagreements++
	n := t.disagreements
	t.mutex.Unlock()
	fields := logging.Fields{
		"key":             key,
		"uid":             wf.GetUID(),
		"resourceVersion": wf.GetResourceVersion(),
		"direction":       direction,
		"disagreements":   n,
	}
	if storeErr != nil {
		fields["storeReadResourceVersion"] = storeErr.ReadRV
		fields["storeWrittenResourceVersion"] = storeErr.WroteRV
	}
	t.wfc.lastWrittenVersions.mutex.RLock()
	if last, ok := t.wfc.lastWrittenVersions.versions[wf.GetUID()]; ok {
		fields["lastWrittenResourceVersion"] = last.resourceVersion
	}
	t.wfc.lastWrittenVersions.mutex.RUnlock()
	logger := logging.RequireLoggerFromContext(ctx).WithFields(fields)
	const msg = "client-go ConsistencyStore and the controller's own check disagree about whether the workflow informer has caught up; following ConsistencyStore. Please report this to the Argo Workflows project"
	if n <= disagreementWarnings {
		logger.Warn(ctx, msg)
	} else {
		logger.Debug(ctx, msg)
	}
}

// informerCopy returns the workflow informer's current copy of the workflow
// with key.
func (wfc *WorkflowController) informerCopy(key string) (metav1.Object, bool) {
	if wfc.wfInformer == nil {
		return nil, false
	}
	obj, exists, err := wfc.wfInformer.GetIndexer().GetByKey(key)
	if err != nil || !exists {
		return nil, false
	}
	wf, ok := obj.(metav1.Object)
	return wf, ok
}

// checkOutdated returns whether wf, a copy of a workflow read from the informer
// after behind was obtained from writeTracker.beginRead, is older than the
// controller's last write of it, and whether it is a stale copy of a completed
// or deleted workflow. The completed-workflow retention in lastWrittenVersions
// decides the second in both modes; behind decides the first otherwise.
func (wfc *WorkflowController) checkOutdated(ctx context.Context, wf metav1.Object, behind behindCheck) (outdated bool, completedWorkflow bool) {
	outdated, completed := wfc.isOutdated(ctx, wf)
	if completed {
		return outdated, true
	}
	return behind(ctx, wf, outdated), false
}
