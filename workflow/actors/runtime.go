package actors

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"

	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
)

// Runtime makes actors exist, suspends, checkpoints, reverts and deletes them,
// and reports their state. It is the only way the workflow controller reaches
// actors, and everything specific to the runtime that backs them stays behind
// it. Package substrate implements it over Agent Substrate; package fake is
// an in-memory implementation for tests.
//
// Every call names the actor's Kubernetes namespace and its name. The
// controller chooses actor names and records them before it calls Start, so
// every call is keyed by name and can be repeated. Create-or-reuse by key is
// the controller's job: it maps keys to names, and leaves Image and ForkFrom
// empty when an actor must not be created.
//
// The errors a caller can act on wrap the sentinels below or are a
// *GenerationMismatchError, and IsTransient reports the ones worth retrying
// with backoff.
type Runtime interface {
	// Start makes the actor exist and run: it creates it from an image, forks
	// it from another actor, or resumes it. It is repeatable; call it until
	// StartResult.Ready.
	Start(ctx context.Context, req StartRequest) (StartResult, error)
	// Suspend snapshots a running actor, stores the snapshot and frees the
	// resources it ran on. Suspending a suspended actor does nothing.
	Suspend(ctx context.Context, ref ActorRef) error
	// Checkpoint suspends the actor, as Suspend does, and returns the
	// generation of its latest snapshot, which is at least 1, and whether that
	// snapshot is stored yet. An actor suspended outside Argo may hold a
	// snapshot that is still being stored: call it again until stored is
	// true. Revert later restores that snapshot. Checkpointing an actor that
	// is suspended and stored costs nothing.
	Checkpoint(ctx context.Context, ref ActorRef) (generation int64, stored bool, err error)
	// Revert discards everything a running, crashed or suspended actor did
	// since its latest stored snapshot and leaves it suspended at that
	// snapshot. It first checks that the latest snapshot is the given
	// generation and is stored, and returns a *GenerationMismatchError
	// otherwise, except for an actor an earlier Revert was interrupted on,
	// which passed the check: it only finishes that one. Reverting a running
	// actor also stops it.
	Revert(ctx context.Context, req RevertRequest) error
	// Delete removes the actor, and anything the runtime made to create it as
	// a fork. Repeat it after an error: the actor may be partly deleted.
	// Deleting a missing actor is not an error.
	Delete(ctx context.Context, ref ActorRef) error
	// Status reports the actor's state, for crash polling.
	Status(ctx context.Context, ref ActorRef) (Status, error)
	// Agent returns what the argo-agent of the workflow workflowUID needs to
	// check the tokens of the workflow's actors. It makes no call.
	Agent(workflowUID types.UID) AgentSetup
}

// ActorRef names one actor.
type ActorRef struct {
	// Namespace is the workflow's Kubernetes namespace.
	Namespace string
	// Name is the actor's runtime name, chosen by the controller.
	Name string
}

func (r ActorRef) String() string { return r.Namespace + "/" + r.Name }

// StartRequest says how to make an actor exist. At most one of Image and
// ForkFrom is set. With neither, the actor is only resumed, and Start returns
// ErrNotFound if it does not exist.
type StartRequest struct {
	Actor ActorRef
	// Image creates the actor from this image, pinned by digest, if it does not
	// exist. An existing actor is not checked against it.
	Image string
	// Resources sizes an actor created from Image. Zero values take the
	// default size, config.DefaultActorSize.
	Resources Resources
	// ForkFrom creates the actor, if it does not exist, as a copy of this
	// actor in the same namespace, as that actor was when last suspended. The
	// source must be suspended: Start returns not ready while it runs, and
	// ErrSourceUnusable if it is missing or crashed.
	ForkFrom string
	// Network is what the actor may reach. It is applied before the actor
	// first runs and never changed afterwards, so a shared actor keeps the
	// network of the step that first ran it.
	Network Network
}

// Resources is an actor's size.
type Resources struct {
	CPU    resource.Quantity
	Memory resource.Quantity
}

// Network is what an actor may reach, besides what the runtime's own
// configuration allows every actor. Everything else is denied.
type Network struct {
	// Agent is the workflow's argo-agent. Every request the actor sends it
	// carries, in its Authorization header, a token the runtime issues that
	// names the actor, for the audience AgentAudience.
	Agent Endpoint
	// AgentAudience is the audience of the tokens sent to Agent:
	// AgentSetup.Audience of the workflow, so a token for one workflow's
	// argo-agent is refused by another's.
	AgentAudience string
	// Stores are the artifact stores the actor reaches directly with signed
	// URLs: over TLS that the runtime passes through untouched, or over plain
	// HTTP for a store that is not TLS.
	Stores []Endpoint
}

