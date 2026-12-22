package controller

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
)

// withParallelism sets the workflow's spec.parallelism.
func withParallelism(manifest string, parallelism int) string {
	return strings.Replace(manifest, "  entrypoint: main\n", fmt.Sprintf("  entrypoint: main\n  parallelism: %d\n", parallelism), 1)
}

// fanOut is a workflow whose DAG runs the tasks given in parallel, with
// dagFields as its template's other fields.
func fanOut(dagFields string, tasks ...string) string {
	return actorWorkflow(`
  - name: main
` + dagFields + `
    dag:
      tasks:
      - ` + strings.Join(tasks, "\n      - ") + `
  - name: own
    actor:
      image: ` + actorImage + `
      command: [true]
  - name: retried
    retryStrategy:
      limit: 2
    actor:
      image: ` + actorImage + `
      command: [true]
  - name: keyed
    inputs:
      parameters:
      - name: key
    actor:
      key: "{{inputs.parameters.key}}"
      image: ` + actorImage + `
      command: [true]
  - name: nested
    steps:
    - - {name: inner, template: own}
  - name: pod
    container:
      image: argoproj/argosay:v2
`)
}

// actorsOfUnendedSteps counts the actors created for, or running for, a
// step that has not ended.
func (h *actorHarness) actorsOfUnendedSteps() int {
	h.t.Helper()
	wf := h.stored()
	n := 0
	for _, rec := range wf.Status.Actors {
		if node, err := wf.Status.Nodes.Get(rec.LastNodeID); err == nil && actorInUse(&rec) && !node.Fulfilled() {
			n++
		}
	}
	return n
}

// runToEnd reconciles until the workflow ends, handing out each offered task
// and completing it with the phase outcome gives it. It checks that no more
// than limit steps have an actor at once.
func (h *actorHarness) runToEnd(limit int, outcome func(node wfv1.NodeStatus) wfv1.NodePhase) {
	h.t.Helper()
	for range 60 {
		h.reconcile()
		require.LessOrEqual(h.t, h.actorsOfUnendedSteps(), limit, "steps with an actor at once")
		wf := h.stored()
		if wf.Status.Fulfilled() {
			return
		}
		h.readyAgentIfCreated()
		for _, node := range wf.Status.Nodes {
			if node.ActorTask != nil && !node.Fulfilled() {
				h.handOut(node.ID)
				h.complete(node.ID, outcome(node), "")
			}
		}
	}
	require.FailNow(h.t, "the workflow did not end", "%v", h.stored().Status.Nodes)
}

func allActorsSucceed(wfv1.NodeStatus) wfv1.NodePhase { return wfv1.NodeSucceeded }

// spec.parallelism limits the actors created and started, not only the tasks
// handed out, and the steps holding the slots run to their end.
func TestActorParallelism(t *testing.T) {
	tests := map[string][]string{
		"own":           {"{name: a0, template: own}", "{name: a1, template: own}", "{name: a2, template: own}"},
		"retryStrategy": {"{name: a0, template: retried}", "{name: a1, template: retried}", "{name: a2, template: retried}"},
		"nested":        {"{name: a0, template: nested}", "{name: a1, template: nested}", "{name: a2, template: nested}"},
		"keyed": {
			"{name: a0, template: keyed, arguments: {parameters: [{name: key, value: k0}]}}",
			"{name: a1, template: keyed, arguments: {parameters: [{name: key, value: k1}]}}",
			"{name: a2, template: keyed, arguments: {parameters: [{name: key, value: k2}]}}",
		},
		"keyed in order": {
			"{name: a0, template: keyed, arguments: {parameters: [{name: key, value: k0}]}}",
			"{name: a1, depends: a0, template: keyed, arguments: {parameters: [{name: key, value: k0}]}}",
			"{name: a2, template: keyed, arguments: {parameters: [{name: key, value: k2}]}}",
		},
	}
	for name, tasks := range tests {
		for _, limit := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/%d", name, limit), func(t *testing.T) {
				h := newActorHarness(t, withParallelism(fanOut("", tasks...), limit))
				h.runToEnd(limit, allActorsSucceed)
				assert.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
			})
		}
	}
}

