// Package actors defines the Runtime the workflow controller uses to run actor
// steps: long-lived sandboxes that keep their memory, processes and files
// between steps.
package actors

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/resource"

	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
)

// Runtime makes actors exist, suspends, checkpoints, reverts and deletes them,
// and reports their state. Everything specific to the backing runtime (Agent
// Substrate in v1) sits behind it.
//
// Every call names the actor's Kubernetes namespace; the runtime maps it to its
// isolation scope (an atespace on Agent Substrate). A call that also names the
// scope recorded for the actor is refused with ErrScopeChanged unless the
// namespace is still mapped to it, so a changed mapping never redirects a
// call to another tenant's actors. The controller chooses actor names
// and records them before it calls Start, so every call is keyed by name and
// can be repeated. Create-or-reuse by key is the controller's job: it maps keys
// to names and passes RequireExisting when an actor must not be created.
//
// Errors wrap the sentinels below, and IsTransient reports the ones worth
// retrying with backoff.
type Runtime interface {
	// Start makes the actor exist and run: it creates it from an image, forks
	// it from another actor, or resumes it. With StartRequest.Prepare it only
	// makes the actor exist. It is repeatable; call it until
	// StartResult.Ready.
	Start(ctx context.Context, req StartRequest) (StartResult, error)
	// Suspend snapshots a running actor, stores the snapshot and frees its
	// worker. Suspending a suspended actor does nothing.
	Suspend(ctx context.Context, ref ActorRef) error
	// Checkpoint suspends the actor, as Suspend does, and returns the
	// generation of its snapshot, which is at least 1, and whether that
	// snapshot is stored yet. An actor suspended outside Argo may hold a
	// snapshot that is still being uploaded: call it again until stored is
	// true. Revert later restores that snapshot. Checkpointing an actor that
	// is suspended and stored costs nothing.
	Checkpoint(ctx context.Context, ref ActorRef) (generation int64, stored bool, err error)
	// Revert discards everything a running, crashed or suspended actor did
	// since its durable snapshot and leaves it suspended at that snapshot. It
	// first checks that the durable snapshot is the given generation and is
	// stored, and returns ErrGenerationMismatch otherwise. Reverting a running
	// actor also stops it.
	Revert(ctx context.Context, req RevertRequest) error
	// Delete removes the actor and the fork tag it was created from, if any.
	// Deleting a missing actor is not an error.
	Delete(ctx context.Context, ref ActorRef) error
	// Status reports the actor's state, for crash polling.
	Status(ctx context.Context, ref ActorRef) (Status, error)
	// Agent reports what argo-agent needs to serve the actors of a namespace,
	// including the scope the namespace is mapped to. It returns
	// ErrScopeNotFound when the namespace is not mapped.
	Agent(ctx context.Context, namespace string) (AgentInfo, error)
}

// ActorRef names one actor.
type ActorRef struct {
	// Namespace is the workflow's Kubernetes namespace.
	Namespace string
	// Scope, if set, is the runtime's isolation scope recorded for the
	// actor (status.actors[].scope): an atespace on Agent Substrate. The
	// call is refused with ErrScopeChanged unless Namespace is mapped to
	// it.
	Scope string
	// Name is the actor's runtime name, chosen by the controller.
	Name string
}

func (r ActorRef) String() string { return r.Namespace + "/" + r.Name }

