package common

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestStepTaskName(t *testing.T) {
	assert.Equal(t, "[0].build", StepTaskName(0, "build"))
	assert.Equal(t, "[12].step-b", StepTaskName(12, "step-b"))
}

func TestTaskNodeName(t *testing.T) {
	for _, tt := range []struct{ boundary, task, node string }{
		{"wf.dag", "build", "wf.dag.build"},
		{"wf.dag", "build(0:x)", "wf.dag.build(0:x)"},
		{"wf.steps", "[1].step-b", "wf.steps[1].step-b"},
		{"", "[1].step-b", "[1].step-b"},
		{"", "build", ".build"},
	} {
		assert.Equal(t, tt.node, TaskNodeName(tt.boundary, tt.task))
	}
}