// A failed attempt gives its slot up, and the next attempt takes one.
func TestActorParallelismRetries(t *testing.T) {
	h := newActorHarness(t, withParallelism(fanOut("", "{name: a0, template: retried}", "{name: a1, template: retried}"), 1))
	h.runToEnd(1, func(node wfv1.NodeStatus) wfv1.NodePhase {
		if strings.HasSuffix(node.Name, "(0)") {
			return wfv1.NodeFailed
		}
		return wfv1.NodeSucceeded
	})
	assert.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
	assert.Equal(t, wfv1.NodeSucceeded, h.node("a0(1)").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, h.node("a1(1)").Phase)
}

// A template's own parallelism limits the steps beneath it in the same way.
func TestActorTemplateParallelism(t *testing.T) {
	for _, task := range []string{"own", "retried", "nested"} {
		t.Run(task, func(t *testing.T) {
			h := newActorHarness(t, fanOut("    parallelism: 1", "{name: a0, template: "+task+"}", "{name: a1, template: "+task+"}"))
			h.runToEnd(1, allActorsSucceed)
			assert.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
		})
	}
}

// Once a step has failed, failFast starts no other step, but the one whose
// actor is starting runs to its end, and the template then fails.
func TestActorFailFast(t *testing.T) {
	h := newActorHarness(t, withParallelism(fanOut("    failFast: true", "{name: a0, template: own}", "{name: a1, template: own}", "{name: a2, template: own}"), 2))
	h.readyForStarts()
	failed := false
	h.runToEnd(2, func(wfv1.NodeStatus) wfv1.NodePhase {
		if !failed {
			failed = true
			return wfv1.NodeFailed
		}
		return wfv1.NodeSucceeded
	})
	wf := h.stored()
	assert.Equal(t, wfv1.WorkflowFailed, wf.Status.Phase)
	ended := map[wfv1.NodePhase]int{}
	for _, node := range wf.Status.Nodes {
		if node.Type == wfv1.NodeTypeActor {
			ended[node.Phase]++
		}
	}
	assert.Equal(t, map[wfv1.NodePhase]int{wfv1.NodeFailed: 1, wfv1.NodeSucceeded: 1}, ended)
}

// A step that holds a slot does not let another start, whether pod or actor.
func TestActorParallelismWithPods(t *testing.T) {
	h := newActorHarness(t, withParallelism(fanOut("", "{name: a0, template: own}", "{name: pod, template: pod}"), 1))
	h.readyForStarts()
	h.reconcile()
	require.NotNil(t, h.node("a0").ActorTask)
	assert.Nil(t, h.stored().Status.Nodes.FindByDisplayName("pod"))
	a0 := h.node("a0")
	h.handOut(a0.ID)
	h.complete(a0.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	assert.Equal(t, wfv1.NodePending, h.node("pod").Phase)
	makePodsPhase(h.ctx(), h.woc, apiv1.PodSucceeded)
	h.reconcile()
	assert.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
}

// With the limit reached by a step whose task is out, an argo-agent pod that
// has failed is still replaced: nothing else would end the step.
func TestActorAgentPodRecreatedAtParallelismLimit(t *testing.T) {
	h := newActorHarness(t, withParallelism(fanOut("", "{name: a0, template: own}", "{name: a1, template: own}"), 1), pollHourly)
	h.readyForStarts()
	h.reconcile()
	a0 := h.node("a0")
	require.NotNil(t, a0.ActorTask)
	h.handOut(a0.ID)
	h.reconcile()

	pods := h.controller.kubeclientset.CoreV1().Pods("default")
	old := h.agentPod()
	old.Status.Phase = apiv1.PodFailed
	failed, err := pods.Update(h.ctx(), old, metav1.UpdateOptions{})
	require.NoError(t, err)
	waitForInformer(h.ctx(), h.controller.PodController.TestingPodInformer(), failed, func(obj any) bool {
		return obj.(*apiv1.Pod).Status.Phase == apiv1.PodFailed
	})
	h.reconcile()
	assert.True(t, h.controller.PodController.TestingCleanupQueued("default/"+old.Name+"/deletePodByUID/"+string(old.UID)), "the failed pod is deleted")
	require.NoError(t, pods.Delete(h.ctx(), old.Name, metav1.DeleteOptions{}))
	waitForPodGone(h.ctx(), t, h.woc, old.Name)
	h.reconcile()
	assert.True(t, agentServesActors(h.agentPod()), "and replaced")
	assert.Equal(t, wfv1.NodeRunning, h.node("a0").Phase)
}

// With the limit reached by a step whose task could not be written to the
// task set, the next operation offers it again.
func TestActorTaskOfferedAgainAtParallelismLimit(t *testing.T) {
	h := newActorHarness(t, withParallelism(fanOut("", "{name: a0, template: own}", "{name: a1, template: own}"), 1), pollHourly)
	h.readyForStarts()
	fails := true
	h.controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("*", "workflowtasksets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if fails && (action.GetVerb() == "create" || action.GetVerb() == "patch") {
			return true, nil, errors.New("the write failed")
		}
		return false, nil, nil
	})
	h.reconcile()
	a0 := h.node("a0")
	require.NotNil(t, a0.ActorTask)
	fails = false
	h.reconcile()
	assert.True(t, h.offered(a0.ID))
}

