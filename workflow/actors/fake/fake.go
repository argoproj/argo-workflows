// Package fake provides an in-memory actors.Runtime for tests.
//
// It keeps each actor's state machine, snapshot generations and fork tags as
// Agent Substrate does, and lets a test change an actor's contents, crash it,
// remove it behind the controller's back, and inject errors.
//
// Beta.
package fake

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/argoproj/argo-workflows/v4/workflow/actors"
)

// Op names a Runtime method, for error injection and the call log.
type Op string

const (
	OpStart      Op = "Start"
	OpSuspend    Op = "Suspend"
	OpCheckpoint Op = "Checkpoint"
	OpRevert     Op = "Revert"
	OpDelete     Op = "Delete"
	OpStatus     Op = "Status"
	OpAgent      Op = "Agent"
)

// Call is one call the fake received.
type Call struct {
	Op Op
	// Actor is the actor called on; for OpAgent only its Namespace is set.
	Actor actors.ActorRef
	// Prepare is set for an OpStart that only makes the actor exist.
	Prepare bool
}

type snapshot struct {
	generation int64
	data       map[string]string
	stored     bool
}

type actor struct {
	state     actors.State
	reason    string
	image     string
	resources actors.Resources
	egress    []actors.EgressRule
	forkTag   string
	// live is what the running actor holds: its memory, processes and files.
	live map[string]string
	// snap is the durable snapshot, nil until the first suspend.
	snap *snapshot
	// pending counts the not-ready Start answers left before it runs.
	pending int
}

type tag struct {
	image     string
	resources actors.Resources
	data      map[string]string
}

type tagKey struct{ namespace, name string }

// nameKey identifies an actor by namespace and name, whatever atespace a
// call names.
type nameKey struct{ namespace, name string }

func nameOf(ref actors.ActorRef) nameKey { return nameKey{ref.Namespace, ref.Name} }

// Runtime is an in-memory actors.Runtime. The zero value is not usable; call
// New. It is safe for concurrent use.
type Runtime struct {
	mu         sync.Mutex
	actors     map[nameKey]*actor
	tags       map[tagKey]*tag
	namespaces map[string]actors.AgentInfo
	errs       map[Op][]error
	calls      []Call
	startDelay int
	async      bool
}

var _ actors.Runtime = &Runtime{}

// New returns an empty fake runtime that serves no namespace until
// AddNamespace.
func New() *Runtime {
	return &Runtime{
		actors:     map[nameKey]*actor{},
		tags:       map[tagKey]*tag{},
		namespaces: map[string]actors.AgentInfo{},
		errs:       map[Op][]error{},
	}
}

// AddNamespace maps a namespace to an atespace and returns the AgentInfo Agent
// reports for it.
func (r *Runtime) AddNamespace(namespace, atespace string) actors.AgentInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	info := actors.AgentInfo{
		Scope:                       atespace,
		IssuerURL:                   "https://issuer.fake.invalid",
		IssuerTrustBundleSignerName: "fake.invalid/issuer",
		AudiencePrefix:              "argo-agent:",
		ClusterDomain:               "cluster.local",
	}
	r.namespaces[namespace] = info
	return info
}

// SetStartDelay makes Start answer not ready n times after it creates or
// resumes an actor before the actor runs.
func (r *Runtime) SetStartDelay(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.startDelay = n
}

// SetAsyncUploads makes a snapshot stay unstored until CompleteUploads, as a
// large snapshot's upload does. By default snapshots are stored at once.
func (r *Runtime) SetAsyncUploads(async bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.async = async
}

// CompleteUploads stores every unstored snapshot.
func (r *Runtime) CompleteUploads() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range r.actors {
		if a.snap != nil {
			a.snap.stored = true
		}
	}
}

// FailNext makes the next calls of op return errs, one per call, before doing
// anything. Wrap an error with actors.Transient to inject a transient one.
func (r *Runtime) FailNext(op Op, errs ...error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs[op] = append(r.errs[op], errs...)
}

