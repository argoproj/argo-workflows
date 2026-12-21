package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

// newHTTPThenHarness is newActorHarness for a workflow that has not started,
// so that its first operation validates it, which stores the templates its
// steps and DAG tasks refer to. The workflow runs an HTTP step, whose
// operation creates argo-agent, and then the steps given; spec and templates
// are added to its spec.
func newHTTPThenHarness(t *testing.T, steps, spec, templates string) *actorHarness {
	t.Helper()
	return newReferencingHarness(t, `
metadata: {name: actors, namespace: default, uid: actors-uid}
spec:
  entrypoint: main
`+spec+`
  templates:
  - name: main
    steps:
    - - name: http
        template: http
`+steps+`
  - name: http
    http: {url: https://example.com}
`+templates)
}

// newReferencingHarness stores manifest with the WorkflowTemplates and the
// ClusterWorkflowTemplate it may refer to.
func newReferencingHarness(t *testing.T, manifest string) *actorHarness {
	t.Helper()
	return newActorHarness(t, manifest,
		wfv1.MustUnmarshalWorkflowTemplate(`
metadata: {name: shared, namespace: default}
spec:
  templates:
  - name: actor
    actor: {image: "`+actorImage+`", command: ["true"]}
  - name: pod
    container: {image: my/image, command: ["true"]}
`),
		wfv1.MustUnmarshalWorkflowTemplate(`
metadata: {name: nested, namespace: default}
spec:
  templates:
  - name: main
    dag:
      tasks:
      - name: cluster
        templateRef: {name: cluster-nested, template: main, clusterScope: true}
`),
		wfv1.MustUnmarshalClusterWorkflowTemplate(`
metadata: {name: cluster-nested}
spec:
  templates:
  - name: main
    steps:
    - - name: shared
        templateRef: {name: shared, template: actor}
`),
		wfv1.MustUnmarshalWorkflowTemplate(`
metadata: {name: whole, namespace: default}
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: http
        template: http
    - - name: later
        templateRef: {name: shared, template: actor}
  - name: http
    http: {url: https://example.com}
`))
}

// endHTTPStep gives the HTTP step the result argo-agent reports.
func (h *actorHarness) endHTTPStep() {
	h.t.Helper()
	h.endTaskSetNode("http")
}

// endTaskSetNode gives the HTTP node of display name name the result
// argo-agent reports.
func (h *actorHarness) endTaskSetNode(name string) {
	h.t.Helper()
	ts := h.taskSet()
	id := h.node(name).ID
	ts.Status.Nodes = map[string]wfv1.NodeResult{id: {Phase: wfv1.NodeSucceeded}}
	updated, err := h.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(ts.Namespace).Update(h.ctx(), ts, metav1.UpdateOptions{})
	require.NoError(h.t, err)
	waitForInformer(h.ctx(), h.controller.wfTaskSetInformer.Informer(), updated, func(obj any) bool {
		_, ok := obj.(*wfv1.WorkflowTaskSet).Status.Nodes[id]
		return ok
	})
}

const inlineActor = `inline: {actor: {image: "` + actorImage + `", command: ["true"]}}`

// The argo-agent an HTTP step creates serves actors if a later step refers to
// an actor template, as validation has stored the template by then.
func TestAgentPodServesActorsOfLaterSteps(t *testing.T) {
	later := func(step string) func(*testing.T) *actorHarness {
		return func(t *testing.T) *actorHarness {
			return newHTTPThenHarness(t, "    - - name: later\n        "+step, "", "")
		}
	}
	for name, newHarness := range map[string]func(*testing.T) *actorHarness{
		"TemplateRef":        later("templateRef: {name: shared, template: actor}"),
		"NestedTemplateRefs": later("templateRef: {name: nested, template: main}"),
		"ClusterTemplateRef": later("templateRef: {name: cluster-nested, template: main, clusterScope: true}"),
		"WorkflowTemplateRef": func(t *testing.T) *actorHarness {
			return newReferencingHarness(t, `
metadata: {name: actors, namespace: default, uid: actors-uid}
spec:
  workflowTemplateRef: {name: whole}
`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.reconcile()
			assert.True(t, agentServesActors(h.agentPod()))
		})
	}
}