// A workflow-level hook held back by the limit waits for a slot: it does not
// fail the workflow, and the step holding the slot goes on.
func TestActorParallelismHoldsWorkflowHookBack(t *testing.T) {
	manifest := strings.Replace(withParallelism(fanOut("", "{name: a0, template: own}"), 1), "  templates:\n", `  hooks:
    running:
      expression: "true"
      template: own
  templates:
`, 1)
	h := newActorHarness(t, manifest)
	h.runToEnd(1, allActorsSucceed)
	assert.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase, h.stored().Status.Message)
	assert.Equal(t, wfv1.NodeSucceeded, h.node("a0").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, h.node("actors.hooks.running").Phase)
}

// A workflow hook held back by the limit doesn't hold the other hooks back:
// the one whose actor has the slot goes on to its end, which frees it.
func TestActorParallelismHeldHookLetsOthersGoOn(t *testing.T) {
	hooks := `  hooks:
    actor:
      expression: "true"
      template: own
`
	// Hooks run in no fixed order: with many held back, one comes before the
	// actor's.
	const held = 8
	for i := range held {
		hooks += fmt.Sprintf("    held-%d:\n      expression: workflow.status == \"Succeeded\"\n      template: pod\n", i)
	}
	h := newActorHarness(t, strings.Replace(withParallelism(actorWorkflow(`
  - name: main
    suspend: {}
  - name: pod
    container:
      image: argoproj/argosay:v2
  - name: own
    actor:
      image: `+actorImage+`
      command: [true]
`), 1), "  templates:\n", hooks+"  templates:\n", 1))
	h.reconcileOnce()
	require.Equal(t, wfv1.NodePending, h.node("actors.hooks.actor").Phase)
	h.updateStored(func(wf *wfv1.Workflow) {
		entry := wf.Status.Nodes.FindByDisplayName("actors")
		entry.Phase = wfv1.NodeSucceeded
		wf.Status.Nodes[entry.ID] = *entry
	})
	require.NotNil(t, h.dispatch("actors.hooks.actor").ActorTask)
	hookPods := func() int {
		t.Helper()
		pods, err := listPods(h.ctx(), h.woc)
		require.NoError(t, err)
		return len(slices.DeleteFunc(pods.Items, func(p apiv1.Pod) bool { return p.Name == h.woc.getAgentPodName() }))
	}
	assert.Zero(t, hookPods(), "the held hooks wait for the slot")
	h.runStep("actors.hooks.actor")
	h.reconcile()
	assert.Equal(t, 1, hookPods(), "one of the held hooks has the freed slot")
}

