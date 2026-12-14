package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// testClock is a clock that moves only when told to.
type testClock struct{ t time.Time }

func newTestClock() *testClock { return &testClock{t: time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)} }

func (c *testClock) now() time.Time { return c.t }

func (c *testClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// useClock makes the controller's actor budget and breaker use clock.
func (h *actorHarness) useClock(clock *testClock) {
	h.controller.actorRuntime.now = clock.now
}

// openBreaker opens the runtime's breaker as an unavailable answer at now
// would.
func (h *actorHarness) openBreaker(now time.Time) {
	h.controller.actorRuntime.breaker.record(false, unavailableErr(), now)
}

func unavailableErr() error {
	return actors.Unavailable(errors.New("rpc error: code = DeadlineExceeded desc = no answer from Agent Substrate within 10s"))
}

// runtimeCalls counts the runtime calls other than Agent, which makes no
// call to Agent Substrate.
func runtimeCalls(rt *fake.Runtime) int {
	n := 0
	for _, c := range rt.Calls() {
		if c.Op != fake.OpAgent {
			n++
		}
	}
	return n
}

// slowStarts is a runtime whose Start takes cost on clock.
type slowStarts struct {
	actors.Runtime
	clock *testClock
	cost  time.Duration
}

func (r slowStarts) Start(ctx context.Context, req actors.StartRequest) (actors.StartResult, error) {
	r.clock.advance(r.cost)
	return r.Runtime.Start(ctx, req)
}

// ownSteps is a workflow of n parallel steps, a0 to a<n-1>, each in its own
// actor, beside a pod step named pod.
func ownSteps(n int) string {
	var tasks strings.Builder
	for i := range n {
		fmt.Fprintf(&tasks, "      - {name: a%d, template: own}\n", i)
	}
	return actorWorkflow(`
  - name: main
    dag:
      tasks:
      - {name: pod, template: pod}
` + tasks.String() + `
  - name: pod
    container:
      image: argoproj/argosay:v2
  - name: own
    actor:
      image: ` + actorImage + `
      command: [true]
`)
}

// pollHourly keeps crash polls out of the counts.
func pollHourly(_ *fake.Runtime, s *ActorSettings) { s.crashPollInterval = time.Hour }

// readyForStarts reconciles until argo-agent is created, and makes it ready,
// so the next operation starts the actors.
func (h *actorHarness) readyForStarts() {
	h.t.Helper()
	for range 3 {
		h.reconcile()
		if _, err := h.controller.kubeclientset.CoreV1().Pods(h.wf.Namespace).Get(h.ctx(), h.woc.getAgentPodName(), metav1.GetOptions{}); err == nil {
			h.readyAgent()
			return
		}
	}
	require.FailNow(h.t, "argo-agent not created")
}

// pendingWith lists the actor steps a0 to a<n-1> that are Pending with a
// message containing text.
func (h *actorHarness) pendingWith(n int, text string) []string {
	h.t.Helper()
	var names []string
	for i := range n {
		node := h.node(fmt.Sprintf("a%d", i))
		if node.Phase == wfv1.NodePending && strings.Contains(node.Message, text) {
			names = append(names, node.DisplayName)
		}
	}
	return names
}

// Once an operation's calls have taken callTimeout, it makes no more, and
// the steps it did not start wait, with the workflow requeued, for the next
// operation.
func TestActorCallTimeBudget(t *testing.T) {
	const steps = 5
	h := newActorHarness(t, ownSteps(steps), pollHourly)
	clock := newTestClock()
	h.useClock(clock)
	// Each start takes 4s of the default 10s callTimeout: the starts at 0s,
	// 4s and 8s are made, and none after 12s.
	h.controller.SetActorRuntime(slowStarts{Runtime: h.rt, clock: clock, cost: 4 * time.Second}, ActorSettings{crashPollInterval: time.Hour})
	h.readyForStarts()
	before := countCalls(h.rt, fake.OpStart)
	requeues := h.controller.wfQueue.NumRequeues("default/actors")
	h.reconcile()
	assert.Equal(t, 3, countCalls(h.rt, fake.OpStart)-before)
	assert.Len(t, h.pendingWith(steps, "this operation spent its time on actor runtime calls"), steps-3)
	assert.Greater(t, h.controller.wfQueue.NumRequeues("default/actors"), requeues, "requeued with backoff")

	h.reconcile()
	for i := range steps {
		assert.NotNil(t, h.node(fmt.Sprintf("a%d", i)).ActorTask, "a%d is offered in the next operation", i)
	}
}

// A timeout opens the breaker: until its window ends no operation calls the
// runtime, the actor steps stay Pending saying why, and pod steps run as
// usual. Then one call goes through as a probe, and its answer closes the
// breaker.
func TestActorBreaker(t *testing.T) {
	const steps = 5
	h := newActorHarness(t, ownSteps(steps), pollHourly)
	clock := newTestClock()
	h.useClock(clock)
	h.readyForStarts()

	h.rt.FailNext(fake.OpStart, unavailableErr())
	before := runtimeCalls(h.rt)
	h.reconcile()
	assert.Equal(t, 1, runtimeCalls(h.rt)-before, "the timeout stops the operation's calls")

	clock.advance(29 * time.Second)
	before = runtimeCalls(h.rt)
	h.reconcile()
	assert.Equal(t, before, runtimeCalls(h.rt), "no call while the breaker is open")
	assert.Len(t, h.pendingWith(steps, "not calling the actor runtime for now: a recent call found it unavailable (rpc error: code = DeadlineExceeded"), steps)

	// Only the pod step's pod: argo-agent's keeps running.
	setPodPhases(h.ctx(), h.woc, func(node *wfv1.NodeStatus) apiv1.PodPhase {
		if node.Type == wfv1.NodeTypePod {
			return apiv1.PodSucceeded
		}
		return ""
	})
	h.reconcile()
	assert.Equal(t, wfv1.NodeSucceeded, h.node("pod").Phase, "the pod step runs as usual")

	clock.advance(2 * time.Second)
	h.reconcile()
	for i := range steps {
		assert.NotNil(t, h.node(fmt.Sprintf("a%d", i)).ActorTask, "a%d: the probe closes the breaker, and the rest follow", i)
	}
}

// A probe that finds the runtime still unavailable opens the breaker again,
// for twice as long.
func TestActorBreakerProbeFails(t *testing.T) {
	h := newActorHarness(t, ownSteps(1), pollHourly)
	clock := newTestClock()
	h.useClock(clock)
	h.readyForStarts()
	h.openBreaker(clock.now())

	clock.advance(30 * time.Second)
	h.rt.FailNext(fake.OpStart, unavailableErr())
	before := runtimeCalls(h.rt)
	h.reconcile()
	assert.Equal(t, 1, runtimeCalls(h.rt)-before, "the probe")

	clock.advance(59 * time.Second)
	h.reconcile()
	assert.Equal(t, before+1, runtimeCalls(h.rt), "the window doubled")

	clock.advance(time.Second)
	h.reconcile()
	assert.NotNil(t, h.node("a0").ActorTask)
}

// A workflow without actor steps makes no runtime call and runs while the
// breaker is open.
func TestActorBreakerPodOnlyWorkflow(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(`
  - name: main
    steps:
    - - name: pod
        template: pod
  - name: pod
    container:
      image: argoproj/argosay:v2
`))
	clock := newTestClock()
	h.useClock(clock)
	h.openBreaker(clock.now())
	h.reconcile()
	makePodsPhase(h.ctx(), h.woc, apiv1.PodSucceeded)
	h.reconcile()
	assert.Equal(t, wfv1.NodeSucceeded, h.node("pod").Phase)
	assert.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)
	assert.Empty(t, h.rt.Calls())
}

