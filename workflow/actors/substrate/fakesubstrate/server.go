// Package fakesubstrate is an in-memory Agent Substrate control API for
// testing the Substrate actor driver.
//
// It keeps actors, actor templates, tags, egress policies and atespaces, and
// moves actors and their snapshots through Substrate's states. It refuses the
// calls the driver can get wrong, with the gRPC codes of Substrate v1.1.0:
// a refusal names the file of Substrate's source (under cmd/ateapi/internal/
// or internal/) that it copies. It implements only the calls the driver
// makes, and has no nodes or workers: a test makes a resume fail for want of
// one with FailNext. Every
// change to an actor bumps its metadata.version, as Substrate's store does,
// so the uid and version guards of SuspendActor, ResumeActor and RevertActor
// work as on Substrate.
package fakesubstrate

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/google/go-containerregistry/pkg/name"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/ateapi"
)

type key struct{ atespace, name string }

// Server is an in-memory Agent Substrate control API. The zero value is not
// usable; call New. It is safe for concurrent use.
type Server struct {
	ateapi.UnimplementedControlServer

	mu        sync.Mutex
	atespaces map[string]bool
	templates map[key]*ateapi.ActorTemplate
	actors    map[key]*ateapi.Actor
	tags      map[key]*ateapi.Tag
	policies  map[key]*ateapi.EgressPolicy
	// golden counts the GetActorTemplate calls left before a template's
	// golden snapshot is built.
	golden      map[key]int
	goldenDelay int
	goldenError string
	token       string
	errs        map[string][]error
	calls       []string
	uids        int
}

// New returns a fake control API with no atespaces, whose actor templates
// have their golden snapshot at once.
func New() *Server {
	return &Server{
		atespaces: map[string]bool{},
		templates: map[key]*ateapi.ActorTemplate{},
		actors:    map[key]*ateapi.Actor{},
		tags:      map[key]*ateapi.Tag{},
		policies:  map[key]*ateapi.EgressPolicy{},
		golden:    map[key]int{},
		errs:      map[string][]error{},
	}
}

// Register serves the fake on r.
func (s *Server) Register(r grpc.ServiceRegistrar) {
	ateapi.RegisterControlServer(r, s)
}

// Interceptor records each call, checks its token and returns injected
// errors. Pass it to grpc.NewServer with grpc.UnaryInterceptor.
func (s *Server) Interceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	method := path.Base(info.FullMethod)
	s.mu.Lock()
	s.calls = append(s.calls, method)
	token := s.token
	var injected error
	if errs := s.errs[method]; len(errs) > 0 {
		injected, s.errs[method] = errs[0], errs[1:]
	}
	s.mu.Unlock()
	if token != "" {
		md, _ := metadata.FromIncomingContext(ctx)
		// cmd/ateapi/internal/apiauthn/apiauthn.go: a bearer token is required.
		if got := md.Get("authorization"); len(got) != 1 || got[0] != "Bearer "+token {
			return nil, status.Error(codes.Unauthenticated, "missing or wrong bearer token")
		}
	}
	if injected != nil {
		return nil, injected
	}
	return handler(ctx, req)
}

// Dial serves the fake over an in-memory connection and returns a client
// connection to it, and a function that stops both.
func (s *Server) Dial(opts ...grpc.DialOption) (*grpc.ClientConn, func(), error) {
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(grpc.UnaryInterceptor(s.Interceptor))
	s.Register(srv)
	go func() { _ = srv.Serve(lis) }()
	opts = append([]grpc.DialOption{
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	}, opts...)
	conn, err := grpc.NewClient("passthrough:///fakesubstrate", opts...)
	if err != nil {
		srv.Stop()
		return nil, nil, err
	}
	return conn, func() { _ = conn.Close(); srv.Stop() }, nil
}

// AddAtespace creates an atespace.
func (s *Server) AddAtespace(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.atespaces[name] = true
}

