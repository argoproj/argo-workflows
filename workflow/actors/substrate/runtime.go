// Package substrate provides actors from Agent Substrate: an actors.Runtime
// over Substrate's control API.
//
// Each actor is a Substrate actor in the atespace actors.substrate.atespaces
// maps the workflow's namespace to, by default the namespace's own name,
// created from an actor template the driver derives from the image, the size
// and the namespace's settings, and named by their hash, so actors that can
// share a template do. Every snapshot keeps memory, processes and files.
//
// The workflow controller makes its actor runtime with New when
// `actors.substrate` is set.
package substrate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/ateapi"
)

// AudiencePrefix is the audience of the actor JWTs argo-agent accepts,
// followed by the workflow UID.
const AudiencePrefix = "argo-agent:"

// Runtime is an actors.Runtime backed by Agent Substrate. It is safe for
// concurrent use.
type Runtime struct {
	client    ateapi.ControlClient
	conn      *grpc.ClientConn
	cfg       config.ActorsConfig
	substrate config.SubstrateConfig

	mu sync.Mutex
	// templates maps actor template references to what the driver knows of
	// them. A template never changes once created, but may be deleted
	// outside Argo: an entry is dropped when Agent Substrate no longer finds
	// its template.
	templates map[objectRef]templateInfo
}

type objectRef struct{ atespace, name string }

func (r objectRef) proto() *ateapi.ObjectRef {
	return &ateapi.ObjectRef{Atespace: r.atespace, Name: r.name}
}

func (r objectRef) String() string { return r.atespace + "/" + r.name }

type templateInfo struct {
	// ready is true once the template's golden snapshot is built.
	ready bool
}

var _ actors.Runtime = &Runtime{}

// New returns a Runtime for cfg, connecting to the control API it names. The
// connection is made on the first call. Close it when done.
func New(cfg *config.ActorsConfig) (*Runtime, error) {
	if err := validate(cfg); err != nil {
		return nil, err
	}
	conn, err := dial(cfg.Substrate)
	if err != nil {
		return nil, err
	}
	r := newRuntime(cfg, conn)
	r.conn = conn
	return r, nil
}

// NewForConn returns a Runtime for cfg that calls the control API over conn,
// which the caller owns. Tests use it with a fake control API.
func NewForConn(cfg *config.ActorsConfig, conn grpc.ClientConnInterface) (*Runtime, error) {
	if err := validate(cfg); err != nil {
		return nil, err
	}
	return newRuntime(cfg, conn), nil
}

func validate(cfg *config.ActorsConfig) error {
	if cfg == nil {
		return errors.New("actors is not configured")
	}
	return cfg.Validate()
}

// newRuntime returns a Runtime that calls the control API over conn, each
// call bounded by actors.substrate.callTimeout.
func newRuntime(cfg *config.ActorsConfig, conn grpc.ClientConnInterface) *Runtime {
	return &Runtime{
		client:    ateapi.NewControlClient(timeoutConn{conn: conn, timeout: cfg.Substrate.GetCallTimeout()}),
		cfg:       *cfg,
		substrate: *cfg.Substrate,
		templates: map[objectRef]templateInfo{},
	}
}

// Close closes the connection New opened.
func (r *Runtime) Close() error {
	if r.conn == nil {
		return nil
	}
	return r.conn.Close()
}

// atespace returns the atespace namespace is mapped to.
func (r *Runtime) atespace(namespace string) (string, error) {
	atespace, err := r.substrate.AtespaceFor(namespace)
	if errors.Is(err, config.ErrNamespaceNotMapped) {
		return "", fmt.Errorf("%w: %w", err, actors.ErrScopeNotFound)
	}
	return atespace, err
}

// ref returns the Substrate reference of an actor: in its recorded atespace,
// which must still be the one its namespace is mapped to.
func (r *Runtime) ref(actor actors.ActorRef) (objectRef, error) {
	atespace, err := r.atespace(actor.Namespace)
	if err != nil {
		return objectRef{}, err
	}
	if actor.Scope != "" && actor.Scope != atespace {
		return objectRef{}, fmt.Errorf("actor %s was recorded in atespace %q, but namespace %q is now mapped to %q: %w", actor.Name, actor.Scope, actor.Namespace, atespace, actors.ErrScopeChanged)
	}
	return objectRef{atespace, actor.Name}, nil
}

