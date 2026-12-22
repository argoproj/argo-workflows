package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/cache"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/kubectl/pkg/util/podutils"
	"k8s.io/utils/clock"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/resource"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/actorcalls"
	wfutil "github.com/argoproj/argo-workflows/v4/workflow/util"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
)

// An actor node runs its template's command in an actor (workflow/actors)
// instead of a pod, and is handed out through the workflow's WorkflowTaskSet,
// as HTTP and plugin nodes are. Its life:
//
//  1. The node is created Pending, and stays Pending until argo-agent hands
//     its task out, so pendingTimeout bounds every wait before that.
//  2. The actor's record in status.actors is written, and persisted, before
//     the actor is started, so no actor exists without a record.
//  3. Once the record was persisted by an earlier operation, and the
//     workflow's argo-agent is ready, Runtime.Start makes the actor exist and
//     run: it creates, forks or resumes it. The executor in the actor calls
//     argo-agent at once. The node stays Pending while a call is out, and a
//     transient runtime error leaves it Pending with backoff.
//  4. The task is offered: the template, as the executor runs it, in
//     spec.tasks, and its hand-out settings in spec.actorDispatch, both keyed
//     by node ID. NodeStatus.actorTask records it.
//  5. argo-agent creates the node's WorkflowTaskResult just before it hands
//     the task out, which makes the node Running, and the executor completes
//     it, which gives the node its phase.
//  6. While the task is out, the actor is polled for crashes at most every
//     actorCrashPollInterval.
//  7. When the step ends, its own actor (one without a key) is deleted and
//     its record dropped, and a keyed actor suspended, so an idle actor uses
//     no compute.
//
// When the workflow finishes, or is deleted, every actor it is responsible
// for is deleted and its actors finalizer removed (actor_cleanup.go).
//
// An operation makes no runtime call itself: the controller's actor pool
// makes it, and queues the workflow again once it returns, unless it only found
// an actor well (package actorcalls), so a slow or unreachable runtime never holds a workflow
// worker.
//
// The controller runs actor steps with the runtime SetActorRuntime gives it;
// without one, validation refuses actor templates.

const (
	// actorRuntimeNotConfiguredMessage refuses an actor step when the
	// controller has no actor runtime. Validation refuses actor templates
	// then too; each actor node checks again in case the runtime was removed
	// while the workflow ran.
	actorRuntimeNotConfiguredMessage = validate.ActorRuntimeNotConfiguredMessage
	// actorStartPollInterval is how soon a node whose actor is coming up, or
	// waits for argo-agent, is looked at again.
	actorStartPollInterval = 2 * time.Second
	// actorRequeueDelay is how soon a workflow whose actor step can go on, as
	// a runtime call has returned or the actor's record was written, is
	// looked at again, unless DEFAULT_REQUEUE_TIME is lower. The queue holds a
	// workflow once, so calls that return together share one reconcile, and
	// calls that return one after another cause at most one per delay.
	actorRequeueDelay = time.Second
	// actorNamespaceSetupDocs is where the administrator finds how to prepare
	// a namespace for actor steps.
	actorNamespaceSetupDocs = "https://argo-workflows.readthedocs.io/en/latest/configure-actor-templates/#preparing-a-namespace"
)

// Fixed timings of actor steps, which tests shorten.
var (
	// actorCrashPollInterval is how often the actor of a step whose task is
	// out is polled for a crash.
	actorCrashPollInterval = 10 * time.Second
	// actorGracePeriod is how long an interrupted step has to stop before it
	// is killed.
	actorGracePeriod = actors.GracePeriod
	// actorBackstopSlack is how much longer than its deadline plus grace
	// period a task that should have ended is waited for.
	actorBackstopSlack = 30 * time.Second
)

// ActorSettings tune how the controller runs actor steps.
type ActorSettings struct {
	// Config is the `actors` configuration the runtime was built from, or
	// nil. What the controller decides about actors comes from it, so it
	// always matches the runtime.
	Config *config.ActorsConfig
}

// actorRuntimeHolder is the controller's actor runtime, which SetActorRuntime
// replaces, with its settings, the pool that calls it, and what the controller
// remembers between operations: when each actor was last polled, what each
// waiting node waits for, and the blocked cleanups.
type actorRuntimeHolder struct {
	mu       sync.RWMutex
	runtime  actors.Runtime
	settings ActorSettings
	pool     *actorcalls.Pool
	// stopped is set once the controller has stopped leading: no pool runs
	// until it leads again, which starts a new one.
	stopped bool
	// polled holds when each actor, by ActorRef.String, was last polled,
	// for actorCrashPollInterval.
	polled *cache.Expiring
	// waits holds what the last call for each node that waits for its actor
	// answered, by actorWaitKey.
	waits *cache.Expiring
	// cleanups holds each workflow's blocked cleanup, by UID.
	cleanups *cache.Expiring
	// requeue queues a workflow, by key, whose runtime call has returned;
	// retried says that it failed and is made again.
	requeue func(key string, retried bool)
	// onPanic counts a panic recovered in a runtime call.
	onPanic func(ctx context.Context)
}

// SetActorRuntime makes the controller run actor steps with rt, or, with a
// nil rt, refuse them (actorRuntimeNotConfiguredMessage). The calls to rt
// are made by a pool, which replaces the previous runtime's: its calls
// queued and in flight are lost, and their workflows queued to ask for them
// again. The pool's calls carry ctx's values, but not its cancellation. Each
// workflow operation uses the runtime set when it started.
func (wfc *WorkflowController) SetActorRuntime(ctx context.Context, rt actors.Runtime, settings ActorSettings) {
	h := &wfc.actorRuntime
	h.mu.Lock()
	old := h.pool
	h.runtime = rt
	h.settings = settings
	h.requeue = func(key string, retried bool) { wfc.enqueueActorCallReturned(ctx, key, retried) }
	h.onPanic = func(ctx context.Context) { wfc.metrics.OperationPanic(ctx) }
	h.pool = nil
	if !h.stopped {
		h.pool = h.newPool(ctx)
	}
	h.mu.Unlock()
	if old != nil {
		// Nothing but a lost call's return would queue a workflow that only
		// waits for it.
		for _, key := range old.Stop() {
			wfc.wfQueue.Add(key)
		}
	}
}

// actorValidation is what validation knows of the actor runtime: none
// until SetActorRuntime sets one.
func (h *actorRuntimeHolder) actorValidation() *validate.ActorRuntimeInfo {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.runtime == nil {
		return validate.ActorRuntimeFromConfig(nil)
	}
	if h.settings.Config == nil {
		return &validate.ActorRuntimeInfo{Configured: true}
	}
	return validate.ActorRuntimeFromConfig(h.settings.Config)
}

// validateOpts are the options of the controller's validation of a
// workflow.
func (wfc *WorkflowController) validateOpts() validate.Opts {
	return validate.Opts{ActorRuntime: wfc.actorRuntime.actorValidation()}
}

// newPool returns a pool for the runtime, or nil without one. h.mu is held.
func (h *actorRuntimeHolder) newPool(ctx context.Context) *actorcalls.Pool {
	if h.runtime == nil {
		return nil
	}
	return actorcalls.NewPool(ctx, h.runtime, clock.RealClock{}, h.requeue, h.onPanic)
}

// startPool starts a new pool for the runtime, as the controller starts to
// lead: a pool that has stopped makes no more calls. It stops the pool it
// replaces, which still runs if the runtime was set before the controller led.
func (h *actorRuntimeHolder) startPool(ctx context.Context) {
	h.mu.Lock()
	old := h.pool
	h.stopped = false
	h.pool = h.newPool(ctx)
	h.mu.Unlock()
	if old != nil {
		old.Stop()
	}
}

// stopPool stops the pool, as the controller stops leading, and queues
// nothing: the controller that leads next looks at every workflow. An
// operation run meanwhile, by a worker that drains the queue, gets the
// stopped pool, which makes no call; startPool starts a new one.
func (h *actorRuntimeHolder) stopPool() {
	h.mu.Lock()
	h.stopped = true
	pool := h.pool
	h.mu.Unlock()
	if pool != nil {
		pool.Stop()
	}
}

// forOperation returns the calls of the operation of the workflow wfKey,
// made through the runtime's pool, or nil if no runtime is configured, and
// the settings.
func (h *actorRuntimeHolder) forOperation(ctx context.Context, wfKey string) (*actorcalls.Caller, ActorSettings) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.runtime == nil {
		return nil, h.settings
	}
	if h.pool == nil {
		// The runtime was set while the controller did not lead: the
		// operation gets a stopped pool, which makes no call.
		h.pool = h.newPool(ctx)
		h.pool.Stop()
	}
	return actorcalls.NewCaller(h.pool, wfKey), h.settings
}

