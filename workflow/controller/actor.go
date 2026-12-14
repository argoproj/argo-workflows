package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/kubectl/pkg/util/podutils"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/resource"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	wfutil "github.com/argoproj/argo-workflows/v4/workflow/util"
)

// An actor node runs its template's command in an actor (workflow/actors)
// instead of a pod, and is handed out through the workflow's WorkflowTaskSet,
// as HTTP and plugin nodes are. Its life:
//
//  1. The node is created Pending, and stays Pending until argo-agent hands
//     its task out, so pendingTimeout bounds every wait before that.
//  2. The actor's record in status.actors is written, and persisted, before
//     the actor is started, so no actor exists without a record. Every
//     runtime call for the actor names the atespace recorded there.
//  3. Once the record was persisted by an earlier operation, Runtime.Start
//     makes the actor exist and run: it creates, forks or resumes it. An
//     actor no step has run in is created, or forked, while the workflow's
//     argo-agent starts, so building its first snapshot overlaps the pod's
//     start; only the resume waits for argo-agent to be ready, as the
//     executor calls it at once. The node stays Pending while a call is
//     out, and a transient runtime error leaves it Pending with backoff.
//  4. The task is offered: the template, as the executor runs it, in
//     spec.tasks, and its hand-out settings in spec.actorDispatch, both keyed
//     by node ID. NodeStatus.actorTask records it.
//  5. argo-agent creates the node's WorkflowTaskResult when it hands the task
//     out, which makes the node Running, and the executor completes it, which
//     gives the node its phase.
//  6. While the task is out, the actor is polled for crashes at most every
//     10s.
//  7. When the step ends, its own actor (one without a key) is deleted and
//     its record dropped, and a keyed actor suspended, so an idle actor uses
//     no compute.
//
// When the workflow finishes, or is deleted, every actor it is responsible
// for is deleted and its actors finalizer removed (actor_cleanup.go).
//
// An operation makes no runtime call itself: the controller's actor pool
// makes it, and queues the workflow again once it returns (actor_pool.go),
// so a slow or unreachable runtime never holds a workflow worker. After a
// call finds the runtime unavailable, the pool makes no call for a while
// (actorBreaker).
//
// Beta. Actor templates are available while `actors.substrate` is set in
// workflow-controller-configmap (configureActors). See
// https://github.com/argoproj/argo-workflows/issues/00000

const (
	// actorRuntimeNotConfiguredMessage refuses an actor step when the
	// controller has no actor runtime. Validation refuses actor templates
	// then too; each actor node checks again in case the runtime was removed
	// while the workflow ran.
	actorRuntimeNotConfiguredMessage = "actor templates are not available: the workflow controller has no actor runtime configured (actors.substrate in workflow-controller-configmap)"
	// actorStartPollInterval is how soon a node whose actor is coming up, or
	// waits for argo-agent, is looked at again.
	actorStartPollInterval = 2 * time.Second
	// actorServiceCheckInterval is how long the namespace's argo-agents
	// Service, once found, is not looked up again.
	actorServiceCheckInterval = 5 * time.Minute
)

// ActorSettings tune how the controller runs actor steps.
// Beta.
type ActorSettings struct {
	// SignedURLLifetime is the longest an actor step's pre-signed artifact
	// URL stays valid. Zero takes argo-agent's default, 6h.
	SignedURLLifetime time.Duration

	// callTimeout is actors.substrate.callTimeout: the longest one runtime
	// call waits for an answer, which sets the breaker's window.
	callTimeout time.Duration

	// crashPollInterval is how often the actor of a step whose task is out
	// is polled for a crash, gracePeriod how long an interrupted step has to
	// stop before it is killed, and backstopSlack how much longer a task that
	// should have ended is waited for. All are fixed; tests shorten them.
	crashPollInterval time.Duration
	gracePeriod       time.Duration
	backstopSlack     time.Duration
}

func (s ActorSettings) withDefaults() ActorSettings {
	if s.callTimeout <= 0 {
		s.callTimeout = (*config.SubstrateConfig)(nil).GetCallTimeout()
	}
	if s.crashPollInterval <= 0 {
		s.crashPollInterval = 10 * time.Second
	}
	if s.gracePeriod <= 0 {
		s.gracePeriod = 30 * time.Second
	}
	if s.backstopSlack <= 0 {
		s.backstopSlack = 30 * time.Second
	}
	return s
}

// actorRuntimeHolder is the controller's actor runtime, which configuration
// reloads replace, with the pool that calls it and the pool's breaker, the
// times each actor was last polled, the actors created while argo-agent
// starts and not yet started, and when each namespace's argo-agents Service
// was last found.
type actorRuntimeHolder struct {
	mu       sync.RWMutex
	runtime  actors.Runtime
	settings ActorSettings
	breaker  *actorBreaker
	pool     *actorPool
	polledAt map[string]time.Time
	// preparedActors are the actors created while argo-agent starts, so not
	// to be created again; forgotten once started or deleted. A controller
	// restart forgets them, and the next operation asks again, which costs
	// a runtime call.
	preparedActors map[string]bool
	services       map[string]time.Time
	// now is the breaker's clock; nil is time.Now. Tests set it.
	now func() time.Time
	// requeue queues a workflow, by key, at once.
	requeue func(key string)
}

// SetActorRuntime makes the controller run actor steps with rt, or, with a
// nil rt, refuse them (actorRuntimeNotConfiguredMessage). The calls to rt
// are made by a pool of actorPoolSize goroutines, which replaces the
// previous runtime's: its calls in flight are cancelled, and asked for again
// by the next operations. The pool's calls carry ctx's values, but not its
// cancellation. With a nil rt there is no pool. Each workflow operation uses
// the runtime set when it started.
// Beta.
func (wfc *WorkflowController) SetActorRuntime(ctx context.Context, rt actors.Runtime, settings ActorSettings) {
	h := &wfc.actorRuntime
	h.mu.Lock()
	old := h.pool
	h.runtime = rt
	h.settings = settings.withDefaults()
	h.breaker = newActorBreaker(h.settings.callTimeout)
	h.requeue = func(key string) { wfc.wfQueue.Add(key) }
	h.pool = h.newPool(ctx)
	h.mu.Unlock()
	if old != nil {
		old.stop()
	}
}