// atespaceMissing returns the error for a create call that Substrate refused
// because the atespace of ref does not exist.
func atespaceMissing(ref objectRef, err error) error {
	return fmt.Errorf("atespace %q does not exist: %w: %w", ref.atespace, actors.ErrScopeNotFound, err)
}

// getActor returns the actor, or ErrNotFound if it does not exist or is
// being deleted.
func (r *Runtime) getActor(ctx context.Context, ref objectRef) (*ateapi.Actor, error) {
	a, err := r.client.GetActor(ctx, &ateapi.GetActorRequest{Actor: ref.proto()})
	if isCode(err, codes.NotFound) {
		return nil, fmt.Errorf("actor %s: %w", ref, actors.ErrNotFound)
	}
	if err != nil {
		return nil, classify(fmt.Errorf("get actor %s: %w", ref, err))
	}
	if a.GetStatus().GetState() == ateapi.ActorState_ACTOR_STATE_DELETING {
		return nil, fmt.Errorf("actor %s is being deleted: %w", ref, actors.ErrNotFound)
	}
	return a, nil
}

// Start implements actors.Runtime.
func (r *Runtime) Start(ctx context.Context, req actors.StartRequest) (actors.StartResult, error) {
	if req.Image != "" && req.ForkFrom != "" {
		return actors.StartResult{}, errors.New("at most one of Image and ForkFrom may be set")
	}
	if req.Image != "" {
		if err := config.CheckImageDigest(req.Image); err != nil {
			return actors.StartResult{}, err
		}
	}
	ref, err := r.ref(req.Actor)
	if err != nil {
		return actors.StartResult{}, err
	}
	a, err := r.getActor(ctx, ref)
	switch {
	case errors.Is(err, actors.ErrNotFound) && !req.RequireExisting && (req.Image != "" || req.ForkFrom != ""):
		var res actors.StartResult
		a, res, err = r.create(ctx, ref, req)
		if a == nil || err != nil {
			return res, err
		}
	case err != nil:
		return actors.StartResult{}, err
	}
	if req.Prepare {
		return actors.StartResult{Ready: true}, nil
	}
	return r.run(ctx, req.Actor.Namespace, ref, a, req.Egress)
}

// create creates the actor, or returns a nil actor and a not-ready result
// while what it is created from is not yet usable.
func (r *Runtime) create(ctx context.Context, ref objectRef, req actors.StartRequest) (*ateapi.Actor, actors.StartResult, error) {
	actor := &ateapi.Actor{Metadata: &ateapi.ResourceMetadata{Atespace: ref.atespace, Name: ref.name}}
	switch {
	case req.Image != "":
		template, res, err := r.ensureTemplate(ctx, ref.atespace, req)
		if template == "" || err != nil {
			return nil, res, err
		}
		actor.ActorTemplate = objectRef{ref.atespace, template}.proto()
	default:
		template, tag, res, err := r.ensureForkTag(ctx, objectRef{ref.atespace, req.ForkFrom}, forkTagName(ref.name))
		if tag == "" || err != nil {
			return nil, res, err
		}
		actor.ActorTemplate = template
		actor.SourceTag = objectRef{ref.atespace, tag}.proto()
	}
	created, err := r.client.CreateActor(ctx, &ateapi.CreateActorRequest{Actor: actor})
	if isCode(err, codes.AlreadyExists) {
		created, err = r.getActor(ctx, ref)
		return created, actors.StartResult{}, err
	}
	missing := isCode(err, codes.FailedPrecondition) || isCode(err, codes.NotFound)
	if missing && actor.SourceTag != nil {
		// The tag is missing, being deleted or not from the template, or
		// the source's template is gone.
		return nil, actors.StartResult{}, fmt.Errorf("create actor %s from tag %s: %w: %w", ref, actor.GetSourceTag().GetName(), actors.ErrSourceUnusable, err)
	}
	if missing {
		// Agent Substrate answers FailedPrecondition "actor template not
		// found" when the template was deleted since ensureTemplate saw it
		// or cached it as ready. The next try looks the template up again,
		// and creates it, or finds the atespace missing.
		r.forget(objectRef{ref.atespace, actor.GetActorTemplate().GetName()})
		return nil, actors.StartResult{}, actors.Transient(fmt.Errorf("create actor %s: %w; looking its actor template up again", ref, err))
	}
	if err != nil {
		return nil, actors.StartResult{}, classify(fmt.Errorf("create actor %s: %w", ref, err))
	}
	return created, actors.StartResult{}, nil
}

