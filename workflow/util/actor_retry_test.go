package util

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/errors"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// actorWorkflow returns a workflow whose DAG runs task prep, which succeeded
// in the actor of key s, then task build, with the given phases and build's
// template: own (an own actor), keyed (key s), fork (a fork of s), or
// retried (an own actor with a retryStrategy, so build is a Retry node with
// one attempt). An own actor's record is dropped once it is deleted, so
// only the keyed actor's is left, with prep's step counted, and build's if it
// is keyed.
func actorWorkflow(t *testing.T, wfPhase wfv1.WorkflowPhase, buildPhase wfv1.NodePhase, buildTemplate string) *wfv1.Workflow {
	t.Helper()
	buildNodes := fmt.Sprintf(`
    wf-build:
      id: wf-build
      name: wf.build
      displayName: build
      type: Actor
      templateName: %s
      boundaryID: wf
      phase: %s
      actorTask:
        actorName: wf-build-actor
        dispatchedAt: "2026-01-01T00:00:00Z"`, buildTemplate, buildPhase)
	if buildTemplate == "retried" {
		buildNodes = fmt.Sprintf(`
    wf-build:
      id: wf-build
      name: wf.build
      displayName: build
      type: Retry
      templateName: retried
      boundaryID: wf
      phase: %[1]s
      children: [wf-build-0]
    wf-build-0:
      id: wf-build-0
      name: wf.build(0)
      displayName: build(0)
      type: Actor
      templateName: retried
      boundaryID: wf
      phase: %[1]s
      nodeFlag:
        retried: true
      actorTask:
        actorName: wf-build-0-actor
        dispatchedAt: "2026-01-01T00:00:00Z"`, buildPhase)
	}
	stepCount := 1
	if buildTemplate == "keyed" {
		stepCount = 2
	}
	return wfv1.MustUnmarshalWorkflow(fmt.Sprintf(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: wf
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: prep
        template: %[1]s
      - name: build
        template: %[2]s
        dependencies: [prep]
  - name: own
    actor:
      image: busybox
      command: [make]
  - name: keyed
    actor:
      key: s
      image: busybox
      command: [make]
  - name: fork
    actor:
      forkFrom: s
      command: [make]
  - name: retried
    retryStrategy:
      limit: 1
    actor:
      image: busybox
      command: [make]
status:
  phase: %[3]s
  actors:
  - name: wf-prep-actor
    key: s
    state: Suspended
    stepCount: %[6]d
  nodes:
    wf:
      id: wf
      name: wf
      type: DAG
      phase: %[3]s
      children: [wf-prep]
    wf-prep:
      id: wf-prep
      name: wf.prep
      displayName: prep
      type: Actor
      templateName: %[1]s
      boundaryID: wf
      phase: %[4]s
      children: [wf-build]
      actorTask:
        actorName: wf-prep-actor
        dispatchedAt: "2026-01-01T00:00:00Z"
%[5]s
`, "keyed", buildTemplate, wfPhase, wfv1.NodeSucceeded, buildNodes, stepCount))
}

// withOwnPrep makes prep of actorWorkflow run in an own actor, whose record
// is gone.
func withOwnPrep(wf *wfv1.Workflow) *wfv1.Workflow {
	wf.Spec.Templates[0].DAG.Tasks[0].Template = "own"
	prep := wf.Status.Nodes["wf-prep"]
	prep.TemplateName = "own"
	wf.Status.Nodes["wf-prep"] = prep
	wf.Status.Actors = nil
	return wf
}

func assertBadRequest(t *testing.T, err error, message string) {
	t.Helper()
	require.Error(t, err)
	assert.Equal(t, message, err.Error())
	var argoErr errors.ArgoError
	require.ErrorAs(t, err, &argoErr)
	assert.Equal(t, errors.CodeBadRequest, argoErr.Code())
}

const rerunRefusal = `re-running actor step "build" with actor.key or actor.forkFrom is not supported. Use argo resubmit to run the workflow again`

func TestFormulateRetryWorkflowActor(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	t.Run("failed own actor step is retried in a new actor", func(t *testing.T) {
		wf := actorWorkflow(t, wfv1.WorkflowFailed, wfv1.NodeFailed, "own")
		newWf, _, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
		require.NoError(t, err)
		assert.False(t, newWf.Status.Nodes.Has("wf-build"), "the failed step is deleted")
		assert.True(t, newWf.Status.Nodes.Has("wf-prep"), "the succeeded step is kept")
		require.Len(t, newWf.Status.Actors, 1, "the keyed actor's record is kept")
		assert.Equal(t, "wf-prep-actor", newWf.Status.Actors[0].Name)
	})

	t.Run("failed own actor step with retryStrategy is retried", func(t *testing.T) {
		wf := actorWorkflow(t, wfv1.WorkflowFailed, wfv1.NodeFailed, "retried")
		newWf, _, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
		require.NoError(t, err)
		assert.False(t, newWf.Status.Nodes.Has("wf-build-0"), "the failed attempt is deleted")
		assert.True(t, newWf.Status.Nodes.Has("wf-prep"), "the succeeded step is kept")
	})

	t.Run("failed keyed actor step", func(t *testing.T) {
		wf := actorWorkflow(t, wfv1.WorkflowError, wfv1.NodeError, "keyed")
		_, _, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
		assertBadRequest(t, err, rerunRefusal)
	})

	t.Run("failed attempt of a keyed actor step is named by its step", func(t *testing.T) {
		wf := actorWorkflow(t, wfv1.WorkflowFailed, wfv1.NodeFailed, "retried")
		wf.GetTemplateByName("retried").Actor.Key = "s" // Actor is a pointer into the workflow
		_, _, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
		assertBadRequest(t, err, rerunRefusal)
	})

	t.Run("step without a display name is named by its node", func(t *testing.T) {
		wf := actorWorkflow(t, wfv1.WorkflowFailed, wfv1.NodeFailed, "keyed")
		build := wf.Status.Nodes["wf-build"]
		build.DisplayName = ""
		wf.Status.Nodes["wf-build"] = build
		_, _, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
		assertBadRequest(t, err, `re-running actor step "wf.build" with actor.key or actor.forkFrom is not supported. Use argo resubmit to run the workflow again`)
	})

	t.Run("failed fork", func(t *testing.T) {
		wf := actorWorkflow(t, wfv1.WorkflowFailed, wfv1.NodeFailed, "fork")
		_, _, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
		assertBadRequest(t, err, rerunRefusal)
	})

	t.Run("restarting a succeeded keyed actor step", func(t *testing.T) {
		wf := actorWorkflow(t, wfv1.WorkflowSucceeded, wfv1.NodeSucceeded, "own")
		_, _, err := FormulateRetryWorkflow(ctx, wf, true, "displayName=prep", nil)
		assertBadRequest(t, err, `re-running actor step "prep" with actor.key or actor.forkFrom is not supported. Use argo resubmit to run the workflow again`)
	})

	t.Run("template not in the workflow", func(t *testing.T) {
		wf := actorWorkflow(t, wfv1.WorkflowSucceeded, wfv1.NodeSucceeded, "own")
		prep := wf.Status.Nodes["wf-prep"]
		prep.TemplateName = "missing"
		wf.Status.Nodes["wf-prep"] = prep
		_, _, err := FormulateRetryWorkflow(ctx, wf, true, "displayName=prep", nil)
		assertBadRequest(t, err, `re-running actor step "prep" with actor.key or actor.forkFrom is not supported. Use argo resubmit to run the workflow again`)
	})

	// An inline template has no name: it is found through the step that holds it.
	for actor, refused := range map[string]bool{
		"{image: busybox, command: [make]}": false,
		"{forkFrom: s, command: [make]}":    true,
	} {
		for name, inline := range map[string]struct{ task, boundary, node string }{
			"DAG task":      {"dag: {tasks: [{name: build, inline: {actor: %s}}]}", "wf", "wf.build"},
			"step":          {"steps: [[{name: other, template: own}], [{name: build, inline: {actor: %s}}]]", "wf", "wf[1].build"},
			"loop":          {"dag: {tasks: [{name: build, withItems: ['a(b'], inline: {actor: %s}}]}", "wf", "wf.build(0:a(b)"},
			"nested inline": {"dag: {tasks: [{name: sub, inline: {steps: [[{name: build, inline: {actor: %s}}]]}}]}", "wf-sub", "wf.sub[0].build"},
		} {
			t.Run(fmt.Sprintf("inline %s %s", name, actor), func(t *testing.T) {
				wf := actorWorkflow(t, wfv1.WorkflowFailed, wfv1.NodeFailed, "own")
				wf.Spec.Templates[0] = wfv1.Template{}
				wfv1.MustUnmarshal("name: main\n"+fmt.Sprintf(inline.task, actor), &wf.Spec.Templates[0])
				root := wf.Status.Nodes["wf"]
				root.TemplateName = "main"
				if inline.boundary == "wf-sub" {
					wf.Status.Nodes["wf-sub"] = wfv1.NodeStatus{ID: "wf-sub", Name: "wf.sub", Type: wfv1.NodeTypeSteps, BoundaryID: "wf", Phase: wfv1.NodeFailed, Children: []string{"wf-build"}}
					root.Children = append(root.Children, "wf-sub")
				}
				wf.Status.Nodes["wf"] = root
				build := wf.Status.Nodes["wf-build"]
				build.TemplateName, build.BoundaryID, build.Name = "", inline.boundary, inline.node
				wf.Status.Nodes["wf-build"] = build
				_, _, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
				if refused {
					assertBadRequest(t, err, rerunRefusal)
					return
				}
				require.NoError(t, err)
			})
		}
	}

	// A retry always runs the exit handler again. One with a key would run
	// again in an actor that holds what its first run left.
	for template, refused := range map[string]bool{"own": false, "keyed": true, "fork": true} {
		t.Run("exit handler "+template, func(t *testing.T) {
			wf := actorWorkflow(t, wfv1.WorkflowFailed, wfv1.NodeFailed, "own")
			wf.Spec.OnExit = template
			wf.Status.Nodes["wf-exit"] = wfv1.NodeStatus{
				ID: "wf-exit", Name: "wf.onExit", DisplayName: "wf.onExit", Type: wfv1.NodeTypeActor, TemplateName: template, Phase: wfv1.NodeSucceeded,
				ActorTask: &wfv1.ActorTaskStatus{ActorName: "wf-prep-actor"},
			}
			_, _, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
			if refused {
				assertBadRequest(t, err, `re-running actor step "wf.onExit" with actor.key or actor.forkFrom is not supported. Use argo resubmit to run the workflow again`)
				return
			}
			require.NoError(t, err)
		})
	}

	// The template is found through the templateRef of the step's node.
	for template, refused := range map[string]bool{"own": false, "keyed": true} {
		t.Run("stored template "+template, func(t *testing.T) {
			wf := actorWorkflow(t, wfv1.WorkflowFailed, wfv1.NodeFailed, "own")
			ref := &wfv1.TemplateRef{Name: "shared", Template: "build"}
			tmpl := wf.GetTemplateByName(template).DeepCopy()
			tmpl.Name = ref.Template
			wf.Status.StoredTemplates = map[string]wfv1.Template{"namespaced/shared/build": *tmpl}
			wf.Spec.Templates[0].DAG.Tasks[1].Template, wf.Spec.Templates[0].DAG.Tasks[1].TemplateRef = "", ref
			build := wf.Status.Nodes["wf-build"]
			build.TemplateName, build.TemplateRef = "", ref
			wf.Status.Nodes["wf-build"] = build
			_, _, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
			if refused {
				assertBadRequest(t, err, rerunRefusal)
				return
			}
			require.NoError(t, err)
		})
	}

	t.Run("restarting a succeeded own actor step is allowed", func(t *testing.T) {
		wf := actorWorkflow(t, wfv1.WorkflowSucceeded, wfv1.NodeSucceeded, "own")
		newWf, _, err := FormulateRetryWorkflow(ctx, wf, true, "displayName=build", nil)
		require.NoError(t, err)
		assert.False(t, newWf.Status.Nodes.Has("wf-build"))
	})

	// A released actor is final, so a retry, which may run any step that
	// uses its key, is refused, even for a step without one.
	t.Run("released actor", func(t *testing.T) {
		wf := actorWorkflow(t, wfv1.WorkflowFailed, wfv1.NodeFailed, "own")
		wf.Status.Actors[0].State = wfv1.ActorReleased
		_, _, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
		assertBadRequest(t, err, `workflow "wf" released the actor of key "s" when it completed (actorGC Retain), and Argo never uses a released actor again. Use argo resubmit to run the workflow again with new actors`)

		wf.Status.Actors[0].State = wfv1.ActorDeleted
		_, _, err = FormulateRetryWorkflow(ctx, wf, false, "", nil)
		require.NoError(t, err)
	})
}

func TestFormulateResubmitWorkflowMemoizedActor(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	t.Run("failed keyed actor step", func(t *testing.T) {
		wf := actorWorkflow(t, wfv1.WorkflowFailed, wfv1.NodeFailed, "keyed")
		_, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
		assertBadRequest(t, err, rerunRefusal)
	})

	t.Run("failed own actor step is resubmitted with placeholders", func(t *testing.T) {
		wf := withOwnPrep(actorWorkflow(t, wfv1.WorkflowFailed, wfv1.NodeFailed, "own"))
		newWf, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
		require.NoError(t, err)
		prep, err := newWf.Status.Nodes.Get(newWf.NodeID(newWf.Name + ".prep"))
		require.NoError(t, err)
		assert.Equal(t, wfv1.NodeTypeSkipped, prep.Type, "a succeeded actor step becomes a placeholder")
		assert.Equal(t, wfv1.NodeSkipped, prep.Phase)
		assert.Nil(t, prep.ActorTask, "the placeholder has no actor")
	})

	t.Run("failed own actor step after a keyed one", func(t *testing.T) {
		wf := actorWorkflow(t, wfv1.WorkflowFailed, wfv1.NodeFailed, "own")
		_, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
		assertBadRequest(t, err, `re-using actor step "prep" would lose the state of its actor key "s". Use argo resubmit without --memoized to run the whole workflow again`)
	})

	t.Run("unfinished own actor step is deleted, not kept", func(t *testing.T) {
		wf := withOwnPrep(actorWorkflow(t, wfv1.WorkflowError, wfv1.NodeRunning, "own"))
		newWf, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
		require.NoError(t, err)
		assert.False(t, newWf.Status.Nodes.Has(newWf.NodeID(newWf.Name+".build")), "the running step is run again")
		assert.True(t, newWf.Status.Nodes.Has(newWf.NodeID(newWf.Name+".prep")), "the succeeded step is kept")
	})

	t.Run("resubmit without memoized is allowed", func(t *testing.T) {
		wf := actorWorkflow(t, wfv1.WorkflowFailed, wfv1.NodeFailed, "keyed")
		_, err := FormulateResubmitWorkflow(ctx, wf, false, nil)
		require.NoError(t, err)
	})
}