// remembered returns the cache c points to, made on first use. h.mu is
// held.
func (h *actorRuntimeHolder) remembered(c **cache.Expiring) *cache.Expiring {
	if *c == nil {
		*c = cache.NewExpiring()
	}
	return *c
}

// pollDue reports whether the actor ref is due a poll, at most every
// interval, and if so records the poll as made now. Otherwise it returns
// how long until it is due.
func (h *actorRuntimeHolder) pollDue(ref actors.ActorRef, interval time.Duration) (bool, time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	polled := h.remembered(&h.polled)
	now := time.Now()
	if last, ok := polled.Get(ref.String()); ok {
		return false, interval - now.Sub(last.(time.Time))
	}
	polled.Set(ref.String(), now, interval)
	return true, 0
}

// forget drops what is remembered of a deleted or released actor.
func (h *actorRuntimeHolder) forget(ref actors.ActorRef) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.remembered(&h.polled).Delete(ref.String())
}

// actorWaitTTL is how long the answer a node waits on is remembered: longer
// than any call takes to give the next one.
const actorWaitTTL = 10 * time.Minute

// actorWaitKey names the node's wait for call, its start or checkpoint, of the
// actor rec.
func actorWaitKey(node *wfv1.NodeStatus, rec *wfv1.ActorStatus, call string) string {
	return node.ID + "/" + rec.Name + "/" + call
}

// setWait remembers message as what the node waits for.
func (h *actorRuntimeHolder) setWait(key, message string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.remembered(&h.waits).Set(key, message, actorWaitTTL)
}

// wait returns what the node waits for, as the last call for it answered, or
// "".
func (h *actorRuntimeHolder) wait(key string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	message, _ := h.remembered(&h.waits).Get(key)
	s, _ := message.(string)
	return s
}

// enqueueActorCallReturned queues the workflow key, whose actor runtime call
// has returned: after shortActorRequeueDelay, as the step can go on, or ends if
// the call's error is final, or after DEFAULT_REQUEUE_TIME, as a rate-limited
// requeue, if the call is retried, as it may fail again and again. A returned call completes no node,
// so COMPLETED_REQUEUE_TIME_MS changes neither. When that is set, the wait is
// recorded beside the completion delays, with its own trigger.
func (wfc *WorkflowController) enqueueActorCallReturned(ctx context.Context, key string, retried bool) {
	delay := wfc.shortActorRequeueDelay()
	if retried {
		delay = wfc.requeueTime
	}
	if wfc.minCompletionRequeueDelay != nil {
		wfc.metrics.RecordWorkflowCompletionRequeueDelay(ctx, delay.Seconds(), requeueTriggerActorCall)
	}
	wfc.wfQueue.AddAfter(key, delay)
}

// shortActorRequeueDelay is actorRequeueDelay, or DEFAULT_REQUEUE_TIME if that
// is lower.
func (wfc *WorkflowController) shortActorRequeueDelay() time.Duration {
	return min(actorRequeueDelay, wfc.requeueTime)
}

// actorAgentKey names the workflow's argo-agent for its actors: every actor
// of the workflow is named "<agent key>-<suffix>", and the executor reaches
// argo-agent at actors.AgentHost of it. It is derived from the workflow UID,
// has no hyphen, and starts with a letter, as a DNS label must.
func actorAgentKey(uid types.UID) string {
	sum := sha256.Sum256([]byte(uid))
	return "a" + hex.EncodeToString(sum[:])[:15]
}

// actorNameSuffix is the suffix of an actor name made from seed.
func actorNameSuffix(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])[:12]
}

// newOwnActorName is a new name for a node's own actor: one of a step without
// a key, used by one run of that node only. It is made from a new UID, so a
// node that argo retry runs again, which keeps its ID, gets an actor of
// another name, and its earlier run's task result, which names the actor it
// was handed to, is told apart (actorResultOf). The record keeps the name.
func (woc *wfOperationCtx) newOwnActorName() string {
	return actorAgentKey(woc.wf.UID) + "-" + actorNameSuffix("own/"+string(uuid.NewUUID()))
}

// newKeyedActorName is a new name for an actor of key whose previous actor,
// if any, was named previous: each creation of an actor gets a name never
// used before in the workflow, since a deleted name may still be in use
// while its deletion finishes.
func (woc *wfOperationCtx) newKeyedActorName(key, previous string) string {
	return actorAgentKey(woc.wf.UID) + "-" + actorNameSuffix("key/"+key+"/"+previous)
}

// ownActorIndex is the index of the record of the node nodeID's own actor, or
// -1.
func (woc *wfOperationCtx) ownActorIndex(nodeID string) int {
	return slices.IndexFunc(woc.wf.Status.Actors, func(a wfv1.ActorStatus) bool { return a.Key == "" && a.LastNodeID == nodeID })
}

// disownRetriedActors takes the own actors of a workflow argo retry has just
// made run again from their nodes, so a node that runs again gets a fresh
// one, as a pod step gets a new pod. Argo retry can come before the finished
// workflow's actors are deleted: such an actor may have run the node's task,
// which its executor doesn't run twice, or have crashed or gone. Its record
// stays until deleteDisownedActors, or the workflow's cleanup, deletes it.
//
// A workflow that has not started, as argo retry leaves it, has no node using
// an actor, so every own actor it has is left from before. Keyed actors are
// kept: the steps that run again go on using them.
func (woc *wfOperationCtx) disownRetriedActors() {
	if woc.wf.Status.Phase != wfv1.WorkflowUnknown {
		return
	}
	for i := range woc.wf.Status.Actors {
		if rec := &woc.wf.Status.Actors[i]; rec.Key == "" && rec.LastNodeID != "" {
			rec.LastNodeID = ""
			woc.updated = true
		}
	}
}

// deleteDisownedActors deletes the own actors disownRetriedActors took from
// their nodes. It asks as the workflow's cleanup does, so a delete the
// cleanup asked for before the retry is the one it waits for.
func (woc *wfOperationCtx) deleteDisownedActors(ctx context.Context) {
	if woc.actorCalls == nil {
		return
	}
	var names []string
	for _, rec := range woc.wf.Status.Actors {
		if rec.Key == "" && rec.LastNodeID == "" {
			names = append(names, rec.Name)
		}
	}
	for _, name := range names {
		rec := &woc.wf.Status.Actors[woc.actorRecordIndex(name)]
		log := woc.log.WithField("actor", name)
		if err := woc.deleteActor(actorcalls.CleanupCaller, rec); err != nil {
			woc.actorCallFailed(ctx, log, err, "Failed to delete an actor from before the retry; trying again later")
			continue
		}
		log.Info(ctx, "Deleted an actor from before the retry")
	}
}

// isActorNode reports whether node runs an actor step. It has no pod, and
// generic code ends it through endNode, which interrupts its task.
func isActorNode(node *wfv1.NodeStatus) bool {
	return node.Type == wfv1.NodeTypeActor
}

// actorRef is the runtime reference of the actor recorded as rec.
func (woc *wfOperationCtx) actorRef(rec *wfv1.ActorStatus) actors.ActorRef {
	return actors.ActorRef{Namespace: woc.wf.Namespace, Name: rec.Name}
}

// actorRecordIndex is the index of the record of the actor named name in
// status.actors, or -1.
func (woc *wfOperationCtx) actorRecordIndex(name string) int {
	return slices.IndexFunc(woc.wf.Status.Actors, func(a wfv1.ActorStatus) bool { return a.Name == name })
}

// keyedActorIndex is the index of the record of key, or -1. A key has one
// record, which a re-created actor of the key replaces.
func (woc *wfOperationCtx) keyedActorIndex(key string) int {
	return slices.IndexFunc(woc.wf.Status.Actors, func(a wfv1.ActorStatus) bool { return a.Key == key })
}

// liveKeyedActorIndex is the index of the record of key if its actor is not
// deleted, or -1.
func (woc *wfOperationCtx) liveKeyedActorIndex(key string) int {
	if i := woc.keyedActorIndex(key); i >= 0 && woc.wf.Status.Actors[i].State != wfv1.ActorDeleted {
		return i
	}
	return -1
}

// keyedActorRan reports whether an actor of key has run a step, so is never
// created again: what it held would be lost.
func (woc *wfOperationCtx) keyedActorRan(key string) bool {
	i := woc.keyedActorIndex(key)
	return i >= 0 && woc.wf.Status.Actors[i].StepCount > 0
}