// SetGoldenDelay makes the golden snapshot of each template created from now
// on ready only after n GetActorTemplate calls, as Substrate builds it in
// the background.
func (s *Server) SetGoldenDelay(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.goldenDelay = n
}

// SetGoldenError makes the golden snapshot of each template created from now
// on fail with message.
func (s *Server) SetGoldenError(message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.goldenError = message
}

// RequireToken makes every call need this bearer token.
func (s *Server) RequireToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = token
}

// FailNext makes the next calls of method (for example "ResumeActor")
// return errs, one per call, before doing anything.
func (s *Server) FailNext(method string, errs ...error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errs[method] = append(s.errs[method], errs...)
}

// Calls returns the methods called so far, in order.
func (s *Server) Calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// Crash crashes the actor, as when its worker dies.
func (s *Server) Crash(atespace, actor, message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.actors[key{atespace, actor}]
	if !ok {
		return fmt.Errorf("actor %s/%s not found", atespace, actor)
	}
	a.Status.State = ateapi.ActorState_ACTOR_STATE_CRASHED
	a.Status.Crash = &ateapi.ActorCrash{Message: message}
	changedActor(a)
	return nil
}

// SetState puts an actor in a state, as a call in progress would.
func (s *Server) SetState(atespace, actor string, state ateapi.ActorState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.actors[key{atespace, actor}]
	if !ok {
		return fmt.Errorf("actor %s/%s not found", atespace, actor)
	}
	a.Status.State = state
	changedActor(a)
	return nil
}

// Actor returns a copy of an actor, or nil.
func (s *Server) Actor(atespace, actor string) *ateapi.Actor {
	s.mu.Lock()
	defer s.mu.Unlock()
	return proto.CloneOf(s.actors[key{atespace, actor}])
}

// Actors returns the sorted names of an atespace's actors.
func (s *Server) Actors(atespace string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return names(s.actors, atespace)
}

// Templates returns copies of an atespace's actor templates, by name.
func (s *Server) Templates(atespace string) []*ateapi.ActorTemplate {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*ateapi.ActorTemplate
	for _, n := range names(s.templates, atespace) {
		out = append(out, proto.CloneOf(s.templates[key{atespace, n}]))
	}
	return out
}

// Tags returns the sorted names of an atespace's tags, golden tags included.
func (s *Server) Tags(atespace string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return names(s.tags, atespace)
}

// EgressPolicy returns a copy of an actor's egress policy, or nil.
func (s *Server) EgressPolicy(atespace, actor string) *ateapi.EgressPolicy {
	s.mu.Lock()
	defer s.mu.Unlock()
	return proto.CloneOf(s.policies[key{atespace, actor}])
}

func names[V any](m map[key]V, atespace string) []string {
	var out []string
	for k := range m {
		if k.atespace == atespace {
			out = append(out, k.name)
		}
	}
	slices.Sort(out)
	return out
}

// changedActor records a change to a, as Substrate's store does on every
// write.
func changedActor(a *ateapi.Actor) {
	a.Metadata.Version++
}

// guards is what preconditionOptions in controlapi/preconditions.go reads
// from a call's options.
type guards interface {
	GetUid() string
	GetVersion() int64
}

// checkGuards refuses a call whose uid or version guard does not match the
// resource md, of kind (controlapi/preconditions.go). An empty uid and a zero
// version skip their check.
func checkGuards(kind string, md *ateapi.ResourceMetadata, g guards) error {
	if uid := g.GetUid(); uid != "" && uid != md.GetUid() {
		return status.Errorf(codes.Aborted, "%s %s/%s does not have uid %s", kind, md.GetAtespace(), md.GetName(), uid)
	}
	if v := g.GetVersion(); v != 0 && v != md.GetVersion() {
		return status.Errorf(codes.Aborted, "%s %s/%s is not at version %d, please retry", kind, md.GetAtespace(), md.GetName(), v)
	}
	return nil
}

func (s *Server) uid() string {
	s.uids++
	return fmt.Sprintf("00000000-0000-0000-0000-%012d", s.uids)
}

