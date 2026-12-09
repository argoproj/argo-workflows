// Package fakesubstrate is an in-memory Agent Substrate control API for
// testing the Substrate actor driver.
//
// It keeps actors, actor templates, tags, egress policies and atespaces, and
// moves actors and their snapshots through Substrate's states. It refuses
// what Substrate v1.0.0 refuses, with the same gRPC codes: each refusal names
// the file of Substrate's source (under cmd/ateapi/internal/ or internal/)
// that it copies. It implements only the calls the driver makes.
//
// EXPERIMENTAL and not yet functional.
package fakesubstrate

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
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

// Node is the node name the fake reports actors and local snapshots on.
const Node = "node-1"

type key struct{ atespace, name string }

// Server is an in-memory Agent Substrate control API. The zero value is not
// usable; call New. It is safe for concurrent use.
type Server struct {
	ateapi.UnimplementedControlServer

	mu        sync.Mutex
	atespaces map[string]*ateapi.Atespace
	templates map[key]*ateapi.ActorTemplate
	actors    map[key]*ateapi.Actor
	tags      map[key]*ateapi.Tag
	policies  map[key]*ateapi.EgressPolicy
	// golden counts the GetActorTemplate calls left before a template's
	// golden snapshot is built.
	golden      map[key]int
	goldenDelay int
	goldenError string
	async       bool
	noCapacity  bool
	token       string
	errs        map[string][]error
	calls       []string
	uids        int
}

// New returns a fake control API with no atespaces, whose asynchronous
// suspends leave their snapshot unstored until CompleteUploads, and whose
// actor templates have their golden snapshot at once.
func New() *Server {
	return &Server{
		atespaces: map[string]*ateapi.Atespace{},
		templates: map[key]*ateapi.ActorTemplate{},
		actors:    map[key]*ateapi.Actor{},
		tags:      map[key]*ateapi.Tag{},
		policies:  map[key]*ateapi.EgressPolicy{},
		golden:    map[key]int{},
		async:     true,
		errs:      map[string][]error{},
	}
}

// Register serves the fake on s.
func (s *Server) Register(r grpc.ServiceRegistrar) {
	ateapi.RegisterControlServer(r, s)
}

// Interceptor records each call, checks its token and returns injected
// errors. Pass it to grpc.NewServer with grpc.UnaryInterceptor.
func (s *Server) Interceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	method := info.FullMethod[strings.LastIndex(info.FullMethod, "/")+1:]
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
	s.atespaces[name] = &ateapi.Atespace{Metadata: &ateapi.ResourceMetadata{Name: name, Uid: s.uid()}}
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

// SetAsyncUploads sets whether an asynchronous suspend leaves its snapshot
// unstored until CompleteUploads (the default) or stores it at once.
func (s *Server) SetAsyncUploads(async bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.async = async
}

// CompleteUploads stores every snapshot still being uploaded.
func (s *Server) CompleteUploads() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.actors {
		for _, snap := range a.GetStatus().GetSnapshots() {
			snap.DurableSnapshot.State = ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED
		}
	}
}