// actorKeyCount is how many keys the workflow's records hold.
func (woc *wfOperationCtx) actorKeyCount() int {
	n := 0
	for _, a := range woc.wf.Status.Actors {
		if a.Key != "" {
			n++
		}
	}
	return n
}

// actorInUse reports whether the record's actor is in use by its last node:
// that node has started using it and the actor has not been settled since.
func actorInUse(rec *wfv1.ActorStatus) bool {
	return rec.State == wfv1.ActorCreating || rec.State == wfv1.ActorRunning
}

// hasActorsFinalizer reports whether wf holds the actors finalizer: it is
// still responsible for actors.
func hasActorsFinalizer(wf metav1.Object) bool {
	return slices.Contains(wf.GetFinalizers(), common.FinalizerActors)
}

// addActorRecord records rec, a new actor, and adds the actors finalizer to
// the workflow, which holds it until every recorded actor is deleted or
// released. The record of a key replaces the key's record, whose StepCount
// it keeps; any other is appended. It returns the record's index.
func (woc *wfOperationCtx) addActorRecord(rec wfv1.ActorStatus) int {
	idx := -1
	if rec.Key != "" {
		idx = woc.keyedActorIndex(rec.Key)
	}
	if idx >= 0 {
		rec.StepCount = woc.wf.Status.Actors[idx].StepCount
		woc.wf.Status.Actors[idx] = rec
	} else {
		woc.wf.Status.Actors = append(woc.wf.Status.Actors, rec)
		idx = len(woc.wf.Status.Actors) - 1
	}
	woc.newActorRecords = append(woc.newActorRecords, rec.Name)
	woc.addActorsFinalizer()
	woc.updated = true
	return idx
}

// addActorsFinalizer adds the actors finalizer to the workflow, unless it
// has it.
func (woc *wfOperationCtx) addActorsFinalizer() {
	if !hasActorsFinalizer(woc.wf) {
		woc.wf.SetFinalizers(append(woc.wf.GetFinalizers(), common.FinalizerActors))
		woc.updated = true
	}
}

// mergeLosesActors reports whether merging what the operation changed onto
// latest, a newer version of the workflow than it read, would drop the record
// of an actor, or the actors finalizer: a merge replaces status.actors and the
// finalizers whole. The actor would then never be deleted. isOutdated tells an
// outdated copy only once this controller has written the workflow, so one
// that has just started to lead can operate on such a copy.
func (woc *wfOperationCtx) mergeLosesActors(latest *wfv1.Workflow) bool {
	changed := func(a, b any) bool { return !equality.Semantic.DeepEqual(a, b) }
	return changed(woc.orig.Status.Actors, woc.wf.Status.Actors) && changed(woc.orig.Status.Actors, latest.Status.Actors) ||
		changed(woc.orig.Finalizers, woc.wf.Finalizers) && hasActorsFinalizer(woc.orig) != hasActorsFinalizer(latest)
}

// dropActorRecord removes the record of the deleted actor named name: a
// one-off actor's name stays on its node's actorTask.
func (woc *wfOperationCtx) dropActorRecord(name string) {
	woc.wf.Status.Actors = slices.DeleteFunc(woc.wf.Status.Actors, func(a wfv1.ActorStatus) bool { return a.Name == name })
	woc.updated = true
}

// recordActorGone records on rec that a runtime call found its actor
// missing, as Deleted, or crashed, as Crashed, and reports whether err said
// either.
func (woc *wfOperationCtx) recordActorGone(rec *wfv1.ActorStatus, err error) bool {
	switch {
	case errors.Is(err, actors.ErrNotFound):
		rec.State = wfv1.ActorDeleted
	case errors.Is(err, actors.ErrCrashed):
		rec.State = wfv1.ActorCrashed
	default:
		return false
	}
	woc.updated = true
	return true
}

// actorKeyDescription names the actor of key, or the node's own actor, in a
// node message.
func actorKeyDescription(key string) string {
	if key == "" {
		return "actor"
	}
	return fmt.Sprintf("actor key %q", key)
}

// actorMissingMessage fails a step whose actor has run a step and is now
// missing: it is never created again, as what it held would be lost.
func actorMissingMessage(key string) string {
	return fmt.Sprintf("%s has run and is now missing; it is not created again", actorKeyDescription(key))
}

// actorNotCreatedMessage fails a step that joins or forks the actor of key,
// or resumes its own actor, which no step has created.
func actorNotCreatedMessage(key string) string {
	return fmt.Sprintf("%s does not exist: no step has created it", actorKeyDescription(key))
}

// actorReleasedMessage fails a step on a key whose actor actorGC Retain has
// released: Argo never touches a released actor again.
func actorReleasedMessage(key string) string {
	return fmt.Sprintf("actor key %q was released when the workflow completed, and is never used again", key)
}

// actorKeysExceededMessage fails a step that would create the actor of one
// key more than a workflow may have.
func actorKeysExceededMessage(key string) string {
	return fmt.Sprintf("cannot create actor key %q: a workflow's actor steps may use at most %d keys", key, wfv1.MaxActorKeys)
}

// actorAgentDisabledMessage fails an actor step when the controller creates
// no argo-agent pods: an actor step is handed out by the workflow's
// argo-agent, so it would wait for one forever.
const actorAgentDisabledMessage = "actor templates need the workflow's argo-agent pod, which the workflow controller does not create while disableAgentPodCreation is set in workflow-controller-configmap"

// executeActor runs the actor node nodeName, whose processed template tmpl is
// an actor template.
func (woc *wfOperationCtx) executeActor(ctx context.Context, nodeName string, templateScope string, tmpl *wfv1.Template, orgTmpl wfv1.TemplateReferenceHolder, opts *executeTemplateOpts) (*wfv1.NodeStatus, error) {
	node, err := woc.wf.GetNodeByName(nodeName)
	isNew := err != nil
	if isNew {
		_, node = woc.initializeExecutableNode(ctx, nodeName, wfv1.NodeTypeActor, templateScope, tmpl, orgTmpl, opts.boundaryID, wfv1.NodePending, opts.nodeFlag, true)
	}
	if node.Fulfilled() {
		return node, nil
	}
	if node.ActorTask != nil {
		if !node.Phase.Completed() && actorTaskTakenBack(woc.cachedActorResult(node)) {
			// The operation that took its task back failed to write the
			// workflow, and nothing has ended the node in this one. The task
			// has a complete result, so it can't be offered again.
			woc.endActorNode(ctx, node, wfv1.NodeFailed, "the step's task was taken back before its actor received it")
			return woc.wf.GetNodeByName(nodeName)
		}
		// Its task is offered again until argo-agent hands it out, in case
		// the write that offered it failed.
		if node.Phase == wfv1.NodePending {
			if err := woc.offerActorTask(ctx, node, tmpl, opts); err != nil {
				return node, err
			}
		}
		return node, nil
	}
	if isNew && (tmpl.Actor.Key != "" || tmpl.Actor.ForkFrom != "") {
		// The caller links a new node into the node graph only once it
		// exists, and the check that steps sharing an actor are ordered
		// (checkActorUse) walks that graph, so the node starts using its
		// actor later in this operation, once linked.
		woc.deferredActorSteps = append(woc.deferredActorSteps, deferredActorStep{nodeName: nodeName, tmpl: tmpl, opts: opts})
		// It holds its place in spec.parallelism until then, so no more steps
		// are created than may start.
		woc.activePods++
		return node, nil
	}
	return woc.startActorStep(ctx, node, tmpl, opts)
}

// deferredActorStep is a new actor node that starts using its actor once
// the operation has linked it into the node graph.
type deferredActorStep struct {
	nodeName string
	tmpl     *wfv1.Template
	opts     *executeTemplateOpts
}

// startDeferredActorSteps starts the actor steps executeActor deferred,
// whose nodes are now linked into the node graph. A node it ends is looked
// at again by the next operation, which its parents then see.
func (woc *wfOperationCtx) startDeferredActorSteps(ctx context.Context) {
	steps := woc.deferredActorSteps
	woc.deferredActorSteps = nil
	for _, d := range steps {
		woc.activePods-- // from here the step counts once it claims its actor
		node, err := woc.wf.GetNodeByName(d.nodeName)
		if err != nil || node.Fulfilled() || node.ActorTask != nil {
			continue
		}
		started, err := woc.startActorStep(ctx, node, d.tmpl, d.opts)
		if err != nil {
			woc.log.WithField("nodeID", node.ID).WithError(err).Warn(ctx, "Failed to start an actor step")
			started = woc.markNodeError(ctx, node.Name, err)
		}
		if started != nil && started.Fulfilled() {
			woc.requeue()
		}
	}
}