// ensureTemplate makes sure the actor template for req exists and has its
// golden snapshot, and returns its name. It returns an empty name and a
// not-ready result while Substrate builds the golden snapshot.
func (r *Runtime) ensureTemplate(ctx context.Context, atespace string, req actors.StartRequest) (string, actors.StartResult, error) {
	want, err := r.templateFor(req.Actor.Namespace, req.Image, req.Resources, req.Pool)
	if err != nil {
		return "", actors.StartResult{}, err
	}
	want.Metadata.Atespace = atespace
	ref := objectRef{atespace, want.GetMetadata().GetName()}
	r.mu.Lock()
	info := r.templates[ref]
	r.mu.Unlock()
	if info.ready {
		return ref.name, actors.StartResult{}, nil
	}
	t, err := r.client.GetActorTemplate(ctx, &ateapi.GetActorTemplateRequest{ActorTemplate: ref.proto()})
	if isCode(err, codes.NotFound) {
		t, err = r.client.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: want})
		if isCode(err, codes.AlreadyExists) {
			t, err = r.client.GetActorTemplate(ctx, &ateapi.GetActorTemplateRequest{ActorTemplate: ref.proto()})
		}
		if isCode(err, codes.NotFound) || isCode(err, codes.FailedPrecondition) {
			// Substrate answers FailedPrecondition, "Atespace ... not
			// found".
			return "", actors.StartResult{}, atespaceMissing(ref, err)
		}
	}
	if err != nil {
		return "", actors.StartResult{}, classify(fmt.Errorf("ensure actor template %s: %w", ref, err))
	}
	r.remember(ref, t)
	golden := t.GetStatus().GetGoldenSnapshotStatus()
	if msg := golden.GetErrorMessage(); msg != "" {
		// A failed golden snapshot is terminal. The template is deleted, so
		// only this step fails and the next one creates it again.
		if _, err := r.client.DeleteActorTemplate(ctx, &ateapi.DeleteActorTemplateRequest{ActorTemplate: ref.proto()}); err != nil && !isCode(err, codes.NotFound) {
			return "", actors.StartResult{}, classify(fmt.Errorf("delete actor template %s, whose first snapshot failed: %w", ref, err))
		}
		r.forget(ref)
		return "", actors.StartResult{}, fmt.Errorf("actor template %s cannot be used: its first snapshot failed: %s; it is deleted, so a later step creates it again", ref, msg)
	}
	if golden.GetGoldenTag() == nil {
		return "", actors.StartResult{Message: "waiting for the actor template's first snapshot"}, nil
	}
	return ref.name, actors.StartResult{}, nil
}

// forget drops what the driver knows of an actor template, so the next
// actor created from it looks it up again.
func (r *Runtime) forget(ref objectRef) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.templates, ref)
}

// remember caches what an actor template is.
func (r *Runtime) remember(ref objectRef, t *ateapi.ActorTemplate) {
	info := templateInfo{ready: t.GetStatus().GetGoldenSnapshotStatus().GetGoldenTag() != nil}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.templates[ref] = info
}

