package controller

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
)

// actorTemplates are the actor templates the ordering tests share: create
// makes the actor of key s, join and fix use it, explore forks it.
var actorTemplates = `
  - name: create
    actor:
      key: s
      image: ` + actorImage + `
      command: [true]
  - name: join
    actor:
      key: s
      command: [true]
  - name: fix
    actor:
      key: s
      command: [true]
  - name: explore
    actor:
      forkFrom: s
      command: [true]
`

const unorderedRefusalSuffix = "already used this actor and is not an ancestor of this step. Steps that share an actor must be ordered by depends or by steps order; use forkFrom for a step that only reads the actor"

// assertUnorderedRefusal asserts the node was refused by the ordering check.
func assertUnorderedRefusal(t *testing.T, node *wfv1.NodeStatus) {
	t.Helper()
	assert.Equal(t, wfv1.NodeFailed, node.Phase)
	assert.True(t, strings.HasPrefix(node.Message, `actor key "s": step "`), node.Message)
	assert.True(t, strings.HasSuffix(node.Message, unorderedRefusalSuffix), node.Message)
}

func TestActorOrderParallelWriters(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: join
        template: join
      - name: fix
        template: fix
`+actorTemplates))
	h.runStep("create")
	join := h.dispatch("join")
	require.NotNil(t, join.ActorTask, join.Message)
	fix := h.node("fix")
	assertUnorderedRefusal(t, fix)
	assert.Contains(t, fix.Message, `step "join"`, "the refusal names the step by its display name")
	assert.Nil(t, fix.ActorTask)
	h.handOut(join.ID)
	h.complete(join.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	assert.Equal(t, wfv1.NodeSucceeded, h.node("join").Phase)
}

func TestActorOrderDAG(t *testing.T) {
	t.Run("Depends", func(t *testing.T) {
		h := newActorHarness(t, actorWorkflow(`
  - name: main
    dag:
      tasks:
      - name: create
        template: create
      - name: join
        template: join
        depends: create
      - name: fix
        template: fix
        depends: join
`+actorTemplates))
		h.runStep("create")
		h.runStep("join")
		h.runStep("fix")
		assert.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
	})
	t.Run("Unordered", func(t *testing.T) {
		h := newActorHarness(t, actorWorkflow(`
  - name: main
    dag:
      tasks:
      - name: create
        template: create
      - name: join
        template: join
        depends: create
      - name: fix
        template: fix
        depends: create
`+actorTemplates))
		h.runStep("create")
		h.reconcile()
		join, fix := h.node("join"), h.node("fix")
		refused := 0
		for _, n := range []*wfv1.NodeStatus{join, fix} {
			if n.Phase == wfv1.NodeFailed {
				assertUnorderedRefusal(t, n)
				refused++
			}
		}
		assert.Equal(t, 1, refused, "exactly one of two unordered writers is refused")
	})
}

func TestActorOrderReaders(t *testing.T) {
	t.Run("ParallelReaders", func(t *testing.T) {
		h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: explore-a
        template: explore
      - name: explore-b
        template: explore
`+actorTemplates))
		h.runStep("create")
		a := h.dispatch("explore-a")
		b := h.dispatch("explore-b")
		require.NotNil(t, a.ActorTask, a.Message)
		require.NotNil(t, b.ActorTask, b.Message)
		assert.NotEqual(t, a.ActorTask.ActorName, b.ActorTask.ActorName, "readers are unordered among themselves")
	})
	t.Run("ReaderBesideWriter", func(t *testing.T) {
		h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: join
        template: join
      - name: explore
        template: explore
`+actorTemplates))
		h.runStep("create")
		h.dispatch("join")
		assertUnorderedRefusal(t, h.node("explore"))
	})
	t.Run("WriterBesideReader", func(t *testing.T) {
		// Readers are not tracked: a writer only has to come after the last
		// writer, so join runs. explore's fork is taken only once its
		// record is stored, a reconcile after join resumed the actor, so
		// it comes after join without being ordered after it.
		h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: explore
        template: explore
      - name: join
        template: join
`+actorTemplates))
		h.runStep("create")
		join := h.dispatch("join")
		require.NotNil(t, join.ActorTask, join.Message)
		h.reconcile()
		assertUnorderedRefusal(t, h.node("explore"))
		assert.Contains(t, h.node("explore").Message, `step "join"`)
	})
}