// errorActorNode ends the unstarted actor node Error with message.
func (woc *wfOperationCtx) errorActorNode(ctx context.Context, node *wfv1.NodeStatus, message string) *wfv1.NodeStatus {
	woc.log.WithFields(logging.Fields{"nodeID": node.ID, "message": message}).Info(ctx, "Actor step failed")
	return woc.markNodePhase(ctx, node.Name, wfv1.NodeError, message)
}

// waitActorNode leaves the node Pending with message, and looks at it again
// after wait.
func (woc *wfOperationCtx) waitActorNode(ctx context.Context, node *wfv1.NodeStatus, message string, wait time.Duration) *wfv1.NodeStatus {
	woc.requeueAfter(wait)
	return woc.markNodePhase(ctx, node.Name, wfv1.NodePending, message)
}

// actorStepRefusal says why the actor node of the template tmpl cannot
// start, as the workflow stands, or is "".
func (woc *wfOperationCtx) actorStepRefusal(ctx context.Context, tmpl *wfv1.Template) string {
	a := tmpl.Actor
	switch {
	case woc.actorCalls == nil:
		return actorRuntimeNotConfiguredMessage
	case woc.controller.Config.DisableAgentPodCreation:
		return actorAgentDisabledMessage
	case woc.wf.DeletionTimestamp != nil:
		return "the workflow is being deleted, so no actor is started"
	case tmpl.Memoize != nil:
		// Validation can't see a template behind a templateRef that holds a
		// variable.
		return validate.ActorMemoizeMessage(tmpl.Name)
	case a.Image != "" && config.CheckImageDigest(a.Image) != nil:
		// A parameterised image is checked once resolved.
		return validate.ActorImageNotPinnedMessage(tmpl.Name, a.Image)
	}
	// A template reached through a reference, and a parameterised store, are
	// known only now.
	if err := validate.CheckActorSize(tmpl, woc.actorMaxSize()); err != nil {
		return err.Error()
	}
	if err := woc.checkActorTemplateStores(ctx, tmpl); err != nil {
		return err.Error()
	}
	return ""
}

// actorMaxSize is actors.limits.max of the operation's runtime.
func (woc *wfOperationCtx) actorMaxSize() config.ActorSize {
	if cfg := woc.actorSettings.Config; cfg != nil {
		return cfg.Limits.Max
	}
	return config.ActorSize{}
}

// startActorStep makes the actor of the Pending node exist and run, and once
// it runs offers the node's task to argo-agent.
func (woc *wfOperationCtx) startActorStep(ctx context.Context, node *wfv1.NodeStatus, tmpl *wfv1.Template, opts *executeTemplateOpts) (*wfv1.NodeStatus, error) {
	a := tmpl.Actor
	if !woc.GetShutdownStrategy().ShouldExecute(opts.onExitTemplate) {
		woc.markNodeFailedOnShutdown(ctx, node.Name, shutdownMessage(woc.GetShutdownStrategy()))
		return node, nil
	}
	if _, start, err := taskActiveDeadlineSeconds(tmpl, woc.workflowDeadline, opts.onExitTemplate, time.Now()); err != nil {
		return woc.errorActorNode(ctx, node, err.Error()), nil
	} else if !start {
		// As a pod is not created past the workflow deadline, the actor is
		// not resumed, nor the task offered.
		return woc.markNodePhase(ctx, node.Name, wfv1.NodeFailed, common.DeadlineExceededMessage), nil
	}
	if refusal := woc.actorStepRefusal(ctx, tmpl); refusal != "" {
		return woc.errorActorNode(ctx, node, refusal), nil
	}
	// A template the executor cannot be given, such as one whose archive
	// location keeps a variable unresolved, fails the step before its actor
	// is created or resumed.
	if _, tmplErr := woc.actorExecutorTemplate(ctx, tmpl, woc.actorTaskName(node, tmpl)); tmplErr != nil {
		return woc.errorActorNode(ctx, node, tmplErr.Error()), nil
	}
	if !woc.nodeUsesActor(node.ID) {
		// Once, before the step claims its actor.
		if message, svcErr := woc.checkActorAgentService(ctx); svcErr != nil {
			return woc.requeueIfTransientErr(ctx, svcErr, node.Name)
		} else if message != "" {
			return woc.errorActorNode(ctx, node, message), nil
		}
	}

	if a.ForkFrom != "" && woc.keyedActorIndex(a.ForkFrom) < 0 {
		return woc.errorActorNode(ctx, node, actorNotCreatedMessage(a.ForkFrom)), nil
	}
	if refusal := woc.checkActorUse(node, a); refusal != "" {
		return woc.refuseActorNode(ctx, node, refusal), nil
	}
	idx, created, refusal := woc.actorFor(node, a)
	if refusal != "" {
		return woc.errorActorNode(ctx, node, refusal), nil
	}
	rec := &woc.wf.Status.Actors[idx]
	if created || slices.Contains(woc.newActorRecords, rec.Name) {
		// The record is persisted before the actor is started: only a later
		// operation, which finds it in the workflow, starts the actor. One
		// that reads the workflow from before this write is skipped, and
		// tried again soon (retryOutdatedActors).
		return woc.waitActorNode(ctx, node, "recording the actor before starting it", woc.controller.shortActorRequeueDelay()), nil
	}
	if a.Image != "" && rec.Image != "" && a.Image != rec.Image {
		return woc.errorActorNode(ctx, node, fmt.Sprintf("%s was created from image %s, not %s: an actor's image never changes", actorKeyDescription(rec.Key), rec.Image, a.Image)), nil
	}

	if rec.LastNodeID != node.ID && actorInUse(rec) {
		if last, getErr := woc.wf.Status.Nodes.Get(rec.LastNodeID); getErr == nil && last.Phase.Completed() {
			// The actor of a step whose task was interrupted stays busy
			// until the task stops, or its grace period and backstop pass:
			// no later step restores it or takes it over before then.
			if wait := woc.actorGraceLeft(last); wait > 0 && !woc.actorSettling(rec, last) {
				return woc.waitActorNode(ctx, node, fmt.Sprintf("waiting for the interrupted task of step %q to stop", wfutil.ActorStepName(woc.wf.Status.Nodes, last)), wait), nil
			}
			// A failed attempt's actor is restored before the next attempt
			// uses it, even when both happen in this operation.
			if woc.actorRestorable(rec, last) {
				woc.restoreActor(ctx, rec, last)
				wait := woc.controller.shortActorRequeueDelay()
				if woc.attemptBeingRestored(last) {
					// The call is out, and queues the workflow as it
					// returns, or it failed, and is not tried again and
					// again without a pause.
					wait = woc.controller.requeueTime
				}
				return woc.waitActorNode(ctx, node, "restoring the actor before the retry", wait), nil
			}
		}
	}

	setup := woc.actorCalls.Agent(woc.wf.UID)
	woc.actorAgent = &setup
	req, refusal := woc.actorStartRequest(rec, a, setup)
	if refusal != "" {
		return woc.errorActorNode(ctx, node, refusal), nil
	}
	if ready, reason := woc.agentReady(); !ready {
		// The executor in the actor calls argo-agent at once.
		message := "waiting for argo-agent to be ready"
		if reason != "" {
			message += ": " + reason
		}
		return woc.waitActorNode(ctx, node, message, actorStartPollInterval), nil
	}
	if offered := woc.offeredActorTasks(rec.Name, node); len(offered) > 0 {
		return woc.waitActorNode(ctx, node, woc.removeOfferedActorTasks(ctx, node, offered), actorStartPollInterval), nil
	}
	// The step owns the actor from here, so the step before it, which may
	// have ended in this operation, does not suspend it while the checkpoint
	// is out.
	woc.claimActor(rec, node)
	if wait, failure, cpErr := woc.checkpointActor(ctx, rec, node); cpErr != nil {
		return woc.actorCallWaits(ctx, node, rec, "checkpoint", cpErr)
	} else if failure != "" {
		return woc.errorActorNode(ctx, node, failure), nil
	} else if wait != "" {
		return woc.waitActorNode(ctx, node, wait, actorStartPollInterval), nil
	}
	if waiting, staleErr := woc.removeStaleActorResult(ctx, node, rec.Name); staleErr != nil {
		return woc.requeueIfTransientErr(ctx, staleErr, node.Name)
	} else if waiting {
		return woc.waitActorNode(ctx, node, "removing the task result of an earlier run of the step", actorStartPollInterval), nil
	}

	res, err := woc.actorCalls.Start(node.ID, req)
	if done, ended, endErr := woc.actorStartFailed(ctx, node, rec, a, req, res, err); done {
		return ended, endErr
	}
	rec.State = wfv1.ActorRunning
	rec.StepCount++
	woc.updated = true
	return woc.dispatchActorTask(ctx, node, tmpl, opts, rec.Name, woc.actorRetryNotice(ctx, rec, node))
}