// ensureForkTag makes sure the tag a fork of source is created from exists
// and is stored, and returns it and the source's template. It returns an
// empty tag and a not-ready result while the source runs.
func (r *Runtime) ensureForkTag(ctx context.Context, source objectRef, tagName string) (*ateapi.ObjectRef, string, actors.StartResult, error) {
	src, err := r.getActor(ctx, source)
	if errors.Is(err, actors.ErrNotFound) {
		return nil, "", actors.StartResult{}, fmt.Errorf("fork source %s: %w: %w", source, actors.ErrSourceUnusable, err)
	}
	if err != nil {
		return nil, "", actors.StartResult{}, err
	}
	switch src.GetStatus().GetState() {
	case ateapi.ActorState_ACTOR_STATE_CRASHED:
		return nil, "", actors.StartResult{}, fmt.Errorf("fork source %s crashed: %w", source, actors.ErrSourceUnusable)
	case ateapi.ActorState_ACTOR_STATE_SUSPENDED:
	default:
		return nil, "", actors.StartResult{Message: fmt.Sprintf("waiting for actor %q to be suspended before forking", source.name)}, nil
	}
	tagRef := objectRef{source.atespace, tagName}
	tag, err := r.client.GetTag(ctx, &ateapi.GetTagRequest{Tag: tagRef.proto()})
	if isCode(err, codes.NotFound) {
		tag, err = r.client.CreateTag(ctx, &ateapi.CreateTagRequest{Tag: &ateapi.Tag{
			Metadata:    &ateapi.ResourceMetadata{Atespace: tagRef.atespace, Name: tagRef.name},
			Scope:       ateapi.TagScope_TAG_SCOPE_ATESPACE,
			SourceActor: source.proto(),
		}})
		if isCode(err, codes.FailedPrecondition) {
			// The source is not suspended or holds no snapshot.
			return nil, "", actors.StartResult{}, fmt.Errorf("tag fork source %s: %w: %w", source, actors.ErrSourceUnusable, err)
		}
	}
	if err != nil {
		return nil, "", actors.StartResult{}, classify(fmt.Errorf("ensure fork tag %s: %w", tagRef, err))
	}
	if got := tag.GetSourceActor().GetName(); got != source.name {
		return nil, "", actors.StartResult{}, fmt.Errorf("fork tag %s was taken from actor %q, not %q", tagRef, got, source.name)
	}
	if tag.GetStatus().GetSnapshot().GetDurableSnapshot().GetState() != ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED {
		// CreateTag is synchronous, so an incomplete tag is one whose
		// creation failed or timed out. Substrate's way to retry is to
		// delete the tag and create it again.
		if err := r.deleteTag(ctx, tagRef); err != nil {
			return nil, "", actors.StartResult{}, err
		}
		return nil, "", actors.StartResult{Message: fmt.Sprintf("retrying the snapshot of actor %q for the fork", source.name)}, nil
	}
	return src.GetActorTemplate(), tagRef.name, actors.StartResult{}, nil
}

// run moves an existing actor towards running.
func (r *Runtime) run(ctx context.Context, namespace string, ref objectRef, a *ateapi.Actor, egress []actors.EgressRule) (actors.StartResult, error) {
	var res actors.StartResult
	switch state := a.GetStatus().GetState(); state {
	case ateapi.ActorState_ACTOR_STATE_RUNNING:
		res.Ready = true
		return res, nil
	case ateapi.ActorState_ACTOR_STATE_CRASHED:
		return res, fmt.Errorf("actor %s: %s: %w", ref, a.GetStatus().GetCrash().GetMessage(), actors.ErrCrashed)
	case ateapi.ActorState_ACTOR_STATE_SUSPENDED:
		// Written before the first resume and never changed, so a shared
		// actor's egress is fixed when it first runs.
		if err := r.ensureEgressPolicy(ctx, namespace, ref, egress); err != nil {
			return res, err
		}
	case ateapi.ActorState_ACTOR_STATE_RESUMING:
		// ResumeActor carries on with the resume in progress.
	default:
		res.Message = fmt.Sprintf("waiting for the actor to finish %s", stateVerb(state))
		return res, nil
	}
	resp, err := r.client.ResumeActor(ctx, &ateapi.ResumeActorRequest{
		Actor:   ref.proto(),
		Options: &ateapi.ResumeActorRequest_Options{Uid: a.GetMetadata().GetUid(), Version: a.GetMetadata().GetVersion()},
	})
	if err != nil {
		if isCode(err, codes.FailedPrecondition) {
			if now, getErr := r.getActor(ctx, ref); getErr == nil && now.GetStatus().GetState() == ateapi.ActorState_ACTOR_STATE_SUSPENDED {
				return res, r.unplaceable(ctx, ref, now, err)
			}
		}
		return res, r.explain(ctx, ref, fmt.Errorf("resume actor %s: %w", ref, err))
	}
	if resp.GetActor().GetStatus().GetState() != ateapi.ActorState_ACTOR_STATE_RUNNING {
		res.Message = "waiting for the actor to resume"
		return res, nil
	}
	res.Ready = true
	return res, nil
}

