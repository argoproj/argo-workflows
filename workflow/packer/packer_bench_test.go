package packer

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// benchWorkflow builds a workflow with the given number of pod nodes, and
// templates whose script sources add up to roughly specBytes of JSON.
func benchWorkflow(nodes, specBytes int) *wfv1.Workflow {
	wf := &wfv1.Workflow{
		Spec:   wfv1.WorkflowSpec{Entrypoint: "main"},
		Status: wfv1.WorkflowStatus{Phase: wfv1.WorkflowRunning, Nodes: wfv1.Nodes{}},
	}
	wf.Name = "bench"
	wf.Namespace = "argo"
	const sourceLen = 1024
	for i := range specBytes / sourceLen {
		wf.Spec.Templates = append(wf.Spec.Templates, wfv1.Template{
			Name:   fmt.Sprintf("template-%d", i),
			Script: &wfv1.ScriptTemplate{Source: strings.Repeat("x", sourceLen)},
		})
	}
	for i := range nodes {
		id := fmt.Sprintf("bench-%d", i)
		wf.Status.Nodes[id] = wfv1.NodeStatus{
			ID:           id,
			Name:         "bench[0].step-" + id,
			DisplayName:  id,
			Type:         wfv1.NodeTypePod,
			TemplateName: "whalesay",
			Phase:        wfv1.NodeSucceeded,
			Message:      "ok",
			BoundaryID:   "bench",
			Inputs:       &wfv1.Inputs{Parameters: []wfv1.Parameter{{Name: "msg", Value: wfv1.AnyStringPtr("hello world")}}},
			Children:     []string{"a", "b"},
		}
	}
	return wf
}

// benchCases are sized against the default MAX_WORKFLOW_SIZE of 1MiB.
func benchCases(b *testing.B) []struct {
	name string
	wf   *wfv1.Workflow
} {
	cases := []struct {
		name string
		wf   *wfv1.Workflow
	}{
		// a typical small workflow
		{"Small", benchWorkflow(20, 0)},
		// just under the limit: the largest workflow that is not compressed
		{"NearLimit", benchWorkflow(3300, 0)},
		// over the limit, compresses to under it
		{"OverLimit", benchWorkflow(10000, 0)},
		// over the limit even once its nodes are compressed
		{"TooLarge", benchWorkflow(10000, 2*1024*1024)},
	}
	for _, c := range cases {
		data, err := json.Marshal(c.wf)
		if err != nil {
			b.Fatal(err)
		}
		b.Logf("%s: %d bytes", c.name, len(data))
	}
	return cases
}

func BenchmarkIsLargeWorkflow(b *testing.B) {
	for _, c := range benchCases(b) {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := IsLargeWorkflow(c.wf); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCompressWorkflowIfNeeded(b *testing.B) {
	ctx := logging.TestContext(b.Context())
	for _, c := range benchCases(b) {
		b.Run(c.name, func(b *testing.B) {
			nodes := c.wf.Status.Nodes
			b.ReportAllocs()
			for b.Loop() {
				err := CompressWorkflowIfNeeded(ctx, c.wf)
				if err != nil && !IsTooLargeError(err) {
					b.Fatal(err)
				}
				c.wf.Status.Nodes = nodes
				c.wf.Status.CompressedNodes = ""
			}
		})
	}
}
