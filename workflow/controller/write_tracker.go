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

// workflowsResource and podsResource are the resources whose writes the
// controller records in a ConsistencyStore.
var (
	workflowsResource = schema.GroupResource{Group: workflow.Group, Resource: workflow.WorkflowPlural}
	podsResource      = schema.GroupResource{Resource: "pods"}
)

// writeTracker records the controller's own writes of workflows and says
// whether the workflow informer has caught up with them, so that a worker does
// not reconcile a copy older than what the controller last wrote (#15090).
// With AtomicFIFO on, it also records the pods the controller creates for each
// workflow, and says whether the pod informer has seen them, so that a reconcile
// does not miss one.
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
	// recordPodCreate records that the controller has just created pod, one of
	// wf's pods, at pod's resourceVersion. Only record pods the pod informer
	// watches (pod.Controller.Watches), or the check waits for a bookmark.
	//
	// The controller's other pod writes are not recorded. No reconcile decision
	// depends on seeing the cleanup workers' patches, and a delete returns no
	// resourceVersion to record.
	recordPodCreate(wf metav1.Object, pod metav1.Object)
	// forget drops what was recorded for a workflow that has completed or been
	// deleted, its pods included.
	forget(wf metav1.Object)
	// beginRead starts checking whether the workflow informer has caught up with
	// the controller's writes of the workflow with key ("namespace/name"). Call
	// it before reading the workflow from the informer, and pass the copy read
	// afterwards to the returned check. ConsistencyStore answers for the whole
	// informer store at the time of the call, so only a copy read after it is
	// covered by its answer.
	beginRead(ctx context.Context, key string) behindCheck
	// beginReconcile is beginRead for a caller that goes on to reconcile the
	// workflow, and so reads its pods: it also checks, where pods are tracked,
	// that the pod informer has seen the pods the controller created for it.
	beginReconcile(ctx context.Context, key string) behindCheck
}

// behindCheck reports whether the informers are behind the controller's writes:
// wf, a copy of a workflow read from the informer, is older than the
// controller's last write of it, or, from beginReconcile, the pod informer has
// not seen all its pods. lastWriteBehind is the controller's own answer for wf,
// from isOutdated.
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
	}).Info(ctx, "Checking that the informers have caught up with the controller's own writes")
	return tracker
}

// lastWriteTracker is the controller's own check, used with AtomicFIFO off. It
// keeps nothing of its own: recordWorkflowWrite has already recorded the write
// in lastWrittenVersions, and isOutdated has already compared the copy with it.
// It does not track pods, as the controller did not before ConsistencyStore.
type lastWriteTracker struct{}

func (lastWriteTracker) name() string { return "resourceVersion check" }

func (lastWriteTracker) recordWrite(metav1.Object) {}

func (lastWriteTracker) recordPodCreate(metav1.Object, metav1.Object) {}

func (lastWriteTracker) forget(metav1.Object) {}

func (lastWriteTracker) beginRead(context.Context, string) behindCheck {
	return lastWriteCheck
}

