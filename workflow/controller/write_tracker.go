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

// workflowsResource is the GroupResource the controller records its workflow
// writes under in the ConsistencyStore.
var workflowsResource = schema.GroupResource{Group: workflow.Group, Resource: workflow.WorkflowPlural}

// writeTracker records the controller's own writes of workflows and says
// whether the workflow informer has caught up with them, so that a worker does
// not reconcile a copy older than what the controller last wrote (#15090).
//
// There are two implementations, chosen once in newWriteTracker from the
// client-go AtomicFIFO feature gate. Both sit on top of lastWrittenVersions,
// which recordWorkflowWrite and recordWorkflowCompleted keep in both modes:
//   - lastWriteTracker, with the gate off, is the controller's own check: the
//     resourceVersion of the copy against the last version the controller wrote.
//   - consistencyWriteTracker, with the gate on, asks client-go's
//     ConsistencyStore instead, and compares its answer with the controller's
//     own check (a shadow comparison, for one release).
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
	// forget drops what was recorded for a workflow that has completed or been
	// deleted.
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
		tracker = newConsistencyWriteTracker(informerStoreRV{wfc}, wfc)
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
type lastWriteTracker struct{}

func (lastWriteTracker) name() string { return "resourceVersion check" }

func (lastWriteTracker) recordWrite(metav1.Object) {}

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

// disagreementWarnings is how many shadow-comparison disagreements are logged
// at Warn, with details. Later ones are logged at Debug.
const disagreementWarnings = 5

// consistencyWriteTracker is the writeTracker used with AtomicFIFO on. Its
// answer comes from client-go's ConsistencyStore, which compares what the
// controller wrote with the resource version the informer store has reached.
type consistencyWriteTracker struct {
	wfc *WorkflowController

	// mutex serializes every call into store, and guards notReadySince and
	// disagreements. ConsistencyStore.EnsureReady must not run concurrently with
	// WroteAt for the same owner: a ready EnsureReady clears the owner's record,
	// which would drop a write recorded in between. Workers only write a workflow
	// while holding its workflowKeyLock (persistUpdates runs from processNextItem),
	// and processNextItem and processNextArchiveItem check while holding it too,
	// but the workflow informer's update handler checks without it
	// (enqueueWorkflowUpdate, then retryOutdated). The calls are a few map
	// operations and a read of the store's resource version, so one mutex for all
	// workflows is enough.
	mutex gosync.Mutex
	store consistency.ConsistencyStore
	// notReadySince is when a check first found each owner behind, and the
	// resource that was behind, for consistency_store_time_to_ready.
	notReadySince map[types.NamespacedName]notReady
	disagreements int
}

type notReady struct {
	since    time.Time
	resource schema.GroupResource
}

func newConsistencyWriteTracker(workflows consistency.LastSyncRVGetter, wfc *WorkflowController) *consistencyWriteTracker {
	return &consistencyWriteTracker{
		wfc:           wfc,
		store:         consistency.NewConsistencyStore(map[schema.GroupResource]consistency.LastSyncRVGetter{workflowsResource: workflows}),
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
}

// forget clears the owner's record, so records of completed and deleted
// workflows do not build up. recordWorkflowCompleted calls it, from the queue
// handler's FilterFunc for every event of a completed workflow, its deletion
// included, and from its DeleteFunc for the deletion of any other workflow. If
// the event of the write that completed a workflow is handled before the worker
// records that write, the record stays until the next event, at the latest the
// workflow's deletion.
func (t *consistencyWriteTracker) forget(wf metav1.Object) {
	owner := ownerOf(wf)
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.store.Clear(owner, wf.GetUID())
	delete(t.notReadySince, owner)
}

func (t *consistencyWriteTracker) beginRead(ctx context.Context, key string) behindCheck {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		// Keys come from cache.MetaNamespaceKeyFunc, so this does not happen.
		return lastWriteCheck
	}
	owner := types.NamespacedName{Namespace: namespace, Name: name}
	storeErr := t.ensureReady(ctx, owner, true)
	return func(ctx context.Context, wf metav1.Object, lastWriteBehind bool) bool {
		t.compare(ctx, key, owner, wf, storeErr, lastWriteBehind)
		return storeErr != nil
	}
}

// ensureReady asks the ConsistencyStore whether the informer has caught up
// with the controller's writes of owner, and records the metrics. It returns
// nil if it has.
func (t *consistencyWriteTracker) ensureReady(ctx context.Context, owner types.NamespacedName, countNotReady bool) *consistency.ConsistencyError {
	t.mutex.Lock()
	err := t.store.EnsureReady(owner)
	first, wasBehind := t.notReadySince[owner]
	var storeErr *consistency.ConsistencyError
	switch {
	case err == nil:
		delete(t.notReadySince, owner)
	case errors.As(err, &storeErr):
		if !wasBehind {
			t.notReadySince[owner] = notReady{since: time.Now(), resource: storeErr.GroupResource}
		}
	}
	t.mutex.Unlock()

	switch {
	case err == nil:
		if wasBehind {
			t.wfc.metrics.ConsistencyStoreReady(ctx, time.Since(first.since).Seconds(), first.resource.String())
		}
	case storeErr != nil:
		if countNotReady {
			t.wfc.metrics.ConsistencyStoreNotReady(ctx, storeErr.GroupResource.String())
		}
	default:
		// Only a missing store gives any other error, and the workflow store is
		// always registered. Fail open, as the controller's own check does when
		// resource versions cannot be compared, rather than never reconciling.
		logging.RequireLoggerFromContext(ctx).WithError(err).WithField("owner", owner.String()).
			Error(ctx, "Unexpected error from the ConsistencyStore, treating the workflow informer as caught up")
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
// Only workflow writes are compared, because the controller's own check knows
// nothing about other resources.
func (t *consistencyWriteTracker) compare(ctx context.Context, key string, owner types.NamespacedName, wf metav1.Object, storeErr *consistency.ConsistencyError, lastWriteBehind bool) {
	if storeErr != nil && storeErr.GroupResource != workflowsResource {
		return
	}
	storeBehind := storeErr != nil
	if storeBehind == lastWriteBehind {
		return
	}
	var direction string
	if storeBehind {
		if t.ensureReady(ctx, owner, false) == nil {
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
