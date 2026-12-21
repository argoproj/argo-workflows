// Package actoragent is argo-agent's actor listener: it serves the
// workflow's actor steps to the executors in the workflow's Agent
// Substrate actors (package actor is their side of the protocol).
//
// The controller is the only writer of the WorkflowTaskSet: each actor step
// is a template in spec.tasks and an entry in spec.actorDispatch naming the
// actor that runs it, both keyed by the step's node ID. argo-agent reads
// them and never writes the spec. It hands each actor only the tasks
// dispatched to it, in node ID order, creating each step's
// WorkflowTaskResult just before it hands the step out, and writes the step's
// progress and final result there for the executor. A task stays on offer
// until its result is complete, or until it leaves the task set. argo-agent
// keeps no state of its own: after a restart it rebuilds the offer from the
// task set and results.
//
// The controller interrupts a task by taking it out of the task set. The
// actor it was handed to may still write its final result, with what it
// wrote until it stopped: argo-agent recorded that actor on the task's result
// when it handed the task out (handedOut).
//
// Every request comes through Substrate's egress gateway, which replaces
// its Authorization header with a token naming the actor
// (actor/<atespace>/<name>). argo-agent verifies the token against the
// issuer's keys, for its own per-workflow audience, and drops it from the
// request: argo-agent's own calls to the Kubernetes API carry only
// argo-agent's credentials. It hands a task only to the actor the
// controller recorded for it.
package actoragent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"time"

	apierr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
	kubeerrors "github.com/argoproj/argo-workflows/v4/util/kube/errors"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/dispatch"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/actor"
)

const (
	// maxWait is the longest argo-agent holds a long poll, whatever
	// wait the executor asks for.
	maxWait = time.Minute
)

// Config is what the actor listener serves and how it checks its callers.
type Config struct {
	// Namespace, WorkflowName and WorkflowUID are the workflow's.
	Namespace    string
	WorkflowName string
	WorkflowUID  types.UID
	// InstanceID is the controller's instance ID, which labels the task
	// results argo-agent creates.
	InstanceID string
	// IssuerURL is the URL of the issuer of the actor tokens, whose keys
	// are found through its OpenID discovery document.
	IssuerURL string
	// TrustBundle is the path of the PEM bundle that verifies the issuer's
	// TLS certificate; empty for the system's roots.
	TrustBundle string
	// Audience is the audience every actor token must have: the
	// workflow's own, so a token for another workflow's argo-agent is
	// refused.
	Audience string
	// Client reads the task set and writes the task results.
	Client versioned.Interface
	// KubeClient reads the S3 access keys that sign the tasks' artifact
	// URLs, from Secrets in the workflow's namespace.
	KubeClient kubernetes.Interface
	// SignedURLLifetime is how long an artifact's signed URL stays valid at
	// most; a task's URLs expire at its deadline plus its grace period,
	// those of its outputs uploadSlack later, if that is sooner. Zero means
	// config.DefaultActorsSignedURLLifetime.
	SignedURLLifetime time.Duration
}

// Server is the actor listener.
type Server struct {
	cfg   Config
	auth  authenticator
	store *store
	// synced is closed once the store's caches are filled: until then an
	// empty cache would look like no task on offer.
	synced chan struct{}
	signer *artifactSigner
}

// New returns the actor listener of cfg.
func New(cfg Config) (*Server, error) {
	auth, err := newJWTAuthenticator(cfg.IssuerURL, cfg.TrustBundle, cfg.Audience)
	if err != nil {
		return nil, err
	}
	return newServer(cfg, auth), nil
}

func newServer(cfg Config, auth authenticator) *Server {
	if cfg.SignedURLLifetime <= 0 {
		cfg.SignedURLLifetime = config.DefaultActorsSignedURLLifetime
	}
	s := &Server{
		cfg:    cfg,
		auth:   auth,
		store:  newStore(cfg.Client, cfg.Namespace, cfg.WorkflowName),
		synced: make(chan struct{}),
	}
	s.signer = &artifactSigner{kube: cfg.KubeClient, namespace: cfg.Namespace, lifetime: cfg.SignedURLLifetime}
	return s
}

// authenticate verifies the request's actor token, and that it names an
// actor in the workflow's namespace, the atespace every actor of the
// workflow lives in.
func (s *Server) authenticate(ctx context.Context, header string) (identity, error) {
	id, err := s.auth.authenticate(ctx, header)
	if err != nil {
		return identity{}, err
	}
	if id.atespace != s.cfg.Namespace {
		return identity{}, refuse(http.StatusForbidden, "the actor token names an actor in atespace %q, not the workflow's namespace %q", id.atespace, s.cfg.Namespace)
	}
	return id, nil
}

