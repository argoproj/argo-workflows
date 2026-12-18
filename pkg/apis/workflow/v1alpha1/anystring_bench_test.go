package v1alpha1

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kjson "sigs.k8s.io/json"
)

// benchParameterValues is a mix of parameter values seen in practice:
// identifiers, templates, numbers and booleans held as strings, JSON
// payloads, and the occasional HTML-sensitive or non-ASCII character.
var benchParameterValues = []string{
	"hello-world",
	"{{inputs.parameters.message}}",
	"42",
	"3.14",
	"true",
	"",
	`{"key": "value", "items": [1, 2, 3]}`,
	"s3://my-bucket/path/to/artifact.tgz",
	"a && b > c",
	"héllo wörld",
}

func benchParameters(prefix string, n int) []Parameter {
	params := make([]Parameter, n)
	for i := range params {
		value := AnyString(benchParameterValues[i%len(benchParameterValues)])
		params[i] = Parameter{Name: fmt.Sprintf("%s-%d", prefix, i), Value: &value}
		if i%4 == 0 {
			def := AnyString("default")
			params[i].Default = &def
			params[i].Enum = []AnyString{"default", "a", "b"}
		}
	}
	return params
}

func benchNodeStatus(id string, params int) NodeStatus {
	started := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	return NodeStatus{
		ID:           id,
		Name:         "my-workflow[0]." + id,
		DisplayName:  id,
		Type:         NodeTypePod,
		TemplateName: "main",
		Phase:        NodeSucceeded,
		BoundaryID:   "my-workflow",
		StartedAt:    started,
		FinishedAt:   started,
		Inputs:       &Inputs{Parameters: benchParameters("in", params)},
		Outputs:      &Outputs{Parameters: benchParameters("out", params)},
		Children:     []string{id + "-child"},
	}
}

// benchWorkflow builds a workflow-sized object: templates declaring input
// parameters and a status with many nodes carrying inputs and outputs.
func benchWorkflow(templates, nodes, params int) *Workflow {
	wf := &Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "my-workflow", Namespace: "argo"},
		Spec: WorkflowSpec{
			Entrypoint: "main",
			Arguments:  Arguments{Parameters: benchParameters("arg", params)},
		},
		Status: WorkflowStatus{Phase: WorkflowRunning, Nodes: Nodes{}},
	}
	for i := range templates {
		wf.Spec.Templates = append(wf.Spec.Templates, Template{
			Name:   fmt.Sprintf("template-%d", i),
			Inputs: Inputs{Parameters: benchParameters("in", params)},
		})
	}
	for i := range nodes {
		id := fmt.Sprintf("my-workflow-%d", i)
		wf.Status.Nodes[id] = benchNodeStatus(id, params)
	}
	return wf
}

func BenchmarkAnyStringUnmarshalJSON(b *testing.B) {
	for _, tc := range []struct{ name, in string }{
		{"string", `"hello-world"`},
		{"escaped string", `"{\"key\": \"value\", \"items\": [1, 2, 3]}"`},
		{"number", `881217801864`},
		{"bool", `true`},
	} {
		b.Run(tc.name, func(b *testing.B) {
			in := []byte(tc.in)
			b.ReportAllocs()
			for b.Loop() {
				var v AnyString
				if err := v.UnmarshalJSON(in); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkAnyStringMarshalJSON(b *testing.B) {
	for _, tc := range []struct{ name, in string }{
		{"plain", "hello-world"},
		{"quotes", `{"key": "value", "items": [1, 2, 3]}`},
		{"html", "a && b > c"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			v := AnyString(tc.in)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := v.MarshalJSON(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// benchmarkJSONPaths runs the JSON paths an API object takes through Argo:
// stdlib encode/decode (client-go request bodies, node status compression
// and offload, the archive, the API server), sigs.k8s.io/json (client-go
// typed decode) and the unstructured converter (the controller's informer
// objects; it converts string values directly without calling UnmarshalJSON,
// so only non-string parameter values reach AnyString there).
func benchmarkJSONPaths[T any](b *testing.B, obj *T) {
	data, err := json.Marshal(obj)
	if err != nil {
		b.Fatal(err)
	}
	un, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		b.Fatal(err)
	}
	b.Run("Marshal", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := json.Marshal(obj); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Unmarshal", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var out T
			if err := json.Unmarshal(data, &out); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("UnmarshalK8s", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var out T
			if err := kjson.UnmarshalCaseSensitivePreserveInts(data, &out); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("FromUnstructured", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var out T
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(un, &out); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkAnyStringNodeStatus(b *testing.B) {
	node := benchNodeStatus("my-workflow-1", 20)
	benchmarkJSONPaths(b, &node)
}

func BenchmarkAnyStringWorkflow(b *testing.B) {
	benchmarkJSONPaths(b, benchWorkflow(20, 200, 5))
}