func refKey(r *ateapi.ObjectRef) key { return key{r.GetAtespace(), r.GetName()} }

func invalid(format string, args ...any) error {
	return status.Errorf(codes.InvalidArgument, format, args...)
}

func notFound(format string, args ...any) error {
	return status.Errorf(codes.NotFound, format, args...)
}

func failedPrecondition(format string, args ...any) error {
	return status.Errorf(codes.FailedPrecondition, format, args...)
}

// checkName refuses what Substrate's k8s-short-name format refuses: a name
// that is not a DNS label (apivalidation/zz_generated.validation.go).
func checkName(field, value string) error {
	if errs := validation.IsDNS1123Label(value); len(errs) > 0 {
		return invalid("%s: %q: %s", field, value, strings.Join(errs, "; "))
	}
	return nil
}

// checkRef refuses a reference to an atespaced resource without both parts
// (`+k8s:subfield(atespace)=+k8s:required` on every such reference).
func checkRef(field string, r *ateapi.ObjectRef) error {
	if r == nil {
		return invalid("%s: required", field)
	}
	if err := checkName(field+".atespace", r.GetAtespace()); err != nil {
		return err
	}
	return checkName(field+".name", r.GetName())
}

func (s *Server) CreateActorTemplate(_ context.Context, req *ateapi.CreateActorTemplateRequest) (*ateapi.ActorTemplate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := proto.CloneOf(req.GetActorTemplate())
	if err := checkTemplate(t); err != nil {
		return nil, err
	}
	k := key{t.GetMetadata().GetAtespace(), t.GetMetadata().GetName()}
	if _, ok := s.atespaces[k.atespace]; !ok {
		// controlapi/actor_template.go
		return nil, failedPrecondition("Atespace %s not found", k.atespace)
	}
	if _, ok := s.templates[k]; ok {
		// controlapi/actor_template.go
		return nil, status.Errorf(codes.AlreadyExists, "ActorTemplate %s/%s already exists", k.atespace, k.name)
	}
	t.Metadata.Uid = s.uid()
	t.Metadata.Version = 1
	t.Status = &ateapi.ActorTemplateStatus{GoldenSnapshotStatus: &ateapi.GoldenSnapshotStatus{}}
	s.templates[k] = t
	s.golden[k] = s.goldenDelay
	s.buildGolden(k)
	return proto.CloneOf(t), nil
}

// checkTemplate refuses what Substrate's validation of an actor template
// refuses, as far as the driver can get it wrong.
func checkTemplate(t *ateapi.ActorTemplate) error {
	if err := checkName("actor_template.metadata.atespace", t.GetMetadata().GetAtespace()); err != nil {
		return err
	}
	if err := checkName("actor_template.metadata.name", t.GetMetadata().GetName()); err != nil {
		return err
	}
	// apivalidation/actor_template.go: both limits are required.
	if t.GetResources().GetLimits().GetCpuMillicores() <= 0 || t.GetResources().GetLimits().GetMemoryBytes() <= 0 {
		return invalid("actor_template.resources.limits: cpu_millicores and memory_bytes are required")
	}
	if len(t.GetContainers()) == 0 {
		return invalid("actor_template.containers: required")
	}
	for _, v := range t.GetVolumes() {
		if img := v.GetImage(); img != nil {
			if err := checkPinned("actor_template.volumes.image.reference", img.GetReference()); err != nil {
				return err
			}
		}
	}
	for _, c := range t.GetContainers() {
		if err := checkPinned("actor_template.containers.image", c.GetImage()); err != nil {
			return err
		}
	}
	return nil
}

// checkPinned refuses an image not pinned by digest
// (internal/resources/validate.go, ValidatePinnedImage).
func checkPinned(field, image string) error {
	if _, err := name.NewDigest(image); err != nil {
		return invalid("%s: %q must be pinned by digest (changing the image invalidates snapshots)", field, image)
	}
	return nil
}