// Crash crashes a running, resuming or suspended actor: what it did since its
// durable snapshot is lost.
func (r *Runtime) Crash(ref actors.ActorRef, reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.actors[nameOf(ref)]
	if !ok {
		return fmt.Errorf("%s: %w", ref, actors.ErrNotFound)
	}
	a.state = actors.StateCrashed
	a.reason = reason
	a.live = a.snapshotData()
	return nil
}

// Remove deletes an actor without going through Delete, as if someone else
// deleted it. Its fork tag stays.
func (r *Runtime) Remove(ref actors.ActorRef) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.actors, nameOf(ref))
}

// Write sets a value in a running actor, as a step changing its files or
// memory would.
func (r *Runtime) Write(ref actors.ActorRef, key, value string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.actors[nameOf(ref)]
	if !ok {
		return fmt.Errorf("%s: %w", ref, actors.ErrNotFound)
	}
	if a.state != actors.StateRunning {
		return fmt.Errorf("%s is %s, not %s", ref, a.state, actors.StateRunning)
	}
	a.live[key] = value
	return nil
}

// SnapshotGeneration returns the generation of the actor's durable
// snapshot, 0 if it has none or does not exist.
func (r *Runtime) SnapshotGeneration(ref actors.ActorRef) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.actors[nameOf(ref)]
	if !ok || a.snap == nil {
		return 0
	}
	return a.snap.generation
}

// Read returns a value from an actor's live contents.
func (r *Runtime) Read(ref actors.ActorRef, key string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.actors[nameOf(ref)]
	if !ok {
		return "", false
	}
	v, ok := a.live[key]
	return v, ok
}

// Egress returns the egress rules the actor was created with.
func (r *Runtime) Egress(ref actors.ActorRef) []actors.EgressRule {
	r.mu.Lock()
	defer r.mu.Unlock()
	if a, ok := r.actors[nameOf(ref)]; ok {
		return a.egress
	}
	return nil
}

// Actors returns the sorted names of the namespace's actors.
func (r *Runtime) Actors(namespace string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var names []string
	for ref := range r.actors {
		if ref.namespace == namespace {
			names = append(names, ref.name)
		}
	}
	slices.Sort(names)
	return names
}

// Tags returns the sorted names of the namespace's fork tags.
func (r *Runtime) Tags(namespace string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var names []string
	for k := range r.tags {
		if k.namespace == namespace {
			names = append(names, k.name)
		}
	}
	slices.Sort(names)
	return names
}

// Calls returns every call received so far, in order.
func (r *Runtime) Calls() []Call {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Call(nil), r.calls...)
}

// begin records a call and returns an injected error, if any. r.mu is held.
func (r *Runtime) begin(op Op, ref actors.ActorRef) error {
	r.calls = append(r.calls, Call{Op: op, Actor: ref})
	if errs := r.errs[op]; len(errs) > 0 {
		r.errs[op] = errs[1:]
		return errs[0]
	}
	return nil
}

func (r *Runtime) checkNamespace(namespace string) error {
	if _, ok := r.namespaces[namespace]; !ok {
		return fmt.Errorf("namespace %q: %w", namespace, actors.ErrAtespaceNotFound)
	}
	return nil
}

// checkRef refuses a call whose recorded atespace is not the namespace's
// mapped one. r.mu is held.
func (r *Runtime) checkRef(ref actors.ActorRef) error {
	if err := r.checkNamespace(ref.Namespace); err != nil {
		return err
	}
	if mapped := r.namespaces[ref.Namespace].Scope; ref.Scope != "" && ref.Scope != mapped {
		return fmt.Errorf("%s: recorded atespace %q, namespace mapped to %q: %w", ref, ref.Scope, mapped, actors.ErrAtespaceChanged)
	}
	return nil
}