// removeStaleActorResult deletes the node's task result, as cached, if it
// was handed to another actor than actorName, which the node is about to
// hand its task to: it is left from an earlier run of the step, which argo
// retry ran again under the same node ID. argo-agent would find it, and not
// hand the new task out. It reports whether the node waits for the deletion
// to reach the cache.
func (woc *wfOperationCtx) removeStaleActorResult(ctx context.Context, node *wfv1.NodeStatus, actorName string) (bool, error) {
	stale := woc.cachedTaskResult(node.ID)
	if stale == nil || actorResultHandedTo(stale) == actorName {
		return false, nil
	}
	err := woc.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskResults(woc.wf.Namespace).Delete(ctx, stale.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &stale.UID}})
	if err != nil && !apierr.IsNotFound(err) && !apierr.IsConflict(err) {
		return false, err
	}
	woc.log.WithFields(logging.Fields{"nodeID": node.ID, "uid": stale.UID}).Info(ctx, "Deleted the task result of an earlier run of an actor step")
	return true, nil
}

// actorStartRequest is the request that starts rec, the actor of the actor
// template a, whose workflow's argo-agent is set up as setup, or why the node
// cannot start.
func (woc *wfOperationCtx) actorStartRequest(rec *wfv1.ActorStatus, a *wfv1.ActorTemplate, setup actors.AgentSetup) (actors.StartRequest, string) {
	req := actors.StartRequest{
		Actor:     woc.actorRef(rec),
		Image:     a.Image,
		Resources: actorResources(a),
		Network:   woc.actorNetwork(setup),
		// An actor that has run a step is never created again.
		RequireExisting: rec.StepCount > 0,
	}
	if a.ForkFrom != "" && rec.StepCount == 0 {
		src := woc.liveKeyedActorIndex(a.ForkFrom)
		switch {
		case src < 0 && woc.keyedActorRan(a.ForkFrom):
			return req, actorMissingMessage(a.ForkFrom)
		case src < 0:
			return req, actorNotCreatedMessage(a.ForkFrom)
		}
		req.ForkFrom = woc.wf.Status.Actors[src].Name
	}
	return req, ""
}

// actorStartFailed applies the outcome of the Start req made for the node,
// res or err, unless the actor is ready: it fails the node, or leaves it
// waiting. It reports whether it did, with the node and error to return.
func (woc *wfOperationCtx) actorStartFailed(ctx context.Context, node *wfv1.NodeStatus, rec *wfv1.ActorStatus, a *wfv1.ActorTemplate, req actors.StartRequest, res actors.StartResult, err error) (bool, *wfv1.NodeStatus, error) {
	switch {
	case actors.IsTransient(err):
		// Including while the call is out: the node says so.
		waiting, requeueErr := woc.actorCallWaits(ctx, node, rec, "start", err)
		return true, waiting, requeueErr
	case errors.Is(err, actors.ErrNotFound) && !req.RequireExisting:
		return true, woc.errorActorNode(ctx, node, actorNotCreatedMessage(rec.Key)), nil
	case errors.Is(err, actors.ErrSourceUnusable):
		return true, woc.errorActorNode(ctx, node, fmt.Sprintf("cannot fork actor key %q: %v", a.ForkFrom, err)), nil
	case errors.Is(err, actors.ErrNamespaceNotServed):
		return true, woc.errorActorNode(ctx, node, fmt.Sprintf("actor templates are not available in namespace %q: the actor runtime does not serve it", woc.wf.Namespace)), nil
	case woc.recordActorGone(rec, err) && rec.State == wfv1.ActorDeleted:
		return true, woc.errorActorNode(ctx, node, actorMissingMessage(rec.Key)), nil
	case err != nil && rec.State == wfv1.ActorCrashed:
		return true, woc.errorActorNode(ctx, node, "actor crashed: "+err.Error()), nil
	case err != nil:
		return true, woc.errorActorNode(ctx, node, err.Error()), nil
	case !res.Ready:
		message := res.Message
		if message == "" {
			message = "waiting for the actor to start"
		}
		woc.controller.actorRuntime.setWait(actorWaitKey(node, rec, "start"), message)
		return true, woc.waitActorNode(ctx, node, message, actorStartPollInterval), nil
	}
	return false, nil, nil
}

// actorCallWaits leaves the node waiting for call, the start or checkpoint of
// rec, which failed with the transient err, or is still out. A call made again keeps the
// message of the last one's answer until it answers itself: switching to
// "the actor is starting" and back for each call would write the workflow
// twice for each, though nothing changed.
func (woc *wfOperationCtx) actorCallWaits(ctx context.Context, node *wfv1.NodeStatus, rec *wfv1.ActorStatus, call string, err error) (*wfv1.NodeStatus, error) {
	key := actorWaitKey(node, rec, call)
	if !actorcalls.IsPending(err) {
		woc.controller.actorRuntime.setWait(key, err.Error())
	} else if message := woc.controller.actorRuntime.wait(key); message != "" {
		err = actors.Transient(errors.New(message))
	}
	return woc.requeueIfTransientErr(ctx, err, node.Name)
}

// actorFor finds or creates the record of the actor the node runs in. It
// returns the record's index, whether it was created in this operation, or
// a refusal for the node.
func (woc *wfOperationCtx) actorFor(node *wfv1.NodeStatus, a *wfv1.ActorTemplate) (idx int, created bool, refusal string) {
	if a.Key == "" {
		if found := woc.ownActorIndex(node.ID); found >= 0 {
			return found, false, ""
		}
		idx = woc.addActorRecord(wfv1.ActorStatus{Name: woc.newOwnActorName(), State: wfv1.ActorCreating, Image: woc.newActorImage(a), Resources: woc.newActorResources(a)})
		woc.claimActor(&woc.wf.Status.Actors[idx], node)
		return idx, true, ""
	}
	previous := ""
	if found := woc.keyedActorIndex(a.Key); found >= 0 {
		rec := &woc.wf.Status.Actors[found]
		switch {
		case rec.State == wfv1.ActorReleased:
			return -1, false, actorReleasedMessage(a.Key)
		case rec.State != wfv1.ActorDeleted:
			return found, false, ""
		case rec.StepCount > 0:
			return -1, false, actorMissingMessage(a.Key)
		}
		previous = rec.Name
	}
	switch {
	case a.Image == "" && a.ForkFrom == "":
		return -1, false, actorNotCreatedMessage(a.Key)
	case previous == "" && woc.actorKeyCount() >= wfv1.MaxActorKeys:
		return -1, false, actorKeysExceededMessage(a.Key)
	}
	idx = woc.addActorRecord(wfv1.ActorStatus{Name: woc.newKeyedActorName(a.Key, previous), Key: a.Key, State: wfv1.ActorCreating, Image: woc.newActorImage(a), Resources: woc.newActorResources(a)})
	woc.claimActor(&woc.wf.Status.Actors[idx], node)
	return idx, true, ""
}

// newActorImage is the image of the actor the template creates: its own, or
// the image of the actor it forks.
func (woc *wfOperationCtx) newActorImage(a *wfv1.ActorTemplate) string {
	if a.ForkFrom != "" {
		if src := woc.keyedActorIndex(a.ForkFrom); src >= 0 {
			return woc.wf.Status.Actors[src].Image
		}
	}
	return a.Image
}

// newActorResources is the size of the actor the template creates: its own
// from its image, with the default size for what it does not set, as the
// runtime creates it, or the size of the actor it forks.
func (woc *wfOperationCtx) newActorResources(a *wfv1.ActorTemplate) *wfv1.ActorResources {
	if a.ForkFrom != "" {
		if src := woc.keyedActorIndex(a.ForkFrom); src >= 0 {
			return woc.wf.Status.Actors[src].Resources.DeepCopy()
		}
		return nil
	}
	size := actorResources(a)
	defaults := config.DefaultActorSize()
	if size.CPU.IsZero() {
		size.CPU = *defaults.CPU
	}
	if size.Memory.IsZero() {
		size.Memory = *defaults.Memory
	}
	return &wfv1.ActorResources{CPU: size.CPU, Memory: size.Memory}
}

