package resource

import (
	"testing"

	"github.com/stretchr/testify/assert"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestUpdater(t *testing.T) {
	wf := &wfv1.Workflow{}
	ctx := logging.TestContext(t.Context())
	wfv1.MustUnmarshal(`
status:
  nodes:
    root:
      phase: Succeeded
      children: [pod, dag] 
    pod: 
      phase: Succeeded
      type: Pod
      resourcesDuration: 
        x: 1
      children: [dag]
    dag: 
      phase: Succeeded
      children: [dag-pod]
    dag-pod: 
      phase: Succeeded
      type: Pod
      resourcesDuration: 
        x: 2
`, wf)
	UpdateResourceDurations(ctx, wf)
	assert.Equal(t, wfv1.ResourcesDuration{"x": 2}, wf.Status.Nodes["dag-pod"].ResourcesDuration)
	assert.Equal(t, wfv1.ResourcesDuration{"x": 2}, wf.Status.Nodes["dag"].ResourcesDuration)
	assert.Equal(t, wfv1.ResourcesDuration{"x": 1}, wf.Status.Nodes["pod"].ResourcesDuration)
	assert.Equal(t, wfv1.ResourcesDuration{"x": 3}, wf.Status.Nodes["root"].ResourcesDuration)
	assert.Equal(t, wfv1.ResourcesDuration{"x": 3}, wf.Status.ResourcesDuration)
}

// TestUpdaterActor checks that an actor node counts as a pod node does: its
// own resourcesDuration is kept and adds to its parents and the workflow.
func TestUpdaterActor(t *testing.T) {
	wf := &wfv1.Workflow{}
	ctx := logging.TestContext(t.Context())
	wfv1.MustUnmarshal(`
status:
  nodes:
    root:
      phase: Succeeded
      children: [actor, dag]
    actor:
      phase: Succeeded
      type: Actor
      resourcesDuration:
        cpu: 4
    dag:
      phase: Succeeded
      children: [dag-actor]
    dag-actor:
      phase: Succeeded
      type: Actor
      resourcesDuration:
        cpu: 2
`, wf)
	UpdateResourceDurations(ctx, wf)
	assert.Equal(t, wfv1.ResourcesDuration{"cpu": 4}, wf.Status.Nodes["actor"].ResourcesDuration)
	assert.Equal(t, wfv1.ResourcesDuration{"cpu": 2}, wf.Status.Nodes["dag"].ResourcesDuration)
	assert.Equal(t, wfv1.ResourcesDuration{"cpu": 6}, wf.Status.Nodes["root"].ResourcesDuration)
	assert.Equal(t, wfv1.ResourcesDuration{"cpu": 6}, wf.Status.ResourcesDuration)
}