func (lastWriteTracker) beginReconcile(context.Context, string) behindCheck {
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
// informerStoreRV, it looks the pod controller up on every call. It is only
// asked once a pod has been recorded, by when there is a pod controller.
type podInformerStoreRV struct{ wfc *WorkflowController }

func (s podInformerStoreRV) LastStoreSyncResourceVersion() string {
	return s.wfc.PodController.LastStoreSyncResourceVersion()
}

// disagreementWarnings is how many shadow-comparison disagreements are logged
// at Warn, with details. Later ones are logged at Debug.
const disagreementWarnings = 5

// consistencyWriteTracker is the writeTracker used with AtomicFIFO on. Its
// answer comes from client-go's ConsistencyStore, which compares what the
// controller wrote with the resource version an informer store has reached.
type consistencyWriteTracker struct {
	wfc *WorkflowController

	// mutex serializes every call into the ConsistencyStores, and guards
	// notReadySince and disagreements. ConsistencyStore.EnsureReady must not run
	// concurrently with WroteAt for the same owner: a ready EnsureReady clears
	// the owner's record, which would drop a write recorded in between. Workers
	// only write a workflow and create its pods while holding its workflowKeyLock
	// (persistUpdates and createPod run from processNextItem), and
	// processNextItem and processNextArchiveItem check while holding it too, but
	// the informers' event handlers check without it (retryOutdated, from
	// enqueueWorkflowUpdate and enqueueWfFromPodLabel). The calls are a few map
	// operations and a read of the store's resource version, so one mutex for all
	// workflows is enough.
	mutex         gosync.Mutex
	workflows     trackedResource
	pods          trackedResource
	disagreements int
}

// trackedResource is the controller's writes of one resource, recorded against
// the workflow they were for. Each resource has its own ConsistencyStore because
// a shared one names only one of the resources that are behind, and the metrics
// and the shadow comparison need to know about each.
type trackedResource struct {
	groupResource schema.GroupResource
	store         consistency.ConsistencyStore
	// notReadySince is when a check first found each workflow behind, for
	// consistency_store_time_to_ready.
	notReadySince map[types.NamespacedName]time.Time
}

func newTrackedResource(groupResource schema.GroupResource, informerStore consistency.LastSyncRVGetter) trackedResource {
	return trackedResource{
		groupResource: groupResource,
		store:         consistency.NewConsistencyStore(map[schema.GroupResource]consistency.LastSyncRVGetter{groupResource: informerStore}),
		notReadySince: map[types.NamespacedName]time.Time{},
	}
}

// wroteAt records a write for wf at resourceVersion. It uses the workflow's UID
// even for a pod: ConsistencyStore keeps one record per owner, and replaces it
// when a write comes with a different UID.
func (r *trackedResource) wroteAt(wf metav1.Object, resourceVersion string) {
	r.store.WroteAt(ownerOf(wf), wf.GetUID(), r.groupResource, resourceVersion)
}

func (r *trackedResource) forget(wf metav1.Object) {
	r.store.Clear(ownerOf(wf), wf.GetUID())
	delete(r.notReadySince, ownerOf(wf))
}

// ensureReady returns nil if the informer has caught up with the writes recorded
// for owner. Only a missing store gives an error that is not a ConsistencyError,
// and the store is always registered. Should one turn up, fail open, as the
// controller's own check does when resource versions cannot be compared, rather
// than never reconciling.
func (r *trackedResource) ensureReady(ctx context.Context, owner types.NamespacedName) *consistency.ConsistencyError {
	err := r.store.EnsureReady(owner)
	if err == nil {
		return nil
	}
	if behind, ok := errors.AsType[*consistency.ConsistencyError](err); ok {
		return behind
	}
	logging.RequireLoggerFromContext(ctx).WithError(err).WithField("owner", owner.String()).
		Error(ctx, "Unexpected error from the ConsistencyStore, treating the informer as caught up")
	return nil
}

func newConsistencyWriteTracker(workflows, pods consistency.LastSyncRVGetter, wfc *WorkflowController) *consistencyWriteTracker {
	return &consistencyWriteTracker{
		wfc:       wfc,
		workflows: newTrackedResource(workflowsResource, workflows),
		pods:      newTrackedResource(podsResource, pods),
	}
}

func (t *consistencyWriteTracker) name() string { return "client-go ConsistencyStore" }

func ownerOf(wf metav1.Object) types.NamespacedName {
	return types.NamespacedName{Namespace: wf.GetNamespace(), Name: wf.GetName()}
}

func (t *consistencyWriteTracker) recordWrite(wf metav1.Object) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.workflows.wroteAt(wf, wf.GetResourceVersion())
}

func (t *consistencyWriteTracker) recordPodCreate(wf metav1.Object, pod metav1.Object) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.pods.wroteAt(wf, pod.GetResourceVersion())
}