// While the breaker is open, a completed workflow keeps its actors
// finalizer and its actors, and they are deleted once it closes.
func TestActorBreakerDefersCleanup(t *testing.T) {
	h := newActorHarness(t, keyedSteps)
	clock := newTestClock()
	h.useClock(clock)
	h.runStep("create")
	h.runStep("join")
	require.Equal(t, wfv1.WorkflowSucceeded, h.stored().Status.Phase)

	h.openBreaker(clock.now())
	h.reconcile()
	assert.Contains(t, h.stored().Finalizers, common.FinalizerActors, "the finalizer stays while the actors can't be deleted")
	assert.Zero(t, countCalls(h.rt, fake.OpDelete))
	assert.Len(t, h.rt.Actors("default"), 1)

	clock.advance(30 * time.Second)
	h.reconcile()
	assert.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
	assert.Empty(t, h.rt.Actors("default"))
}

func TestActorBreakerWindows(t *testing.T) {
	b := newActorBreaker(10 * time.Second)
	start := newTestClock().now()
	at := start.Add

	probe, err := b.allow(at(0))
	require.NoError(t, err)
	assert.False(t, probe, "closed")
	b.record(false, actors.Transient(errors.New("no worker has room")), at(0))
	_, err = b.allow(at(0))
	require.NoError(t, err, "an answer asking to retry does not open it")

	b.record(false, unavailableErr(), at(0))
	_, err = b.allow(at(29 * time.Second))
	require.Error(t, err)
	assert.True(t, actors.IsTransient(err))
	assert.False(t, actors.IsUnavailable(err), "a skipped call is not itself an unavailable answer")
	b.record(false, unavailableErr(), at(29*time.Second))
	probe, err = b.allow(at(30 * time.Second))
	require.NoError(t, err, "a late answer from before it opened does not extend the window")
	assert.True(t, probe)
	_, err = b.allow(at(31 * time.Second))
	require.Error(t, err, "one probe at a time")

	// Each failed probe doubles the window, up to ten first windows.
	now := at(30 * time.Second)
	for _, window := range []time.Duration{60 * time.Second, 120 * time.Second, 240 * time.Second, 300 * time.Second, 300 * time.Second} {
		b.record(true, unavailableErr(), now)
		_, err = b.allow(now.Add(window - time.Nanosecond))
		require.Error(t, err, "window %s", window)
		now = now.Add(window)
		probe, err = b.allow(now)
		require.NoError(t, err)
		require.True(t, probe)
	}

	// A probe that never reports back is given up after a window.
	_, err = b.allow(now.Add(300*time.Second - time.Nanosecond))
	require.Error(t, err)
	now = now.Add(300 * time.Second)
	probe, err = b.allow(now)
	require.NoError(t, err)
	assert.True(t, probe)

	b.record(true, actors.ErrNotFound, now)
	probe, err = b.allow(now)
	require.NoError(t, err, "any other answer closes it")
	assert.False(t, probe)
}
