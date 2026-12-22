package v1alpha1

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestActorTemplateType checks the actor template is a leaf of its own type
// and node type, and not a pod type.
func TestActorTemplateType(t *testing.T) {
	tmpl := &Template{Name: "agent", Actor: &ActorTemplate{Key: "repo", Command: []string{"sh"}}}
	assert.Equal(t, TemplateTypeActor, tmpl.GetType())
	assert.True(t, TemplateTypeActor.IsValid())
	assert.Equal(t, NodeTypeActor, tmpl.GetNodeType())
	assert.True(t, tmpl.IsLeaf())
	assert.False(t, tmpl.IsPodType())
	assert.True(t, tmpl.IsMainContainerName("main"))

	tmpl.RetryStrategy = &RetryStrategy{}
	assert.Equal(t, NodeTypeRetry, tmpl.GetNodeType())

	// MergeTemplateDefaults matches template type names against the
	// Template's Go field names.
	field, ok := reflect.TypeFor[Template]().FieldByName(string(TemplateTypeActor))
	assert.True(t, ok)
	assert.Equal(t, reflect.TypeFor[*ActorTemplate](), field.Type)
}

// TestActorFieldsAreTagged checks every field of the actor types has a JSON
// and a protobuf tag. encoding/json falls back to the Go field name without
// one, so a round trip alone wouldn't notice.
func TestActorFieldsAreTagged(t *testing.T) {
	for _, typ := range []reflect.Type{
		reflect.TypeFor[ActorTemplate](), reflect.TypeFor[ActorGC](), reflect.TypeFor[ActorStatus](), reflect.TypeFor[ActorResources](),
		reflect.TypeFor[ActorCheckpoint](), reflect.TypeFor[ActorTaskStatus](),
		reflect.TypeFor[ActorTask](),
	} {
		for field := range typ.Fields() {
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			assert.NotEmpty(t, name, "%s.%s has no json tag", typ.Name(), field.Name)
			assert.NotEqual(t, "-", name, "%s.%s isn't serialised", typ.Name(), field.Name)
			assert.NotEmpty(t, field.Tag.Get("protobuf"), "%s.%s has no protobuf tag", typ.Name(), field.Name)
		}
	}
}

// TestActorObjectsRoundTrip checks every actor field, each set to a value,
// survives JSON, protobuf and DeepCopy, so none is missing generated code.
func TestActorObjectsRoundTrip(t *testing.T) {
	// metav1.Time unmarshals into time.Local, so build the times there.
	now := metav1.Unix(time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC).Unix(), 0)
	later := metav1.NewTime(now.Add(time.Hour))

	tmpl := &Template{
		Name: "agent",
		Actor: &ActorTemplate{
			Key:        "repo",
			ForkFrom:   "base",
			Image:      "my/agent@sha256:0000000000000000000000000000000000000000000000000000000000000000",
			Command:    []string{"python"},
			Args:       []string{"-u"},
			WorkingDir: "/work",
			Source:     "print('hi')",
			Env:        []apiv1.EnvVar{{Name: "MODE", Value: "plan"}},
			Resources: apiv1.ResourceRequirements{
				Limits: apiv1.ResourceList{apiv1.ResourceCPU: resource.MustParse("2"), apiv1.ResourceMemory: resource.MustParse("4Gi")},
			},
		},
	}
	gotTmpl, _ := jsonRoundTrip(t, tmpl)
	assert.Equal(t, tmpl, gotTmpl)
	assert.Equal(t, tmpl, protoRoundTrip(t, tmpl))
	assertDeepCopy(t, tmpl, func(c *Template) { c.Actor.Command[0] = "changed" })

	spec := &WorkflowSpec{ActorGC: &ActorGC{Strategy: ActorGCRetain}}
	gotSpec, _ := jsonRoundTrip(t, spec)
	assert.Equal(t, spec, gotSpec)
	assert.Equal(t, spec, protoRoundTrip(t, spec))
	assertDeepCopy(t, spec, func(c *WorkflowSpec) { c.ActorGC.Strategy = ActorGCOnWorkflowCompletion })

	status := &WorkflowStatus{
		Phase: WorkflowRunning,
		Actors: []ActorStatus{{
			Name:       "k7f2a9c1-3e8d0b14",
			Key:        "repo",
			Image:      "my/agent@sha256:0000000000000000000000000000000000000000000000000000000000000000",
			State:      ActorSuspended,
			StepCount:  3,
			LastNodeID: "wf-1932881476",
			Checkpoint: &ActorCheckpoint{NodeID: "wf-2083217736", Generation: 7},
			Resources:  &ActorResources{CPU: resource.MustParse("2"), Memory: resource.MustParse("4Gi")},
		}},
	}
	gotStatus, _ := jsonRoundTrip(t, status)
	assert.Equal(t, status, gotStatus)
	assert.Equal(t, status, protoRoundTrip(t, status))
	assertDeepCopy(t, status, func(c *WorkflowStatus) { c.Actors[0].Checkpoint.Generation = 8 })
	assertDeepCopy(t, status, func(c *WorkflowStatus) { c.Actors[0].Resources.CPU = resource.MustParse("3") })

	node := &NodeStatus{
		ID:    "wf-123",
		Name:  "wf",
		Type:  NodeTypeActor,
		Phase: NodeRunning,
		ActorTask: &ActorTaskStatus{
			ActorName:     "k7f2a9c1-3e8d0b14",
			TaskResultUID: "task-result-uid",
			DispatchedAt:  now,
			Deadline:      &later,
		},
	}
	gotNode, _ := jsonRoundTrip(t, node)
	assert.Equal(t, node, gotNode)
	assert.Equal(t, node, protoRoundTrip(t, node))
	assertDeepCopy(t, node, func(c *NodeStatus) { c.ActorTask.Deadline.Time = now.Time })

	taskSet := &WorkflowTaskSetSpec{
		ActorDispatch: map[string]ActorTask{"wf-123": {
			ActorName:                 "k7f2a9c1-3e8d0b14",
			IncludeScriptOutput:       true,
			Deadline:                  &later,
			TraceContext:              map[string]string{"traceparent": "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"},
			ProgressPatchTickDuration: &metav1.Duration{Duration: time.Minute},
			ProgressFileTickDuration:  &metav1.Duration{Duration: 3 * time.Second},
		}},
	}
	gotTaskSet, _ := jsonRoundTrip(t, taskSet)
	assert.Equal(t, taskSet, gotTaskSet)
	assert.Equal(t, taskSet, protoRoundTrip(t, taskSet))
	assertDeepCopy(t, taskSet, func(c *WorkflowTaskSetSpec) { c.ActorDispatch["wf-123"].TraceContext["traceparent"] = "changed" })
}

// assertDeepCopy checks in's DeepCopy equals it and shares nothing with it:
// change edits the copy, and in must not change. The reference is in's JSON,
// as one made with DeepCopy would share whatever a broken DeepCopy shares.
func assertDeepCopy[T interface{ DeepCopy() T }](t *testing.T, in T, change func(T)) {
	t.Helper()
	before, err := json.Marshal(in)
	require.NoError(t, err)
	out := in.DeepCopy()
	assert.Equal(t, in, out)
	change(out)
	assert.NotEqual(t, in, out, "change must edit the copy")
	after, err := json.Marshal(in)
	require.NoError(t, err)
	assert.JSONEq(t, string(before), string(after))
}
