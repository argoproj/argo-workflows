package fakesubstrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/ateapi"
)

const digest = "@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func ref(name string) *ateapi.ObjectRef { return &ateapi.ObjectRef{Atespace: "ns", Name: name} }

func template(name string) *ateapi.ActorTemplate {
	return &ateapi.ActorTemplate{
		Metadata: &ateapi.ResourceMetadata{Atespace: "ns", Name: name},
		Containers: []*ateapi.Container{{
			Name:         "main",
			Image:        "python" + digest,
			VolumeMounts: []*ateapi.VolumeMount{{Name: "data", MountPath: "/data"}},
		}},
		Volumes:   []*ateapi.Volume{{Name: "data", DurableDir: &ateapi.DurableDirVolumeSource{}}},
		Resources: &ateapi.ResourceRequirements{Limits: &ateapi.Resources{CpuMillicores: 1000, MemoryBytes: 1 << 30}},
	}
}

// newClient serves a fake with atespace "ns", template "t" and a running
// actor "a".
func newClient(t *testing.T) (ateapi.ControlClient, *Server) {
	t.Helper()
	s := New()
	s.AddAtespace("ns")
	conn, stop, err := s.Dial()
	require.NoError(t, err)
	t.Cleanup(stop)
	c := ateapi.NewControlClient(conn)
	ctx := t.Context()
	_, err = c.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: template("t")})
	require.NoError(t, err)
	_, err = c.CreateActor(ctx, &ateapi.CreateActorRequest{Actor: &ateapi.Actor{Metadata: &ateapi.ResourceMetadata{Atespace: "ns", Name: "a"}, ActorTemplate: ref("t")}})
	require.NoError(t, err)
	_, err = c.ResumeActor(ctx, &ateapi.ResumeActorRequest{Actor: ref("a")})
	require.NoError(t, err)
	return c, s
}

func TestRefusals(t *testing.T) {
	c, _ := newClient(t)
	ctx := t.Context()
	noResources := template("x")
	noResources.Resources = nil
	unpinned := template("x")
	unpinned.Containers[0].Image = "python:3.13"
	undeclared := template("x")
	undeclared.Containers[0].VolumeMounts[0].Name = "other"
	badPath := template("x")
	badPath.Containers[0].VolumeMounts[0].MountPath = "/a/../b"
	otherAtespace := template("x")
	otherAtespace.Metadata.Atespace = "missing"
	jwtRule := func(seconds int64) []*ateapi.EgressRule {
		return []*ateapi.EgressRule{{Http: &ateapi.HttpRule{Hostnames: []string{"a.example.com"}, Effects: &ateapi.HttpRuleEffects{
			ReplaceHeaders: []*ateapi.CredentialHeader{{Header: "Authorization", ActorJwt: &ateapi.ActorJwtSource{Audiences: []string{"x"}, ExpirationSeconds: seconds}}},
		}}}}
	}
	policy := func(rules []*ateapi.EgressRule) *ateapi.CreateActorEgressPolicyRequest {
		return &ateapi.CreateActorEgressPolicyRequest{Actor: ref("a"), EgressPolicy: &ateapi.EgressPolicy{
			Metadata: &ateapi.ResourceMetadata{Atespace: "ns", Name: "default"}, Rules: rules,
		}}
	}
	tie := []*ateapi.EgressRule{
		{Http: &ateapi.HttpRule{Hostnames: []string{"a.example.com"}, Ports: &ateapi.Ports{Numbers: []int32{443}}}},
		{TlsPassthrough: &ateapi.TlsPassthroughRule{Hostnames: []string{"a.example.com"}, Ports: &ateapi.Ports{Numbers: []int32{443}}}},
	}
	for name, tc := range map[string]struct {
		call func() error
		code codes.Code
	}{
		"template without size": {func() error {
			_, err := c.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: noResources})
			return err
		}, codes.InvalidArgument},
		"template image without digest": {func() error {
			_, err := c.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: unpinned})
			return err
		}, codes.InvalidArgument},
		"mount of an undeclared volume": {func() error {
			_, err := c.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: undeclared})
			return err
		}, codes.InvalidArgument},
		"unclean mount path": {func() error {
			_, err := c.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: badPath})
			return err
		}, codes.InvalidArgument},
		"template in a missing atespace": {func() error {
			_, err := c.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: otherAtespace})
			return err
		}, codes.FailedPrecondition},
		"existing template": {func() error {
			_, err := c.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: template("t")})
			return err
		}, codes.AlreadyExists},
		"actor of a missing template": {func() error {
			_, err := c.CreateActor(ctx, &ateapi.CreateActorRequest{Actor: &ateapi.Actor{Metadata: &ateapi.ResourceMetadata{Atespace: "ns", Name: "b"}, ActorTemplate: ref("missing")}})
			return err
		}, codes.FailedPrecondition},
		"actor from a missing tag": {func() error {
			_, err := c.CreateActor(ctx, &ateapi.CreateActorRequest{Actor: &ateapi.Actor{Metadata: &ateapi.ResourceMetadata{Atespace: "ns", Name: "b"}, ActorTemplate: ref("t"), SourceTag: ref("missing")}})
			return err
		}, codes.FailedPrecondition},
		"existing actor": {func() error {
			_, err := c.CreateActor(ctx, &ateapi.CreateActorRequest{Actor: &ateapi.Actor{Metadata: &ateapi.ResourceMetadata{Atespace: "ns", Name: "a"}, ActorTemplate: ref("t")}})
			return err
		}, codes.AlreadyExists},
		"actor name not a DNS label": {func() error {
			_, err := c.CreateActor(ctx, &ateapi.CreateActorRequest{Actor: &ateapi.Actor{Metadata: &ateapi.ResourceMetadata{Atespace: "ns", Name: "B_1"}, ActorTemplate: ref("t")}})
			return err
		}, codes.InvalidArgument},
		"tag of a running actor": {func() error {
			_, err := c.CreateTag(ctx, &ateapi.CreateTagRequest{Tag: &ateapi.Tag{Metadata: &ateapi.ResourceMetadata{Atespace: "ns", Name: "tag"}, Scope: ateapi.TagScope_TAG_SCOPE_ATESPACE, SourceActor: ref("a")}})
			return err
		}, codes.FailedPrecondition},
		"tag without scope": {func() error {
			_, err := c.CreateTag(ctx, &ateapi.CreateTagRequest{Tag: &ateapi.Tag{Metadata: &ateapi.ResourceMetadata{Atespace: "ns", Name: "tag"}, SourceActor: ref("a")}})
			return err
		}, codes.InvalidArgument},
		"missing tag": {func() error {
			_, err := c.DeleteTag(ctx, &ateapi.DeleteTagRequest{Tag: ref("missing")})
			return err
		}, codes.NotFound},
		"egress policy not named default": {func() error {
			req := policy(nil)
			req.EgressPolicy.Metadata.Name = "other"
			_, err := c.CreateActorEgressPolicy(ctx, req)
			return err
		}, codes.InvalidArgument},
		"egress JWT living too short": {func() error {
			_, err := c.CreateActorEgressPolicy(ctx, policy(jwtRule(60)))
			return err
		}, codes.InvalidArgument},
		"egress rules that tie": {func() error {
			_, err := c.CreateActorEgressPolicy(ctx, policy(tie))
			return err
		}, codes.InvalidArgument},
		"egress hostname not lowercase": {func() error {
			_, err := c.CreateActorEgressPolicy(ctx, policy([]*ateapi.EgressRule{{Http: &ateapi.HttpRule{Hostnames: []string{"A.example.com"}}}}))
			return err
		}, codes.InvalidArgument},
		"egress policy of a missing actor": {func() error {
			req := policy(nil)
			req.Actor = ref("missing")
			_, err := c.CreateActorEgressPolicy(ctx, req)
			return err
		}, codes.FailedPrecondition},
		"missing egress policy": {func() error {
			_, err := c.GetActorEgressPolicy(ctx, &ateapi.GetActorEgressPolicyRequest{Actor: ref("a"), Name: "default"})
			return err
		}, codes.NotFound},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.code, status.Code(tc.call()))
		})
	}
	_, err := c.CreateActorEgressPolicy(ctx, policy(jwtRule(300)))
	require.NoError(t, err)
	_, err = c.CreateActorEgressPolicy(ctx, policy(jwtRule(300)))
	assert.Equal(t, codes.AlreadyExists, status.Code(err))
}

