package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/cache"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// runningThenCompleted are a running workflow, and the same one completed
// with the finalizers given.
func runningThenCompleted(finalizers ...string) (running, completed *wfv1.Workflow) {
	running = wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: wf-1
  namespace: argo
  resourceVersion: "1"
status:
  phase: Running
`)
	running.Finalizers = finalizers
	completed = running.DeepCopy()
	completed.ResourceVersion = "2"
	completed.Labels = map[string]string{common.LabelKeyCompleted: "true"}
	completed.Status.Phase = wfv1.WorkflowSucceeded
	return running, completed
}

// A completed workflow that only waits for its actors to be deleted, which
// may take until Agent Substrate is back, holds no place in the controller's
// parallelism. One that waits for its artifacts to be deleted keeps its
// place.
func TestActorCleanupHoldsNoParallelism(t *testing.T) {
	for name, tc := range map[string]struct {
		finalizers []string
		holds      bool
	}{
		"actors":                     {[]string{common.FinalizerActors}, false},
		"artifact GC":                {[]string{common.FinalizerArtifactGC}, true},
		"actors and the artifact GC": {[]string{common.FinalizerActors, common.FinalizerArtifactGC}, true},
	} {
		running, completed := runningThenCompleted(tc.finalizers...)
		handlers := func(t *testing.T) (*WorkflowController, cache.ResourceEventHandler) {
			t.Helper()
			ctx := logging.TestContext(t.Context())
			cancel, controller := newController(ctx, func(c *WorkflowController) { c.Config.Parallelism = 1 })
			t.Cleanup(cancel)
			recorder := &recordingInformer{SharedIndexInformer: controller.wfInformer}
			controller.wfInformer = recorder
			_, err := controller.addWorkflowInformerHandlers(ctx)
			require.NoError(t, err)
			return controller, recorder.handlers[0]
		}
		t.Run(name+"/completes", func(t *testing.T) {
			controller, handler := handlers(t)
			handler.OnAdd(unstructuredWorkflow(t, running), false)
			require.True(t, controller.throttler.Admit("argo/wf-1"))
			controller.throttler.Add("argo/wf-2", 0, time.Now())
			require.False(t, controller.throttler.Admit("argo/wf-2"))
			handler.OnUpdate(unstructuredWorkflow(t, running), unstructuredWorkflow(t, completed))
			assert.Equal(t, !tc.holds, controller.throttler.Admit("argo/wf-2"))
		})
		t.Run(name+"/controller restarts", func(t *testing.T) {
			controller, handler := handlers(t)
			handler.OnAdd(unstructuredWorkflow(t, completed), true)
			controller.throttler.Add("argo/wf-2", 0, time.Now())
			assert.Equal(t, !tc.holds, controller.throttler.Admit("argo/wf-2"))
		})
	}
}

// The operation that completes a workflow with actors frees its place in the
// controller's parallelism, though its actors are not deleted yet.
func TestActorCompletionFreesParallelism(t *testing.T) {
	h := newActorHarness(t, keyedSteps, func(c *WorkflowController) { c.Config.Parallelism = 1 })
	throttler := h.controller.throttler
	throttler.Add("default/actors", 0, time.Now())
	require.True(t, throttler.Admit("default/actors"))
	throttler.Add("default/waiting", 0, time.Now())
	h.runStep("create")
	join := h.dispatch("join")
	h.handOut(join.ID)
	h.complete(join.ID, wfv1.NodeSucceeded, "")
	require.False(t, throttler.Admit("default/waiting"))

	h.gate.setOpen(true)
	require.Eventually(t, func() bool {
		// The test's informer follows no writes.
		require.NoError(t, h.controller.wfInformer.GetIndexer().Update(unstructuredWorkflow(t, h.stored())))
		h.controller.wfQueue.Add("default/actors")
		return h.controller.processNextItem(h.ctx()) && h.stored().Status.Fulfilled()
	}, 10*time.Second, time.Millisecond)
	assert.True(t, throttler.Admit("default/waiting"), "the completed workflow's place is free")
	assert.Contains(t, h.stored().Finalizers, common.FinalizerActors, "its actors are yet to be deleted")
}

// A completed workflow's actors are deleted though the controller's
// parallelism is full.
func TestActorCleanupAtFullParallelism(t *testing.T) {
	h := newActorHarness(t, `
metadata:
  name: actors
  namespace: default
  uid: actors-uid
  labels:
    workflows.argoproj.io/completed: "true"
    workflows.argoproj.io/phase: Succeeded
  finalizers: [workflows.argoproj.io/actors]
spec:
  entrypoint: main
  templates:
  - name: main
    actor:
      key: s
      image: `+actorImage+`
      command: [true]
status:
  phase: Succeeded
  actors:
  - {name: a, key: s, scope: argo-default, state: Suspended}
`, func(c *WorkflowController) { c.Config.Parallelism = 1 })
	h.controller.throttler.Add("default/other", 0, time.Now())
	require.True(t, h.controller.throttler.Admit("default/other"))

	h.gate.setOpen(true)
	require.Eventually(t, func() bool {
		return h.controller.processNextItem(h.ctx()) && len(h.stored().Finalizers) == 0
	}, 10*time.Second, time.Millisecond, "the actor is deleted")
	assert.Equal(t, wfv1.ActorDeleted, h.actor("a").State)
	assert.True(t, h.controller.throttler.Admit("default/other"))
}