// actorResources is the size of an actor created from the template's image:
// its limits, else its requests. Zero values take the default size.
func actorResources(a *wfv1.ActorTemplate) actors.Resources {
	var size actors.Resources
	if q, _, ok := actors.SizeField(a.Resources, apiv1.ResourceCPU); ok {
		size.CPU = q
	}
	if q, _, ok := actors.SizeField(a.Resources, apiv1.ResourceMemory); ok {
		size.Memory = q
	}
	return size
}

// actorNetwork is what an actor of the workflow may reach: the workflow's
// argo-agent, with a token for the workflow's audience, and the S3 store of
// the artifact repository, unless the runtime's configuration lets every
// actor reach that store. The steps' artifacts are in no other store
// (actorStoreRefusal), so the network of a shared actor, fixed when it first
// runs, suits every step that uses it.
func (woc *wfOperationCtx) actorNetwork(setup actors.AgentSetup) actors.Network {
	n := actors.Network{
		Agent:         actors.Endpoint{Host: actors.AgentHost(actorAgentKey(woc.wf.UID), woc.wf.Namespace, setup.ClusterDomain), Port: actors.AgentPort},
		AgentAudience: setup.Audience,
	}
	if repo := woc.artifactRepository; repo != nil && repo.S3 != nil && repo.S3.Endpoint != "" {
		// A repository actors can't use is refused to the steps that do
		// (actorArtifactRepositoryRefusal).
		if adminAdmits, err := actors.CheckS3Store(repo.S3.S3Bucket, woc.actorAdminHosts()); err == nil && !adminAdmits {
			store := actors.S3StoreOf(repo.S3.S3Bucket)
			n.Stores = append(n.Stores, actors.Endpoint{Host: store.Host, Port: store.Port, TLS: store.Secure})
		}
	}
	return n
}

// checkActorAgentService checks that the namespace has the headless Service
// argo-agents, through which actors reach argo-agent, and returns the node
// message if it has none or the controller may not read it. The namespace's
// administrator creates it, with the permission to read it, so the controller
// needs no permission on Services elsewhere.
func (woc *wfOperationCtx) checkActorAgentService(ctx context.Context) (string, error) {
	_, err := woc.controller.kubeclientset.CoreV1().Services(woc.wf.Namespace).Get(ctx, actors.AgentService, metav1.GetOptions{})
	switch {
	case apierr.IsNotFound(err):
		return fmt.Sprintf("namespace %q has no Service %s, through which actors reach argo-agent: an administrator must prepare the namespace for actor steps, see %s", woc.wf.Namespace, actors.AgentService, actorNamespaceSetupDocs), nil
	case apierr.IsForbidden(err):
		return fmt.Sprintf("the workflow controller may not read the Service %s in namespace %q: %v; an administrator must prepare the namespace for actor steps, see %s", actors.AgentService, woc.wf.Namespace, err, actorNamespaceSetupDocs), nil
	}
	return "", err
}

// agentReady reports whether the workflow's argo-agent pod is running and
// ready, as an actor is resumed only then: its executor calls argo-agent at
// once. If not, it returns why the pod is waiting, if it says: an init
// container's waiting reason first, as argo-agent's pod has one. A pod that
// does not serve actors is never ready: createAgentPod replaces it.
func (woc *wfOperationCtx) agentReady() (bool, string) {
	pod, err := woc.controller.PodController.GetPod(woc.wf.Namespace, woc.getAgentPodName())
	if err != nil || pod == nil {
		return false, ""
	}
	if !agentServesActors(pod) {
		return false, "the running one does not serve actors, and is replaced once no HTTP or plugin step is running"
	}
	if pod.Status.Phase == apiv1.PodRunning && podutils.IsPodReady(pod) {
		return true, ""
	}
	if reason, waiting := containerWaitingReason(pod.Status.InitContainerStatuses); waiting {
		return false, reason
	}
	if reason, waiting := containerWaitingReason(pod.Status.ContainerStatuses); waiting {
		// Such as CrashLoopBackOff, while argo-agent restarts.
		return false, reason
	}
	return false, getPendingReason(pod)
}

// dispatchActorTask records the node's task as handed to the running actor
// actorName, and offers it to argo-agent, with notice as the node's message.
func (woc *wfOperationCtx) dispatchActorTask(ctx context.Context, node *wfv1.NodeStatus, tmpl *wfv1.Template, opts *executeTemplateOpts, actorName, notice string) (*wfv1.NodeStatus, error) {
	updated := node.DeepCopy()
	updated.ActorTask = &wfv1.ActorTaskStatus{
		ActorName:    actorName,
		DispatchedAt: metav1.Now(),
		Deadline:     actorTaskDeadline(woc.workflowDeadline, tmpl, node, opts, time.Now()),
	}
	updated.Message = notice
	woc.wf.Status.Nodes.Set(ctx, node.ID, *updated)
	woc.updated = true
	woc.log.WithFields(logging.Fields{"nodeID": node.ID, "actor": actorName}).Info(ctx, "Offering actor task")
	if err := woc.offerActorTask(ctx, updated, tmpl, opts); err != nil {
		return updated, err
	}
	return updated, nil
}

// offerActorTask adds the dispatched node's task to the WorkflowTaskSet this
// operation writes: the template as the executor runs it in spec.tasks, and
// its hand-out settings in spec.actorDispatch.
func (woc *wfOperationCtx) offerActorTask(ctx context.Context, node *wfv1.NodeStatus, tmpl *wfv1.Template, opts *executeTemplateOpts) error {
	ctx = woc.controller.tracing.ContextWithNode(ctx, woc.wf.Name, woc.wf.Namespace, node.ID)
	executorTmpl, err := woc.actorExecutorTemplate(ctx, tmpl, woc.actorTaskName(node, tmpl))
	if err != nil {
		return err
	}
	includeScriptOutput, err := woc.includeScriptOutput(ctx, node.Name, opts.boundaryID)
	if err != nil {
		return err
	}
	task := wfv1.ActorTask{
		ActorName:           node.ActorTask.ActorName,
		IncludeScriptOutput: includeScriptOutput,
		Deadline:            node.ActorTask.Deadline,
		TraceContext:        traceContext(ctx),
	}
	// As for a pod, progress is reported only when both ticks are set.
	if woc.controller.progressPatchTickDuration != 0 && woc.controller.progressFileTickDuration != 0 {
		task.ProgressPatchTickDuration = &metav1.Duration{Duration: woc.controller.progressPatchTickDuration}
		task.ProgressFileTickDuration = &metav1.Duration{Duration: woc.controller.progressFileTickDuration}
	}
	woc.taskSet[node.ID] = *executorTmpl
	woc.actorDispatch[node.ID] = task
	return nil
}

// actorExecutorTemplate is the actor template tmpl as the executor in the
// actor runs it: a container template, or a script template when it has a
// source, prepared as a pooled task's is with taskName as its task name
// (podlessTaskTemplate).
func (woc *wfOperationCtx) actorExecutorTemplate(ctx context.Context, tmpl *wfv1.Template, taskName string) (*wfv1.Template, error) {
	t := tmpl.DeepCopy()
	a := t.Actor
	t.Actor = nil
	c := apiv1.Container{
		Name:       common.MainContainerName,
		Image:      a.Image,
		Command:    a.Command,
		Args:       a.Args,
		WorkingDir: a.WorkingDir,
		Env:        a.Env,
	}
	if a.Source != "" {
		t.Script = &wfv1.ScriptTemplate{Container: c, Source: a.Source}
	} else {
		t.Container = &c
	}
	return podlessTaskTemplate(ctx, t, woc.artifactRepository, &woc.execWf.Spec, &woc.controller.Config, woc.globalParams(), taskName)
}

// actorTaskName is the task name of the node's task, which its executor
// takes as its pod name.
func (woc *wfOperationCtx) actorTaskName(node *wfv1.NodeStatus, tmpl *wfv1.Template) string {
	return wfutil.GeneratePodName(woc.wf.Name, node.Name, tmpl.Name, node.ID, wfutil.GetPodNameVersion())
}

// actorTaskTakenBack reports whether argo-agent completed result without a
// phase, as the controller had taken the task back before argo-agent handed it
// out (confirmOffer in package actoragent): the step never ran.
func actorTaskTakenBack(result *wfv1.WorkflowTaskResult) bool {
	return result != nil && outputsFinalized(result) && result.Phase == ""
}