// unplaceable returns the error for an actor that Agent Substrate refused to
// resume with FailedPrecondition and left suspended, as when it is larger
// than every worker its worker selector picks. The error is not transient,
// and names the actor's size and worker selector, from its actor template.
func (r *Runtime) unplaceable(ctx context.Context, ref objectRef, a *ateapi.Actor, refusal error) error {
	reason := status.Convert(refusal).Message()
	t, err := r.client.GetActorTemplate(ctx, &ateapi.GetActorTemplateRequest{ActorTemplate: a.GetActorTemplate()})
	if err != nil {
		return fmt.Errorf("actor %s cannot be resumed: %s", ref, reason)
	}
	limits := t.GetResources().GetLimits()
	cpu := resource.NewMilliQuantity(limits.GetCpuMillicores(), resource.DecimalSI)
	memory := resource.NewQuantity(limits.GetMemoryBytes(), resource.BinarySI)
	workers := "any worker"
	if selector := t.GetWorkerSelector().GetMatchLabels(); len(selector) > 0 {
		workers = "workers labelled " + labels.Set(selector).String()
	}
	return fmt.Errorf("actor %s, of %s CPU and %s memory, cannot be resumed on %s: %s", ref, cpu, memory, workers, reason)
}

func stateVerb(state ateapi.ActorState) string {
	switch state {
	case ateapi.ActorState_ACTOR_STATE_SUSPENDING:
		return "suspending"
	case ateapi.ActorState_ACTOR_STATE_REVERTING:
		return "reverting"
	default:
		return state.String()
	}
}

// explain turns a failed call on an actor into the sentinel the actor's
// state calls for: ErrNotFound for a missing actor, ErrCrashed for a crashed
// one, and a transient error for one another call is changing.
func (r *Runtime) explain(ctx context.Context, ref objectRef, err error) error {
	switch {
	case isCode(err, codes.NotFound):
		return fmt.Errorf("%w: %w", actors.ErrNotFound, err)
	case !isCode(err, codes.FailedPrecondition):
		return classify(err)
	}
	a, getErr := r.getActor(ctx, ref)
	if getErr != nil {
		return getErr
	}
	switch a.GetStatus().GetState() {
	case ateapi.ActorState_ACTOR_STATE_CRASHED:
		return fmt.Errorf("actor %s: %s: %w", ref, a.GetStatus().GetCrash().GetMessage(), actors.ErrCrashed)
	case ateapi.ActorState_ACTOR_STATE_RESUMING, ateapi.ActorState_ACTOR_STATE_SUSPENDING, ateapi.ActorState_ACTOR_STATE_REVERTING:
		return actors.Transient(err)
	}
	return err
}

// ensureEgressPolicy writes the actor's egress policy unless it has one: the
// rules Start asks for, and the admin's rules for the workflow's namespace.
func (r *Runtime) ensureEgressPolicy(ctx context.Context, namespace string, ref objectRef, egress []actors.EgressRule) error {
	_, err := r.client.GetActorEgressPolicy(ctx, &ateapi.GetActorEgressPolicyRequest{Actor: ref.proto(), Name: egressPolicyName})
	if err == nil {
		return nil
	}
	if !isCode(err, codes.NotFound) {
		return classify(fmt.Errorf("get egress policy of actor %s: %w", ref, err))
	}
	rules, err := egressRules(egress, &r.substrate, namespace)
	if err != nil {
		return fmt.Errorf("egress policy of actor %s: %w", ref, err)
	}
	_, err = r.client.CreateActorEgressPolicy(ctx, &ateapi.CreateActorEgressPolicyRequest{
		Actor: ref.proto(),
		EgressPolicy: &ateapi.EgressPolicy{
			Metadata: &ateapi.ResourceMetadata{Atespace: ref.atespace, Name: egressPolicyName},
			Rules:    rules,
		},
	})
	if err != nil && !isCode(err, codes.AlreadyExists) {
		return r.explain(ctx, ref, fmt.Errorf("create egress policy of actor %s: %w", ref, err))
	}
	return nil
}