// SetNoCapacity sets whether no worker has room for an actor to resume.
func (s *Server) SetNoCapacity(full bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noCapacity = full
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

// Crash crashes an actor that is running or resuming, as when its worker
// dies.
func (s *Server) Crash(atespace, actor, message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.actors[key{atespace, actor}]
	if !ok {
		return fmt.Errorf("actor %s/%s not found", atespace, actor)
	}
	a.Status.State = ateapi.ActorState_ACTOR_STATE_CRASHED
	a.Status.Crash = &ateapi.ActorCrash{Message: message}
	a.Status.WorkerAssignment = nil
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

func (s *Server) GetAtespace(_ context.Context, req *ateapi.GetAtespaceRequest) (*ateapi.Atespace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.atespaces[req.GetAtespace().GetName()]
	if !ok {
		// controlapi/atespace.go
		return nil, notFound("Atespace %s not found", req.GetAtespace().GetName())
	}
	return proto.CloneOf(a), nil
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
	volumes := map[string]bool{}
	for _, v := range t.GetVolumes() {
		if err := checkName("actor_template.volumes.name", v.GetName()); err != nil {
			return err
		}
		if volumes[v.GetName()] {
			return invalid("actor_template.volumes: duplicate name %q", v.GetName())
		}
		volumes[v.GetName()] = true
		set := 0
		for _, ok := range []bool{v.GetDurableDir() != nil, v.GetExternal() != nil, v.GetSystemInfo() != nil, v.GetImage() != nil} {
			if ok {
				set++
			}
		}
		if set != 1 {
			return invalid("actor_template.volumes[%s]: exactly one source must be set", v.GetName())
		}
		if img := v.GetImage(); img != nil {
			if err := checkPinned("actor_template.volumes.image.reference", img.GetReference()); err != nil {
				return err
			}
		}
	}
	for _, c := range t.GetContainers() {
		if err := checkName("actor_template.containers.name", c.GetName()); err != nil {
			return err
		}
		if err := checkPinned("actor_template.containers.image", c.GetImage()); err != nil {
			return err
		}
		paths := map[string]bool{}
		for _, m := range c.GetVolumeMounts() {
			// apivalidation/actor_template.go
			if !volumes[m.GetName()] {
				return invalid("actor_template.containers.volume_mounts.name: %q must reference a volume declared in the template", m.GetName())
			}
			if err := checkMountPath(m.GetMountPath()); err != nil {
				return err
			}
			if paths[m.GetMountPath()] {
				return invalid("actor_template.containers.volume_mounts: duplicate mount_path %q", m.GetMountPath())
			}
			paths[m.GetMountPath()] = true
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

// checkMountPath refuses what internal/resources/validate.go
// (ValidateMountPath) refuses.
func checkMountPath(p string) error {
	bad := !strings.HasPrefix(p, "/") || len(p) == 1 || strings.HasSuffix(p, "/") ||
		strings.Contains(p, "//") || strings.Contains(p, ":")
	for seg := range strings.SplitSeq(p, "/") {
		bad = bad || seg == "." || seg == ".."
	}
	if bad {
		return invalid("mount_path %q must be a clean absolute Unix path", p)
	}
	for _, dir := range []string{"/dev", "/proc", "/sys"} {
		if p == dir || strings.HasPrefix(p, dir+"/") {
			return invalid("mount_path %q must not be /dev, /proc, /sys or a path under them", p)
		}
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
			Snapshot:         snapshot(1, ateapi.SnapshotOwner_SNAPSHOT_OWNER_TAG, t.GetMetadata().GetUid(), true, ""),
			ActorTemplateUid: t.GetMetadata().GetUid(),
		},
	}
	golden.GoldenTag = &ateapi.ObjectRef{Atespace: tagKey.atespace, Name: tagKey.name}
}

func snapshot(gen int32, owner ateapi.SnapshotOwner, templateUID string, completed bool, locality string) *ateapi.Snapshot {
	state := ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_PENDING
	if completed {
		state = ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED
	}
	return &ateapi.Snapshot{
		Uuid:             fmt.Sprintf("snap-%d", gen),
		Generation:       gen,
		Owner:            owner,
		Fidelity:         ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY,
		ActorTemplateUid: templateUID,
		Locality:         locality,
		DurableSnapshot: &ateapi.SnapshotStorage{
			State:  state,
			Object: &ateapi.ObjectSnapshot{SnapshotUri: fmt.Sprintf("gs://fake/%s/%d", templateUID, gen)},
		},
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

func (s *Server) ListActorTemplates(_ context.Context, req *ateapi.ListActorTemplatesRequest) (*ateapi.ListActorTemplatesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	page, next, err := paginate(names(s.templates, req.GetAtespace()), req.GetOptions())
	if err != nil {
		return nil, err
	}
	resp := &ateapi.ListActorTemplatesResponse{NextPageToken: next}
	for _, n := range page {
		resp.ActorTemplates = append(resp.ActorTemplates, proto.CloneOf(s.templates[key{req.GetAtespace(), n}]))
	}
	return resp, nil
}

// paginate returns one page of sorted names, and the token of the next page.
// The fake lists one atespace only; Substrate also lists across atespaces.
func paginate(all []string, opts *ateapi.ListOptions) ([]string, string, error) {
	start := 0
	if tok := opts.GetPageToken(); tok != "" {
		n, err := strconv.Atoi(tok)
		if err != nil || n < 0 || n > len(all) {
			return nil, "", invalid("options.page_token: invalid")
		}
		start = n
	}
	size := int(opts.GetPageSize())
	if size <= 0 {
		size = 2 // small, so callers' paging is exercised
	}
	end := min(start+size, len(all))
	next := ""
	if end < len(all) {
		next = strconv.Itoa(end)
	}
	return all[start:end], next, nil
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
		snap.Owner = ateapi.SnapshotOwner_SNAPSHOT_OWNER_TAG
		snap.Locality = ""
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

func (s *Server) ListActors(_ context.Context, req *ateapi.ListActorsRequest) (*ateapi.ListActorsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	page, next, err := paginate(names(s.actors, req.GetAtespace()), req.GetOptions())
	if err != nil {
		return nil, err
	}
	resp := &ateapi.ListActorsResponse{NextPageToken: next}
	for _, n := range page {
		resp.Actors = append(resp.Actors, proto.CloneOf(s.actors[key{req.GetAtespace(), n}]))
	}
	return resp, nil
}

func (s *Server) ResumeActor(_ context.Context, req *ateapi.ResumeActorRequest) (*ateapi.ResumeActorResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.actor(req.GetActor())
	if err != nil {
		return nil, err
	}
	// controlapi/workflow_resume.go
	switch a.GetStatus().GetState() {
	case ateapi.ActorState_ACTOR_STATE_RUNNING:
		return &ateapi.ResumeActorResponse{Actor: proto.CloneOf(a)}, nil
	case ateapi.ActorState_ACTOR_STATE_SUSPENDED, ateapi.ActorState_ACTOR_STATE_RESUMING:
	default:
		return nil, failedPrecondition("AssignWorker prerequisite not met for Actor: %s (got: %v, want %s)",
			a.GetMetadata().GetName(), a.GetStatus().GetState(), ateapi.ActorState_ACTOR_STATE_SUSPENDED)
	}
	if s.noCapacity {
		return nil, status.Error(codes.ResourceExhausted, "no worker has room for the actor")
	}
	a.Status.State = ateapi.ActorState_ACTOR_STATE_RUNNING
	a.Status.AssignedNode = Node
	a.Status.WorkerAssignment = &ateapi.WorkerAssignment{NodeName: Node}
	if snap := latest(a.GetStatus()); snap != nil {
		// A resume keeps the snapshot's files on the node.
		snap.Locality = Node
	}
	return &ateapi.ResumeActorResponse{Actor: proto.CloneOf(a), Resumed: true}, nil
}

func (s *Server) SuspendActor(_ context.Context, req *ateapi.SuspendActorRequest) (*ateapi.SuspendActorResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.actor(req.GetActor())
	if err != nil {
		return nil, err
	}
	// controlapi/workflow_suspend.go
	switch a.GetStatus().GetState() {
	case ateapi.ActorState_ACTOR_STATE_SUSPENDED:
		return &ateapi.SuspendActorResponse{Actor: proto.CloneOf(a)}, nil
	case ateapi.ActorState_ACTOR_STATE_RUNNING, ateapi.ActorState_ACTOR_STATE_SUSPENDING:
	default:
		return nil, failedPrecondition("MarkSuspending prerequisite not met for Actor: %s (got: %v, want %s)",
			a.GetMetadata().GetName(), a.GetStatus().GetState(), ateapi.ActorState_ACTOR_STATE_RUNNING)
	}
	sync := req.GetOptions().GetMode() == ateapi.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS
	st := a.GetStatus()
	st.LastAssignedGeneration++
	t := s.templates[refKey(a.GetActorTemplate())]
	snap := snapshot(st.GetLastAssignedGeneration(), ateapi.SnapshotOwner_SNAPSHOT_OWNER_ACTOR, t.GetMetadata().GetUid(), sync || !s.async, Node)
	st.Snapshots = append(st.Snapshots, snap)
	prune(st, snap)
	st.State = ateapi.ActorState_ACTOR_STATE_SUSPENDED
	st.WorkerAssignment = nil
	return &ateapi.SuspendActorResponse{Actor: proto.CloneOf(a)}, nil
}

func (s *Server) RevertActor(_ context.Context, req *ateapi.RevertActorRequest) (*ateapi.RevertActorResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.actor(req.GetActor())
	if err != nil {
		return nil, err
	}
	st := a.GetStatus()
	// controlapi/workflow_revert.go, isRevertable
	switch st.GetState() {
	case ateapi.ActorState_ACTOR_STATE_RUNNING, ateapi.ActorState_ACTOR_STATE_CRASHED, ateapi.ActorState_ACTOR_STATE_REVERTING:
	case ateapi.ActorState_ACTOR_STATE_SUSPENDED:
		if latest(st).GetLocality() == "" {
			return nil, failedPrecondition("Actor %s is not in a revertable state (got: %v, want one of RUNNING, CRASHED, or SUSPENDED with a node-local snapshot)", a.GetMetadata().GetName(), st.GetState())
		}
	default:
		return nil, failedPrecondition("Actor %s is not in a revertable state (got: %v, want one of RUNNING, CRASHED, or SUSPENDED with a node-local snapshot)", a.GetMetadata().GetName(), st.GetState())
	}
	// The in-progress uploads are discarded, and the actor is left
	// suspended at its latest stored snapshot.
	prune(st, nil)
	st.State = ateapi.ActorState_ACTOR_STATE_SUSPENDED
	st.WorkerAssignment = nil
	st.AssignedNode = ""
	st.Crash = nil
	return &ateapi.RevertActorResponse{Actor: proto.CloneOf(a)}, nil
}

// latest returns the newest snapshot.
func latest(st *ateapi.ActorStatus) *ateapi.Snapshot {
	var out *ateapi.Snapshot
	for _, snap := range st.GetSnapshots() {
		if out == nil || snap.GetGeneration() > out.GetGeneration() {
			out = snap
		}
	}
	return out
}

// prune keeps only local, the snapshot whose files stay on the node, and the
// latest stored snapshot (controlapi/snapshot_helpers.go, pruneSnapshots).
func prune(st *ateapi.ActorStatus, local *ateapi.Snapshot) {
	var latestStored *ateapi.Snapshot
	for _, snap := range st.GetSnapshots() {
		if snap.GetDurableSnapshot().GetState() == ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED &&
			(latestStored == nil || snap.GetGeneration() >= latestStored.GetGeneration()) {
			latestStored = snap
		}
	}
	var kept []*ateapi.Snapshot
	for _, snap := range st.GetSnapshots() {
		if snap != local {
			snap.Locality = ""
		}
		if snap == local || snap == latestStored {
			kept = append(kept, snap)
		}
	}
	st.Snapshots = kept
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
	snap := latest(a.GetStatus())
	if snap == nil {
		return nil, failedPrecondition("Actor %s holds no external snapshot to tag", a.GetMetadata().GetName())
	}
	// The snapshot is uploaded first if it is not yet stored.
	snap.DurableSnapshot.State = ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED
	tagSnap := proto.CloneOf(snap)
	tagSnap.Owner = ateapi.SnapshotOwner_SNAPSHOT_OWNER_TAG
	tagSnap.Locality = ""
	tag := proto.CloneOf(in)
	tag.Metadata.Uid = s.uid()
	tag.Status = &ateapi.TagStatus{Snapshot: tagSnap, ActorTemplateUid: snap.GetActorTemplateUid()}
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

// checkRules refuses what apivalidation/egress_policy.go refuses.
func checkRules(rules []*ateapi.EgressRule) error {
	if len(rules) > 256 {
		return invalid("egress_policy.rules: at most 256")
	}
	type decider struct {
		pattern string
		port    int32 // 0 for all ports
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
			if ports == nil {
				ports = &ateapi.Ports{Numbers: []int32{80}}
			}
		}
		if h := r.GetHttps(); h != nil {
			set++
			hosts, ports, effects = h.GetHostnames(), h.GetPorts(), h.GetEffects()
			if ports == nil {
				ports = &ateapi.Ports{Numbers: []int32{443}}
			}
		}
		if t := r.GetTlsPassthrough(); t != nil {
			set++
			hosts, ports = t.GetHostnames(), t.GetPorts()
			if ports == nil {
				return invalid("egress_policy.rules[%d].tls_passthrough.ports: required", i)
			}
		}
		if set != 1 {
			return invalid("egress_policy.rules[%d]: exactly one of http, https and tls_passthrough must be set", i)
		}
		if len(hosts) == 0 {
			return invalid("egress_policy.rules[%d]: hostnames: required", i)
		}
		if (ports.GetAll() != nil) == (len(ports.GetNumbers()) > 0) {
			return invalid("egress_policy.rules[%d].ports: exactly one of all and numbers must be set", i)
		}
		for _, p := range ports.GetNumbers() {
			if p < 1 || p > 65535 {
				return invalid("egress_policy.rules[%d].ports.numbers: %d must be between 1 and 65535", i, p)
			}
		}
		for _, h := range hosts {
			if !validHostnamePattern(h) {
				return invalid(`egress_policy.rules[%d].hostnames: %q must be a DNS hostname, optionally with a complete leftmost-label wildcard, or "*"`, i, h)
			}
			numbers := ports.GetNumbers()
			if ports.GetAll() != nil {
				numbers = []int32{0}
			}
			for _, p := range numbers {
				d := decider{h, p}
				if prior, ok := seen[d]; ok {
					return invalid("egress_policy.rules[%d].hostnames: %q ties with rules[%d] on port %d", i, h, prior, p)
				}
				seen[d] = i
			}
		}
		if err := checkEffects(i, effects); err != nil {
			return err
		}
	}
	return nil
}

func checkEffects(i int, effects *ateapi.HttpRuleEffects) error {
	if effects == nil {
		return nil
	}
	if len(effects.GetReplaceHeaders()) == 0 {
		return invalid("egress_policy.rules[%d].effects: at least one effect must be specified", i)
	}
	headers := map[string]bool{}
	for _, h := range effects.GetReplaceHeaders() {
		name := strings.ToLower(h.GetHeader())
		if name == "" || strings.ContainsAny(name, " :\t\r\n") {
			return invalid("egress_policy.rules[%d].effects.replace_headers.header: %q must be an HTTP header name", i, h.GetHeader())
		}
		if headers[name] {
			return invalid("egress_policy.rules[%d].effects.replace_headers.header: duplicate %q", i, h.GetHeader())
		}
		headers[name] = true
		if (h.GetCredentialUri() != "") == (h.GetActorJwt() != nil) {
			return invalid("egress_policy.rules[%d].effects.replace_headers: exactly one of credential_uri and actor_jwt must be set", i)
		}
		if uri := h.GetCredentialUri(); uri != "" && !strings.HasPrefix(uri, "ate-secret://") {
			return invalid("egress_policy.rules[%d].effects.replace_headers.credential_uri: %q must be ate-secret://<provider-class>/<provider-name>/<provider-specific-tail>", i, uri)
		}
		if jwt := h.GetActorJwt(); jwt != nil {
			if n := len(jwt.GetAudiences()); n < 1 || n > 16 {
				return invalid("egress_policy.rules[%d].effects.replace_headers.actor_jwt.audiences: between 1 and 16 required", i)
			}
			if e := jwt.GetExpirationSeconds(); e < 300 || e > 3600 {
				return invalid("egress_policy.rules[%d].effects.replace_headers.actor_jwt.expiration_seconds: %d must be between 300 and 3600", i, e)
			}
		}
	}
	return nil
}

// validHostnamePattern accepts a lowercase DNS name, one with "*" as its
// whole leftmost label, or "*" alone.
func validHostnamePattern(h string) bool {
	if h == "*" {
		return true
	}
	h = strings.TrimPrefix(h, "*.")
	return h == strings.ToLower(h) && len(validation.IsDNS1123Subdomain(h)) == 0
}
