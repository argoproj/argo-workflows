// Package fake provides an in-memory actors.Runtime for tests.
//
// It keeps each actor's state machine and snapshot generations as the Agent
// Substrate runtime does (the substrate package's conformance test runs the
// same scenarios against both, checking states, generations and errors), and
// lets a test change an actor's contents, crash it, remove it behind the
// controller's back, and inject errors.
package fake

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/argoproj/argo-workflows/v4/config"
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
)

// Call is one call the fake received.
type Call struct {
	Op    Op
	Actor actors.ActorRef
}

// snapshot is an actor's latest snapshot: a copy of its contents.
type snapshot struct {
	generation int64
	data       map[string]string
}

type actor struct {
	state  actors.State
	reason string
	// live is the actor's contents, which Write and Read change and read.
	live map[string]string
	snap *snapshot
	// pending counts the Starts left before a resuming actor runs.
	pending int
}

// Runtime is an in-memory actors.Runtime. It is safe for concurrent use.
type Runtime struct {
	mu         sync.Mutex
	actors     map[actors.ActorRef]*actor
	namespaces map[string]bool
	errs       map[Op][]error
	calls      []Call
	startDelay int
}

var _ actors.Runtime = &Runtime{}

// New returns a runtime that serves no namespace yet: see AddNamespace.
func New() *Runtime {
	return &Runtime{
		actors:     map[actors.ActorRef]*actor{},
		namespaces: map[string]bool{},
		errs:       map[Op][]error{},
	}
}

// AddNamespace makes the runtime serve namespace's actors. Creating an actor
// in any other namespace fails with actors.ErrNamespaceNotServed, and other
// calls find no actor there.
func (r *Runtime) AddNamespace(namespace string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.namespaces[namespace] = true
}

// SetStartDelay makes each resume take n more Starts before the actor runs.
func (r *Runtime) SetStartDelay(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.startDelay = n
}

// FailNext makes the next calls of op fail with errs, one each, in order.
func (r *Runtime) FailNext(op Op, errs ...error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs[op] = append(r.errs[op], errs...)
}

// Crash crashes the actor, as a crash of its process does: it loses what it
// did since its latest snapshot.
func (r *Runtime) Crash(ref actors.ActorRef, reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, err := r.actor(ref)
	if err != nil {
		return err
	}
	a.state = actors.StateCrashed
	a.reason = reason
	a.live = a.snapshotData()
	return nil
}

// Remove deletes the actor behind the controller's back.
func (r *Runtime) Remove(ref actors.ActorRef) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.actors, ref)
}

// Write sets key to value in a running actor, as a step would.
func (r *Runtime) Write(ref actors.ActorRef, key, value string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, err := r.actor(ref)
	if err != nil {
		return err
	}
	if a.state != actors.StateRunning {
		return fmt.Errorf("%s is %s, not %s", ref, a.state, actors.StateRunning)
	}
	a.live[key] = value
	return nil
}

// Read returns key in the actor's contents.
func (r *Runtime) Read(ref actors.ActorRef, key string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.actors[ref]
	if !ok {
		return "", false
	}
	v, ok := a.live[key]
	return v, ok
}

// SnapshotGeneration returns the generation of the actor's latest snapshot,
// or 0 if it has none.
func (r *Runtime) SnapshotGeneration(ref actors.ActorRef) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.actors[ref]
	if !ok || a.snap == nil {
		return 0
	}
	return a.snap.generation
}

// Actors returns the names of namespace's actors, sorted.
func (r *Runtime) Actors(namespace string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var names []string
	for ref := range r.actors {
		if ref.Namespace == namespace {
			names = append(names, ref.Name)
		}
	}
	slices.Sort(names)
	return names
}