// buildGolden builds the template's golden snapshot once its delay is over.
// s.mu is held.
func (s *Server) buildGolden(k key) {
	t := s.templates[k]
	golden := t.GetStatus().GetGoldenSnapshotStatus()
	if golden.GetGoldenTag() != nil || golden.GetErrorMessage() != "" {
		return
	}
	if s.golden[k] > 0 {
		s.golden[k]--
		return
	}
	if s.goldenError != "" {
		golden.ErrorMessage = s.goldenError
		return
	}
	tagKey := key{k.atespace, k.name + "-golden"}
	s.tags[tagKey] = &ateapi.Tag{
		Metadata: &ateapi.ResourceMetadata{Atespace: tagKey.atespace, Name: tagKey.name, Uid: s.uid()},
		Scope:    ateapi.TagScope_TAG_SCOPE_ATESPACE,
		Status: &ateapi.TagStatus{
			Snapshot:         snapshot(1, t.GetMetadata().GetUid(), true),
			ActorTemplateUid: t.GetMetadata().GetUid(),
		},
	}
	golden.GoldenTag = &ateapi.ObjectRef{Atespace: tagKey.atespace, Name: tagKey.name}
}

func snapshot(gen int32, templateUID string, completed bool) *ateapi.Snapshot {
	state := ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_PENDING
	if completed {
		state = ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED
	}
	return &ateapi.Snapshot{
		Generation:       gen,
		Fidelity:         ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY,
		ActorTemplateUid: templateUID,
		DurableSnapshot:  &ateapi.SnapshotStorage{State: state},
	}
}

func (s *Server) GetActorTemplate(_ context.Context, req *ateapi.GetActorTemplateRequest) (*ateapi.ActorTemplate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := refKey(req.GetActorTemplate())
	if _, ok := s.templates[k]; !ok {
		// controlapi/actor_template.go
		return nil, notFound("ActorTemplate %s/%s not found", k.atespace, k.name)
	}
	s.buildGolden(k)
	return proto.CloneOf(s.templates[k]), nil
}

func (s *Server) CreateActor(_ context.Context, req *ateapi.CreateActorRequest) (*ateapi.Actor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := req.GetActor()
	if err := checkName("actor.metadata.atespace", in.GetMetadata().GetAtespace()); err != nil {
		return nil, err
	}
	if err := checkName("actor.metadata.name", in.GetMetadata().GetName()); err != nil {
		return nil, err
	}
	if err := checkRef("actor.actor_template", in.GetActorTemplate()); err != nil {
		return nil, err
	}
	if in.GetSourceTag() != nil {
		if err := checkRef("actor.source_tag", in.GetSourceTag()); err != nil {
			return nil, err
		}
	}
	// controlapi/actor.go, CreateActor
	t, ok := s.templates[refKey(in.GetActorTemplate())]
	if !ok {
		return nil, failedPrecondition("actor template not found; ObjectRef: %s/%s", in.GetActorTemplate().GetAtespace(), in.GetActorTemplate().GetName())
	}
	tagRef := in.GetSourceTag()
	if tagRef == nil {
		tagRef = t.GetStatus().GetGoldenSnapshotStatus().GetGoldenTag()
	}
	out := proto.CloneOf(in)
	out.Status = &ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_SUSPENDED}
	if tagRef != nil {
		// controlapi/actor.go, resolveTagSource
		tag, ok := s.tags[refKey(tagRef)]
		switch {
		case !ok:
			return nil, failedPrecondition("Tag not found")
		case tag.GetMetadata().GetAtespace() != in.GetMetadata().GetAtespace() && tag.GetScope() != ateapi.TagScope_TAG_SCOPE_PUBLISHED:
			return nil, failedPrecondition("Tag is not published outside its Atespace")
		case tag.GetStatus().GetSnapshot().GetDurableSnapshot().GetState() != ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED:
			return nil, failedPrecondition("source Tag is still being created or failed creation")
		case tag.GetStatus().GetActorTemplateUid() != t.GetMetadata().GetUid():
			return nil, failedPrecondition("source Tag must be taken from an actor with ActorTemplate uid %q", tag.GetStatus().GetActorTemplateUid())
		}
		snap := proto.CloneOf(tag.GetStatus().GetSnapshot())
		snap.Generation = 1
		out.Status.Snapshots = []*ateapi.Snapshot{snap}
		out.Status.LastAssignedGeneration = 1
	}
	k := key{in.GetMetadata().GetAtespace(), in.GetMetadata().GetName()}
	if _, ok := s.atespaces[k.atespace]; !ok {
		return nil, failedPrecondition("Atespace %s not found", k.atespace)
	}
	if _, ok := s.actors[k]; ok {
		return nil, status.Errorf(codes.AlreadyExists, "Actor %s already exists", k.name)
	}
	out.Metadata.Uid = s.uid()
	out.Metadata.Version = 1
	s.actors[k] = out
	return proto.CloneOf(out), nil
}