func TestActorOrderRefusalNotRetried(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: join
        template: join
      - name: fix
        template: fix-retried
`+actorTemplates+`
  - name: fix-retried
    retryStrategy:
      limit: 3
      retryPolicy: Always
    actor:
      key: s
      command: [true]
`))
	h.runStep("create")
	h.dispatch("join")
	h.reconcile()
	wf := h.stored()
	retry := wf.Status.Nodes.FindByDisplayName("fix")
	require.NotNil(t, retry)
	assert.Equal(t, wfv1.NodeTypeRetry, retry.Type)
	assert.Equal(t, wfv1.NodeFailed, retry.Phase)
	assert.True(t, strings.HasSuffix(retry.Message, unorderedRefusalSuffix), retry.Message)
	assert.Len(t, retry.Children, 1, "a refusal is not retried")
	assertUnorderedRefusal(t, h.node("fix(0)"))
}

func TestActorOrderRetryAttempts(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: fix
        template: fix-retried
`+actorTemplates+`
  - name: fix-retried
    retryStrategy:
      limit: 1
    actor:
      key: s
      command: [true]
`))
	h.runStep("create")
	first := h.dispatch("fix(0)")
	require.NotNil(t, first.ActorTask, first.Message)
	h.handOut(first.ID)
	h.complete(first.ID, wfv1.NodeFailed, "main: Error (exit code 1)")
	h.reconcile()
	second := h.dispatch("fix(1)")
	require.NotNil(t, second.ActorTask, "a later attempt is ordered after the earlier one: %s", second.Message)
}

// sRecord is the stored record of key s, the key the tests share.
func (h *actorHarness) sRecord() wfv1.ActorStatus {
	h.t.Helper()
	records := h.stored().Status.Actors
	for _, rec := range slices.Backward(records) {
		if rec.Key == "s" {
			return rec
		}
	}
	require.FailNow(h.t, "no actor for key s")
	return wfv1.ActorStatus{}
}

// failedSteps fails build, without a retryStrategy, and goes on to a step
// that joins its actor and one that forks it.
var failedSteps = actorWorkflow(`
  - name: main
    steps:
    - - name: build
        template: create
        continueOn:
          failed: true
    - - name: join
        template: join
    - - name: explore
        template: explore
` + actorTemplates)

// A step after a failed step on its key, without a retryStrategy, finds the
// actor as the failure left it.
func TestActorAfterFailedStep(t *testing.T) {
	h := newActorHarness(t, failedSteps)
	build := h.dispatch("build")
	h.handOut(build.ID)
	h.complete(build.ID, wfv1.NodeFailed, "main: Error (exit code 1)")
	before := len(h.rt.Calls())
	h.reconcile()
	rec := h.sRecord()
	assert.Equal(t, build.ActorTask.ActorName, rec.Name)
	// The failed step's actor is handed to join like any other, running,
	// in the same reconcile.
	assert.False(t, slices.ContainsFunc(h.rt.Calls()[before:], func(c fake.Call) bool {
		return c.Op == fake.OpSuspend && c.Actor.Name == rec.Name
	}), "the failed step's actor is not suspended before join")
	assert.Equal(t, h.node("join").ID, rec.LastNodeID, "join took it over")

	join := h.runStep("join")
	assert.Equal(t, wfv1.NodeSucceeded, join.Phase, join.Message)
	assert.Equal(t, build.ActorTask.ActorName, join.ActorTask.ActorName, "the same actor")
	explore := h.runStep("explore")
	assert.Equal(t, wfv1.NodeSucceeded, explore.Phase, explore.Message)
}