// reconcileActorResult applies result to its node if it is an actor node's,
// and reports whether it was. Only the result of the node's task applies
// (cachedActorResult): argo-agent creates it just before it hands the task
// out, which makes the node Running, and once the executor has written its
// outputs, the node takes its phase and message. A node failed while its task
// was out, as by a stop, keeps its phase and message and takes only the
// outputs, for which it waits (interruptActorNode). A result argo-agent
// completed as taken back (actorTaskTakenBack), or one for any other node that
// has ended, is ignored.
func (woc *wfOperationCtx) reconcileActorResult(ctx context.Context, result *wfv1.WorkflowTaskResult) bool {
	node, err := woc.wf.Status.Nodes.Get(result.Name)
	if err != nil || !isActorNode(node) {
		return false
	}
	task := node.ActorTask
	if node.Fulfilled() || task == nil || !actorResultOf(node, result) {
		return true
	}
	if actorTaskTakenBack(result) {
		// The step never ran. Whatever made the controller take its task back
		// ends the node, with its own phase and message (interruptActorNode),
		// or else executeActor does. A node already ended waits no more
		// (checkInterruptedActorNodes).
		return true
	}
	updated := node.DeepCopy()
	if task.TaskResultUID == "" {
		updated.ActorTask.TaskResultUID = result.UID
	}
	if result.Outputs.HasOutputs() {
		updated.Outputs = result.Outputs.DeepCopy()
	}
	if result.Progress.IsValid() {
		updated.Progress = result.Progress
	}
	if updated.Phase == wfv1.NodePending {
		updated.Phase = wfv1.NodeRunning
	}
	woc.wf.Status.Nodes.Set(ctx, node.ID, *updated)
	woc.updated = true
	if outputsFinalized(result) && result.Phase.Fulfilled(nil) {
		if actorNodeInterrupted(updated) {
			woc.finishInterruptedActorNode(ctx, node.ID, "its task reported its final result")
			return true
		}
		message := result.Message
		if message == "" && strings.HasPrefix(updated.Message, "retrying in actor") {
			// The retry notice stays on the attempt that restarted from the
			// checkpoint.
			message = updated.Message
		}
		woc.endActorNode(ctx, updated, result.Phase, message)
	}
	return true
}

// actorResultOf reports whether result is the result of the dispatched actor
// node's task: the one whose UID the node recorded, or, before it recorded
// one, the one handed to the node's actor. A result left from an earlier run
// of the node, which argo retry ran again under the same ID, was handed to
// another actor (newOwnActorName); argo retry runs no step with a key or
// forkFrom again.
func actorResultOf(node *wfv1.NodeStatus, result *wfv1.WorkflowTaskResult) bool {
	if uid := node.ActorTask.TaskResultUID; uid != "" {
		return uid == result.UID
	}
	return actorResultHandedTo(result) == node.ActorTask.ActorName
}

// actorResultHandedTo is the name of the actor argo-agent handed the task of
// result to, as its common.AnnotationKeyActorTask annotation records, or "".
func actorResultHandedTo(result *wfv1.WorkflowTaskResult) string {
	var record struct {
		ActorTask struct {
			ActorName string `json:"actorName"`
		} `json:"actorTask"`
	}
	if err := json.Unmarshal([]byte(result.Annotations[common.AnnotationKeyActorTask]), &record); err != nil {
		return ""
	}
	return record.ActorTask.ActorName
}

// setActorResourcesDuration sets the resources duration of node if it is an
// actor node that has ended after its task was offered: its actor's size,
// recorded when it was created, times the time from then to the end of the
// step.
func (woc *wfOperationCtx) setActorResourcesDuration(node *wfv1.NodeStatus) {
	if node.ActorTask == nil || !node.Phase.Completed() || node.FinishedAt.IsZero() {
		return
	}
	idx := woc.actorRecordIndex(node.ActorTask.ActorName)
	if idx < 0 || woc.wf.Status.Actors[idx].Resources == nil {
		return
	}
	size := woc.wf.Status.Actors[idx].Resources
	node.ResourcesDuration = resource.DurationForActor(apiv1.ResourceList{apiv1.ResourceCPU: size.CPU, apiv1.ResourceMemory: size.Memory}, node.ActorTask.DispatchedAt.Time, node.FinishedAt.Time)
}

// reconcileActors deletes the own actors left from before an argo retry,
// polls the actors of the actor nodes whose tasks are out, ends the nodes of
// tasks that are overdue, and settles the actors of the actor steps that
// have ended.
func (woc *wfOperationCtx) reconcileActors(ctx context.Context) {
	if len(woc.wf.Status.Actors) == 0 {
		return
	}
	woc.deleteDisownedActors(ctx)
	woc.backstopActorTasks(ctx)
	woc.pollActors(ctx)
	woc.endActorSteps(ctx, false)
}

// pollActors polls, at most every actorCrashPollInterval, the actor of each
// unended actor node whose task is out, as the runtime has no watch: it asks
// the pool for the actor's status, and applies the answer (actorPolled). The
// answer that an actor is well queues nothing, so the operation that finds it,
// the one queued for the next poll, also asks for that poll. A node whose
// runtime was removed while the workflow ran fails Error rather than hang.
func (woc *wfOperationCtx) pollActors(ctx context.Context) {
	calls := woc.actorCalls
	interval := actorCrashPollInterval
	for _, node := range woc.wf.Status.Nodes {
		if !isActorNode(&node) || node.Fulfilled() || node.ActorTask == nil {
			continue
		}
		idx := woc.actorRecordIndex(node.ActorTask.ActorName)
		if idx < 0 {
			continue
		}
		rec := &woc.wf.Status.Actors[idx]
		if calls == nil {
			woc.endActorNode(ctx, &node, wfv1.NodeError, actorRuntimeNotConfiguredMessage)
			continue
		}
		ref := woc.actorRef(rec)
		if _, answered := calls.Asked(ref, node.ID, actorcalls.OpStatus); answered {
			status, err := calls.Status(node.ID, ref)
			if woc.actorPolled(ctx, &node, rec, status, err) {
				continue
			}
		}
		due, wait := woc.controller.actorRuntime.pollDue(ref, interval)
		if !due {
			woc.requeueAfter(wait)
			continue
		}
		woc.requeueAfter(interval)
		if _, err := calls.Status(node.ID, ref); !actorcalls.IsPending(err) {
			// The pool has stopped: it is being replaced, or the controller
			// leads no more.
			woc.log.WithFields(logging.Fields{"nodeID": node.ID, "actor": rec.Name}).WithError(err).Warn(ctx, "Failed to poll an actor")
		}
	}
}

// actorPolled applies the answer of a poll of rec, the actor of the unended
// node: a crashed actor fails the node Error, and an actor that has gone fails
// it too, as it is never created again. A node already failed, which waits for
// its interrupted task's result, waits no more in either case. It reports
// whether it ended the node; a poll that failed is only logged.
func (woc *wfOperationCtx) actorPolled(ctx context.Context, node *wfv1.NodeStatus, rec *wfv1.ActorStatus, status actors.Status, err error) bool {
	switch {
	case woc.recordActorGone(rec, err) && rec.State == wfv1.ActorDeleted:
		woc.endActorNode(ctx, node, wfv1.NodeError, actorMissingMessage(rec.Key))
	case err != nil && rec.State != wfv1.ActorCrashed:
		woc.log.WithFields(logging.Fields{"nodeID": node.ID, "actor": rec.Name}).WithError(err).Warn(ctx, "Failed to poll an actor")
		return false
	case err != nil || status.State == actors.StateCrashed:
		reason := status.Reason
		if err != nil {
			reason = err.Error()
		}
		// Nothing is left to interrupt: endActorStep settles the actor
		// without waiting.
		woc.actorsCrashed = append(woc.actorsCrashed, rec.Name)
		woc.endActorNode(ctx, node, wfv1.NodeError, woc.actorCrashMessage(ctx, node, reason))
	default:
		return false
	}
	return true
}

// actorCrashMessage is the message of the node whose actor crashed, with why
// the node is not retried when its retry policy doesn't retry an Error.
func (woc *wfOperationCtx) actorCrashMessage(ctx context.Context, node *wfv1.NodeStatus, reason string) string {
	message := "actor crashed: " + reason
	if parent := woc.retryParent(node); parent != nil {
		if tmpl, err := woc.GetNodeTemplate(ctx, parent); err == nil && tmpl != nil {
			if rs := woc.retryStrategy(tmpl); rs != nil {
				if policy := rs.RetryPolicyActual(); policy == wfv1.RetryPolicyOnFailure {
					message += fmt.Sprintf("; not retried because retryPolicy is %s", policy)
				}
			}
		}
	}
	return message
}

// retryParent is the Retry node the node is an attempt of, or nil.
func (woc *wfOperationCtx) retryParent(node *wfv1.NodeStatus) *wfv1.NodeStatus {
	return retryParentByName(woc.wf, node.ID)
}