// StartRequest says how to make an actor exist. At most one of Image and
// ForkFrom is set. With none of them, or with RequireExisting, the actor is
// only resumed, and Start returns ErrNotFound if it does not exist.
type StartRequest struct {
	Actor ActorRef
	// Image creates the actor from this image, pinned by digest, if it does not
	// exist. The controller checks the image of an existing actor against the
	// one it recorded.
	Image string
	// Resources sizes an actor created from Image. Zero values take the
	// runtime's defaults.
	Resources Resources
	// ForkFrom creates the actor, if it does not exist, as a copy of this
	// actor in the same namespace, as that actor was when last suspended. The
	// source must be suspended: Start returns not ready while it runs, and
	// ErrSourceUnusable if it is missing or crashed.
	ForkFrom string
	// RequireExisting refuses to create the actor: Start returns ErrNotFound
	// if it does not exist. The controller sets it for an actor that has
	// already run, which is never created again.
	RequireExisting bool
	// Prepare makes the actor exist, creating it from Image or by forking as
	// Start would, but does not resume it: Start returns Ready once the
	// actor exists, whatever its state. The controller prepares an actor
	// while the argo-agent its executor calls on resuming starts, so that
	// building the actor's first snapshot overlaps the pod's start.
	Prepare bool
	// Egress is written as the actor's egress policy before the actor first
	// runs, and never changed afterwards. A Start with Prepare doesn't write
	// it.
	Egress []EgressRule
	// Pool names the worker pool an actor created from Image runs on (PoolOf),
	// or is empty for the namespace's default. A fork runs where its
	// source's template says.
	Pool string
}

// Resources is an actor's size.
type Resources struct {
	CPU    resource.Quantity
	Memory resource.Quantity
}

// EgressRule lets an actor reach one host. Everything else is denied.
type EgressRule struct {
	Host string
	Port int32
	// Mode is how the gateway carries the connection.
	Mode EgressMode
	// JWTAudience, for an HTTP rule, makes the gateway replace the request's
	// Authorization header with an actor JWT for this audience.
	JWTAudience string
}

// EgressMode is how the egress gateway carries a connection.
type EgressMode string

const (
	// EgressHTTP proxies plain HTTP, rewriting headers where the rule says so.
	EgressHTTP EgressMode = "HTTP"
	// EgressTLSPassthrough passes TLS through unchanged.
	EgressTLSPassthrough EgressMode = "TLSPassthrough"
)

// StartResult is the outcome of a Start that returned no error.
type StartResult struct {
	// Ready is true once the actor runs and its executor answers, or, for a
	// Start with Prepare, once the actor exists.
	Ready bool
	// Message says what a not-ready actor waits for, for the node message.
	Message string
}

// RevertRequest reverts an actor to its checkpoint.
type RevertRequest struct {
	Actor ActorRef
	// Generation is the generation Checkpoint returned. The actor's durable
	// snapshot must still be that generation, and stored.
	Generation int64
}

// State is an actor's lifecycle state.
type State string

const (
	StateCreating   State = "Creating"
	StateResuming   State = "Resuming"
	StateRunning    State = "Running"
	StateSuspending State = "Suspending"
	StateSuspended  State = "Suspended"
	StateReverting  State = "Reverting"
	StateCrashed    State = "Crashed"
)

// Status is an actor's state as the runtime reports it.
type Status struct {
	State State
	// Reason says why the actor crashed.
	Reason string
}

// AgentInfo is what argo-agent needs to serve a namespace's actors.
type AgentInfo struct {
	// Scope is the runtime's isolation scope the namespace is mapped to: an
	// atespace on Agent Substrate. New actors are recorded with it.
	Scope string
	// IssuerURL identifies the issuer of the actors' JWTs.
	IssuerURL string
	// IssuerTrustBundleSignerName names the ClusterTrustBundle signer that
	// holds the issuer's CA.
	IssuerTrustBundleSignerName string
	// IssuerTrustBundleLabels select, by label, the signer's
	// ClusterTrustBundles that are in use.
	IssuerTrustBundleLabels map[string]string
	// AudiencePrefix, followed by the workflow UID, is the JWT audience
	// argo-agent accepts.
	AudiencePrefix string
	// ClusterDomain is the cluster's DNS domain, which actors reach argo-agent
	// under (see AgentHost).
	ClusterDomain string
}

// AgentPort is the port argo-agent listens on for actors.
const AgentPort int32 = 8080

// AgentService is the headless Service, in each namespace that runs actor
// steps, that names the argo-agent pods serving actors.
const AgentService = "argo-agents"

// AgentHost returns the DNS name actors reach the argo-agent pod of
// hostname agent in namespace under: the pod's name under the headless
// Service AgentService.
func AgentHost(agent, namespace, clusterDomain string) string {
	return agent + "." + AgentService + "." + namespace + ".svc." + clusterDomain
}