// actor returns the actor a call names. s.mu is held.
func (s *Server) actor(r *ateapi.ObjectRef) (*ateapi.Actor, error) {
	if err := checkRef("actor", r); err != nil {
		return nil, err
	}
	a, ok := s.actors[refKey(r)]
	if !ok {
		return nil, notFound("Actor %s/%s not found", r.GetAtespace(), r.GetName())
	}
	return a, nil
}

func (s *Server) GetActor(_ context.Context, req *ateapi.GetActorRequest) (*ateapi.Actor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.actor(req.GetActor())
	if err != nil {
		return nil, err
	}
	return proto.CloneOf(a), nil
}

func (s *Server) ResumeActor(_ context.Context, req *ateapi.ResumeActorRequest) (*ateapi.ResumeActorResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.actor(req.GetActor())
	if err != nil {
		return nil, err
	}
	// controlapi/workflow_resume.go: the guards are checked first, also for
	// a running actor.
	if err := checkGuards("Actor", a.GetMetadata(), req.GetOptions()); err != nil {
		return nil, err
	}
	switch a.GetStatus().GetState() {
	case ateapi.ActorState_ACTOR_STATE_RUNNING:
		return &ateapi.ResumeActorResponse{Actor: proto.CloneOf(a)}, nil
	case ateapi.ActorState_ACTOR_STATE_SUSPENDED, ateapi.ActorState_ACTOR_STATE_RESUMING:
	default:
		return nil, failedPrecondition("AssignWorker prerequisite not met for Actor: %s (got: %v, want %s)",
			a.GetMetadata().GetName(), a.GetStatus().GetState(), ateapi.ActorState_ACTOR_STATE_SUSPENDED)
	}
	a.Status.State = ateapi.ActorState_ACTOR_STATE_RUNNING
	changedActor(a)
	return &ateapi.ResumeActorResponse{Actor: proto.CloneOf(a), Resumed: true}, nil
}

func (s *Server) SuspendActor(_ context.Context, req *ateapi.SuspendActorRequest) (*ateapi.SuspendActorResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.actor(req.GetActor())
	if err != nil {
		return nil, err
	}
	// controlapi/workflow_suspend.go: the guards are checked before an
	// actor that is already suspended is returned as it is.
	if err := checkGuards("Actor", a.GetMetadata(), req.GetOptions()); err != nil {
		return nil, err
	}
	switch a.GetStatus().GetState() {
	case ateapi.ActorState_ACTOR_STATE_SUSPENDED:
		return &ateapi.SuspendActorResponse{Actor: proto.CloneOf(a)}, nil
	case ateapi.ActorState_ACTOR_STATE_RUNNING, ateapi.ActorState_ACTOR_STATE_SUSPENDING:
	default:
		return nil, failedPrecondition("MarkSuspending prerequisite not met for Actor: %s (got: %v, want %s)",
			a.GetMetadata().GetName(), a.GetStatus().GetState(), ateapi.ActorState_ACTOR_STATE_RUNNING)
	}
	st := a.GetStatus()
	st.LastAssignedGeneration++
	t := s.templates[refKey(a.GetActorTemplate())]
	// Only a synchronous suspend returns once the snapshot is stored; an
	// asynchronous one leaves it pending, and here only CreateTag stores it.
	synchronous := req.GetOptions().GetMode() == ateapi.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS
	snap := snapshot(st.GetLastAssignedGeneration(), t.GetMetadata().GetUid(), synchronous)
	st.Snapshots = append(st.Snapshots, snap)
	prune(st, snap)
	st.State = ateapi.ActorState_ACTOR_STATE_SUSPENDED
	changedActor(a)
	return &ateapi.SuspendActorResponse{Actor: proto.CloneOf(a)}, nil
}