func TestLifecycle(t *testing.T) {
	c, s := newClient(t)
	ctx := t.Context()
	get := func() *ateapi.Actor {
		a, err := c.GetActor(ctx, &ateapi.GetActorRequest{Actor: ref("a")})
		require.NoError(t, err)
		return a
	}
	// Generation 1 is the golden snapshot the actor was created from.
	suspend := func(mode ateapi.DurabilityMode) *ateapi.Actor {
		resp, err := c.SuspendActor(ctx, &ateapi.SuspendActorRequest{Actor: ref("a"), Options: &ateapi.SuspendOptions{Mode: mode}})
		require.NoError(t, err)
		return resp.GetActor()
	}
	a := suspend(ateapi.DurabilityMode_DURABILITY_MODE_ASYNCHRONOUS)
	assert.Equal(t, ateapi.ActorState_ACTOR_STATE_SUSPENDED, a.GetStatus().GetState())
	gens := func(a *ateapi.Actor) map[int32]ateapi.SnapshotStorageState {
		out := map[int32]ateapi.SnapshotStorageState{}
		for _, snap := range a.GetStatus().GetSnapshots() {
			out[snap.GetGeneration()] = snap.GetDurableSnapshot().GetState()
		}
		return out
	}
	assert.Equal(t, map[int32]ateapi.SnapshotStorageState{
		1: ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED,
		2: ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_PENDING,
	}, gens(a))

	// A suspended actor with its snapshot on the node can be reverted, and
	// returns to its latest stored snapshot.
	_, err := c.RevertActor(ctx, &ateapi.RevertActorRequest{Actor: ref("a")})
	require.NoError(t, err)
	assert.Equal(t, map[int32]ateapi.SnapshotStorageState{1: ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}, gens(get()))
	_, err = c.RevertActor(ctx, &ateapi.RevertActorRequest{Actor: ref("a")})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "nothing to revert")

	_, err = c.ResumeActor(ctx, &ateapi.ResumeActorRequest{Actor: ref("a")})
	require.NoError(t, err)
	a = suspend(ateapi.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS)
	assert.Equal(t, map[int32]ateapi.SnapshotStorageState{3: ateapi.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}, gens(a), "generations are never reused")

	_, err = c.ResumeActor(ctx, &ateapi.ResumeActorRequest{Actor: ref("a")})
	require.NoError(t, err)
	require.NoError(t, s.Crash("ns", "a", "boom"))
	_, err = c.ResumeActor(ctx, &ateapi.ResumeActorRequest{Actor: ref("a")})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = c.SuspendActor(ctx, &ateapi.SuspendActorRequest{Actor: ref("a")})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = c.RevertActor(ctx, &ateapi.RevertActorRequest{Actor: ref("a")})
	require.NoError(t, err)
	assert.Nil(t, get().GetStatus().GetCrash())

	s.SetNoCapacity(true)
	_, err = c.ResumeActor(ctx, &ateapi.ResumeActorRequest{Actor: ref("a")})
	assert.Equal(t, codes.ResourceExhausted, status.Code(err))
}