// An exit handler's actor takes a slot like any other step's.
func TestActorParallelismExitHandler(t *testing.T) {
	manifest := strings.Replace(withParallelism(fanOut("    parallelism: 1", "{name: a0, template: own}", "{name: a1, template: own}"), 1), "  entrypoint: main\n", "  entrypoint: main\n  onExit: main\n", 1)
	h := newActorHarness(t, manifest)
	h.runToEnd(1, allActorsSucceed)
	assert.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
	assert.Len(t, h.stored().Status.Nodes.Filter(func(n wfv1.NodeStatus) bool { return n.DisplayName == "a0" }), 2)
}

// A step deeper in a template that a limit holds back does not start, however
// it is nested, while an actor step there that has claimed its actor still
// gets its task and runs to its end. Once nothing holds the template back,
// the nested step starts.
func TestActorHoldReachesNestedSteps(t *testing.T) {
	const inner = `
    dag:
      tasks:
      - {name: long, template: own}
      - {name: short, template: own}
      - {name: next, depends: short, template: own}
      - {name: nextpod, depends: short, template: pod}
`
	nested := map[string]string{
		"dag": `
  - name: top` + inner,
		"steps in dag": `
  - name: top
    dag:
      tasks:
      - {name: mid, template: mid}
  - name: mid
    steps:
    - - {name: inner, template: inner}
  - name: inner` + inner,
		"retried dag": `
  - name: top
    retryStrategy:
      limit: 2` + inner,
		"retried steps above a dag": `
  - name: top
    retryStrategy:
      limit: 2
    steps:
    - - {name: inner, template: inner}
  - name: inner` + inner,
	}
	// Each hold stops main while the pod hold runs.
	holds := map[string]struct {
		dagFields string
		hold      func(wf *wfv1.Workflow, a0 string)
		failed    bool
	}{
		"failFast": {dagFields: "    failFast: true", failed: true, hold: func(wf *wfv1.Workflow, a0 string) {
			node := wf.Status.Nodes[a0]
			node.Phase = wfv1.NodeFailed
			node.FinishedAt = metav1.Now()
			wf.Status.Nodes[a0] = node
		}},
		"parallelism": {hold: func(wf *wfv1.Workflow, _ string) {
			wf.Spec.Templates[0].Parallelism = new(int64(2))
		}},
	}
	for nesting, templates := range nested {
		for hold, tt := range holds {
			t.Run(nesting+"/"+hold, func(t *testing.T) {
				h := newActorHarness(t, strings.Replace(
					fanOut(tt.dagFields, "{name: a0, template: own}", "{name: hold, template: pod}", "{name: top, template: top}"),
					"\nstatus:", templates+"\nstatus:", 1))
				h.readyForStarts()
				require.Nil(t, h.node("long").ActorTask, "claimed, and waiting for argo-agent")
				h.updateStored(func(wf *wfv1.Workflow) { tt.hold(wf, h.node("a0").ID) })
				long, short := h.dispatch("long"), h.dispatch("short")
				require.NotNil(t, long.ActorTask, "a step that has claimed its actor goes on: %s", long.Message)
				require.NotNil(t, short.ActorTask, short.Message)
				h.handOut(long.ID)
				h.handOut(short.ID)
				h.complete(short.ID, wfv1.NodeSucceeded, "")
				for range 3 {
					h.reconcile()
				}
				require.Equal(t, wfv1.NodeSucceeded, h.node("short").Phase)
				require.Equal(t, wfv1.NodeRunning, h.node("long").Phase)
				assert.Nil(t, h.stored().Status.Nodes.FindByDisplayName("next"), "no new actor beneath a template held back")
				assert.Nil(t, h.stored().Status.Nodes.FindByDisplayName("nextpod"), "no new pod beneath a template held back")
				assert.Equal(t, wfv1.NodeRunning, h.node("actors").Phase)

				makePodsPhase(h.ctx(), h.woc, apiv1.PodSucceeded)
				h.reconcile()
				if tt.failed {
					assert.Equal(t, wfv1.NodeFailed, h.node("actors").Phase)
					assert.Nil(t, h.stored().Status.Nodes.FindByDisplayName("next"))
					return
				}
				h.reconcile()
				assert.NotNil(t, h.stored().Status.Nodes.FindByDisplayName("next"), "the hold is over")
			})
		}
	}
}