// As above, for actor templates written inline in the workflow itself, which
// have no template of their own in its spec or status.
func TestAgentPodServesInlineActors(t *testing.T) {
	for name, steps := range map[string]string{
		"Step": "    - - name: later\n        " + inlineActor,
		"DAGTask": `    - - name: later
        inline:
          dag:
            tasks:
            - name: task
              ` + inlineActor,
		"NestedSteps": `    - - name: later
        inline:
          steps:
          - - name: inner
              ` + inlineActor,
	} {
		t.Run(name, func(t *testing.T) {
			h := newHTTPThenHarness(t, steps, "", "")
			h.reconcile()
			assert.True(t, agentServesActors(h.agentPod()))
		})
	}
}

// Neither inline templates nor another template of a WorkflowTemplate that
// also has an actor template make argo-agent serve actors.
func TestAgentPodWithoutActorTemplateReached(t *testing.T) {
	h := newReferencingHarness(t, `
metadata: {name: actors, namespace: default, uid: actors-uid}
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: http
        inline: {http: {url: https://example.com}}
    - - name: pod
        templateRef: {name: shared, template: pod}
`)
	h.reconcile()
	require.Equal(t, wfv1.WorkflowRunning, h.stored().Status.Phase, h.stored().Status.Message)
	assert.False(t, agentServesActors(h.agentPod()))
}

// Steps whose actor template comes from references, or is inline, run on the
// argo-agent an earlier HTTP step created.
func TestActorStepAfterHTTPStep(t *testing.T) {
	for name, tc := range map[string]struct{ step, node string }{
		"TemplateRef": {"templateRef: {name: nested, template: main}", "shared"},
		"Inline":      {inlineActor, "later"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHTTPThenHarness(t, "    - - name: later\n        "+tc.step, "", "")
			h.reconcile()
			agent := h.agentPod()
			h.endHTTPStep()
			node := h.runStep(tc.node)
			assert.Equal(t, wfv1.NodeSucceeded, node.Phase, node.Message)
			assert.Equal(t, agent.Spec, h.agentPod().Spec, "the HTTP step's argo-agent runs it")
		})
	}
}

// Validation does not resolve a hook's templateRef, but does one in a step of a
// local template the hook runs, so argo-agent serves actors from creation.
func TestActorHookThroughLocalTemplate(t *testing.T) {
	for name, tc := range map[string]struct{ steps, spec string }{
		"StepHook":     {"        hooks: {exit: {template: through-reference}}", ""},
		"WorkflowHook": {"", "  hooks: {exit: {template: through-reference}}"},
		"OnExit":       {"", "  onExit: through-reference"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHTTPThenHarness(t, tc.steps, tc.spec, `
  - name: through-reference
    steps:
    - - name: hooked
        templateRef: {name: shared, template: actor}
`)
			h.reconcile()
			require.True(t, agentServesActors(h.agentPod()))
			h.endHTTPStep()
			node := h.runStep("hooked")
			assert.Equal(t, wfv1.NodeSucceeded, node.Phase, node.Message)
		})
	}
}

// argo-agent is replaced by one that serves actors when a step needs an actor
// template that validation did not find, as a hook's templateRef names it, or a
// templateRef with a variable, so the HTTP step's argo-agent does not serve
// actors.
func TestActorStepReplacesAgentPod(t *testing.T) {
	const ref = "templateRef: {name: shared, template: actor}"
	for name, tc := range map[string]struct{ steps, spec, node string }{
		"StepExitHook": {"        hooks: {exit: {" + ref + "}}", "", "http.onExit"},
		"StepHook":     {`        hooks: {done: {expression: 'steps["http"].status == "Succeeded"', ` + ref + "}}", "", "http.hooks.done"},
		"WorkflowHook": {"", "  hooks: {exit: {" + ref + "}}", "actors.onExit"},
		"Variable":     {"    - - name: later\n        templateRef: {name: \"{{item}}\", template: actor}\n        withItems: [shared]", "", "later(0:shared)"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHTTPThenHarness(t, tc.steps, tc.spec, "")
			h.reconcile()
			old := h.agentPod()
			require.False(t, agentServesActors(old))
			h.endHTTPStep()
			h.replaceAgentPod(tc.node, old.Name)
			node := h.runStep(tc.node)
			assert.Equal(t, wfv1.NodeSucceeded, node.Phase, node.Message)
			assert.True(t, agentServesActors(h.agentPod()))
		})
	}
}