// newPool returns a pool for the runtime, or nil without one. h.mu is held.
func (h *actorRuntimeHolder) newPool(ctx context.Context) *actorPool {
	if h.runtime == nil {
		return nil
	}
	return newActorPool(ctx, h.runtime, h.breaker, h.clock, h.requeue)
}

func (h *actorRuntimeHolder) clock() time.Time {
	h.mu.RLock()
	now := h.now
	h.mu.RUnlock()
	if now == nil {
		return time.Now()
	}
	return now()
}

// stopPool stops the pool, as the controller stops. An operation that runs
// later, once the controller leads again, starts a new one.
func (h *actorRuntimeHolder) stopPool() {
	h.mu.Lock()
	pool := h.pool
	h.pool = nil
	h.mu.Unlock()
	if pool != nil {
		pool.stop()
	}
}

// currentPool is the pool, nil without a runtime.
func (h *actorRuntimeHolder) currentPool() *actorPool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.pool
}

func (h *actorRuntimeHolder) get() (actors.Runtime, ActorSettings) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.runtime, h.settings.withDefaults()
}

// forOperation returns the calls of the operation of the workflow wfKey,
// made through the runtime's pool, or nil if no runtime is configured, and
// the settings. A pool started here, after the controller stopped and leads
// again, carries ctx's values but outlives the operation.
func (h *actorRuntimeHolder) forOperation(ctx context.Context, wfKey string) (*actorCaller, ActorSettings) {
	h.mu.Lock()
	defer h.mu.Unlock()
	settings := h.settings.withDefaults()
	if h.runtime == nil {
		return nil, settings
	}
	if h.pool == nil {
		h.pool = h.newPool(ctx)
	}
	return &actorCaller{pool: h.pool, wfKey: wfKey}, settings
}

// pollDue reports whether the actor ref is due a poll, at most every
// interval, and if so records the poll as made now. Otherwise it returns
// how long until it is due.
func (h *actorRuntimeHolder) pollDue(ref actors.ActorRef, interval time.Duration, now time.Time) (bool, time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if last, ok := h.polledAt[ref.String()]; ok && now.Sub(last) < interval {
		return false, interval - now.Sub(last)
	}
	if h.polledAt == nil {
		h.polledAt = map[string]time.Time{}
	}
	h.polledAt[ref.String()] = now
	return true, 0
}

// forget drops what is remembered of a deleted actor.
func (h *actorRuntimeHolder) forget(ref actors.ActorRef) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.polledAt, ref.String())
	delete(h.preparedActors, ref.String())
}

// prepared reports whether the actor ref was created while argo-agent
// starts, and has not been started since.
func (h *actorRuntimeHolder) prepared(ref actors.ActorRef) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.preparedActors[ref.String()]
}

// setPrepared records whether the actor ref was created while argo-agent
// starts, and has not been started since.
func (h *actorRuntimeHolder) setPrepared(ref actors.ActorRef, prepared bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !prepared {
		delete(h.preparedActors, ref.String())
		return
	}
	if h.preparedActors == nil {
		h.preparedActors = map[string]bool{}
	}
	h.preparedActors[ref.String()] = true
}

// serviceFound reports whether the namespace's argo-agents Service was found
// in the last actorServiceCheckInterval, and records found as of now.
func (h *actorRuntimeHolder) serviceFound(namespace string, now time.Time) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	at, ok := h.services[namespace]
	return ok && now.Sub(at) < actorServiceCheckInterval
}

func (h *actorRuntimeHolder) setServiceFound(namespace string, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.services == nil {
		h.services = map[string]time.Time{}
	}
	h.services[namespace] = now
}

// actorAgentKey names the workflow's argo-agent for its actors: every actor
// of the workflow is named "<agent key>-<suffix>", and the executor reaches
// argo-agent at "<agent key>.argo-agents.<namespace>.svc.<cluster domain>".
// It is derived from the workflow UID, has no hyphen, and starts with a
// letter, as a DNS label must.
func actorAgentKey(uid types.UID) string {
	sum := sha256.Sum256([]byte(uid))
	return "a" + hex.EncodeToString(sum[:])[:15]
}

// actorNameSuffix is the suffix of an actor name made from seed.
func actorNameSuffix(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])[:12]
}

// ownActorName is the name of the actor of the node nodeID's own: one of a
// step without a key, used by that node only.
func (woc *wfOperationCtx) ownActorName(nodeID string) string {
	return actorAgentKey(woc.wf.UID) + "-" + actorNameSuffix("node/"+nodeID)
}

// newKeyedActorName is a new name for an actor of key: each creation of an
// actor gets a name never used before in the workflow, since a deleted name
// may still be in use while its deletion finishes. Records of keyed actors
// are never dropped, so their count numbers the creations.
func (woc *wfOperationCtx) newKeyedActorName(key string) string {
	n := 0
	for _, a := range woc.wf.Status.Actors {
		if a.Key == key {
			n++
		}
	}
	return actorAgentKey(woc.wf.UID) + "-" + actorNameSuffix("key/"+key+"/"+strconv.Itoa(n))
}

// actorRef is the runtime reference of the actor recorded as rec, in its
// recorded atespace.
func (woc *wfOperationCtx) actorRef(rec *wfv1.ActorStatus) actors.ActorRef {
	return actors.ActorRef{Namespace: woc.wf.Namespace, Scope: rec.Scope, Name: rec.Name}
}

// actorRecordIndex is the index of the record of the actor named name in
// status.actors, or -1.
func (woc *wfOperationCtx) actorRecordIndex(name string) int {
	return slices.IndexFunc(woc.wf.Status.Actors, func(a wfv1.ActorStatus) bool { return a.Name == name })
}