// Suspend implements actors.Runtime. It suspends with synchronous
// durability: the call returns once the snapshot is stored, so a later
// checkpoint or fork of the idle actor finds it stored.
//
// It reads the actor first and suspends it only if it still has the uid and
// version read, so an actor deleted and created again under the same name,
// or changed by another call, is not suspended: Agent Substrate answers
// Aborted, which is retried.
func (r *Runtime) Suspend(ctx context.Context, actor actors.ActorRef) error {
	_, err := r.suspend(ctx, actor)
	return err
}

func (r *Runtime) suspend(ctx context.Context, actor actors.ActorRef) (*ateapi.Actor, error) {
	ref, err := r.ref(actor)
	if err != nil {
		return nil, err
	}
	a, err := r.getActor(ctx, ref)
	if err != nil {
		return nil, err
	}
	resp, err := r.client.SuspendActor(ctx, &ateapi.SuspendActorRequest{Actor: ref.proto(), Options: &ateapi.SuspendOptions{
		Mode:    ateapi.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS,
		Uid:     a.GetMetadata().GetUid(),
		Version: a.GetMetadata().GetVersion(),
	}})
	if err != nil {
		return nil, r.explain(ctx, ref, fmt.Errorf("suspend actor %s: %w", ref, err))
	}
	return resp.GetActor(), nil
}

// Checkpoint implements actors.Runtime. It suspends a running actor as
// Suspend does. Substrate returns an actor that is already suspended as it
// is, so one suspended asynchronously outside Argo may hold a snapshot that is
// not stored yet: Checkpoint then reports it unstored, and a later call finds
// it stored once atelet has uploaded it.
func (r *Runtime) Checkpoint(ctx context.Context, actor actors.ActorRef) (int64, bool, error) {
	a, err := r.suspend(ctx, actor)
	if err != nil {
		return 0, false, err
	}
	snap := latestSnapshot(a)
	if snap == nil {
		return 0, false, fmt.Errorf("actor %s holds no snapshot to checkpoint", actor)
	}
	return int64(snap.GetGeneration()), stored(snap), nil
}

// Revert implements actors.Runtime. Substrate reverts to the actor's latest
// stored snapshot and takes no generation, so Revert first checks that the
// latest snapshot is the checkpoint and is stored, and reverts only if the
// actor still has the uid and version it checked: if another call changed it
// in between, Agent Substrate answers Aborted, and the retry checks again.
func (r *Runtime) Revert(ctx context.Context, req actors.RevertRequest) error {
	ref, err := r.ref(req.Actor)
	if err != nil {
		return err
	}
	a, err := r.getActor(ctx, ref)
	if err != nil {
		return err
	}
	switch a.GetStatus().GetState() {
	case ateapi.ActorState_ACTOR_STATE_REVERTING:
		// An earlier Revert, which passed the check below, was interrupted:
		// a repeated RevertActor finishes it, as every step of it can be
		// repeated.
	default:
		snap := latestSnapshot(a)
		if snap == nil || int64(snap.GetGeneration()) != req.Generation || !stored(snap) {
			return &actors.GenerationMismatchError{Actor: req.Actor, Found: int64(snap.GetGeneration()), Stored: stored(snap), Want: req.Generation}
		}
		if a.GetStatus().GetState() == ateapi.ActorState_ACTOR_STATE_SUSPENDED {
			// Suspended at its stored checkpoint: there is nothing to undo.
			return nil
		}
	}
	_, err = r.client.RevertActor(ctx, &ateapi.RevertActorRequest{
		Actor:   ref.proto(),
		Options: &ateapi.RevertActorRequest_Options{Uid: a.GetMetadata().GetUid(), Version: a.GetMetadata().GetVersion()},
	})
	if err != nil {
		return r.explain(ctx, ref, fmt.Errorf("revert actor %s: %w", ref, err))
	}
	return nil
}