func (s *Server) RevertActor(_ context.Context, req *ateapi.RevertActorRequest) (*ateapi.RevertActorResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.actor(req.GetActor())
	if err != nil {
		return nil, err
	}
	// controlapi/workflow_revert.go, loadActorForRevert
	if err := checkGuards("Actor", a.GetMetadata(), req.GetOptions()); err != nil {
		return nil, err
	}
	st := a.GetStatus()
	// controlapi/workflow_revert.go, isRevertable
	switch st.GetState() {
	case ateapi.ActorState_ACTOR_STATE_RUNNING, ateapi.ActorState_ACTOR_STATE_CRASHED, ateapi.ActorState_ACTOR_STATE_REVERTING:
	default:
		return nil, failedPrecondition("Actor %s is not in a revertable state (got: %v, want one of RUNNING, CRASHED, or SUSPENDED with a node-local snapshot)", a.GetMetadata().GetName(), st.GetState())
	}
	// The in-progress uploads are discarded, and the actor is left
	// suspended at its latest stored snapshot.
	prune(st, nil)
	st.State = ateapi.ActorState_ACTOR_STATE_SUSPENDED
	st.Crash = nil
	changedActor(a)
	return &ateapi.RevertActorResponse{Actor: proto.CloneOf(a)}, nil
}

// latest returns the newest of snaps, or nil.
func latest(snaps []*ateapi.Snapshot) *ateapi.Snapshot {
	if len(snaps) == 0 {
		return nil
	}
	return slices.MaxFunc(snaps, func(a, b *ateapi.Snapshot) int { return cmp.Compare(a.GetGeneration(), b.GetGeneration()) })
}

// prune drops all snapshots but keep and the latest stored one
// (controlapi/snapshot_helpers.go, pruneSnapshots).
func prune(st *ateapi.ActorStatus, keep *ateapi.Snapshot) {
	pending := func(snap *ateapi.Snapshot) bool {
		return snap.GetDurableSnapshot().GetState() != ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED
	}
	stored := latest(slices.DeleteFunc(slices.Clone(st.GetSnapshots()), pending))
	st.Snapshots = slices.DeleteFunc(st.GetSnapshots(), func(snap *ateapi.Snapshot) bool { return snap != keep && snap != stored })
}

func (s *Server) DeleteActorTemplate(_ context.Context, req *ateapi.DeleteActorTemplateRequest) (*ateapi.ActorTemplate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := refKey(req.GetActorTemplate())
	t, ok := s.templates[k]
	if !ok {
		// controlapi/actor_template.go
		return nil, notFound("ActorTemplate %s/%s not found", k.atespace, k.name)
	}
	if err := checkGuards("ActorTemplate", t.GetMetadata(), req.GetOptions()); err != nil {
		return nil, err
	}
	delete(s.templates, k)
	delete(s.golden, k)
	return proto.CloneOf(t), nil
}

func (s *Server) DeleteActor(_ context.Context, req *ateapi.DeleteActorRequest) (*ateapi.Actor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.actor(req.GetActor())
	if err != nil {
		return nil, err
	}
	// An actor left in ACTOR_STATE_DELETING by a delete that failed is
	// deleted too (controlapi/workflow_delete.go).
	k := refKey(req.GetActor())
	delete(s.actors, k)
	delete(s.policies, k)
	return proto.CloneOf(a), nil
}