// Endpoint is a host and port an actor may reach.
type Endpoint struct {
	Host string
	Port int32
	// TLS says the actor connects with TLS, which the runtime must pass
	// through untouched.
	TLS bool
}

// HostPort is the endpoint's host and port, as in a URL.
func (e Endpoint) HostPort() string {
	return net.JoinHostPort(e.Host, strconv.Itoa(int(e.Port)))
}

// StartResult is the outcome of a Start that returned no error.
type StartResult struct {
	// Ready is true once the actor runs and its executor answers.
	Ready bool
	// Message says what a not-ready actor waits for, for the node message.
	Message string
}

// RevertRequest reverts an actor to its checkpoint.
type RevertRequest struct {
	Actor ActorRef
	// Generation is the generation Checkpoint returned. The actor's latest
	// snapshot must still be that generation, and stored.
	Generation int64
}

// State is an actor's lifecycle state.
type State string

const (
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

// AgentSetup is what a workflow's argo-agent needs to check the tokens of
// the workflow's actors, which the runtime issues. Its Args, VolumeMounts and
// Volumes are specific to the runtime: they are added as they are to
// argo-agent's main container and pod, without being interpreted.
type AgentSetup struct {
	// Audience is the audience of the tokens of the workflow's actors, which
	// Network.AgentAudience asks for and argo-agent accepts.
	Audience string
	// ClusterDomain is the cluster's DNS domain, which actors reach argo-agent
	// under (see AgentHost).
	ClusterDomain string
	// Args are arguments of `argoexec agent main`.
	Args []string
	// VolumeMounts are mounts of argo-agent's main container, of Volumes.
	VolumeMounts []corev1.VolumeMount
	// Volumes are volumes of argo-agent's pod. Their names start with
	// "actor-".
	Volumes []corev1.Volume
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
// it takes tasks. The runtime probes it to know the actor is running.
const ReadyzPath = "/readyz"

// GracePeriod is how long a step's processes get between SIGTERM and SIGKILL
// when it is stopped: a pod's default terminationGracePeriodSeconds.
const GracePeriod = 30 * time.Second

// StopSlack is how much longer than GracePeriod a stopped step may take: a
// command that ignores SIGTERM is killed only once the grace period is over,
// and what it left is saved after that.
const StopSlack = 30 * time.Second

// AgentKeyPlaceholder marks, in the argo-agent URL the executor is given, where
// the agent key goes: the actor's name up to its first hyphen. Every actor of
// a workflow is to be named <agent key>-<suffix>, where <agent key> is the
// hostname of the workflow's argo-agent (AgentHost).
const AgentKeyPlaceholder = "{agentKey}"

var (
	// ErrNotFound means the actor does not exist.
	ErrNotFound = errors.New("actor not found")
	// ErrSourceUnusable means a fork's source actor is missing or crashed.
	ErrSourceUnusable = errors.New("fork source cannot be used")
	// ErrCrashed means the actor crashed. Revert or Delete it.
	ErrCrashed = errors.New("actor crashed")
	// ErrNamespaceNotServed means the runtime has nowhere to run the
	// namespace's actors.
	ErrNamespaceNotServed = errors.New("the actor runtime does not serve the namespace")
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
// did not answer in time, as a TransientError that IsUnavailable also
// reports, with err's message. It returns nil for nil.
func Unavailable(err error) error {
	if err == nil {
		return nil
	}
	return Transient(&unavailableError{err: err})
}

// IsUnavailable reports whether err, or an error it wraps, came from
// Unavailable.
func IsUnavailable(err error) bool {
	_, ok := errors.AsType[*unavailableError](err)
	return ok
}

type unavailableError struct {
	err error
}

func (e *unavailableError) Error() string { return e.err.Error() }

func (e *unavailableError) Unwrap() error { return e.err }

// GenerationMismatchError means the actor's latest snapshot, generation
// Found, stored or not, is not the checkpoint Want that Revert was asked to
// restore, or is not yet stored.
type GenerationMismatchError struct {
	Actor  ActorRef
	Found  int64
	Stored bool
	Want   int64
}

func (e *GenerationMismatchError) Error() string {
	return fmt.Sprintf("actor %s: latest snapshot is generation %d (stored: %t), want %d: actor snapshot is not the checkpoint", e.Actor, e.Found, e.Stored, e.Want)
}