func TestActorForkSourceChecks(t *testing.T) {
	forkAfterCreate := actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: explore
        template: explore
` + actorTemplates)
	t.Run("Crashed", func(t *testing.T) {
		h := newActorHarness(t, forkAfterCreate)
		h.runStep("create")
		// As a step whose actor crashed leaves it, once the actor is settled.
		wf := h.stored()
		wf.Status.Actors[0].State = wfv1.ActorCrashed
		_, err := h.controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Update(h.ctx(), wf, metav1.UpdateOptions{})
		require.NoError(t, err)
		h.reconcile()
		explore := h.node("explore")
		assert.Equal(t, wfv1.NodeFailed, explore.Phase)
		assert.Equal(t, `cannot fork actor key "s": its actor crashed`, explore.Message)
	})
	t.Run("Missing", func(t *testing.T) {
		h := newActorHarness(t, actorWorkflow(`
  - name: main
    actor:
      forkFrom: s
      command: [true]
`))
		h.reconcile()
		node := h.node("actors")
		assert.Equal(t, wfv1.NodeError, node.Phase)
		assert.Equal(t, `actor key "s" does not exist: no step has created it`, node.Message)
		assert.Empty(t, h.stored().Status.Actors, "no actor is recorded for a fork of a missing source")
	})
}

// A step whose executor reports an error, such as an output path it must not
// clear, keeps the executor's message, and is retried if its retryPolicy says
// so.
func TestActorExecutorErrorRetried(t *testing.T) {
	h := newActorHarness(t, retriedJoin("      limit: 1\n      retryPolicy: Always"))
	h.runStep("create")
	fix := h.dispatch("fix(0)")
	require.NotNil(t, fix.ActorTask, fix.Message)
	h.handOut(fix.ID)
	const message = `output parameter "out": path out.txt must be absolute in an actor`
	h.complete(fix.ID, wfv1.NodeError, message)
	h.reconcile()
	fix = h.node("fix(0)")
	assert.Equal(t, wfv1.NodeError, fix.Phase)
	assert.Equal(t, message, fix.Message, "the executor's message is kept")
	next := h.dispatch("fix(1)")
	assert.NotNil(t, next.ActorTask, "retried: %s", next.Message)
}

func TestActorOrderParameterKeys(t *testing.T) {
	// explore forks s through a parameter, and join, which is not ordered
	// with explore, joins s through a parameter after explore started:
	// keys from parameters are checked once resolved.
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    dag:
      tasks:
      - name: create
        template: create
      - name: explore
        template: explore-param
        depends: create
        arguments:
          parameters:
          - name: key
            value: s
      - name: other
        template: own
        depends: create
      - name: join
        template: join-param
        depends: other
        arguments:
          parameters:
          - name: key
            value: s
`+actorTemplates+`
  - name: own
    actor:
      image: `+actorImage+`
      command: [true]
  - name: explore-param
    inputs:
      parameters:
      - name: key
    actor:
      forkFrom: "{{inputs.parameters.key}}"
      command: [true]
  - name: join-param
    inputs:
      parameters:
      - name: key
    actor:
      key: "{{inputs.parameters.key}}"
      command: [true]
`))
	h.runStep("create")
	explore := h.dispatch("explore")
	require.NotNil(t, explore.ActorTask, explore.Message)
	h.runStep("other")
	join := h.dispatch("join")
	require.NotNil(t, join.ActorTask, "readers are not tracked, and the last writer, create, happens before join: %s", join.Message)
}

func TestActorOrderNested(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: setup
        template: setup
    - - name: join
        template: join
  - name: setup
    steps:
    - - name: create
        template: create
`+actorTemplates))
	h.runStep("create")
	join := h.dispatch("join")
	require.NotNil(t, join.ActorTask, "a step after a nested template that used the key is ordered after it: %s", join.Message)
}

func TestActorOrderLoopOverKey(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
    - - name: join
        template: join
        withItems: [a, b]
`+actorTemplates))
	h.runStep("create")
	h.dispatch("join(0:a)")
	assertUnorderedRefusal(t, h.node("join(1:b)"))
	assert.NotNil(t, h.node("join(0:a)").ActorTask)
}

func TestActorOrderRunningHook(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: build
        template: create
        hooks:
          running:
            expression: steps["build"].status == "Running"
            template: join
`+actorTemplates))
	build := h.dispatch("build")
	h.handOut(build.ID)
	h.reconcile()
	h.reconcile()
	hook := h.stored().Status.Nodes.FindByDisplayName("build.hooks.running")
	require.NotNil(t, hook)
	assertUnorderedRefusal(t, hook)
	assert.Contains(t, hook.Message, `step "build"`)
}

// sharedTemplates is a WorkflowTemplate whose templates use key s.
var sharedTemplates = wfv1.MustUnmarshalWorkflowTemplate(`
metadata:
  name: shared
  namespace: default
spec:
  templates:
` + actorTemplates)

// Steps that reach key s through templateRef are ordered as any others.
func TestActorOrderTemplateRef(t *testing.T) {
	t.Run("Ordered", func(t *testing.T) {
		h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        templateRef: {name: shared, template: create}
    - - name: join
        templateRef: {name: shared, template: join}
`), sharedTemplates)
		assert.Equal(t, wfv1.NodeSucceeded, h.runStep("create").Phase)
		assert.Equal(t, wfv1.NodeSucceeded, h.runStep("join").Phase)
	})
	t.Run("Unordered", func(t *testing.T) {
		h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: create
        templateRef: {name: shared, template: create}
    - - name: join
        templateRef: {name: shared, template: join}
      - name: fix
        templateRef: {name: shared, template: fix}
`), sharedTemplates)
		h.runStep("create")
		join := h.dispatch("join")
		require.NotNil(t, join.ActorTask, join.Message)
		fix := h.node("fix")
		assertUnorderedRefusal(t, fix)
		assert.Contains(t, fix.Message, `step "join"`)
	})
}

// retriedExitHandler creates the actor of key s in main, and uses it again in
// a retried exit handler, exit, whose fields after its name are given.
func retriedExitHandler(exit string) string {
	return strings.Replace(actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
  - name: exit
    retryStrategy: {limit: 1}
`+exit+actorTemplates), "spec:\n", "spec:\n  onExit: exit\n", 1)
}

