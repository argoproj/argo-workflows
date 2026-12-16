package resource

import (
	"testing"

	"github.com/stretchr/testify/assert"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// TestUpdaterNodeKinds pins that only Pod and Actor nodes contribute their
// own resources duration. Any other finished node gets the sum of its Pod and
// Actor descendants, overwriting what it carried, and an unfinished one is left as
// it is.
func TestUpdaterNodeKinds(t *testing.T) {
	wf := &wfv1.Workflow{}
	ctx := logging.TestContext(t.Context())
	wfv1.MustUnmarshal(`
status:
  nodes:
    root:
      phase: Succeeded
      type: Steps
      children: [http, plugin, ctr, pod, actor, running]
    http:
      phase: Succeeded
      type: HTTP
      resourcesDuration:
        cpu: 5
    plugin:
      phase: Failed
      type: Plugin
      resourcesDuration:
        cpu: 7
    ctr:
      phase: Succeeded
      type: Container
      resourcesDuration:
        cpu: 11
    pod:
      phase: Succeeded
      type: Pod
      resourcesDuration:
        cpu: 1
    actor:
      phase: Succeeded
      type: Actor
      resourcesDuration:
        cpu: 17
    running:
      phase: Running
      type: DAG
      resourcesDuration:
        cpu: 13
      children: [inner]
    inner:
      phase: Succeeded
      type: Pod
      resourcesDuration:
        cpu: 2
`, wf)
	UpdateResourceDurations(ctx, wf)
	nodes := wf.Status.Nodes
	assert.Equal(t, wfv1.ResourcesDuration{}, nodes["http"].ResourcesDuration)
	assert.Equal(t, wfv1.ResourcesDuration{}, nodes["plugin"].ResourcesDuration)
	assert.Equal(t, wfv1.ResourcesDuration{}, nodes["ctr"].ResourcesDuration)
	assert.Equal(t, wfv1.ResourcesDuration{"cpu": 1}, nodes["pod"].ResourcesDuration)
	assert.Equal(t, wfv1.ResourcesDuration{"cpu": 17}, nodes["actor"].ResourcesDuration)
	assert.Equal(t, wfv1.ResourcesDuration{"cpu": 13}, nodes["running"].ResourcesDuration)
	assert.Equal(t, wfv1.ResourcesDuration{"cpu": 20}, nodes["root"].ResourcesDuration)
	assert.Equal(t, wfv1.ResourcesDuration{"cpu": 20}, wf.Status.ResourcesDuration)
}