// currentKeyedActorIndex is the index of the current record of key: the last
// one not deleted, or -1. Earlier records of the key are actors deleted and
// created again under new names.
func (woc *wfOperationCtx) currentKeyedActorIndex(key string) int {
	for i, a := range slices.Backward(woc.wf.Status.Actors) {
		if a.Key == key && a.State != wfv1.ActorDeleted {
			return i
		}
	}
	return -1
}

// keyedActorRan reports whether an actor of key has run a step, so is never
// created again: what it held would be lost.
func (woc *wfOperationCtx) keyedActorRan(key string) bool {
	return slices.ContainsFunc(woc.wf.Status.Actors, func(a wfv1.ActorStatus) bool { return a.Key == key && a.StepCount > 0 })
}

// actorInUse reports whether the record's actor is in use by its last node:
// that node has started using it and the actor has not been settled since.
func actorInUse(rec *wfv1.ActorStatus) bool {
	return rec.State == wfv1.ActorCreating || rec.State == wfv1.ActorRunning
}

// addActorRecord appends rec to status.actors, and the actors finalizer to
// the workflow, which holds it until every recorded actor is deleted.
func (woc *wfOperationCtx) addActorRecord(rec wfv1.ActorStatus) int {
	woc.wf.Status.Actors = append(woc.wf.Status.Actors, rec)
	woc.newActorRecords = append(woc.newActorRecords, rec.Name)
	if !slices.Contains(woc.wf.GetFinalizers(), common.FinalizerActors) {
		woc.wf.SetFinalizers(append(woc.wf.GetFinalizers(), common.FinalizerActors))
	}
	woc.updated = true
	return len(woc.wf.Status.Actors) - 1
}