// replaceAgentPod reconciles until argo-agent, the pod name, is queued for
// deletion, as the actor node of display name actorNode waits for another, and
// deletes it.
func (h *actorHarness) replaceAgentPod(actorNode, name string) {
	h.t.Helper()
	for range 4 {
		h.reconcile()
	}
	node := h.node(actorNode)
	require.Equal(h.t, wfv1.NodePending, node.Phase, node.Message)
	require.True(h.t, h.agentPodReplaced(), node.Message)
	require.True(h.t, h.controller.PodController.TestingProcessNextItem(h.ctx()))
	waitForPodGone(h.ctx(), h.t, h.woc, name)
}

// agentPodReplaced reports whether argo-agent is queued for deletion so that
// another is created.
func (h *actorHarness) agentPodReplaced() bool {
	h.t.Helper()
	pod := h.agentPod()
	return h.controller.PodController.TestingCleanupQueued(pod.Namespace + "/" + pod.Name + "/deletePodByUID/" + string(pod.UID))
}

// argo-agent is not replaced while an HTTP step runs, which would run its
// request again: the actor step waits.
func TestAgentPodKeptWhileHTTPStepRuns(t *testing.T) {
	h := newHTTPThenHarness(t, `    - - name: later
        templateRef: {name: "{{item}}", template: actor}
        withItems: [shared]
      - name: slow
        template: http`, "", "")
	h.reconcile()
	old := h.agentPod()
	h.endHTTPStep()
	for range 4 {
		h.reconcile()
	}
	later := h.node("later(0:shared)")
	assert.Equal(t, wfv1.NodePending, later.Phase, later.Message)
	assert.Contains(t, later.Message, "no HTTP or plugin step is running")
	assert.False(t, h.agentPodReplaced())

	h.endTaskSetNode("slow")
	h.replaceAgentPod("later(0:shared)", old.Name)
	assert.Equal(t, wfv1.NodeSucceeded, h.runStep("later(0:shared)").Phase)
}

// A workflow that only might run an actor step keeps the argo-agent its HTTP
// step created: one that serves actors needs the namespace's trust bundle.
func TestAgentPodOfHTTPWorkflowWithVariableRef(t *testing.T) {
	h := newHTTPThenHarness(t, `    - - name: later
        templateRef: {name: "{{item}}", template: pod}
        withItems: [shared]`, "", "")
	h.reconcile()
	h.endHTTPStep()
	for range 4 {
		h.reconcile()
	}
	require.NotNil(t, h.node("later(0:shared)"))
	assert.False(t, agentServesActors(h.agentPod()))
	assert.False(t, h.agentPodReplaced())
}

// A step that waits for a lock has no task, so it doesn't keep argo-agent: the
// actor step that waits for another argo-agent may hold the lock.
func TestAgentTaskRunning(t *testing.T) {
	waiting := &wfv1.NodeSynchronizationStatus{Waiting: "default/Mutex/m"}
	for name, tc := range map[string]struct {
		node wfv1.NodeStatus
		want bool
	}{
		"HTTP":        {wfv1.NodeStatus{Type: wfv1.NodeTypeHTTP, Phase: wfv1.NodePending}, true},
		"Plugin":      {wfv1.NodeStatus{Type: wfv1.NodeTypePlugin, Phase: wfv1.NodeRunning}, true},
		"EndedHTTP":   {wfv1.NodeStatus{Type: wfv1.NodeTypeHTTP, Phase: wfv1.NodeFailed}, false},
		"WaitingHTTP": {wfv1.NodeStatus{Type: wfv1.NodeTypeHTTP, Phase: wfv1.NodePending, SynchronizationStatus: waiting}, false},
		"Actor":       {wfv1.NodeStatus{Type: wfv1.NodeTypeActor, Phase: wfv1.NodePending}, false},
		"Pod":         {wfv1.NodeStatus{Type: wfv1.NodeTypePod, Phase: wfv1.NodeRunning}, false},
	} {
		t.Run(name, func(t *testing.T) {
			woc := &wfOperationCtx{wf: &wfv1.Workflow{Status: wfv1.WorkflowStatus{Nodes: wfv1.Nodes{"n": tc.node}}}}
			assert.Equal(t, tc.want, woc.agentTaskRunning())
		})
	}
}