// Serve serves the protocol on listener until ctx ends, or until the
// store's caches fail to fill, which it returns as its error: argo-agent
// can't serve the actors without them.
func (s *Server) Serve(ctx context.Context, listener net.Listener) error {
	logger := logging.RequireLoggerFromContext(ctx)
	server := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()
	storeCtx, stopStore := context.WithCancel(ctx)
	defer stopStore()
	syncFailed := make(chan error, 1)
	go func() {
		if err := s.store.run(storeCtx); err != nil {
			if ctx.Err() == nil {
				syncFailed <- err
				_ = server.Close()
			}
			return
		}
		close(s.synced)
	}()
	logger.WithFields(logging.Fields{"address": listener.Addr().String(), "audience": s.cfg.Audience}).
		Info(ctx, "Serving actors")
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	select {
	case err := <-syncFailed:
		return err
	default:
		return nil
	}
}

// Handler is the protocol's HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+actor.TaskPath, s.handle(s.task))
	mux.HandleFunc("GET "+actor.ControlPath, s.handle(s.control))
	mux.HandleFunc("PUT "+actor.ResultPath, s.handle(s.result))
	mux.HandleFunc("PUT "+actor.ProgressPath, s.handle(s.progress))
	return mux
}

// statusError is a refusal, of the request or of its token, with the HTTP
// status to answer.
type statusError struct {
	status int
	err    error
}

func (e *statusError) Error() string { return e.err.Error() }
func (e *statusError) Unwrap() error { return e.err }

func refuse(status int, format string, args ...any) error {
	return &statusError{status: status, err: fmt.Errorf(format, args...)}
}

// handle checks a request's protocol version and token, drops the token,
// waits for the caches, and runs h for the actor the token names.
func (s *Server) handle(h func(w http.ResponseWriter, r *http.Request, caller identity) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if err := checkProtocol(r.Header.Get(actor.ProtocolHeader)); err != nil {
			s.fail(ctx, w, err)
			return
		}
		caller, err := s.authenticate(ctx, r.Header.Get("Authorization"))
		if err != nil {
			s.fail(ctx, w, err)
			return
		}
		// The token is spent: nothing after this point may forward it.
		r.Header.Del("Authorization")
		if !s.waitSynced(ctx) {
			s.fail(ctx, w, refuse(http.StatusServiceUnavailable, "argo-agent has not read the workflow's task set yet"))
			return
		}
		logger := logging.RequireLoggerFromContext(ctx).WithField("actor", caller.name)
		if nodeID := r.PathValue("nodeID"); nodeID != "" {
			logger = logger.WithField("nodeID", nodeID)
		}
		ctx = logging.WithLogger(ctx, logger)
		if err := h(w, r.WithContext(ctx), caller); err != nil {
			s.fail(ctx, w, err)
		}
	}
}

// syncWait is the longest a request waits for the store's caches to fill.
var syncWait = 30 * time.Second

// waitSynced waits for the store's caches to fill, for at most syncWait or
// until ctx ends, and reports whether they did.
func (s *Server) waitSynced(ctx context.Context) bool {
	timer := time.NewTimer(syncWait)
	defer timer.Stop()
	select {
	case <-s.synced:
		return true
	case <-ctx.Done():
	case <-timer.C:
	}
	return false
}

// checkProtocol refuses an executor that speaks another protocol version.
func checkProtocol(version string) error {
	switch version {
	case actor.ProtocolVersion:
		return nil
	case "":
		return refuse(http.StatusBadRequest, "the request has no %s header: only an actor's executor may call this endpoint", actor.ProtocolHeader)
	}
	return refuse(http.StatusBadRequest, "actor executor speaks protocol %s, not this argo-agent's protocol %s; re-create the actor with this release's executor", version, actor.ProtocolVersion)
}

