package util

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// keptActorWorkflow returns a failed workflow whose steps ran one after
// another: step a, in the actor of key k, succeeded, then step b, a pod,
// failed, and the last step, the one next describes as YAML at the steps'
// indentation, never ran. spec is more fields of the spec.
func keptActorWorkflow(t *testing.T, next, spec string) *wfv1.Workflow {
	t.Helper()
	indent := func(text string, n int) string {
		return strings.ReplaceAll(strings.TrimSpace(text), "\n", "\n"+strings.Repeat(" ", n))
	}
	return wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: wf
spec:
  entrypoint: main
  ` + indent(spec, 2) + `
  templates:
  - name: main
    steps:
    - - name: a
        template: keyed
    - - name: b
        template: pod
    - - ` + indent(next, 8) + `
  - name: pod
    container:
      image: busybox
  - name: keyed
    actor: {key: k, image: busybox, command: [make]}
  - name: own
    actor: {image: busybox, command: [make]}
status:
  phase: Failed
  actors:
  - {name: actor-k, key: k, state: Deleted, stepCount: 1, lastNodeID: wf-a}
  nodes:
    wf: {id: wf, name: wf, type: Steps, templateName: main, phase: Failed, children: [wf-0]}
    wf-0: {id: wf-0, name: "wf[0]", type: StepGroup, boundaryID: wf, phase: Succeeded, children: [wf-a]}
    wf-a:
      id: wf-a
      name: wf[0].a
      displayName: a
      type: Actor
      templateName: keyed
      boundaryID: wf
      phase: Succeeded
      children: [wf-1]
      actorTask: {actorName: actor-k, dispatchedAt: "2026-01-01T00:00:00Z"}
    wf-1: {id: wf-1, name: "wf[1]", type: StepGroup, boundaryID: wf, phase: Failed, children: [wf-b]}
    wf-b: {id: wf-b, name: "wf[1].b", displayName: b, type: Pod, templateName: pod, boundaryID: wf, phase: Failed}
`)
}

const keptRefusal = `re-using actor step "a" would lose the state of its actor key "k". Use argo resubmit without --memoized to run the whole workflow again`

// TestFormulateResubmitWorkflowMemoizedKeepsActorKey checks that a memoized
// resubmit refuses to keep a step that left its state in a keyed actor,
// whatever runs after it: the new workflow has none of the old one's actors.
func TestFormulateResubmitWorkflowMemoizedKeepsActorKey(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	for name, next := range map[string]string{
		"a later step on the key":  "{name: c, template: keyed}",
		"no later step on the key": "{name: c, template: pod}",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := FormulateResubmitWorkflow(ctx, keptActorWorkflow(t, next, ""), true, nil)
			assertBadRequest(t, err, keptRefusal)
		})
	}

	t.Run("without memoized", func(t *testing.T) {
		_, err := FormulateResubmitWorkflow(ctx, keptActorWorkflow(t, "{name: c, template: keyed}", ""), false, nil)
		require.NoError(t, err)
	})

	t.Run("retry keeps the actor, so the next step finds it or fails", func(t *testing.T) {
		_, _, err := FormulateRetryWorkflow(ctx, keptActorWorkflow(t, "{name: c, template: keyed}", ""), false, "", nil)
		require.NoError(t, err)
	})

	t.Run("key that reads as never created", func(t *testing.T) {
		// A record with no steps is of an actor deleted because the step that
		// created it failed: it holds nothing for the next step.
		wf := keptActorWorkflow(t, "{name: c, template: keyed}", "")
		wf.Status.Actors[0].StepCount = 0
		_, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
		require.NoError(t, err)
	})

	t.Run("another actor's record", func(t *testing.T) {
		// Step a ran in an own actor, whose record is gone; the record left is
		// of an actor of a key that a did not use.
		wf := keptActorWorkflow(t, "{name: c, template: own}", "")
		wf.Spec.Templates[0].Steps[0].Steps[0].Template = "own"
		a := wf.Status.Nodes["wf-a"]
		a.TemplateName = "own"
		a.ActorTask.ActorName = "actor-own"
		wf.Status.Nodes["wf-a"] = a
		_, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
		require.NoError(t, err)
	})

	t.Run("step that never got an actor, beside one that did", func(t *testing.T) {
		wf := keptActorWorkflow(t, "{name: c, template: pod}", "")
		a := wf.Status.Nodes["wf-a"]
		a.ActorTask = nil
		wf.Status.Nodes["wf-a"] = a
		_, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
		require.NoError(t, err)
	})

	t.Run("step that never got an actor", func(t *testing.T) {
		wf := keptActorWorkflow(t, "{name: c, template: keyed}", "")
		wf.Status.Actors = nil
		a := wf.Status.Nodes["wf-a"]
		a.ActorTask = nil
		wf.Status.Nodes["wf-a"] = a
		_, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
		require.NoError(t, err)
	})

	t.Run("own actor", func(t *testing.T) {
		wf := keptActorWorkflow(t, "{name: c, template: own}", "")
		wf.Spec.Templates[0].Steps[0].Steps[0].Template = "own"
		a := wf.Status.Nodes["wf-a"]
		a.TemplateName = "own"
		wf.Status.Nodes["wf-a"] = a
		wf.Status.Actors[0].Key = ""
		newWf, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
		require.NoError(t, err)
		assert.True(t, newWf.Status.Nodes.Has(newWf.NodeID(newWf.Name+"[0].a")), "step a is kept")
	})

	t.Run("key used only by the exit handler", func(t *testing.T) {
		// The exit handler is never kept, so it creates its actor again.
		wf := keptActorWorkflow(t, "{name: c, template: pod}", "onExit: keyed")
		a := wf.Status.Nodes["wf-a"]
		exit := *a.DeepCopy()
		exit.ID, exit.Name, exit.DisplayName, exit.BoundaryID, exit.Children = "wf-exit", "wf.onExit", "wf.onExit", "", nil
		wf.Status.Nodes["wf-exit"] = exit
		a.Type, a.TemplateName, a.ActorTask = wfv1.NodeTypePod, "pod", nil
		wf.Status.Nodes["wf-a"] = a
		wf.Spec.Templates[0].Steps[0].Steps[0].Template = "pod"
		_, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
		require.NoError(t, err)
	})
}

// TestFormulateResubmitWorkflowMemoizedTwice resubmits a workflow that is
// itself a memoized resubmit: its status has no actors, and the kept step is
// a placeholder, judged by its template.
func TestFormulateResubmitWorkflowMemoizedTwice(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	// resubmitted is a memoized resubmit of a workflow whose step a, an
	// actor step of template tmpl, was kept, in which step b failed again.
	resubmitted := func(t *testing.T, tmpl string) *wfv1.Workflow {
		t.Helper()
		wf := keptActorWorkflow(t, "{name: c, template: pod}", "")
		wf.Spec.Templates[0].Steps[0].Steps[0].Template = tmpl
		a := wf.Status.Nodes["wf-a"]
		a.TemplateName = tmpl
		wf.Status.Nodes["wf-a"] = a
		wf.Status.Actors[0].Key = ""
		newWf, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
		require.NoError(t, err)
		require.Equal(t, wfv1.NodeTypeSkipped, newWf.Status.Nodes[newWf.NodeID(newWf.Name+"[0].a")].Type, "step a is a placeholder")
		b := wfv1.NodeStatus{Name: newWf.Name + "[1].b", DisplayName: "b", Type: wfv1.NodeTypePod, TemplateName: "pod", BoundaryID: newWf.Name, Phase: wfv1.NodeFailed}
		b.ID = newWf.NodeID(b.Name)
		group := newWf.Status.Nodes[newWf.NodeID(newWf.Name+"[1]")]
		group.Children = []string{b.ID}
		newWf.Status.Nodes[group.ID] = group
		newWf.Status.Nodes[b.ID] = b
		for id, node := range newWf.Status.Nodes {
			if node.Phase == wfv1.NodeRunning {
				node.Phase = wfv1.NodeFailed
				newWf.Status.Nodes[id] = node
			}
		}
		newWf.Status.Phase = wfv1.WorkflowFailed
		return newWf
	}

	t.Run("own actor", func(t *testing.T) {
		_, err := FormulateResubmitWorkflow(ctx, resubmitted(t, "own"), true, nil)
		require.NoError(t, err)
	})

	t.Run("keyed actor", func(t *testing.T) {
		wf := resubmitted(t, "own")
		wf.Spec.Templates[0].Steps[0].Steps[0].Template = "keyed"
		a := wf.Status.Nodes[wf.NodeID(wf.Name+"[0].a")]
		a.TemplateName = "keyed"
		wf.Status.Nodes[a.ID] = a
		_, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
		assertBadRequest(t, err, keptRefusal)
	})

	// A failed actor step that the workflow carried on past, through
	// continueOn, is kept as a failed placeholder, still known as an actor
	// step's when the workflow is resubmitted again.
	t.Run("failed actor step kept through continueOn", func(t *testing.T) {
		wf := keptActorWorkflow(t, "{name: c, template: pod}", "")
		wf.Spec.Templates[0].Steps[0].Steps[0].Template = "own"
		wf.Spec.Templates[0].Steps[0].Steps[0].ContinueOn = &wfv1.ContinueOn{Failed: true}
		a := wf.Status.Nodes["wf-a"]
		a.TemplateName, a.Phase, a.Message = "own", wfv1.NodeFailed, "boom"
		wf.Status.Nodes["wf-a"] = a
		for _, id := range []string{"wf-1", "wf-b"} {
			n := wf.Status.Nodes[id]
			n.Phase = wfv1.NodeSucceeded
			wf.Status.Nodes[id] = n
		}
		wf.Status.Actors[0].Key = ""
		newWf, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
		require.NoError(t, err)
		kept := newWf.Status.Nodes[newWf.NodeID(newWf.Name+"[0].a")]
		assert.Equal(t, wfv1.NodeTypeSkipped, kept.Type)
		assert.Equal(t, wfv1.NodeFailed, kept.Phase)
		assert.Equal(t, memoizedActorStep+": wf-a: boom", kept.Message)

		// Judged by its template, as a placeholder: one with a key is refused.
		newWf.Spec.Templates[0].Steps[0].Steps[0].Template = "keyed"
		kept.TemplateName = "keyed"
		newWf.Status.Nodes[kept.ID] = kept
		b := newWf.Status.Nodes[newWf.NodeID(newWf.Name+"[1].b")]
		b.Type, b.Phase = wfv1.NodeTypePod, wfv1.NodeSucceeded
		newWf.Status.Nodes[b.ID] = b
		for id, node := range newWf.Status.Nodes {
			if node.Phase == wfv1.NodeRunning {
				node.Phase = wfv1.NodeSucceeded
				newWf.Status.Nodes[id] = node
			}
		}
		newWf.Status.Phase = wfv1.WorkflowFailed
		_, err = FormulateResubmitWorkflow(ctx, newWf, true, nil)
		assertBadRequest(t, err, keptRefusal)
	})

	t.Run("template not known", func(t *testing.T) {
		wf := resubmitted(t, "own")
		a := wf.Status.Nodes[wf.NodeID(wf.Name+"[0].a")]
		a.TemplateName = "missing"
		wf.Status.Nodes[a.ID] = a
		_, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
		assertBadRequest(t, err, `re-using actor step "a" would lose the state of its actor, whose template is not known. Use argo resubmit without --memoized to run the whole workflow again`)
	})
}
