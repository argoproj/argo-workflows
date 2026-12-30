package variables_test

import (
	"flag"
	"math"
	"os"
	"slices"
	"strings"
	"testing"

	v "github.com/argoproj/argo-workflows/v4/util/variables"
	_ "github.com/argoproj/argo-workflows/v4/util/variables/keys"
)

// -write regenerates docs/variable-flow/variables.md in-place:
//
//	go test -run TestGenerateMarkdown ./util/variables/ -args -write
var writeDocs = flag.Bool("write", false, "write docs/variable-flow/variables.md")

func TestGenerateMarkdown(t *testing.T) {
	md := v.GenerateMarkdown()
	for _, must := range []string{
		"# Workflow variables catalog",
		"workflow.name", "workflow.parameters.<name>",
		"steps.<name>.outputs.result", "item.<key>", "pod.name",
	} {
		if !strings.Contains(md, must) {
			t.Errorf("generated doc missing %q", must)
		}
	}
	if !*writeDocs {
		return
	}
	if err := os.WriteFile("../../docs/variable-flow/variables.md", []byte(md), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// TestActorMatrixColumn pins which variables the generated matrix marks for an
// actor template, which is a leaf but runs no pod.
func TestActorMatrixColumn(t *testing.T) {
	col := -1
	marked := map[string]bool{}
	for line := range strings.Lines(v.GenerateMarkdown()) {
		cells := strings.Split(line, "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		switch {
		case col < 0:
			col = slices.Index(cells, "actor")
		case len(cells) > col:
			marked[strings.Trim(cells[1], "`")] = cells[col] == "•"
		default:
			// The end of the matrix.
			if len(marked) > 0 {
				col = math.MaxInt
			}
		}
	}
	if len(marked) == 0 {
		t.Fatal("the matrix has no actor column")
	}
	for key, want := range map[string]bool{
		"pod.name":                       false,
		"node.taskName":                  true,
		"node.name":                      true,
		"item":                           true,
		"retries":                        true,
		"lastRetry.exitCode":             true,
		"inputs.parameters.<name>":       true,
		"inputs.artifacts.<name>.path":   true,
		"outputs.artifacts.<name>.path":  true,
		"outputs.parameters.<name>.path": true,
		"status":                         true,
		"steps.name":                     false,
		"cronworkflow.name":              false,
	} {
		if got, ok := marked[key]; !ok || got != want {
			t.Errorf("actor column for %s: marked %v (in the matrix: %v), want %v", key, got, ok, want)
		}
	}
}