// Calls returns the calls received so far, in order.
func (r *Runtime) Calls() []Call {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

// begin logs a call and returns its injected error, if any. r.mu is held.
func (r *Runtime) begin(op Op, ref actors.ActorRef) error {
	r.calls = append(r.calls, Call{Op: op, Actor: ref})
	if errs := r.errs[op]; len(errs) > 0 {
		r.errs[op] = errs[1:]
		return errs[0]
	}
	return nil
}

// actor returns the actor ref, or ErrNotFound. r.mu is held.
func (r *Runtime) actor(ref actors.ActorRef) (*actor, error) {
	a, ok := r.actors[ref]
	if !ok {
		return nil, fmt.Errorf("%s: %w", ref, actors.ErrNotFound)
	}
	return a, nil
}

// Start implements actors.Runtime.
func (r *Runtime) Start(_ context.Context, req actors.StartRequest) (actors.StartResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ref := req.Actor
	if err := r.begin(OpStart, ref); err != nil {
		return actors.StartResult{}, err
	}
	if req.Image != "" && req.ForkFrom != "" {
		return actors.StartResult{}, errors.New("at most one of Image and ForkFrom may be set")
	}
	if req.Image != "" {
		if err := config.CheckImageDigest(req.Image); err != nil {
			return actors.StartResult{}, err
		}
	}
	a, ok := r.actors[ref]
	if !ok {
		if req.Image == "" && req.ForkFrom == "" {
			return actors.StartResult{}, fmt.Errorf("%s: %w", ref, actors.ErrNotFound)
		}
		var res actors.StartResult
		var err error
		a, res, err = r.create(req)
		if a == nil || err != nil {
			return res, err
		}
		r.actors[ref] = a
	}
	return r.advance(ref, a)
}

// create returns a new suspended actor, or a nil actor and a not-ready
// result while its fork source runs. An actor created from an image holds
// one empty snapshot, generation 1, as one created from Substrate's golden
// snapshot does; a fork holds a copy of its source's latest snapshot as
// generation 1.
func (r *Runtime) create(req actors.StartRequest) (*actor, actors.StartResult, error) {
	ref := req.Actor
	if !r.namespaces[ref.Namespace] {
		return nil, actors.StartResult{}, fmt.Errorf("namespace %q: %w", ref.Namespace, actors.ErrNamespaceNotServed)
	}
	if req.Image != "" {
		return &actor{
			state: actors.StateSuspended,
			snap:  &snapshot{generation: 1, data: map[string]string{}},
			live:  map[string]string{},
		}, actors.StartResult{}, nil
	}
	src, ok := r.actors[actors.ActorRef{Namespace: ref.Namespace, Name: req.ForkFrom}]
	if !ok || src.state == actors.StateCrashed {
		return nil, actors.StartResult{}, fmt.Errorf("fork source %q is missing or crashed: %w", req.ForkFrom, actors.ErrSourceUnusable)
	}
	if src.state != actors.StateSuspended {
		return nil, actors.StartResult{Message: fmt.Sprintf("waiting for actor %q to be suspended before forking", req.ForkFrom)}, nil
	}
	data := src.snapshotData()
	return &actor{
		state: actors.StateSuspended,
		snap:  &snapshot{generation: 1, data: maps.Clone(data)},
		live:  maps.Clone(data),
	}, actors.StartResult{}, nil
}

// advance moves an existing actor towards running. r.mu is held.
func (r *Runtime) advance(ref actors.ActorRef, a *actor) (actors.StartResult, error) {
	switch a.state {
	case actors.StateCrashed:
		return actors.StartResult{}, fmt.Errorf("%s: %s: %w", ref, a.reason, actors.ErrCrashed)
	case actors.StateRunning:
		return actors.StartResult{Ready: true}, nil
	case actors.StateSuspended:
		a.state = actors.StateResuming
		a.pending = r.startDelay
	}
	if a.pending > 0 {
		a.pending--
		return actors.StartResult{Message: "waiting for the actor to resume"}, nil
	}
	a.state = actors.StateRunning
	return actors.StartResult{Ready: true}, nil
}

func (a *actor) snapshotData() map[string]string {
	if a.snap == nil {
		return map[string]string{}
	}
	return maps.Clone(a.snap.data)
}

// suspend snapshots a running actor. r.mu is held.
func (r *Runtime) suspend(ref actors.ActorRef) (*actor, error) {
	a, err := r.actor(ref)
	if err != nil {
		return nil, err
	}
	switch a.state {
	case actors.StateCrashed:
		return nil, fmt.Errorf("%s: %s: %w", ref, a.reason, actors.ErrCrashed)
	case actors.StateResuming:
		return nil, actors.Transient(fmt.Errorf("%s is resuming", ref))
	case actors.StateSuspended:
		return a, nil
	}
	gen := int64(1)
	if a.snap != nil {
		gen = a.snap.generation + 1
	}
	a.snap = &snapshot{generation: gen, data: maps.Clone(a.live)}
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

// Checkpoint implements actors.Runtime. Every snapshot is stored at once.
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
	if a.snap == nil {
		return 0, false, fmt.Errorf("actor %s holds no snapshot to checkpoint", ref)
	}
	return a.snap.generation, true, nil
}

// Revert implements actors.Runtime.
func (r *Runtime) Revert(_ context.Context, req actors.RevertRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	ref := req.Actor
	if err := r.begin(OpRevert, ref); err != nil {
		return err
	}
	a, err := r.actor(ref)
	if err != nil {
		return err
	}
	if a.snap == nil || a.snap.generation != req.Generation {
		var gen int64
		if a.snap != nil {
			gen = a.snap.generation
		}
		return &actors.GenerationMismatchError{Actor: ref, Found: gen, Stored: a.snap != nil, Want: req.Generation}
	}
	if a.state == actors.StateResuming {
		return actors.Transient(fmt.Errorf("%s is resuming", ref))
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
	delete(r.actors, ref)
	return nil
}

// Status implements actors.Runtime.
func (r *Runtime) Status(_ context.Context, ref actors.ActorRef) (actors.Status, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.begin(OpStatus, ref); err != nil {
		return actors.Status{}, err
	}
	a, err := r.actor(ref)
	if err != nil {
		return actors.Status{}, err
	}
	return actors.Status{State: a.state, Reason: a.reason}, nil
}

// Agent implements actors.Runtime: the audience is "fake:" and the
// workflow's UID, and argo-agent is given one argument and one volume.
func (r *Runtime) Agent(workflowUID types.UID) actors.AgentSetup {
	audience := "fake:" + string(workflowUID)
	return actors.AgentSetup{
		Audience:      audience,
		ClusterDomain: "cluster.local",
		Args:          []string{"--actor-audience=" + audience},
		VolumeMounts:  []corev1.VolumeMount{{Name: "actor-fake", MountPath: "/var/run/actor-fake", ReadOnly: true}},
		Volumes:       []corev1.Volume{{Name: "actor-fake", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
	}
}