// The exit handler of a workflow runs after all of its steps, also as an
// attempt of a retried handler, whose node has no boundary, or below one.
func TestActorOrderRetriedExitHandler(t *testing.T) {
	for name, tc := range map[string]struct{ exit, step string }{
		"Actor": {`
    actor:
      key: s
      command: [true]
`, "actors.onExit(0)"},
		"Steps": {`
    steps:
    - - name: join
        template: join
`, "join"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newActorHarness(t, retriedExitHandler(tc.exit))
			create := h.runStep("create")
			exit := h.dispatch(tc.step)
			require.NotNil(t, exit.ActorTask, exit.Message)
			assert.Equal(t, create.ActorTask.ActorName, exit.ActorTask.ActorName)
			h.handOut(exit.ID)
			h.complete(exit.ID, wfv1.NodeSucceeded, "")
			h.reconcile()
			h.reconcile()
			assert.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase, h.stored().Status.Message)
		})
	}
}

// A step that uses a key after another step on it has ended is refused all
// the same if nothing orders the two: that it ended first was chance.
func TestActorOrderEndedButNotAncestor(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    dag:
      tasks:
      - {name: create, template: create}
      - {name: join, template: join, depends: create}
      - {name: other, template: own, depends: create}
      - {name: fix, template: fix, depends: other}
  - name: own
    actor:
      image: `+actorImage+`
      command: [true]
`+actorTemplates))
	h.runStep("create")
	require.Equal(t, wfv1.NodeSucceeded, h.runStep("join").Phase)
	h.runStep("other")
	assertUnorderedRefusal(t, h.node("fix"))
}

// Only a step before the exit handler is ordered before its steps by being
// so: two of its own steps still need an order.
func TestActorOrderWithinExitHandler(t *testing.T) {
	h := newActorHarness(t, strings.Replace(actorWorkflow(`
  - name: main
    steps:
    - - name: create
        template: create
  - name: exit
    dag:
      tasks:
      - {name: join, template: join}
      - {name: other, template: own}
      - {name: fix, template: fix, depends: other}
  - name: own
    actor:
      image: `+actorImage+`
      command: [true]
`+actorTemplates), "spec:\n", "spec:\n  onExit: exit\n", 1))
	h.runStep("create")
	require.Equal(t, wfv1.NodeSucceeded, h.runStep("join").Phase)
	h.runStep("other")
	assertUnorderedRefusal(t, h.node("fix"))
}

// A step on a key whose actor was forked reuses the actor and doesn't fork it
// again, so it needs no order with the steps that use the source since.
func TestActorOrderReusedForkIsNoReader(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    dag:
      tasks:
      - {name: create, template: create}
      - {name: first, template: forked, depends: create}
      - {name: join, template: join, depends: first}
      - {name: second, template: forked, depends: first}
  - name: forked
    actor:
      key: t
      forkFrom: s
      command: [true]
`+actorTemplates))
	h.runStep("create")
	first := h.runStep("first")
	assert.Equal(t, actorImage, h.actor(first.ActorTask.ActorName).Image, "a fork has its source's image")
	require.NotNil(t, h.dispatch("join").ActorTask)
	second := h.dispatch("second")
	require.NotNil(t, second.ActorTask, second.Message)
	assert.Equal(t, first.ActorTask.ActorName, second.ActorTask.ActorName)
}