// Delete implements actors.Runtime. It deletes the actor before its fork tag:
// an actor whose tag is deleted before its first suspend cannot be resumed.
func (r *Runtime) Delete(ctx context.Context, actor actors.ActorRef) error {
	ref, err := r.ref(actor)
	if err != nil {
		return err
	}
	a, err := r.getActor(ctx, ref)
	if errors.Is(err, actors.ErrNotFound) {
		// An earlier Delete may have removed the actor but not the tag it
		// was forked from, which is named after the actor.
		return r.deleteTag(ctx, objectRef{ref.atespace, forkTagName(ref.name)})
	}
	if err != nil {
		return err
	}
	_, err = r.client.DeleteActor(ctx, &ateapi.DeleteActorRequest{Actor: ref.proto()})
	if err != nil && !isCode(err, codes.NotFound) {
		return classify(fmt.Errorf("delete actor %s: %w", ref, err))
	}
	if a.GetSourceTag() == nil {
		return nil
	}
	return r.deleteTag(ctx, objectRef{ref.atespace, a.GetSourceTag().GetName()})
}

func (r *Runtime) deleteTag(ctx context.Context, tag objectRef) error {
	_, err := r.client.DeleteTag(ctx, &ateapi.DeleteTagRequest{Tag: tag.proto()})
	if err != nil && !isCode(err, codes.NotFound) {
		return classify(fmt.Errorf("delete fork tag %s: %w", tag, err))
	}
	return nil
}

// Status implements actors.Runtime.
func (r *Runtime) Status(ctx context.Context, actor actors.ActorRef) (actors.Status, error) {
	ref, err := r.ref(actor)
	if err != nil {
		return actors.Status{}, err
	}
	a, err := r.getActor(ctx, ref)
	if err != nil {
		return actors.Status{}, err
	}
	s := actors.Status{
		State:  states[a.GetStatus().GetState()],
		Reason: a.GetStatus().GetCrash().GetMessage(),
	}
	if s.State == "" {
		return actors.Status{}, fmt.Errorf("actor %s is in unknown state %s", ref, a.GetStatus().GetState())
	}
	return s, nil
}

var states = map[ateapi.ActorState]actors.State{
	ateapi.ActorState_ACTOR_STATE_RESUMING:   actors.StateResuming,
	ateapi.ActorState_ACTOR_STATE_RUNNING:    actors.StateRunning,
	ateapi.ActorState_ACTOR_STATE_SUSPENDING: actors.StateSuspending,
	ateapi.ActorState_ACTOR_STATE_SUSPENDED:  actors.StateSuspended,
	ateapi.ActorState_ACTOR_STATE_CRASHED:    actors.StateCrashed,
	ateapi.ActorState_ACTOR_STATE_REVERTING:  actors.StateReverting,
}

// latestSnapshot returns the actor's newest snapshot: the one it resumes from
// and, once stored, reverts to.
func latestSnapshot(a *ateapi.Actor) *ateapi.Snapshot {
	snaps := a.GetStatus().GetSnapshots()
	if len(snaps) == 0 {
		return nil
	}
	return slices.MaxFunc(snaps, func(x, y *ateapi.Snapshot) int { return cmp.Compare(x.GetGeneration(), y.GetGeneration()) })
}

func stored(s *ateapi.Snapshot) bool {
	return s.GetDurableSnapshot().GetState() == ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED
}

// trustBundleLabel, set to trustBundleLive, is on the ClusterTrustBundles of a
// signer that are in use, as Agent Substrate's own pods select them.
const (
	trustBundleLabel = "podcert.ate.dev/canarying"
	trustBundleLive  = "live"
)

// Agent implements actors.Runtime.
func (r *Runtime) Agent(_ context.Context, namespace string) (actors.AgentInfo, error) {
	atespace, err := r.atespace(namespace)
	if err != nil {
		return actors.AgentInfo{}, err
	}
	return actors.AgentInfo{
		Scope:                       atespace,
		IssuerURL:                   r.substrate.Issuer.URL,
		IssuerTrustBundleSignerName: r.substrate.Issuer.TrustBundle.SignerName,
		IssuerTrustBundleLabels:     map[string]string{trustBundleLabel: trustBundleLive},
		AudiencePrefix:              AudiencePrefix,
		ClusterDomain:               r.substrate.GetClusterDomain(),
	}, nil
}