// dropActorRecord removes the record of the deleted actor named name: a
// one-off actor's name stays on its node's actorTask.
func (woc *wfOperationCtx) dropActorRecord(name string) {
	woc.wf.Status.Actors = slices.DeleteFunc(woc.wf.Status.Actors, func(a wfv1.ActorStatus) bool { return a.Name == name })
	woc.updated = true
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

// actorImageNotPinnedMessage fails a step of the template whose actor image,
// once its parameters are resolved, is not pinned by digest. Its example is
// the image cut at its "@", as validation's is.
func actorImageNotPinnedMessage(template, image string) string {
	name, _, _ := strings.Cut(image, "@")
	return fmt.Sprintf("templates.%s.actor.image %q must be pinned by digest, for example %s@sha256:<digest>", template, image, name)
}

// actorNamespaceNotMappedMessage fails an actor step in a namespace the
// runtime does not map to an atespace.
func actorNamespaceNotMappedMessage(namespace string) string {
	return fmt.Sprintf("actor templates are not available in namespace %q: it is not mapped to an atespace in actors.substrate.atespaces", namespace)
}

// actorAgentDisabledMessage fails an actor step when the controller creates
// no argo-agent pods: an actor step is handed out by the workflow's
// argo-agent, so it would wait for one forever.
const actorAgentDisabledMessage = "actor templates need the workflow's argo-agent pod, which the workflow controller does not create while disableAgentPodCreation is set in workflow-controller-configmap"

// actorAtespaceChangedMessage says why the controller makes no runtime call
// for the actor rec: its namespace is now mapped to another atespace than
// the one recorded for it.
func (woc *wfOperationCtx) actorAtespaceChangedMessage(rec *wfv1.ActorStatus, mapped string) string {
	return fmt.Sprintf("actor %s was created in atespace %q, but namespace %q is now mapped to %q; restore the mapping, or annotate the workflow %s=\"true\" to leave its actors once it has completed", rec.Name, rec.Scope, woc.wf.Namespace, mapped, common.AnnotationKeyActorsAbandon)
}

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
		// (checkActorUse) walks that graph, so the node
		// starts using its actor later in this operation, once linked.
		woc.deferredActorSteps = append(woc.deferredActorSteps, deferredActorStep{nodeName: nodeName, tmpl: tmpl, opts: opts})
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

// startActorStep makes the actor of the Pending node exist and run, and once
// it runs offers the node's task to argo-agent.
func (woc *wfOperationCtx) startActorStep(ctx context.Context, node *wfv1.NodeStatus, tmpl *wfv1.Template, opts *executeTemplateOpts) (*wfv1.NodeStatus, error) {
	calls := woc.actorCalls
	a := tmpl.Actor
	switch {
	case calls == nil:
		return woc.errorActorNode(ctx, node, actorRuntimeNotConfiguredMessage), nil
	case woc.controller.Config.DisableAgentPodCreation:
		return woc.errorActorNode(ctx, node, actorAgentDisabledMessage), nil
	case woc.wf.DeletionTimestamp != nil:
		return woc.errorActorNode(ctx, node, "the workflow is being deleted, so no actor is started"), nil
	case !woc.GetShutdownStrategy().ShouldExecute(opts.onExitTemplate):
		woc.markNodeFailedOnShutdown(ctx, node.Name, shutdownMessage(woc.GetShutdownStrategy()))
		return node, nil
	case a.Image != "" && config.CheckImageDigest(a.Image) != nil:
		// A parameterised image is checked once resolved.
		//nolint:nilerr // the image fails the node, not the operation
		return woc.errorActorNode(ctx, node, actorImageNotPinnedMessage(tmpl.Name, a.Image)), nil
	}
	if err := woc.checkActorTemplateRepository(tmpl); err != nil {
		// A template reached through a reference is known only now.
		return woc.errorActorNode(ctx, node, err.Error()), nil
	}

	info, err := calls.Agent(ctx, woc.wf.Namespace)
	switch {
	case actors.IsTransient(err):
		return woc.requeueIfTransientErr(ctx, err, node.Name)
	case errors.Is(err, actors.ErrAtespaceNotFound):
		// Validation checks this at submit; the namespace map may have
		// changed since.
		return woc.errorActorNode(ctx, node, actorNamespaceNotMappedMessage(woc.wf.Namespace)), nil
	case err != nil:
		return woc.errorActorNode(ctx, node, err.Error()), nil
	}
	if message, svcErr := woc.ensureActorAgentService(ctx); svcErr != nil {
		return woc.requeueIfTransientErr(ctx, svcErr, node.Name)
	} else if message != "" {
		return woc.errorActorNode(ctx, node, message), nil
	}

	if a.ForkFrom != "" && woc.lastKeyedActorIndex(a.ForkFrom) < 0 {
		return woc.errorActorNode(ctx, node, actorNotCreatedMessage(a.ForkFrom)), nil
	}
	if refusal := woc.checkActorUse(node, a); refusal != "" {
		return woc.refuseActorNode(ctx, node, refusal), nil
	}
	idx, created, refusal := woc.actorFor(node, a, info.Scope)
	if refusal != "" {
		return woc.errorActorNode(ctx, node, refusal), nil
	}
	rec := &woc.wf.Status.Actors[idx]
	if created || slices.Contains(woc.newActorRecords, rec.Name) {
		// The record is persisted before the actor is started: only a later
		// operation, which finds it in the workflow, starts the actor.
		return woc.waitActorNode(ctx, node, "recording the actor before starting it", 0), nil
	}
	if a.Image != "" && rec.Image != "" && a.Image != rec.Image {
		return woc.errorActorNode(ctx, node, fmt.Sprintf("%s was created from image %s, not %s: an actor's image never changes", actorKeyDescription(rec.Key), rec.Image, a.Image)), nil
	}
	if rec.Scope != info.Scope {
		message := woc.actorAtespaceChangedMessage(rec, info.Scope)
		woc.eventRecorder.Event(woc.wf, apiv1.EventTypeWarning, "ActorAtespaceChanged", message)
		return woc.errorActorNode(ctx, node, message), nil
	}

	// A failed attempt's actor is restored before the next attempt uses it,
	// even when both happen in this operation.
	if rec.LastNodeID != node.ID && actorInUse(rec) {
		if last, getErr := woc.wf.Status.Nodes.Get(rec.LastNodeID); getErr == nil && last.Fulfilled() && woc.actorRestorable(rec, last) {
			woc.restoreActor(ctx, rec, last)
			return woc.waitActorNode(ctx, node, "restoring the actor before the retry", 0), nil
		}
	}

	woc.actorAgent = &info
	if pod, podErr := woc.controller.PodController.GetPod(woc.wf.Namespace, woc.getAgentPodName()); podErr == nil && pod != nil && !agentServesActors(pod) {
		// It is never replaced, as that would run its HTTP and plugin tasks
		// again.
		return woc.errorActorNode(ctx, node, "the workflow's argo-agent was created while actor templates were not available, so it does not serve actors; use argo resubmit to run the workflow again"), nil
	}
	req, refusal := woc.actorStartRequest(rec, a, tmpl, info)
	if refusal != "" {
		return woc.errorActorNode(ctx, node, refusal), nil
	}
	if ready, reason := woc.agentReady(); !ready {
		// Only the resume needs argo-agent, as the executor calls it at
		// once: an actor that may not exist yet is created meanwhile.
		if waiting, started, prepareErr := woc.prepareActor(ctx, node, rec, a, req); waiting {
			return started, prepareErr
		}
		message := "waiting for argo-agent to be ready"
		if reason != "" {
			message += ": " + reason
		}
		return woc.waitActorNode(ctx, node, message, actorStartPollInterval), nil
	}
	if woc.actorTaskStillOffered(rec.Name, node) {
		return woc.waitActorNode(ctx, node, "waiting for the previous attempt's task to leave the task set", actorStartPollInterval), nil
	}
	woc.takeOverRunningActor(ctx, rec, node)
	if wait, failure, cpErr := woc.checkpointActor(ctx, rec, node); cpErr != nil {
		return woc.requeueIfTransientErr(ctx, cpErr, node.Name)
	} else if failure != "" {
		return woc.errorActorNode(ctx, node, failure), nil
	} else if wait != "" {
		return woc.waitActorNode(ctx, node, wait, actorStartPollInterval), nil
	}

	// The node uses the actor from now on, before it is started, so the
	// actor is settled if the node ends before its task is out.
	if rec.LastNodeID != node.ID || !actorInUse(rec) {
		rec.LastNodeID = node.ID
		if rec.State != wfv1.ActorCreating {
			rec.State = wfv1.ActorRunning
		}
		woc.updated = true
	}
	res, err := calls.Start(node.ID, req)
	if done, ended, endErr := woc.actorStartFailed(ctx, node, rec, a, req, res, err, "waiting for the actor to start"); done {
		return ended, endErr
	}
	woc.controller.actorRuntime.setPrepared(req.Actor, false)
	rec.State = wfv1.ActorRunning
	rec.StepCount++
	woc.updated = true
	return woc.dispatchActorTask(ctx, node, tmpl, opts, rec.Name, woc.actorRetryNotice(ctx, rec, node))
}

// takeOverRunningActor hands rec, the running keyed actor of a step that
// has ended and is not suspended yet, to the node, the next step to use it,
// without suspending it in between: the actor is not snapshotted, and the
// node's Start finds it running. A node with a retryStrategy still
// checkpoints the actor, which suspends it. No step waits to fork the
// actor meanwhile: a fork is refused unless it is ordered with every step
// that uses its source.
func (woc *wfOperationCtx) takeOverRunningActor(ctx context.Context, rec *wfv1.ActorStatus, node *wfv1.NodeStatus) {
	if rec.Key == "" || rec.State != wfv1.ActorRunning || rec.LastNodeID == "" || rec.LastNodeID == node.ID {
		return
	}
	prev, err := woc.wf.Status.Nodes.Get(rec.LastNodeID)
	if err != nil || !prev.Fulfilled() || woc.actorSettling(rec, prev) {
		// The actor is in use, or a call settling it is out, which the
		// node's Start waits for.
		return
	}
	rec.LastNodeID = node.ID
	woc.updated = true
	woc.log.WithFields(logging.Fields{"nodeID": node.ID, "previousNodeID": prev.ID, "actor": rec.Name, "key": rec.Key}).
		Info(ctx, "Handed the running actor to the next step without suspending it")
}

// actorStartRequest is the request that starts rec, the actor of the
// template tmpl, whose actor template is a, or why the node cannot start.
func (woc *wfOperationCtx) actorStartRequest(rec *wfv1.ActorStatus, a *wfv1.ActorTemplate, tmpl *wfv1.Template, info actors.AgentInfo) (actors.StartRequest, string) {
	req := actors.StartRequest{
		Actor:     woc.actorRef(rec),
		Image:     a.Image,
		Resources: actorResources(a),
		Egress:    woc.actorEgress(info, tmpl),
		// An actor that has run a step is never created again.
		RequireExisting: rec.StepCount > 0,
	}
	if a.ForkFrom != "" && rec.StepCount == 0 {
		src := woc.currentKeyedActorIndex(a.ForkFrom)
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

// prepareActor makes rec, the actor of the node, exist while argo-agent is
// not ready, if no step has run in it, so it may not exist yet: it creates
// or forks it, without resuming it, so building its first snapshot overlaps
// argo-agent's start. Once the call says the actor exists, it is not asked
// again. It reports whether the node waits for the call, or has ended, with
// the node and error to return then.
func (woc *wfOperationCtx) prepareActor(ctx context.Context, node *wfv1.NodeStatus, rec *wfv1.ActorStatus, a *wfv1.ActorTemplate, req actors.StartRequest) (bool, *wfv1.NodeStatus, error) {
	h := &woc.controller.actorRuntime
	if rec.StepCount > 0 || rec.State != wfv1.ActorCreating || h.prepared(req.Actor) {
		return false, nil, nil
	}
	// The node uses the actor from now on, so the actor is deleted if the
	// node ends before it runs.
	if rec.LastNodeID != node.ID {
		rec.LastNodeID = node.ID
		woc.updated = true
	}
	req.Prepare = true
	res, err := woc.actorCalls.Prepare(node.ID, req)
	if done, ended, endErr := woc.actorStartFailed(ctx, node, rec, a, req, res, err, "creating the actor while argo-agent starts"); done {
		return true, ended, endErr
	}
	h.setPrepared(req.Actor, true)
	woc.log.WithFields(logging.Fields{"nodeID": node.ID, "actor": rec.Name}).Info(ctx, "Created the actor while argo-agent starts")
	return false, nil, nil
}

// actorStartFailed applies the outcome of the Start req made for the node,
// res or err, unless the actor is ready: it fails the node, or leaves it
// waiting, with notReady as its message if the runtime gives none. It
// reports whether it did, with the node and error to return.
func (woc *wfOperationCtx) actorStartFailed(ctx context.Context, node *wfv1.NodeStatus, rec *wfv1.ActorStatus, a *wfv1.ActorTemplate, req actors.StartRequest, res actors.StartResult, err error, notReady string) (bool, *wfv1.NodeStatus, error) {
	switch {
	case actors.IsTransient(err):
		// Including while the call is out: the node says so.
		started, requeueErr := woc.requeueIfTransientErr(ctx, err, node.Name)
		return true, started, requeueErr
	case errors.Is(err, actors.ErrAtespaceNotFound):
		// The namespace is mapped, but its atespace does not exist.
		return true, woc.errorActorNode(ctx, node, fmt.Sprintf("atespace %q for namespace %q does not exist", rec.Scope, woc.wf.Namespace)), nil
	case errors.Is(err, actors.ErrNotFound) && req.RequireExisting:
		rec.State = wfv1.ActorDeleted
		return true, woc.errorActorNode(ctx, node, actorMissingMessage(rec.Key)), nil
	case errors.Is(err, actors.ErrNotFound):
		return true, woc.errorActorNode(ctx, node, actorNotCreatedMessage(rec.Key)), nil
	case errors.Is(err, actors.ErrSourceUnusable):
		return true, woc.errorActorNode(ctx, node, fmt.Sprintf("cannot fork actor key %q: %v", a.ForkFrom, err)), nil
	case errors.Is(err, actors.ErrCrashed):
		rec.State = wfv1.ActorCrashed
		return true, woc.errorActorNode(ctx, node, "actor crashed: "+err.Error()), nil
	case err != nil:
		return true, woc.errorActorNode(ctx, node, err.Error()), nil
	case !res.Ready:
		message := res.Message
		if message == "" {
			message = notReady
		}
		return true, woc.waitActorNode(ctx, node, message, actorStartPollInterval), nil
	}
	return false, nil, nil
}

// actorFor finds or creates the record of the actor the node runs in, at
// atespace. It returns the record's index, whether it was created in this
// operation, or a refusal for the node.
func (woc *wfOperationCtx) actorFor(node *wfv1.NodeStatus, a *wfv1.ActorTemplate, atespace string) (idx int, created bool, refusal string) {
	if a.Key == "" {
		name := woc.ownActorName(node.ID)
		if idx := woc.actorRecordIndex(name); idx >= 0 {
			return idx, false, ""
		}
		return woc.addActorRecord(wfv1.ActorStatus{Name: name, Scope: atespace, State: wfv1.ActorCreating, LastNodeID: node.ID, Image: a.Image, Resources: woc.newActorResources(a)}), true, ""
	}
	if idx := woc.currentKeyedActorIndex(a.Key); idx >= 0 {
		return idx, false, ""
	}
	switch {
	case woc.keyedActorRan(a.Key):
		return -1, false, actorMissingMessage(a.Key)
	case a.Image == "" && a.ForkFrom == "":
		return -1, false, actorNotCreatedMessage(a.Key)
	}
	return woc.addActorRecord(wfv1.ActorStatus{Name: woc.newKeyedActorName(a.Key), Key: a.Key, Scope: atespace, State: wfv1.ActorCreating, LastNodeID: node.ID, Image: woc.newActorImage(a), Resources: woc.newActorResources(a)}), true, ""
}

// newActorImage is the image of the actor the template creates: its own, or
// the image of the actor it forks.
func (woc *wfOperationCtx) newActorImage(a *wfv1.ActorTemplate) string {
	if a.ForkFrom != "" {
		if src := woc.lastKeyedActorIndex(a.ForkFrom); src >= 0 {
			return woc.wf.Status.Actors[src].Image
		}
	}
	return a.Image
}

// newActorResources is the size of the actor the template creates: its own
// from its image, with the namespace's defaults (actors.limits) for what it
// does not set, as the runtime creates it, or the size of the actor it
// forks.
func (woc *wfOperationCtx) newActorResources(a *wfv1.ActorTemplate) *wfv1.ActorResources {
	if a.ForkFrom != "" {
		if src := woc.lastKeyedActorIndex(a.ForkFrom); src >= 0 {
			return woc.wf.Status.Actors[src].Resources.DeepCopy()
		}
		return nil
	}
	size := actorResources(a)
	var limits config.ActorLimits
	if c := woc.controller.Config.Actors; c != nil {
		limits = c.Limits
	}
	defaults := limits.For(woc.wf.Namespace)
	if size.CPU.IsZero() {
		size.CPU = *defaults.Default.CPU
	}
	if size.Memory.IsZero() {
		size.Memory = *defaults.Default.Memory
	}
	return &wfv1.ActorResources{CPU: size.CPU, Memory: size.Memory}
}

// actorResources is the size of an actor created from the template's image:
// its limits, else its requests. Zero values take the runtime's defaults.
func actorResources(a *wfv1.ActorTemplate) actors.Resources {
	var r actors.Resources
	for _, list := range []apiv1.ResourceList{a.Resources.Requests, a.Resources.Limits} {
		if q, ok := list[apiv1.ResourceCPU]; ok {
			r.CPU = q
		}
		if q, ok := list[apiv1.ResourceMemory]; ok {
			r.Memory = q
		}
	}
	return r
}

// actorEgress is the egress an actor of the workflow is created with: the
// workflow's argo-agent, with an actor JWT for the workflow's audience in
// place of the Authorization header, the S3 store of the artifact
// repository, and the S3 stores tmpl's own artifacts name. A shared actor's
// egress is fixed when it is created.
func (woc *wfOperationCtx) actorEgress(info actors.AgentInfo, tmpl *wfv1.Template) []actors.EgressRule {
	rules := []actors.EgressRule{{
		Host:        actors.AgentHost(actorAgentKey(woc.wf.UID), woc.wf.Namespace, info.ClusterDomain),
		Port:        actors.AgentPort,
		Mode:        actors.EgressHTTP,
		JWTAudience: woc.actorAudience(info),
	}}
	add := func(bucket wfv1.S3Bucket) {
		rule := actors.S3EgressRule(bucket)
		if !slices.ContainsFunc(rules, func(r actors.EgressRule) bool { return r.Host == rule.Host }) {
			rules = append(rules, rule)
		}
	}
	if repo := woc.artifactRepository; repo != nil && repo.S3 != nil {
		add(repo.S3.S3Bucket)
	}
	for _, art := range slices.Concat(tmpl.Inputs.Artifacts, tmpl.Outputs.Artifacts) {
		if art.S3 != nil && art.S3.Endpoint != "" {
			add(art.S3.S3Bucket)
		}
	}
	return rules
}

// actorAudience is the JWT audience of the workflow's argo-agent, so a token
// for one workflow's argo-agent is refused by another's.
func (woc *wfOperationCtx) actorAudience(info actors.AgentInfo) string {
	return info.AudiencePrefix + string(woc.wf.UID)
}

// ensureActorAgentService makes sure the namespace has the headless Service
// argo-agents, through which actors reach argo-agent, and creates it if it
// does not. It returns the node message if the controller may not create
// it. A Service found is not looked up again for actorServiceCheckInterval.
// An existing Service is used as it is, so one made by an administrator is
// never changed; the controller never deletes it, as every workflow in the
// namespace shares it.
func (woc *wfOperationCtx) ensureActorAgentService(ctx context.Context) (string, error) {
	h := &woc.controller.actorRuntime
	now := time.Now()
	if h.serviceFound(woc.wf.Namespace, now) {
		return "", nil
	}
	services := woc.controller.kubeclientset.CoreV1().Services(woc.wf.Namespace)
	_, err := services.Get(ctx, actors.AgentService, metav1.GetOptions{})
	if apierr.IsNotFound(err) {
		_, err = services.Create(ctx, actorAgentService(woc.wf.Namespace), metav1.CreateOptions{})
		if err == nil {
			woc.log.WithField("service", actors.AgentService).Info(ctx, "Created the headless Service through which actors reach argo-agent")
		}
		if apierr.IsAlreadyExists(err) {
			err = nil
		}
	}
	switch {
	case apierr.IsForbidden(err):
		return fmt.Sprintf("actor steps in namespace %q need the headless Service %s, which the workflow controller may not create: %v", woc.wf.Namespace, actors.AgentService, err), nil
	case err != nil:
		return "", err
	}
	h.setServiceFound(woc.wf.Namespace, now)
	return "", nil
}

// actorAgentService is the headless Service argo-agents. It selects the
// namespace's argo-agent pods that serve actors and gives each its own DNS
// name, <agent key>.argo-agents.<namespace>.svc, from the hostname and
// subdomain the controller sets on the pod.
func actorAgentService(namespace string) *apiv1.Service {
	return &apiv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      actors.AgentService,
			Namespace: namespace,
			Labels:    map[string]string{common.LabelKeyComponent: "agent"},
		},
		Spec: apiv1.ServiceSpec{
			ClusterIP: apiv1.ClusterIPNone,
			Selector:  map[string]string{common.LabelKeyActorAgent: "true"},
			Ports: []apiv1.ServicePort{{
				Name:       "actors",
				Port:       actors.AgentPort,
				TargetPort: intstr.FromInt32(actors.AgentPort),
				Protocol:   apiv1.ProtocolTCP,
			}},
		},
	}
}

// agentReady reports whether the workflow's argo-agent pod is running and
// ready, as an actor is resumed only then: its executor calls
// argo-agent at once. If not, it returns why the pod is waiting, if it says:
// an init container's waiting reason first, as argo-agent's pod has one.
func (woc *wfOperationCtx) agentReady() (bool, string) {
	pod, err := woc.controller.PodController.GetPod(woc.wf.Namespace, woc.getAgentPodName())
	if err != nil || pod == nil {
		return false, ""
	}
	if pod.Status.Phase == apiv1.PodRunning && podutils.IsPodReady(pod) {
		return true, ""
	}
	if reason, waiting := containerWaitingReason(pod.Status.InitContainerStatuses); waiting {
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
	// A handed-out actor task counts toward spec.parallelism within this
	// operation, as a created pod does.
	woc.activePods++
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
	taskName := wfutil.GeneratePodName(woc.wf.Name, node.Name, tmpl.Name, node.ID, wfutil.GetPodNameVersion())
	executorTmpl, err := woc.actorExecutorTemplate(ctx, tmpl, taskName)
	if err != nil {
		return err
	}
	includeScriptOutput, err := woc.includeScriptOutput(ctx, node.Name, opts.boundaryID)
	if err != nil {
		return err
	}
	var scope string
	if idx := woc.actorRecordIndex(node.ActorTask.ActorName); idx >= 0 {
		scope = woc.wf.Status.Actors[idx].Scope
	}
	task := wfv1.ActorTask{
		ActorName:           node.ActorTask.ActorName,
		Scope:               scope,
		IncludeScriptOutput: includeScriptOutput,
		Deadline:            node.ActorTask.Deadline,
		GracePeriod:         &metav1.Duration{Duration: woc.actorSettings.gracePeriod},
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
// source, carrying its archive location, with whether to archive its logs
// as for a pod (isArchiveLogs), substituted as a pooled task's is with
// taskName as its task name.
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
	addArchiveLocation(ctx, t, woc.artifactRepository, isArchiveLogs(woc.artifactRepository, &woc.execWf.Spec, t))
	return substituteTaskParams(ctx, t, woc.globalParams(), taskName)
}

// reconcileActorResult applies result to its node if it is an actor node's,
// and reports whether it was. Only the result whose UID the node's task
// recorded first applies: argo-agent creates it when it hands the task out,
// which makes the node Running, and once the executor has written its
// outputs, the node takes its phase and message. A result for a node that
// has ended, such as one a stop failed, is ignored.
func (woc *wfOperationCtx) reconcileActorResult(ctx context.Context, result *wfv1.WorkflowTaskResult) bool {
	node, err := woc.wf.Status.Nodes.Get(result.Name)
	if err != nil || node.Type != wfv1.NodeTypeActor {
		return false
	}
	task := node.ActorTask
	if node.Fulfilled() || task == nil {
		return true
	}
	if task.TaskResultUID != "" && task.TaskResultUID != result.UID {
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

// setActorResourcesDuration sets the resources duration of the actor node,
// which has ended after its task was handed out: its actor's size, recorded
// when it was created, times the time from hand-out to the end of the step.
func (woc *wfOperationCtx) setActorResourcesDuration(ctx context.Context, nodeID string) {
	node, err := woc.wf.Status.Nodes.Get(nodeID)
	if err != nil || node.ActorTask == nil || !node.Fulfilled() {
		return
	}
	idx := woc.actorRecordIndex(node.ActorTask.ActorName)
	if idx < 0 || woc.wf.Status.Actors[idx].Resources == nil {
		return
	}
	size := woc.wf.Status.Actors[idx].Resources
	finishedAt := node.FinishedAt.Time
	if finishedAt.IsZero() {
		finishedAt = time.Now()
	}
	updated := node.DeepCopy()
	updated.ResourcesDuration = resource.DurationForActor(apiv1.ResourceRequirements{Limits: apiv1.ResourceList{apiv1.ResourceCPU: size.CPU, apiv1.ResourceMemory: size.Memory}}, node.ActorTask.DispatchedAt.Time, finishedAt)
	woc.wf.Status.Nodes.Set(ctx, node.ID, *updated)
	woc.updated = true
}

// reconcileActors polls the actors of the actor nodes whose tasks are out,
// ends the nodes of tasks that are overdue, and settles the actors of the
// actor steps that have ended.
func (woc *wfOperationCtx) reconcileActors(ctx context.Context) {
	if len(woc.wf.Status.Actors) == 0 {
		return
	}
	woc.backstopActorTasks(ctx)
	woc.pollActors(ctx)
	woc.endActorSteps(ctx, false)
}

// pollActors polls, at most every crash poll interval, the actor of each
// unended actor node whose task is out, as the runtime has no watch: it
// asks the pool for the actor's status, and reads it once the pool has it.
// A crashed actor fails its node Error, and an actor that has gone fails it
// too: it is never created again. Without a runtime, which was removed while
// the workflow ran, the nodes fail with actorRuntimeNotConfiguredMessage
// rather than hang.
func (woc *wfOperationCtx) pollActors(ctx context.Context) {
	calls := woc.actorCalls
	now := time.Now()
	interval := woc.actorSettings.crashPollInterval
	for _, node := range woc.wf.Status.Nodes {
		if node.Type != wfv1.NodeTypeActor || node.Fulfilled() || node.ActorTask == nil {
			continue
		}
		if calls == nil {
			woc.endActorNode(ctx, &node, wfv1.NodeError, actorRuntimeNotConfiguredMessage)
			continue
		}
		idx := woc.actorRecordIndex(node.ActorTask.ActorName)
		if idx < 0 {
			continue
		}
		rec := &woc.wf.Status.Actors[idx]
		ref := woc.actorRef(rec)
		if _, answered := calls.asked(ref, node.ID, actorOpStatus); !answered {
			due, wait := woc.controller.actorRuntime.pollDue(ref, interval, now)
			if !due {
				woc.requeueAfter(wait)
				continue
			}
		}
		woc.requeueAfter(interval)
		status, err := calls.Status(node.ID, ref)
		switch {
		case isActorCallPending(err):
			// The pool queues the workflow once it has the answer.
		case errors.Is(err, actors.ErrNotFound):
			rec.State = wfv1.ActorDeleted
			woc.updated = true
			woc.endActorNode(ctx, &node, wfv1.NodeError, actorMissingMessage(rec.Key))
		case err != nil:
			woc.log.WithFields(logging.Fields{"nodeID": node.ID, "actor": rec.Name}).WithError(err).Warn(ctx, "Failed to poll an actor")
		case status.State == actors.StateCrashed:
			// Nothing is left to interrupt: endActorStep settles the actor
			// without waiting.
			woc.actorsCrashed = append(woc.actorsCrashed, rec.Name)
			woc.endActorNode(ctx, &node, wfv1.NodeError, woc.actorCrashMessage(ctx, &node, status.Reason))
		}
	}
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
// the task set, which interrupts the task if it is out.
func (woc *wfOperationCtx) endActorNode(ctx context.Context, node *wfv1.NodeStatus, phase wfv1.NodePhase, message string) {
	woc.log.WithFields(logging.Fields{"nodeID": node.ID, "phase": phase, "message": message}).Info(ctx, "Ending actor step")
	woc.markNodePhase(ctx, node.Name, phase, message)
	woc.setActorResourcesDuration(ctx, node.ID)
}

// endActorStepsOnce settles the actors of the actor steps that have ended,
// suspending keyed ones, once in the operation: at its end, or on its
// return before then.
func (woc *wfOperationCtx) endActorStepsOnce(ctx context.Context) {
	if woc.actorStepsEnded {
		return
	}
	woc.actorStepsEnded = true
	woc.endActorSteps(ctx, true)
}

// endActorSteps settles the actor of every actor step that has ended while
// using it: an own actor is deleted, and a keyed actor suspended, by the
// operation's last pass only, so that a step that runs next in the
// operation can take it over running. An actor the runtime fails to settle
// stays in use, and is settled at a later reconcile.
func (woc *wfOperationCtx) endActorSteps(ctx context.Context, last bool) {
	if woc.actorCalls == nil {
		return
	}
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
// is settled only after the grace period, so the task can stop. A keyed
// actor is suspended only by the operation's last pass, unless an earlier
// operation asked for it, so a step that runs next can take it over.
func (woc *wfOperationCtx) endActorStep(ctx context.Context, rec *wfv1.ActorStatus, node *wfv1.NodeStatus, last bool) {
	calls := woc.actorCalls
	ref := woc.actorRef(rec)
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
		if err := calls.Delete(node.ID, ref); err != nil {
			woc.actorCallFailed(ctx, log, err, "Failed to delete an actor; trying again later")
			return
		}
		woc.controller.actorRuntime.forget(ref)
		rec.State = wfv1.ActorDeleted
		woc.updated = true
		log.Info(ctx, "Deleted the actor of an ended step")
		if rec.Key == "" {
			woc.dropActorRecord(rec.Name)
		}
		return
	}
	if !last && !woc.actorSettling(rec, node) {
		return
	}
	err := calls.Suspend(node.ID, ref)
	switch {
	case err == nil:
		rec.State = wfv1.ActorSuspended
	case errors.Is(err, actors.ErrCrashed):
		rec.State = wfv1.ActorCrashed
	case errors.Is(err, actors.ErrNotFound):
		rec.State = wfv1.ActorDeleted
	default:
		woc.actorCallFailed(ctx, log, err, "Failed to suspend an actor; trying again later")
		return
	}
	woc.updated = true
	log.WithField("state", rec.State).Info(ctx, "Settled the actor of an ended step")
}

// actorCallFailed handles a runtime call that settles an actor and did not
// succeed: the actor stays in use and is settled at a later reconcile. A
// call still out needs nothing, as the pool queues the workflow once it
// returns; a failed one is logged with message, and the workflow requeued.
func (woc *wfOperationCtx) actorCallFailed(ctx context.Context, log logging.Logger, err error, message string) {
	if isActorCallPending(err) {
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
	asked, _ := woc.actorCalls.asked(woc.actorRef(rec), node.ID, actorSettleOps...)
	return asked
}

// actorGraceLeft is how long the actor of the ended node stays busy, if its
// task was interrupted: until the executor reports, or until the backstop,
// the grace period plus backstopSlack from when the node ended, if its task
// was handed out. It is 0 otherwise.
func (woc *wfOperationCtx) actorGraceLeft(node *wfv1.NodeStatus) time.Duration {
	if !actorTaskHandedOut(node) || node.FinishedAt.IsZero() || woc.actorResultFinal(node) {
		return 0
	}
	return time.Until(node.FinishedAt.Add(woc.actorSettings.gracePeriod + woc.actorSettings.backstopSlack))
}

// actorResultFinal reports whether the node's task result, as cached, is
// final: the executor reported the step's end, so nothing is left to stop.
func (woc *wfOperationCtx) actorResultFinal(node *wfv1.NodeStatus) bool {
	obj, exists, err := woc.controller.taskResultInformer.GetStore().GetByKey(woc.wf.Namespace + "/" + node.ID)
	if err != nil || !exists {
		return false
	}
	result, ok := obj.(*wfv1.WorkflowTaskResult)
	return ok && outputsFinalized(result) && result.Phase.Fulfilled(nil)
}