// Start implements actors.Runtime.
func (r *Runtime) Start(_ context.Context, req actors.StartRequest) (actors.StartResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ref := req.Actor
	if err := r.begin(OpStart, ref); err != nil {
		return actors.StartResult{}, err
	}
	r.calls[len(r.calls)-1].Prepare = req.Prepare
	if err := r.checkRef(ref); err != nil {
		return actors.StartResult{}, err
	}
	if req.Image != "" && req.ForkFrom != "" {
		return actors.StartResult{}, errors.New("at most one of Image and ForkFrom may be set")
	}
	a, ok := r.actors[nameOf(ref)]
	if !ok {
		if req.RequireExisting || (req.Image == "" && req.ForkFrom == "") {
			return actors.StartResult{}, fmt.Errorf("%s: %w", ref, actors.ErrNotFound)
		}
		var res actors.StartResult
		var err error
		a, res, err = r.create(req)
		if a == nil || err != nil {
			return res, err
		}
		r.actors[nameOf(ref)] = a
	}
	if req.Prepare {
		return a.prepare(), nil
	}
	return r.advance(ref, a)
}

// prepare answers a Start that only makes the actor exist: an actor being
// created takes the start delay's not-ready answers first, as Substrate
// builds a template's first snapshot. The runtime's mutex is held.
func (a *actor) prepare() actors.StartResult {
	if a.state == actors.StateCreating && a.pending > 0 {
		a.pending--
		return actors.StartResult{Message: "waiting for the actor to be created"}
	}
	return actors.StartResult{Ready: true}
}

// create makes a new actor, or returns a nil actor and a not-ready result
// while a fork source is not yet usable. r.mu is held.
func (r *Runtime) create(req actors.StartRequest) (*actor, actors.StartResult, error) {
	ref := req.Actor
	a := &actor{
		state:   actors.StateCreating,
		egress:  append([]actors.EgressRule(nil), req.Egress...),
		pending: r.startDelay,
	}
	switch {
	case req.Image != "":
		a.image = req.Image
		a.resources = req.Resources
		a.live = map[string]string{}
	default:
		src, ok := r.actors[nameKey{ref.Namespace, req.ForkFrom}]
		if !ok || src.state == actors.StateCrashed {
			return nil, actors.StartResult{}, fmt.Errorf("fork source %q is missing or crashed: %w", req.ForkFrom, actors.ErrSourceUnusable)
		}
		if src.state != actors.StateSuspended {
			return nil, actors.StartResult{Message: fmt.Sprintf("waiting for actor %q to be suspended before forking", req.ForkFrom)}, nil
		}
		// Tagging stores the source's snapshot, as Substrate's CreateTag does.
		src.snap.stored = true
		name := forkTagName(ref.Name)
		r.tags[tagKey{ref.Namespace, name}] = &tag{image: src.image, resources: src.resources, data: maps.Clone(src.snap.data)}
		a.fromTag(name, r.tags[tagKey{ref.Namespace, name}])
	}
	return a, actors.StartResult{}, nil
}

// fromTag makes the actor a copy of the tag, whose snapshot becomes its
// durable snapshot at generation 1.
func (a *actor) fromTag(name string, t *tag) {
	a.image = t.image
	a.resources = t.resources
	a.forkTag = name
	a.snap = &snapshot{generation: 1, data: maps.Clone(t.data), stored: true}
	a.live = maps.Clone(t.data)
}

// advance moves an actor towards running. r.mu is held.
func (r *Runtime) advance(ref actors.ActorRef, a *actor) (actors.StartResult, error) {
	var res actors.StartResult
	switch a.state {
	case actors.StateCrashed:
		return res, fmt.Errorf("%s: %s: %w", ref, a.reason, actors.ErrCrashed)
	case actors.StateRunning:
		res.Ready = true
		return res, nil
	case actors.StateSuspended:
		a.state = actors.StateResuming
		a.pending = r.startDelay
	}
	if a.pending > 0 {
		a.pending--
		if a.state == actors.StateCreating {
			res.Message = "waiting for the actor to be created"
		} else {
			res.Message = "waiting for the actor to resume"
		}
		return res, nil
	}
	a.state = actors.StateRunning
	res.Ready = true
	return res, nil
}

func (a *actor) snapshotData() map[string]string {
	if a.snap == nil {
		return map[string]string{}
	}
	return maps.Clone(a.snap.data)
}