func (s *Server) CreateTag(_ context.Context, req *ateapi.CreateTagRequest) (*ateapi.Tag, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := req.GetTag()
	if err := checkName("tag.metadata.atespace", in.GetMetadata().GetAtespace()); err != nil {
		return nil, err
	}
	if err := checkName("tag.metadata.name", in.GetMetadata().GetName()); err != nil {
		return nil, err
	}
	if err := checkRef("tag.source_actor", in.GetSourceActor()); err != nil {
		return nil, err
	}
	if in.GetScope() == ateapi.TagScope_TAG_SCOPE_UNSPECIFIED {
		return nil, invalid("tag.scope: required")
	}
	// apivalidation/tag.go
	if in.GetSourceActor().GetAtespace() != in.GetMetadata().GetAtespace() {
		return nil, invalid("tag.metadata.atespace: must match source_actor.atespace")
	}
	// controlapi/tag.go and controlapi/workflow_tag.go
	a, ok := s.actors[refKey(in.GetSourceActor())]
	if !ok {
		return nil, failedPrecondition("Actor %s/%s not found", in.GetSourceActor().GetAtespace(), in.GetSourceActor().GetName())
	}
	k := key{in.GetMetadata().GetAtespace(), in.GetMetadata().GetName()}
	if _, ok := s.tags[k]; ok {
		return nil, status.Errorf(codes.AlreadyExists, "Tag %s/%s already exists; delete it and create it again to retry", k.atespace, k.name)
	}
	if a.GetStatus().GetState() != ateapi.ActorState_ACTOR_STATE_SUSPENDED {
		return nil, failedPrecondition("Actor %s must be %s to be tagged (got: %v)", a.GetMetadata().GetName(), ateapi.ActorState_ACTOR_STATE_SUSPENDED, a.GetStatus().GetState())
	}
	snap := latest(a.GetStatus().GetSnapshots())
	if snap == nil {
		return nil, failedPrecondition("Actor %s holds no external snapshot to tag", a.GetMetadata().GetName())
	}
	// The snapshot is uploaded first if it is not yet stored.
	if snap.GetDurableSnapshot().GetState() != ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED {
		snap.DurableSnapshot.State = ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED
		changedActor(a)
	}
	tag := proto.CloneOf(in)
	tag.Metadata.Uid = s.uid()
	tag.Status = &ateapi.TagStatus{Snapshot: proto.CloneOf(snap), ActorTemplateUid: snap.GetActorTemplateUid()}
	s.tags[k] = tag
	return proto.CloneOf(tag), nil
}

func (s *Server) GetTag(_ context.Context, req *ateapi.GetTagRequest) (*ateapi.Tag, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := checkRef("tag", req.GetTag()); err != nil {
		return nil, err
	}
	t, ok := s.tags[refKey(req.GetTag())]
	if !ok {
		// controlapi/tag.go
		return nil, notFound("Tag %s/%s not found", req.GetTag().GetAtespace(), req.GetTag().GetName())
	}
	return proto.CloneOf(t), nil
}

func (s *Server) DeleteTag(_ context.Context, req *ateapi.DeleteTagRequest) (*ateapi.Tag, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := checkRef("tag", req.GetTag()); err != nil {
		return nil, err
	}
	k := refKey(req.GetTag())
	t, ok := s.tags[k]
	if !ok {
		// controlapi/workflow_tag.go
		return nil, notFound("Tag %s/%s not found", k.atespace, k.name)
	}
	delete(s.tags, k)
	return proto.CloneOf(t), nil
}

// SetTagIncomplete marks a tag's snapshot as not yet stored, as a tag whose
// creation failed or timed out.
func (s *Server) SetTagIncomplete(atespace, tag string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tags[key{atespace, tag}]
	if !ok {
		return fmt.Errorf("tag %s/%s not found", atespace, tag)
	}
	t.Status.Snapshot.DurableSnapshot.State = ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_PENDING
	return nil
}