// fail answers err: a refusal with its status, a write to a result
// completed or replaced since (errStale) with 409 Conflict, a write the API
// server will never take with 413 Content Too Large or 422 Unprocessable
// Content, a failed write the executor may try again with 503 Service
// Unavailable, anything else with 500.
func (s *Server) fail(ctx context.Context, w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	se, refused := errors.AsType[*statusError](err)
	switch {
	case refused:
		status = se.status
	case errors.Is(err, errStale):
		status = http.StatusConflict
	case kubeerrors.IsRequestEntityTooLargeErr(err):
		// Also etcd's limits, which the API server answers 500 for.
		status = http.StatusRequestEntityTooLarge
	case apierr.IsInvalid(err):
		status = http.StatusUnprocessableEntity
	case errorsutil.IsTransientErrQuiet(ctx, err):
		status = http.StatusServiceUnavailable
	}
	logging.RequireLoggerFromContext(ctx).WithError(err).WithField("status", status).Warn(ctx, "Refused an actor's request")
	http.Error(w, err.Error(), status)
}

// waitParam is how long the long poll r may be held.
func (s *Server) waitParam(r *http.Request) (time.Duration, error) {
	v := r.URL.Query().Get(actor.WaitParam)
	if v == "" {
		return 0, nil
	}
	wait, err := time.ParseDuration(v)
	if err != nil || wait < 0 {
		return 0, refuse(http.StatusBadRequest, "%s=%q is not a duration", actor.WaitParam, v)
	}
	return min(wait, maxWait), nil
}

// poll holds the long poll r until answer has answered it, running answer
// now and on every change to the store. Once the wait is over, it answers
// that there is no content (204).
func (s *Server) poll(w http.ResponseWriter, r *http.Request, answer func() (bool, error)) error {
	wait, err := s.waitParam(r)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	answered, err := s.store.changes.Wait(ctx, answer)
	if !answered && err == nil && r.Context().Err() == nil {
		w.WriteHeader(http.StatusNoContent)
	}
	return err
}

// task answers the caller's long poll for its next task.
func (s *Server) task(w http.ResponseWriter, r *http.Request, caller identity) error {
	ctx := r.Context()
	return s.poll(w, r, func() (bool, error) {
		task, err := s.nextTask(ctx, caller)
		if err != nil || task == nil {
			return false, err
		}
		logging.RequireLoggerFromContext(ctx).WithField("nodeID", task.NodeID).Info(ctx, "Handed a task out")
		return true, writeJSON(w, task)
	})
}

// offers are the node IDs of the tasks on offer to the actor: dispatched to
// it, with a template, and with no complete result, sorted so ties are
// never broken in map order. The controller offers an actor one task at a
// time.
func (s *Server) offers(caller identity) []string {
	ts := s.store.taskSet()
	if ts == nil {
		return nil
	}
	var ids []string
	for nodeID, at := range ts.Spec.ActorDispatch {
		if _, ok := ts.Spec.Tasks[nodeID]; !ok || !caller.owns(at) || completed(s.store.cachedResult(nodeID)) {
			continue
		}
		ids = append(ids, nodeID)
	}
	slices.Sort(ids)
	return ids
}

// nextTask hands out the first task on offer to the actor, or returns nil if
// there is none.
func (s *Server) nextTask(ctx context.Context, caller identity) (*actor.Task, error) {
	for _, nodeID := range s.offers(caller) {
		at, tmpl, ok := s.store.dispatched(nodeID)
		if !ok {
			continue
		}
		task, err := s.handOut(ctx, nodeID, at, tmpl)
		if err != nil || task != nil {
			return task, err
		}
	}
	return nil, nil
}