// forget clears the owner's records, so records of completed and deleted
// workflows do not build up. recordWorkflowCompleted calls it, from the queue
// handler's FilterFunc for every event of a completed workflow, its deletion
// included, and from its DeleteFunc for the deletion of any other workflow. If
// the event of the write that completed a workflow is handled before the worker
// records that write, the record stays until the next event, at the latest the
// workflow's deletion.
func (t *consistencyWriteTracker) forget(wf metav1.Object) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.workflows.forget(wf)
	t.pods.forget(wf)
}

func (t *consistencyWriteTracker) beginRead(ctx context.Context, key string) behindCheck {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		// Keys come from cache.MetaNamespaceKeyFunc, so this does not happen.
		return lastWriteCheck
	}
	owner := types.NamespacedName{Namespace: namespace, Name: name}
	storeErr := t.check(ctx, &t.workflows, owner)
	return func(ctx context.Context, wf metav1.Object, lastWriteBehind bool) bool {
		t.compare(ctx, key, owner, wf, storeErr, lastWriteBehind)
		return storeErr != nil
	}
}

func (t *consistencyWriteTracker) beginReconcile(ctx context.Context, key string) behindCheck {
	workflowBehind := t.beginRead(ctx, key)
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return workflowBehind
	}
	podsBehind := t.check(ctx, &t.pods, types.NamespacedName{Namespace: namespace, Name: name}) != nil
	return func(ctx context.Context, wf metav1.Object, lastWriteBehind bool) bool {
		// Always run the workflow check: it makes the shadow comparison.
		return workflowBehind(ctx, wf, lastWriteBehind) || podsBehind
	}
}

// check asks whether the informer of resource has caught up with the
// controller's writes for owner, and records the metrics. It returns nil if it
// has.
func (t *consistencyWriteTracker) check(ctx context.Context, resource *trackedResource, owner types.NamespacedName) *consistency.ConsistencyError {
	storeErr := t.recheck(ctx, resource, owner)
	if storeErr != nil {
		t.wfc.metrics.ConsistencyStoreNotReady(ctx, resource.groupResource.String())
	}
	return storeErr
}

// recheck is check without counting an informer that is behind, for the shadow
// comparison, which asks a second time within one check. It still times the
// wait, which ends the first time the informer is found to have caught up.
func (t *consistencyWriteTracker) recheck(ctx context.Context, resource *trackedResource, owner types.NamespacedName) *consistency.ConsistencyError {
	t.mutex.Lock()
	storeErr := resource.ensureReady(ctx, owner)
	since, wasBehind := resource.notReadySince[owner]
	switch {
	case storeErr == nil:
		delete(resource.notReadySince, owner)
	case !wasBehind:
		resource.notReadySince[owner] = time.Now()
	}
	t.mutex.Unlock()

	if storeErr == nil && wasBehind {
		t.wfc.metrics.ConsistencyStoreReady(ctx, time.Since(since).Seconds(), resource.groupResource.String())
	}
	return storeErr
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
// Only the workflow informer is compared, because the controller's own check
// knows nothing about pods.
func (t *consistencyWriteTracker) compare(ctx context.Context, key string, owner types.NamespacedName, wf metav1.Object, storeErr *consistency.ConsistencyError, lastWriteBehind bool) {
	storeBehind := storeErr != nil
	if storeBehind == lastWriteBehind {
		return
	}
	var direction string
	if storeBehind {
		if t.recheck(ctx, &t.workflows, owner) == nil {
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

// checkOutdated returns whether acting on wf, a copy of a workflow read from the
// informer after behind was obtained from writeTracker.beginRead or
// beginReconcile, would miss the controller's own writes, and whether wf is a
// stale copy of a completed or deleted workflow. The completed-workflow
// retention in lastWrittenVersions decides the second in both modes; behind
// decides the first otherwise.
func (wfc *WorkflowController) checkOutdated(ctx context.Context, wf metav1.Object, behind behindCheck) (outdated bool, completedWorkflow bool) {
	outdated, completed := wfc.isOutdated(ctx, wf)
	if completed {
		return outdated, true
	}
	return behind(ctx, wf, outdated), false
}