// ReadyzPath is served by the actor's executor (argoexec actor): 200 OK once
// it takes tasks. It is the actor's wake-up probe.
const ReadyzPath = "/readyz"

// AgentKeyPlaceholder marks, in the argo-agent URL the executor is given, where
// the agent key goes: the actor's name up to its first hyphen. The
// controller names every actor of a workflow <agent key>-<suffix>, and the
// workflow's argo-agent has hostname <agent key> (AgentHost).
const AgentKeyPlaceholder = "{agentKey}"

var (
	// ErrNotFound means the actor does not exist.
	ErrNotFound = errors.New("actor not found")
	// ErrSourceUnusable means a fork's source actor or tag is missing or
	// crashed.
	ErrSourceUnusable = errors.New("fork source cannot be used")
	// ErrCrashed means the actor crashed. Revert or Delete it.
	ErrCrashed = errors.New("actor crashed")
	// ErrGenerationMismatch means the actor's durable snapshot is not the
	// checkpoint Revert was asked to restore, or is not yet stored. Revert
	// returns it as a *GenerationMismatchError.
	ErrGenerationMismatch = errors.New("actor snapshot is not the checkpoint")
	// ErrScopeNotFound means the namespace is not mapped, or its scope
	// does not exist.
	ErrScopeNotFound = errors.New("no atespace for namespace")
	// ErrScopeChanged means the namespace is no longer mapped to the
	// scope recorded for the actor.
	ErrScopeChanged = errors.New("namespace no longer mapped to the actor's atespace")
	// ErrUnavailable means the runtime could not be reached, or did not
	// answer in time. Errors that wrap it are transient; see Unavailable.
	ErrUnavailable = errors.New("actor runtime unavailable")
)

// TransientError marks an error worth retrying with backoff, such as no worker
// having room for the actor or the runtime being unavailable. It satisfies
// util/errors.IsTransientErr, so the controller requeues the node.
type TransientError struct {
	Err error
}

// Transient wraps err as a TransientError. It returns nil for nil.
func Transient(err error) error {
	if err == nil {
		return nil
	}
	return &TransientError{Err: err}
}

func (e *TransientError) Error() string { return e.Err.Error() }

func (e *TransientError) Unwrap() error { return e.Err }

// Is makes errors.Is(err, util/errors.NewErrTransient("")) hold.
func (e *TransientError) Is(target error) bool {
	return errors.Is(errorsutil.NewErrTransient(""), target)
}

// IsTransient reports whether err, or an error it wraps, is a TransientError.
func IsTransient(err error) bool {
	_, ok := errors.AsType[*TransientError](err)
	return ok
}

// Unavailable wraps err, from a call the runtime could not be reached for or
// did not answer in time, as a TransientError that also satisfies
// errors.Is(err, ErrUnavailable), with err's message. It returns nil for nil.
// The controller stops calling a runtime for a while after such an error.
func Unavailable(err error) error {
	if err == nil {
		return nil
	}
	return Transient(&unavailableError{err: err})
}

// IsUnavailable reports whether err, or an error it wraps, came from
// Unavailable.
func IsUnavailable(err error) bool {
	return errors.Is(err, ErrUnavailable)
}

type unavailableError struct {
	err error
}

func (e *unavailableError) Error() string { return e.err.Error() }

func (e *unavailableError) Unwrap() error { return e.err }

func (e *unavailableError) Is(target error) bool { return target == ErrUnavailable }

// GenerationMismatchError is ErrGenerationMismatch for the actor whose
// latest snapshot is generation Found, stored or not, where Want was asked
// for.
type GenerationMismatchError struct {
	Actor  ActorRef
	Found  int64
	Stored bool
	Want   int64
}

func (e *GenerationMismatchError) Error() string {
	return fmt.Sprintf("actor %s: latest snapshot is generation %d (stored: %t), want %d: %v", e.Actor, e.Found, e.Stored, e.Want, ErrGenerationMismatch)
}

// Is makes errors.Is(err, ErrGenerationMismatch) true.
func (e *GenerationMismatchError) Is(target error) bool { return target == ErrGenerationMismatch }