// handOut creates the task's result, unless an earlier hand-out did, and
// returns the task, or nil if its result is already complete or the controller
// has taken the task back (confirmOffer). The task carries the absolute
// deadline the controller set when it dispatched it, so a task offered again
// after a restart keeps its deadline. Its S3 artifacts are given by URLs
// signed now; a task whose artifacts can't be is failed with why, and never
// reaches its actor.
func (s *Server) handOut(ctx context.Context, nodeID string, at wfv1.ActorTask, tmpl wfv1.Template) (*actor.Task, error) {
	newResult := common.NewTaskResult(s.cfg.Namespace, nodeID, s.cfg.WorkflowName, s.cfg.WorkflowUID, s.cfg.InstanceID)
	if err := recordHandedOut(newResult, at, tmpl); err != nil {
		return nil, fmt.Errorf("failed to record the task's actor: %w", err)
	}
	result, err := s.store.createResult(ctx, newResult)
	if err != nil {
		return nil, fmt.Errorf("failed to create the task's result: %w", err)
	}
	if completed(result) {
		return nil, nil
	}
	if offered, err := s.confirmOffer(ctx, nodeID, result.UID); err != nil || !offered {
		return nil, err
	}
	task := &actor.Task{
		NodeID:                    nodeID,
		WorkflowName:              s.cfg.WorkflowName,
		WorkflowUID:               s.cfg.WorkflowUID,
		Template:                  *tmpl.DeepCopy(),
		IncludeScriptOutput:       at.IncludeScriptOutput,
		Deadline:                  at.Deadline.DeepCopy(),
		TraceContext:              at.TraceContext,
		ProgressPatchTickDuration: at.ProgressPatchTickDuration.DeepCopy(),
		ProgressFileTickDuration:  at.ProgressFileTickDuration.DeepCopy(),
	}
	var deadline time.Time
	if task.Deadline != nil {
		deadline = task.Deadline.Time
	}
	lifetime, uploadLifetime := s.signer.urlLifetime(deadline, actor.DefaultGracePeriod), s.signer.urlLifetime(deadline, actor.DefaultGracePeriod+uploadSlack)
	if prepareErr := s.signer.prepare(ctx, &task.Template, lifetime, uploadLifetime); prepareErr != nil {
		failure := wfv1.NodeResult{Phase: wfv1.NodeError, Message: "cannot give the task its artifacts: " + prepareErr.Error()}
		if err := s.store.patchResult(ctx, nodeID, result.UID, failure, true); err != nil && !errors.Is(err, errStale) {
			return nil, fmt.Errorf("failed to fail a task whose artifacts can't be given: %w", err)
		}
		logging.RequireLoggerFromContext(ctx).WithField("nodeID", nodeID).WithError(prepareErr).Warn(ctx, "Failed a task whose artifacts can't be given")
		return nil, nil
	}
	return task, nil
}

// confirmOffer reports whether the task set still offers the task whose result,
// with the uid, argo-agent has created. The controller takes a task back by
// removing it and then looking for its result, so once the result exists a
// task still there is argo-agent's to hand out. The result of one that is gone
// is completed, as the controller may have seen it and wait for it, but with no
// phase: the step never ran, and the controller has its own reason for ending
// it. That holds for a result from an earlier hand-out too: an executor that
// asks for a task runs none, and keeps trying to write a result it still has
// before it asks, for far longer than this task set's copy lags behind
// (actor.ResultPath). Once the workflow has completed nothing waits, and the
// result is left as it is: if it outlives the workflow's other results, a
// retried step's task is handed out with it.
func (s *Server) confirmOffer(ctx context.Context, nodeID string, uid types.UID) (bool, error) {
	ts, err := s.store.getTaskSet(ctx)
	switch {
	case apierr.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("failed to check that the task is still on offer: %w", err)
	}
	if _, ok := ts.Spec.ActorDispatch[nodeID]; ok {
		return true, nil
	}
	if ts.Labels[common.LabelKeyCompleted] == "true" {
		return false, nil
	}
	withdrawn := wfv1.NodeResult{Message: "the controller took the task back before its actor received it"}
	if err := s.store.patchResult(ctx, nodeID, uid, withdrawn, true); err != nil && !errors.Is(err, errStale) {
		return false, fmt.Errorf("failed to complete the result of a task that was taken back: %w", err)
	}
	return false, nil
}

// ownResult is the live result of the caller's task nodeID, refused with 409
// Conflict if the task isn't the caller's, is no longer on offer, was never
// handed out, or is already complete, so a late result can't overwrite the
// controller's decision. If final is set, a task that has left the task set
// is still the caller's if argo-agent handed it to the caller (ownLeftTask).
func (s *Server) ownResult(ctx context.Context, caller identity, nodeID string, final bool) (*wfv1.WorkflowTaskResult, wfv1.Template, error) {
	at, tmpl, ok := s.store.dispatched(nodeID)
	switch {
	case !ok && final:
		return s.ownLeftTask(ctx, caller, nodeID)
	case !ok:
		return nil, tmpl, refuse(http.StatusConflict, "task %s is not on offer: its node was fulfilled or retried", nodeID)
	case !caller.owns(at):
		return nil, tmpl, refuse(http.StatusConflict, "task %s is not actor %s's", nodeID, caller.name)
	}
	result, err := s.store.getResult(ctx, nodeID)
	switch {
	case err != nil && errorsutil.IsTransientErrQuiet(ctx, err):
		return nil, tmpl, err
	case err != nil:
		return nil, tmpl, refuse(http.StatusConflict, "task %s has no result to write: %v", nodeID, err)
	case completed(result):
		return nil, tmpl, refuse(http.StatusConflict, "task %s's node is already fulfilled", nodeID)
	}
	return result, tmpl, nil
}