// suspend snapshots a running actor under a new generation. r.mu is held.
func (r *Runtime) suspend(ref actors.ActorRef) (*actor, error) {
	if err := r.checkRef(ref); err != nil {
		return nil, err
	}
	a, ok := r.actors[nameOf(ref)]
	if !ok {
		return nil, fmt.Errorf("%s: %w", ref, actors.ErrNotFound)
	}
	switch a.state {
	case actors.StateCrashed:
		return nil, fmt.Errorf("%s: %s: %w", ref, a.reason, actors.ErrCrashed)
	case actors.StateSuspended:
		return a, nil
	}
	gen := int64(1)
	if a.snap != nil {
		gen = a.snap.generation + 1
	}
	a.snap = &snapshot{generation: gen, data: maps.Clone(a.live), stored: !r.async}
	a.state = actors.StateSuspended
	a.pending = 0
	return a, nil
}

// Suspend implements actors.Runtime.
func (r *Runtime) Suspend(_ context.Context, ref actors.ActorRef) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.begin(OpSuspend, ref); err != nil {
		return err
	}
	_, err := r.suspend(ref)
	return err
}

// Checkpoint implements actors.Runtime.
func (r *Runtime) Checkpoint(_ context.Context, ref actors.ActorRef) (int64, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.begin(OpCheckpoint, ref); err != nil {
		return 0, false, err
	}
	a, err := r.suspend(ref)
	if err != nil {
		return 0, false, err
	}
	return a.snap.generation, a.snap.stored, nil
}

// Revert implements actors.Runtime.
func (r *Runtime) Revert(_ context.Context, req actors.RevertRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	ref := req.Actor
	if err := r.begin(OpRevert, ref); err != nil {
		return err
	}
	if err := r.checkRef(ref); err != nil {
		return err
	}
	a, ok := r.actors[nameOf(ref)]
	if !ok {
		return fmt.Errorf("%s: %w", ref, actors.ErrNotFound)
	}
	if a.snap == nil || a.snap.generation != req.Generation || !a.snap.stored {
		var gen int64
		stored := false
		if a.snap != nil {
			gen, stored = a.snap.generation, a.snap.stored
		}
		return &actors.GenerationMismatchError{Actor: ref, Found: gen, Stored: stored, Want: req.Generation}
	}
	a.live = maps.Clone(a.snap.data)
	a.state = actors.StateSuspended
	a.reason = ""
	a.pending = 0
	return nil
}

// Delete implements actors.Runtime.
func (r *Runtime) Delete(_ context.Context, ref actors.ActorRef) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.begin(OpDelete, ref); err != nil {
		return err
	}
	if err := r.checkRef(ref); err != nil {
		return err
	}
	if a, ok := r.actors[nameOf(ref)]; ok {
		delete(r.actors, nameOf(ref))
		if a.forkTag != "" {
			delete(r.tags, tagKey{ref.Namespace, a.forkTag})
		}
		return nil
	}
	// An earlier Delete may have left the tag.
	delete(r.tags, tagKey{ref.Namespace, forkTagName(ref.Name)})
	return nil
}

// forkTagName is the name of the tag a fork is created from.
func forkTagName(actor string) string { return actor + "-fork" }

// Status implements actors.Runtime.
func (r *Runtime) Status(_ context.Context, ref actors.ActorRef) (actors.Status, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.begin(OpStatus, ref); err != nil {
		return actors.Status{}, err
	}
	if err := r.checkRef(ref); err != nil {
		return actors.Status{}, err
	}
	a, ok := r.actors[nameOf(ref)]
	if !ok {
		return actors.Status{}, fmt.Errorf("%s: %w", ref, actors.ErrNotFound)
	}
	return actors.Status{State: a.state, Reason: a.reason}, nil
}

// Agent implements actors.Runtime.
func (r *Runtime) Agent(_ context.Context, namespace string) (actors.AgentInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.begin(OpAgent, actors.ActorRef{Namespace: namespace}); err != nil {
		return actors.AgentInfo{}, err
	}
	if err := r.checkNamespace(namespace); err != nil {
		return actors.AgentInfo{}, err
	}
	return r.namespaces[namespace], nil
}