func (s *Server) GetActorEgressPolicy(_ context.Context, req *ateapi.GetActorEgressPolicyRequest) (*ateapi.EgressPolicy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := checkRef("actor", req.GetActor()); err != nil {
		return nil, err
	}
	// apivalidation/common.go: the singleton is named "default".
	if req.GetName() != "default" {
		return nil, invalid(`name: must be "default"`)
	}
	p, ok := s.policies[refKey(req.GetActor())]
	if !ok {
		// controlapi/egress_policy.go
		return nil, notFound("EgressPolicy for actor %s/%s not found", req.GetActor().GetAtespace(), req.GetActor().GetName())
	}
	return proto.CloneOf(p), nil
}

func (s *Server) CreateActorEgressPolicy(_ context.Context, req *ateapi.CreateActorEgressPolicyRequest) (*ateapi.EgressPolicy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := checkRef("actor", req.GetActor()); err != nil {
		return nil, err
	}
	p := proto.CloneOf(req.GetEgressPolicy())
	// apivalidation/common.go and apivalidation/egress_policy.go
	if p.GetMetadata().GetName() != "default" {
		return nil, invalid(`egress_policy.metadata.name: must be "default"`)
	}
	if p.GetMetadata().GetAtespace() != req.GetActor().GetAtespace() {
		return nil, invalid("egress_policy.metadata.atespace: must match actor.atespace")
	}
	if err := checkRules(p.GetRules()); err != nil {
		return nil, err
	}
	k := refKey(req.GetActor())
	// controlapi/egress_policy.go
	if _, ok := s.actors[k]; !ok {
		return nil, failedPrecondition("parent Actor does not exist")
	}
	if _, ok := s.policies[k]; ok {
		return nil, status.Error(codes.AlreadyExists, "EgressPolicy already exists")
	}
	p.Metadata.Uid = s.uid()
	p.Metadata.Version = 1
	s.policies[k] = p
	return proto.CloneOf(p), nil
}

// checkRules refuses what apivalidation/egress_policy.go refuses, as far as
// the driver can get it wrong.
func checkRules(rules []*ateapi.EgressRule) error {
	type decider struct {
		host string
		port int32
	}
	seen := map[decider]int{}
	for i, r := range rules {
		var hosts []string
		var ports *ateapi.Ports
		var effects *ateapi.HttpRuleEffects
		set := 0
		if h := r.GetHttp(); h != nil {
			set++
			hosts, ports, effects = h.GetHostnames(), h.GetPorts(), h.GetEffects()
		}
		if h := r.GetHttps(); h != nil {
			set++
			hosts, ports, effects = h.GetHostnames(), h.GetPorts(), h.GetEffects()
		}
		if t := r.GetTlsPassthrough(); t != nil {
			set++
			hosts, ports = t.GetHostnames(), t.GetPorts()
		}
		if set != 1 {
			return invalid("egress_policy.rules[%d]: exactly one of http, https and tls_passthrough must be set", i)
		}
		for _, h := range hosts {
			if h != strings.ToLower(h) || len(validation.IsDNS1123Subdomain(h)) != 0 {
				return invalid("egress_policy.rules[%d].hostnames: %q must be a lowercase DNS hostname", i, h)
			}
			for _, p := range ports.GetNumbers() {
				d := decider{h, p}
				if prior, ok := seen[d]; ok {
					return invalid("egress_policy.rules[%d].hostnames: %q ties with rules[%d] on port %d", i, h, prior, p)
				}
				seen[d] = i
			}
		}
		for _, h := range effects.GetReplaceHeaders() {
			if jwt := h.GetActorJwt(); jwt != nil {
				if e := jwt.GetExpirationSeconds(); e < 300 || e > 3600 {
					return invalid("egress_policy.rules[%d].effects.replace_headers.actor_jwt.expiration_seconds: %d must be between 300 and 3600", i, e)
				}
			}
		}
	}
	return nil
}