// ownLeftTask is ownResult for a task the controller has taken out of the
// task set, as it does to interrupt one. The task is the caller's if
// argo-agent recorded the caller as its actor on the result, which no actor
// can write to itself, and the caller has no later task: the controller gives
// an actor its next task only once it waits for nothing from the one before.
// The template returned holds only what the result's outputs are checked
// against.
func (s *Server) ownLeftTask(ctx context.Context, caller identity, nodeID string) (*wfv1.WorkflowTaskResult, wfv1.Template, error) {
	var tmpl wfv1.Template
	if later := s.offers(caller); len(later) > 0 {
		return nil, tmpl, refuse(http.StatusConflict, "task %s is not on offer: its actor has been given task %s since", nodeID, later[0])
	}
	result, err := s.store.getResult(ctx, nodeID)
	switch {
	case apierr.IsNotFound(err):
		return nil, tmpl, refuse(http.StatusConflict, "task %s is not on offer, and has no result to write", nodeID)
	case err != nil:
		return nil, tmpl, err
	}
	to, ok := handedOutTo(result)
	switch {
	case !ok || !caller.owns(to.ActorTask) || !dispatch.OwnedByWorkflow(result, s.cfg.WorkflowUID):
		return nil, tmpl, refuse(http.StatusConflict, "task %s is not on offer, and was not handed to actor %s", nodeID, caller.name)
	case completed(result):
		return nil, tmpl, refuse(http.StatusConflict, "task %s's node is already fulfilled", nodeID)
	}
	return result, to.Template, nil
}

// result writes the caller's task's final result, which completes it.
func (s *Server) result(w http.ResponseWriter, r *http.Request, caller identity) error {
	var req actor.ResultRequest
	if err := readJSON(w, r, &req); err != nil {
		return err
	}
	if !req.Result.Phase.Completed() {
		return refuse(http.StatusBadRequest, "a task's result must have a final phase, not %q", req.Result.Phase)
	}
	ctx := r.Context()
	nodeID := r.PathValue("nodeID")
	live, tmpl, err := s.ownResult(ctx, caller, nodeID, true)
	if err != nil {
		return err
	}
	dropped, err := restore(&tmpl, &req.Result)
	if err != nil {
		return fmt.Errorf("failed to restore the task's artifact locations: %w", err)
	}
	if len(dropped) > 0 {
		logging.RequireLoggerFromContext(ctx).WithField("dropped", dropped).Warn(ctx, "Dropped outputs the task's template does not declare from its result")
	}
	if err := s.store.patchResult(ctx, nodeID, live.UID, req.Result, true); err != nil {
		return err
	}
	logging.RequireLoggerFromContext(ctx).WithField("phase", req.Result.Phase).Info(ctx, "Wrote a task's result")
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// progress writes the caller's task's progress to its result.
func (s *Server) progress(w http.ResponseWriter, r *http.Request, caller identity) error {
	var req actor.ProgressRequest
	if err := readJSON(w, r, &req); err != nil {
		return err
	}
	if !req.Progress.IsValid() {
		return refuse(http.StatusBadRequest, "progress %q is not N/M", req.Progress)
	}
	ctx := r.Context()
	nodeID := r.PathValue("nodeID")
	live, _, err := s.ownResult(ctx, caller, nodeID, false)
	if err != nil {
		return err
	}
	if err := s.store.patchResult(ctx, nodeID, live.UID, wfv1.NodeResult{Progress: req.Progress}, false); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// control answers the caller's long poll on whether its task was
// interrupted. The controller interrupts a task by taking it out of the
// task set: it is then gone (410), at once. Another actor's task is not
// found (404). The executor treats both as interrupted. A poll that ends
// with the task still on offer has no content (204).
func (s *Server) control(w http.ResponseWriter, r *http.Request, caller identity) error {
	nodeID := r.PathValue("nodeID")
	return s.poll(w, r, func() (bool, error) {
		at, _, ok := s.store.dispatched(nodeID)
		switch {
		case !ok:
			return false, refuse(http.StatusGone, "task %s is no longer on offer", nodeID)
		case !caller.owns(at):
			return false, refuse(http.StatusNotFound, "task %s is not actor %s's", nodeID, caller.name)
		}
		return false, nil
	})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) error {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, actor.MaxBodyBytes)).Decode(v); err != nil {
		if tooLarge, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return refuse(http.StatusRequestEntityTooLarge, "the request is larger than %d bytes", tooLarge.Limit)
		}
		return refuse(http.StatusBadRequest, "failed to read the request: %v", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, v any) error {
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(v)
}