// endActorNode ends the unended actor node with phase and message: no
// result of its task applies after this, and its actorDispatch entry leaves
// the task set, which interrupts the task if it is out. A node already failed,
// which waits for its interrupted task's result, keeps its phase and message,
// and waits no more.
func (woc *wfOperationCtx) endActorNode(ctx context.Context, node *wfv1.NodeStatus, phase wfv1.NodePhase, message string) {
	if actorNodeInterrupted(node) {
		woc.finishInterruptedActorNode(ctx, node.ID, message)
		return
	}
	woc.log.WithFields(logging.Fields{"nodeID": node.ID, "phase": phase, "message": message}).Info(ctx, "Ending actor step")
	woc.markNodePhase(ctx, node.Name, phase, message)
}

// endActorSteps settles the actor of every actor step that has ended while
// using it: an own actor is deleted, and a keyed actor suspended, by the
// operation's last pass only, so that a step that runs next in the operation
// finds the call asked for. An actor the runtime fails to settle stays in
// use, and is settled at a later reconcile.
func (woc *wfOperationCtx) endActorSteps(ctx context.Context, last bool) {
	for _, name := range woc.actorNamesInUse() {
		idx := woc.actorRecordIndex(name)
		if idx < 0 {
			continue
		}
		rec := &woc.wf.Status.Actors[idx]
		node, err := woc.wf.Status.Nodes.Get(rec.LastNodeID)
		if err != nil || !node.Fulfilled() {
			continue
		}
		if woc.actorCalls == nil {
			// Nothing can be settled, but a failed attempt's Retry node
			// must not wait for a restore that cannot happen.
			if woc.actorRestorable(rec, node) {
				woc.actorRestoreRefused(ctx, rec, woc.retryParent(node), fmt.Sprintf("cannot restore actor for key %q for the next attempt: %s", rec.Key, actorRuntimeNotConfiguredMessage))
			}
			continue
		}
		woc.endActorStep(ctx, rec, node, last)
	}
	woc.clearActorCheckpoints()
}

// actorNamesInUse are the names of the actors in use by a node, which
// endActorStep may drop from status.actors as it goes.
func (woc *wfOperationCtx) actorNamesInUse() []string {
	var names []string
	for _, rec := range woc.wf.Status.Actors {
		if actorInUse(&rec) && rec.LastNodeID != "" {
			names = append(names, rec.Name)
		}
	}
	return names
}

// endActorStep settles rec, the actor of the ended node: it restores one the
// node's retryStrategy holds a checkpoint of, deletes an own actor, or one
// created for the node that never ran a step, and suspends a keyed one,
// which records whether it crashed or has gone. A step ended while its task
// was out, other than by its own result, had its task interrupted: its actor
// is settled only once the executor has reported, or the grace period is over
// (actorGraceLeft), so the task can stop. A keyed actor is suspended only by
// the operation's last pass, unless an earlier operation asked for it, and
// not at all once the workflow has completed and finishWorkflowActors deletes
// it: its snapshot would be thrown away.
func (woc *wfOperationCtx) endActorStep(ctx context.Context, rec *wfv1.ActorStatus, node *wfv1.NodeStatus, last bool) {
	if wait := woc.actorGraceLeft(node); wait > 0 && !woc.actorSettling(rec, node) {
		woc.requeueAfter(wait)
		return
	}
	log := woc.log.WithFields(logging.Fields{"nodeID": node.ID, "actor": rec.Name, "key": rec.Key})
	if woc.actorRestorable(rec, node) {
		woc.restoreActor(ctx, rec, node)
		return
	}
	if rec.Key == "" || rec.StepCount == 0 {
		if err := woc.deleteActor(node.ID, rec); err != nil {
			woc.actorCallFailed(ctx, log, err, "Failed to delete an actor; trying again later")
			return
		}
		log.Info(ctx, "Deleted the actor of an ended step")
		return
	}
	deletedNext := woc.wf.Status.Fulfilled() && woc.execWf.Spec.GetActorGCStrategy() != wfv1.ActorGCRetain
	if (!last || deletedNext) && !woc.actorSettling(rec, node) {
		return
	}
	if err := woc.suspendActor(node.ID, rec, wfv1.ActorSuspended); err != nil {
		woc.actorCallFailed(ctx, log, err, "Failed to suspend an actor; trying again later")
		return
	}
	log.WithField("state", rec.State).Info(ctx, "Settled the actor of an ended step")
}

// deleteActor deletes the actor rec, with a call made for caller, and
// records it as Deleted, or drops its record, which frees rec, if it has no
// key.
func (woc *wfOperationCtx) deleteActor(caller string, rec *wfv1.ActorStatus) error {
	ref := woc.actorRef(rec)
	if err := woc.actorCalls.Delete(caller, ref); err != nil {
		return err
	}
	woc.controller.actorRuntime.forget(ref)
	rec.State = wfv1.ActorDeleted
	woc.updated = true
	if rec.Key == "" {
		woc.dropActorRecord(rec.Name)
	}
	return nil
}

// suspendActor suspends the actor rec, with a call made for caller, and
// records it as suspended, or as Crashed or Deleted if the runtime finds it
// so.
func (woc *wfOperationCtx) suspendActor(caller string, rec *wfv1.ActorStatus, suspended wfv1.ActorState) error {
	err := woc.actorCalls.Suspend(caller, woc.actorRef(rec))
	switch {
	case err == nil:
		rec.State = suspended
		woc.updated = true
	case !woc.recordActorGone(rec, err):
		return err
	}
	return nil
}

// actorCallFailed handles a runtime call that settles an actor and did not
// succeed: the actor stays in use and is settled at a later reconcile. A
// call still out needs nothing, as the pool queues the workflow once it
// returns; a failed one is logged with message, and the workflow requeued.
func (woc *wfOperationCtx) actorCallFailed(ctx context.Context, log logging.Logger, err error, message string) {
	if actorcalls.IsPending(err) {
		return
	}
	log.WithError(err).Warn(ctx, message)
	woc.requeue()
}

// actorSettling reports whether the actor rec of the ended node is settled
// without waiting for the node's grace period: it crashed, as this
// operation found, or an earlier operation has asked the actor pool to
// settle it.
func (woc *wfOperationCtx) actorSettling(rec *wfv1.ActorStatus, node *wfv1.NodeStatus) bool {
	if slices.Contains(woc.actorsCrashed, rec.Name) {
		return true
	}
	asked, _ := woc.actorCalls.Asked(woc.actorRef(rec), node.ID, actorcalls.SettleOps...)
	return asked
}

// actorGraceLeft is how long the actor of the ended node stays busy, if its
// task was interrupted: until the executor reports, or until the backstop,
// the grace period plus actorBackstopSlack from when the node ended. It is 0
// otherwise. A node whose task was out, or may have been, when it was
// interrupted waits for the result (interruptActorNode). A node that doesn't
// wait may still have a cached result that isn't complete, if the controller
// ended it without interrupting it (endActorNode), so its task may still run.
// With no result either, nothing is left to stop: the task was never handed
// out, or the workflow has completed, which deletes the results once no node
// waits for one.
func (woc *wfOperationCtx) actorGraceLeft(node *wfv1.NodeStatus) time.Duration {
	if node.ActorTask == nil || node.FinishedAt.IsZero() {
		return 0
	}
	result := woc.cachedActorResult(node)
	waiting := node.TaskResultSynced != nil && !*node.TaskResultSynced
	if result == nil && !waiting {
		return 0
	}
	if result != nil && outputsFinalized(result) {
		// The executor reported the step's end, or never received the task:
		// nothing is left to stop.
		return 0
	}
	return time.Until(node.FinishedAt.Add(actorGracePeriod + actorBackstopSlack))
}

// cachedTaskResult is the task result named name, as cached, or nil.
func (woc *wfOperationCtx) cachedTaskResult(name string) *wfv1.WorkflowTaskResult {
	obj, exists, err := woc.controller.taskResultInformer.GetStore().GetByKey(woc.wf.Namespace + "/" + name)
	if err != nil || !exists {
		return nil
	}
	result, _ := obj.(*wfv1.WorkflowTaskResult)
	return result
}

// cachedActorResult is the result of the dispatched node's task, as cached
// (actorResultOf), or nil.
func (woc *wfOperationCtx) cachedActorResult(node *wfv1.NodeStatus) *wfv1.WorkflowTaskResult {
	if node.ActorTask == nil {
		return nil
	}
	if result := woc.cachedTaskResult(node.ID); result != nil && actorResultOf(node, result) {
		return result
	}
	return nil
}
